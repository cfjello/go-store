# Core Store

The `store` package is the heart of go-store: a versioned, key-addressed object store backed by SQLite. Every stored object is registered under a unique key, described by metadata, and written as immutable, ULID-addressed versions.

## Creating a store

```go
// Singleton: the first call creates the store (and its database), later calls
// return the same instance. reset is honored on the first call only.
s := store.NewStoreService(false)

// Or build one around an existing database service:
db := database.New(false) // nil/":memory:" SQLITE_DB_URL => in-memory
s := store.New(db, false)
```

`reset=true` drops and recreates the schema on first construction — useful in tests, destructive otherwise.

## Registering objects

`Register` puts a key under store management and caches the live object for later use (validation, iterators, job runs):

```go
type CoffeeMaker struct{ data CoffeeMakerModel }

func (c *CoffeeMaker) Get() CoffeeMakerModel { return c.data }
func (c *CoffeeMaker) Set(v CoffeeMakerModel) error {
    c.data = v
    return nil
}

meta, err := s.Register(types.RegisterArgs{
	Key:       "maker-1",        // required, unique object key
	Object:    &CoffeeMaker{},   // required: pointer to the live object
	Init:      true,             // also write the first data version
	Check:     true,             // run struct-tag validation on every Set
	Fixed:     false,            // Fixed objects are excluded from job re-runs
	AlwaysRun: false,            // AlwaysRun objects re-run on every job execution
	ParentKey: "CoffeeMaker",    // optional schema/parent key; inherits deps + notify list
	DependsOn: types.Dependencies{DependsOn: []string{"water-1", "beans-1"}},
	NotifyTo:  types.NotifyList{"dashboard"},
})
```

Rules:

- `Key` and a non-nil `Object` implementing `Get() T` and `Set(T) error` are required. The field holding `T` can be private and have any name. `Set` changes the object in memory; it must not write or publish a version.
- The optional `Upd() error` is a separate job update method. Objects without it are marked `Fixed`.
- Use `RegisterRaw` for complete JSON payloads without Go methods, including plain static data. Raw objects are fixed; the reader chooses the decoding type. HTTP registration uses this path.
- `Init: true` also writes the first version. A failed initialization returns an error.
- When `ParentKey` differs from `Key`, the child merges the parent's dependency list and notify list with its own.
- `Register` records the declared payload type in `MetaData.TypeInfo` and `TypeID`. The store enforces it for typed writes and reads.

After reopening a database, call `s.Bind(key, object)` to attach a correctly typed Go object without overwriting its policy. Raw payloads do not need binding for reads.

### Migration

Back up the database and stop writers before migrating. Replace exported `Data` field discovery with explicit `Get` and `Set` methods, and rename no-argument job `SetData() error` to `Upd() error`. Use `RegisterRaw` for new data without methods. For existing typed metadata without a type ID, `Bind` verifies the recorded payload type and adds the ID while preserving settings. For existing raw data, `BindRaw(key, sample)` marks its metadata as raw and fixed without rewriting versions; use `nil` as the sample to decode iterator values as ordinary JSON. Type changes require an explicit data migration. Previously lost nested payload fields cannot be recovered by this migration.

`IsRegistered(key)` (alias `Has(key)`) reports whether a key is registered. `IsPublished(key)` reports whether it has been initialized with data.

## Writing versions: Set

Every `Set` writes a **new version** of the object. Generated [ULID](https://github.com/oklog/ulid) store IDs increase in insertion order. Supply distinct IDs when overriding them:

```go
meta, err := s.Set(types.SetArgs{
	Key:       "maker-1",       // must be registered
	Object:    maker,           // typed object or a value of its payload type
	StoreId:   "",              // normally empty; a new ULID is generated per version
	JobId:     "job-42",        // optional run correlation ID; defaults to the store ID
	Check:     types.CheckNone, // CheckOn/CheckSkip override the registered Check flag
	ParentKey: "",              // defaults to Key
	Fixed:     nil,             // nil keeps the registered flag; types.Ptr(true) changes it
	AlwaysRun: nil,
})
```

- `GetCurrStoreID(key)` returns the highest store ID for a key; with custom IDs this can differ from the latest insertion.
- Typed objects persist the complete value returned by `Get`; raw objects persist the complete supplied value, including any fields named `data`.
- `Fixed` may only be flipped via `SetArgs.Fixed` **before** the object is initialized; afterwards it is frozen.
- Payload types are checked for typed keys on every write, even with `CheckSkip`. `Check: types.CheckOn` also validates the cached object (see the [Validation guide](validation_user_guide.md)).
- A successful `Set` fires change notifications to every object on the key's notify list (see [Notifications](notifications_user_guide.md)).

## Publishing

`Publish` writes a version like `Set` but additionally copies it to the attached persist layer when one is configured (see [Database modes](database_user_guide.md#the-persist-layer)):

```go
ok := s.Publish(types.SetArgs{Key: "maker-1", Object: maker})
```

Publish requires a registered key and enforces typed payloads. It returns a plain `bool` and logs failures. It also fires change notifications.

## Version retention

Cleanup is opt-in per registered key:

```go
_, err := s.Register(types.RegisterArgs{
    Key:       "maker-1",
    Object:    maker,
    Retention: &types.RetentionConfig{MaxVersions: 100},
})
```

The limit can also be changed at any time with `Threshold`:

```go
err := s.Threshold("maker-1", 20) // keep 20 versions
err = s.Threshold("maker-1", 0)   // remove the limit
```

There is no default limit. Registering without `Retention`, or with an empty `RetentionConfig`, leaves the key's current limit unchanged; only `Threshold(key, 0)` removes it. A negative limit is invalid, and `Threshold` requires a registered key. A job's run-graph key (`<root>_job`) inherits the root key's limit unless it has its own.

Cleanup starts after registration, threshold changes or writes and resumes after database startup; it runs in background batches and deletes older versions, including their published copies. SQLite operations and the short-lived coordination locks can still contend with reads and writes.

The limit is soft: the latest inserted versions, versions protected by running jobs or iterators, and the highest-ID row in each database layer are retained. The latter preserves current-ID and fallback reads. An open iterator holds its current version until restock or `Close`; restocking and all-version iterators also protect unread versions. Always close iterators. A running job pins its selected clean and fixed inputs. For a dirty node it protects the version that was current when the node was launched and everything newer, so older versions can still be pruned during the run.

To keep a historical ID beyond a single `Get`, explicitly pin it before it can be pruned:

```go
release, err := s.PinVersion("maker-1", storeID)
if err != nil {
    return err // the version may already have been deleted
}
defer release()
```

`GetCurrStoreID` alone does not pin an ID. Update methods that read historical IDs outside their job graph, or older than the version current at node launch, must pin them explicitly. Old run-graph snapshots and pagination cursors do not pin their referenced versions; historical reads can fail after cleanup.

Cleanup coordinates cooperating processes through SQLite, using the main database in file mode or the attached database in memory mode. All processes must use this version of the library and the same coordination database, with reliable SQLite filesystem locking; direct SQL writes or deletions bypass the protection. Pins and short-lived read/write holds are stored in SQLite, so even reads require database write access. See [Database and Persistence](database_user_guide.md#retention-lock-recovery) for crash recovery.

## Reading objects

```go
var maker CoffeeMakerModel
obj, err := s.Get("", "maker-1", &maker) // "" resolves the latest version
// obj == &maker; err non-nil on failure

pinned, err := s.Get("01J9X7...", "maker-1", &maker) // exact version by store ID
```

- Pass an empty `storeID` to read the newest version; pass a store ID to pin one.
- For typed keys, pass a pointer to the payload type, or a matching object whose `Set` method receives the decoded payload. `Set` errors are returned. Alternatively, `store.GetTyped[T](s, storeID, key)` returns `T`.
- For raw keys, the caller chooses a JSON decoding destination. Go's JSON decoder does not guarantee that the chosen type is semantically correct.
- When both key and store ID are provided, they must refer to the same object.
- The special ID `"0000"` is the store's zero value and is rejected.

## Metadata

Each registered key has a `types.MetaData` record:

```go
meta, err := s.GetMeta("maker-1") // optional second arg: schema key fallback
ok := s.SetMeta("maker-1", meta)  // persist a modified record
```

Important fields: `Key`, `Init`, `Fixed`, `Check`, `AlwaysRun`, `ParentKey`, `DependsOn`, `NotifyTo`, `SoftDel`, `TypeInfo`, `TypeID`, `Raw`. Prefer the dedicated helpers (`SetDeps`, `SetNotify`, …) over editing metadata by hand.

## Removing objects: soft delete

```go
ok := s.UnRegister("maker-1")
```

`UnRegister` performs a **soft delete**: the metadata's `SoftDel` field is stamped with a new ULID. The key stops resolving (iterators refuse to open it), but historical versions remain in the database.

## The object cache

`Register` caches the live object pointer under its key. The cache drives validation, iterator restock, and job execution:

```go
obj, ok := s.GetCache("maker-1")
s.SetCache("maker-1", obj)   // replace
s.DeleteCache("maker-1")     // remove one
s.ClearCache()               // remove all
```

Keep the cached pointer in sync with the data you `Set` — jobs and iterators call methods on the cached object, not on a freshly loaded copy.

## Error conventions

- `Register`, `Set`, `Get`, `GetMeta` return descriptive errors; empty keys and nil objects are rejected up front.
- `Publish`, `SetMeta`, `UnRegister`, `IsRegistered`, `Has`, `IsPublished` report through `bool`.

## Next steps

- [Dependencies](dependencies_user_guide.md) — declare what an object is built from.
- [Notifications](notifications_user_guide.md) — push change events to consumers.
- [Jobs](jobs_user_guide.md) — recompute objects in dependency order.
