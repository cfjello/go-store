package job_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cfjello/go-store/pkg/job"
	"github.com/cfjello/go-store/pkg/store"
	"github.com/cfjello/go-store/pkg/types"
)

func TestSwarmConsumesAvailableContinuationBeforeCycle(t *testing.T) {
	s := store.New(nil, false)
	sourceKey, consumerKey := "swarm-continuation-source", "swarm-continuation-consumer"
	var mu sync.Mutex
	var values []int
	consumer := &testSwarm{cfg: job.SwarmConfig{SourceKey: sourceKey, Restock: true}}
	consumer.process = func(_ context.Context, el job.Element) error {
		mu.Lock()
		values = append(values, el.Value.(int))
		mu.Unlock()
		return nil
	}
	consumer.record = func(context.Context, job.Element, error) error { return nil }
	if _, err := s.Register(types.RegisterArgs{Key: consumerKey, Object: consumer, Init: true, AlwaysRun: true}); err != nil {
		t.Fatal(err)
	}
	source := &swarmSource{data: []int{1}, store: s, key: sourceKey}
	if _, err := s.Register(types.RegisterArgs{Key: sourceKey, Object: source, Init: true, DependsOn: types.Dependencies{DependsOn: []string{consumerKey}}}); err != nil {
		t.Fatal(err)
	}
	first, err := s.GetCurrStoreID(sourceKey)
	if err != nil {
		t.Fatal(err)
	}
	consumer.cfg.StoreID = first
	if _, err := s.Set(types.SetArgs{Key: sourceKey, Object: []int{2}}); err != nil {
		t.Fatal(err)
	}
	err = runSwarmJob(s, consumerKey)
	if err == nil || !strings.Contains(err.Error(), "job wait cycle detected") {
		t.Fatalf("expected actual wait cycle, got %v", err)
	}
	if len(values) != 2 || values[0] != 1 || values[1] != 2 {
		t.Fatalf("available continuation was not consumed: %v", values)
	}
}

func TestConcurrentSwarmJobWaitCycle(t *testing.T) {
	s := store.New(nil, false)
	aKey, bKey := "swarm-concurrent-cycle-a", "swarm-concurrent-cycle-b"
	ready, release := make(chan struct{}, 4), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	process := func(context.Context, job.Element) error {
		ready <- struct{}{}
		<-release
		return nil
	}
	record := func(context.Context, job.Element, error) error { return nil }
	a := &testSwarm{cfg: job.SwarmConfig{SourceKey: bKey, Restock: true}, process: process, record: record}
	b := &testSwarm{cfg: job.SwarmConfig{SourceKey: aKey, Restock: true}, process: process, record: record}
	for _, args := range []types.RegisterArgs{
		{Key: aKey, Object: a, Init: true, AlwaysRun: true},
		{Key: bKey, Object: b, Init: true, AlwaysRun: true},
	} {
		if _, err := s.Register(args); err != nil {
			t.Fatal(err)
		}
	}
	js := s.JobService()
	for _, key := range []string{aKey, bKey} {
		if _, err := js.RunGraph(key); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 2)
	for _, key := range []string{aKey, bKey} {
		go func(key string) { _, err := js.ExecRunGraph(key); done <- err }(key)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("swarms did not start")
		}
	}
	releaseOnce.Do(func() { close(release) })
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "job wait cycle detected") {
				t.Fatalf("expected concurrent cycle error, got %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent job cycle hung")
		}
	}
}

func TestSwarmRestockAllowsCleanConsumerDependency(t *testing.T) {
	s := store.New(nil, false)
	sourceKey, consumerKey := "swarm-clean-dependency-source", "swarm-clean-dependency-consumer"
	consumer := &testSwarm{cfg: job.SwarmConfig{SourceKey: sourceKey, Restock: true}}
	consumer.process = func(context.Context, job.Element) error {
		_, err := s.Set(types.SetArgs{Key: consumerKey, Object: 0, AlwaysRun: types.Ptr(false)})
		return err
	}
	consumer.record = func(_ context.Context, _ job.Element, err error) error { return err }
	if _, err := s.Register(types.RegisterArgs{Key: consumerKey, Object: consumer, Init: true, AlwaysRun: true}); err != nil {
		t.Fatal(err)
	}
	source := &swarmSource{data: []int{1}, store: s, key: sourceKey}
	if _, err := s.Register(types.RegisterArgs{
		Key: sourceKey, Object: source, Init: true,
		DependsOn: types.Dependencies{DependsOn: []string{consumerKey}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := runSwarmJob(s, consumerKey); err != nil {
		t.Fatalf("clean source dependency prevented restock: %v", err)
	}
	if !consumer.finished || consumer.summary.Claimed != 1 {
		t.Fatalf("finished=%v summary=%+v", consumer.finished, consumer.summary)
	}
}
