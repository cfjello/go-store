package job_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cfjello/go-store/pkg/job"
	"github.com/cfjello/go-store/pkg/store"
	"github.com/cfjello/go-store/pkg/types"
)

type swarmSource struct {
	data  []int
	pages [][]int
	next  int
	store *store.Store
	key   string
	err   error
}

func (s *swarmSource) Get() []int        { return s.data }
func (s *swarmSource) Set(v []int) error { s.data = v; return nil }
func (s *swarmSource) Upd() error {
	if s.err != nil {
		return s.err
	}
	if s.next == len(s.pages) {
		return nil
	}
	page := s.pages[s.next]
	s.next++
	_, err := s.store.Set(types.SetArgs{Key: s.key, Object: page})
	return err
}

type testSwarm struct {
	cfg       job.SwarmConfig
	process   func(context.Context, job.Element) error
	record    func(context.Context, job.Element, error) error
	factory   func(int) (job.SwarmInstance, error)
	owner     *testSwarm
	input     job.SwarmIterator
	report    job.SwarmFailureReporter
	summary   job.SwarmSummary
	finished  bool
	published bool
	finishErr error
}

func (s *testSwarm) Get() int      { return 0 }
func (s *testSwarm) Set(int) error { return nil }
func (s *testSwarm) Upd() error {
	if s.owner == nil {
		return errors.New("coordinator Upd must not run")
	}
	ctx := context.Background()
	for {
		el, ok := s.input.Next(ctx)
		if !ok {
			return s.input.Err()
		}
		if err := s.owner.process(ctx, el); err != nil {
			if err := s.report(ctx, el, err); err != nil {
				return err
			}
		}
	}
}
func (s *testSwarm) SwarmConfig() job.SwarmConfig { return s.cfg }
func (s *testSwarm) NewSwarmInstance(i int, input job.SwarmIterator, report job.SwarmFailureReporter) (job.SwarmInstance, error) {
	if s.factory != nil {
		return s.factory(i)
	}
	return &testSwarm{owner: s, input: input, report: report}, nil
}
func (s *testSwarm) RecordSwarmFailure(ctx context.Context, el job.Element, err error) error {
	return s.record(ctx, el, err)
}
func (s *testSwarm) SwarmFinished(summary job.SwarmSummary) error {
	s.summary, s.finished = summary, true
	if s.finishErr == nil {
		s.published = true
	}
	return s.finishErr
}

func runSwarmJob(s *store.Store, key string) error {
	js := s.JobService()
	if _, err := js.RunGraph(key); err != nil {
		return err
	}
	_, err := js.ExecRunGraph(key)
	return err
}

func TestSwarmRestocksAndRecordsItemFailures(t *testing.T) {
	s := store.New(nil, false)
	sourceKey, consumerKey := "swarm-pages", "swarm-consumer"
	source := &swarmSource{data: []int{1, 2, 3, 4}, pages: [][]int{{5, 6}}, store: s, key: sourceKey}
	if _, err := s.Register(types.RegisterArgs{Key: sourceKey, Object: source, Init: true}); err != nil {
		t.Fatal(err)
	}
	ready, release, secondDone := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	seen, failures := map[int]int{}, map[int]int{}
	var completion []int
	consumer := &testSwarm{cfg: job.SwarmConfig{SourceKey: sourceKey, Workers: 2, Restock: true}}
	consumer.process = func(ctx context.Context, el job.Element) error {
		v := el.Value.(int)
		if v <= 2 {
			ready <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if v == 1 {
			select {
			case <-secondDone:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		mu.Lock()
		seen[v]++
		completion = append(completion, v)
		mu.Unlock()
		if v == 2 {
			close(secondDone)
		}
		if v == 3 {
			return errors.New("bad item")
		}
		return nil
	}
	consumer.record = func(_ context.Context, el job.Element, _ error) error {
		mu.Lock()
		failures[el.Value.(int)]++
		mu.Unlock()
		return nil
	}
	if _, err := s.Register(types.RegisterArgs{Key: consumerKey, Object: consumer, Init: true, AlwaysRun: true}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- runSwarmJob(s, consumerKey) }()
	for i := 0; i < 2; i++ {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("workers did not process concurrently")
		}
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("swarm job did not finish")
	}
	if !consumer.published || !consumer.finished || consumer.summary != (job.SwarmSummary{Claimed: 6, Succeeded: 5, Failed: 1}) {
		t.Fatalf("published=%v finished=%v summary=%+v", consumer.published, consumer.finished, consumer.summary)
	}
	for i := 1; i <= 6; i++ {
		if seen[i] != 1 {
			t.Fatalf("item %d processed %d times", i, seen[i])
		}
	}
	if len(failures) != 1 || failures[3] != 1 {
		t.Fatalf("failure records = %v", failures)
	}
	first, second := -1, -1
	for i, v := range completion {
		if v == 1 {
			first = i
		}
		if v == 2 {
			second = i
		}
	}
	if second < 0 || first <= second {
		t.Fatalf("workers did not complete out of input order: %v", completion)
	}
}

func TestSwarmInfrastructureFailuresStopJob(t *testing.T) {
	s := store.New(nil, false)
	for _, mode := range []string{"record", "factory", "panic", "restock", "finish"} {
		t.Run(mode, func(t *testing.T) {
			sourceKey, consumerKey := "swarm-failure-source-"+mode, "swarm-failure-consumer-"+mode
			source := &swarmSource{data: []int{1}, store: s, key: sourceKey}
			if mode == "restock" {
				source.err = errors.New("fetch failed")
			}
			if _, err := s.Register(types.RegisterArgs{Key: sourceKey, Object: source, Init: true}); err != nil {
				t.Fatal(err)
			}
			consumer := &testSwarm{cfg: job.SwarmConfig{SourceKey: sourceKey, Restock: mode == "restock"}}
			consumer.process = func(context.Context, job.Element) error {
				if mode == "panic" {
					panic("worker broke")
				}
				if mode == "record" {
					return errors.New("item failed")
				}
				return nil
			}
			consumer.record = func(context.Context, job.Element, error) error { return errors.New("record failed") }
			if mode == "factory" {
				consumer.factory = func(int) (job.SwarmInstance, error) { return nil, errors.New("factory failed") }
			}
			if mode == "finish" {
				consumer.finishErr = errors.New("finish failed")
			}
			if _, err := s.Register(types.RegisterArgs{Key: consumerKey, Object: consumer, Init: true, AlwaysRun: true}); err != nil {
				t.Fatal(err)
			}
			err := runSwarmJob(s, consumerKey)
			if err == nil || consumer.finished != (mode == "finish") || consumer.published {
				t.Fatalf("err=%v finished=%v published=%v", err, consumer.finished, consumer.published)
			}
			want := map[string]string{"record": "record failed", "factory": "factory failed", "panic": "worker broke", "restock": "fetch failed", "finish": "finish failed"}[mode]
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %v does not contain %q", err, want)
			}
		})
	}
}

type incompleteSwarm struct{}

func (*incompleteSwarm) Get() int                     { return 0 }
func (*incompleteSwarm) Set(int) error                { return nil }
func (*incompleteSwarm) Upd() error                   { return nil }
func (*incompleteSwarm) SwarmConfig() job.SwarmConfig { return job.SwarmConfig{} }

func TestSwarmRejectsIncompleteContract(t *testing.T) {
	s := store.New(nil, false)
	key := "swarm-incomplete-contract"
	if _, err := s.Register(types.RegisterArgs{Key: key, Object: &incompleteSwarm{}, Init: true, AlwaysRun: true}); err != nil {
		t.Fatal(err)
	}
	if err := runSwarmJob(s, key); err == nil || !strings.Contains(err.Error(), "complete job.SwarmObject") {
		t.Fatalf("expected incomplete contract error, got %v", err)
	}
}

func TestSwarmRejectsRestockCycles(t *testing.T) {
	s := store.New(nil, false)
	for _, mode := range []string{"self", "dependency", "swarm"} {
		t.Run(mode, func(t *testing.T) {
			consumerKey, sourceKey := "swarm-cycle-consumer-"+mode, "swarm-cycle-source-"+mode
			consumer := &testSwarm{cfg: job.SwarmConfig{SourceKey: sourceKey, Restock: true}}
			consumer.process = func(context.Context, job.Element) error { return nil }
			consumer.record = func(context.Context, job.Element, error) error { return nil }
			if mode == "self" {
				consumer.cfg.SourceKey = consumerKey
			}

			if _, err := s.Register(types.RegisterArgs{Key: consumerKey, Object: consumer, Init: true, AlwaysRun: true}); err != nil {
				t.Fatal(err)
			}
			if mode == "dependency" {
				source := &swarmSource{data: []int{1}, store: s, key: sourceKey}
				if _, err := s.Register(types.RegisterArgs{Key: sourceKey, Object: source, Init: true, DependsOn: types.Dependencies{DependsOn: []string{consumerKey}}}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "swarm" {
				source := &testSwarm{cfg: job.SwarmConfig{SourceKey: consumerKey, Restock: true}}
				source.process = consumer.process
				source.record = consumer.record
				if _, err := s.Register(types.RegisterArgs{Key: sourceKey, Object: source, Init: true}); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- runSwarmJob(s, consumerKey) }()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "job wait cycle detected") {
					t.Fatal(fmt.Errorf("expected restock cycle error, got %v", err))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cycle check hung")
			}
		})
	}
}

func TestSwarmRechecksDependenciesBeforeRestock(t *testing.T) {
	s := store.New(nil, false)
	sourceKey, consumerKey := "swarm-changing-source", "swarm-changing-consumer"
	source := &swarmSource{data: []int{1}, store: s, key: sourceKey}
	if _, err := s.Register(types.RegisterArgs{Key: sourceKey, Object: source, Init: true}); err != nil {
		t.Fatal(err)
	}

	started, release := make(chan struct{}), make(chan struct{})
	consumer := &testSwarm{cfg: job.SwarmConfig{SourceKey: sourceKey, Restock: true}}
	consumer.process = func(context.Context, job.Element) error {
		close(started)
		<-release
		return nil
	}
	consumer.record = func(context.Context, job.Element, error) error { return nil }
	if _, err := s.Register(types.RegisterArgs{Key: consumerKey, Object: consumer, Init: true, AlwaysRun: true}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- runSwarmJob(s, consumerKey) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("worker did not start")
	}
	if err := s.SetDeps(sourceKey, []string{consumerKey}); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "job wait cycle detected") {
			t.Fatalf("expected restock cycle error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("restock did not detect the new dependency")
	}
}
