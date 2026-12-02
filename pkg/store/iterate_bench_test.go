package store

import (
	"context"
	"testing"
)

func BenchmarkIterNextBuffered(b *testing.B) {
	it := &Iter{elems: make([]any, 1024)}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if it.pos == len(it.elems) {
			it.pos = 0
		}
		if _, ok := it.Next(ctx); !ok {
			b.Fatal("iterator unexpectedly exhausted")
		}
	}
}

func BenchmarkIterNextRestockBuffered(b *testing.B) {
	it := &Iter{elems: make([]any, 1024), restock: true, prefetch: &iterPrefetch{}}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if it.pos == len(it.elems) {
			it.pos = 0
		}
		if _, ok := it.Next(ctx); !ok {
			b.Fatal("iterator unexpectedly exhausted")
		}
	}
}
