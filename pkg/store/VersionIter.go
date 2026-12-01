package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/cfjello/go-store/internal/database"
)

// Version is a complete, detached data payload and its stored identifiers.
type Version struct {
	StoreID string
	JobID   string
	Value   any
}

// VersionIter is a live, insertion-ordered iterator over a key's versions.
type VersionIter struct {
	store      *Store
	key        string
	sample     any
	cursor     int64
	protection *database.VersionRange

	mu     sync.Mutex
	closed bool
	err    error
}

// OpenVersionIter opens a live iterator over all retained versions of key.
func (s *Store) OpenVersionIter(key string) (*VersionIter, error) {
	if s == nil {
		return nil, errors.New("store: nil store")
	}
	if key == "" {
		return nil, errors.New("store: version iterator requires a key")
	}
	if err := s.requireLive(key); err != nil {
		return nil, err
	}
	sample, ok := s.GetCache(key)
	if !ok || sample == nil {
		return nil, fmt.Errorf("store: no cached object for %q", key)
	}
	r, err := s.DB.OpenVersionRange(key, 0)
	if err != nil {
		return nil, err
	}
	return &VersionIter{store: s, key: key, sample: sample, protection: r}, nil
}

// Next returns the next complete payload. A clean false can be retried after
// another version is written. Returned values do not alias the store.
func (it *VersionIter) Next(ctx context.Context) (Version, bool) {
	if it == nil {
		return Version{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.closed || it.err != nil || ctx.Err() != nil {
		return Version{}, false
	}
	row, err := it.store.DB.NextOrderedVersion(ctx, it.key, it.cursor)
	if errors.Is(err, sql.ErrNoRows) || ctx.Err() != nil {
		return Version{}, false
	}
	if err != nil {
		it.err = fmt.Errorf("store: read versions for %q: %w", it.key, err)
		return Version{}, false
	}
	dest := it.store.payloadDest(allocLike(it.sample))
	if err := json.Unmarshal(row.DataJSON, dest); err != nil {
		it.err = fmt.Errorf("store: decode version %q: %w", row.DataID, err)
		return Version{}, false
	}
	if err := it.protection.Advance(ctx, row.Sequence); err != nil {
		if ctx.Err() == nil {
			it.err = err
		}
		return Version{}, false
	}
	it.cursor = row.Sequence
	return Version{StoreID: row.DataID, JobID: row.JobID, Value: unwrap(dest)}, true
}

func (it *VersionIter) Err() error {
	if it == nil {
		return errors.New("store: nil version iterator")
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	if it.closed {
		return ErrClosed
	}
	return it.err
}

func (it *VersionIter) Close() error {
	if it == nil {
		return errors.New("store: nil version iterator")
	}
	it.mu.Lock()
	defer it.mu.Unlock()
	if !it.closed {
		it.closed = true
		return it.protection.Close()
	}
	return nil
}
