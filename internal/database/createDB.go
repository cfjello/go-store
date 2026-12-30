package database

import (
	"database/sql"
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/cfjello/go-store/pkg/util"
	// _ "github.com/mattn/go-sqlite3"
)

func initDB(db *sql.DB, reset bool, alias string) error {
	// Drop existing tables and create new ones
	err := dropTables(db, reset, alias)
	if err != nil {
		return err
	}

	err = createTables(db, alias)
	if err != nil {
		return err
	}
	schema := "main"
	if alias != "" {
		schema = alias
	}
	if !schemaIdentRe.MatchString(schema) {
		return fmt.Errorf("invalid retention schema %q", schema)
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS " + schema + `.retention_locks (
		token TEXT PRIMARY KEY, owner_id TEXT NOT NULL, meta_key TEXT NOT NULL, data_id TEXT NOT NULL
	)`); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS " + schema + ".idx_retention_locks_key ON retention_locks(meta_key, data_id)"); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS " + schema + `.retention_ranges (
		token TEXT PRIMARY KEY, owner_id TEXT NOT NULL, meta_key TEXT NOT NULL, after_seq INTEGER NOT NULL
	)`); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS " + schema + ".idx_retention_ranges_key ON retention_ranges(meta_key, after_seq)"); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS " + schema + `.restock_claims (
		meta_key TEXT PRIMARY KEY, token TEXT NOT NULL, owner_id TEXT NOT NULL
	)`); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS " + schema + `.retention_policies (
		meta_key TEXT PRIMARY KEY, max_versions INTEGER NOT NULL
	)`); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS " + schema + `.retention_parents (
		meta_key TEXT PRIMARY KEY, parent_key TEXT NOT NULL
	)`); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS " + schema + `.version_order (
		seq INTEGER PRIMARY KEY AUTOINCREMENT, meta_key TEXT NOT NULL, data_id TEXT NOT NULL,
		UNIQUE(meta_key, data_id)
	)`); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS " + schema + ".idx_version_order_id ON version_order(data_id)"); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS " + schema + ".idx_version_order_key_seq ON version_order(meta_key, seq)"); err != nil {
		return err
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS " + schema + `.version_clock (
		id INTEGER PRIMARY KEY CHECK(id = 1), last_id TEXT NOT NULL
	)`); err != nil {
		return err
	}
	if _, err := db.Exec("INSERT OR IGNORE INTO " + schema + ".version_clock(id, last_id) VALUES (1, '')"); err != nil {
		return err
	}
	versions := "SELECT meta_key, data_id FROM main.data"
	if alias != "" {
		versions += " UNION SELECT meta_key, data_id FROM " + alias + ".data"
	}
	if _, err := db.Exec("INSERT OR IGNORE INTO " + schema + ".version_order(meta_key, data_id) SELECT v.meta_key, v.data_id FROM (" + versions + ") v WHERE NOT EXISTS (SELECT 1 FROM " + schema + ".version_order o WHERE o.meta_key = v.meta_key AND o.data_id = v.data_id) ORDER BY v.data_id, v.meta_key"); err != nil {
		return err
	}
	if err := seedVersionClock(db, schema); err != nil {
		return err
	}
	err = CreateIndexes(db, alias)
	if err != nil {
		return err
	}
	return nil
}

var CreateStmtSql = struct {
	Meta string
	// Deps  string
	Data  string
	Graph string
	Job   string
}{
	Meta: `
		meta (
			meta_key  TEXT NOT NULL,
			meta_parent_id TEXT,
			meta_json JSON NOT NULL,
			PRIMARY KEY(meta_key)
		)`,
	/*
		Deps: `
			deps (
				deps_id  TEXT,
				upper_meta_key TEXT NOT NULL,
				lower_meta_key TEXT NOT NULL,
				PRIMARY KEY(deps_id)
		)`,
	*/
	Data: `
		data (
			data_id TEXT,
			meta_key TEXT NOT NULL,
			job_id TEXT,
			data_json JSON NOT NULL,
			PRIMARY KEY(data_id, job_id)
		)`,

	Graph: `
			graph (
				graph_id TEXT,
				root_node TEXT NOT NULL,
				graph_json JSON NOT NULL,
				PRIMARY KEY(graph_id)
			)`,
	Job: `
			job (
				job_id TEXT NOT NULL,
				-- job_name TEXT,
				meta_key TEXT REFERENCES data(meta_key),
				job_json JSON NOT NULL,
				PRIMARY KEY(job_id, meta_key)
			)`,
}

// GetPrefix returns the FILE_DB_ALIAS environment value. Deprecated inside
// this package: schema init and statement preparation receive the alias
// directly from New, and methods use DBService.DbAlias.
func GetPrefix() string {
	envSourced := os.Getenv("ENV_SOURCED")
	if envSourced != "true" {
		util.SetEnv() // Load default environment variables
	}
	return os.Getenv("FILE_DB_ALIAS")
}

// createTables creates the main schema tables and, when alias names an
// attached persist database, the persist schema tables. Creation uses
// IF NOT EXISTS and is unconditional: unlike drops it cannot lose data, and
// a file main database must still have its schema after a restart.
func createTables(db *sql.DB, alias string) error {
	// Create tables using the CreateStmtSql struct
	statements := []string{
		CreateStmtSql.Meta,
		CreateStmtSql.Data,
		CreateStmtSql.Graph,
		CreateStmtSql.Job,
	}

	for _, stmt := range statements {
		_, err := db.Exec("CREATE TABLE IF NOT EXISTS main." + stmt)
		if err != nil {
			return err
		}
		if alias != "" {
			_, err := db.Exec("CREATE TABLE IF NOT EXISTS " + alias + "." + stmt)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// CreateIndexes creates the main schema indexes and, when alias names an
// attached persist database, the persist schema indexes.
func CreateIndexes(db *sql.DB, alias string) error {
	// Create indexes for data table
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS main.idx_data_job_id ON data(job_id)`)
	if err != nil {
		return err
	}
	if alias != "" {
		_, err = db.Exec(`CREATE INDEX IF NOT EXISTS ` + alias + `.idx_data_job_id ON data(job_id)`)
		if err != nil {
			return err
		}
	}

	_, err = db.Exec(`CREATE INDEX IF NOT EXISTS main.idx_data_meta_key ON data(meta_key)`)
	if err != nil {
		return err
	}

	if alias != "" {
		_, err = db.Exec(`CREATE INDEX IF NOT EXISTS ` + alias + `.idx_data_meta_key ON data(meta_key)`)
		if err != nil {
			return err
		}
	}

	// Job Indexes
	_, err = db.Exec(`CREATE INDEX IF NOT EXISTS main.idx_job_meta_key ON job(meta_key)`)
	if err != nil {
		return err
	}

	if alias != "" {
		_, err = db.Exec(`CREATE INDEX IF NOT EXISTS ` + alias + `.idx_job_meta_key ON job(meta_key)`)
		if err != nil {
			return err
		}
	}

	return nil
}

// dropTables drops tables only when reset is true. Drops must never run
// unconditionally: the main database may be a persistent file database.
func dropTables(db *sql.DB, reset bool, alias string) error {
	if !reset {
		return nil
	}
	schema := "main"
	if alias != "" {
		schema = alias
	}
	if !schemaIdentRe.MatchString(schema) {
		return fmt.Errorf("invalid retention schema %q", schema)
	}
	if _, err := db.Exec("DROP TABLE IF EXISTS " + schema + ".retention_locks"); err != nil {
		return err
	}
	if _, err := db.Exec("DROP TABLE IF EXISTS " + schema + ".retention_ranges"); err != nil {
		return err
	}
	if _, err := db.Exec("DROP TABLE IF EXISTS " + schema + ".restock_claims"); err != nil {
		return err
	}
	if _, err := db.Exec("DROP TABLE IF EXISTS " + schema + ".retention_policies"); err != nil {
		return err
	}
	if _, err := db.Exec("DROP TABLE IF EXISTS " + schema + ".retention_parents"); err != nil {
		return err
	}
	if _, err := db.Exec("DROP TABLE IF EXISTS " + schema + ".version_order"); err != nil {
		return err
	}
	if _, err := db.Exec("DROP TABLE IF EXISTS " + schema + ".version_clock"); err != nil {
		return err
	}

	// Get table names dynamically using reflection on CreateStmtSql struct
	v := reflect.ValueOf(CreateStmtSql)
	t := reflect.TypeOf(CreateStmtSql)

	var tables []string
	for i := 0; i < v.NumField(); i++ {
		fieldName := strings.ToLower(t.Field(i).Name)
		tables = append(tables, fieldName)
	}

	for _, table := range tables {
		_, err := db.Exec("DROP TABLE IF EXISTS main." + table)
		if err != nil {
			return err
		}
		if alias != "" {
			_, err := db.Exec("DROP TABLE IF EXISTS " + alias + "." + table)
			if err != nil {
				return err
			}
		}
	}

	return nil
}
