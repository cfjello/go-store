# Jobs and Run Graphs

The `job` package turns dependency metadata into executable update flows. When an object's inputs change, the job service rebuilds the object's dependency DAG and recomputes every dirty node in leaves-first order by calling each object's update method.

## The update method contract

Every registered Go object implements `Get() T` and `Set(T) error`. A runnable object additionally implements the no-argument update method `Upd() error`:

```go
func (e *Espresso) Upd() error {
	// Re-read inputs, recompute, and store a new version of e.
	water := e.loadWater() // e.g. s.Get("", "water-1", &water)
	...
	_, err := e.store.Set(types.SetArgs{Key: "espresso-1", Object: e})
	return err
}
```

A missing method, a method that takes arguments, a panic, or a non-nil `error` result fails the run. Objects registered without this method are treated as standalone static data and marked `Fixed`, so job execution never tries to call it. Job runs are serialized per object key; a swarm intentionally runs distinct instances concurrently within one such run.

`Upd` must explicitly write a new version using the store when it produces one. The object's `Set(T)` only updates its in-memory payload; it must not publish. Raw registrations are fixed.

## Swarms: process a shared iterator in a job

A runnable typed object may also implement `job.SwarmObject`. When that node is
dirty, the job creates a shared iterator and independent instances of the
registered consumer's concrete pointer type. Each instance runs its normal
`Upd`; the job waits for them and calls `SwarmFinished` on the registered
object. The registered object's own `Upd` is not called for that run.
The object remains one registered key; instances are not registered.
Existing objects that do not implement `SwarmObject` work as before.

```go
type SwarmObject interface {
	SwarmConfig() job.SwarmConfig
	NewSwarmInstance(index int, input job.SwarmIterator, report job.SwarmFailureReporter) (job.SwarmInstance, error)
	RecordSwarmFailure(context.Context, job.Element, error) error
	SwarmFinished(job.SwarmSummary) error
}

type SwarmInstance interface { Upd() error }
```

For example, a consumer can use the same `Upd` with an ordinary iterator or
with the iterator supplied to its swarm instances:

```go
type result struct { Sum int; Failed int64 }
type sumState struct { mu sync.Mutex; sum int }

type consumer struct {
	store  *store.Store
	key    string
	config job.SwarmConfig
	data   result
	state  *sumState
	input  job.SwarmIterator
	report job.SwarmFailureReporter
	record func(context.Context, job.Element, error) error
}

func (c *consumer) Get() result { return c.data }
func (c *consumer) Set(v result) error { c.data = v; return nil }
func (c *consumer) Upd() error {
	for {
		el, ok := c.input.Next(context.Background())
		if !ok {
			return c.input.Err()
		}
		value, ok := el.Value.(int)
		if !ok {
			if err := c.report(context.Background(), el, fmt.Errorf("expected int, got %T", el.Value)); err != nil {
				return err
			}
			continue
		}
		c.state.mu.Lock()
		c.state.sum += value
		c.state.mu.Unlock()
	}
}
func (c *consumer) SwarmConfig() job.SwarmConfig { return c.config }
func (c *consumer) NewSwarmInstance(i int, input job.SwarmIterator, report job.SwarmFailureReporter) (job.SwarmInstance, error) {
	if i == 0 {
		c.state.mu.Lock()
		c.state.sum = 0
		c.state.mu.Unlock()
	}
	return &consumer{input: input, report: report, state: c.state}, nil
}
func (c *consumer) RecordSwarmFailure(ctx context.Context, el job.Element, err error) error {
	return c.record(ctx, el, err) // supply a durable recorder if retry is required
}
func (c *consumer) SwarmFinished(summary job.SwarmSummary) error {
	c.state.mu.Lock()
	c.data = result{Sum: c.state.sum, Failed: summary.Failed}
	c.state.mu.Unlock()
	_, err := c.store.Set(types.SetArgs{Key: c.key, Object: c.data})
	return err
}
```

Register the consumer normally with `Init: true`, initialized state, store,
key, source configuration, and a configured recorder;
use `AlwaysRun: true` if every job execution should process it. Register and
initialize the source separately. The example uses `context`, `fmt`, `sync`,
and the `job`, `store`, and `types` packages. The top-level `gostore` package
also exports `SwarmConfig`, `SwarmObject`, `SwarmInstance`,
`SwarmFailureReporter`, `SwarmSummary`, and `SwarmElement` aliases.

For a single direct call, assign an `*store.Iter` to `input` and a failure
reporter to `report`, then call `Upd` and close the iterator yourself. A swarm's
iterator is coordinator-owned: instances must not close it.

`SourceKey` is required. `StoreID` optionally selects an initial source version;
otherwise the latest is used. `Workers` is fixed for the run, defaults to one
when zero, and must not be negative. `PrefetchPercent` is optional and is
passed to the iterator; it requires `Restock`. `Restock` follows continuation versions
and runs the source job when necessary. The source's `Upd` can fetch and
publish the next database page; creating no version ends iteration. Use a
stable external cursor and continuation pages, not full replacement datasets.

Each claim goes to one instance on this in-process iterator. Instances need not
finish in input order; processing can overlap a fetch for the next page. The
factory must create distinct, independently usable pointers of exactly the
registered object's type. Synchronize any application state shared between
instances.
`SwarmFinished` receives claimed, successful, and recorded-failure counts
after all instances finish. Application code owns aggregation and publication.
`Succeeded` assumes each instance reports all of its item failures. As with a
direct `Upd`, an instance that returns early has not necessarily exhausted the
iterator; claims alone are not acknowledgements.

An instance calls the supplied `report` function for an item failure and may
continue if it returns nil. The function invokes the required failure recorder.
The job can
therefore finish successfully with `summary.Failed > 0`; persist or report
the summary in `SwarmFinished` if it must remain visible. Recorder errors,
instance update errors or panics, factory errors, iterator/restock errors, and
completion errors fail the job. A job failure cancels other instances'
iterator waits and joins them; a running `Upd` that does not return cannot be
forcibly stopped. Notification-run errors follow the usual `OnError` handling.

The recorder may run concurrently and must be safe for that. For eventual
retry, durably record the item or a recoverable source identifier and its error:
logging alone is not a retry queue. `StoreID` and `Local` identify a claimed
item, but the iterator may release its old version pin while that item is still
being processed, so the version can be pruned. Claims and checkpoints are not
durable; a failed job or crash can leave claimed work unfinished, and reruns
may repeat side effects. Make processing idempotent where necessary.

For restocking initiated by a swarm, the job service tracks its in-process job
waits and reports detected wait cycles. Already stored continuations can be
consumed without rejecting a dependency merely because it exists. Tracking
does not cover arbitrary application mutexes, direct iterator calls outside a
swarm context, or other processes. In particular, a source update must not
wait for a consumer that is waiting for that update. Direct `Upd` calls outside
the job service do not start a swarm. Worker counts are configured by the
application; `pkg/perf` does not resize them.

## Create the service

```go
s := store.NewStoreService(false)
js := job.NewJobService(s) // installs itself as the store's change notifier
```

`NewJobService` returns the service associated with that store. Construction wires notifications: every successful `Set`/`Publish` on a key enqueues runs for the keys on its notify list (see [Notifications](notifications_user_guide.md)). Restocking an iterator creates the per-store service automatically, without enabling notifications; call `NewJobService` explicitly to wire them. The service's public `Store` field is now a `job.Store` interface rather than a concrete `*store.Store`.

## Build and inspect the dependency graph

```go
g, err := js.DepsGraph("latte-1")       // DAG of key's transitive dependencies
order, err := js.ExecutionOrder(g)            // root first, deepest deps last
leavesFirst, err := js.ExecutionOrderLeavesFirst(g) // deps first, root last
```

- Cycles are detected and reported as errors (`dependency cycle detected: "a" -> "b"`).
- Vertices marked `Fixed` — and all of their descendants — are excluded from both orders. Use `Fixed` for immutable inputs.

## Run graphs

`RunGraph` builds the DAG for a root key, computes the leaves-first order, snapshots per-node state (store ID, level, `Fixed`, `AlwaysRun`, dependencies) into a `types.RunGraph`, and publishes that snapshot under the key `<root>_job`:

```go
rg, err := js.RunGraph("latte-1")
if err != nil {
	return err
}
fmt.Println(rg.Order) // e.g. [water-1 beans-1 espresso-1 milk-1 latte-1]
```

The snapshot is itself a stored object, so you can fetch it later via `Get` on `<root>_job`.

## Execute a run graph

```go
rg, err := js.ExecRunGraph("latte-1")
```

`ExecRunGraph` loads the newest `<root>_job` snapshot, refreshes every node's current store ID, and recomputes each **dirty** node by calling its update method:

- **Dirty leaf**: its store ID is older than the root's store ID (or it has no stored version yet).
- **Dirty non-leaf**: one or more of its children have a newer store ID.
- **`AlwaysRun`**: always dirty — the node recomputes on every execution.
- **`Fixed`**: never dirty — the node (and its subtree) is skipped.

Execution is level-aware: nodes at the same depth run concurrently, and moving up a branch waits for every deeper in-flight call to finish. A failed lookup or call stops later launches and is returned as an error; the partially updated `RunGraph` is discarded.

While execution is running, selected clean and fixed versions are protected from retention cleanup. For a dirty node, the version current at launch and everything newer stay protected until the run ends: update methods do not report their written store ID, so whatever they or other writers publish is kept. Older versions may be pruned during the run. Run-graph snapshots inherit the root key's version limit. Update methods that rely on older versions or on versions outside the graph must explicitly use `Store.PinVersion`; see [Version retention](store_user_guide.md#version-retention).

## Notification-driven runs

You rarely call `ExecRunGraph` directly. The standard flow is notification-driven:

```go
// 1. Declare the flow.
s.Register(types.RegisterArgs{Key: "water-1", Object: water, NotifyTo: types.NotifyList{"espresso-1"}})
s.Register(types.RegisterArgs{Key: "espresso-1", Object: espresso,
	DependsOn: types.Dependencies{DependsOn: []string{"water-1"}},
	NotifyTo:  types.NotifyList{"latte-1"}})
s.Register(types.RegisterArgs{Key: "latte-1", Object: latte,
	DependsOn: types.Dependencies{DependsOn: []string{"espresso-1", "milk-1"}}})

// 2. Change a leaf. espresso-1 recomputes, then latte-1, in the background.
_, err := s.Set(types.SetArgs{Key: "water-1", Object: water})

// 3. Drain the queue (tests and graceful shutdown).
js.WaitIdle()
```

Runs per key are coalesced — one running, at most one pending — so hot keys cannot stack unbounded work. Failures go to `js.OnError(key, err)` when set, otherwise to `log.Printf`.

## Controlling recomputation with flags

| Flag | Registration | Effect |
|---|---|---|
| `Fixed` | `RegisterArgs.Fixed` (changeable via `SetArgs.Fixed` only before `Init`) | Immutable input: excluded from execution order, never re-run. |
| `AlwaysRun` | `RegisterArgs.AlwaysRun` (changeable any time via `SetArgs.AlwaysRun`) | Recomputed on every execution, even when nothing upstream changed. |

## Error handling checklist

- `RunGraph` fails when the root is unregistered, a dependency is unregistered, or the dependency graph has a cycle.
- `ExecRunGraph` fails when there is no stored run graph for the key (call `RunGraph` first — `Notify` does this for you), when a dirty node has no cached object, or when an update method call fails.
- Dirty checks compare ULIDs as strings; because ULIDs are time-ordered, "newer" is "lexicographically larger".
