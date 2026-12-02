package job

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
)

// Element is a value claimed from a stored collection.
type Element struct {
	Value   any
	Local   int
	Overall int
	StoreID string
}

// SwarmConfig selects a single shared input and the number of instances.
// Workers defaults to one. PrefetchPercent is opt-in and requires Restock.
type SwarmConfig struct {
	SourceKey       string
	StoreID         string
	Workers         int
	Restock         bool
	PrefetchPercent int
}

// SwarmIterator is the shared iterator passed to each consumer instance.
type SwarmIterator interface {
	Next(context.Context) (Element, bool)
	Err() error
	Close() error
}

// SwarmInstance runs the same update method as its registered object.
type SwarmInstance interface {
	Upd() error
}

// SwarmFailureReporter records an item failure and permits processing to continue.
type SwarmFailureReporter func(context.Context, Element, error) error

// SwarmSummary counts claims and reported failures after all instances finish.
// Succeeded assumes that instances report every item failure.
type SwarmSummary struct {
	Claimed   int64
	Succeeded int64
	Failed    int64
}

// SwarmObject creates independent instances of its own concrete pointer type.
// SwarmFinished owns aggregation and publication after all instances succeed.
type SwarmObject interface {
	SwarmConfig() SwarmConfig
	NewSwarmInstance(int, SwarmIterator, SwarmFailureReporter) (SwarmInstance, error)
	RecordSwarmFailure(context.Context, Element, error) error
	SwarmFinished(SwarmSummary) error
}

type swarmIteratorProvider interface {
	OpenSwarmIterator(SwarmConfig) (SwarmIterator, error)
}

type swarmGuardKey struct{}

func swarmGuards(ctx context.Context) []string {
	guards, _ := ctx.Value(swarmGuardKey{}).([]string)
	return guards
}

type swarmInput struct {
	iterator SwarmIterator
	ctx      context.Context
	claimed  atomic.Int64
}

func (s *swarmInput) Next(ctx context.Context) (Element, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.ctx.Err() != nil {
		return Element{}, false
	}
	if ctx == context.Background() || ctx == context.TODO() {
		element, ok := s.iterator.Next(s.ctx)
		if ok {
			s.claimed.Add(1)
		}
		return element, ok
	}
	ctx = context.WithValue(ctx, swarmGuardKey{}, swarmGuards(s.ctx))
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	defer cancel()
	element, ok := s.iterator.Next(ctx)
	if ok {
		s.claimed.Add(1)
	}
	return element, ok
}

func (s *swarmInput) Err() error { return s.iterator.Err() }

// Close belongs to the job coordinator, not individual instances.
func (s *swarmInput) Close() error {
	return errors.New("job: swarm iterator is owned by the coordinator")
}

func (js *JobService) runSwarm(parent context.Context, key string, obj any) (ran bool, err error) {
	if _, ok := obj.(interface{ SwarmConfig() SwarmConfig }); !ok {
		return false, nil
	}
	swarm, ok := obj.(SwarmObject)
	if !ok {
		return true, fmt.Errorf("swarm %q does not implement the complete job.SwarmObject contract", key)
	}
	defer func() {
		if v := recover(); v != nil {
			err = errors.Join(err, fmt.Errorf("swarm %q panicked: %v", key, v))
		}
	}()
	cfg := swarm.SwarmConfig()
	if cfg.SourceKey == "" {
		return true, fmt.Errorf("swarm %q requires a source key", key)
	}
	if cfg.Workers < 0 {
		return true, fmt.Errorf("swarm %q: workers cannot be negative", key)
	}
	if cfg.Workers == 0 {
		cfg.Workers = 1
	}
	objType := reflect.TypeOf(obj)
	if objType.Kind() != reflect.Pointer || reflect.ValueOf(obj).IsNil() {
		return true, fmt.Errorf("swarm %q must be a non-nil pointer", key)
	}
	provider, ok := js.Store.(swarmIteratorProvider)
	if !ok {
		return true, errors.New("job: store does not support swarm iterators")
	}
	it, err := provider.OpenSwarmIterator(cfg)
	if err != nil {
		return true, fmt.Errorf("open swarm source %q: %w", cfg.SourceKey, err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close swarm source %q: %w", cfg.SourceKey, closeErr))
		}
	}()
	held := append(append([]string(nil), swarmGuards(parent)...), key)
	ctx, cancel := context.WithCancel(context.WithValue(parent, swarmGuardKey{}, held))
	defer cancel()
	input := &swarmInput{iterator: it, ctx: ctx}
	var failed atomic.Int64
	var mu sync.Mutex
	var runErr error
	fail := func(err error) {
		mu.Lock()
		if runErr == nil {
			runErr = err
			cancel()
		}
		mu.Unlock()
	}
	var reportMu sync.Mutex
	reported := make(map[int]bool)
	report := func(ctx context.Context, element Element, itemErr error) error {
		if itemErr == nil {
			err := errors.New("job: cannot record a nil item error")
			fail(err)
			return err
		}
		reportMu.Lock()
		if reported[element.Overall] {
			reportMu.Unlock()
			err := fmt.Errorf("job: item %d reported more than once", element.Overall)
			fail(err)
			return err
		}
		reported[element.Overall] = true
		reportMu.Unlock()
		if err := swarm.RecordSwarmFailure(ctx, element, itemErr); err != nil {
			err = fmt.Errorf("record failure for %s[%d]: %w", element.StoreID, element.Local, errors.Join(itemErr, err))
			fail(err)
			return err
		}
		failed.Add(1)
		return nil
	}
	instances := make([]SwarmInstance, cfg.Workers)
	seen := map[uintptr]bool{reflect.ValueOf(obj).Pointer(): true}
	for i := range instances {
		instance, err := swarm.NewSwarmInstance(i, input, report)
		if err != nil {
			return true, fmt.Errorf("create swarm instance %d: %w", i, err)
		}
		v := reflect.ValueOf(instance)
		if !v.IsValid() || v.Type() != objType || v.IsNil() {
			return true, fmt.Errorf("create swarm instance %d: expected non-nil %s", i, objType)
		}
		if seen[v.Pointer()] {
			return true, fmt.Errorf("create swarm instance %d: instance is not distinct", i)
		}
		seen[v.Pointer()] = true
		instances[i] = instance
	}
	var wg sync.WaitGroup
	for _, instance := range instances {
		wg.Add(1)
		go func(instance SwarmInstance) {
			defer wg.Done()
			defer func() {
				if v := recover(); v != nil {
					fail(fmt.Errorf("swarm instance panicked: %v", v))
				}
			}()
			if err := instance.Upd(); err != nil {
				fail(fmt.Errorf("swarm instance update: %w", err))
			}
		}(instance)
	}
	wg.Wait()
	if runErr != nil {
		return true, runErr
	}
	if err := parent.Err(); err != nil {
		return true, err
	}
	if err := it.Err(); err != nil {
		return true, err
	}
	claimed, failures := input.claimed.Load(), failed.Load()
	if failures > claimed {
		return true, errors.New("job: more item failures than iterator claims")
	}
	summary := SwarmSummary{Claimed: claimed, Succeeded: claimed - failures, Failed: failures}
	if err := swarm.SwarmFinished(summary); err != nil {
		return true, fmt.Errorf("finish swarm %q: %w", key, err)
	}
	return true, nil
}
