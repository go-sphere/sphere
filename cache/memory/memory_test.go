package memory

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/ristretto/v2"
	"github.com/go-sphere/sphere/cache"
)

// TestCloseOwnership pins the ownership rule: Close releases only a ristretto
// cache this Cache created. Getting it wrong is silent in both directions —
// a leak, or a shared cache closed out from under its owner, which ristretto
// then reports as an ordinary miss rather than an error.
func TestCloseOwnership(t *testing.T) {
	ctx := context.Background()

	t.Run("injected", func(t *testing.T) {
		inner, err := ristretto.NewCache(&ristretto.Config[string, []byte]{
			NumCounters: 100,
			MaxCost:     1000,
			BufferItems: 64,
		})
		if err != nil {
			t.Fatalf("new ristretto: %v", err)
		}
		t.Cleanup(inner.Close)

		c := NewMemoryCacheWithRistretto(inner, false, false)
		if err := c.Set(ctx, "k", []byte("v")); err != nil {
			t.Fatalf("Set: %v", err)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if _, found := inner.Get("k"); !found {
			t.Fatalf("injected ristretto cache must stay open after Close")
		}
	})

	t.Run("owned", func(t *testing.T) {
		c := NewByteCache()
		if err := c.Set(ctx, "k", []byte("v")); err != nil {
			t.Fatalf("Set: %v", err)
		}
		if _, found, err := c.Get(ctx, "k"); err != nil || !found {
			t.Fatalf("seed not stored: found=%v err=%v", found, err)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if _, found, err := c.Get(ctx, "k"); !errors.Is(err, cache.ErrClosed) || found {
			t.Fatalf("owned cache must report ErrClosed after Close: found=%v err=%v", found, err)
		}
	})
}

// TestCloseConcurrentOperations pins that Close may race with any other method.
// task.Group stops the members of a stage concurrently, so an in-flight request can still
// be writing while the cache is torn down. ristretto sets its own closed flag
// last, after closing setBuf and the stop channel, so reaching it during that
// window parks Set on Wait forever or panics with "send on closed channel".
func TestCloseConcurrentOperations(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		op   func(c *ByteCache) error
	}{
		{"Set", func(c *ByteCache) error { return c.Set(ctx, "k", []byte("v")) }},
		{"SetWithTTL", func(c *ByteCache) error { return c.SetWithTTL(ctx, "k", []byte("v"), time.Minute) }},
		{"Del", func(c *ByteCache) error { return c.Del(ctx, "k") }},
		{"DelAll", func(c *ByteCache) error { return c.DelAll(ctx) }},
		{"Get", func(c *ByteCache) error { _, _, err := c.Get(ctx, "k"); return err }},
		{"Sync", func(c *ByteCache) error { return c.Sync() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each cache allocates defaultNumCounters counters, so the iteration
			// count is kept low enough to stay cheap under -race. The failure
			// modes this guards against (deadlock on Wait, send on closed
			// channel) reproduce within a handful of rounds.
			for range 25 {
				c := NewByteCache()

				var wg sync.WaitGroup
				start := make(chan struct{})
				wg.Go(func() {
					<-start
					// Either outcome is valid; neither may deadlock or panic.
					if err := tc.op(c); err != nil && !errors.Is(err, cache.ErrClosed) {
						t.Errorf("unexpected error: %v", err)
					}
				})
				wg.Go(func() {
					<-start
					if err := c.Close(); err != nil {
						t.Errorf("Close: %v", err)
					}
				})
				close(start)
				wg.Wait()
			}
		})
	}
}

// TestCloseIsIdempotent pins that repeated Close calls stay safe, which the
// staged shutdown path relies on when a Stop is retried after a timeout.
func TestCloseIsIdempotent(t *testing.T) {
	c := NewByteCache()
	for i := range 3 {
		if err := c.Close(); err != nil {
			t.Fatalf("Close #%d: %v", i+1, err)
		}
	}
}

// TestSetAllowAsyncWritesConcurrent guards allowAsyncWrites against being
// turned back into a plain field: Set reads it on every call while
// SetAllowAsyncWrites writes it. The failure is a data race, so this only
// reports under -race (see the verify target).
func TestSetAllowAsyncWritesConcurrent(t *testing.T) {
	ctx := context.Background()
	c := NewByteCache()
	t.Cleanup(func() { _ = c.Close() })

	const iterations = 2000

	var wg sync.WaitGroup
	errCh := make(chan error, 1)

	wg.Go(func() {
		for range iterations {
			if err := c.Set(ctx, "k", []byte("v")); err != nil {
				errCh <- err
				return
			}
		}
	})
	wg.Go(func() {
		for i := range iterations {
			c.SetAllowAsyncWrites(i%2 == 0)
		}
	})

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Set: %v", err)
	}
}

func TestGetDelIsAtomicWithSet(t *testing.T) {
	ctx := context.Background()
	c := NewMemoryCache[string]()
	t.Cleanup(func() { _ = c.Close() })

	const attempts = 20_000
	for i := range attempts {
		if err := c.Set(ctx, "k", "old"); err != nil {
			t.Fatalf("seed attempt %d: %v", i, err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var got string
		var found bool
		wg.Go(func() {
			<-start
			if err := c.Set(ctx, "k", "new"); err != nil {
				t.Errorf("Set attempt %d: %v", i, err)
			}
		})
		wg.Go(func() {
			<-start
			var err error
			got, found, err = c.GetDel(ctx, "k")
			if err != nil {
				t.Errorf("GetDel attempt %d: %v", i, err)
			}
		})
		close(start)
		wg.Wait()

		final, exists, err := c.Get(ctx, "k")
		if err != nil {
			t.Fatalf("Get attempt %d: %v", i, err)
		}
		if found && got == "old" && !exists {
			t.Fatalf("non-linearizable result at attempt %d: GetDel returned old value and deleted concurrent Set", i)
		}
		if err := c.Del(ctx, "k"); err != nil {
			t.Fatalf("cleanup attempt %d (final=%q): %v", i, final, err)
		}
	}
}

// TestUpdateMaxCostCapacity pins that MaxCost counts what the constructors
// document — items for NewMemoryCache, value bytes for NewByteCache — and not
// ristretto's internal per-item overhead on top.
func TestUpdateMaxCostCapacity(t *testing.T) {
	ctx := context.Background()

	t.Run("items", func(t *testing.T) {
		c := NewMemoryCache[int]()
		t.Cleanup(func() { _ = c.Close() })
		c.UpdateMaxCost(100)
		for i := range 100 {
			if err := c.Set(ctx, fmt.Sprintf("k%d", i), i); err != nil {
				t.Fatalf("Set: %v", err)
			}
		}
		if n := countPresent(t, c, 100); n != 100 {
			t.Fatalf("present after 100 sets with UpdateMaxCost(100) = %d, want 100", n)
		}
	})

	t.Run("bytes", func(t *testing.T) {
		c := NewByteCache()
		t.Cleanup(func() { _ = c.Close() })
		c.UpdateMaxCost(1000)
		for i := range 10 {
			if err := c.Set(ctx, fmt.Sprintf("k%d", i), make([]byte, 100)); err != nil {
				t.Fatalf("Set: %v", err)
			}
		}
		if n := countPresent(t, c, 10); n != 10 {
			t.Fatalf("present after 10x100B sets with UpdateMaxCost(1000) = %d, want 10", n)
		}
	})
}

// TestZeroCostEntriesAreBounded pins that entries whose cost function would
// return 0 (or that have no cost function) still count against MaxCost, so
// eviction applies to them.
func TestZeroCostEntriesAreBounded(t *testing.T) {
	ctx := context.Background()

	t.Run("nil cost function", func(t *testing.T) {
		c := NewMemoryCacheWithCost[int](nil)
		t.Cleanup(func() { _ = c.Close() })
		c.UpdateMaxCost(10)
		const n = 1000
		for i := range n {
			if err := c.Set(ctx, fmt.Sprintf("k%d", i), i); err != nil {
				t.Fatalf("Set: %v", err)
			}
		}
		if err := c.Sync(); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if got := countPresent(t, c, n); got > 50 {
			t.Fatalf("present after %d sets with UpdateMaxCost(10) = %d, want <= 50", n, got)
		}
	})

	t.Run("empty byte values", func(t *testing.T) {
		c := NewByteCache()
		t.Cleanup(func() { _ = c.Close() })
		c.UpdateMaxCost(1000)
		const n = 20000
		for i := range n {
			if err := c.Set(ctx, fmt.Sprintf("k%d", i), []byte{}); err != nil {
				t.Fatalf("Set: %v", err)
			}
		}
		if err := c.Sync(); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if got := countPresent(t, c, n); got > 2000 {
			t.Fatalf("present after %d empty sets with UpdateMaxCost(1000) = %d, want <= 2000", n, got)
		}
	})
}

func countPresent[T any](t *testing.T, c *Cache[T], n int) int {
	t.Helper()
	present := 0
	for i := range n {
		ok, err := c.Exists(context.Background(), fmt.Sprintf("k%d", i))
		if err != nil {
			t.Fatalf("Exists: %v", err)
		}
		if ok {
			present++
		}
	}
	return present
}

func TestDelAllConcurrentWithWrites(t *testing.T) {
	ctx := context.Background()
	c := NewByteCache()
	defer func() { _ = c.Close() }()

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for j := range 50 {
				_ = c.Set(ctx, fmt.Sprintf("k:%d:%d", i, j), []byte("v"))
			}
		})
	}
	wg.Go(func() {
		for range 10 {
			_ = c.DelAll(ctx)
		}
	})
	wg.Wait()
}
