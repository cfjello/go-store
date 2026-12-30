package store_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cfjello/go-store/pkg/store"
	"github.com/cfjello/go-store/pkg/types"
)

var testStore *store.Store

func TestMain(m *testing.M) {
	if os.Getenv("GO_STORE_ATTACHED_RETENTION_HELPER") == "1" {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "go-store-iter-*")
	if err != nil {
		panic(err)
	}
	// In-memory main database with the temp file attached as persist layer.
	os.Setenv("SQLITE_DB_URL", ":memory:")
	os.Setenv("SQLITE_ATTACH_URL", "file:"+filepath.Join(dir, "test.db"))
	os.Setenv("FILE_DB_ALIAS", "persist")
	testStore = store.New(nil, true)
	code := m.Run()
	if testStore != nil && testStore.DB != nil {
		_ = testStore.DB.Close()
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestAttachedRetentionProcessHelper(t *testing.T) {
	if os.Getenv("GO_STORE_ATTACHED_RETENTION_HELPER") != "1" {
		t.Skip("subprocess helper")
	}
	s := store.New(nil, false)
	release, err := s.PinVersion(os.Getenv("GO_STORE_RETENTION_KEY"), os.Getenv("GO_STORE_RETENTION_ID"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("READY")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	release()
	if err := s.DB.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionAcrossAttachedProcesses(t *testing.T) {
	key := keyOf(t)
	if _, err := testStore.RegisterRaw(types.RegisterArgs{
		Key: key, Object: "v", Retention: &types.RetentionConfig{MaxVersions: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if !testStore.Publish(types.SetArgs{Key: key, Object: "old"}) {
		t.Fatal("publish old")
	}
	oldID, err := testStore.GetCurrStoreID(key)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestAttachedRetentionProcessHelper$")
	cmd.Env = append(os.Environ(), "GO_STORE_ATTACHED_RETENTION_HELPER=1",
		"GO_STORE_RETENTION_KEY="+key, "GO_STORE_RETENTION_ID="+oldID)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	var waitErr error
	wait := func() {
		once.Do(func() {
			_, _ = fmt.Fprintln(stdin)
			_ = stdin.Close()
			waitErr = cmd.Wait()
		})
	}
	t.Cleanup(wait)
	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		ready <- line
	}()
	select {
	case line := <-ready:
		if line != "READY\n" {
			t.Fatalf("helper output = %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("helper did not pin the attached version")
	}
	for i := 0; i < 3; i++ {
		if !testStore.Publish(types.SetArgs{Key: key, Object: "new"}) {
			t.Fatal("publish new")
		}
	}
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 10, "")
	if err != nil || len(ids) != 2 {
		t.Fatalf("attached versions while pinned = %v, error %v", ids, err)
	}
	wait()
	if waitErr != nil {
		t.Fatal(waitErr)
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		ids, err = testStore.DB.ListVersions(key, 10, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("attached cleanup did not retry: %v", ids)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func keyOf(t *testing.T) string {
	t.Helper()
	return strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
}

func TestRetentionProtectsIteratorAndPrunesPublishedCopies(t *testing.T) {
	key := keyOf(t)
	if _, err := testStore.RegisterRaw(types.RegisterArgs{
		Key: key, Object: []string{"old"}, Init: true,
		Retention: &types.RetentionConfig{MaxVersions: 2},
	}); err != nil {
		t.Fatal(err)
	}
	oldID, err := testStore.GetCurrStoreID(key)
	if err != nil {
		t.Fatal(err)
	}
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, StoreID: oldID})
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for i := 0; i < 4; i++ {
		if !testStore.Publish(types.SetArgs{Key: key, Object: []string{strconv.Itoa(i)}}) {
			t.Fatal("publish failed")
		}
	}
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 20, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 {
		t.Fatalf("versions while pinned = %v, want two newest plus pinned", ids)
	}
	if _, err := testStore.Get(oldID, key, new([]string)); err != nil {
		t.Fatalf("pinned version missing: %v", err)
	}
	if err := it.Close(); err != nil {
		t.Fatal(err)
	}
	testStore.DB.WaitRetention()
	ids, err = testStore.DB.ListVersions(key, 20, "")
	if err != nil || len(ids) != 2 {
		t.Fatalf("versions after close = %v, error %v; want two", ids, err)
	}
	for _, schema := range []string{"main", "persist"} {
		var count int
		err := testStore.DB.DB.QueryRow("SELECT count(*) FROM "+schema+".data WHERE meta_key = ?", key).Scan(&count)
		if err != nil || count != 2 {
			t.Fatalf("%s copies = %d, error %v; want two", schema, count, err)
		}
	}
}

func TestRetentionDefaultAndOptOut(t *testing.T) {
	key := keyOf(t)
	if _, err := testStore.RegisterRaw(types.RegisterArgs{
		Key: key, Object: "v", Retention: &types.RetentionConfig{},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 105; i++ {
		set(t, key, "v")
	}
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 200, "")
	if err != nil || len(ids) != 105 {
		t.Fatalf("empty retention config = %d versions, error %v; want no default limit", len(ids), err)
	}

	unlimited := key + "-unlimited"
	register(t, unlimited, "v", false)
	for i := 0; i < 4; i++ {
		set(t, unlimited, "v")
	}
	testStore.DB.WaitRetention()
	ids, err = testStore.DB.ListVersions(unlimited, 10, "")
	if err != nil || len(ids) != 4 {
		t.Fatalf("opted-out retention = %d versions, error %v; want 4", len(ids), err)
	}
	if _, err := testStore.RegisterRaw(types.RegisterArgs{
		Key: key + "-invalid", Object: "v", Retention: &types.RetentionConfig{MaxVersions: -1},
	}); err == nil {
		t.Fatal("negative retention must fail")
	}
}

func TestRetentionBatchesAndSharedPolicyChanges(t *testing.T) {
	key := keyOf(t)
	if _, err := testStore.RegisterRaw(types.RegisterArgs{
		Key: key, Object: "v", Retention: &types.RetentionConfig{MaxVersions: 2},
	}); err != nil {
		t.Fatal(err)
	}
	release, err := testStore.DB.HoldVersions(key)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for i := 0; i < 75; i++ {
		set(t, key, "v")
	}
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 100, "")
	if err != nil || len(ids) != 75 {
		t.Fatalf("versions during hold = %d, error %v", len(ids), err)
	}
	release()
	testStore.DB.WaitRetention()
	ids, err = testStore.DB.ListVersions(key, 100, "")
	if err != nil || len(ids) != 2 {
		t.Fatalf("versions after batch cleanup = %d, error %v", len(ids), err)
	}
	pin, err := testStore.PinVersion(key, ids[1])
	if err != nil {
		t.Fatal(err)
	}
	set(t, key, "v")
	testStore.DB.WaitRetention()
	// Simulate another process disabling the shared policy while this process
	// still has a queued retry using the previous policy.
	if _, err := testStore.DB.DB.Exec("DELETE FROM persist.retention_policies WHERE meta_key = ?", key); err != nil {
		t.Fatal(err)
	}
	pin()
	testStore.DB.WaitRetention()
	ids, err = testStore.DB.ListVersions(key, 100, "")
	if err != nil || len(ids) != 3 {
		t.Fatalf("versions after shared policy disabled = %d, error %v", len(ids), err)
	}
}

func TestThresholdSetsPreservesAndRemovesLimit(t *testing.T) {
	key := keyOf(t)
	if err := testStore.Threshold(key, 2); err == nil {
		t.Fatal("threshold on an unregistered key must fail")
	}
	register(t, key, "v", false)
	for i := 0; i < 5; i++ {
		set(t, key, "v")
	}
	if err := testStore.Threshold(key, -1); err == nil {
		t.Fatal("negative threshold must fail")
	}
	assert := func(versions, limit int) {
		t.Helper()
		testStore.DB.WaitRetention()
		ids, err := testStore.DB.ListVersions(key, 20, "")
		if err != nil || len(ids) != versions {
			t.Fatalf("versions = %v, error %v; want %d", ids, err, versions)
		}
		meta, err := testStore.GetMeta(key)
		got := 0
		if meta.Retention != nil {
			got = meta.Retention.MaxVersions
		}
		if err != nil || got != limit {
			t.Fatalf("metadata limit = %d, error %v; want %d", got, err, limit)
		}
	}
	if err := testStore.Threshold(key, 2); err != nil {
		t.Fatal(err)
	}
	assert(2, 2)
	for _, retention := range []*types.RetentionConfig{nil, {}} {
		if _, err := testStore.RegisterRaw(types.RegisterArgs{Key: key, Object: "v", Retention: retention}); err != nil {
			t.Fatal(err)
		}
		set(t, key, "v")
		assert(2, 2)
	}
	if err := testStore.Threshold(key, 0); err != nil {
		t.Fatal(err)
	}
	set(t, key, "v")
	assert(3, 0)
}

func TestPublishRequiresRegistration(t *testing.T) {
	key := keyOf(t)
	if err := testStore.DB.ConfigureRetention(key, 2); err != nil {
		t.Fatal(err)
	}
	testStore.DB.WaitRetention()
	if testStore.Publish(types.SetArgs{Key: key, Object: "v"}) {
		t.Fatal("publish of an unregistered key succeeded")
	}
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 10, "")
	if err != nil || len(ids) != 0 {
		t.Fatalf("versions = %v, error %v; want none", ids, err)
	}
}

func TestVersionIteratorLiveDetachedAndRetention(t *testing.T) {
	key := keyOf(t)
	if _, err := testStore.RegisterRaw(types.RegisterArgs{
		Key: key, Object: []string{"a"}, Init: true,
		Retention: &types.RetentionConfig{MaxVersions: 1},
	}); err != nil {
		t.Fatal(err)
	}
	it, err := testStore.OpenVersionIter(key)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for _, value := range []string{"b", "c", "d"} {
		set(t, key, []string{value})
	}
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 10, "")
	if err != nil || len(ids) != 4 {
		t.Fatalf("unread versions = %v, error %v", ids, err)
	}
	var values []string
	for i := 0; i < 4; i++ {
		version, ok := it.Next(context.Background())
		if !ok {
			t.Fatalf("version %d: %v", i, it.Err())
		}
		payload, ok := version.Value.([]string)
		if !ok || len(payload) != 1 {
			t.Fatalf("payload = %#v", version.Value)
		}
		values = append(values, payload[0])
		if i == 3 {
			payload[0] = "changed"
			var original []string
			if _, err := testStore.Get(version.StoreID, key, &original); err != nil || original[0] != "d" {
				t.Fatalf("stored payload after mutation = %v, error %v", original, err)
			}
		}
		if i == 1 {
			testStore.DB.WaitRetention()
			ids, err := testStore.DB.ListVersions(key, 10, "")
			if err != nil || len(ids) != 3 {
				t.Fatalf("versions after cursor advance = %v, error %v", ids, err)
			}
		}
	}
	if strings.Join(values, ",") != "a,b,c,d" {
		t.Fatalf("versions = %v", values)
	}
	if _, ok := it.Next(context.Background()); ok || it.Err() != nil {
		t.Fatalf("expected clean temporary exhaustion: %v", it.Err())
	}
	set(t, key, []string{"e"})
	if version, ok := it.Next(context.Background()); !ok || version.Value.([]string)[0] != "e" {
		t.Fatalf("live version = %+v, ok %v, err %v", version, ok, it.Err())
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

func TestVersionIteratorPreservesExplicitIDInsertionOrder(t *testing.T) {
	key := keyOf(t)
	register(t, key, []string{}, false)
	it, err := testStore.OpenVersionIter(key)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for _, id := range []string{key + "-z", key + "-a"} {
		if !testStore.Publish(types.SetArgs{Key: key, StoreId: id, Object: []string{id}}) {
			t.Fatalf("publish %q", id)
		}
	}
	for _, want := range []string{key + "-z", key + "-a"} {
		version, ok := it.Next(context.Background())
		if !ok || version.StoreID != want {
			t.Fatalf("version = %+v, ok %v, error %v; want %s", version, ok, it.Err(), want)
		}
	}
}

func TestVersionIteratorsProtectSlowestCursor(t *testing.T) {
	key := keyOf(t)
	if _, err := testStore.RegisterRaw(types.RegisterArgs{
		Key: key, Object: []string{"a"}, Init: true,
		Retention: &types.RetentionConfig{MaxVersions: 1},
	}); err != nil {
		t.Fatal(err)
	}
	slow, err := testStore.OpenVersionIter(key)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	fast, err := testStore.OpenVersionIter(key)
	if err != nil {
		t.Fatal(err)
	}
	defer fast.Close()
	for _, value := range []string{"b", "c", "d"} {
		set(t, key, []string{value})
	}
	for i := 0; i < 3; i++ {
		if _, ok := fast.Next(context.Background()); !ok {
			t.Fatalf("fast iterator: %v", fast.Err())
		}
	}
	for _, want := range []int{4, 3} {
		if _, ok := slow.Next(context.Background()); !ok {
			t.Fatalf("slow iterator: %v", slow.Err())
		}
		testStore.DB.WaitRetention()
		ids, err := testStore.DB.ListVersions(key, 10, "")
		if err != nil || len(ids) != want {
			t.Fatalf("retained versions = %v, error %v; want %d", ids, err, want)
		}
	}
	if err := slow.Close(); err != nil {
		t.Fatal(err)
	}
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 10, "")
	if err != nil || len(ids) != 2 {
		t.Fatalf("retained after closing slow iterator = %v, error %v", ids, err)
	}
}

func TestRetentionPreservesLatestInsertionAndCurrentExplicitID(t *testing.T) {
	key := keyOf(t)
	if _, err := testStore.RegisterRaw(types.RegisterArgs{
		Key: key, Object: []string{}, Retention: &types.RetentionConfig{MaxVersions: 1},
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{key + "-z", key + "-m", key + "-a"} {
		if !testStore.Publish(types.SetArgs{Key: key, StoreId: id, Object: []string{id}}) {
			t.Fatalf("publish %q", id)
		}
	}
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 10, "")
	if err != nil || len(ids) != 2 || ids[0] != key+"-z" || ids[1] != key+"-a" {
		t.Fatalf("retained versions = %v, error %v", ids, err)
	}
	current, err := testStore.GetCurrStoreID(key)
	if err != nil || current != key+"-z" {
		t.Fatalf("current = %q, error %v", current, err)
	}
}

func register(t *testing.T, key string, obj any, init bool) {
	t.Helper()
	args := types.RegisterArgs{Key: key, Object: obj, Init: init}
	var err error
	if _, ok := obj.(interface{ Upd() error }); ok {
		_, err = testStore.Register(args)
	} else {
		_, err = testStore.RegisterRaw(args)
	}
	if err != nil {
		t.Fatalf("register %s: %v", key, err)
	}
}

func set(t *testing.T, key string, obj any) {
	t.Helper()
	if _, err := testStore.Set(types.SetArgs{Key: key, Object: obj}); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
}

type point struct {
	X int `json:"x"`
	Y int `json:"y"`
}

func TestOpenIterRequiresKeyOrStoreID(t *testing.T) {
	if _, err := testStore.OpenIter(store.OpenOpts{}); err == nil {
		t.Fatal("expected missing key and store id to fail")
	}
	if _, err := testStore.OpenIter(store.OpenOpts{Key: "missing"}); err == nil {
		t.Fatal("expected an unregistered key to fail")
	}
}

func TestSingleValueAndCollection(t *testing.T) {
	key := keyOf(t)
	register(t, key, "solo", true)
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, JobID: "job-1"})
	if err != nil {
		t.Fatal(err)
	}
	if it.JobID() != "job-1" || it.Key() != key || it.StoreID() == "" {
		t.Fatalf("identity key=%q id=%q job=%q", it.Key(), it.StoreID(), it.JobID())
	}
	el, ok := it.Next(context.Background())
	if !ok || el.Overall != 0 || el.Local != 0 || el.Value.(string) != "solo" {
		t.Fatalf("scalar = %+v ok %v", el, ok)
	}
	if _, ok = it.Next(context.Background()); ok {
		t.Fatal("scalar yielded a second element")
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	if it.Count() != 1 {
		t.Fatalf("count = %d", it.Count())
	}

	skey := key + "-slice"
	register(t, skey, []string{"a", "b"}, true)
	sit, err := testStore.OpenIter(store.OpenOpts{Key: skey})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for {
		el, ok := sit.Next(context.Background())
		if !ok {
			break
		}
		got = append(got, el.Value.(string))
	}
	if strings.Join(got, ",") != "a,b" {
		t.Fatalf("slice = %v", got)
	}

	mkey := key + "-map"
	register(t, mkey, map[string]string{"b": "2", "a": "1"}, true)
	mit, err := testStore.OpenIter(store.OpenOpts{Key: mkey})
	if err != nil {
		t.Fatal(err)
	}
	first, ok := mit.Next(context.Background())
	if !ok || first.Value.(string) != "1" {
		t.Fatalf("first map value = %v", first.Value)
	}

	pkey := key + "-point"
	register(t, pkey, point{X: 3, Y: 4}, true)
	pit, err := testStore.OpenIter(store.OpenOpts{Key: pkey})
	if err != nil {
		t.Fatal(err)
	}
	pv, ok := pit.Next(context.Background())
	if !ok || pv.Overall != 0 || pv.Local != 0 {
		t.Fatal("expected one struct element")
	}
	if p, ok := pv.Value.(point); !ok || p.X != 3 || p.Y != 4 {
		t.Fatalf("point = %#v", pv.Value)
	}
	if _, ok = pit.Next(context.Background()); ok {
		t.Fatal("struct yielded a second element")
	}
}

func TestLatestAndExplicitStoreID(t *testing.T) {
	key := keyOf(t)
	register(t, key, []string{"old"}, true)
	firstID, err := testStore.GetCurrStoreID(key)
	if err != nil {
		t.Fatal(err)
	}
	set(t, key, []string{"new"})

	latest, err := testStore.OpenIter(store.OpenOpts{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	v, ok := latest.Next(context.Background())
	if !ok || v.Value.(string) != "new" {
		t.Fatalf("latest = %v", v.Value)
	}
	if latest.StoreID() == firstID {
		t.Fatal("empty store id did not bind the latest row")
	}

	pinned, err := testStore.OpenIter(store.OpenOpts{StoreID: firstID})
	if err != nil {
		t.Fatal(err)
	}
	if pinned.Key() != key {
		t.Fatalf("resolved key = %q", pinned.Key())
	}
	v, ok = pinned.Next(context.Background())
	if !ok || v.Value.(string) != "old" {
		t.Fatalf("pinned = %v", v.Value)
	}

	other := key + "-other"
	register(t, other, "two", true)
	otherID, err := testStore.GetCurrStoreID(other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.OpenIter(store.OpenOpts{Key: key, StoreID: otherID}); err == nil {
		t.Fatal("expected a foreign store id to be rejected")
	}
}

func TestDeletedKey(t *testing.T) {
	key := keyOf(t)
	register(t, key, "one", true)
	if !testStore.UnRegister(key) {
		t.Fatal("unregister failed")
	}
	if _, err := testStore.OpenIter(store.OpenOpts{Key: key}); err == nil {
		t.Fatal("expected a deleted key to be rejected")
	}
}

type words struct {
	Data []string `json:"data"`
}

var (
	wordStore *store.Store
	wordKey   string
	wordPages [][]string
	wordPage  int
	wordSame  bool
)

func (w *words) Get() []string        { return w.Data }
func (w *words) Set(v []string) error { w.Data = v; return nil }
func (w *words) Upd() error {
	if wordSame {
		return nil
	}
	if wordPage >= len(wordPages) {
		return nil
	}
	page := wordPages[wordPage]
	wordPage++
	if _, err := wordStore.Set(types.SetArgs{Key: wordKey, Object: page}); err != nil {
		return err
	}
	return nil
}

func TestRestockSwitchesObjectAndKeepsCounter(t *testing.T) {
	key := keyOf(t)
	wordStore = testStore
	wordKey = key
	wordPages = [][]string{{"c", "d"}}
	wordPage = 0
	wordSame = false
	t.Cleanup(func() { wordPages = nil })

	start := words{Data: []string{"a", "b"}}
	register(t, key, &start, true)
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true, JobID: "j"})
	if err != nil {
		t.Fatal(err)
	}
	firstID := it.StoreID()

	var got []string
	var idxs []int
	for {
		el, ok := it.Next(context.Background())
		if !ok {
			break
		}
		got = append(got, el.Value.(string))
		idxs = append(idxs, el.Overall)
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "a,b,c,d" {
		t.Fatalf("values = %v", got)
	}
	if ints(idxs) != "0,1,2,3" {
		t.Fatalf("indexes = %v", idxs)
	}
	if it.Count() != 4 {
		t.Fatalf("count = %d", it.Count())
	}
	if it.StoreID() == firstID {
		t.Fatal("store id did not change after restock")
	}
}

func TestRestockUsesEveryExistingContinuation(t *testing.T) {
	key := keyOf(t)
	wordStore, wordKey, wordSame = testStore, key, false
	wordPages, wordPage = [][]string{{"unexpected"}}, 0
	t.Cleanup(func() { wordPages = nil })
	start := words{Data: []string{"a"}}
	if _, err := testStore.Register(types.RegisterArgs{
		Key: key, Object: &start, Init: true,
		Retention: &types.RetentionConfig{MaxVersions: 1},
	}); err != nil {
		t.Fatal(err)
	}
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true})
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	set(t, key, []string{"b"})
	set(t, key, []string{"c"})
	testStore.DB.WaitRetention()
	ids, err := testStore.DB.ListVersions(key, 10, "")
	if err != nil || len(ids) != 3 {
		t.Fatalf("unread continuations = %v, error %v", ids, err)
	}
	var values []string
	for i := 0; i < 3; i++ {
		element, ok := it.Next(context.Background())
		if !ok {
			t.Fatalf("continuation %d: %v", i, it.Err())
		}
		values = append(values, element.Value.(string))
	}
	if err := it.Err(); err != nil || strings.Join(values, ",") != "a,b,c" {
		t.Fatalf("continuations = %v, error %v", values, err)
	}
	if wordPage != 0 {
		t.Fatal("restock created a continuation while existing versions remained")
	}
}

type restockDependency struct {
	Data  string `json:"data"`
	calls int
}

func (d *restockDependency) Get() string        { return d.Data }
func (d *restockDependency) Set(v string) error { d.Data = v; return nil }
func (d *restockDependency) Upd() error {
	d.calls++
	d.Data = "updated"
	return nil
}

type restockRoot struct {
	Data  []string `json:"data"`
	s     *store.Store
	key   string
	dep   *restockDependency
	calls int
}

func (r *restockRoot) Get() []string        { return r.Data }
func (r *restockRoot) Set(v []string) error { r.Data = v; return nil }
func (r *restockRoot) Upd() error {
	r.calls++
	if r.dep.Data != "updated" {
		return errors.New("dependency was not updated before the root")
	}
	_, err := r.s.Set(types.SetArgs{Key: r.key, Object: []string{r.dep.Data}})
	return err
}

func TestRestockRunsDirtyDependenciesAndRoot(t *testing.T) {
	key := keyOf(t)
	depKey := key + "-dependency"
	dep := &restockDependency{Data: "old"}
	root := &restockRoot{Data: []string{"first"}, s: testStore, key: key, dep: dep}
	if _, err := testStore.Register(types.RegisterArgs{Key: depKey, Object: dep, Init: true, AlwaysRun: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.Register(types.RegisterArgs{
		Key: key, Object: root, Init: true, DependsOn: types.Dependencies{DependsOn: []string{depKey}},
	}); err != nil {
		t.Fatal(err)
	}
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true})
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	if el, ok := it.Next(context.Background()); !ok || el.Value != "first" {
		t.Fatalf("first = %+v, ok %v", el, ok)
	}
	if el, ok := it.Next(context.Background()); !ok || el.Value != "updated" {
		t.Fatalf("restock = %+v, ok %v, error %v", el, ok, it.Err())
	}
	if dep.calls != 1 || root.calls != 1 {
		t.Fatalf("calls dependency=%d root=%d", dep.calls, root.calls)
	}
	nextDepKey := key + "-changed-dependency"
	nextDep := &restockDependency{Data: "old"}
	if _, err := testStore.Register(types.RegisterArgs{Key: nextDepKey, Object: nextDep, Init: true, AlwaysRun: true}); err != nil {
		t.Fatal(err)
	}
	if err := testStore.SetDeps(key, []string{nextDepKey}); err != nil {
		t.Fatal(err)
	}
	root.dep = nextDep
	if el, ok := it.Next(context.Background()); !ok || el.Value != "updated" {
		t.Fatalf("restock after dependency change = %+v, ok %v, error %v", el, ok, it.Err())
	}
	if dep.calls != 1 || nextDep.calls != 1 || root.calls != 2 {
		t.Fatalf("calls old=%d new=%d root=%d", dep.calls, nextDep.calls, root.calls)
	}
}

type concurrentRestock struct {
	Data    []string `json:"data"`
	s       *store.Store
	key     string
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (r *concurrentRestock) Get() []string        { return r.Data }
func (r *concurrentRestock) Set(v []string) error { r.Data = v; return nil }
func (r *concurrentRestock) Upd() error {
	if r.calls.Add(1) == 1 {
		close(r.started)
	}
	<-r.release
	_, err := r.s.Set(types.SetArgs{Key: r.key, Object: []string{"next"}})
	return err
}

func TestConcurrentRestockReusesCreatedVersion(t *testing.T) {
	key := keyOf(t)
	obj := &concurrentRestock{
		Data: []string{"first"}, s: testStore, key: key,
		started: make(chan struct{}), release: make(chan struct{}),
	}
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(obj.release) }) })
	register(t, key, obj, true)
	first, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for _, it := range []*store.Iter{first, second} {
		if _, ok := it.Next(context.Background()); !ok {
			t.Fatalf("missing first value: %v", it.Err())
		}
	}
	results := make(chan store.Element, 2)
	var wg sync.WaitGroup
	for _, it := range []*store.Iter{first, second} {
		wg.Add(1)
		go func(it *store.Iter) {
			defer wg.Done()
			el, ok := it.Next(context.Background())
			if ok {
				results <- el
			}
		}(it)
	}
	select {
	case <-obj.started:
	case <-time.After(5 * time.Second):
		t.Fatal("restock job did not start")
	}
	once.Do(func() { close(obj.release) })
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent restock did not finish")
	}
	close(results)
	count := 0
	for result := range results {
		if result.Value != "next" {
			t.Fatalf("restock result = %+v", result)
		}
		count++
	}
	if count != 2 || obj.calls.Load() != 1 {
		t.Fatalf("results=%d job calls=%d, errors %v and %v", count, obj.calls.Load(), first.Err(), second.Err())
	}
}

func TestRestockWaitsForClaimAndUsesExternalVersion(t *testing.T) {
	key := keyOf(t)
	wordStore, wordKey, wordSame = testStore, key, false
	wordPages, wordPage = [][]string{{"unexpected"}}, 0
	t.Cleanup(func() { wordPages = nil })
	start := words{Data: []string{"first"}}
	register(t, key, &start, true)
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true})
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	if _, ok := it.Next(context.Background()); !ok {
		t.Fatal("missing initial value")
	}
	release, acquired, err := testStore.DB.TryRestockClaim(context.Background(), key)
	if err != nil || !acquired {
		t.Fatalf("claim acquired=%v error=%v", acquired, err)
	}
	defer release()
	type result struct {
		element store.Element
		ok      bool
	}
	results := make(chan result, 1)
	go func() {
		el, ok := it.Next(context.Background())
		results <- result{el, ok}
	}()
	select {
	case got := <-results:
		t.Fatalf("restock completed while claim held: %+v", got)
	case <-time.After(150 * time.Millisecond):
	}
	set(t, key, []string{"external"})
	select {
	case got := <-results:
		if !got.ok || got.element.Value != "external" {
			t.Fatalf("restock = %+v, error %v", got, it.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("restock did not observe the external version")
	}
	if wordPage != 0 {
		t.Fatal("job ran despite an external continuation")
	}
}

func TestRestockFalseStopsAtCollectionEnd(t *testing.T) {
	key := keyOf(t)
	wordStore = testStore
	wordKey = key
	wordPages = [][]string{{"c"}}
	wordPage = 0
	wordSame = false

	start := words{Data: []string{"a"}}
	register(t, key, &start, true)
	it, err := testStore.OpenIter(store.OpenOpts{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := it.Next(context.Background()); !ok {
		t.Fatal("missing first element")
	}
	if _, ok := it.Next(context.Background()); ok {
		t.Fatal("restock ran without Restock")
	}
	if wordPage != 0 {
		t.Fatalf("SetData calls advanced page to %d", wordPage)
	}
}

func TestRestockWithoutNewVersionStops(t *testing.T) {
	key := keyOf(t)
	wordStore = testStore
	wordKey = key
	wordSame = true
	wordPage = 0
	t.Cleanup(func() { wordSame = false })

	start := words{Data: []string{"a"}}
	register(t, key, &start, true)
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := it.Next(context.Background()); !ok {
		t.Fatal("missing first element")
	}
	if _, ok := it.Next(context.Background()); ok {
		t.Fatal("expected restock to stop")
	}
	if it.Err() != nil {
		t.Fatalf("err = %v", it.Err())
	}
}

func TestCancelledRestockDoesNotStick(t *testing.T) {
	key := keyOf(t)
	wordStore = testStore
	wordKey = key
	wordPages = [][]string{{"z"}}
	wordPage = 0
	wordSame = false

	start := words{Data: []string{}}
	register(t, key, &start, true)
	it, err := testStore.OpenIter(store.OpenOpts{Key: key, Restock: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := it.Next(ctx); ok {
		t.Fatal("cancelled next returned an element")
	}
	if err := it.Err(); err != nil {
		t.Fatalf("cancel stuck: %v", err)
	}
	el, ok := it.Next(context.Background())
	if !ok || el.Overall != 0 || el.Local != 0 || el.Value.(string) != "z" {
		t.Fatalf("retry = %+v ok %v err %v", el, ok, it.Err())
	}
}

func TestSharedPull(t *testing.T) {
	key := keyOf(t)
	register(t, key, []string{"a", "b", "c", "d", "e", "f", "g", "h"}, true)
	it, err := testStore.OpenIter(store.OpenOpts{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	got := map[string]int{}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				el, ok := it.Next(context.Background())
				if !ok {
					return
				}
				mu.Lock()
				got[el.Value.(string)]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 8 {
		t.Fatalf("unique = %d", len(got))
	}
	for v, n := range got {
		if n != 1 {
			t.Fatalf("%s delivered %d times", v, n)
		}
	}
}

func TestClose(t *testing.T) {
	key := keyOf(t)
	register(t, key, "scalar", true)
	it, err := testStore.OpenIter(store.OpenOpts{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	if err := it.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := it.Next(context.Background()); ok {
		t.Fatal("closed iterator returned an element")
	}
	if !errors.Is(it.Err(), store.ErrClosed) {
		t.Fatalf("err = %v", it.Err())
	}
	if err := it.Close(); err != nil {
		t.Fatal(err)
	}
}

func ints(vs []int) string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = strconv.Itoa(v)
	}
	return strings.Join(out, ",")
}
