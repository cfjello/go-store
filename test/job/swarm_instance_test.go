package job_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/cfjello/go-store/pkg/job"
	"github.com/cfjello/go-store/pkg/store"
	"github.com/cfjello/go-store/pkg/types"
)

type instanceOutput struct {
	mu       sync.Mutex
	values   map[int]int
	failures int
}

type reusableConsumer struct {
	cfg    job.SwarmConfig
	input  job.SwarmIterator
	report job.SwarmFailureReporter
	output *instanceOutput
}

func (*reusableConsumer) Get() int      { return 0 }
func (*reusableConsumer) Set(int) error { return nil }
func (c *reusableConsumer) Upd() error {
	for {
		el, ok := c.input.Next(context.Background())
		if !ok {
			return c.input.Err()
		}
		v := el.Value.(int)
		if v == 2 {
			if err := c.report(context.Background(), el, errors.New("bad item")); err != nil {
				return err
			}
			continue
		}
		c.output.mu.Lock()
		c.output.values[v]++
		c.output.mu.Unlock()
	}
}
func (c *reusableConsumer) SwarmConfig() job.SwarmConfig { return c.cfg }
func (c *reusableConsumer) NewSwarmInstance(_ int, input job.SwarmIterator, report job.SwarmFailureReporter) (job.SwarmInstance, error) {
	return &reusableConsumer{input: input, report: report, output: c.output}, nil
}
func (c *reusableConsumer) RecordSwarmFailure(context.Context, job.Element, error) error {
	c.output.mu.Lock()
	c.output.failures++
	c.output.mu.Unlock()
	return nil
}
func (*reusableConsumer) SwarmFinished(job.SwarmSummary) error { return nil }

func TestSameConsumerUpdWorksWithOrWithoutSwarm(t *testing.T) {
	s := store.New(nil, false)
	for _, mode := range []string{"single", "swarm"} {
		t.Run(mode, func(t *testing.T) {
			sourceKey := "same-consumer-source-" + mode
			if _, err := s.RegisterRaw(types.RegisterArgs{Key: sourceKey, Object: []int{1, 2, 3}, Init: true}); err != nil {
				t.Fatal(err)
			}
			output := &instanceOutput{values: make(map[int]int)}
			consumer := &reusableConsumer{cfg: job.SwarmConfig{SourceKey: sourceKey, Workers: 2}, output: output}
			if mode == "single" {
				it, err := s.OpenIter(store.OpenOpts{Key: sourceKey})
				if err != nil {
					t.Fatal(err)
				}
				defer it.Close()
				consumer.input = it
				consumer.report = consumer.RecordSwarmFailure
				if err := consumer.Upd(); err != nil {
					t.Fatal(err)
				}
			} else {
				key := "same-consumer-job"
				if _, err := s.Register(types.RegisterArgs{Key: key, Object: consumer, Init: true, AlwaysRun: true}); err != nil {
					t.Fatal(err)
				}
				if err := runSwarmJob(s, key); err != nil {
					t.Fatal(err)
				}
			}
			if output.values[1] != 1 || output.values[3] != 1 || len(output.values) != 2 || output.failures != 1 {
				t.Fatalf("output=%v failures=%d", output.values, output.failures)
			}
		})
	}
}

func TestSwarmRejectsReusedInstance(t *testing.T) {
	s := store.New(nil, false)
	sourceKey, key := "swarm-reused-source", "swarm-reused-consumer"
	if _, err := s.RegisterRaw(types.RegisterArgs{Key: sourceKey, Object: []int{1}, Init: true}); err != nil {
		t.Fatal(err)
	}
	reused := &testSwarm{}
	consumer := &testSwarm{cfg: job.SwarmConfig{SourceKey: sourceKey, Workers: 2}}
	consumer.factory = func(int) (job.SwarmInstance, error) { return reused, nil }
	if _, err := s.Register(types.RegisterArgs{Key: key, Object: consumer, Init: true, AlwaysRun: true}); err != nil {
		t.Fatal(err)
	}
	if err := runSwarmJob(s, key); err == nil {
		t.Fatal("swarm accepted a reused instance")
	}
}
