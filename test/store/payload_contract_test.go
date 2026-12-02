package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cfjello/go-store/pkg/store"
	"github.com/cfjello/go-store/pkg/types"
)

type nestedPayload struct {
	Data string `json:"data"`
	Name string `json:"name"`
}

type privateObject struct {
	data nestedPayload
	err  error
}

func (o *privateObject) Get() nestedPayload { return o.data }
func (o *privateObject) Set(v nestedPayload) error {
	if o.err != nil {
		return o.err
	}
	o.data = v
	return nil
}
func (o *privateObject) Upd() error { return nil }

type wrongPayloadObject struct{ data string }

func (o *wrongPayloadObject) Get() string        { return o.data }
func (o *wrongPayloadObject) Set(v string) error { o.data = v; return nil }

type badUpdater struct{ wrongPayloadObject }

func (o *badUpdater) Upd() bool { return true }

type rawDocument struct {
	Data  nestedPayload `json:"data"`
	Other string        `json:"other"`
}

func TestTypedPayloadRoundTripAndRebind(t *testing.T) {
	key := keyOf(t)
	s := store.New(testStore.DB, false)
	first := nestedPayload{Data: "nested", Name: "first"}
	obj := &privateObject{data: first}
	if _, err := s.Register(types.RegisterArgs{Key: key, Object: obj, Init: true}); err != nil {
		t.Fatal(err)
	}
	next := nestedPayload{Data: "next", Name: "second"}
	if _, err := s.Set(types.SetArgs{Key: key, Object: next}); err != nil {
		t.Fatal(err)
	}
	target := &privateObject{}
	if _, err := s.Get("", key, target); err != nil || target.Get() != next {
		t.Fatalf("get = %+v, error %v", target.Get(), err)
	}
	ids, err := s.DB.ListVersions(key, 10, "")
	if err != nil || len(ids) != 2 {
		t.Fatalf("Get unexpectedly changed versions: %v, error %v", ids, err)
	}
	it, err := s.OpenVersionIter(key)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for _, want := range []nestedPayload{first, next} {
		version, ok := it.Next(context.Background())
		if !ok || version.Value != want {
			t.Fatalf("version = %+v, ok %v, error %v; want %+v", version, ok, it.Err(), want)
		}
	}
	typed, err := store.OpenTypedVersionIter[nestedPayload](s, key)
	if err != nil {
		t.Fatal(err)
	}
	defer typed.Close()
	if version, ok := typed.Next(context.Background()); !ok || version.Value != first {
		t.Fatalf("typed version = %+v, error %v", version, typed.Err())
	}
	if _, err := store.OpenTypedVersionIter[string](s, key); err == nil {
		t.Fatal("typed iterator accepted a mismatched type")
	}
	if value, err := store.GetTyped[nestedPayload](s, "", key); err != nil || value != next {
		t.Fatalf("typed get = %+v, error %v", value, err)
	}
	legacy, err := s.GetMeta(key)
	if err != nil {
		t.Fatal(err)
	}
	legacy.TypeID = ""
	if !s.SetMeta(key, legacy) {
		t.Fatal("failed to simulate legacy metadata")
	}
	reopened := store.New(testStore.DB, false)
	if _, err := reopened.Get("", key, &nestedPayload{}); err == nil {
		t.Fatal("typed read succeeded before binding")
	}
	if err := reopened.Bind(key, &privateObject{}); err != nil {
		t.Fatal(err)
	}
	meta, err := reopened.GetMeta(key)
	if err != nil || meta.TypeID == "" || !meta.Init {
		t.Fatalf("migrated metadata = %+v, error %v", meta, err)
	}
	if err := reopened.BindRaw(key, nil); err == nil {
		t.Fatal("typed metadata was converted to raw")
	}
	if err := reopened.Bind(key, &wrongPayloadObject{}); err == nil {
		t.Fatal("bind accepted a mismatched payload")
	}
	var result nestedPayload
	if _, err := reopened.Get("", key, &result); err != nil || result != next {
		t.Fatalf("rebound get = %+v, error %v", result, err)
	}
}

func TestBindRawMigratesLegacyMetadata(t *testing.T) {
	key := keyOf(t)
	s := store.New(testStore.DB, false)
	if _, err := s.RegisterRaw(types.RegisterArgs{
		Key: key, Object: map[string]any{"value": "kept"}, Init: true,
		Retention: &types.RetentionConfig{MaxVersions: 2},
	}); err != nil {
		t.Fatal(err)
	}
	meta, err := s.GetMeta(key)
	if err != nil {
		t.Fatal(err)
	}
	meta.Raw = false
	if !s.SetMeta(key, meta) {
		t.Fatal("failed to simulate legacy metadata")
	}
	reopened := store.New(testStore.DB, false)
	if err := reopened.BindRaw(key, nil); err != nil {
		t.Fatal(err)
	}
	meta, err = reopened.GetMeta(key)
	if err != nil || !meta.Raw || !meta.Fixed || !meta.Init || meta.Retention == nil || meta.Retention.MaxVersions != 2 {
		t.Fatalf("migrated raw metadata = %+v, error %v", meta, err)
	}
	value, err := store.GetTyped[map[string]any](reopened, "", key)
	if err != nil || value["value"] != "kept" {
		t.Fatalf("migrated payload = %v, error %v", value, err)
	}
}

func TestTypedPayloadRejectsMismatchAndSetterFailure(t *testing.T) {
	key := keyOf(t)
	s := store.New(testStore.DB, false)
	if _, err := s.Register(types.RegisterArgs{Key: key, Object: &privateObject{}, Init: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(types.SetArgs{Key: key, Object: "wrong", Check: types.CheckSkip, AlwaysRun: types.Ptr(true)}); err == nil {
		t.Fatal("set accepted a mismatched payload")
	}
	meta, err := s.GetMeta(key)
	if err != nil || meta.AlwaysRun {
		t.Fatalf("failed set changed metadata: %+v, error %v", meta, err)
	}
	if s.Publish(types.SetArgs{Key: key, Object: "wrong"}) {
		t.Fatal("publish accepted a mismatched payload")
	}
	if _, err := s.Register(types.RegisterArgs{Key: key, Object: &wrongPayloadObject{}}); err == nil {
		t.Fatal("re-register accepted a different payload type")
	}
	if _, err := s.Get("", key, new(string)); err == nil {
		t.Fatal("get accepted a mismatched destination")
	}
	want := errors.New("setter failed")
	if _, err := s.Get("", key, &privateObject{err: want}); !errors.Is(err, want) {
		t.Fatalf("setter error = %v", err)
	}
}

func TestSetUpdatesFlagsWhenValidationIsSkipped(t *testing.T) {
	key := keyOf(t)
	s := store.New(testStore.DB, false)
	if _, err := s.Register(types.RegisterArgs{Key: key, Object: &privateObject{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(types.SetArgs{
		Key: key, Object: nestedPayload{Name: "value"}, Check: types.CheckSkip,
		Fixed: types.Ptr(true), AlwaysRun: types.Ptr(true),
	}); err != nil {
		t.Fatal(err)
	}
	meta, err := s.GetMeta(key)
	if err != nil || !meta.Fixed || !meta.AlwaysRun {
		t.Fatalf("metadata = %+v, error %v", meta, err)
	}
}

func TestRawPayloadPreservesDataKeysAndChecksStoreID(t *testing.T) {
	s := store.New(testStore.DB, false)
	key := keyOf(t)
	payload := map[string]any{"data": map[string]any{"data": "value"}, "other": "kept"}
	if _, err := s.RegisterRaw(types.RegisterArgs{Key: key, Object: payload, Init: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Register(types.RegisterArgs{Key: key, Object: &privateObject{}}); err == nil {
		t.Fatal("re-register converted a raw payload to a typed payload")
	}
	id, err := s.GetCurrStoreID(key)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if _, err := s.Get(id, key, &result); err != nil || result["other"] != "kept" {
		t.Fatalf("raw payload = %#v, error %v", result, err)
	}
	if _, err := s.Get(id, key+"-wrong", &result); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Fatalf("wrong key error = %v", err)
	}
	it, err := s.OpenVersionIter(key)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	version, ok := it.Next(context.Background())
	if !ok || version.Value.(map[string]any)["other"] != "kept" {
		t.Fatalf("raw version = %+v, error %v", version, it.Err())
	}
	typed, err := store.OpenTypedVersionIter[map[string]any](s, key)
	if err != nil {
		t.Fatal(err)
	}
	defer typed.Close()
	if version, ok := typed.Next(context.Background()); !ok || version.Value["other"] != "kept" {
		t.Fatalf("typed raw version = %+v, error %v", version, typed.Err())
	}
	reopened := store.New(testStore.DB, false)
	doc, err := store.GetTyped[rawDocument](reopened, id, key)
	if err != nil || doc.Other != "kept" || doc.Data.Data != "value" {
		t.Fatalf("raw typed get after reopen = %+v, error %v", doc, err)
	}
	rawIter, err := store.OpenTypedVersionIter[rawDocument](reopened, key)
	if err != nil {
		t.Fatal(err)
	}
	defer rawIter.Close()
	if version, ok := rawIter.Next(context.Background()); !ok || version.Value != doc {
		t.Fatalf("raw typed version after reopen = %+v, error %v", version, rawIter.Err())
	}
}

func TestRegisterRejectsMissingPayloadMethods(t *testing.T) {
	if _, err := testStore.Register(types.RegisterArgs{Key: keyOf(t), Object: &struct{}{}}); err == nil {
		t.Fatal("register accepted an object without typed accessors")
	}
	if _, err := testStore.Register(types.RegisterArgs{Key: keyOf(t) + "-upd", Object: &badUpdater{}}); err == nil {
		t.Fatal("register accepted an update method that does not return error")
	}
}
