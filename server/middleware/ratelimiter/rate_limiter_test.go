package ratelimiter

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/httpxmock"
	"github.com/go-sphere/httpx/stdx"
	"github.com/go-sphere/sphere/cache"
	"github.com/go-sphere/sphere/cache/mcache"
	"github.com/go-sphere/sphere/server/httpz"
	"golang.org/x/time/rate"
)

// clientIPContext builds a mock request context reporting ip as its client IP.
func clientIPContext(ip string) *httpxmock.Context {
	return httpxmock.NewRequest(http.MethodGet, "/", nil, httpxmock.WithClientIP(ip))
}

func TestNewRateLimiter(t *testing.T) {
	t.Parallel()

	// 1 token per 100ms, burst 2
	mw := NewRateLimiter(
		func(ctx httpx.Context) string {
			return "fixed-key"
		},
		func(ctx httpx.Context) (*rate.Limiter, time.Duration) {
			return rate.NewLimiter(rate.Every(100*time.Millisecond), 2), time.Minute
		},
		WithSetTimeout(time.Second),
	)

	// First 2 requests should be allowed (burst 2)
	for i := range 2 {
		next := &httpxmock.Handler{}
		if err := httpxmock.Run(httpxmock.New(nil), next.Handle, mw); err != nil {
			t.Fatalf("request %d failed: %v", i+1, err)
		}
		if !next.Called() {
			t.Fatalf("request %d did not proceed down the chain", i+1)
		}
	}

	// 3rd request immediately should be rejected
	next := &httpxmock.Handler{}
	err := httpxmock.Run(httpxmock.New(nil), next.Handle, mw)
	if err == nil {
		t.Fatal("expected rate limit error, got nil")
	}
	code, status, _ := httpx.ParseError(err)
	if status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d (code=%d)", status, http.StatusTooManyRequests, code)
	}
	if next.Called() {
		t.Fatal("rate limited request must not proceed down the chain")
	}
}

// TestRateLimiter_RetryAfter pins that a denied client learns how long to wait
// for the next token, in whole seconds rounded up, and that the header is left
// out where waiting does not help.
func TestRateLimiter_RetryAfter(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		engine := stdx.New(stdx.WithErrorHandler(httpz.AbortWithJsonError))
		engine.Use(NewRateLimiterByClientIP(3*time.Second, 2, time.Hour))
		engine.Group("").GET("/", func(ctx httpx.Context) error { return ctx.NoContent(http.StatusNoContent) })
		get := func(wantStatus int, wantRetryAfter string) {
			t.Helper()
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if got := rec.Header().Get("Retry-After"); rec.Code != wantStatus || got != wantRetryAfter {
				t.Errorf("status = %d, Retry-After = %q, want %d, %q", rec.Code, got, wantStatus, wantRetryAfter)
			}
		}
		get(http.StatusNoContent, "")
		get(http.StatusNoContent, "")
		get(http.StatusTooManyRequests, "3")
		time.Sleep(1500 * time.Millisecond)
		get(http.StatusTooManyRequests, "2")
		time.Sleep(1500 * time.Millisecond)
		get(http.StatusNoContent, "")
	})

	for name, limiter := range map[string]*rate.Limiter{
		"no burst":  rate.NewLimiter(1, 0),
		"no refill": rate.NewLimiter(0, 1),
	} {
		limiter.Allow() // spends the only token of "no refill"
		mw := NewRateLimiter(
			func(httpx.Context) string { return "key" },
			func(httpx.Context) (*rate.Limiter, time.Duration) { return limiter, time.Minute },
		)
		ctx := httpxmock.New(nil)
		if err := httpxmock.Run(ctx, nil, mw); err == nil {
			t.Errorf("%s: request was allowed", name)
		}
		if got := ctx.ResponseHeader("Retry-After"); got != "" {
			t.Errorf("%s: Retry-After = %q, want none", name, got)
		}
	}
}

func TestNewRateLimiterByClientIP(t *testing.T) {
	t.Parallel()

	mw := NewRateLimiterByClientIP(time.Second, 1, time.Minute)

	// User from IP 1.1.1.1
	next1 := &httpxmock.Handler{}
	if err := httpxmock.Run(clientIPContext("1.1.1.1"), next1.Handle, mw); err != nil {
		t.Fatalf("IP 1.1.1.1 first request failed: %v", err)
	}
	if !next1.Called() {
		t.Fatal("IP 1.1.1.1 first request did not proceed down the chain")
	}

	// IP 1.1.1.1 second request should be rate limited
	if err := httpxmock.Run(clientIPContext("1.1.1.1"), nil, mw); err == nil {
		t.Fatal("IP 1.1.1.1 second request should be rate limited")
	}

	// User from IP 2.2.2.2 should have independent bucket and succeed
	next2 := &httpxmock.Handler{}
	if err := httpxmock.Run(clientIPContext("2.2.2.2"), next2.Handle, mw); err != nil {
		t.Fatalf("IP 2.2.2.2 request failed: %v", err)
	}
	if !next2.Called() {
		t.Fatal("IP 2.2.2.2 request did not proceed down the chain")
	}
}

type errCache struct {
	cache.Cache[*rate.Limiter]
	getErr error
	setErr error
	getVal *rate.Limiter
}

func (e *errCache) Get(ctx context.Context, key string) (*rate.Limiter, bool, error) {
	if e.getErr != nil {
		return nil, false, e.getErr
	}
	if e.getVal != nil {
		return e.getVal, true, nil
	}
	return nil, false, nil
}

func (e *errCache) SetWithTTL(ctx context.Context, key string, val *rate.Limiter, ttl time.Duration) error {
	if e.setErr != nil {
		return e.setErr
	}
	return nil
}

func TestNewRateLimiterCacheErrors(t *testing.T) {
	t.Parallel()

	t.Run("get error returns 500", func(t *testing.T) {
		customErr := errors.New("redis connection down")
		mw := NewRateLimiter(
			func(ctx httpx.Context) string { return "k" },
			func(ctx httpx.Context) (*rate.Limiter, time.Duration) {
				return rate.NewLimiter(rate.Inf, 1), time.Minute
			},
			WithCache(&errCache{getErr: customErr}),
		)

		err := httpxmock.Run(httpxmock.New(nil), nil, mw)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		_, status, _ := httpx.ParseError(err)
		if status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", status)
		}
	})

	t.Run("set error returns 500", func(t *testing.T) {
		customErr := errors.New("cache write failed")
		mw := NewRateLimiter(
			func(ctx httpx.Context) string { return "k" },
			func(ctx httpx.Context) (*rate.Limiter, time.Duration) {
				return rate.NewLimiter(rate.Inf, 1), time.Minute
			},
			WithCache(&errCache{setErr: customErr}),
		)

		err := httpxmock.Run(httpxmock.New(nil), nil, mw)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		_, status, _ := httpx.ParseError(err)
		if status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", status)
		}
	})

	t.Run("zero limiter from a serializing cache returns 500", func(t *testing.T) {
		// A codec-backed cache stores the JSON "{}" for rate.Limiter (no
		// exported fields), which decodes to a zero limiter whose Allow is
		// always false. The middleware must surface that as an error naming
		// the misconfiguration rather than answering 429 for every request.
		mw := NewRateLimiter(
			func(ctx httpx.Context) string { return "k" },
			func(ctx httpx.Context) (*rate.Limiter, time.Duration) {
				return rate.NewLimiter(rate.Inf, 1), time.Minute
			},
			WithCache(&errCache{getVal: &rate.Limiter{}}),
		)

		next := &httpxmock.Handler{}
		err := httpxmock.Run(httpxmock.New(nil), next.Handle, mw)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "not serializable") {
			t.Fatalf("error = %v, want a message naming the serialization problem", err)
		}
		_, status, _ := httpx.ParseError(err)
		if status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", status)
		}
		if next.Called() {
			t.Fatal("guard-triggered request must not proceed down the chain")
		}
	})
}

// TestRateLimiter_ConcurrentSingleflightStampede verifies that concurrent cache
// misses for one key create a single limiter and share its burst budget.
func TestRateLimiter_ConcurrentSingleflightStampede(t *testing.T) {
	t.Parallel()

	const burst = 8
	const totalRequests = 64

	var createdCount atomic.Int64
	var arrived atomic.Int64
	allArrived := make(chan struct{})

	mw := NewRateLimiter(
		func(ctx httpx.Context) string {
			if arrived.Add(1) == totalRequests {
				close(allArrived)
			}
			return "stampede-key"
		},
		func(ctx httpx.Context) (*rate.Limiter, time.Duration) {
			createdCount.Add(1)
			<-allArrived
			return rate.NewLimiter(rate.Every(time.Minute), burst), time.Minute
		},
	)

	var allowedCount atomic.Int64
	var limitedCount atomic.Int64
	var errorCount atomic.Int64

	var wg sync.WaitGroup
	startBarrier := make(chan struct{})

	for range totalRequests {
		wg.Go(func() {
			<-startBarrier

			next := &httpxmock.Handler{}
			err := httpxmock.Run(clientIPContext("10.0.0.1"), next.Handle, mw)
			if err != nil {
				_, status, _ := httpx.ParseError(err)
				if status == http.StatusTooManyRequests {
					limitedCount.Add(1)
				} else {
					errorCount.Add(1)
					t.Errorf("unexpected error: %v", err)
				}
			} else {
				if next.Called() {
					allowedCount.Add(1)
				} else {
					t.Errorf("nil error but the chain did not continue")
				}
			}
		})
	}

	close(startBarrier)
	wg.Wait()

	if created := createdCount.Load(); created != 1 {
		t.Fatalf("createLimiter called %d times, expected 1 (singleflight failure)", created)
	}

	if allowed := allowedCount.Load(); allowed != int64(burst) {
		t.Fatalf("allowedCount = %d, expected exactly burst %d", allowed, burst)
	}

	if limited := limitedCount.Load(); limited != int64(totalRequests-burst) {
		t.Fatalf("limitedCount = %d, expected %d", limited, totalRequests-burst)
	}

	if errs := errorCount.Load(); errs != 0 {
		t.Fatalf("errorCount = %d, expected 0", errs)
	}
}

// recheckCache scripts the reads one request makes on the miss path: the first
// answers a miss (the request read the cache just before another flight's
// write), every later read answers the value that write stored, which is what a
// real cache returns once the write has landed. Writes fail the test: the
// flight must have used the cached limiter instead of creating a second one.
type recheckCache struct {
	cache.Cache[*rate.Limiter]
	reads atomic.Int64
	hit   *rate.Limiter
}

func (c *recheckCache) Get(context.Context, string) (*rate.Limiter, bool, error) {
	if c.reads.Add(1) == 1 {
		return nil, false, nil
	}
	return c.hit, true, nil
}

func (c *recheckCache) SetWithTTL(context.Context, string, *rate.Limiter, time.Duration) error {
	return errors.New("cache write: the flight created a limiter for a key another flight had just cached")
}

// TestRateLimiter_FlightRechecksCacheBeforeCreating pins that a singleflight
// re-reads the cache before calling createLimiter. A caller that read the cache
// just before another flight's write misses it, and singleflight does not
// deduplicate against a flight that already finished, so without the re-read it
// creates a second limiter for the key and resets its burst.
func TestRateLimiter_FlightRechecksCacheBeforeCreating(t *testing.T) {
	t.Parallel()

	var createdCount atomic.Int64
	c := &recheckCache{hit: rate.NewLimiter(rate.Every(time.Minute), 1)}
	mw := NewRateLimiter(
		func(httpx.Context) string { return "recheck-key" },
		func(httpx.Context) (*rate.Limiter, time.Duration) {
			createdCount.Add(1)
			return rate.NewLimiter(rate.Every(time.Minute), 100), time.Minute
		},
		WithCache(c),
	)

	if err := httpxmock.Run(httpxmock.New(nil), nil, mw); err != nil {
		t.Fatalf("middleware returned %v, want the cached limiter", err)
	}
	if created := createdCount.Load(); created != 0 {
		t.Fatalf("createLimiter called %d times, want 0: the flight must re-read the cache", created)
	}

	// The second request proves the burst was not reset: a freshly created
	// limiter (burst 100) would allow it, the cached one (burst 1) does not.
	err := httpxmock.Run(httpxmock.New(nil), nil, mw)
	if err == nil {
		t.Fatal("second request must be rate limited by the cached limiter")
	}
	_, status, _ := httpx.ParseError(err)
	if status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d", status, http.StatusTooManyRequests)
	}
}

func TestRateLimiter_CacheExpirationRebuildsLimiter(t *testing.T) {
	t.Parallel()

	var createdCount atomic.Int64
	mw := NewRateLimiter(
		func(ctx httpx.Context) string { return "expiration-key" },
		func(ctx httpx.Context) (*rate.Limiter, time.Duration) {
			createdCount.Add(1)
			return rate.NewLimiter(rate.Every(time.Hour), 1), 100 * time.Millisecond
		},
		WithCache(mcache.NewMapCache[*rate.Limiter]()),
	)

	if err := httpxmock.Run(httpxmock.New(nil), nil, mw); err != nil {
		t.Fatalf("first request failed: %v", err)
	}

	if err := httpxmock.Run(httpxmock.New(nil), nil, mw); err == nil {
		t.Fatal("immediate second request should be rejected")
	}

	time.Sleep(150 * time.Millisecond)
	if err := httpxmock.Run(httpxmock.New(nil), nil, mw); err != nil {
		t.Fatalf("post-TTL request failed: %v", err)
	}
	if created := createdCount.Load(); created != 2 {
		t.Fatalf("createLimiter called %d times, want 2", created)
	}
}

// cancelAwareRateCache is a cache whose writes honor cancellation and record
// what the write context looked like.
type cancelAwareRateCache struct {
	cache.Cache[*rate.Limiter]
	seenCtxErr error
}

func (c *cancelAwareRateCache) Get(context.Context, string) (*rate.Limiter, bool, error) {
	return nil, false, nil
}

func (c *cancelAwareRateCache) SetWithTTL(ctx context.Context, _ string, _ *rate.Limiter, _ time.Duration) error {
	// Let the triggering request be canceled while the write is in flight,
	// which is the situation that failed every singleflight waiter.
	time.Sleep(20 * time.Millisecond)
	c.seenCtxErr = ctx.Err()
	return c.seenCtxErr
}

// TestRateLimiter_CacheWriteOutlivesCanceledRequest pins that the cache write
// shared by all singleflight waiters does not inherit the triggering request's
// cancellation: one client disconnecting must not turn into a 500 for every
// other waiter on the key.
func TestRateLimiter_CacheWriteOutlivesCanceledRequest(t *testing.T) {
	// Not parallel: this test sleeps inside a cache write.
	c := &cancelAwareRateCache{}
	mw := NewRateLimiter(
		func(httpx.Context) string { return "cancel-key" },
		func(httpx.Context) (*rate.Limiter, time.Duration) {
			return rate.NewLimiter(rate.Every(time.Minute), 1), time.Minute
		},
		WithCache(c),
		WithSetTimeout(time.Second),
	)

	reqCtx, cancel := context.WithCancel(context.Background())
	ctx := httpxmock.New(nil, httpxmock.WithContext(reqCtx))
	cancel() // the triggering client is already gone

	next := &httpxmock.Handler{}
	if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
		t.Fatalf("middleware returned %v, want the shared limiter", err)
	}
	if !next.Called() {
		t.Fatal("request must proceed down the chain")
	}
	if c.seenCtxErr != nil {
		t.Fatalf("cache write saw %v, want a context detached from the request", c.seenCtxErr)
	}
}

// TestRateLimiter_CacheHitAcceptsInfiniteLimiterWithZeroBurst pins that the
// zero-limiter guard does not reject a legitimately unlimited limiter:
// rate.NewLimiter(rate.Inf, 0) has Burst()==0 but Allow() is always true.
func TestRateLimiter_CacheHitAcceptsInfiniteLimiterWithZeroBurst(t *testing.T) {
	mw := NewRateLimiter(
		func(httpx.Context) string { return "inf-key" },
		func(httpx.Context) (*rate.Limiter, time.Duration) {
			t.Fatal("cache hit must not create a limiter")
			return nil, 0
		},
		WithCache(&errCache{getVal: rate.NewLimiter(rate.Inf, 0)}),
	)

	next := &httpxmock.Handler{}
	if err := httpxmock.Run(httpxmock.New(nil), next.Handle, mw); err != nil {
		t.Fatalf("middleware returned %v, want the cached infinite limiter", err)
	}
	if !next.Called() {
		t.Fatal("request must proceed down the chain")
	}
}

// TestNewOptionsDefaultCache pins that the default in-memory cache is built only
// when WithCache did not supply one.
func TestNewOptionsDefaultCache(t *testing.T) {
	t.Run("WithCache builds no default cache", func(t *testing.T) {
		custom := &errCache{}
		opts := newOptions(WithCache(custom))
		if opts.defaultMap != nil {
			t.Fatal("a default cache was built although WithCache supplied one")
		}
		if opts.cache != cache.Cache[*rate.Limiter](custom) {
			t.Fatalf("cache = %v, want the one passed to WithCache", opts.cache)
		}
	})

	t.Run("default cache works", func(t *testing.T) {
		mw := NewRateLimiter(
			func(httpx.Context) string { return "k" },
			func(httpx.Context) (*rate.Limiter, time.Duration) {
				return rate.NewLimiter(rate.Every(time.Hour), 1), time.Minute
			},
		)
		next := &httpxmock.Handler{}
		if err := httpxmock.Run(httpxmock.New(nil), next.Handle, mw); err != nil {
			t.Fatalf("first request: %v", err)
		}
		if err := httpxmock.Run(httpxmock.New(nil), next.Handle, mw); err == nil {
			t.Fatal("second request passed, want the burst of 1 exhausted")
		}
	})
}

func TestNewOptionsSkipsNilOptions(t *testing.T) {
	custom := &errCache{}
	opts := newOptions(nil, WithCache(custom), nil)
	if opts.cache != cache.Cache[*rate.Limiter](custom) || opts.setTimeout != 5*time.Second {
		t.Fatalf("options = %+v, want the custom cache and the default timeout", opts)
	}
}

func TestRateLimiter_ZeroLimiterInitialMissAndRecheckReturn500(t *testing.T) {
	t.Parallel()

	t.Run("initial miss with zero limiter returns 500", func(t *testing.T) {
		mw := NewRateLimiter(
			func(httpx.Context) string { return "zero-miss" },
			func(httpx.Context) (*rate.Limiter, time.Duration) {
				return rate.NewLimiter(0, 0), time.Minute
			},
		)
		next := &httpxmock.Handler{}
		err := httpxmock.Run(httpxmock.New(nil), next.Handle, mw)
		if err == nil {
			t.Fatal("expected 500 error, got nil")
		}
		if _, status, _ := httpx.ParseError(err); status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", status)
		}
		if next.Called() {
			t.Fatal("next must not be called")
		}
	})

	t.Run("singleflight re-read zero limiter returns 500", func(t *testing.T) {
		mw := NewRateLimiter(
			func(httpx.Context) string { return "zero-recheck" },
			func(httpx.Context) (*rate.Limiter, time.Duration) {
				return rate.NewLimiter(rate.Inf, 1), time.Minute
			},
			WithCache(&recheckCache{hit: &rate.Limiter{}}),
		)
		next := &httpxmock.Handler{}
		err := httpxmock.Run(httpxmock.New(nil), next.Handle, mw)
		if err == nil {
			t.Fatal("expected 500 error, got nil")
		}
		if _, status, _ := httpx.ParseError(err); status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", status)
		}
		if next.Called() {
			t.Fatal("next must not be called")
		}
	})

	t.Run("nil limiter from createLimiter returns 500 without storing", func(t *testing.T) {
		mw := NewRateLimiter(
			func(httpx.Context) string { return "nil-lim" },
			func(httpx.Context) (*rate.Limiter, time.Duration) {
				return nil, time.Minute
			},
		)
		next := &httpxmock.Handler{}
		err := httpxmock.Run(httpxmock.New(nil), next.Handle, mw)
		if err == nil {
			t.Fatal("expected 500 error, got nil")
		}
		if _, status, _ := httpx.ParseError(err); status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", status)
		}
		if next.Called() {
			t.Fatal("next must not be called")
		}
	})
}

func TestNewRateLimiterDefaultMapCacheDeterministicAndTrims(t *testing.T) {
	t.Parallel()

	opts := newOptions()
	if opts.defaultMap == nil {
		t.Fatal("expected default mcache.Map to be configured")
	}
	// Seed an already-expired limiter directly in the default map so maybeTrim
	// can reclaim it when the throttle interval has elapsed.
	if err := opts.defaultMap.SetWithTTL(t.Context(), "stale-ip", rate.NewLimiter(rate.Every(time.Hour), 1), time.Nanosecond); err != nil {
		t.Fatalf("seed stale entry: %v", err)
	}
	time.Sleep(time.Millisecond)
	opts.lastTrimNano.Store(time.Now().Add(-2 * time.Minute).UnixNano())
	opts.maybeTrim(time.Now())
	if got := opts.defaultMap.Count(); got != 0 {
		t.Fatalf("Count after maybeTrim = %d, want 0", got)
	}

	mw := NewRateLimiterByClientIP(time.Hour, 1, time.Minute)
	for i := range 200 {
		ip := fmt.Sprintf("192.0.2.%d", i)
		req1 := httpxmock.New(nil, httpxmock.WithClientIP(ip))
		if err := httpxmock.Run(req1, nil, mw); err != nil {
			t.Fatalf("first request for %s failed: %v", ip, err)
		}
		req2 := httpxmock.New(nil, httpxmock.WithClientIP(ip))
		if err := httpxmock.Run(req2, nil, mw); err == nil {
			t.Fatalf("second immediate request for %s was not rate limited", ip)
		}
	}
}

// An IPv6 client usually holds a whole /64 and can pick any address in it, so
// it must not get a fresh bucket per address.
func TestNewRateLimiterByClientIPGroupsAddresses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, first, second string
		shared              bool
	}{
		{"same IPv6 /64", "2001:db8:1:1::1", "2001:db8:1:1:ffff::2", true},
		{"different IPv6 /64", "2001:db8:1:1::1", "2001:db8:1:2::1", false},
		{"same /64 with zones", "fe80::1%en0", "fe80::2%en1", true},
		{"IPv4 mapped into IPv6", "::ffff:203.0.113.1", "203.0.113.1", true},
		{"different mapped IPv4", "::ffff:203.0.113.1", "::ffff:203.0.113.2", false},
		{"different IPv4", "203.0.113.1", "203.0.113.2", false},
		{"not an address", "unix", "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mw := NewRateLimiterByClientIP(time.Hour, 1, time.Hour)
			next := &httpxmock.Handler{}
			if err := httpxmock.Run(clientIPContext(tc.first), next.Handle, mw); err != nil {
				t.Fatalf("first request: %v", err)
			}
			err := httpxmock.Run(clientIPContext(tc.second), next.Handle, mw)
			if limited := err != nil; limited != tc.shared {
				t.Fatalf("second address limited = %v (%v), want %v", limited, err, tc.shared)
			}
		})
	}
}

// Expired limiters are reclaimed by the requests that create new ones; without
// that, every key ever seen would stay in the default cache.
func TestRateLimiterReclaimsExpiredKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var opts *options
		mw := NewRateLimiterByClientIP(time.Second, 1, time.Second, func(o *options) { opts = o })
		next := &httpxmock.Handler{}
		for i := range 10 {
			if err := httpxmock.Run(clientIPContext(fmt.Sprintf("203.0.113.%d", i)), next.Handle, mw); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(2 * defaultTrimInterval)
		if err := httpxmock.Run(clientIPContext("203.0.113.100"), next.Handle, mw); err != nil {
			t.Fatal(err)
		}
		if got := opts.defaultMap.Count(); got != 1 {
			t.Fatalf("resident limiters = %d, want only the live one", got)
		}
	})
}
