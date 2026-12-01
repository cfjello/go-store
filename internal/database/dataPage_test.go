package database

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestVersionOrderBackfillsLegacyRowsOnRestart(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := createTables(db, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"z", "a"} {
		if _, err := db.Exec("INSERT INTO data (data_id, job_id, meta_key, data_json) VALUES (?, ?, ?, ?)", id, id, "legacy", `[]`); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := initDB(db, false, ""); err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query("SELECT data_id FROM version_order WHERE meta_key = ? ORDER BY seq", "legacy")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if len(ids) != 2 || ids[0] != "a" || ids[1] != "z" {
			t.Fatalf("backfilled IDs on startup %d = %v", i, ids)
		}
	}
}

var pageDB *DBService

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "go-store-page-*")
	if err != nil {
		panic(err)
	}
	// In-memory main database with the temp file attached as persist layer.
	os.Setenv("SQLITE_DB_URL", ":memory:")
	os.Setenv("SQLITE_ATTACH_URL", "file:"+filepath.Join(dir, "test.db"))
	os.Setenv("FILE_DB_ALIAS", "persist")
	pageDB = New(true)
	code := m.Run()
	if pageDB != nil {
		_ = pageDB.Close()
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestDataPageSQLRejectsBadSchema(t *testing.T) {
	if _, err := dataPageSQL("persist;drop", false, false); err == nil {
		t.Fatal("expected invalid schema to be rejected")
	}
}

func TestSelectDataPageKeysetAndDedupe(t *testing.T) {
	key := "page-key"
	insert := func(stmt, id, job, body string) {
		t.Helper()
		if _, err := pageDB.SQL[stmt].Exec(id, job, key, body); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	insert("DataInsert", "b", "j1", `{"n":"b"}`)
	insert("DataInsert", "d", "j2", `{"n":"d"}`)
	insert("DataInsert", "a", "j1", `{"n":"a"}`)
	insert("pDataInsert", "a", "j1", `{"n":"a-copy"}`)
	insert("pDataInsert", "c", "j1", `{"n":"c"}`)
	insert("DataInsert", "e", "j9", `{"n":"e"}`)

	page, err := pageDB.SelectDataPage(context.Background(), key, "j1", "", 2, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(page); got != "a,b" {
		t.Fatalf("first page = %s, want a,b", got)
	}
	page, err = pageDB.SelectDataPage(context.Background(), key, "j1", "b", 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(page); got != "c" {
		t.Fatalf("second page = %s, want c (published a once, other jobs excluded)", got)
	}

	desc, err := pageDB.SelectDataPage(context.Background(), key, "", "d", 10, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(desc); got != "c,b,a" {
		t.Fatalf("desc page = %s, want c,b,a", got)
	}
}

func idsOf(rows []DataPageRow) string {
	out := ""
	for i, row := range rows {
		if i > 0 {
			out += ","
		}
		out += row.DataID
	}
	return out
}
