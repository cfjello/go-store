package database

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

const reapInterval = 10 * time.Second

// staleOwner reports whether a lock owner ("host:pid:ulid") is a process on
// this host that has definitely exited.
func staleOwner(owner, host string, self int, alive func(int) bool) bool {
	parts := strings.Split(owner, ":")
	if host == "" || host == "unknown" || len(parts) < 3 {
		return false
	}
	pid, err := strconv.Atoi(parts[len(parts)-2])
	if err != nil || pid <= 0 || pid == self {
		return false
	}
	return strings.Join(parts[:len(parts)-2], ":") == host && !alive(pid)
}

func (s *DBService) maybeReapStaleLocks() {
	s.retentionMu.Lock()
	if time.Since(s.retention.lastReap) < reapInterval {
		s.retentionMu.Unlock()
		return
	}
	s.retention.lastReap = time.Now()
	s.retentionMu.Unlock()
	if _, err := s.ReapStaleLocks(); err != nil {
		log.Printf("stale lock cleanup failed: %v", err)
	}
}

// ReapStaleLocks removes locks, ranges and restock claims left by processes on
// this host that are no longer running, and returns the number of rows removed.
// Set SQLITE_REAP_STALE_LOCKS=false when processes sharing the database cannot
// see each other's process IDs, such as containers with the same hostname.
func (s *DBService) ReapStaleLocks() (int, error) {
	if os.Getenv("SQLITE_REAP_STALE_LOCKS") == "false" {
		return 0, nil
	}
	host, err := os.Hostname()
	if err != nil {
		return 0, fmt.Errorf("identify lock host: %w", err)
	}
	tables := []string{"retention_locks", "retention_ranges", "restock_claims"}
	schema := s.retentionSchema()
	queries := make([]string, len(tables))
	for i, table := range tables {
		queries[i] = "SELECT owner_id FROM " + schema + "." + table
	}
	owners, err := s.queryStrings(strings.Join(queries, " UNION "))
	if err != nil {
		return 0, fmt.Errorf("list lock owners: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	removed := 0
	for _, owner := range owners {
		if !staleOwner(owner, host, os.Getpid(), processAlive) {
			continue
		}
		for _, table := range tables {
			result, err := s.DB.ExecContext(ctx, "DELETE FROM "+schema+"."+table+" WHERE owner_id = ?", owner)
			if err != nil {
				return removed, fmt.Errorf("remove locks of %q: %w", owner, err)
			}
			count, err := result.RowsAffected()
			if err != nil {
				return removed, err
			}
			removed += int(count)
		}
		log.Printf("removed locks left by exited process %q", owner)
	}
	if removed > 0 {
		s.retentionMu.Lock()
		for key := range s.retention.policies {
			s.resetRetry(key)
			s.queueRetention(key)
		}
		s.retentionMu.Unlock()
	}
	return removed, nil
}
