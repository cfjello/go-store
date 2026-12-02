package store_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cfjello/go-store/pkg/store"
	"github.com/cfjello/go-store/pkg/types"
)

var codecCalls atomic.Int32

type iteratorCustomJSON struct {
	Value int
}

func (v *iteratorCustomJSON) UnmarshalJSON([]byte) error {
	codecCalls.Add(1)
	return nil
}

type iteratorCodecPayload struct {
	Items []iteratorCustomJSON
}

type iteratorCodecObject struct{ data iteratorCodecPayload }

func (o *iteratorCodecObject) Get() iteratorCodecPayload        { return o.data }
func (o *iteratorCodecObject) Set(v iteratorCodecPayload) error { o.data = v; return nil }

func TestIteratorsRejectCustomCodecs(t *testing.T) {
	key := keyOf(t)
	obj := &iteratorCodecObject{data: iteratorCodecPayload{Items: []iteratorCustomJSON{{Value: 1}}}}
	if _, err := testStore.Register(types.RegisterArgs{Key: key, Object: obj, Init: true}); err != nil {
		t.Fatal(err)
	}
	codecCalls.Store(0)
	if _, err := testStore.OpenIter(store.OpenOpts{Key: key}); err == nil || !strings.Contains(err.Error(), "custom JSON or text codec") {
		t.Fatalf("OpenIter error = %v", err)
	}
	if _, err := testStore.OpenVersionIter(key); err == nil || !strings.Contains(err.Error(), "custom JSON or text codec") {
		t.Fatalf("OpenVersionIter error = %v", err)
	}
	if codecCalls.Load() != 0 {
		t.Fatal("custom decoder ran before validation")
	}

	rawKey := key + "-raw"
	if _, err := testStore.RegisterRaw(types.RegisterArgs{Key: rawKey, Object: "2020-01-01T00:00:00Z", Init: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenTypedVersionIter[time.Time](testStore, rawKey); err == nil || !strings.Contains(err.Error(), "custom JSON or text codec") {
		t.Fatalf("typed version iterator error = %v", err)
	}
}

type iteratorNestedItem struct {
	Values map[string][]int
}

func TestIteratorDecodesIndependentJSONElements(t *testing.T) {
	key := keyOf(t)
	shared := map[string][]int{"numbers": {1}}
	items := []iteratorNestedItem{{Values: shared}, {Values: shared}}
	if _, err := testStore.RegisterRaw(types.RegisterArgs{Key: key, Object: items, Init: true}); err != nil {
		t.Fatal(err)
	}
	it, err := testStore.OpenIter(store.OpenOpts{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	first, ok := it.Next(context.Background())
	if !ok {
		t.Fatal(it.Err())
	}
	second, ok := it.Next(context.Background())
	if !ok {
		t.Fatal(it.Err())
	}
	first.Value.(iteratorNestedItem).Values["numbers"][0] = 9
	if got := second.Value.(iteratorNestedItem).Values["numbers"][0]; got != 1 {
		t.Fatalf("second element was mutated: %d", got)
	}
	if shared["numbers"][0] != 1 {
		t.Fatal("cached source was mutated")
	}
}
