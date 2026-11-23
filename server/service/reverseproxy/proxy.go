package reverseproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sphere/sphere/core/safe"
	"github.com/go-sphere/sphere/log"
)

// cacheStatusHeader carries the original upstream status code inside the persisted
// header blob so the cached response can be replayed with its real status code.
// It is stripped from the response headers before they are sent to the client.
const cacheStatusHeader = "X-Sphere-Cache-Status"

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

type (
	// RequestCacheKeyFunc derives a cache key from a request. An empty key means do not cache.
	RequestCacheKeyFunc func(*http.Request) string
	// ResponseCacheCheckFunc reports whether a response may be stored.
	ResponseCacheCheckFunc func(*http.Response) bool
)

// inboundRequestKey is the context key under which CreateCacheReverseProxy
// stashes the client request for ModifyResponse to recover.
type inboundRequestKey struct{}

// inboundRequest returns the client request stored by Rewrite, or req itself
// when none was stored (ModifyResponse reached outside this proxy's Rewrite).
func inboundRequest(req *http.Request) *http.Request {
	if req == nil {
		return nil
	}
	if in, ok := req.Context().Value(inboundRequestKey{}).(*http.Request); ok && in != nil {
		return in
	}
	return req
}

// defaultSaveTimeout bounds how long persisting one response to the cache may
// go without progress. The save runs on a context detached from the request, so
// nothing else would ever stop it.
const defaultSaveTimeout = 30 * time.Second

// errSaveIdle is the cancellation cause of a save that made no progress for the
// save timeout.
var errSaveIdle = errors.New("reverseproxy: cache save idle timeout")

// idleReader calls onIdle once the body has gone d without delivering a byte.
// Progress is recorded as a timestamp and the timer re-checks it when it
// fires, so a read that lands at the boundary cannot lose to a callback that
// was already scheduled.
type idleReader struct {
	r      io.Reader
	d      time.Duration
	onIdle func()

	mu      sync.Mutex
	last    time.Time
	stopped bool
	timer   *time.Timer
}

func newIdleReader(r io.Reader, d time.Duration, onIdle func()) *idleReader {
	i := &idleReader{r: r, d: d, onIdle: onIdle, last: time.Now()}
	i.timer = time.AfterFunc(d, i.check)
	return i
}

func (i *idleReader) check() {
	i.mu.Lock()
	if i.stopped {
		i.mu.Unlock()
		return
	}
	if remaining := i.d - time.Since(i.last); remaining > 0 {
		i.timer.Reset(remaining)
		i.mu.Unlock()
		return
	}
	i.stopped = true
	i.mu.Unlock()
	i.onIdle()
}

// stop disarms the timer for good; onIdle is not called afterwards.
func (i *idleReader) stop() {
	i.mu.Lock()
	i.stopped = true
	i.mu.Unlock()
	i.timer.Stop()
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.mu.Lock()
		i.last = time.Now()
		i.mu.Unlock()
	}
	return n, err
}

// Options holds CreateCacheReverseProxy configuration filled by Option values.
// Its fields are unexported; use the With* options.
type Options struct {
	target       *url.URL
	director     func(*http.Request)
	errorHandler func(error)
	keygen       RequestCacheKeyFunc
	checker      ResponseCacheCheckFunc
	saveTimeout  time.Duration
}

// Option configures CreateCacheReverseProxy. A nil Option is ignored.
type Option = func(*Options)

// defaultCacheKey keys uncredentialed GET requests on the inbound Host followed
// by the request URI. Requests carrying Authorization or Cookie return "" so
// credentialed callers bypass shared cached responses and fetch directly from
// upstream (matching defaultResponseCacheCheck on the write side). So do
// requests carrying Range: the cache stores whole 200 responses and replays
// them whole, so a ranged request answered from it would get the full body
// instead of the 206 an uncached one gets. The Host
// belongs in the key because the client chooses it and the proxy forwards it
// upstream as X-Forwarded-Host: an upstream that builds URLs from that header
// would otherwise let one request with a forged Host store the response every
// other client is served.
func defaultCacheKey(request *http.Request) string {
	if request == nil || request.Method != http.MethodGet {
		return ""
	}
	if len(request.Header.Values("Authorization")) > 0 || len(request.Header.Values("Cookie")) > 0 {
		return ""
	}
	if request.Header.Get("Range") != "" {
		return ""
	}
	return request.Host + request.URL.RequestURI()
}

// defaultResponseCacheCheck decides whether a response may enter a cache that is
// shared by every client. The cache key is derived from the request's Host and
// URI alone, so anything stored here is replayable by an anonymous caller —
// which makes "is this response private?" the only question that matters.
//
// A request carrying credentials is assumed to produce a user-specific
// response, and an upstream that says no-store, private, no-cache, immediately
// stale, or sets a cookie is taken at its word. This cache cannot revalidate a
// stored response, so directives that require revalidation are rejected. Vary
// is honoured by refusing to store, not by negotiating: the cache key is
// computed from the request alone on lookup, where the response's Vary is not
// yet known, so a varying response cannot be keyed correctly and must not be
// stored at all.
//
// Callers that know better can replace this via WithResponseCacheCheck — for
// example to cache per-user responses under a key that includes the user.
func defaultResponseCacheCheck(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK {
		return false
	}
	if resp.Request == nil || resp.Request.Method != http.MethodGet {
		return false
	}
	// A credentialed request yields a response scoped to that caller.
	if len(resp.Request.Header.Values("Authorization")) > 0 || len(resp.Request.Header.Values("Cookie")) > 0 {
		return false
	}
	// Storing a Set-Cookie would hand one client's session to the next.
	if len(resp.Header.Values("Set-Cookie")) > 0 {
		return false
	}
	// The default director strips Accept-Encoding, so an encoded response only
	// appears with a custom director. The key carries no encoding dimension,
	// so a stored gzip/br variant would be replayed to clients that never
	// offered it — refuse to store it instead.
	for _, ce := range resp.Header.Values("Content-Encoding") {
		hasToken := false
		for enc := range strings.SplitSeq(ce, ",") {
			enc = strings.TrimSpace(enc)
			if enc == "" {
				continue
			}
			hasToken = true
			if !strings.EqualFold(enc, "identity") {
				return false
			}
		}
		if !hasToken {
			return false
		}
	}
	if hasUncacheableDirective(resp.Header.Values("Cache-Control")) {
		return false
	}
	if expiresForbidsStorage(resp) {
		return false
	}
	return varyIsCacheable(resp.Header.Values("Vary"))
}

// expiresForbidsStorage reports whether Expires marks the response as already
// stale. Cache-Control: max-age or s-maxage takes precedence over Expires, so
// it is consulted only without them. A value that is not a valid HTTP date
// (including "0") means stale too, as RFC 9111 says. The date is measured from
// the response's Date header, or the current time when that is absent or
// unreadable.
func expiresForbidsStorage(resp *http.Response) bool {
	expires := resp.Header.Values("Expires")
	if len(expires) == 0 || hasMaxAge(resp.Header.Values("Cache-Control")) {
		return false
	}
	at, err := http.ParseTime(expires[0])
	if err != nil {
		return true
	}
	now := time.Now()
	if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		now = date
	}
	return !at.After(now)
}

// hasMaxAge reports whether Cache-Control carries max-age or s-maxage.
func hasMaxAge(values []string) bool {
	for _, value := range values {
		for directive := range strings.SplitSeq(value, ",") {
			name, _, _ := strings.Cut(strings.TrimSpace(directive), "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "max-age", "s-maxage":
				return true
			}
		}
	}
	return false
}

// hasUncacheableDirective reports whether Cache-Control forbids shared storage
// or requires revalidation that this cache cannot perform. "private" counts
// because this cache is shared by definition. A non-positive or malformed age
// is rejected because replaying it without validation would make it stale.
func hasUncacheableDirective(values []string) bool {
	for _, value := range values {
		for directive := range strings.SplitSeq(value, ",") {
			name, rawAge, hasValue := strings.Cut(strings.TrimSpace(directive), "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "no-store", "private", "no-cache", "must-revalidate", "proxy-revalidate":
				return true
			case "max-age", "s-maxage":
				if !hasValue {
					return true
				}
				age, err := strconv.ParseInt(strings.Trim(strings.TrimSpace(rawAge), `"`), 10, 64)
				if err != nil || age <= 0 {
					return true
				}
			}
		}
	}
	return false
}

// varyIsCacheable reports whether a response's Vary can be satisfied by a cache
// keyed on the request URI alone. Only Accept-Encoding qualifies, because the
// default director strips that header before the request reaches the upstream,
// leaving a single variant. Everything else — including "*" — means the stored
// entry could be served to a request that should have received a different one.
func varyIsCacheable(values []string) bool {
	for _, value := range values {
		for field := range strings.SplitSeq(value, ",") {
			if field = strings.TrimSpace(field); field == "" {
				continue
			}
			if !strings.EqualFold(field, "Accept-Encoding") {
				return false
			}
		}
	}
	return true
}

func newOptions(opts ...Option) *Options {
	conf := &Options{
		keygen:  defaultCacheKey,
		checker: defaultResponseCacheCheck,
		errorHandler: func(err error) {
			// default: do nothing
		},
		saveTimeout: defaultSaveTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(conf)
		}
	}
	return conf
}

// WithSaveTimeout bounds how long persisting a single response to the cache may
// go without progress. It is an idle timeout, not a total one: the save context
// is canceled when no body bytes reach the cache backend for this long, so a
// slow but steady transfer of any length is saved, while a stalled upstream or
// a backend that stops reading is abandoned. A non-positive duration restores
// the default.
func WithSaveTimeout(timeout time.Duration) Option {
	return func(config *Options) {
		if timeout <= 0 {
			timeout = defaultSaveTimeout
		}
		config.saveTimeout = timeout
	}
}

// WithTargetURL sets the upstream URL and installs a default director when none is set.
// The proxy itself points the request URL at the target. The default director
// sets the outbound Host to the target's host and strips Origin, Referer, and
// Accept-Encoding. The last WithTargetURL wins.
func WithTargetURL(target *url.URL) Option {
	return func(config *Options) {
		config.target = target
		if config.director == nil {
			config.director = func(request *http.Request) {
				// Read at call time, not captured, so a later WithTargetURL wins.
				if config.target != nil {
					request.Host = config.target.Host
				}
				request.Header.Del("Origin")          // remove origin header
				request.Header.Del("Referer")         // remove referer header
				request.Header.Del("Accept-Encoding") // remove gzip encoding
			}
		}
	}
}

// WithDirector sets the request director, replacing any default installed by WithTargetURL if applied after it.
func WithDirector(director func(*http.Request)) Option {
	return func(config *Options) {
		config.director = director
	}
}

// WithErrorHandler sets the callback invoked when persisting a response to the
// cache fails. A nil handler is ignored, leaving the no-op default in place;
// storing it would turn every cache-save failure into a nil call in a background
// goroutine, where the panic is unrecoverable and takes the process down.
func WithErrorHandler(handler func(error)) Option {
	return func(config *Options) {
		if handler == nil {
			return
		}
		config.errorHandler = handler
	}
}

// WithCacheKeyFunc sets how cache keys are derived. An empty key skips caching.
func WithCacheKeyFunc(cacheKeyFunc RequestCacheKeyFunc) Option {
	return func(config *Options) {
		config.keygen = cacheKeyFunc
	}
}

// WithResponseCacheCheck sets whether an upstream response may be stored.
func WithResponseCacheCheck(checker ResponseCacheCheckFunc) Option {
	return func(config *Options) {
		config.checker = checker
	}
}

func ignoreCloseError(closer func() error) {
	_ = closer()
}

// CreateCacheReverseProxy returns a ReverseProxy that tees an eligible upstream
// body to the client and the cache. cache and WithTargetURL are required. It
// returns an error when a required dependency or callback is nil.
//
// The proxy forwards every request to the target, preserving the inbound Host
// and setting X-Forwarded-* headers, then lets the director rewrite the
// outbound request. Cache key and eligibility are computed from the inbound
// request, so they match the lookup in ServeCacheReverseProxy. For an eligible
// response the body is streamed to the client and, in the background, saved
// with cache.Save; at most one save per key runs at a time, and save failures
// go to WithErrorHandler. The proxy never reads the cache itself: wrap it with
// ServeCacheReverseProxy to serve hits. Use the same key function for both.
func CreateCacheReverseProxy(cache Cache, opts ...Option) (*httputil.ReverseProxy, error) {
	conf := newOptions(opts...)
	if cache == nil {
		return nil, errors.New("reverseproxy: cache is required")
	}
	if conf.target == nil {
		return nil, errors.New("reverseproxy: target URL is required")
	}
	if conf.keygen == nil {
		return nil, errors.New("reverseproxy: cache key function is required")
	}
	if conf.checker == nil {
		return nil, errors.New("reverseproxy: response cache checker is required")
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(conf.target)
			// Preserve NewSingleHostReverseProxy's default Host behavior. The
			// configured director may still override it after URL rewriting.
			req.Out.Host = req.In.Host
			req.Out.Header["X-Forwarded-For"] = slices.Clone(req.In.Header["X-Forwarded-For"])
			req.SetXForwarded()
			// Stash the client request before the director mutates the outbound
			// one. Cache key and cacheability are properties of what the client
			// asked for; deriving them from the outbound request would diverge
			// from the lookup path (ServeCacheReverseProxy keys on the inbound
			// request) as soon as a director rewrites the path — and would let a
			// director that strips credentials make a private response look
			// cacheable to the default checker.
			req.Out = req.Out.WithContext(context.WithValue(req.Out.Context(), inboundRequestKey{}, req.In))
			if conf.director != nil {
				conf.director(req.Out)
			}
		},
	}

	cacheFlags := sync.Map{}
	proxy.ModifyResponse = func(resp *http.Response) error {
		// resp.Request is the outbound request; recover the client request
		// stored in Rewrite so the checker and key derivation match the cache
		// lookup path.
		resp.Request = inboundRequest(resp.Request)
		if resp.StatusCode < 200 || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
			return nil
		}
		if !conf.checker(resp) {
			return nil
		}
		key := conf.keygen(resp.Request)
		if key == "" {
			return nil // no cache key, do not cache
		}
		if _, loaded := cacheFlags.LoadOrStore(key, struct{}{}); loaded {
			// Atomic check-and-set: a separate Load+Store let two concurrent
			// misses for the same key both claim it and race their saves.
			return nil // already being cached, do not cache again
		}
		cacheBody := newCacheQueue()
		// The body is teed on the proxy's own read path rather than by a helper
		// goroutine: net/http fills res.Trailer when the body reaches EOF, while
		// httputil.ReverseProxy is still reading that map, so a second reader of the
		// upstream body races with it. The cache side goes through a queue whose
		// Write never blocks, so a failing or slow cache backend cannot abort or
		// throttle the copy to the client.
		resp.Body = &teeBody{src: resp.Body, queue: cacheBody}

		// Snapshot before ModifyResponse returns: net/http may mutate resp.Header
		// or cancel resp.Request.Context() once the response starts writing.
		saveBaseCtx := context.WithoutCancel(resp.Request.Context())
		cacheHeader := resp.Header.Clone()
		statusCode := resp.StatusCode

		// goroutine to save cache
		safe.Go(func() {
			defer cacheFlags.Delete(key)
			// Detached from the request but bounded: a backend that never answers
			// must not hold this goroutine and the key's cacheFlags entry (which is
			// only cleared here) forever. The bound is idle rather than wall-clock
			// because Save consumes the body at the pace of upstream and client,
			// so a total deadline would cut off any download slower than it.
			ctx, cancel := context.WithCancelCause(saveBaseCtx)
			defer cancel(nil)
			// Cancelling ctx alone cannot unblock a Save that is parked reading
			// the body (the local driver does not observe ctx mid-copy), so the
			// queue is closed too. The copy loop then sees a closed cache side,
			// stops caching and keeps serving the client.
			body := newIdleReader(cacheBody, conf.saveTimeout, func() {
				cancel(errSaveIdle)
				cacheBody.CloseWithError(errSaveIdle)
			})
			defer body.stop()
			// Never persist a Set-Cookie: a cached entry is replayed to every
			// later caller, so storing one would hand out the session it
			// belongs to. The default checker already refuses such responses;
			// this also covers a custom checker that does not.
			cacheHeader.Del("Set-Cookie")
			cacheHeader.Set(cacheStatusHeader, strconv.Itoa(statusCode))
			if err := cache.Save(ctx, key, cacheHeader, body); err != nil {
				if errors.Is(context.Cause(ctx), errSaveIdle) {
					err = fmt.Errorf("%w after %v: %w", errSaveIdle, conf.saveTimeout, err)
				}
				// Cache save failed, but continue serving client
				// Error is silently ignored as cache is not critical
				conf.errorHandler(err)
			}
		})

		return nil
	}
	return proxy, nil
}

// ServeOptions holds ServeCacheReverseProxy configuration filled by ServeOption values.
// Its fields are unexported; use WithServeCacheKeyFunc and WithServeErrorHandler.
type ServeOptions struct {
	keygen       RequestCacheKeyFunc
	errorHandler func(http.ResponseWriter, *http.Request, error)
}

// ServeOption configures ServeCacheReverseProxy. A nil ServeOption is ignored.
type ServeOption = func(*ServeOptions)

func newServeOptions(opts ...ServeOption) *ServeOptions {
	conf := &ServeOptions{
		keygen: defaultCacheKey,
		// A default is required, not merely convenient: the handler is called
		// whenever copying a cached body to the client fails, which happens on
		// every client that disconnects mid-download. Leaving it nil made that
		// ordinary event a nil call, and this option is entirely optional, so
		// nothing pointed the caller at it.
		errorHandler: func(http.ResponseWriter, *http.Request, error) {
			// default: do nothing
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(conf)
		}
	}
	return conf
}

// WithServeErrorHandler sets the callback invoked when a cached response cannot
// be written to the client. A nil handler is ignored, leaving the no-op default
// in place.
func WithServeErrorHandler(handler func(http.ResponseWriter, *http.Request, error)) ServeOption {
	return func(opts *ServeOptions) {
		if handler == nil {
			return
		}
		opts.errorHandler = handler
	}
}

// WithServeCacheKeyFunc sets how lookup keys are derived. A nil key function is
// ignored, keeping the current one. An empty key skips the cache and goes upstream.
func WithServeCacheKeyFunc(keygen RequestCacheKeyFunc) ServeOption {
	return func(opts *ServeOptions) {
		if keygen == nil {
			return
		}
		opts.keygen = keygen
	}
}

// ServeCacheReverseProxy serves a cache hit and otherwise forwards to proxy.
// Load errors other than ErrCacheNotFound are logged and the request goes upstream.
// If cache is nil, caching is bypassed and all requests go upstream.
//
// A hit replays the stored headers and the original upstream status (200 when
// the stored status is missing or invalid) and copies the body; a copy failure,
// usually a client disconnect, goes to WithServeErrorHandler. An empty key from
// the key function skips the cache.
func ServeCacheReverseProxy(cache Cache, proxy *httputil.ReverseProxy, opts ...ServeOption) func(http.ResponseWriter, *http.Request) {
	conf := newServeOptions(opts...)
	return func(w http.ResponseWriter, r *http.Request) {
		if cache != nil {
			if key := conf.keygen(r); key != "" {
				header, body, err := cache.Load(r.Context(), key)
				switch {
				case err != nil:
					// A cache miss is expected; anything else is a cache-layer
					// failure that should not be silently swallowed.
					if !errors.Is(err, ErrCacheNotFound) {
						log.ErrorContext(r.Context(), "reverseproxy: failed to load cache", log.String("key", key), log.Err(err))
					}
				case body != nil:
					// Replay the persisted status code instead of hardcoding 200,
					// skipping the internal status header without mutating the map.
					status := http.StatusOK
					statusVal := header.Get(cacheStatusHeader)
					if statusVal == "" {
						for k, vals := range header {
							if strings.EqualFold(k, cacheStatusHeader) && len(vals) > 0 {
								statusVal = vals[0]
								break
							}
						}
					}
					if statusVal != "" {
						// Validate the range before replaying: net/http panics on a
						// status outside 100-999 and 1xx are not final statuses, so a
						// corrupted or poisoned cache entry falls back to 200.
						if code, pErr := strconv.Atoi(statusVal); pErr == nil && code >= 200 && code <= 599 {
							status = code
						}
					}
					// Copy headers to response
					for k, v := range header {
						if strings.EqualFold(k, cacheStatusHeader) {
							continue
						}
						for _, vv := range v {
							w.Header().Add(k, vv)
						}
					}
					w.WriteHeader(status)
					defer ignoreCloseError(body.Close)
					if status == http.StatusNoContent || status == http.StatusNotModified {
						return
					}
					bufPtr, _ := copyBufPool.Get().(*[]byte)
					if bufPtr == nil {
						b := make([]byte, 32*1024)
						bufPtr = &b
					}
					defer copyBufPool.Put(bufPtr)
					if _, cErr := io.CopyBuffer(w, body, *bufPtr); cErr != nil {
						conf.errorHandler(w, r, cErr)
						return
					}
					return
				}
			}
		}
		proxy.ServeHTTP(w, r)
	}
}

// errClientGone ends the cache stream when the proxy closes the body before
// reading it to the end, which it does when the client went away.
var errClientGone = errors.New("reverseproxy: response body closed before it was fully read")

// teeBody copies every chunk the proxy reads from the upstream body into the
// cache queue. It runs on the proxy's own goroutine, so the upstream body keeps
// a single reader. A queue that rejects a chunk is abandoned (the reader side
// reports why through Save) while the client's stream carries on.
type teeBody struct {
	src    io.ReadCloser
	queue  *cacheQueue
	broken bool
}

func (t *teeBody) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	if n > 0 && !t.broken {
		if _, wErr := t.queue.Write(p[:n]); wErr != nil {
			t.broken = true
			t.queue.CloseWithError(wErr)
		}
	}
	if err == io.EOF {
		t.queue.CloseWithError(nil)
	} else if err != nil {
		t.queue.CloseWithError(err)
	}
	return n, err
}

func (t *teeBody) Close() error {
	// A partial entry must not be saved: ending with an error discards it. A
	// stream that already ended cleanly keeps its nil.
	t.queue.CloseWithError(errClientGone)
	return t.src.Close()
}
