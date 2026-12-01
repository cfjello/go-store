package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/cfjello/go-store/pkg/util"
)

const retentionBatchSize = 64

type retentionState struct {
	policies map[string]int
	pending  map[string]bool
	retries  map[string]*time.Timer
	done     chan struct{}
	stopped  bool
}

func (s *DBService) initRetention() {
	if s.retention.policies == nil {
		s.retention.policies = make(map[string]int)
		s.retention.pending = make(map[string]bool)
		s.retention.retries = make(map[string]*time.Timer)
	}
}

func (s *DBService) retentionSchema() string {
	if s.DbAlias != "" {
		return s.DbAlias
	}
	return "main"
}

func (s *DBService) startRetention() error {
	rows, err := s.DB.Query("SELECT meta_key, max_versions FROM " + s.retentionSchema() + ".retention_policies")
	if err != nil {
		return err
	}
	policies := make(map[string]int)
	for rows.Next() {
		var key string
		var max int
		if err := rows.Scan(&key, &max); err != nil {
			rows.Close()
			return err
		}
		policies[key] = max
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	for key, max := range policies {
		s.scheduleRetention(key, max)
	}
	return nil
}

// ConfigureRetention sets the shared policy used by every process.
func (s *DBService) ConfigureRetention(key string, maxVersions int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	table := s.retentionSchema() + ".retention_policies"
	var err error
	if maxVersions <= 0 {
		_, err = s.DB.ExecContext(ctx, "DELETE FROM "+table+" WHERE meta_key = ?", key)
	} else {
		_, err = s.DB.ExecContext(ctx, "INSERT INTO "+table+" (meta_key, max_versions) VALUES (?, ?) ON CONFLICT(meta_key) DO UPDATE SET max_versions = excluded.max_versions", key, maxVersions)
	}
	if err != nil {
		return fmt.Errorf("configure retention for %q: %w", key, err)
	}
	s.scheduleRetention(key, maxVersions)
	return nil
}

// RefreshRetention schedules a pass using the shared policy.
func (s *DBService) RefreshRetention(key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var max int
	err := s.DB.QueryRowContext(ctx, "SELECT max_versions FROM "+s.retentionSchema()+".retention_policies WHERE meta_key = ?", key).Scan(&max)
	if errors.Is(err, sql.ErrNoRows) {
		max = 0
	} else if err != nil {
		return fmt.Errorf("load retention policy for %q: %w", key, err)
	}
	s.scheduleRetention(key, max)
	return nil
}

func (s *DBService) scheduleRetention(key string, maxVersions int) {
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	s.initRetention()
	if s.retention.stopped {
		return
	}
	if maxVersions <= 0 {
		delete(s.retention.policies, key)
		delete(s.retention.pending, key)
		if timer := s.retention.retries[key]; timer != nil {
			timer.Stop()
			delete(s.retention.retries, key)
		}
		return
	}
	s.retention.policies[key] = maxVersions
	s.queueRetention(key)
}

// queueRetention is called with retentionMu held.
func (s *DBService) queueRetention(key string) {
	if s.retention.stopped || s.retention.policies[key] == 0 {
		return
	}
	s.retention.pending[key] = true
	if s.retention.done == nil {
		s.retention.done = make(chan struct{})
		go s.runRetention(s.retention.done)
	}
}

func (s *DBService) retryRetention(key string) {
	if s.retention.stopped || s.retention.policies[key] == 0 || s.retention.retries[key] != nil {
		return
	}
	s.retention.retries[key] = time.AfterFunc(time.Second, func() {
		s.retentionMu.Lock()
		defer s.retentionMu.Unlock()
		delete(s.retention.retries, key)
		s.queueRetention(key)
	})
}

func (s *DBService) lockRelease(key, token string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := s.DB.ExecContext(ctx, "DELETE FROM "+s.retentionSchema()+".retention_locks WHERE token = ? AND owner_id = ?", token, s.retentionOwner)
			if err != nil {
				log.Printf("failed to release retention lock %q for %q: %v", token, key, err)
				return
			}
			s.retentionMu.Lock()
			defer s.retentionMu.Unlock()
			s.queueRetention(key)
		})
	}
}

// HoldVersions prevents pruning a key while a caller selects or creates a
// version. A failed release is logged and leaves the lock in place.
func (s *DBService) HoldVersions(key string) (func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token := util.Ulid()
	_, err := s.DB.ExecContext(ctx, "INSERT INTO "+s.retentionSchema()+".retention_locks (token, owner_id, meta_key, data_id) VALUES (?, ?, ?, '')", token, s.retentionOwner, key)
	if err != nil {
		return nil, fmt.Errorf("protect versions for %q: %w", key, err)
	}
	return s.lockRelease(key, token), nil
}

// VersionRange protects the current and unread versions of a live iterator.
type VersionRange struct {
	db    *DBService
	key   string
	token string
	once  sync.Once
	err   error
}

func (s *DBService) OpenVersionRange(key string, after int64) (*VersionRange, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token := util.Ulid()
	_, err := s.DB.ExecContext(ctx, "INSERT INTO "+s.retentionSchema()+".retention_ranges(token, owner_id, meta_key, after_seq) VALUES (?, ?, ?, ?)", token, s.retentionOwner, key, after)
	if err != nil {
		return nil, fmt.Errorf("protect unread versions for %q: %w", key, err)
	}
	return &VersionRange{db: s, key: key, token: token}, nil
}

func (r *VersionRange) Advance(ctx context.Context, after int64) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := r.db.DB.ExecContext(ctx, "UPDATE "+r.db.retentionSchema()+".retention_ranges SET after_seq = ? WHERE token = ? AND owner_id = ?", after, r.token, r.db.retentionOwner)
	if err != nil {
		return fmt.Errorf("advance version range for %q: %w", r.key, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("version range for %q is no longer active", r.key)
	}
	r.db.retentionMu.Lock()
	r.db.queueRetention(r.key)
	r.db.retentionMu.Unlock()
	return nil
}

func (r *VersionRange) Close() error {
	r.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := r.db.DB.ExecContext(ctx, "DELETE FROM "+r.db.retentionSchema()+".retention_ranges WHERE token = ? AND owner_id = ?", r.token, r.db.retentionOwner)
		if err != nil {
			r.err = fmt.Errorf("release version range %q for %q: %w", r.token, r.key, err)
			log.Printf("%v", r.err)
			return
		}
		r.db.retentionMu.Lock()
		r.db.queueRetention(r.key)
		r.db.retentionMu.Unlock()
	})
	return r.err
}

// PinVersion verifies and protects an existing version until release.
// The check and pin are atomic with respect to cleanup in other processes.
func (s *DBService) PinVersion(key, id string) (string, func(), error) {
	if id == "" {
		return "", nil, errors.New("store id is required")
	}
	actualKey, _, _, err := s.GetDataRow(context.Background(), id)
	if err != nil {
		return "", nil, fmt.Errorf("pin version %q: %w", id, err)
	}
	if key != "" && actualKey != key {
		return "", nil, fmt.Errorf("version %q belongs to %q, not %q", id, actualKey, key)
	}
	key = actualKey
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return "", nil, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return "", nil, fmt.Errorf("pin version %q: %w", id, err)
	}
	committed := false
	defer rollbackRetention(conn, &committed, key)
	err = conn.QueryRowContext(ctx, "SELECT meta_key FROM main.data WHERE data_id = ?", id).Scan(&actualKey)
	if errors.Is(err, sql.ErrNoRows) && s.DbAlias != "" {
		err = conn.QueryRowContext(ctx, "SELECT meta_key FROM "+s.DbAlias+".data WHERE data_id = ?", id).Scan(&actualKey)
	}
	if err != nil {
		return "", nil, fmt.Errorf("pin version %q: %w", id, err)
	}
	if actualKey != key {
		return "", nil, fmt.Errorf("version %q no longer belongs to %q", id, key)
	}
	token := util.Ulid()
	if _, err := conn.ExecContext(ctx, "INSERT INTO "+s.retentionSchema()+".retention_locks (token, owner_id, meta_key, data_id) VALUES (?, ?, ?, ?)", token, s.retentionOwner, key, id); err != nil {
		return "", nil, fmt.Errorf("pin version %q: %w", id, err)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return "", nil, fmt.Errorf("pin version %q: %w", id, err)
	}
	committed = true
	return key, s.lockRelease(key, token), nil
}

func rollbackRetention(conn *sql.Conn, committed *bool, key string) {
	if !*committed {
		if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			log.Printf("retention transaction rollback for %q failed: %v", key, err)
		}
	}
}

// ReadGuard protects a multi-step lookup and read from cleanup for the key.
func (s *DBService) ReadGuard(key, id string) (func(), error) {
	if id != "" {
		actualKey, _, _, err := s.GetDataRow(context.Background(), id)
		if err != nil {
			return nil, err
		}
		key = actualKey
	}
	return s.HoldVersions(key)
}

func (s *DBService) runRetention(done chan struct{}) {
	for {
		s.retentionMu.Lock()
		if s.retention.stopped || len(s.retention.pending) == 0 {
			s.retention.done = nil
			close(done)
			s.retentionMu.Unlock()
			return
		}
		var key string
		for key = range s.retention.pending {
			break
		}
		delete(s.retention.pending, key)
		max := s.retention.policies[key]
		s.retentionMu.Unlock()
		if max == 0 {
			continue
		}
		deleted, blocked, err := s.pruneVersions(key)
		s.retentionMu.Lock()
		if err == nil && deleted == retentionBatchSize {
			s.queueRetention(key)
		}
		if blocked || err != nil {
			s.retryRetention(key)
		}
		s.retentionMu.Unlock()
		if err != nil {
			log.Printf("version cleanup for %q failed: %v", key, err)
		}
	}
}

// WaitRetention waits for scheduled cleanup passes, but not delayed retries.
func (s *DBService) WaitRetention() {
	for {
		s.retentionMu.Lock()
		done := s.retention.done
		s.retentionMu.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}

func (s *DBService) stopRetention() {
	s.retentionMu.Lock()
	s.retention.stopped = true
	for _, timer := range s.retention.retries {
		timer.Stop()
	}
	done := s.retention.done
	s.retentionMu.Unlock()
	if done != nil {
		<-done
	}
}

// pruneVersions checks shared pins and removes copies under the same SQLite
// write transaction. The newest row in each schema is always preserved.
func (s *DBService) pruneVersions(key string) (int, bool, error) {
	if s.DbAlias != "" && !schemaIdentRe.MatchString(s.DbAlias) {
		return 0, false, fmt.Errorf("invalid persist alias %q", s.DbAlias)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return 0, false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return 0, false, err
	}
	committed := false
	defer rollbackRetention(conn, &committed, key)
	var max int
	err = conn.QueryRowContext(ctx, "SELECT max_versions FROM "+s.retentionSchema()+".retention_policies WHERE meta_key = ?", key).Scan(&max)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	locks, err := conn.QueryContext(ctx, "SELECT data_id FROM "+s.retentionSchema()+".retention_locks WHERE meta_key = ?", key)
	if err != nil {
		return 0, false, err
	}
	pins := make(map[string]bool)
	held := false
	for locks.Next() {
		var id string
		if err := locks.Scan(&id); err != nil {
			locks.Close()
			return 0, false, err
		}
		if id == "" {
			held = true
		} else {
			pins[id] = true
		}
	}
	err = locks.Err()
	if closeErr := locks.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, false, err
	}
	if held {
		return 0, true, nil
	}
	var oldestRange sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT MIN(after_seq) FROM "+s.retentionSchema()+".retention_ranges WHERE meta_key = ?", key).Scan(&oldestRange); err != nil {
		return 0, false, err
	}

	versions := "SELECT data_id FROM main.data WHERE meta_key = ?"
	protected := "SELECT MAX(data_id) AS data_id FROM main.data WHERE meta_key = ?"
	args := []any{key}
	protectedArgs := []any{key}
	if s.DbAlias != "" {
		versions += " UNION SELECT data_id FROM " + s.DbAlias + ".data WHERE meta_key = ?"
		protected += " UNION SELECT MAX(data_id) FROM " + s.DbAlias + ".data WHERE meta_key = ?"
		args = append(args, key)
		protectedArgs = append(protectedArgs, key)
	}
	query := "WITH versions AS (" + versions + "), ordered AS (SELECT versions.data_id, o.seq FROM versions LEFT JOIN " + s.retentionSchema() + ".version_order o ON o.meta_key = ? AND o.data_id = versions.data_id), " +
		"kept AS (SELECT data_id FROM ordered ORDER BY seq DESC, data_id DESC LIMIT ?), protected AS (" + protected + ") " +
		"SELECT data_id, seq FROM ordered WHERE data_id NOT IN (SELECT data_id FROM kept) AND data_id NOT IN (SELECT data_id FROM protected WHERE data_id IS NOT NULL) ORDER BY seq, data_id"
	args = append(args, key)
	args = append(args, max)
	args = append(args, protectedArgs...)
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, false, err
	}
	var ids []string
	blocked := false
	for rows.Next() {
		var id string
		var seq sql.NullInt64
		if err := rows.Scan(&id, &seq); err != nil {
			rows.Close()
			return 0, false, err
		}
		if !seq.Valid || pins[id] || (oldestRange.Valid && seq.Int64 >= oldestRange.Int64) {
			blocked = true
		} else {
			ids = append(ids, id)
			if len(ids) == retentionBatchSize {
				break
			}
		}
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, false, err
	}
	for _, id := range ids {
		if _, err := conn.ExecContext(ctx, "DELETE FROM main.data WHERE meta_key = ? AND data_id = ?", key, id); err != nil {
			return 0, false, err
		}
		if s.DbAlias != "" {
			if _, err := conn.ExecContext(ctx, "DELETE FROM "+s.DbAlias+".data WHERE meta_key = ? AND data_id = ?", key, id); err != nil {
				return 0, false, err
			}
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return 0, false, err
	}
	committed = true
	return len(ids), blocked, nil
}
