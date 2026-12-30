package database

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/cfjello/go-store/pkg/types"
	"github.com/cfjello/go-store/pkg/util"
	"github.com/oklog/ulid/v2"
)

func seedVersionClock(db *sql.DB, schema string) error {
	rows, err := db.Query("SELECT data_id FROM " + schema + ".version_order WHERE length(data_id) = 26 ORDER BY data_id DESC")
	if err != nil {
		return err
	}
	var latest string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if _, err := ulid.ParseStrict(id); err == nil {
			latest = id
			break
		}
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	_, err = db.Exec("UPDATE "+schema+".version_clock SET last_id = ? WHERE id = 1 AND last_id < ?", latest, latest)
	return err
}

func nextVersionID(last string) (string, error) {
	candidate := util.Ulid()
	if candidate > last {
		return candidate, nil
	}
	id, err := ulid.ParseStrict(last)
	if err != nil {
		return "", fmt.Errorf("invalid stored version clock: %w", err)
	}
	for i := len(id) - 1; i >= 0; i-- {
		id[i]++
		if id[i] != 0 {
			return id.String(), nil
		}
	}
	return "", fmt.Errorf("version ID space exhausted")
}

// insertVersion allocates generated IDs and records insertion order in the
// same SQLite transaction as the version and its optional persistent copy.
func (s *DBService) insertVersion(key string, args types.SetArgs, data []byte, persist bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				log.Printf("version insert rollback for %q failed: %v", key, err)
			}
		}
	}()
	schema := s.retentionSchema()
	var last string
	if err := conn.QueryRowContext(ctx, "SELECT last_id FROM "+schema+".version_clock WHERE id = 1").Scan(&last); err != nil {
		return err
	}
	id := args.StoreId
	if id == "" {
		id, err = nextVersionID(last)
		if err != nil {
			return err
		}
	}
	jobID := args.JobId
	if jobID == "" {
		jobID = id
	}
	for _, target := range []string{"main", s.DbAlias} {
		if target == "" || (target != "main" && !persist) {
			continue
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO "+target+".data (data_id, job_id, meta_key, data_json) VALUES (?, ?, ?, ?)", id, jobID, key, data); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "INSERT OR IGNORE INTO "+schema+".version_order(meta_key, data_id) VALUES (?, ?)", key, id); err != nil {
		return err
	}
	if _, err := ulid.ParseStrict(id); err == nil && id > last {
		if _, err := conn.ExecContext(ctx, "UPDATE "+schema+".version_clock SET last_id = ? WHERE id = 1", id); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// OrderedVersion contains one complete persisted payload in insertion order.
type OrderedVersion struct {
	Sequence int64
	DataPageRow
}

func (s *DBService) VersionSequence(ctx context.Context, key, id string) (int64, error) {
	var sequence int64
	err := s.DB.QueryRowContext(ctx, "SELECT seq FROM "+s.retentionSchema()+".version_order WHERE meta_key = ? AND data_id = ?", key, id).Scan(&sequence)
	if err != nil {
		return 0, fmt.Errorf("get version order for %q: %w", id, err)
	}
	return sequence, nil
}

// TryRestockClaim serializes restock jobs for a key across processes.
func (s *DBService) TryRestockClaim(ctx context.Context, key string) (func(), bool, error) {
	token := util.Ulid()
	result, err := s.DB.ExecContext(ctx, "INSERT OR IGNORE INTO "+s.retentionSchema()+".restock_claims(meta_key, token, owner_id) VALUES (?, ?, ?)", key, token, s.retentionOwner)
	if err != nil {
		return nil, false, fmt.Errorf("claim restock for %q: %w", key, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if count == 0 {
		// The holder may have crashed; the caller retries.
		s.maybeReapStaleLocks()
		return nil, false, nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := s.DB.ExecContext(ctx, "DELETE FROM "+s.retentionSchema()+".restock_claims WHERE meta_key = ? AND token = ? AND owner_id = ?", key, token, s.retentionOwner); err != nil {
				log.Printf("failed to release restock claim for %q: %v", key, err)
			}
		})
	}, true, nil
}

// NextOrderedVersion returns the first visible version after the cursor.
func (s *DBService) NextOrderedVersion(ctx context.Context, key string, after int64) (OrderedVersion, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	schema := s.retentionSchema()
	branch := "SELECT o.seq, d.data_id, d.meta_key, d.job_id, d.data_json FROM %s.data d JOIN " + schema + ".version_order o ON o.meta_key = d.meta_key AND o.data_id = d.data_id WHERE d.meta_key = ? AND o.seq > ?"
	query := fmt.Sprintf(branch, "main")
	args := []any{key, after}
	if s.DbAlias != "" {
		query += " UNION ALL " + fmt.Sprintf(branch, s.DbAlias) + " AND NOT EXISTS (SELECT 1 FROM main.data m WHERE m.meta_key = d.meta_key AND m.data_id = d.data_id)"
		args = append(args, key, after)
	}
	query += " ORDER BY seq, job_id LIMIT 1"
	var row OrderedVersion
	err := s.DB.QueryRowContext(ctx, query, args...).Scan(&row.Sequence, &row.DataID, &row.MetaKey, &row.JobID, &row.DataJSON)
	if err != nil {
		return OrderedVersion{}, err
	}
	return row, nil
}
