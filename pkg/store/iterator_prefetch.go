package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type iterPrefetch struct {
	percent   int
	ctx       context.Context
	cancel    context.CancelFunc
	closed    chan struct{}
	closeDone chan struct{}
	closeErr  error
	fetch     *iterFetch
}

type iterFetch struct {
	done      chan struct{}
	result    *iterBatch
	err       error
	cancelled bool
}

type iterBatch struct {
	storeID string
	cursor  int64
	elems   []any
	release func()
	end     bool
}

func (it *Iter) maybePrefetchLocked(ctx context.Context, percent int) {
	remaining := len(it.elems) - it.pos
	threshold := (len(it.elems)/100)*percent + ((len(it.elems)%100)*percent+99)/100
	if remaining <= threshold {
		it.startPrefetchLocked(ctx)
	}
}

func (it *Iter) closePrefetched() error {
	it.mu.Lock()
	p := it.prefetch
	if it.closed {
		it.mu.Unlock()
		<-p.closeDone
		return p.closeErr
	}
	it.closed = true
	it.err = ErrClosed
	p.cancel()
	close(p.closed)
	fetch := p.fetch
	it.mu.Unlock()
	if fetch != nil {
		<-fetch.done
	}
	it.mu.Lock()
	if fetch != nil && fetch.result != nil {
		fetch.result.release()
		fetch.result = nil
	}
	if it.releaseVersion != nil {
		it.releaseVersion()
		it.releaseVersion = nil
	}
	if it.versionRange != nil {
		p.closeErr = it.versionRange.Close()
		it.versionRange = nil
	}
	close(p.closeDone)
	it.mu.Unlock()
	return p.closeErr
}

func (it *Iter) startPrefetchLocked(caller context.Context) {
	p := it.prefetch
	if p.fetch != nil || !it.restock || it.closed {
		return
	}
	fetch := &iterFetch{done: make(chan struct{})}
	p.fetch = fetch
	cursor, storeID := it.cursor, it.storeID
	parent := caller
	if p.percent != 0 {
		parent = context.WithoutCancel(caller)
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(p.ctx, cancel)
	go func() {
		defer cancel()
		defer stop()
		batch, err := it.fetchBatch(ctx, cursor, storeID)
		it.mu.Lock()
		if it.closed && batch != nil {
			batch.release()
			batch = nil
		}
		fetch.result, fetch.err, fetch.cancelled = batch, err, ctx.Err() != nil
		close(fetch.done)
		it.mu.Unlock()
	}()
}

func (it *Iter) nextPrefetched(ctx context.Context) (Element, bool) {
	it.mu.Lock()
	for {
		if it.closed || it.err != nil {
			it.mu.Unlock()
			return Element{}, false
		}
		if it.pos < len(it.elems) {
			el := Element{Value: it.elems[it.pos], Local: it.pos, Overall: it.yielded, StoreID: it.storeID}
			it.pos++
			it.yielded++
			if percent := it.prefetch.percent; percent != 0 {
				it.maybePrefetchLocked(ctx, percent)
			}
			it.mu.Unlock()
			return el, true
		}
		if !it.restock || ctx.Err() != nil {
			it.mu.Unlock()
			return Element{}, false
		}
		it.startPrefetchLocked(ctx)
		fetch := it.prefetch.fetch
		it.mu.Unlock()
		select {
		case <-ctx.Done():
			return Element{}, false
		case <-it.prefetch.closed:
			return Element{}, false
		case <-fetch.done:
		}
		it.mu.Lock()
		if it.closed {
			it.mu.Unlock()
			return Element{}, false
		}
		// Another caller may already have switched batches.
		if it.prefetch.fetch != fetch {
			continue
		}
		if fetch.err != nil {
			it.prefetch.fetch = nil
			if fetch.cancelled && (errors.Is(fetch.err, context.Canceled) || errors.Is(fetch.err, context.DeadlineExceeded)) {
				if ctx.Err() != nil {
					it.mu.Unlock()
					return Element{}, false
				}
				continue
			}
			if errors.Is(fetch.err, errRestockDone) {
				it.restock = false
				if it.versionRange != nil {
					it.err = it.versionRange.Close()
					it.versionRange = nil
				}
			} else {
				it.err = fetch.err
			}
			it.mu.Unlock()
			return Element{}, false
		}
		batch := fetch.result
		if err := it.versionRange.Advance(ctx, batch.cursor); err != nil {
			if ctx.Err() == nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)) {
				it.err = err
				batch.release()
				it.prefetch.fetch = nil
			}
			it.mu.Unlock()
			return Element{}, false
		}
		it.prefetch.fetch = nil
		it.releaseVersion()
		it.releaseVersion = batch.release
		it.storeID, it.cursor, it.elems, it.pos = batch.storeID, batch.cursor, batch.elems, 0
		if batch.end {
			it.restock = false
			if err := it.versionRange.Close(); err != nil {
				it.err = err
			}
			it.versionRange = nil
		}
	}
}

func (it *Iter) fetchBatch(ctx context.Context, cursor int64, storeID string) (*iterBatch, error) {
	row, err := it.store.DB.NextOrderedVersion(ctx, it.key, cursor)
	if errors.Is(err, sql.ErrNoRows) {
		result, hasResult, jobErr := it.store.JobService().Restock(ctx, it.key, cursor)
		if jobErr != nil {
			return nil, jobErr
		}
		row, err = it.store.DB.NextOrderedVersion(ctx, it.key, cursor)
		if errors.Is(err, sql.ErrNoRows) {
			if hasResult && result == storeID {
				return nil, fmt.Errorf("store: iterator %q: %w", it.key, ErrRestock)
			}
			if hasResult && result != "" {
				return nil, fmt.Errorf("store: restock for %q returned %q without creating a newer version", it.key, result)
			}
			return nil, errRestockDone
		}
	}
	if err != nil {
		return nil, fmt.Errorf("store: find continuation for %q: %w", it.key, err)
	}
	_, release, err := it.store.DB.PinVersion(it.key, row.DataID)
	if err != nil {
		return nil, err
	}
	elems, err := it.store.loadElems(it.key, row.DataID)
	if err != nil {
		release()
		return nil, err
	}
	batch := &iterBatch{storeID: row.DataID, cursor: row.Sequence, elems: elems, release: release}
	if len(elems) == 0 {
		_, err := it.store.DB.NextOrderedVersion(ctx, it.key, row.Sequence)
		if errors.Is(err, sql.ErrNoRows) {
			batch.end = true
		} else if err != nil {
			release()
			return nil, err
		}
	}
	return batch, nil
}
