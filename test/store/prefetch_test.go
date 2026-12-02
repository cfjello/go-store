package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cfjello/go-store/pkg/store"
	"github.com/cfjello/go-store/pkg/types"
)

type prefetchSource struct {
	data    []int
	store   *store.Store
	key     string
	started chan struct{}
	release chan struct{}
	done    chan struct{}
	err     error
	calls   atomic.Int32
}

func (s *prefetchSource) Get() []int        { return s.data }
func (s *prefetchSource) Set(v []int) error { s.data = v; return nil }
func (s *prefetchSource) Upd() error {
	if s.calls.Add(1) != 1 {
		return nil
	}
	close(s.started)
	<-s.release
	defer close(s.done)
	if s.err != nil {
		return s.err
	}
	_, err := s.store.Set(types.SetArgs{Key: s.key, Object: []int{5, 6}})
	return err
}

func newPrefetchSource(t *testing.T, itemErr error, percent int) (*prefetchSource, *store.Iter, func()) {
	t.Helper()
	key := keyOf(t)
	source := &prefetchSource{
		data: []int{1, 2, 3, 4}, store: testStore, key: key,
		started: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{}), err: itemErr,
	}
	if _, err := testStore.Register(types.RegisterArgs{Key: key, Object: source, Init: true}); err != nil {
		t.Fatal(err)
	}
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true, PrefetchPercent: percent})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() { once.Do(func() { close(source.release) }) }
	t.Cleanup(func() { release(); _ = it.Close() })
	return source, it, release
}

func awaitPrefetch(t *testing.T, source *prefetchSource, it *store.Iter) {
	t.Helper()
	for i := 1; i <= 2; i++ {
		el, ok := it.Next(context.Background())
		if !ok || el.Value != i {
			t.Fatalf("initial element = %+v, ok %v, error %v", el, ok, it.Err())
		}
	}
	select {
	case <-source.started:
	case <-time.After(5 * time.Second):
		t.Fatal("prefetch did not start at threshold")
	}
}

func TestPrefetchKeepsCurrentBatchAvailable(t *testing.T) {
	source, it, release := newPrefetchSource(t, nil, 50)
	awaitPrefetch(t, source, it)
	for i := 3; i <= 4; i++ {
		el, ok := it.Next(context.Background())
		if !ok || el.Value != i {
			t.Fatalf("buffered element = %+v, ok %v", el, ok)
		}
	}
	type result struct {
		el store.Element
		ok bool
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() { el, ok := it.Next(context.Background()); results <- result{el, ok} }()
	}
	select {
	case r := <-results:
		t.Fatalf("reader returned before next batch: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	seen := map[int]bool{}
	for i := 0; i < 2; i++ {
		select {
		case r := <-results:
			if !r.ok {
				t.Fatalf("next batch failed: %v", it.Err())
			}
			seen[r.el.Value.(int)] = true
			if r.el.StoreID == "" || r.el.Local < 0 || r.el.Local > 1 {
				t.Fatalf("invalid next-batch element: %+v", r.el)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("waiting reader did not resume")
		}
	}
	if len(seen) != 2 || !seen[5] || !seen[6] || it.Count() != 6 {
		t.Fatalf("next batch = %v, count = %d", seen, it.Count())
	}
}

func TestPrefetchDefersErrorUntilBatchExhausted(t *testing.T) {
	source, it, release := newPrefetchSource(t, errors.New("page failed"), 50)
	awaitPrefetch(t, source, it)
	release()
	<-source.done
	for i := 3; i <= 4; i++ {
		el, ok := it.Next(context.Background())
		if !ok || el.Value != i || it.Err() != nil {
			t.Fatalf("buffered element = %+v, ok %v, error %v", el, ok, it.Err())
		}
	}
	if _, ok := it.Next(context.Background()); ok || it.Err() == nil || !strings.Contains(it.Err().Error(), "page failed") {
		t.Fatalf("expected deferred page error, got %v", it.Err())
	}
}

func TestPrefetchWaiterCancellationAndClose(t *testing.T) {
	source, it, release := newPrefetchSource(t, nil, 50)
	awaitPrefetch(t, source, it)
	it.Next(context.Background())
	it.Next(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	waiter := make(chan bool, 1)
	go func() { _, ok := it.Next(ctx); waiter <- ok }()
	cancel()
	select {
	case ok := <-waiter:
		if ok || it.Err() != nil {
			t.Fatalf("cancelled waiter: ok=%v err=%v", ok, it.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled waiter remained blocked")
	}
	waiter = make(chan bool, 1)
	go func() { _, ok := it.Next(context.Background()); waiter <- ok }()
	closed := make(chan error, 1)
	go func() { closed <- it.Close() }()
	select {
	case ok := <-waiter:
		if ok {
			t.Fatal("closed iterator yielded a value")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close did not wake waiting reader")
	}
	release()
	<-source.done
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close did not finish after the source stopped")
	}
}

func TestPrefetchOptions(t *testing.T) {
	for _, opts := range []store.OpenOpts{
		{PrefetchPercent: -1}, {PrefetchPercent: 101}, {PrefetchPercent: 50},
	} {
		if _, err := testStore.OpenIter(opts); err == nil {
			t.Fatalf("accepted invalid options: %+v", opts)
		}
	}
}

func TestRestockDoesNotHoldIteratorMutex(t *testing.T) {
	source, it, release := newPrefetchSource(t, nil, 0)
	for i := 0; i < 4; i++ {
		if _, ok := it.Next(context.Background()); !ok {
			t.Fatal("initial batch ended early")
		}
	}
	waiter := make(chan bool, 1)
	go func() { _, ok := it.Next(context.Background()); waiter <- ok }()
	select {
	case <-source.started:
	case <-time.After(5 * time.Second):
		t.Fatal("restock did not start")
	}
	count := make(chan int, 1)
	go func() { count <- it.Count() }()
	select {
	case got := <-count:
		if got != 4 {
			t.Fatalf("count = %d", got)
		}
	case <-time.After(time.Second):
		t.Fatal("restock held the iterator mutex")
	}
	closed := make(chan error, 1)
	go func() { closed <- it.Close() }()
	select {
	case ok := <-waiter:
		if ok {
			t.Fatal("closed iterator yielded a value")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close did not wake the waiter")
	}
	release()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close did not finish")
	}
}

func TestRestockRetriesAfterInitiatingWaiterCancels(t *testing.T) {
	source, it, release := newPrefetchSource(t, nil, 0)
	for i := 0; i < 4; i++ {
		if _, ok := it.Next(context.Background()); !ok {
			t.Fatal("initial batch ended early")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan bool, 1)
	go func() { _, ok := it.Next(ctx); first <- ok }()
	select {
	case <-source.started:
	case <-time.After(5 * time.Second):
		t.Fatal("restock did not start")
	}
	second := make(chan int, 1)
	go func() {
		el, ok := it.Next(context.Background())
		if !ok {
			second <- -1
			return
		}
		second <- el.Value.(int)
	}()
	cancel()
	select {
	case ok := <-first:
		if ok {
			t.Fatal("cancelled caller received an element")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled caller did not wake")
	}
	release()
	select {
	case got := <-second:
		if got != 5 {
			t.Fatalf("remaining caller received %d, iterator error %v", got, it.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("remaining caller did not resume")
	}
}

func TestPrefetchProtectsCurrentAndNextVersion(t *testing.T) {
	key := keyOf(t)
	source := &prefetchSource{
		data: []int{1, 2, 3, 4}, store: testStore, key: key,
		started: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{}),
	}
	if _, err := testStore.Register(types.RegisterArgs{
		Key: key, Object: source, Init: true, Retention: &types.RetentionConfig{MaxVersions: 1},
	}); err != nil {
		t.Fatal(err)
	}
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true, PrefetchPercent: 50})
	if err != nil {
		t.Fatal(err)
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(source.release) }) }
	t.Cleanup(func() { release(); _ = it.Close() })
	awaitPrefetch(t, source, it)
	release()
	<-source.done
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 10, "")
	if err != nil || len(ids) != 2 {
		t.Fatalf("versions during prefetch = %v, error %v", ids, err)
	}
	if err := it.Close(); err != nil {
		t.Fatal(err)
	}
	testStore.DB.WaitRetention()
	ids, err = testStore.DB.ListVersions(key, 10, "")
	if err != nil || len(ids) != 1 {
		t.Fatalf("versions after close = %v, error %v", ids, err)
	}
}
