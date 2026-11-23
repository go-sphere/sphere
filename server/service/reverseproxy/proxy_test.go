package reverseproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sphere/sphere/cache/memory"
	"github.com/go-sphere/sphere/storage/kvcache"
)

func TestDefaultCacheKey(t *testing.T) {
	tests := []struct {
		name   string
		method string
		target string
		header http.Header
		want   string
	}{
		{name: "GET path", method: http.MethodGet, target: "/items", want: "example.com/items"},
		{name: "GET query", method: http.MethodGet, target: "/items?page=2&owner=alice", want: "example.com/items?page=2&owner=alice"},
		{name: "GET host", method: http.MethodGet, target: "http://api.example.com:8080/items", want: "api.example.com:8080/items"},
		{name: "HEAD bypasses cache", method: http.MethodHead, target: "/items?page=2", want: ""},
		{name: "Range bypasses cache", method: http.MethodGet, target: "/file.bin", header: http.Header{"Range": {"bytes=0-3"}}, want: ""},
		{name: "POST bypasses cache", method: http.MethodPost, target: "/items?page=2", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.target, nil)
			for name, values := range tt.header {
				req.Header[name] = values
			}
			if got := defaultCacheKey(req); got != tt.want {
				t.Fatalf("defaultCacheKey() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestCreateCacheReverseProxy tests the creation of a cached reverse proxy
// TestCacheTeeDoesNotRaceWithTrailers pins that the cached copy of a body is
// taken on the proxy's own read path. A helper goroutine reading the upstream
// body raced with httputil.ReverseProxy over the response's Trailer map, which
// net/http fills at EOF; the race detector reports it.
func TestCacheTeeDoesNotRaceWithTrailers(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Trailer", "X-Checksum, X-Other, X-Third")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello"))
		w.Header().Set("X-Checksum", "abc")
		w.Header().Set("X-Other", "def")
		w.Header().Set("X-Third", "ghi")
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("Parse backend URL: %v", err)
	}
	proxy, err := CreateCacheReverseProxy(setupTestCache(t), WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}
	frontend := httptest.NewServer(proxy)
	defer frontend.Close()

	for i := range 50 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/trailers/%d", frontend.URL, i), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := frontend.Client().Do(req)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(body) != "hello" || resp.Trailer.Get("X-Checksum") != "abc" {
			t.Fatalf("body = %q, trailer = %v; want hello and the upstream trailers", body, resp.Trailer)
		}
	}
}

func TestCreateCacheReverseProxy(t *testing.T) {
	cache := setupTestCache(t)
	targetURL, _ := url.Parse("http://example.com")

	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(targetURL))
	if err != nil {
		t.Fatalf("Failed to create reverse proxy: %v", err)
	}
	if proxy == nil {
		t.Fatal("Expected non-nil proxy")
	}
}

func TestCreateCacheReverseProxyRejectsInvalidConfiguration(t *testing.T) {
	targetURL, _ := url.Parse("http://example.com")

	tests := []struct {
		name  string
		cache Cache
		opts  []Option
	}{
		{name: "nil cache", opts: []Option{WithTargetURL(targetURL)}},
		{name: "missing target", cache: setupTestCache(t)},
		{name: "nil target", cache: setupTestCache(t), opts: []Option{WithTargetURL(nil)}},
		{name: "nil cache key function", cache: setupTestCache(t), opts: []Option{
			WithTargetURL(targetURL), WithCacheKeyFunc(nil),
		}},
		{name: "nil response checker", cache: setupTestCache(t), opts: []Option{
			WithTargetURL(targetURL), WithResponseCacheCheck(nil),
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxy, err := CreateCacheReverseProxy(tt.cache, tt.opts...)
			if err == nil {
				t.Fatalf("CreateCacheReverseProxy() = (%v, nil), want error", proxy)
			}
			if proxy != nil {
				t.Fatalf("CreateCacheReverseProxy() proxy = %v, want nil", proxy)
			}
		})
	}
}

// TestServeCacheReverseProxy_NonGETNotCached tests that non-GET requests are not cached
// TestServeCacheReverseProxy_PathRewritingDirectorStillHitsCache pins that the
// cache key (and the cacheability check) are derived from the client request,
// not the director-rewritten outbound request. A director that strips a path
// prefix previously made the save-side key differ from the lookup-side key,
// so the cache silently never hit.
func TestServeCacheReverseProxy_PathRewritingDirectorStillHitsCache(t *testing.T) {
	cache := setupTestCache(t)

	backendCalls := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
		_, _ = w.Write([]byte("backend " + r.URL.Path))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(
		cache,
		WithTargetURL(backendURL),
		WithDirector(func(r *http.Request) {
			// The upstream serves under /v1; the client sees /public. This
			// rewrite must not change the cache key.
			r.URL.Path = "/v1" + r.URL.Path
		}),
	)
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}
	handler := ServeCacheReverseProxy(cache, proxy)

	first := httptest.NewRequest(http.MethodGet, "/public/doc", nil)
	firstRec := httptest.NewRecorder()
	handler(firstRec, first)
	if got := firstRec.Body.String(); got != "backend /v1/public/doc" {
		t.Fatalf("first response = %q", got)
	}

	// The save runs detached from the request, so wait until the entry lands
	// before issuing the second request.
	deadline := time.Now().Add(2 * time.Second)
	for {
		exists, err := cache.Exists(context.Background(), "example.com/public/doc")
		if err == nil && exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cached entry did not appear: exists=%v err=%v", exists, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A second, identical client request must be served from the cache.
	second := httptest.NewRequest(http.MethodGet, "/public/doc", nil)
	secondRec := httptest.NewRecorder()
	handler(secondRec, second)
	if got := secondRec.Body.String(); got != "backend /v1/public/doc" {
		t.Fatalf("second response = %q, want the cached first response", got)
	}
	if backendCalls != 1 {
		t.Fatalf("backend calls = %d, want 1 (second request should hit the cache)", backendCalls)
	}
}

func TestServeCacheReverseProxy_NonGETNotCached(t *testing.T) {
	cache := setupTestCache(t)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("post response"))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}

	handler := ServeCacheReverseProxy(cache, proxy)

	// POST request
	req := httptest.NewRequest(http.MethodPost, "/api/data", strings.NewReader("data"))
	rec := httptest.NewRecorder()
	handler(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", rec.Code)
	}

	exists, err := cache.Exists(req.Context(), "example.com/api/data")
	if err != nil && !errors.Is(err, ErrCacheNotFound) {
		t.Fatalf("Exists(non-GET key): %v", err)
	}
	if exists {
		t.Fatal("POST request should not be cached")
	}
}

func TestServeCacheReverseProxy_NonGETDoesNotReplayGETCache(t *testing.T) {
	cache := setupTestCache(t)
	ctx := context.Background()
	if err := cache.Save(ctx, "example.com/api/data?scope=all", http.Header{}, strings.NewReader("cached GET")); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	backendCalls := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
		_, _ = w.Write([]byte("backend POST"))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/data?scope=all", strings.NewReader("data"))
	rec := httptest.NewRecorder()
	ServeCacheReverseProxy(cache, proxy)(rec, req)

	if backendCalls != 1 {
		t.Fatalf("backend calls = %d, want 1", backendCalls)
	}
	if got := rec.Body.String(); got != "backend POST" {
		t.Fatalf("response = %q, want backend response", got)
	}
}

func TestServeCacheReverseProxy_QueryParametersAreIsolated(t *testing.T) {
	cache := setupTestCache(t)
	ctx := context.Background()
	if err := cache.Save(ctx, "example.com/search?user=alice", http.Header{}, strings.NewReader("alice cache")); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	backendCalls := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls++
		_, _ = w.Write([]byte("backend " + r.URL.RawQuery))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}
	handler := ServeCacheReverseProxy(cache, proxy)

	aliceReq := httptest.NewRequest(http.MethodGet, "/search?user=alice", nil)
	aliceRec := httptest.NewRecorder()
	handler(aliceRec, aliceReq)
	if got := aliceRec.Body.String(); got != "alice cache" {
		t.Fatalf("alice response = %q, want cached response", got)
	}

	bobReq := httptest.NewRequest(http.MethodGet, "/search?user=bob", nil)
	bobRec := httptest.NewRecorder()
	handler(bobRec, bobReq)
	if got := bobRec.Body.String(); got != "backend user=bob" {
		t.Fatalf("bob response = %q, want backend response", got)
	}
	if backendCalls != 1 {
		t.Fatalf("backend calls = %d, want 1", backendCalls)
	}
}

// TestServeCacheReverseProxy_CustomCacheKeyFunc tests custom cache key generation
func TestServeCacheReverseProxy_CustomCacheKeyFunc(t *testing.T) {
	cache := setupTestCache(t)

	var backendCalls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("response"))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)

	customKeyFunc := func(r *http.Request) string {
		if r.Method != http.MethodGet {
			return ""
		}
		// Include query parameters in cache key
		return r.URL.Path + "?" + r.URL.RawQuery
	}

	proxy, err := CreateCacheReverseProxy(
		cache,
		WithTargetURL(backendURL),
		WithCacheKeyFunc(customKeyFunc),
	)
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}

	handler := ServeCacheReverseProxy(cache, proxy, WithServeCacheKeyFunc(customKeyFunc))

	// First request populates cache via upstream.
	req := httptest.NewRequest(http.MethodGet, "/api?user=123", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "response" {
		t.Fatalf("first response = %d %q, want 200 response", rec.Code, rec.Body.String())
	}

	waitForCondition(t, 2*time.Second, func() (bool, error) {
		ok, err := cache.Exists(t.Context(), "/api?user=123")
		if errors.Is(err, ErrCacheNotFound) {
			return false, nil
		}
		return ok, err
	})

	// Second request hits cache without calling upstream again.
	req2 := httptest.NewRequest(http.MethodGet, "/api?user=123", nil)
	rec2 := httptest.NewRecorder()
	handler(rec2, req2)
	if rec2.Code != http.StatusOK || rec2.Body.String() != "response" {
		t.Fatalf("cached response = %d %q, want 200 response", rec2.Code, rec2.Body.String())
	}
	if calls := backendCalls.Load(); calls != 1 {
		t.Fatalf("backend calls = %d, want 1", calls)
	}
}

// TestServeCacheReverseProxy_CustomResponseChecker tests custom response caching logic
func TestServeCacheReverseProxy_CustomResponseChecker(t *testing.T) {
	cache := setupTestCache(t)

	var backendCalls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls.Add(1)
		if strings.Contains(r.URL.Path, "error") {
			w.WriteHeader(http.StatusInternalServerError)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_, _ = w.Write([]byte("response"))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)

	// Custom checker that also caches 500 errors
	customChecker := func(resp *http.Response) bool {
		return resp.Request.Method == http.MethodGet
	}

	proxy, err := CreateCacheReverseProxy(
		cache,
		WithTargetURL(backendURL),
		WithResponseCacheCheck(customChecker),
	)
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}

	handler := ServeCacheReverseProxy(cache, proxy)

	// Request that returns 500 populates cache.
	req := httptest.NewRequest(http.MethodGet, "/error", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("Expected status 500, got %d", rec.Code)
	}

	waitForCondition(t, 2*time.Second, func() (bool, error) {
		ok, err := cache.Exists(t.Context(), "example.com/error")
		if errors.Is(err, ErrCacheNotFound) {
			return false, nil
		}
		return ok, err
	})

	// Second request replays cached 500 response without hitting upstream again.
	req2 := httptest.NewRequest(http.MethodGet, "/error", nil)
	rec2 := httptest.NewRecorder()
	handler(rec2, req2)
	if rec2.Code != http.StatusInternalServerError || rec2.Body.String() != "response" {
		t.Fatalf("cached error response = %d %q, want 500 response", rec2.Code, rec2.Body.String())
	}
	if calls := backendCalls.Load(); calls != 1 {
		t.Fatalf("backend calls = %d, want 1", calls)
	}
}

// setupTestCache creates a test cache instance with in-memory storage.
func setupTestCache(t *testing.T) *CommonCache {
	t.Helper()

	storageCache := memory.NewByteCache()
	t.Cleanup(func() { _ = storageCache.Close() })

	store, err := kvcache.NewClient(kvcache.Config{}, storageCache)
	if err != nil {
		t.Fatalf("Failed to create storage: %v", err)
	}

	headerCache := memory.NewByteCache()
	t.Cleanup(func() { _ = headerCache.Close() })

	return NewByteCache(
		headerCache,
		store,
	)
}

// TestServeCacheReverseProxy_CacheHitPreservesStatus verifies that a cache hit
// replays the original upstream status code instead of a hardcoded 200, and that
// the internal cache-status header is not leaked to the client.
func TestServeCacheReverseProxy_CacheHitPreservesStatus(t *testing.T) {
	cache := setupTestCache(t)
	ctx := (&http.Request{}).Context()

	// Populate the cache the same way ModifyResponse does for a non-200 response.
	header := http.Header{
		"Content-Type":    []string{"text/plain"},
		cacheStatusHeader: []string{strconv.Itoa(http.StatusInternalServerError)},
	}
	if err := cache.Save(ctx, "example.com/status", header, strings.NewReader("cached error body")); err != nil {
		t.Fatalf("Failed to save cache: %v", err)
	}

	backendURL, _ := url.Parse("http://example.com")
	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}
	handler := ServeCacheReverseProxy(cache, proxy)

	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("Expected replayed status 500, got %d", rec.Code)
	}
	if body := rec.Body.String(); body != "cached error body" {
		t.Errorf("Expected 'cached error body', got %q", body)
	}
	if got := rec.Header().Get(cacheStatusHeader); got != "" {
		t.Errorf("Internal cache-status header leaked to client: %q", got)
	}
}

// TestServeCacheReverseProxy_CacheHitRejectsInvalidStatus verifies that a
// corrupted or poisoned cache entry cannot crash the handler: net/http panics on
// a status outside 100-999, so out-of-range and unparseable values must fall
// back to 200 instead of reaching WriteHeader.
func TestServeCacheReverseProxy_CacheHitRejectsInvalidStatus(t *testing.T) {
	for _, poisoned := range []string{"0", "-1", "99", "100", "199", "600", "1000", "99999", "not-a-number"} {
		t.Run(poisoned, func(t *testing.T) {
			cache := setupTestCache(t)
			ctx := (&http.Request{}).Context()

			header := http.Header{
				"Content-Type":    []string{"text/plain"},
				cacheStatusHeader: []string{poisoned},
			}
			if err := cache.Save(ctx, "example.com/poisoned", header, strings.NewReader("cached body")); err != nil {
				t.Fatalf("Failed to save cache: %v", err)
			}

			backendURL, _ := url.Parse("http://example.com")
			proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
			if err != nil {
				t.Fatalf("Failed to create proxy: %v", err)
			}
			handler := ServeCacheReverseProxy(cache, proxy)

			req := httptest.NewRequest(http.MethodGet, "/poisoned", nil)
			rec := httptest.NewRecorder()
			// Must not panic.
			handler(rec, req)

			if rec.Code != http.StatusOK {
				t.Errorf("Expected fallback status 200 for poisoned value %q, got %d", poisoned, rec.Code)
			}
			if got := rec.Header().Get(cacheStatusHeader); got != "" {
				t.Errorf("Internal cache-status header leaked to client: %q", got)
			}
		})
	}
}

type saveContextCache struct {
	started chan struct{}
	release chan struct{}
	result  chan error
}

func newSaveContextCache() *saveContextCache {
	return &saveContextCache{
		started: make(chan struct{}),
		release: make(chan struct{}),
		result:  make(chan error, 1),
	}
}

func (c *saveContextCache) Exists(context.Context, string) (bool, error) {
	return false, nil
}

func (c *saveContextCache) Delete(context.Context, string) error {
	return nil
}

func (c *saveContextCache) Save(ctx context.Context, _ string, _ http.Header, reader io.Reader) error {
	if _, err := io.Copy(io.Discard, reader); err != nil {
		c.result <- err
		return err
	}
	close(c.started)
	<-c.release
	c.result <- ctx.Err()
	return nil
}

func (c *saveContextCache) Load(context.Context, string) (http.Header, io.ReadCloser, error) {
	return nil, nil, ErrCacheNotFound
}

func (c *saveContextCache) Header(context.Context, string) (http.Header, error) {
	return nil, ErrCacheNotFound
}

func TestCreateCacheReverseProxy_SaveContextOutlivesRequest(t *testing.T) {
	cache := newSaveContextCache()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("response"))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}

	requestCtx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/detached", nil).WithContext(requestCtx)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	select {
	case <-cache.started:
	case <-time.After(2 * time.Second):
		t.Fatal("cache save did not start")
	}
	cancel()
	close(cache.release)

	select {
	case err := <-cache.result:
		if err != nil {
			t.Fatalf("cache save context was canceled with request: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cache save did not finish")
	}
}

// TestDefaultResponseCacheCheck pins which responses may enter a cache that is
// keyed on the request URI alone and therefore replayable by any later caller.
func TestDefaultResponseCacheCheck(t *testing.T) {
	newResp := func(mutate func(req *http.Request, resp *http.Response)) *http.Response {
		req := httptest.NewRequest(http.MethodGet, "/resource", nil)
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Request:    req,
		}
		if mutate != nil {
			mutate(req, resp)
		}
		return resp
	}

	tests := []struct {
		name   string
		mutate func(req *http.Request, resp *http.Response)
		want   bool
	}{
		{name: "plain public GET", want: true},
		{name: "vary on accept-encoding only", want: true, mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Vary", "Accept-Encoding")
		}},
		{name: "non-200", mutate: func(_ *http.Request, resp *http.Response) {
			resp.StatusCode = http.StatusFound
		}},
		{name: "non-GET", mutate: func(req *http.Request, _ *http.Response) {
			req.Method = http.MethodPost
		}},
		{name: "request carries authorization", mutate: func(req *http.Request, _ *http.Response) {
			req.Header.Set("Authorization", "Bearer alice-token")
		}},
		{name: "request carries empty authorization", mutate: func(req *http.Request, _ *http.Response) {
			req.Header["Authorization"] = []string{""}
		}},
		{name: "request carries cookie", mutate: func(req *http.Request, _ *http.Response) {
			req.Header.Set("Cookie", "session=alice")
		}},
		{name: "request carries empty cookie", mutate: func(req *http.Request, _ *http.Response) {
			req.Header["Cookie"] = []string{""}
		}},
		{name: "response sets a cookie", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Add("Set-Cookie", "session=alice; HttpOnly")
		}},
		{name: "no-store", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "no-store")
		}},
		{name: "no-cache", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "no-cache")
		}},
		{name: "field-specific no-cache", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", `no-cache="X-Private"`)
		}},
		{name: "zero max-age", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "public, max-age=0")
		}},
		{name: "zero shared max-age", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "s-maxage=0")
		}},
		{name: "malformed max-age", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "max-age=soon")
		}},
		{name: "positive shared max-age", want: true, mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "public, s-maxage=60")
		}},
		{name: "private among directives", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "max-age=60, private")
		}},
		// This cache cannot revalidate, so a directive that demands it must
		// veto storage even when a positive max-age is present.
		{name: "must-revalidate among directives", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "max-age=60, must-revalidate")
		}},
		{name: "proxy-revalidate", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "proxy-revalidate")
		}},
		// A custom director can let Accept-Encoding through, and the key has no
		// encoding dimension, so an encoded variant must never be stored.
		{name: "encoded response", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Content-Encoding", "gzip")
		}},
		{name: "empty content-encoding", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header["Content-Encoding"] = []string{""}
		}},
		{name: "multi-header content-encoding identity and gzip", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Add("Content-Encoding", "identity")
			resp.Header.Add("Content-Encoding", "gzip")
		}},
		{name: "comma content-encoding identity and br", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Content-Encoding", "identity, br")
		}},
		{name: "identity encoding", want: true, mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Content-Encoding", "identity")
		}},
		{name: "duplicate identity encoding", want: true, mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Content-Encoding", "identity, identity")
		}},
		{name: "vary on a header not in the key", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Vary", "Accept-Language")
		}},
		{name: "vary star", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Vary", "*")
		}},
		// Expires only counts without max-age/s-maxage, and an invalid date
		// (including "0") means already stale.
		{name: "expires in the past", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Expires", "Thu, 01 Jan 1970 00:00:00 GMT")
		}},
		{name: "expires zero", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Expires", "0")
		}},
		{name: "expires not after Date", mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Date", "Mon, 02 Jan 2034 15:04:05 GMT")
			resp.Header.Set("Expires", "Mon, 02 Jan 2034 15:04:05 GMT")
		}},
		{name: "expires in the future", want: true, mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Expires", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
		}},
		{name: "max-age wins over a past expires", want: true, mutate: func(_ *http.Request, resp *http.Response) {
			resp.Header.Set("Cache-Control", "max-age=60")
			resp.Header.Set("Expires", "Thu, 01 Jan 1970 00:00:00 GMT")
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := defaultResponseCacheCheck(newResp(tt.mutate)); got != tt.want {
				t.Fatalf("defaultResponseCacheCheck() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestServeCacheReverseProxy_CredentialedResponseNotReplayed is the end-to-end
// form of the same rule: a response fetched with a bearer token must not be
// handed to an anonymous caller, and its Set-Cookie must never be replayed.
func TestServeCacheReverseProxy_CredentialedResponseNotReplayed(t *testing.T) {
	cache := setupTestCache(t)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "session=alice-secret; Path=/; HttpOnly")
		w.Header().Set("Cache-Control", "no-store, private")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"email":"alice@corp.example"}`))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}
	handler := ServeCacheReverseProxy(cache, proxy)

	authed := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	authed.Header.Set("Authorization", "Bearer alice-token")
	authedRec := httptest.NewRecorder()
	handler(authedRec, authed)
	if authedRec.Code != http.StatusOK {
		t.Fatalf("authenticated request failed with status %d", authedRec.Code)
	}

	// Give the cache-save goroutine a chance to run, so a regression that stores
	// the response is actually observed rather than raced past.
	time.Sleep(100 * time.Millisecond)

	anon := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	anonRec := httptest.NewRecorder()
	handler(anonRec, anon)

	if body := anonRec.Body.String(); strings.Contains(body, "alice@corp.example") {
		t.Fatalf("anonymous caller received the authenticated response: %s", body)
	}
	if cookie := anonRec.Header().Get("Set-Cookie"); cookie != "" {
		t.Fatalf("anonymous caller received a replayed Set-Cookie: %q", cookie)
	}
	if anonRec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous request status = %d, want %d", anonRec.Code, http.StatusUnauthorized)
	}
}

// failingSaveCache rejects every Save without reading the body, the way a
// storage backend does when the disk is full, a credential has expired, or the
// key is invalid. Everything else is delegated so cache lookups still work.
type failingSaveCache struct {
	Cache
	saveErr error
}

func (f *failingSaveCache) Save(context.Context, string, http.Header, io.Reader) error {
	return f.saveErr
}

// TestCacheSaveFailureDoesNotTruncateResponse pins the promise that a cache
// failure does not affect the client.
//
// Both sinks used to be written through a single io.MultiWriter, which fails as
// a whole the moment either side errors: a rejected cache write aborted the copy
// to the client mid-body, and because the status line was already on the wire
// the client kept a 200 with a truncated payload — the hardest kind of corruption
// to notice.
func TestCacheSaveFailureDoesNotTruncateResponse(t *testing.T) {
	payload := bytes.Repeat([]byte("abcdefgh"), 64*1024) // 512 KiB

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer backend.Close()

	saveErr := errors.New("storage is full")
	brokenCache := &failingSaveCache{Cache: setupTestCache(t), saveErr: saveErr}

	reported := make(chan error, 1)
	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(brokenCache,
		WithTargetURL(backendURL),
		WithErrorHandler(func(err error) {
			select {
			case reported <- err:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}

	handler := ServeCacheReverseProxy(brokenCache, proxy)
	frontend := httptest.NewServer(http.HandlerFunc(handler))
	defer frontend.Close()

	resp, err := frontend.Client().Get(frontend.URL + "/big")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the body failed even though only the cache write should have: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if len(body) != len(payload) {
		t.Fatalf("client received %d of %d bytes", len(body), len(payload))
	}
	if !bytes.Equal(body, payload) {
		t.Fatal("client received a corrupted body")
	}

	// The failure is still surfaced to the caller who asked for it.
	select {
	case got := <-reported:
		if !errors.Is(got, saveErr) {
			t.Fatalf("error handler got %v, want %v", got, saveErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the cache failure was never reported to the error handler")
	}
}

// TestServeCacheHitCopyErrorDoesNotPanic pins that a client disconnecting
// mid-download is an ordinary event. The serve-side error handler had no
// default, so an entirely optional option was the only thing standing between
// this and a nil call in the request goroutine.
func TestServeCacheHitCopyErrorDoesNotPanic(t *testing.T) {
	cache := setupTestCache(t)
	const path = "/cached-body"
	if err := cache.Save(context.Background(), "example.com"+path, http.Header{}, strings.NewReader("cached payload")); err != nil {
		t.Fatalf("seeding the cache failed: %v", err)
	}

	backendURL, _ := url.Parse("http://unused.invalid")
	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}
	// No WithServeErrorHandler: the default must absorb the write failure.
	handler := ServeCacheReverseProxy(cache, proxy)

	req := httptest.NewRequest(http.MethodGet, path, nil)
	handler(&failingResponseWriter{header: http.Header{}}, req)
}

// failingResponseWriter fails every write, standing in for a client that
// disconnected while the cached body was being copied to it.
type failingResponseWriter struct {
	header http.Header
}

func (f *failingResponseWriter) Header() http.Header { return f.header }

func (f *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("connection reset by peer")
}

func (f *failingResponseWriter) WriteHeader(int) {}

func TestNilOptionsAreSkipped(t *testing.T) {
	t.Parallel()

	opts := newOptions(nil, WithSaveTimeout(time.Second), nil)
	if opts.saveTimeout != time.Second || opts.keygen == nil || opts.checker == nil || opts.errorHandler == nil {
		t.Fatalf("options lost a default or the explicit timeout: %+v", opts)
	}
	serveOpts := newServeOptions(nil, nil)
	if serveOpts.keygen == nil || serveOpts.errorHandler == nil {
		t.Fatalf("serve options lost a default: %+v", serveOpts)
	}
}

func TestWithSaveTimeout(t *testing.T) {
	t.Parallel()

	// Positive duration
	opts := newOptions(WithSaveTimeout(15 * time.Second))
	if opts.saveTimeout != 15*time.Second {
		t.Fatalf("expected saveTimeout 15s, got %v", opts.saveTimeout)
	}

	// Zero duration falls back to default
	optsZero := newOptions(WithSaveTimeout(0))
	if optsZero.saveTimeout != defaultSaveTimeout {
		t.Fatalf("expected defaultSaveTimeout for 0, got %v", optsZero.saveTimeout)
	}

	// Negative duration falls back to default
	optsNeg := newOptions(WithSaveTimeout(-1 * time.Second))
	if optsNeg.saveTimeout != defaultSaveTimeout {
		t.Fatalf("expected defaultSaveTimeout for negative, got %v", optsNeg.saveTimeout)
	}
}

func TestWithDirector(t *testing.T) {
	var receivedCustomHeader string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedCustomHeader = r.Header.Get("X-Director-Test")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("director response"))
	}))
	defer backend.Close()

	cache := setupTestCache(t)
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("Parse URL: %v", err)
	}

	proxy, err := CreateCacheReverseProxy(cache,
		WithTargetURL(backendURL),
		WithDirector(func(req *http.Request) {
			req.Header.Set("X-Director-Test", "applied")
		}),
	)
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/test-director", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if receivedCustomHeader != "applied" {
		t.Fatalf("X-Director-Test = %q, want applied", receivedCustomHeader)
	}
}

// TestWithTargetURL_LastWins pins that the default director routes to the
// target in effect when the request is proxied, so a later WithTargetURL fully
// replaces an earlier one instead of leaving the first target's host behind.
func TestWithTargetURL_LastWins(t *testing.T) {
	var firstCalls, secondCalls atomic.Int32
	var secondHost string
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalls.Add(1)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalls.Add(1)
		secondHost = r.Host
	}))
	defer second.Close()

	firstURL, _ := url.Parse(first.URL)
	secondURL, _ := url.Parse(second.URL)
	proxy, err := CreateCacheReverseProxy(setupTestCache(t), WithTargetURL(firstURL), WithTargetURL(secondURL))
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}

	proxy.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", nil))

	if firstCalls.Load() != 0 || secondCalls.Load() != 1 {
		t.Fatalf("calls: first=%d second=%d, want 0 and 1", firstCalls.Load(), secondCalls.Load())
	}
	if secondHost != secondURL.Host {
		t.Fatalf("upstream Host = %q, want %q", secondHost, secondURL.Host)
	}
}

// TestServeCacheReverseProxy_HostIsPartOfDefaultKey pins that the default key
// separates inbound hosts. The client picks the Host and the proxy forwards it
// as X-Forwarded-Host, so with a URI-only key one request carrying a forged
// Host could store a response every other client is then served.
func TestServeCacheReverseProxy_HostIsPartOfDefaultKey(t *testing.T) {
	cache := &saveNotifyCache{Cache: setupTestCache(t), saved: make(chan error, 1)}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
		_, _ = w.Write([]byte("asset host: " + r.Header.Get("X-Forwarded-Host")))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}
	handler := ServeCacheReverseProxy(cache, proxy)

	forged := httptest.NewRequest(http.MethodGet, "/index.html", nil)
	forged.Host = "evil.example"
	handler(httptest.NewRecorder(), forged)

	select {
	case err := <-cache.saved:
		if err != nil {
			t.Fatalf("saving the forged response: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("forged response was not saved")
	}

	victim := httptest.NewRequest(http.MethodGet, "/index.html", nil)
	victim.Host = "www.example.com"
	rec := httptest.NewRecorder()
	handler(rec, victim)
	if got := rec.Body.String(); got != "asset host: www.example.com" {
		t.Fatalf("victim response = %q, want its own host", got)
	}
}

// saveNotifyCache reports the result of a Save on saved when it has room.
type saveNotifyCache struct {
	Cache
	saved chan error
}

func (c *saveNotifyCache) Save(ctx context.Context, key string, header http.Header, reader io.Reader) error {
	err := c.Cache.Save(ctx, key, header, reader)
	select {
	case c.saved <- err:
	default:
	}
	return err
}

func TestWithServeErrorHandler(t *testing.T) {
	// Nil error handler is ignored (keeps default)
	serveOpts := newServeOptions(WithServeErrorHandler(nil))
	if serveOpts.errorHandler == nil {
		t.Fatal("errorHandler should not be nil after WithServeErrorHandler(nil)")
	}

	// Custom error handler is called on write failure during cache hit replay
	cache := setupTestCache(t)
	const path = "/cached-for-error-handler"
	if err := cache.Save(context.Background(), "example.com"+path, http.Header{}, strings.NewReader("cached payload")); err != nil {
		t.Fatalf("seeding cache failed: %v", err)
	}

	backendURL, _ := url.Parse("http://unused.invalid")
	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}

	var capturedErr error
	var capturedReq *http.Request
	handler := ServeCacheReverseProxy(cache, proxy, WithServeErrorHandler(func(w http.ResponseWriter, r *http.Request, err error) {
		capturedErr = err
		capturedReq = r
	}))

	req := httptest.NewRequest(http.MethodGet, path, nil)
	handler(&failingResponseWriter{header: http.Header{}}, req)

	if capturedErr == nil {
		t.Fatal("expected error to be reported to WithServeErrorHandler, got nil")
	}
	if capturedReq != req {
		t.Fatalf("expected request %v, got %v", req, capturedReq)
	}
}

func TestWithServeCacheKeyFunc(t *testing.T) {
	cache := setupTestCache(t)
	const customKey = "custom-key-123"
	if err := cache.Save(context.Background(), customKey, http.Header{"Content-Type": []string{"text/plain"}}, strings.NewReader("custom cached payload")); err != nil {
		t.Fatalf("seeding cache failed: %v", err)
	}

	backendHitCount := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendHitCount++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("backend payload"))
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(cache,
		WithTargetURL(backendURL),
	)
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}

	// Case 1: custom key function returns the cached key -> cache hit
	handlerWithCustomKey := ServeCacheReverseProxy(cache, proxy, WithServeCacheKeyFunc(func(r *http.Request) string {
		if r.URL.Path == "/use-custom-key" {
			return customKey
		}
		return ""
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/use-custom-key", nil)
	handlerWithCustomKey(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "custom cached payload" {
		t.Fatalf("body = %q, want custom cached payload", rec.Body.String())
	}
	if backendHitCount != 0 {
		t.Fatalf("backend hit count = %d, want 0 on cache hit", backendHitCount)
	}

	// Case 2: keygen returns empty string -> cache skipped, forwards to upstream proxy
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/skip-cache", nil)
	handlerWithCustomKey(rec2, req2)

	if rec2.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec2.Code)
	}
	if rec2.Body.String() != "backend payload" {
		t.Fatalf("body = %q, want backend payload", rec2.Body.String())
	}
	if backendHitCount != 1 {
		t.Fatalf("backend hit count = %d, want 1 after upstream proxy", backendHitCount)
	}
}

func TestReverseProxyConcurrentCacheStreaming(t *testing.T) {
	cache := setupTestCache(t)

	payload := bytes.Repeat([]byte("0123456789abcdef"), 4*1024)
	expectedHash := sha256.Sum256(payload)

	var upstreamCalls atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("Parse URL: %v", err)
	}

	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}

	handler := ServeCacheReverseProxy(cache, proxy)
	frontend := httptest.NewServer(http.HandlerFunc(handler))
	defer frontend.Close()

	const concurrentClients = 8
	var wg sync.WaitGroup

	for clientID := range concurrentClients {
		wg.Go(func() {
			// Alternating: some clients hit the shared key /shared-payload, some hit client-specific keys
			path := "/shared-payload"
			if clientID%2 == 1 {
				path = fmt.Sprintf("/client-%d-payload", clientID)
			}

			resp, reqErr := frontend.Client().Get(frontend.URL + path)
			if reqErr != nil {
				t.Errorf("client %d GET error: %v", clientID, reqErr)
				return
			}
			defer func() { _ = resp.Body.Close() }()

			body, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				t.Errorf("client %d ReadAll error: %v", clientID, readErr)
				return
			}

			if resp.StatusCode != http.StatusOK {
				t.Errorf("client %d got status %d, want 200", clientID, resp.StatusCode)
				return
			}

			if len(body) != len(payload) {
				t.Errorf("client %d got %d bytes, want %d", clientID, len(body), len(payload))
				return
			}

			if sha256.Sum256(body) != expectedHash {
				t.Errorf("client %d got corrupted body hash mismatch", clientID)
				return
			}
		})
	}

	wg.Wait()
	waitForCondition(t, 2*time.Second, func() (bool, error) {
		exists, err := cache.Exists(t.Context(), strings.TrimPrefix(frontend.URL, "http://")+"/shared-payload")
		if errors.Is(err, ErrCacheNotFound) {
			return false, nil
		}
		return exists, err
	})

	beforeHit := upstreamCalls.Load()
	resp, err := frontend.Client().Get(frontend.URL + "/shared-payload")
	if err != nil {
		t.Fatalf("cached GET: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read cached response: read=%v close=%v", readErr, closeErr)
	}
	if resp.StatusCode != http.StatusOK || sha256.Sum256(body) != expectedHash {
		t.Fatalf("cached response = status %d hash %x, want status 200 hash %x", resp.StatusCode, sha256.Sum256(body), expectedHash)
	}
	if got := upstreamCalls.Load(); got != beforeHit {
		t.Fatalf("cache hit reached upstream: calls %d -> %d", beforeHit, got)
	}
}

// blockingCache simulates slow or broken storage save behavior
type customFailureCache struct {
	Cache
	saveMode  int // 0: immediate error, 1: error after partial read, 2: hang until ctx cancel
	saveCalls atomic.Int64
}

func (c *customFailureCache) Save(ctx context.Context, key string, header http.Header, reader io.Reader) error {
	c.saveCalls.Add(1)
	switch c.saveMode {
	case 0:
		// Immediate error without reading
		return errors.New("immediate storage failure")
	case 1:
		// Read 16KB then fail
		buf := make([]byte, 16*1024)
		_, _ = io.ReadFull(reader, buf)
		return errors.New("storage network timeout during save")
	case 2:
		// Hang until context is done
		<-ctx.Done()
		return ctx.Err()
	default:
		return c.Cache.Save(ctx, key, header, reader)
	}
}

// TestReverseProxyBrokenCacheSinks verifies that when cache Save fails or hangs,
// the client receives 100% of the upstream stream without truncation or error.
func TestReverseProxyBrokenCacheSinks(t *testing.T) {
	modes := []struct {
		name string
		mode int
	}{
		{name: "immediate save error", mode: 0},
		{name: "mid-stream save error", mode: 1},
		{name: "hung save with saveTimeout", mode: 2},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			baseCache := setupTestCache(t)
			brokenCache := &customFailureCache{
				Cache:    baseCache,
				saveMode: tc.mode,
			}

			payload := bytes.Repeat([]byte("0123456789ABCDEF"), 4*1024)
			expectedHash := sha256.Sum256(payload)

			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload)
			}))
			defer backend.Close()

			backendURL, err := url.Parse(backend.URL)
			if err != nil {
				t.Fatalf("Parse backend URL: %v", err)
			}

			var recordedErrors atomic.Int64
			proxy, err := CreateCacheReverseProxy(
				brokenCache,
				WithTargetURL(backendURL),
				WithSaveTimeout(100*time.Millisecond),
				WithErrorHandler(func(err error) {
					recordedErrors.Add(1)
				}),
			)
			if err != nil {
				t.Fatalf("CreateCacheReverseProxy: %v", err)
			}

			handler := ServeCacheReverseProxy(brokenCache, proxy)
			frontend := httptest.NewServer(http.HandlerFunc(handler))
			defer frontend.Close()

			resp, err := frontend.Client().Get(frontend.URL + "/test-sink")
			if err != nil {
				t.Fatalf("GET request failed: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("Client body read failed: %v", err)
			}

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Status = %d, want 200", resp.StatusCode)
			}

			if len(body) != len(payload) {
				t.Fatalf("Client received %d bytes, want %d bytes (truncated!)", len(body), len(payload))
			}

			if sha256.Sum256(body) != expectedHash {
				t.Fatalf("Client received corrupted data payload")
			}

			waitForCondition(t, 2*time.Second, func() (bool, error) {
				return recordedErrors.Load() == 1, nil
			})
			if got := brokenCache.saveCalls.Load(); got != 1 {
				t.Fatalf("cache Save calls = %d, want 1", got)
			}
		})
	}
}

func TestReverseProxyClientDisconnectDrainsBackendRequests(t *testing.T) {
	cache := setupTestCache(t)

	payload := bytes.Repeat([]byte("X"), 256*1024) // 256 KB

	var backendActive atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendActive.Add(1)
		defer backendActive.Add(-1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		// Write chunks with small delay
		for i := 0; i < len(payload); i += 16 * 1024 {
			end := min(i+16*1024, len(payload))
			_, writeErr := w.Write(payload[i:end])
			if writeErr != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("Parse URL: %v", err)
	}

	proxy, err := CreateCacheReverseProxy(cache, WithTargetURL(backendURL), WithSaveTimeout(500*time.Millisecond))
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}

	handler := ServeCacheReverseProxy(cache, proxy)
	frontend := httptest.NewServer(http.HandlerFunc(handler))
	defer frontend.Close()

	var wg sync.WaitGroup
	for idx := range 8 {
		wg.Go(func() {
			req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/abort-%d", frontend.URL, idx), nil)
			if err != nil {
				t.Errorf("NewRequest: %v", err)
				return
			}
			resp, reqErr := http.DefaultClient.Do(req)
			if reqErr != nil {
				return
			}
			// Read a small chunk and close connection abruptly
			buf := make([]byte, 512)
			_, _ = resp.Body.Read(buf)
			_ = resp.Body.Close()
		})
	}
	wg.Wait()

	waitForCondition(t, 2*time.Second, func() (bool, error) {
		return backendActive.Load() == 0, nil
	})
}

func TestReverseProxyUpstreamAbruptCloseIsNotCached(t *testing.T) {
	cache := setupTestCache(t)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("initial partial data"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Close the connection abruptly by hijacking
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
		}
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("Parse URL: %v", err)
	}

	saveError := make(chan error, 1)
	proxy, err := CreateCacheReverseProxy(
		cache,
		WithTargetURL(backendURL),
		WithSaveTimeout(500*time.Millisecond),
		WithErrorHandler(func(err error) { saveError <- err }),
	)
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}

	handler := ServeCacheReverseProxy(cache, proxy)
	frontend := httptest.NewServer(http.HandlerFunc(handler))
	defer frontend.Close()

	resp, err := frontend.Client().Get(frontend.URL + "/abrupt")
	var readErr error
	if err == nil {
		_, readErr = io.ReadAll(resp.Body)
		if closeErr := resp.Body.Close(); closeErr != nil && readErr == nil {
			readErr = closeErr
		}
	}
	if err == nil && readErr == nil {
		t.Fatal("abrupt upstream close produced neither request nor body-read error")
	}

	select {
	case err := <-saveError:
		if err == nil {
			t.Fatal("cache save error callback received nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cache save failure was not reported")
	}
	exists, err := cache.Exists(t.Context(), strings.TrimPrefix(frontend.URL, "http://")+"/abrupt")
	if !errors.Is(err, ErrCacheNotFound) {
		t.Fatalf("Exists(aborted response) error = %v, want %v", err, ErrCacheNotFound)
	}
	if exists {
		t.Fatal("cache stored aborted response")
	}
}

func TestCreateCacheReverseProxy_ClonesXForwardedFor(t *testing.T) {
	cache := setupTestCache(t)
	var gotForwardedFor string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotForwardedFor = r.Header.Get("X-Forwarded-For")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("Parse URL: %v", err)
	}

	proxy, err := CreateCacheReverseProxy(
		cache,
		WithTargetURL(backendURL),
		WithDirector(func(r *http.Request) {
			if got := r.Header.Get("X-Forwarded-For"); got != "10.0.0.1, 192.0.2.10" {
				t.Errorf("director X-Forwarded-For = %q, want %q", got, "10.0.0.1, 192.0.2.10")
			}
			r.Header["X-Forwarded-For"] = append(r.Header["X-Forwarded-For"], "9.9.9.9")
			r.Header["X-Forwarded-For"][0] = "mutated"
		}),
	)
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}

	forwarded := make([]string, 1, 4)
	forwarded[0] = "10.0.0.1"
	req := httptest.NewRequest(http.MethodGet, "http://example.com/xff", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header["X-Forwarded-For"] = forwarded

	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if forwarded[0] != "10.0.0.1" {
		t.Fatalf("inbound X-Forwarded-For slice was mutated: %v", forwarded)
	}
	if expanded := forwarded[:2]; expanded[1] != "" {
		t.Fatalf("inbound X-Forwarded-For backing array was overwritten: %q", expanded[1])
	}
	if gotForwardedFor != "mutated" {
		t.Fatalf("upstream X-Forwarded-For = %q, want %q", gotForwardedFor, "mutated")
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, check func() (bool, error)) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := check()
		if err != nil {
			t.Fatalf("condition check: %v", err)
		}
		if ok {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("condition not met within %s", timeout)
		}
	}
}

func TestServeCacheReverseProxy_NonBodyStatusesAndLowercaseStatusHeader(t *testing.T) {
	c := setupTestCache(t)
	ctx := t.Context()

	// Pre-seeded 204 and lowercase x-sphere-cache-status entries replay cleanly
	// without leaking internal headers or writing a body for 204/304.
	if err := c.Save(ctx, "example.com/no-content-cached", http.Header{
		cacheStatusHeader: []string{"204"},
	}, strings.NewReader("ignored-body")); err != nil {
		t.Fatalf("Save(204): %v", err)
	}
	if err := c.Save(ctx, "example.com/lowercase-status", http.Header{
		"x-sphere-cache-status": []string{"201"},
		"Content-Type":          []string{"text/plain"},
	}, strings.NewReader("created")); err != nil {
		t.Fatalf("Save(201): %v", err)
	}

	var calls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/upstream-204":
			w.WriteHeader(http.StatusNoContent)
		case "/upstream-304":
			w.WriteHeader(http.StatusNotModified)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(c,
		WithTargetURL(backendURL),
		WithResponseCacheCheck(func(*http.Response) bool { return true }),
	)
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}
	handler := ServeCacheReverseProxy(c, proxy)

	rec204 := httptest.NewRecorder()
	handler(rec204, httptest.NewRequest(http.MethodGet, "http://example.com/no-content-cached", nil))
	if rec204.Code != http.StatusNoContent || rec204.Body.Len() != 0 {
		t.Fatalf("cached 204 = %d %q, want 204 empty", rec204.Code, rec204.Body.String())
	}

	recLower := httptest.NewRecorder()
	handler(recLower, httptest.NewRequest(http.MethodGet, "http://example.com/lowercase-status", nil))
	if recLower.Code != http.StatusCreated || recLower.Body.String() != "created" {
		t.Fatalf("cached lowercase 201 = %d %q, want 201 created", recLower.Code, recLower.Body.String())
	}
	for k := range recLower.Header() {
		if strings.EqualFold(k, cacheStatusHeader) {
			t.Fatalf("internal status header %q leaked to client", k)
		}
	}

	// Upstream 204 and 304 must pass through without wrapping/caching bodies.
	for _, p := range []string{"/upstream-204", "/upstream-304"} {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodGet, "http://example.com"+p, nil))
		if _, err := c.Exists(ctx, "example.com"+p); !errors.Is(err, ErrCacheNotFound) {
			t.Fatalf("path %s unexpectedly entered cache: err=%v", p, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
}

// TestServeCacheReverseProxy_CredentialedRequestBypassesCachedAnonymousResponse
// pins the read-side symmetry with defaultResponseCacheCheck: once an anonymous
// caller populates the cache for a URL, a caller carrying Authorization or
// Cookie must bypass the shared cached entry and fetch its own response.
func TestServeCacheReverseProxy_CredentialedRequestBypassesCachedAnonymousResponse(t *testing.T) {
	c := setupTestCache(t)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		switch {
		case r.Header.Get("Authorization") != "":
			_, _ = w.Write([]byte("user-bearer"))
		case r.Header.Get("Cookie") != "":
			_, _ = w.Write([]byte("user-cookie"))
		default:
			_, _ = w.Write([]byte("public-anon"))
		}
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	proxy, err := CreateCacheReverseProxy(c, WithTargetURL(backendURL))
	if err != nil {
		t.Fatalf("CreateCacheReverseProxy: %v", err)
	}
	handler := ServeCacheReverseProxy(c, proxy)

	// Populate shared cache with anonymous response.
	anonReq1 := httptest.NewRequest(http.MethodGet, "http://example.com/api/feed", nil)
	anonRec1 := httptest.NewRecorder()
	handler(anonRec1, anonReq1)
	if anonRec1.Code != http.StatusOK || anonRec1.Body.String() != "public-anon" {
		t.Fatalf("anon1 = %d %q, want 200 public-anon", anonRec1.Code, anonRec1.Body.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := c.Exists(t.Context(), "example.com/api/feed"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("anonymous response was not cached in time")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Bearer request bypasses the cached anonymous entry.
	authReq := httptest.NewRequest(http.MethodGet, "http://example.com/api/feed", nil)
	authReq.Header.Set("Authorization", "Bearer tok")
	authRec := httptest.NewRecorder()
	handler(authRec, authReq)
	if authRec.Code != http.StatusOK || authRec.Body.String() != "user-bearer" {
		t.Fatalf("bearer = %d %q, want 200 user-bearer", authRec.Code, authRec.Body.String())
	}

	// Cookie request bypasses the cached anonymous entry.
	cookieReq := httptest.NewRequest(http.MethodGet, "http://example.com/api/feed", nil)
	cookieReq.Header.Set("Cookie", "sid=123")
	cookieRec := httptest.NewRecorder()
	handler(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusOK || cookieRec.Body.String() != "user-cookie" {
		t.Fatalf("cookie = %d %q, want 200 user-cookie", cookieRec.Code, cookieRec.Body.String())
	}
}
