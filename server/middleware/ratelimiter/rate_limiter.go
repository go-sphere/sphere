package ratelimiter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/sphere/cache"
	"github.com/go-sphere/sphere/cache/mcache"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
)

const defaultTrimInterval = time.Minute

type options struct {
	cache        cache.Cache[*rate.Limiter]
	defaultMap   *mcache.Map[string, *rate.Limiter]
	lastTrimNano atomic.Int64
	setTimeout   time.Duration
}

func newOptions(opts ...Option) *options {
	defaults := &options{setTimeout: 5 * time.Second}
	for _, opt := range opts {
		if opt != nil {
			opt(defaults)
		}
	}
	// Built after the options so a WithCache cache does not orphan a default one.
	if defaults.cache == nil {
		m := mcache.NewMapCache[*rate.Limiter]()
		defaults.cache = m
		defaults.defaultMap = m
		defaults.lastTrimNano.Store(time.Now().UnixNano())
	}
	return defaults
}

func (o *options) maybeTrim(now time.Time) {
	if o.defaultMap == nil {
		return
	}
	last := o.lastTrimNano.Load()
	nowNano := now.UnixNano()
	if nowNano-last < int64(defaultTrimInterval) {
		return
	}
	if o.lastTrimNano.CompareAndSwap(last, nowNano) {
		o.defaultMap.Trim()
	}
}

// Option is a functional option for configuring the rate limiter middleware.
// A nil Option is ignored.
type Option func(*options)

// WithCache sets a custom cache implementation for storing rate limiters.
// The default cache is a deterministic in-memory map cache trimmed lazily on
// writes rather than a probabilistic or background-goroutine cache.
//
// The limiter is stored as a live in-process object and never round-trips
// through serialization: rate.Limiter has no exported fields, so a codec-
// backed cache (cache.NewCodecCache / NewJsonCache, e.g. over redis) stores
// the JSON "{}" and every later request receives a zero limiter, which the
// middleware rejects with HTTP 500. Use the default in-process cache; across instances, keep one limiter
// per instance or share state with a serializable design of your own.
func WithCache(cache cache.Cache[*rate.Limiter]) Option {
	return func(opts *options) {
		opts.cache = cache
	}
}

// WithSetTimeout sets the timeout for cache set operations.
// This prevents hanging when the cache backend is unresponsive.
// It bounds the cache re-read and write performed when a limiter is created;
// the first per-request read uses the request context. A non-positive timeout
// keeps the default of 5 seconds.
func WithSetTimeout(timeout time.Duration) Option {
	return func(opts *options) {
		if timeout > 0 {
			opts.setTimeout = timeout
		}
	}
}

// cacheCtx returns the context for a cache operation performed inside the
// singleflight: detached from the triggering request, because one caller
// disconnecting must not fail limiter creation for the waiters that share the
// result, and bounded by the configured timeout so an unresponsive backend
// cannot hang it.
func (o *options) cacheCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), o.setTimeout)
}

// NewRateLimiter creates a new rate limiting middleware with customizable key extraction and limiter creation.
// It uses caching to store rate limiters per key and singleflight to prevent cache stampedes.
//
// key maps a request to its bucket. createLimiter returns the limiter for a new
// key and the cache TTL for that limiter (not the rate window; with the default
// cache, zero means no expiry). A request whose limiter has no token left fails
// with HTTP 429; a cache read or write failure fails it with HTTP 500. The
// middleware never closes the cache.
//
// The 429 carries Retry-After, the seconds until the next token rounded up,
// unless waiting does not help: a limiter with no burst or no refill. A browser
// shows the header to a cross-origin page only when CORS exposes it
// (cors.WithExposeHeaders).
//
// createLimiter must not return a limiter whose Limit and Burst are both zero:
// it cannot be told apart from a limiter corrupted by a codec-backed cache (see
// WithCache), so every request for its key fails with HTTP 500. To reject all
// requests, use a middleware that returns 429 instead.
//
// createLimiter runs once per key, inside a singleflight whose result every
// concurrent waiter for that key shares, and it receives the triggering
// request's context. It must therefore not depend on that request's
// cancellation or deadline (values are fine): one caller disconnecting would
// otherwise fail limiter creation for every waiter. The subsequent cache write
// is detached from the request for the same reason.
func NewRateLimiter(key func(httpx.Context) string, createLimiter func(httpx.Context) (*rate.Limiter, time.Duration), options ...Option) httpx.Middleware {
	sf := singleflight.Group{}
	opts := newOptions(options...)
	return func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			k := key(ctx)
			limiter, exist, gErr := opts.cache.Get(ctx.Context(), k)
			if gErr != nil {
				return httpx.InternalServerError(gErr)
			}
			if !exist || limiter == nil {
				value, nErr, _ := sf.Do(k, func() (any, error) {
					// Re-read under the flight. singleflight only deduplicates
					// overlapping calls, so a caller that read the cache just
					// before another flight's write can lead a second flight
					// once that one finished; without this check it would
					// create a second limiter for the key and reset its burst.
					// A new flight starts only after the previous one's write
					// returned, so the write is visible here.
					readCtx, cancelRead := opts.cacheCtx(ctx.Context())
					cached, ok, rErr := opts.cache.Get(readCtx, k)
					cancelRead()
					if rErr != nil {
						return nil, rErr
					}
					if ok && cached != nil {
						return cached, nil
					}
					newLimiter, expire := createLimiter(ctx)
					if newLimiter == nil {
						return nil, errors.New("ratelimiter: createLimiter returned nil")
					}
					// Every concurrent waiter for this key shares this result, so
					// the cache write must not inherit the triggering request's
					// cancellation: its disconnect would fail all waiters.
					setCtx, cancel := opts.cacheCtx(ctx.Context())
					defer cancel()
					err := opts.cache.SetWithTTL(setCtx, k, newLimiter, expire)
					if err != nil {
						return nil, err
					}
					opts.maybeTrim(time.Now())
					return newLimiter, nil
				})
				if nErr != nil {
					return httpx.InternalServerError(nErr)
				}
				typed, ok := value.(*rate.Limiter)
				if !ok || typed == nil {
					return httpx.InternalServerError(fmt.Errorf("ratelimiter: unexpected limiter type %T", value))
				}
				limiter = typed
			}
			if !limiter.Allow() {
				// A JSON round-trip through a codec cache yields a zero limiter with
				// both Limit and Burst zero; a legitimately configured limiter can
				// have Burst()==0 alone (rate.Inf), so require both to be zero. A
				// zero limiter never allows, so it is only checked here, off the
				// path of an allowed request: each accessor locks the limiter.
				if limiter.Limit() == 0 && limiter.Burst() == 0 {
					return httpx.InternalServerError(fmt.Errorf(
						"ratelimiter: cache returned a zero limiter for key %q: "+
							"rate.Limiter is not serializable, use an in-process cache",
						k))
				}
				if limit := limiter.Limit(); limit > 0 && limiter.Burst() > 0 {
					wait := (1 - limiter.Tokens()) / float64(limit)
					// Another request may have seen the bucket refill since Allow.
					ctx.SetHeader("Retry-After", strconv.FormatFloat(max(math.Ceil(wait), 1), 'f', 0, 64))
				}
				return httpx.NewWithStatus(http.StatusTooManyRequests, "rate limit exceeded")
			}
			return next(ctx)
		}
	}
}

// NewRateLimiterByClientIP rate limits per client IP, as reported by
// httpx.Context.ClientIP. IPv6 addresses are limited per /64, which is what one
// client usually holds: it could otherwise take a fresh burst from every
// address in it. An IPv4 address mapped into IPv6 counts as the IPv4 address.
//
// Each IP gets rate.NewLimiter(rate.Every(limit), burst): one token is added
// every limit (for example time.Second/10 allows 10 requests per second on
// average) and up to burst requests may pass at once. expire is the cache TTL
// of each IP's limiter, as described on NewRateLimiter. Keep it well above
// limit*burst, the time an empty bucket takes to refill: the limiter that
// replaces an expired one starts full, so a shorter expire lets through more
// than the configured rate.
//
// The arguments are passed through as given: a non-positive limit means no
// limit at all (rate.Every reports rate.Inf), a non-positive burst with a
// positive limit rejects every request with 429, and a negative expire fails
// every request with 500 because the cache rejects the TTL.
//
// The key is only as trustworthy as the engine's proxy configuration.
// An httpx engine ignores X-Forwarded-For unless WithTrustedProxies is set, so
// behind a reverse proxy every client shares the proxy's bucket until it is. An
// engine that trusts every peer (WithTrustedProxies("0.0.0.0/0"), or a plain gin
// or hertz engine passed through WithEngine) lets each request claim a fresh IP
// and its own full burst, and each made-up address takes a slot in the limiter
// cache.
//
// Trust only your own proxies, or pass NewRateLimiter a key the caller cannot
// forge, such as an authenticated user ID.
func NewRateLimiterByClientIP(limit time.Duration, burst int, expire time.Duration, options ...Option) httpx.Middleware {
	return NewRateLimiter(
		func(ctx httpx.Context) string {
			return clientKey(ctx.ClientIP())
		},
		func(ctx httpx.Context) (*rate.Limiter, time.Duration) {
			return rate.NewLimiter(rate.Every(limit), burst), expire
		},
		options...,
	)
}

// clientKey is the bucket of a client address: the /64 of an IPv6 address, any
// other string as it is.
func clientKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return prefix.String()
}
