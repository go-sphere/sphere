package cache_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-sphere/confstore/codec"
	"github.com/go-sphere/sphere/cache"
	"github.com/go-sphere/sphere/cache/mcache"
	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/log/logbuffer"
	"golang.org/x/sync/singleflight"
)

// recordingCache wraps an mcache driver and records which write path the
// loader helpers chose. Optional errors make the writes or reads fail.
type recordingCache[T any] struct {
	*mcache.Map[string, T]

	mu              sync.Mutex
	setCalls        int
	setWithTTLCalls int
	lastTTL         time.Duration

	setErr error
	getErr error
}

func newRecordingCache[T any]() *recordingCache[T] {
	return &recordingCache[T]{Map: mcache.NewMapCache[T]()}
}

func (c *recordingCache[T]) Set(ctx context.Context, key string, val T) error {
	c.mu.Lock()
	c.setCalls++
	err := c.setErr
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return c.Map.Set(ctx, key, val)
}

func (c *recordingCache[T]) SetWithTTL(ctx context.Context, key string, val T, expiration time.Duration) error {
	c.mu.Lock()
	c.setWithTTLCalls++
	c.lastTTL = expiration
	err := c.setErr
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return c.Map.SetWithTTL(ctx, key, val, expiration)
}

func (c *recordingCache[T]) Get(ctx context.Context, key string) (T, bool, error) {
	if c.getErr != nil {
		var zero T
		return zero, false, c.getErr
	}
	return c.Map.Get(ctx, key)
}

func (c *recordingCache[T]) writes() (set, setWithTTL int, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.setCalls, c.setWithTTLCalls, c.lastTTL
}

func assertNotCached[T any](t *testing.T, c cache.ExpirableCache[T], key string) {
	t.Helper()
	_, found, err := c.Get(t.Context(), key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	if found {
		t.Fatalf("Get(%q) found an entry, want none", key)
	}
}

func TestGetExSingleflightNilInterfaceValue(t *testing.T) {
	c := mcache.NewMapCache[error]()
	builder := func(context.Context) (error, error) { return nil, nil }
	v, found, err := cache.GetEx(t.Context(), c, "k", builder, cache.WithSingleflight(&singleflight.Group{}))
	if v != nil || !found || err != nil {
		t.Fatalf("GetEx = (%v, %v, %v), want (nil, true, nil)", v, found, err)
	}
}

// TestGetExSingleflightBuildsOnce holds the builder on a gate until every
// caller has joined the in-flight call, so the "exactly once" assertion does
// not depend on scheduler timing. synctest.Wait returns only once every
// goroutine in the bubble is durably blocked: one inside the builder on the
// gate, the rest waiting on the singleflight call.
func TestGetExSingleflightBuildsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		c := mcache.NewMapCache[string]()
		group := &singleflight.Group{}
		gate := make(chan struct{})

		var calls atomic.Int32
		builder := func(context.Context) (string, error) {
			calls.Add(1)
			<-gate
			return "shared", nil
		}

		const n = 8
		type result struct {
			val   string
			found bool
			err   error
		}
		results := make([]result, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				v, found, err := cache.GetEx(ctx, c, "k", builder, cache.WithSingleflight(group))
				results[i] = result{v, found, err}
			})
		}

		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("builder calls while gated = %d, want 1", got)
		}
		close(gate)
		wg.Wait()

		if got := calls.Load(); got != 1 {
			t.Fatalf("builder calls = %d, want 1", got)
		}
		for i, r := range results {
			if r.err != nil || !r.found || r.val != "shared" {
				t.Fatalf("caller %d = (%q, %v, %v), want (\"shared\", true, nil)", i, r.val, r.found, r.err)
			}
		}
		val, found, err := c.Get(ctx, "k")
		if err != nil || !found || val != "shared" {
			t.Fatalf("backfilled entry = (%q, %v, %v), want (\"shared\", true, nil)", val, found, err)
		}
	})
}

// TestGetExSingleflightErrorSharedAndNotCached checks that every caller
// joined to a failing build receives the builder error and nothing is cached.
func TestGetExSingleflightErrorSharedAndNotCached(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		c := mcache.NewMapCache[int]()
		group := &singleflight.Group{}
		gate := make(chan struct{})
		buildErr := errors.New("build failed")

		var calls atomic.Int32
		builder := func(context.Context) (int, error) {
			calls.Add(1)
			<-gate
			return 42, buildErr
		}

		const n = 4
		errs := make([]error, n)
		vals := make([]int, n)
		founds := make([]bool, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				vals[i], founds[i], errs[i] = cache.GetEx(ctx, c, "k", builder, cache.WithSingleflight(group))
			})
		}
		synctest.Wait()
		close(gate)
		wg.Wait()

		if got := calls.Load(); got != 1 {
			t.Fatalf("builder calls = %d, want 1", got)
		}
		for i := range n {
			if !errors.Is(errs[i], buildErr) || founds[i] || vals[i] != 0 {
				t.Fatalf("caller %d = (%d, %v, %v), want (0, false, %v)", i, vals[i], founds[i], errs[i], buildErr)
			}
		}
		assertNotCached[int](t, c, "k")
	})
}

// ctxCheckingCache fails writes made under a done ctx, as a network backend
// would.
type ctxCheckingCache[T any] struct {
	*mcache.Map[string, T]
}

func (c ctxCheckingCache[T]) Set(ctx context.Context, key string, val T) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.Map.Set(ctx, key, val)
}

func (c ctxCheckingCache[T]) SetWithTTL(ctx context.Context, key string, val T, expiration time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.Map.SetWithTTL(ctx, key, val, expiration)
}

// TestGetExSingleflightWaiterHonoursCtx checks that a caller joined to an
// in-flight build stops waiting when its own ctx ends, while the build still
// completes and is cached for the caller that started it.
func TestGetExSingleflightWaiterHonoursCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := ctxCheckingCache[string]{mcache.NewMapCache[string]()}
		group := &singleflight.Group{}
		gate := make(chan struct{})
		builder := func(context.Context) (string, error) {
			<-gate
			return "shared", nil
		}

		var leaderVal string
		var leaderErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			leaderVal, _, leaderErr = cache.GetEx(t.Context(), c, "k", builder, cache.WithSingleflight(group))
		})
		synctest.Wait()

		waiterCtx, cancel := context.WithCancel(t.Context())
		waiterDone := make(chan error, 1)
		go func() {
			_, found, err := cache.GetEx(waiterCtx, c, "k", builder, cache.WithSingleflight(group))
			if found {
				err = errors.New("waiter reported found")
			}
			waiterDone <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-waiterDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("waiter err = %v, want context.Canceled", err)
			}
		default:
			close(gate) // release the bubble so the failure is reported cleanly
			wg.Wait()
			t.Fatal("waiter still blocked after its ctx was cancelled")
		}

		close(gate)
		wg.Wait()
		if leaderErr != nil || leaderVal != "shared" {
			t.Fatalf("leader = (%q, %v), want (\"shared\", nil)", leaderVal, leaderErr)
		}
		if val, found, err := c.Get(t.Context(), "k"); err != nil || !found || val != "shared" {
			t.Fatalf("backfilled entry = (%q, %v, %v), want (\"shared\", true, nil)", val, found, err)
		}
	})
}

// TestGetExSingleflightBuilderCtxOutlivesStarter pins the ctx a shared builder
// receives: it keeps the starting caller's values, but that caller leaving does
// not cancel it, so a builder that honors its ctx still serves the others.
func TestGetExSingleflightBuilderCtxOutlivesStarter(t *testing.T) {
	type ctxKey struct{}
	synctest.Test(t, func(t *testing.T) {
		c := mcache.NewMapCache[string]()
		group := &singleflight.Group{}
		builder := func(ctx context.Context) (string, error) {
			select {
			case <-time.After(time.Minute):
				v, _ := ctx.Value(ctxKey{}).(string)
				return v, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}

		starterCtx, cancel := context.WithTimeout(context.WithValue(t.Context(), ctxKey{}, "starter"), time.Second)
		defer cancel()
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, _, err := cache.GetEx(starterCtx, c, "k", builder, cache.WithSingleflight(group)); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("starter err = %v, want context.DeadlineExceeded", err)
			}
		})
		synctest.Wait()
		wg.Go(func() {
			val, found, err := cache.GetEx(t.Context(), c, "k", builder, cache.WithSingleflight(group))
			if err != nil || !found || val != "starter" {
				t.Errorf("waiter = (%q, %v, %v), want (\"starter\", true, nil)", val, found, err)
			}
		})
		wg.Wait()
	})
}

// TestGetExBuilderReceivesCallerCtx pins that an unshared build is canceled
// with its caller.
func TestGetExBuilderReceivesCallerCtx(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	_, found, err := cache.GetEx(ctx, mcache.NewMapCache[string](), "k", func(ctx context.Context) (string, error) {
		cancel()
		return "", ctx.Err()
	})
	if found || !errors.Is(err, context.Canceled) {
		t.Fatalf("GetEx = (found %v, %v), want context.Canceled", found, err)
	}
}

// TestGetExSingleflightStarterCancelStillFills checks that when the caller
// that started a shared build leaves, the build and its cache write still
// complete for a caller that is still waiting.
func TestGetExSingleflightStarterCancelStillFills(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := ctxCheckingCache[string]{mcache.NewMapCache[string]()}
		group := &singleflight.Group{}
		gate := make(chan struct{})
		builder := func(context.Context) (string, error) {
			<-gate
			return "shared", nil
		}

		starterCtx, cancel := context.WithCancel(t.Context())
		starterDone := make(chan error, 1)
		go func() {
			_, _, err := cache.GetEx(starterCtx, c, "k", builder, cache.WithSingleflight(group))
			starterDone <- err
		}()
		synctest.Wait()

		var waiterVal string
		var waiterErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			waiterVal, _, waiterErr = cache.GetEx(t.Context(), c, "k", builder, cache.WithSingleflight(group))
		})
		synctest.Wait()

		cancel()
		synctest.Wait()
		select {
		case err := <-starterDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("starter err = %v, want context.Canceled", err)
			}
		default:
			close(gate) // release the bubble so the failure is reported cleanly
			wg.Wait()
			t.Fatal("starter still blocked after its ctx was cancelled")
		}
		close(gate)
		wg.Wait()
		if waiterErr != nil || waiterVal != "shared" {
			t.Fatalf("waiter = (%q, %v), want (\"shared\", nil)", waiterVal, waiterErr)
		}
		if val, found, err := c.Get(t.Context(), "k"); err != nil || !found || val != "shared" {
			t.Fatalf("backfilled entry = (%q, %v, %v), want (\"shared\", true, nil)", val, found, err)
		}
	})
}

// TestGetExSingleflightStarterDeadlineStillFills is the deadline counterpart of
// the cancel case above. The shared write used to run under the starter's
// deadline, so a build that outlasted it reached the waiter but was never
// stored: on a backend that honours ctx, every such flight ended the same way.
func TestGetExSingleflightStarterDeadlineStillFills(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := ctxCheckingCache[string]{mcache.NewMapCache[string]()}
		group := &singleflight.Group{}
		gate := make(chan struct{})
		builder := func(context.Context) (string, error) {
			<-gate
			return "shared", nil
		}

		starterCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		starterDone := make(chan error, 1)
		go func() {
			_, _, err := cache.GetEx(starterCtx, c, "k", builder, cache.WithSingleflight(group))
			starterDone <- err
		}()
		synctest.Wait()

		var waiterVal string
		var waiterErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			waiterVal, _, waiterErr = cache.GetEx(t.Context(), c, "k", builder, cache.WithSingleflight(group))
		})
		synctest.Wait()

		// Both callers are parked on the build; the starter's deadline passes.
		if err := <-starterDone; !errors.Is(err, context.DeadlineExceeded) {
			close(gate)
			wg.Wait()
			t.Fatalf("starter err = %v, want context.DeadlineExceeded", err)
		}
		close(gate)
		wg.Wait()
		if waiterErr != nil || waiterVal != "shared" {
			t.Fatalf("waiter = (%q, %v), want (\"shared\", nil)", waiterVal, waiterErr)
		}
		if val, found, err := c.Get(t.Context(), "k"); err != nil || !found || val != "shared" {
			t.Fatalf("backfilled entry = (%q, %v, %v), want (\"shared\", true, nil)", val, found, err)
		}
	})
}

// TestGetExBuilderErrorReturnsZero pins that a failed build returns the zero
// value on both load paths. Without singleflight GetEx used to hand back
// whatever the builder returned next to its error.
func TestGetExBuilderErrorReturnsZero(t *testing.T) {
	boom := errors.New("boom")
	builder := func(context.Context) (int, error) { return 42, boom }
	for name, opts := range map[string][]cache.Option{
		"plain":        nil,
		"singleflight": {cache.WithSingleflight(&singleflight.Group{})},
	} {
		val, found, err := cache.GetEx(t.Context(), mcache.NewMapCache[int](), "k", builder, opts...)
		if val != 0 || found || !errors.Is(err, boom) {
			t.Errorf("%s: GetEx = (%d, %v, %v), want (0, false, boom)", name, val, found, err)
		}
	}
}

// TestDynamicTTLAcceptsNilInterfaceValue pins that a nil value of an interface
// type reaches its calculator. A type assertion on nil always fails, so the
// write used to be rejected as a calculator type mismatch.
func TestDynamicTTLAcceptsNilInterfaceValue(t *testing.T) {
	c := newRecordingCache[any]()
	called := false
	err := cache.Set[any](t.Context(), c, "k", nil, cache.WithDynamicTTL(func(v any) (bool, time.Duration) {
		called = true
		return true, time.Minute
	}))
	if err != nil || !called {
		t.Fatalf("Set(nil) = %v, calculator called = %v; want nil and true", err, called)
	}
	if c.setWithTTLCalls != 1 || c.lastTTL != time.Minute {
		t.Fatalf("SetWithTTL calls = %d, ttl = %v; want 1 and 1m", c.setWithTTLCalls, c.lastTTL)
	}

	// A nil value is still a mismatch for a calculator of a concrete type.
	err = cache.Set[any](t.Context(), c, "k", nil, cache.WithDynamicTTL(func(string) (bool, time.Duration) {
		return true, time.Minute
	}))
	if !errors.Is(err, cache.ErrTTLCalculatorType) {
		t.Fatalf("Set(nil) with a string calculator = %v, want ErrTTLCalculatorType", err)
	}
}

// TestGetExSingleflightBuilderPanic checks that a builder panic surfaces in
// the calling goroutine, where a recovery middleware can catch it, rather than
// on a goroutine nobody can recover.
func TestGetExSingleflightBuilderPanic(t *testing.T) {
	c := mcache.NewMapCache[string]()
	builder := func(context.Context) (string, error) { panic("boom") }

	recovered := func() (r any) {
		defer func() { r = recover() }()
		_, _, _ = cache.GetEx(t.Context(), c, "k", builder, cache.WithSingleflight(&singleflight.Group{}))
		return nil
	}()
	if recovered != "boom" {
		t.Fatalf("recovered %v, want \"boom\"", recovered)
	}
	assertNotCached[string](t, c, "k")
}

// TestGetExCacheWriteFailureStillReturnsValue pins the documented contract
// that a failed backfill does not fail the read: the built value is returned
// as found with a nil error.
func TestGetExCacheWriteFailureStillReturnsValue(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		opts []cache.Option
	}{
		{name: "plain"},
		{name: "singleflight", opts: []cache.Option{cache.WithSingleflight(&singleflight.Group{})}},
		{name: "ttl", opts: []cache.Option{cache.WithExpiration(time.Minute)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := newRecordingCache[string]()
			c.setErr = errors.New("backend down")

			val, found, err := cache.GetEx(t.Context(), c, "k", func(context.Context) (string, error) {
				return "built", nil
			}, tc.opts...)
			if err != nil || !found || val != "built" {
				t.Fatalf("GetEx = (%q, %v, %v), want (\"built\", true, nil)", val, found, err)
			}
			if set, setTTL, _ := c.writes(); set+setTTL != 1 {
				t.Fatalf("write attempts = %d, want 1", set+setTTL)
			}
			assertNotCached[string](t, c, "k")
		})
	}
}

// TestGetExDynamicTTLTypeMismatchIgnoredOnRead shows how ErrTTLCalculatorType
// surfaces through the read-through path: the backfill is rejected (nothing
// stored), but per the GetEx contract the built value is still returned.
func TestGetExDynamicTTLTypeMismatchIgnoredOnRead(t *testing.T) {
	t.Parallel()

	c := newRecordingCache[int]()
	val, found, err := cache.GetEx(t.Context(), c, "k", func(context.Context) (int, error) {
		return 7, nil
	}, cache.WithDynamicTTL(func(string) (bool, time.Duration) { return true, time.Minute }))
	if err != nil || !found || val != 7 {
		t.Fatalf("GetEx = (%d, %v, %v), want (7, true, nil)", val, found, err)
	}
	if set, setTTL, _ := c.writes(); set != 0 || setTTL != 0 {
		t.Fatalf("writes = (%d, %d), want none on calculator type mismatch", set, setTTL)
	}
	assertNotCached[int](t, c, "k")
}

func TestGetExGetterErrorSkipsBuilder(t *testing.T) {
	t.Parallel()

	c := newRecordingCache[string]()
	c.getErr = errors.New("read failed")

	called := false
	val, found, err := cache.GetEx(t.Context(), c, "k", func(context.Context) (string, error) {
		called = true
		return "built", nil
	})
	if !errors.Is(err, c.getErr) || found || val != "" {
		t.Fatalf("GetEx = (%q, %v, %v), want (\"\", false, %v)", val, found, err, c.getErr)
	}
	if called {
		t.Fatalf("builder ran after a getter error")
	}
}

func TestGetExDynamicTTLApplied(t *testing.T) {
	t.Parallel()

	ttlFor := func(v int) (bool, time.Duration) {
		if v > 10 {
			return true, time.Duration(v) * time.Second
		}
		return false, 0
	}

	c := newRecordingCache[int]()
	if _, _, err := cache.GetEx(t.Context(), c, "long", func(context.Context) (int, error) { return 30, nil },
		cache.WithDynamicTTL(ttlFor)); err != nil {
		t.Fatalf("GetEx long: %v", err)
	}
	if set, setTTL, ttl := c.writes(); set != 0 || setTTL != 1 || ttl != 30*time.Second {
		t.Fatalf("after long = (set=%d, setWithTTL=%d, ttl=%s), want (0, 1, 30s)", set, setTTL, ttl)
	}

	// The calculator overrides a static WithExpiration: returning false
	// stores without a TTL.
	if _, _, err := cache.GetEx(t.Context(), c, "short", func(context.Context) (int, error) { return 1, nil },
		cache.WithExpiration(time.Hour), cache.WithDynamicTTL(ttlFor)); err != nil {
		t.Fatalf("GetEx short: %v", err)
	}
	if set, setTTL, _ := c.writes(); set != 1 || setTTL != 1 {
		t.Fatalf("after short = (set=%d, setWithTTL=%d), want (1, 1)", set, setTTL)
	}
}

// TestSetOptionOrderAndBackendError pins that the last TTL option wins and
// that Set, unlike the GetEx backfill, returns the backend's write error.
func TestSetOptionOrderAndBackendError(t *testing.T) {
	t.Parallel()

	c := newRecordingCache[int]()
	if err := cache.Set(t.Context(), c, "never", 1, cache.WithExpiration(time.Second), cache.WithNeverExpire()); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if set, setTTL, _ := c.writes(); set != 1 || setTTL != 0 {
		t.Fatalf("writes = (set=%d, setWithTTL=%d), want (1, 0)", set, setTTL)
	}

	c.setErr = errors.New("write failed")
	if err := cache.Set(t.Context(), c, "fail", 1); !errors.Is(err, c.setErr) {
		t.Fatalf("Set backend error = %v, want %v", err, c.setErr)
	}
}

func TestGetJsonExReadThrough(t *testing.T) {
	t.Parallel()

	type payload struct {
		N int `json:"n"`
	}

	ctx := t.Context()
	c := newRecordingCache[[]byte]()

	calls := 0
	builder := func(context.Context) (payload, error) {
		calls++
		return payload{N: 1}, nil
	}
	for range 2 {
		got, found, err := cache.GetJsonEx(ctx, c, "k", builder, cache.WithExpiration(time.Minute))
		if err != nil || !found || got.N != 1 {
			t.Fatalf("GetJsonEx = (%+v, %v, %v), want ({1}, true, nil)", got, found, err)
		}
	}
	if calls != 1 {
		t.Fatalf("builder calls = %d, want 1 (second read should hit)", calls)
	}
	if _, setTTL, ttl := c.writes(); setTTL != 1 || ttl != time.Minute {
		t.Fatalf("backfill = (%d, %s), want (1, 1m)", setTTL, ttl)
	}
	raw, _, _ := c.Get(ctx, "k")
	if string(raw) != `{"n":1}` {
		t.Fatalf("stored bytes = %s, want JSON", raw)
	}
}

// TestGetJsonExCorruptEntry: an undecodable cached entry is a miss for the
// read-through loader — the builder runs and its result overwrites the entry —
// while the plain GetJson read reports ErrDecode and the codec error.
func TestGetJsonExCorruptEntry(t *testing.T) {
	t.Parallel()

	type payload struct {
		N int `json:"n"`
	}

	ctx := t.Context()
	c := mcache.NewByteCache()
	if err := c.Set(ctx, "k", []byte("not-json")); err != nil {
		t.Fatalf("seed: %v", err)
	}

	_, found, err := cache.GetJson[payload](ctx, c, "k")
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok || !errors.Is(err, cache.ErrDecode) || found {
		t.Fatalf("GetJson corrupt = (found=%v, err=%v), want ErrDecode wrapping json.SyntaxError", found, err)
	}

	calls := 0
	got, found, err := cache.GetJsonEx(ctx, c, "k", func(context.Context) (payload, error) {
		calls++
		return payload{N: 1}, nil
	})
	if err != nil || !found || got.N != 1 || calls != 1 {
		t.Fatalf("GetJsonEx corrupt = (%v, %v, %v), calls=%d, want rebuilt value", got, found, err, calls)
	}
	raw, ok, _ := c.Get(ctx, "k")
	if !ok || string(raw) != `{"n":1}` {
		t.Fatalf("entry not overwritten: (%q, %v)", raw, ok)
	}
}

// TestGetJsonExSchemaChange: an entry written under an older schema whose
// field type changed is rebuilt once and then served from the cache.
func TestGetJsonExSchemaChange(t *testing.T) {
	t.Parallel()

	type v1 struct {
		ID string `json:"id"`
	}
	type v2 struct {
		ID int64 `json:"id"`
	}

	ctx := t.Context()
	c := mcache.NewByteCache()
	if err := cache.SetJson(ctx, c, "user:1", v1{ID: "abc"}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	calls := 0
	builder := func(context.Context) (v2, error) {
		calls++
		return v2{ID: 7}, nil
	}
	for i := range 3 {
		got, found, err := cache.GetJsonEx(ctx, c, "user:1", builder)
		if err != nil || !found || got.ID != 7 {
			t.Fatalf("read %d = (%v, %v, %v), want ({7}, true, nil)", i, got, found, err)
		}
	}
	if calls != 1 {
		t.Fatalf("builder calls = %d, want 1", calls)
	}
}

// TestGetExCodecCacheDecodeErrorIsMiss: GetEx over a CodecCache rebuilds an
// undecodable entry, since CodecCache.Get reports it as ErrDecode.
func TestGetExCodecCacheDecodeErrorIsMiss(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	inner := mcache.NewByteCache()
	if err := inner.Set(ctx, "k", []byte("{bad")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	typed := cache.NewJsonCache[int](inner)
	got, found, err := cache.GetEx(ctx, typed, "k", func(context.Context) (int, error) { return 5, nil })
	if err != nil || !found || got != 5 {
		t.Fatalf("GetEx = (%d, %v, %v), want (5, true, nil)", got, found, err)
	}
	if raw, _, _ := inner.Get(ctx, "k"); string(raw) != "5" {
		t.Fatalf("entry = %q, want 5", raw)
	}
}

// TestGetJsonExNilBuilderDecodeError: with no builder an undecodable entry
// cannot be rebuilt, so the decode error is returned and the entry is kept.
func TestGetJsonExNilBuilderDecodeError(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := mcache.NewByteCache()
	if err := c.Set(ctx, "k", []byte("{bad")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	got, found, err := cache.GetJsonEx[int](ctx, c, "k", nil)
	if !errors.Is(err, cache.ErrDecode) || found || got != 0 {
		t.Fatalf("GetJsonEx nil builder = (%d, %v, %v), want (0, false, ErrDecode)", got, found, err)
	}
	if raw, ok, _ := c.Get(ctx, "k"); !ok || string(raw) != "{bad" {
		t.Fatalf("entry = (%q, %v), want untouched", raw, ok)
	}
}

func TestGetObjectExCustomCodec(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := newRecordingCache[[]byte]()

	encode := codec.EncoderFunc(func(v any) ([]byte, error) {
		return []byte(v.(string) + "!"), nil
	})
	decode := codec.DecoderFunc(func(data []byte, v any) error {
		*(v.(*string)) = strings.TrimSuffix(string(data), "!")
		return nil
	})

	got, found, err := cache.GetObjectEx[string](ctx, c, decode, encode, "k", func(context.Context) (string, error) {
		return "hello", nil
	})
	if err != nil || !found || got != "hello" {
		t.Fatalf("GetObjectEx miss = (%q, %v, %v)", got, found, err)
	}
	raw, _, _ := c.Get(ctx, "k")
	if string(raw) != "hello!" {
		t.Fatalf("stored = %q, want encoder output", raw)
	}

	// An encoder failure on backfill is a setter error: ignored by the loader.
	encodeErr := errors.New("encode failed")
	failingEncode := codec.EncoderFunc(func(any) ([]byte, error) { return nil, encodeErr })
	got, found, err = cache.GetObjectEx[string](ctx, c, decode, failingEncode, "enc", func(context.Context) (string, error) {
		return "v", nil
	})
	if err != nil || !found || got != "v" {
		t.Fatalf("GetObjectEx encode failure = (%q, %v, %v), want (\"v\", true, nil)", got, found, err)
	}
	assertNotCached[[]byte](t, c, "enc")
}

func TestLoaderSkipsNilOptionsAndPanicsOnSingleflightTypeMismatch(t *testing.T) {
	ctx := t.Context()
	c := mcache.NewByteCache()
	defer func() { _ = c.Close() }()

	if err := cache.Set(ctx, c, "nil-opt", []byte("ok"), nil); err != nil {
		t.Fatalf("Set with nil option: %v", err)
	}
	got, found, err := cache.GetEx(ctx, c, "nil-opt-miss", func(context.Context) ([]byte, error) {
		return []byte("v2"), nil
	}, nil)
	if err != nil || !found || string(got) != "v2" {
		t.Fatalf("GetEx with nil option = (%q, %v, %v)", got, found, err)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		strCache := mcache.NewMapCache[string]()
		intCache := mcache.NewMapCache[int]()
		var group singleflight.Group
		entered := make(chan struct{})
		gate := make(chan struct{})

		var wg sync.WaitGroup
		wg.Go(func() {
			_, _, _ = cache.GetEx(ctx, intCache, "shared-key", func(context.Context) (int, error) {
				close(entered)
				<-gate
				return 42, nil
			}, cache.WithSingleflight(&group))
		})

		<-entered

		var panicked any
		wg.Go(func() {
			defer func() {
				panicked = recover()
			}()
			_, _, _ = cache.GetEx(ctx, strCache, "shared-key", func(context.Context) (string, error) {
				return "wrong", nil
			}, cache.WithSingleflight(&group))
		})

		synctest.Wait()
		close(gate)
		wg.Wait()

		if panicked == nil {
			t.Fatal("expected panic when sharing singleflight group across mismatched non-nil types")
		}
	})
}

func TestLoaderExpirationOverridesDynamicTTL(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	calcCalls := 0
	calc := func(int) (bool, time.Duration) {
		calcCalls++
		return true, 5 * time.Minute
	}

	c := newRecordingCache[int]()
	if err := cache.Set(ctx, c, "k-exp", 1, cache.WithDynamicTTL(calc), cache.WithExpiration(10*time.Second)); err != nil {
		t.Fatalf("Set with Expiration after DynamicTTL: %v", err)
	}
	if set, setTTL, ttl := c.writes(); set != 0 || setTTL != 1 || ttl != 10*time.Second {
		t.Fatalf("writes = (%d, %d, %s), want (0, 1, 10s)", set, setTTL, ttl)
	}
	if err := cache.Set(ctx, c, "k-never", 2, cache.WithDynamicTTL(calc), cache.WithNeverExpire()); err != nil {
		t.Fatalf("Set with NeverExpire after DynamicTTL: %v", err)
	}
	if set, setTTL, _ := c.writes(); set != 1 || setTTL != 1 {
		t.Fatalf("writes after NeverExpire = (%d, %d), want (1, 1)", set, setTTL)
	}
	if calcCalls != 0 {
		t.Fatalf("dynamic TTL calculator called %d times, want 0", calcCalls)
	}
}

func TestGetExSingleflightClonesBytesAndChecksCanceledCtx(t *testing.T) {
	t.Parallel()

	t.Run("pre-canceled ctx skips builder", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			called := false
			val, found, err := cache.GetEx(ctx, mcache.NewByteCache(), "k-cancel", func(context.Context) ([]byte, error) {
				called = true
				return []byte("value"), nil
			}, cache.WithSingleflight(&singleflight.Group{}))
			if !errors.Is(err, context.Canceled) || found || val != nil {
				t.Fatalf("GetEx(canceled) = (%q, %v, %v), want (nil, false, context.Canceled)", val, found, err)
			}
			// The builder would run on a goroutine of its own.
			synctest.Wait()
			if called {
				t.Fatal("builder invoked for pre-canceled ctx")
			}
		})
	})

	t.Run("bytes returned to singleflight callers are isolated", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			c := mcache.NewByteCache()
			defer func() { _ = c.Close() }()

			group := &singleflight.Group{}
			gate := make(chan struct{})
			builder := func(context.Context) ([]byte, error) {
				<-gate
				return []byte("shared-bytes"), nil
			}

			const n = 4
			results := make([][]byte, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					v, found, err := cache.GetEx(ctx, c, "k-bytes", builder, cache.WithSingleflight(group))
					if err != nil || !found {
						t.Errorf("GetEx[%d] = (%v, %v), want found nil err", i, found, err)
						return
					}
					results[i] = v
				})
			}
			synctest.Wait()
			close(gate)
			wg.Wait()

			results[0][0] = 'X'
			for i := 1; i < n; i++ {
				if string(results[i]) != "shared-bytes" {
					t.Fatalf("caller %d saw mutated slice %q", i, results[i])
				}
			}
		})
	})
}

func TestSetObjectValidatesTTLBeforeMarshaling(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	c := mcache.NewByteCache()
	defer func() { _ = c.Close() }()

	marshalCalls := 0
	enc := codec.EncoderFunc(func(v any) ([]byte, error) {
		marshalCalls++
		return json.Marshal(v)
	})

	if err := cache.SetObject[int](ctx, c, enc, "bad-ttl", 42, cache.WithExpiration(-time.Second)); !errors.Is(err, cache.ErrInvalidTTL) {
		t.Fatalf("SetObject(-1s) = %v, want ErrInvalidTTL", err)
	}
	if err := cache.SetObject[int](ctx, c, enc, "bad-calc", 42, cache.WithDynamicTTL(func(string) (bool, time.Duration) {
		return true, time.Minute
	})); !errors.Is(err, cache.ErrTTLCalculatorType) {
		t.Fatalf("SetObject(wrong calc) = %v, want ErrTTLCalculatorType", err)
	}
	if marshalCalls != 0 {
		t.Fatalf("encoder Marshal called %d times on invalid TTL options, want 0", marshalCalls)
	}
	if err := cache.SetObject[int](ctx, c, nil, "nil-enc", 42); err == nil {
		t.Fatal("SetObject(nil encoder) succeeded, want error")
	}
	if _, _, err := cache.GetObject[int](ctx, c, nil, "nil-dec"); err == nil {
		t.Fatal("GetObject(nil decoder) succeeded, want error")
	}
}

// TestGetExLogsFailedWriteBack pins that a failed write after a successful
// build is reported at Warn level while the caller still gets the value, with
// and without singleflight.
func TestGetExLogsFailedWriteBack(t *testing.T) {
	buf := logbuffer.New(16)
	log.InitWithBackends(buf)
	t.Cleanup(func() { log.InitWithBackends(log.NewStdioBackend()) })

	c := newRecordingCache[int]()
	c.setErr = errors.New("write failed")
	for i, opts := range [][]cache.Option{nil, {cache.WithSingleflight(&singleflight.Group{})}} {
		got, found, err := cache.GetEx(t.Context(), c, "k", func(context.Context) (int, error) { return 7, nil }, opts...)
		if err != nil || !found || got != 7 {
			t.Fatalf("GetEx = (%d, %v, %v), want (7, true, nil)", got, found, err)
		}
		entries, _ := buf.History(0, 16, log.LevelDebug)
		if len(entries) != i+1 {
			t.Fatalf("log entries = %d, want %d: %+v", len(entries), i+1, entries)
		}
		last := entries[len(entries)-1]
		if last.Level != "warn" || last.Message != "cache: write-back failed" || last.Attrs["key"] != "k" {
			t.Errorf("entry = %+v, want a warn naming the key", last)
		}
	}
}
