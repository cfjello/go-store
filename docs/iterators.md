# Iterators

Iterators live in the `store` package, in [Iterate.go](../pkg/store/Iterate.go). An iterator walks one registered object. It is a pointer you pass between functions. The position and the overall counter live in the iterator, not in the caller.

There is no name registry and no SQLite cursor. `Next` is a shared pull: each call, including a call from another goroutine, consumes the next element.

`OpenVersionIter` separately walks the complete retained versions of one key. Descending order is not supported.

## Open

```go
it, err := s.OpenIter(store.OpenOpts{
    Key:     "maker-1",
    StoreID: "",          // empty: latest row for Key
    JobID:   "job-1",     // recorded only; not used to select rows
    Restock: true,
    PrefetchPercent: 20,  // optional: fetch when at most 20% remains
})
if err != nil {
    return err
}
defer it.Close()
```

| Field | Rule |
|---|---|
| `Key` | Registered object key. Required when `StoreID` is empty. |
| `StoreID` | One stored row, a ULID from `util.Ulid`. Required when `Key` is empty. `0000` is treated as empty. |
| `JobID` | Stored on the iterator and returned by `JobID`. It does not filter rows. |
| `Restock` | Follow existing continuations, then run a dependency-aware job when needed. |
| `PrefetchPercent` | `0` disables prefetch; `1`–`100` starts one next-batch fetch when that percentage or less remains. Requires `Restock`. |

Provide at least one of `Key` and `StoreID`.

- `StoreID` empty, `Key` set: resolve the latest row with `GetCurrStoreID`, then `Get` that row. That is the highest store id.
- `Key` empty, `StoreID` set: read the row, and use its `meta_key` as the object key. The key must be registered.
- Both set: load that store id. It must belong to `Key`. A newer `Set` does not change this iterator.

Opening fails when the key is missing, not registered, or soft-deleted, when the store id does not exist, or when it belongs to a different key.

`OpenIter` does not keep the pointer. Pass `*store.Iter`. Copying the struct is not safe.
An open iterator pins its bound version until it switches versions or is closed. With restock enabled, unread continuations are also protected.

## Read

```go
for {
    el, ok := it.Next(ctx)
    if !ok {
        return it.Err()
    }
    item := el.Value.(Item)
    _ = el.Local   // index in the current store id, resets after restock
    _ = el.Overall // aggregated count, does not reset
    _ = el.StoreID // row this element came from
}
```

`Next` returns one `Element`. `Value` is the element by value. The caller casts it. `Local` is the index inside the collection of that store id, and goes back to 0 when restock binds a new row. `Overall` starts at 0 and counts every element this iterator has yielded. `StoreID` stays with the element, so another caller can restock without changing an element you already took.

`store.Element` is an alias of `job.Element` so the same consumer can accept
an ordinary iterator or a swarm iterator. Its reflected package/type identity
is therefore `job.Element`.

`ctx` may be nil. `Next` then uses `context.Background()`. Buffered elements are returned even if the context is cancelled. Cancellation stops that caller's wait without making the iterator fail. A fetch started on demand uses the initiating caller's context; other waiters can retry if it is cancelled. An optional prefetch continues independently of that caller until `Close` or completion. A running update method does not receive the context and cannot be forcibly interrupted.

A clean end returns `false` and leaves `Err` nil. Check `Err` after `Next` returns false.

| Method | Effect |
|---|---|
| `Next(ctx) (Element, bool)` | Consume one element. `Local` resets per store id. `Overall` does not. |
| `Count()` | How many elements have been yielded. Same as the next overall index. Not reset by restock. |
| `Key()` | Registered key, including one resolved from `StoreID`. |
| `StoreID()` | Store id currently bound. After restock this is the new id. |
| `JobID()` | Job id from open. |
| `Err()` | Sticky restock or load error, or `ErrClosed`. Nil after a clean end. |
| `Close()` | Mark the iterator finished, wake waiters, and wait for any active fetch to release its resources. |

`StoreID()` is the object the iterator is bound to now. Under concurrent `Next` it can move ahead of an element another caller already took. Use `Element.StoreID` for the row an element came from.

## One object, one collection

The stored payload is decoded into a new value, not taken from the live cache. For typed keys the cache supplies the payload type and, when restocking, the update method. Raw keys can be read without a cached object.

Iterator payloads must be ordinary JSON data. Their serialized fields may use
ordinary pointers, slices, arrays, maps, structs, and scalar values, but not
custom JSON or text marshal/unmarshal methods, non-empty interfaces, functions,
channels, or other unsupported types. For example, `time.Time` and
`json.RawMessage` have custom codecs and are rejected as typed iterator
payloads. Represent such values as ordinary JSON data instead. This restriction
applies to element and version iterators, including caller-selected raw decode
types; normal store `Get` and `Set` are unchanged. Types are checked before
decoding. JSON decoding reconstructs nested data independently; there is no
additional per-element deep-copy operation.

A slice, array, or map is a collection. Everything else is a collection of one. A struct is one element, not one element per field. A stored graph is one element unless you stored it as a slice or a map.

| Stored value | What `Next` returns |
|---|---|
| `"solo"` or a struct | that value, once |
| `[]string{"a","b"}` | `"a"`, then `"b"` |
| `map[string]string{"b":"2","a":"1"}` | the values, in sorted key order: `"1"`, then `"2"` |
| empty slice | nothing |
| JSON `null` | one nil element |

Map order is sorted with `fmt.Sprint` of the key so a walk is repeatable. That is not a user-facing order option. There is no descending mode.

JSON is decoded into the registered type, so a `[]string` yields strings and a struct yields that struct. A type that does not match the stored JSON fails at open.

The current collection is the window. There is no separate limit field. `Next` returns every element of this store id, then either stops or restocks.

## Restock

Set `Restock: true` only when each newer version is a **continuation** of the previous version, not a complete replacement dataset. This is an iterator option, not a registration property.

After exhausting a collection, the iterator first consumes existing newer versions in insertion order. If none exists, it uses the store's automatically created job service to rebuild the dependency graph, update dirty dependencies, and run the root's `Upd() error` method. The graph is rebuilt for each restock, so dependency changes are observed. Competing restock jobs coordinate through SQLite and recheck for an already-created continuation.

```go
func (w *words) Upd() error {
    if done {
        return nil
    }
    _, err := persistNextPage()
    return err
}
```

The job does not return an ID: the iterator finds the next stored version. A job that creates no version ends iteration cleanly. A non-nil update error is sticky. `Local` resets on each switch; `Overall` continues.

An empty continuation is a clean end if no later version is already available.

`Restock: false` never calls the method. The iterator ends when the opened collection ends.

The source job runs outside the iterator mutex. Waiters remain attached to the
same iterator and resume when it switches to the next batch; the switch happens
only after the current batch has been handed out. Workers can still be
processing elements from the previous batch. Source updates must not wait on
the same iterator or on application mutexes held by callers waiting for that
update: Go cannot resolve such a circular wait. A missing method, a method
that requires arguments, or a panic fails the restock.

### Optional prefetch

Set `PrefetchPercent` to a value from `1` to `100` to start fetching when the
remaining count is at most that percentage of the current batch, rounded up.
Only one next batch is fetched at a time; it remains separate until the
current batch is exhausted. Already buffered elements stay available during
the fetch. A prefetch failure is reported when the next batch is needed,
after buffered elements are delivered. A prefetch may publish a continuation
and trigger notifications earlier than an on-demand restock. Closing wakes
waiting callers, cancels the fetch, and waits for cleanup; an update method
already running cannot be forcibly interrupted, so `Close` can wait for it.

`JobID` is not passed to the method; the iterator only records the value from open.

## All complete versions

```go
it, err := s.OpenVersionIter("maker-1")
if err != nil {
    return err
}
defer it.Close()
for {
    version, ok := it.Next(ctx)
    if !ok {
        return it.Err()
    }
    payload := version.Value // complete typed data payload
    _ = payload
    _ = version.StoreID
    _ = version.JobID
}
```

`Next` returns retained versions in insertion order. Values are freshly decoded, detached copies: Go does not provide read-only references. Concurrent calls share the cursor. A clean `false` is temporary: call `Next` again after a later write. Cancellation is not sticky. Other errors are sticky; `Close` releases protection and returns any release error.

Use `store.OpenTypedVersionIter[T](s, key)` to get `TypedVersion[T]` values instead of `any`. For a typed key, `T` must match its registered payload type. For raw data, `T` is the reader's chosen JSON decoding type.
The untyped iterator decodes raw values using the locally registered sample's type, or ordinary JSON types if no sample is bound. Use `OpenTypedVersionIter[any]` for heterogeneous raw versions.

The iterator protects its current and unread versions until it advances or closes. Versions already pruned before opening cannot be recovered. Pre-existing rows are backfilled in ID order because their original insertion order is unknown. Use distinct store IDs for distinct versions. Raw SQL writes bypass the ordering ledger and retention coordination.

## Share the pointer

```go
func take(it *store.Iter) (store.Element, bool) {
    return it.Next(context.Background())
}
```

Several goroutines may call `Next` on the same pointer. Each element is delivered once. This is a work queue, not a view. A second full pass is a second `OpenIter`. There is no `Fork`, no `Reset`, and no bookmark.

Do not `Close` from one worker and expect the others to keep reading. `Close` finishes the iterator for every holder. After `Close`, `Next` returns false and `Err` returns `ErrClosed`.

```go
var wg sync.WaitGroup
for i := 0; i < workers; i++ {
    wg.Add(1)
    go func() {
        defer wg.Done()
        for {
            el, ok := it.Next(ctx)
            if !ok {
                return
            }
            handle(el.Value, el.Local, el.Overall)
        }
    }()
}
wg.Wait()
return it.Err()
```

A sticky restock error makes every `Next` return false, so the workers exit and `it.Err()` reports the cause.

## Errors

| Error | When |
|---|---|
| `ErrClosed` | `Err` after `Close`. |
| `store: iterator requires a key or a store id` | Both were empty. |
| `store: key "k" is not registered` | Open on an unknown key. |
| `store: key "k" is deleted` | Open after `UnRegister`. |
| `store: store id "..." belongs to "..."` | `StoreID` is a row for a different key. |
| `store: no current value` | `Key` is registered but has no data row. |
| `method Upd not found` | `Restock` is set and the cached object has no such method. |

A clean end is not an error.

## Limits

- Each iterator covers one registered key, not every instance of a schema.
- No iterator name, bookmark, seek, or reset. Resume by opening the store id you still have.
- No descending order and no mode switch. Slices and maps yield elements; other values yield themselves.
- The window is the current object. There is no numeric page size.
- The update method is no-argument and must persist its new version.
- Names and bookmarks are not written to the database. Nothing here survives a restart except the stored rows.