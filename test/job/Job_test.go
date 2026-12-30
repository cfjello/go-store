package job_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cfjello/go-store/pkg/job"
	"github.com/cfjello/go-store/pkg/store"
	"github.com/cfjello/go-store/pkg/types"
	"github.com/cfjello/go-store/pkg/util"
)

func TestOrderedWriteProcessHelper(t *testing.T) {
	if os.Getenv("GO_STORE_ORDER_HELPER") != "1" {
		t.Skip("subprocess helper")
	}
	s := store.New(nil, false)
	fmt.Println("READY")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	for i := 0; i < 25; i++ {
		if _, err := s.Set(types.SetArgs{Key: os.Getenv("GO_STORE_ORDER_KEY"), Object: []string{"child"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DB.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOrderedWritesAcrossProcesses(t *testing.T) {
	s := store.New(nil, false)
	key := "ordered-process-writes"
	if _, err := s.RegisterRaw(types.RegisterArgs{Key: key, Object: []string{"initial"}, Init: true}); err != nil {
		t.Fatal(err)
	}
	it, err := s.OpenVersionIter(key)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestOrderedWriteProcessHelper$")
	cmd.Env = append(os.Environ(), "GO_STORE_RETENTION_HELPER=1", "GO_STORE_ORDER_HELPER=1", "GO_STORE_ORDER_KEY="+key)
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
		t.Fatal("ordered-write helper did not start")
	}
	if _, err := fmt.Fprintln(stdin); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		if _, err := s.Set(types.SetArgs{Key: key, Object: []string{"parent"}}); err != nil {
			t.Fatal(err)
		}
	}
	wait()
	if waitErr != nil {
		t.Fatal(waitErr)
	}
	var last string
	count := 0
	for {
		version, ok := it.Next(context.Background())
		if !ok {
			break
		}
		if last != "" && version.StoreID <= last {
			t.Fatalf("IDs not in commit order: %s then %s", last, version.StoreID)
		}
		last = version.StoreID
		count++
	}
	if err := it.Err(); err != nil || count != 51 {
		t.Fatalf("versions = %d, error %v; want 51", count, err)
	}
}

func TestRetentionProcessHelper(t *testing.T) {
	if os.Getenv("GO_STORE_RETENTION_HELPER") != "1" {
		t.Skip("subprocess helper")
	}
	s := store.New(nil, false)
	var release func()
	if os.Getenv("GO_STORE_RETENTION_RANGE") == "1" {
		r, err := s.DB.OpenVersionRange(os.Getenv("GO_STORE_RETENTION_KEY"), 0)
		if err != nil {
			t.Fatal(err)
		}
		release = func() {
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		var err error
		release, err = s.PinVersion(os.Getenv("GO_STORE_RETENTION_KEY"), os.Getenv("GO_STORE_RETENTION_ID"))
		if err != nil {
			t.Fatal(err)
		}
	}
	fmt.Println("READY")
	if os.Getenv("GO_STORE_RETENTION_CRASH") == "1" {
		os.Exit(0)
	}
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	release()
	if err := s.DB.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionAcrossProcessesAndCrashRecovery(t *testing.T) {
	for _, mode := range []string{"release", "crash", "range"} {
		t.Run(mode, func(t *testing.T) {
			s := store.New(nil, false)
			key := "retention-process-" + mode
			if _, err := s.RegisterRaw(types.RegisterArgs{
				Key: key, Object: "old", Init: true, Retention: &types.RetentionConfig{MaxVersions: 1},
			}); err != nil {
				t.Fatal(err)
			}
			oldID, err := s.GetCurrStoreID(key)
			if err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestRetentionProcessHelper$")
			cmd.Env = append(os.Environ(),
				"GO_STORE_RETENTION_HELPER=1", "GO_STORE_RETENTION_KEY="+key,
				"GO_STORE_RETENTION_ID="+oldID)
			if mode == "crash" {
				cmd.Env = append(cmd.Env, "GO_STORE_RETENTION_CRASH=1")
			}
			if mode == "range" {
				cmd.Env = append(cmd.Env, "GO_STORE_RETENTION_RANGE=1")
			}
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
			var waitOnce sync.Once
			var waitErr error
			wait := func() {
				waitOnce.Do(func() {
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
				t.Fatal("helper did not pin the version")
			}
			if mode == "crash" {
				wait()
				if waitErr != nil {
					t.Fatal(waitErr)
				}
			}
			for i := 0; i < 3; i++ {
				if _, err := s.Set(types.SetArgs{Key: key, Object: "new"}); err != nil {
					t.Fatal(err)
				}
			}
			s.DB.WaitRetention()
			if mode != "crash" {
				ids, err := s.DB.ListVersions(key, 10, "")
				want := 2
				if mode == "range" {
					want = 4
				}
				if err != nil || len(ids) != want {
					t.Fatalf("cross-process pin: versions %v, error %v", ids, err)
				}
				wait()
				if waitErr != nil {
					t.Fatal(waitErr)
				}
			} else if _, err := s.DB.ReapStaleLocks(); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(8 * time.Second)
			for {
				ids, err := s.DB.ListVersions(key, 10, "")
				if err != nil {
					t.Fatal(err)
				}
				if len(ids) == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("cleanup did not retry after %s: %v", mode, ids)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

type retentionJobObject struct {
	Data struct{} `json:"data"`
	run  func() error
}

func (o *retentionJobObject) Get() struct{}        { return o.Data }
func (o *retentionJobObject) Set(v struct{}) error { o.Data = v; return nil }
func (o *retentionJobObject) Upd() error           { return o.run() }

func TestRetentionProtectsSelectedJobVersions(t *testing.T) {
	s := store.New(nil, false)
	js := &job.JobService{Store: s}
	fixedKey, childKey, cleanKey, rootKey := "retention-fixed", "retention-child", "retention-clean", "retention-root"
	retention := &types.RetentionConfig{MaxVersions: 1}
	if _, err := s.RegisterRaw(types.RegisterArgs{
		Key: fixedKey, Object: "old", Init: true, Retention: retention,
	}); err != nil {
		t.Fatal(err)
	}
	fixedID, err := s.GetCurrStoreID(fixedKey)
	if err != nil {
		t.Fatal(err)
	}
	childID := make(chan string, 1)
	childContinue := make(chan struct{})
	var childOnce sync.Once
	t.Cleanup(func() { childOnce.Do(func() { close(childContinue) }) })
	clean := &retentionJobObject{run: func() error { return errors.New("clean node unexpectedly ran") }}
	if _, err := s.Register(types.RegisterArgs{Key: cleanKey, Object: clean, Init: true, Retention: retention}); err != nil {
		t.Fatal(err)
	}
	cleanID, err := s.GetCurrStoreID(cleanKey)
	if err != nil {
		t.Fatal(err)
	}
	child := &retentionJobObject{}
	child.run = func() error {
		if _, err := s.Set(types.SetArgs{Key: childKey, Object: child}); err != nil {
			return err
		}
		id, err := s.GetCurrStoreID(childKey)
		if err == nil {
			childID <- id
			<-childContinue
		}
		return err
	}
	started, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(unblock) }) })
	root := &retentionJobObject{run: func() error {
		close(started)
		<-unblock
		return nil
	}}
	for _, args := range []types.RegisterArgs{
		{Key: childKey, Object: child, AlwaysRun: true, Retention: retention},
		{Key: rootKey, Object: root, AlwaysRun: true, DependsOn: types.Dependencies{DependsOn: []string{fixedKey, childKey, cleanKey}}},
	} {
		if _, err := s.Register(args); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := js.RunGraph(rootKey); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := js.ExecRunGraph(rootKey); done <- err }()
	var producedID string
	select {
	case producedID = <-childID:
	case <-time.After(3 * time.Second):
		t.Fatal("dirty node did not produce a version")
	}
	for i := 0; i < 3; i++ {
		if _, err := s.Set(types.SetArgs{Key: childKey, Object: child}); err != nil {
			t.Fatal(err)
		}
	}
	childOnce.Do(func() { close(childContinue) })
	waitStarted(t, started, "retention root")
	for i := 0; i < 3; i++ {
		if _, err := s.Set(types.SetArgs{Key: fixedKey, Object: "new"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Set(types.SetArgs{Key: childKey, Object: child}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Set(types.SetArgs{Key: cleanKey, Object: clean}); err != nil {
			t.Fatal(err)
		}
	}
	s.DB.WaitRetention()
	for _, pair := range [][2]string{{fixedKey, fixedID}, {childKey, producedID}, {cleanKey, cleanID}} {
		ids, err := s.DB.ListVersions(pair[0], 10, "")
		want := 2
		if pair[0] == childKey {
			want = 7
		}
		if err != nil || len(ids) != want {
			t.Fatalf("versions for %s while running = %v, error %v", pair[0], ids, err)
		}
		if _, err := s.Get(pair[1], pair[0], nil); err != nil {
			t.Fatalf("job version %s missing: %v", pair[1], err)
		}
	}
	once.Do(func() { close(unblock) })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.DB.WaitRetention()
	for _, key := range []string{fixedKey, childKey, cleanKey} {
		ids, err := s.DB.ListVersions(key, 10, "")
		if err != nil || len(ids) != 1 {
			t.Fatalf("versions for %s after job = %v, error %v", key, ids, err)
		}
	}
}

func TestRetentionPrunesVersionsOlderThanRunningInput(t *testing.T) {
	s := store.New(nil, false)
	js := &job.JobService{Store: s}
	key := "retention-watermark"
	obj := &retentionJobObject{}
	if _, err := s.Register(types.RegisterArgs{Key: key, Object: obj, AlwaysRun: true}); err != nil {
		t.Fatal(err)
	}
	set := func() string {
		if _, err := s.Set(types.SetArgs{Key: key, Object: obj}); err != nil {
			t.Fatal(err)
		}
		id, err := s.GetCurrStoreID(key)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	older, start := set(), set()
	var during []string
	obj.run = func() error {
		if err := s.Threshold(key, 1); err != nil {
			return err
		}
		newer := []string{set(), set()}
		s.DB.WaitRetention()
		ids, err := s.DB.ListVersions(key, 10, "")
		during = ids
		want := append([]string{start}, newer...)
		for _, id := range want {
			if !slices.Contains(ids, id) {
				return fmt.Errorf("version %s pruned while running: %v", id, ids)
			}
		}
		return err
	}
	if _, err := js.RunGraph(key); err != nil {
		t.Fatal(err)
	}
	if _, err := js.ExecRunGraph(key); err != nil {
		t.Fatal(err)
	}
	if len(during) != 3 || slices.Contains(during, older) {
		t.Fatalf("versions while running = %v, want the starting version and newer only", during)
	}
	s.DB.WaitRetention()
	if ids, err := s.DB.ListVersions(key, 10, ""); err != nil || len(ids) != 1 {
		t.Fatalf("versions after job = %v, error %v", ids, err)
	}
	// The run graph snapshot inherits the root's limit.
	for i := 0; i < 2; i++ {
		if _, err := js.RunGraph(key); err != nil {
			t.Fatal(err)
		}
	}
	s.DB.WaitRetention()
	if ids, err := s.DB.ListVersions(key+"_job", 10, ""); err != nil || len(ids) != 1 {
		t.Fatalf("run graph versions = %v, error %v; want 1", ids, err)
	}
	var orphans int
	if err := s.DB.DB.QueryRow("SELECT count(*) FROM version_order o WHERE meta_key = ? AND NOT EXISTS (SELECT 1 FROM data d WHERE d.data_id = o.data_id)", key).Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("orphaned ordering rows = %d, error %v", orphans, err)
	}
}

type setDataObj struct {
	Data  struct{} `json:"data"`
	calls int
	err   error
}

func (o *setDataObj) Get() struct{}        { return o.Data }
func (o *setDataObj) Set(v struct{}) error { o.Data = v; return nil }
func (o *setDataObj) Upd() error {
	o.calls++
	return o.err
}

func TestExecRunGraphCallsUpdMethodAndStopsOnError(t *testing.T) {
	s := store.New(nil, true)
	js := &job.JobService{Store: s}
	if js.Store.UpdMethod() != "Upd" {
		t.Fatalf("updMethod = %q, want Upd", js.Store.UpdMethod())
	}

	leaf := &setDataObj{}
	root := &setDataObj{}
	if _, err := js.Store.Register(types.RegisterArgs{Key: "upd-leaf", Object: leaf, AlwaysRun: true}); err != nil {
		t.Fatalf("register leaf: %v", err)
	}
	if _, err := js.Store.Register(types.RegisterArgs{Key: "upd-root", Object: root}); err != nil {
		t.Fatalf("register root: %v", err)
	}
	if err := js.Store.SetDeps("upd-root", []string{"upd-leaf"}); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	if _, err := js.RunGraph("upd-root"); err != nil {
		t.Fatalf("RunGraph: %v", err)
	}

	rg, err := js.ExecRunGraph("upd-root")
	if err != nil {
		t.Fatalf("ExecRunGraph: %v", err)
	}
	if !rg.Nodes["upd-leaf"].IsDirty || !rg.Nodes["upd-root"].IsDirty {
		t.Fatal("expected nodes with no store ID to be dirty")
	}
	if leaf.calls != 1 || root.calls != 1 {
		t.Fatalf("SetData calls leaf=%d root=%d, want 1 and 1", leaf.calls, root.calls)
	}

	leaf.err = errors.New("leaf update failed")
	next := &setDataObj{}
	if _, err := js.Store.Register(types.RegisterArgs{Key: "upd-next", Object: next, AlwaysRun: true}); err != nil {
		t.Fatalf("register next: %v", err)
	}
	if err := js.Store.SetDeps("upd-next", []string{"upd-leaf"}); err != nil {
		t.Fatalf("SetDeps next: %v", err)
	}
	if _, err := js.RunGraph("upd-next"); err != nil {
		t.Fatalf("RunGraph next: %v", err)
	}
	if _, err := js.ExecRunGraph("upd-next"); err == nil {
		t.Fatal("expected ExecRunGraph to stop when the update method fails")
	}
	if next.calls != 0 {
		t.Fatalf("later dirty node was called after a failure: calls = %d", next.calls)
	}
}

func TestExecRunGraphStoreIDRules(t *testing.T) {
	s := store.New(nil, true)
	js := &job.JobService{Store: s}

	missing := &setDataObj{}
	if _, err := js.Store.Register(types.RegisterArgs{Key: "id-missing", Object: missing}); err != nil {
		t.Fatalf("register missing: %v", err)
	}
	if _, err := js.RunGraph("id-missing"); err != nil {
		t.Fatalf("RunGraph missing: %v", err)
	}
	rg, err := js.ExecRunGraph("id-missing")
	if err != nil {
		t.Fatalf("ExecRunGraph missing: %v", err)
	}
	if !rg.Nodes["id-missing"].IsDirty || missing.calls != 1 {
		t.Fatalf("missing store ID: dirty=%v calls=%d", rg.Nodes["id-missing"].IsDirty, missing.calls)
	}

	stable := &setDataObj{}
	if _, err := js.Store.Register(types.RegisterArgs{Key: "id-stable", Object: stable}); err != nil {
		t.Fatalf("register stable: %v", err)
	}
	if _, err := js.Store.Set(types.SetArgs{Key: "id-stable", Object: stable}); err != nil {
		t.Fatalf("set stable: %v", err)
	}
	if _, err := js.RunGraph("id-stable"); err != nil {
		t.Fatalf("RunGraph stable: %v", err)
	}
	rg, err = js.ExecRunGraph("id-stable")
	if err != nil {
		t.Fatalf("ExecRunGraph stable: %v", err)
	}
	if rg.Nodes["id-stable"].IsDirty || stable.calls != 0 {
		t.Fatalf("stable node: dirty=%v calls=%d", rg.Nodes["id-stable"].IsDirty, stable.calls)
	}

	fixed := &setDataObj{}
	if _, err := js.Store.Register(types.RegisterArgs{Key: "id-fixed", Object: fixed}); err != nil {
		t.Fatalf("register fixed: %v", err)
	}
	if _, err := js.Store.Set(types.SetArgs{Key: "id-fixed", Object: fixed}); err != nil {
		t.Fatalf("set fixed: %v", err)
	}
	if _, err := js.RunGraph("id-fixed"); err != nil {
		t.Fatalf("RunGraph fixed: %v", err)
	}
	// Stamp Fixed on the stored node. RunGraph omits Fixed vertices from the
	// order, so the flag is set on the published snapshot instead.
	jKey := "id-fixed_job"
	graphID, err := js.Store.GetCurrStoreID(jKey)
	if err != nil {
		t.Fatalf("job store ID: %v", err)
	}
	var stored types.RunGraph
	if _, err := js.Store.DBService().GetData(graphID, &stored); err != nil {
		t.Fatalf("load job graph: %v", err)
	}
	stored.Nodes["id-fixed"].Fixed = true
	jobID := util.Ulid()
	if ok := js.Store.DBService().UpsertData(jKey, types.SetArgs{
		Key:     jKey,
		StoreId: jobID,
		JobId:   jobID,
		Object:  stored,
	}); !ok {
		t.Fatal("failed to publish fixed node snapshot")
	}
	rg, err = js.ExecRunGraph("id-fixed")
	if err != nil {
		t.Fatalf("ExecRunGraph fixed: %v", err)
	}
	if rg.Nodes["id-fixed"].IsDirty || fixed.calls != 0 {
		t.Fatalf("fixed node: dirty=%v calls=%d, want clean and uncalled", rg.Nodes["id-fixed"].IsDirty, fixed.calls)
	}
}

// levelObj blocks inside SetData so a test can observe same-level overlap and
// the barrier before the next level starts.
type levelObj struct {
	Data    struct{} `json:"data"`
	started chan struct{}
	release chan struct{}
	err     error
}

func (o *levelObj) Get() struct{}        { return o.Data }
func (o *levelObj) Set(v struct{}) error { o.Data = v; return nil }
func (o *levelObj) Upd() error {
	close(o.started)
	<-o.release
	return o.err
}

func waitStarted(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s to start", what)
	}
}

func TestExecRunGraphLevelParallelism(t *testing.T) {
	s := store.New(nil, true)
	js := &job.JobService{Store: s}

	leafRelease := make(chan struct{})
	leafA := &levelObj{started: make(chan struct{}), release: leafRelease}
	leafB := &levelObj{started: make(chan struct{}), release: leafRelease}
	mid := &levelObj{started: make(chan struct{}), release: make(chan struct{})}
	root := &levelObj{started: make(chan struct{}), release: make(chan struct{})}
	for key, obj := range map[string]*levelObj{
		"lvl-a": leafA, "lvl-b": leafB, "lvl-mid": mid, "lvl-root": root,
	} {
		if _, err := js.Store.Register(types.RegisterArgs{Key: key, Object: obj}); err != nil {
			t.Fatalf("register %s: %v", key, err)
		}
	}
	if err := js.Store.SetDeps("lvl-mid", []string{"lvl-a", "lvl-b"}); err != nil {
		t.Fatalf("SetDeps mid: %v", err)
	}
	if err := js.Store.SetDeps("lvl-root", []string{"lvl-mid"}); err != nil {
		t.Fatalf("SetDeps root: %v", err)
	}
	if _, err := js.RunGraph("lvl-root"); err != nil {
		t.Fatalf("RunGraph: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := js.ExecRunGraph("lvl-root")
		done <- err
	}()

	// Leaves share a level and must both be in SetData before either is released.
	waitStarted(t, leafA.started, "lvl-a")
	waitStarted(t, leafB.started, "lvl-b")
	select {
	case <-mid.started:
		t.Fatal("next level started before the previous level finished")
	default:
	}
	close(leafRelease)

	waitStarted(t, mid.started, "lvl-mid")
	select {
	case <-root.started:
		t.Fatal("root started before lvl-mid finished")
	default:
	}
	close(mid.release)
	waitStarted(t, root.started, "lvl-root")
	close(root.release)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ExecRunGraph: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ExecRunGraph")
	}
}

func TestExecRunGraphLevelErrorStopsNextLevel(t *testing.T) {
	s := store.New(nil, true)
	js := &job.JobService{Store: s}

	leafRelease := make(chan struct{})
	leaf := &levelObj{started: make(chan struct{}), release: leafRelease, err: errors.New("leaf failed")}
	root := &levelObj{started: make(chan struct{}), release: make(chan struct{})}
	if _, err := js.Store.Register(types.RegisterArgs{Key: "err-leaf", Object: leaf}); err != nil {
		t.Fatalf("register leaf: %v", err)
	}
	if _, err := js.Store.Register(types.RegisterArgs{Key: "err-root", Object: root}); err != nil {
		t.Fatalf("register root: %v", err)
	}
	if err := js.Store.SetDeps("err-root", []string{"err-leaf"}); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	if _, err := js.RunGraph("err-root"); err != nil {
		t.Fatalf("RunGraph: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := js.ExecRunGraph("err-root")
		done <- err
	}()

	waitStarted(t, leaf.started, "err-leaf")
	close(leafRelease)

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected ExecRunGraph to stop after the level failed")
		}
	case <-root.started:
		t.Fatal("next level started after the previous level failed")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ExecRunGraph to stop")
	}
}

func TestExecRunGraphLevelIncreaseStartsNewBranch(t *testing.T) {
	s := store.New(nil, true)
	js := &job.JobService{Store: s}

	leafA := &levelObj{started: make(chan struct{}), release: make(chan struct{})}
	midA := &levelObj{started: make(chan struct{}), release: make(chan struct{})}
	deepB := &levelObj{started: make(chan struct{}), release: make(chan struct{})}
	leafB := &levelObj{started: make(chan struct{}), release: make(chan struct{})}
	midB := &levelObj{started: make(chan struct{}), release: make(chan struct{})}
	root := &levelObj{started: make(chan struct{}), release: make(chan struct{})}
	objs := map[string]*levelObj{
		"br-leafA": leafA, "br-midA": midA, "br-deepB": deepB,
		"br-leafB": leafB, "br-midB": midB, "br-root": root,
	}
	for key, obj := range objs {
		if _, err := js.Store.Register(types.RegisterArgs{Key: key, Object: obj}); err != nil {
			t.Fatalf("register %s: %v", key, err)
		}
	}
	if _, err := js.RunGraph("br-root"); err != nil {
		t.Fatalf("RunGraph: %v", err)
	}

	// Leaves-first order that climbs branch A, then jumps to the deeper branch B.
	nodes := make(map[string]*types.RunNode, len(objs))
	order := []string{"br-leafA", "br-midA", "br-deepB", "br-leafB", "br-midB", "br-root"}
	levels := map[string]int{
		"br-leafA": 2, "br-midA": 1, "br-deepB": 3,
		"br-leafB": 2, "br-midB": 1, "br-root": 0,
	}
	for key, level := range levels {
		nodes[key] = &types.RunNode{Key: key, Level: level}
	}
	jobID := util.Ulid()
	if ok := js.Store.DBService().UpsertData("br-root_job", types.SetArgs{
		Key:     "br-root_job",
		StoreId: jobID,
		JobId:   jobID,
		Object: types.RunGraph{
			RootKey: "br-root",
			Order:   order,
			Nodes:   nodes,
		},
	}); !ok {
		t.Fatal("failed to publish branched run graph")
	}

	done := make(chan error, 1)
	go func() {
		_, err := js.ExecRunGraph("br-root")
		done <- err
	}()

	waitStarted(t, leafA.started, "br-leafA")
	select {
	case <-midA.started:
		t.Fatal("midA started before leafA finished")
	default:
	}
	close(leafA.release)
	waitStarted(t, midA.started, "br-midA")

	// Level rose from 1 to 3: branch B must start without waiting for midA.
	waitStarted(t, deepB.started, "br-deepB")
	select {
	case <-leafB.started:
		t.Fatal("leafB started before deepB finished")
	default:
	}
	close(deepB.release)
	waitStarted(t, leafB.started, "br-leafB")
	close(leafB.release)
	waitStarted(t, midB.started, "br-midB")
	select {
	case <-root.started:
		t.Fatal("root started before both branches finished")
	default:
	}
	close(midA.release)
	close(midB.release)
	waitStarted(t, root.started, "br-root")
	close(root.release)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ExecRunGraph: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ExecRunGraph")
	}
}
