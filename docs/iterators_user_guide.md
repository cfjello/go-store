# Iterators

An iterator walks the elements of one stored object. Slices, arrays, and maps yield one element per entry; any other value (including a struct) is a one-element collection. Iterators are the way to consume large stored collections without loading them element by element by hand.

For the precise semantics — binding rules, restock, concurrency — see the in-depth reference: [Iterators](iterators.md).

## Open an iterator

```go
it, err := s.OpenIter(store.OpenOpts{
	Key:     "readings-1", // registered object key
	StoreID: "",           // empty = latest version of Key
	JobID:   "job-42",     // recorded on the iterator; does not filter rows
	Restock: false,
})
if err != nil {
	return err
}
defer it.Close()
```

You may open by `Key` (binds the newest store ID), by `StoreID` (the key is resolved from the row), or both (the row must belong to the key). Opening fails for unknown, unregistered, or soft-deleted keys.

`OpenIter` returns a `*store.Iter` — always pass the pointer; copying the struct is not safe.
It pins its current version against retention cleanup until restock or `Close`.

## Consume elements

```go
ctx := context.Background()
for {
	el, ok := it.Next(ctx)
	if !ok {
		break
	}
	reading := el.Value.(Reading)
	fmt.Println(el.Local, el.Overall, el.StoreID, reading)
}
if err := it.Err(); err != nil { // nil after a clean end
	return err
}
```

Each `Element` carries:

| Field | Meaning |
|---|---|
| `Value` | The element, by value. The caller casts it. |
| `Local` | Index within the collection of the current store ID. Resets on restock. |
| `Overall` | Running count across everything this iterator has yielded. Never resets. |
| `StoreID` | The row this element came from. |

`Next` is a shared pull: concurrent callers each consume distinct elements — position and counters live in the iterator.

## Restock: follow a live object

Use `Restock: true` only when each version continues the previous dataset rather than repeating it:

```go
it, err := s.OpenIter(store.OpenOpts{Key: "feed-1", Restock: true})
```

- Existing continuations are consumed in insertion order before any new work starts.
- When none exists, a job updates dirty dependencies and calls the object's update method (`SetData` by default). The job service is created automatically and the dependency graph is refreshed.
- If the job creates no version, iteration ends cleanly; an update error is reported by `Err()`.
- `Local` resets to 0 on the new row; `Overall` keeps counting.

## Iterate complete versions

```go
versions, err := s.OpenVersionIter("readings-1")
if err != nil {
	return err
}
defer versions.Close()
for {
	version, ok := versions.Next(ctx)
	if !ok {
		break
	}
	fmt.Println(version.StoreID, version.JobID, version.Value)
}
if err := versions.Err(); err != nil {
	return err
}
```

Each value is a detached, typed copy of the complete stored payload. The iterator is live: after a clean end, call `Next` again to see later writes. Close it to release protection of the current and unread versions. Already-pruned versions cannot be recovered.

## Inspect and stop

```go
n  := it.Count()    // elements yielded so far
k  := it.Key()      // registered key (resolved from StoreID when opened by ID)
id := it.StoreID()  // currently bound store ID
j  := it.JobID()    // job ID recorded at open
err := it.Err()     // sticky error, ErrClosed after Close, nil after a clean end
it.Close()          // finish; second call is a no-op
```

Cancelling the `ctx` passed to element `Next` stops a restock attempt without a sticky iterator error; buffered elements can still be returned. Update methods do not receive the context and cannot be forcibly interrupted.

## Limitations

- Descending order is not supported.
- The stored document is loaded fresh from the database into a new value of the registered type; the cache only supplies the type and, when restocking, the update method.
