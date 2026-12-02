package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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
	raw        bool
	decodeType reflect.Type
	cursor     int64
	protection *database.VersionRange

	mu     sync.Mutex
	closed bool
	err    error
}

// OpenVersionIter opens a live iterator over all retained versions of key.
func (s *Store) OpenVersionIter(key string) (*VersionIter, error) {
	return s.openVersionIter(key, nil)
}

func (s *Store) openVersionIter(key string, decodeType reflect.Type) (*VersionIter, error) {
	if s == nil {
		return nil, errors.New("store: nil store")
	}
	if key == "" {
		return nil, errors.New("store: version iterator requires a key")
	}
	if err := s.requireLive(key); err != nil {
		return nil, err
	}
	meta, err := s.GetMeta(key)
	if err != nil {
		return nil, err
	}
	sample, ok := s.GetCache(key)
	if !meta.Raw && (!ok || sample == nil) {
		return nil, fmt.Errorf("store: no cached object for %q", key)
	}
	t := decodeType
	if t == nil && !meta.Raw {
		t, err = s.registeredPayloadType(key)
		if err != nil {
			return nil, err
		}
	} else if t == nil && sample != nil {
		t = reflect.TypeOf(sample)
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
	}
	if err := validateIteratorDataType(t); err != nil {
		return nil, fmt.Errorf("store: version iterator for %q: %w", key, err)
	}
	r, err := s.DB.OpenVersionRange(key, 0)
	if err != nil {
		return nil, err
	}
	return &VersionIter{store: s, key: key, sample: sample, raw: meta.Raw, protection: r}, nil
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
	dest := allocLike(it.sample)
	if it.decodeType != nil {
		dest = reflect.New(it.decodeType).Interface()
	} else if !it.raw {
		t, err := it.store.registeredPayloadType(it.key)
		if err != nil {
			it.err = err
			return Version{}, false
		}
		dest = reflect.New(t).Interface()
	}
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
	value := unwrap(dest)
	if !it.raw || it.decodeType != nil {
		value = reflect.ValueOf(dest).Elem().Interface()
	}
	return Version{StoreID: row.DataID, JobID: row.JobID, Value: value}, true
}

// TypedVersion contains one complete payload of type T.
type TypedVersion[T any] struct {
	StoreID string
	JobID   string
	Value   T
}

// TypedVersionIter returns complete versions using a caller-specified type.
type TypedVersionIter[T any] struct {
	iter *VersionIter
}

// OpenTypedVersionIter opens a typed live iterator. For raw data, T is the
// reader's chosen JSON decoding target.
func OpenTypedVersionIter[T any](s *Store, key string) (*TypedVersionIter[T], error) {
	t := reflect.TypeFor[T]()
	it, err := s.openVersionIter(key, t)
	if err != nil {
		return nil, err
	}
	if !it.raw {
		expected, err := s.registeredPayloadType(key)
		if err != nil {
			return nil, errors.Join(err, it.Close())
		}
		if t != expected {
			return nil, errors.Join(fmt.Errorf("store: iterator for %q has payload type %s, not %s", key, expected, t), it.Close())
		}
	}
	it.decodeType = t
	return &TypedVersionIter[T]{iter: it}, nil
}

func (it *TypedVersionIter[T]) Next(ctx context.Context) (TypedVersion[T], bool) {
	var zero TypedVersion[T]
	if it == nil {
		return zero, false
	}
	version, ok := it.iter.Next(ctx)
	if !ok {
		return zero, false
	}
	var value T
	if version.Value != nil {
		value = version.Value.(T)
	}
	return TypedVersion[T]{StoreID: version.StoreID, JobID: version.JobID, Value: value}, true
}

func (it *TypedVersionIter[T]) Err() error {
	if it == nil {
		return errors.New("store: nil typed version iterator")
	}
	return it.iter.Err()
}

func (it *TypedVersionIter[T]) Close() error {
	if it == nil {
		return errors.New("store: nil typed version iterator")
	}
	return it.iter.Close()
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
