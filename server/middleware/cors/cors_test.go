package cors

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/httpxmock"
	"github.com/go-sphere/httpx/stdx"
)

func TestResolveOriginWildcard(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		allowOrigins []string
		request      string
		want         string
	}{
		{
			name:         "hostPortWildcard",
			allowOrigins: []string{"localhost:*"},
			request:      "http://localhost:3000",
			want:         "http://localhost:3000",
		},
		{
			name:         "schemeAwareWildcard",
			allowOrigins: []string{"https://*.example.com"},
			request:      "https://api.example.com",
			want:         "https://api.example.com",
		},
		{
			name:         "exactHostMatch",
			allowOrigins: []string{"localhost:4000"},
			request:      "http://localhost:4000",
			want:         "http://localhost:4000",
		},
		{
			name:         "noMatch",
			allowOrigins: []string{"https://*.example.com"},
			request:      "https://example.org",
			want:         "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := newConfig(WithAllowOrigins(tt.allowOrigins...))
			got := cfg.resolveOrigin(tt.request)
			if got != tt.want {
				t.Fatalf("resolveOrigin(%q) = %q, want %q", tt.request, got, tt.want)
			}
		})
	}
}

// TestResolveOriginWildcardNeverReflects pins that a bare "*" resolves to the
// literal wildcard and never to the caller's own origin. Reflecting it back
// while Allow-Credentials is set would let any site read authenticated
// responses with the victim's cookies.
func TestResolveOriginWildcardNeverReflects(t *testing.T) {
	t.Parallel()
	// A concrete entry listed before "*" must not be echoed either: the
	// response would then depend on Origin while carrying no Vary: Origin, and
	// a shared cache would replay one origin's answer to another.
	for _, origins := range [][]string{{"*"}, {"https://a.example", "*"}, {"*", "https://a.example"}} {
		cfg := newConfig(WithAllowOrigins(origins...))
		for _, request := range []string{"https://evil.example", "https://a.example", ""} {
			if got := cfg.resolveOrigin(request); got != "*" {
				t.Fatalf("origins %v: resolveOrigin(%q) = %q, want %q", origins, request, got, "*")
			}
		}
	}
}

// TestNewCORSRejectsWildcardWithCredentials pins that the forbidden combination
// fails at construction instead of degrading into an allow-any-origin policy.
func TestNewCORSRejectsWildcardWithCredentials(t *testing.T) {
	t.Parallel()

	if _, err := NewCORS(WithAllowOrigins("*"), WithAllowCredentials(true)); !errors.Is(err, ErrWildcardWithCredentials) {
		t.Fatalf("expected ErrWildcardWithCredentials, got %v", err)
	}

	// A per-origin wildcard stays valid: it resolves to a single matched origin.
	if _, err := NewCORS(WithAllowOrigins("https://*.example.com"), WithAllowCredentials(true)); err != nil {
		t.Fatalf("per-origin wildcard with credentials must be allowed, got %v", err)
	}

	// "*" without credentials is the ordinary public-API configuration.
	if _, err := NewCORS(WithAllowOrigins("*")); err != nil {
		t.Fatalf("wildcard without credentials must be allowed, got %v", err)
	}
}

// newRequestContext builds a mock request context carrying headers.
func newRequestContext(method string, headers map[string]string) *httpxmock.Context {
	opts := make([]httpxmock.Option, 0, len(headers))
	for key, value := range headers {
		opts = append(opts, httpxmock.WithHeader(key, value))
	}
	return httpxmock.NewRequest(method, "/", nil, opts...)
}

func TestCORS_OptionsPreflight(t *testing.T) {
	t.Parallel()

	mw, err := NewCORS(
		WithAllowOrigins("https://example.com"),
		WithAllowMethods("GET", "POST", "PUT"),
		WithAllowHeaders("X-Custom-Header", "Authorization"),
		WithExposeHeaders("X-Exposed-1", "X-Exposed-2"),
		WithMaxAge(10*time.Minute),
	)
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}

	ctx := newRequestContext(http.MethodOptions, map[string]string{
		"Origin":                         "https://example.com",
		"Access-Control-Request-Method":  http.MethodPut,
		"Access-Control-Request-Headers": "X-Custom-Header",
	})

	next := &httpxmock.Handler{}
	if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if ctx.StatusCode() != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", ctx.StatusCode())
	}
	if next.Called() {
		t.Fatal("the chain must not continue on an OPTIONS preflight")
	}
	if got := ctx.ResponseHeader("Access-Control-Allow-Origin"); got != "https://example.com" {
		t.Fatalf("Allow-Origin = %q, want https://example.com", got)
	}
	if got := ctx.ResponseHeader("Vary"); got != "Origin" {
		t.Fatalf("Vary = %q, want Origin", got)
	}
	if got := ctx.ResponseHeader("Access-Control-Allow-Methods"); got != "GET,POST,PUT" {
		t.Fatalf("Allow-Methods = %q, want GET,POST,PUT", got)
	}
	if got := ctx.ResponseHeader("Access-Control-Allow-Headers"); got != "X-Custom-Header,Authorization" {
		t.Fatalf("Allow-Headers = %q, want X-Custom-Header,Authorization", got)
	}
	if got := ctx.ResponseHeader("Access-Control-Max-Age"); got != "600" {
		t.Fatalf("Max-Age = %q, want 600", got)
	}
	// Expose-Headers is read from the actual response, not the preflight.
	if got := ctx.ResponseHeader("Access-Control-Expose-Headers"); got != "" {
		t.Fatalf("Expose-Headers = %q on a preflight, want none", got)
	}
}

func TestCORS_ActualGetRequest(t *testing.T) {
	t.Parallel()

	mw, err := NewCORS(
		WithAllowOrigins("https://example.com"),
		WithAllowMethods("GET", "POST"),
		WithExposeHeaders("X-Trace-Id"),
		WithAllowCredentials(true),
	)
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}

	ctx := newRequestContext(http.MethodGet, map[string]string{
		"Origin": "https://example.com",
	})

	next := &httpxmock.Handler{}
	if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !next.Called() {
		t.Fatal("the chain must continue on a GET request")
	}
	if got := ctx.ResponseHeader("Access-Control-Allow-Origin"); got != "https://example.com" {
		t.Fatalf("Allow-Origin = %q, want https://example.com", got)
	}
	if got := ctx.ResponseHeader("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("Allow-Credentials = %q, want true", got)
	}
	if got := ctx.ResponseHeader("Access-Control-Expose-Headers"); got != "X-Trace-Id" {
		t.Fatalf("Expose-Headers = %q, want X-Trace-Id", got)
	}
	// Methods, request headers and max age belong to the preflight response.
	for _, name := range []string{"Access-Control-Allow-Methods", "Access-Control-Allow-Headers", "Access-Control-Max-Age"} {
		if got := ctx.ResponseHeader(name); got != "" {
			t.Fatalf("%s = %q on an actual request, want none", name, got)
		}
	}
}

// TestCORS_NoOriginGetsNoCORSHeaders pins that a request whose origin is not
// allowed, or that carries none, gets only Vary. The headers used to go on every
// response, about a hundred bytes each for same-origin traffic.
func TestCORS_NoOriginGetsNoCORSHeaders(t *testing.T) {
	t.Parallel()

	mw, err := NewCORS(WithAllowOrigins("https://example.com"), WithExposeHeaders("X-Trace-Id"), WithMaxAge(time.Minute))
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}
	for name, headers := range map[string]map[string]string{
		"no origin":                 {},
		"unlisted origin":           {"Origin": "https://evil.test"},
		"unlisted origin preflight": {"Origin": "https://evil.test", "Access-Control-Request-Method": http.MethodGet},
	} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			ctx := newRequestContext(method, headers)
			next := &httpxmock.Handler{}
			if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
				t.Fatalf("Run: %v", err)
			}
			for key := range ctx.ResponseHeaders() {
				if strings.HasPrefix(key, "Access-Control-") {
					t.Errorf("%s %s: unexpected %s header", name, method, key)
				}
			}
			if got := ctx.ResponseHeader("Vary"); got != "Origin" {
				t.Errorf("%s %s: Vary = %q, want Origin", name, method, got)
			}
		}
	}
}

// TestCORS_OriginListBoundaries pins three boundary cases of the allow list: a
// sub-second max age is omitted (it truncated to "0", which disables preflight
// caching), an entry with a trailing slash still matches, and a wildcard that
// runs into the next label is unbounded with credentials.
func TestCORS_OriginListBoundaries(t *testing.T) {
	t.Parallel()

	mw, err := NewCORS(WithAllowOrigins("https://a.example/"), WithMaxAge(500*time.Millisecond))
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}
	ctx := newRequestContext(http.MethodOptions, map[string]string{
		"Origin":                        "https://a.example",
		"Access-Control-Request-Method": http.MethodGet,
	})
	if err := httpxmock.Run(ctx, (&httpxmock.Handler{}).Handle, mw); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ctx.ResponseHeader("Access-Control-Allow-Origin"); got != "https://a.example" {
		t.Errorf("entry with a trailing slash: Allow-Origin = %q, want it to match", got)
	}
	if got := ctx.ResponseHeader("Access-Control-Max-Age"); got != "" {
		t.Errorf("sub-second max age: Max-Age = %q, want the header omitted", got)
	}

	for _, pattern := range []string{"https://*example.com", "https://*evil-example.org"} {
		if _, err := NewCORS(WithAllowOrigins(pattern), WithAllowCredentials(true)); !errors.Is(err, ErrWildcardWithCredentials) {
			t.Errorf("NewCORS(%q, credentials) err = %v, want ErrWildcardWithCredentials", pattern, err)
		}
	}
	for _, pattern := range []string{"https://*-staging.example.com", "https://api-*.example.com"} {
		if _, err := NewCORS(WithAllowOrigins(pattern), WithAllowCredentials(true)); err != nil {
			t.Errorf("NewCORS(%q, credentials) err = %v, want it accepted", pattern, err)
		}
	}
}

// TestCORS_OnlyPreflightsAreAnswered pins that an OPTIONS request that is not a
// preflight reaches the router: the middleware used to answer all of them, so
// an OPTIONS route never ran and an unknown path answered 204.
func TestCORS_OnlyPreflightsAreAnswered(t *testing.T) {
	t.Parallel()

	mw, err := NewCORS(WithAllowOrigins("https://example.com"), WithExposeHeaders("X-Trace-Id"))
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}
	engine := stdx.New()
	engine.Use(mw)
	router := engine.Group("")
	router.OPTIONS("/own", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "own") })
	router.GET("/get", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "get") })

	const origin, requestMethod = "Origin", "Access-Control-Request-Method"
	for _, tt := range []struct {
		name        string
		path        string
		headers     map[string]string
		status      int
		allowOrigin string
	}{
		{"own route", "/own", nil, http.StatusOK, ""},
		{"no OPTIONS route", "/get", nil, http.StatusMethodNotAllowed, ""},
		{"unknown path", "/nope", nil, http.StatusNotFound, ""},
		{"cross-origin OPTIONS", "/own", map[string]string{origin: "https://example.com"}, http.StatusOK, "https://example.com"},
		{"request method without origin", "/own", map[string]string{requestMethod: http.MethodGet}, http.StatusOK, ""},
		{"preflight", "/own", map[string]string{origin: "https://example.com", requestMethod: http.MethodGet}, http.StatusNoContent, "https://example.com"},
		{"preflight for an unknown path", "/nope", map[string]string{origin: "https://example.com", requestMethod: http.MethodGet}, http.StatusNoContent, "https://example.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodOptions, tt.path, nil)
			for key, value := range tt.headers {
				req.Header.Set(key, value)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if rec.Code != tt.status {
				t.Errorf("status = %d, want %d", rec.Code, tt.status)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != tt.allowOrigin {
				t.Errorf("Allow-Origin = %q, want %q", got, tt.allowOrigin)
			}
		})
	}
}

func TestCORS_RequestHeadersFallback(t *testing.T) {
	t.Parallel()

	mw, err := NewCORS(WithAllowOrigins("https://example.com"))
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}

	// 1. When request provides Access-Control-Request-Headers
	ctx1 := newRequestContext(http.MethodOptions, map[string]string{
		"Origin":                         "https://example.com",
		"Access-Control-Request-Method":  http.MethodGet,
		"Access-Control-Request-Headers": "X-Custom-1,X-Custom-2",
	})
	next := &httpxmock.Handler{}
	if err := httpxmock.Run(ctx1, next.Handle, mw); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ctx1.ResponseHeader("Access-Control-Allow-Headers"); got != "X-Custom-1,X-Custom-2" {
		t.Fatalf("Allow-Headers = %q, want X-Custom-1,X-Custom-2", got)
	}

	// 2. When no request headers provided, fallback to defaultAllowHeaders
	ctx2 := newRequestContext(http.MethodOptions, map[string]string{
		"Origin":                        "https://example.com",
		"Access-Control-Request-Method": http.MethodGet,
	})
	if err := httpxmock.Run(ctx2, next.Handle, mw); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ctx2.ResponseHeader("Access-Control-Allow-Headers"); got != defaultAllowHeaders {
		t.Fatalf("Allow-Headers = %q, want default %q", got, defaultAllowHeaders)
	}
}

func TestCORS_UnmatchedOrigin(t *testing.T) {
	t.Parallel()

	mw, err := NewCORS(WithAllowOrigins("https://example.com"))
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}

	ctx := newRequestContext(http.MethodGet, map[string]string{
		"Origin": "https://unauthorized.com",
	})

	next := &httpxmock.Handler{}
	if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !next.Called() {
		t.Fatal("the chain must continue on a GET request")
	}
	if got := ctx.ResponseHeader("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("Allow-Origin = %q, want empty", got)
	}
}

// TestCORSKeepsExistingVary pins that the Origin entry is appended to a Vary
// header an outer middleware already set, not written over it.
func TestCORSKeepsExistingVary(t *testing.T) {
	mw, err := NewCORS(WithAllowOrigins("https://example.com"))
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}
	ctx := newRequestContext(http.MethodGet, map[string]string{"Origin": "https://example.com"})
	ctx.SetHeader("Vary", "Accept-Encoding")

	next := &httpxmock.Handler{}
	if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := ctx.ResponseHeaderValues("Vary")
	if !slices.Equal(got, []string{"Accept-Encoding", "Origin"}) {
		t.Fatalf("Vary = %q, want [Accept-Encoding Origin]", got)
	}
}

func TestCORS_RejectsSpoofedOriginsAndEmitsVaryRequestHeaders(t *testing.T) {
	t.Parallel()

	mw, err := NewCORS(WithAllowOrigins("https://example.com", "https://*.example.com"))
	if err != nil {
		t.Fatalf("NewCORS: %v", err)
	}

	for _, spoofed := range []string{
		"https://evil.com/https://example.com",
		"https://example.com@evil.com",
		"https://user@example.com",
		"javascript:alert(1)//https://example.com",
		"ftp://example.com",
		"https://example.com?redirect=https://evil.com",
		"https://example.com#frag",
		"null",
	} {
		ctx := newRequestContext(http.MethodGet, map[string]string{"Origin": spoofed})
		next := &httpxmock.Handler{}
		if err := httpxmock.Run(ctx, next.Handle, mw); err != nil {
			t.Fatalf("Run(%q): %v", spoofed, err)
		}
		if got := ctx.ResponseHeader("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("spoofed origin %q was accepted: Allow-Origin=%q", spoofed, got)
		}
	}

	// Echoing Access-Control-Request-Headers must include Vary: Access-Control-Request-Headers.
	echoCtx := newRequestContext(http.MethodOptions, map[string]string{
		"Origin":                         "https://app.example.com",
		"Access-Control-Request-Method":  http.MethodGet,
		"Access-Control-Request-Headers": "X-Foo, Authorization",
	})
	if err := httpxmock.Run(echoCtx, (&httpxmock.Handler{}).Handle, mw); err != nil {
		t.Fatalf("Run(echo): %v", err)
	}
	vary := echoCtx.ResponseHeaderValues("Vary")
	if !slices.Equal(vary, []string{"Origin", "Access-Control-Request-Headers"}) {
		t.Fatalf("Vary = %v, want [Origin Access-Control-Request-Headers]", vary)
	}
}

func TestNewCORSRejectsBroadWildcardsWithCredentials(t *testing.T) {
	t.Parallel()

	rejected := []string{
		"*",
		"**",
		"https://*",
		"http://*",
		"*://*",
		"*:*",
		"*.*",
		"https://*:*",
		"https://*:443",
		"*a*",
	}
	for _, pattern := range rejected {
		_, err := NewCORS(WithAllowOrigins(pattern), WithAllowCredentials(true))
		if !errors.Is(err, ErrWildcardWithCredentials) {
			t.Errorf("NewCORS(%q, credentials=true) err = %v, want ErrWildcardWithCredentials", pattern, err)
		}
	}

	accepted := []string{
		"https://*.example.com",
		"http://localhost:*",
		"http://[::1]:*",
		"http://*.internal",
	}
	for _, pattern := range accepted {
		if _, err := NewCORS(WithAllowOrigins(pattern), WithAllowCredentials(true)); err != nil {
			t.Errorf("NewCORS(%q, credentials=true) unexpected err = %v", pattern, err)
		}
	}
}

// A wildcard that ends the host matches any suffix, so "https://example.*" also
// matches "https://example.evil.com".
func TestNewCORSRejectsTrailingHostWildcardWithCredentials(t *testing.T) {
	t.Parallel()

	for _, pattern := range []string{"https://example.*", "example.*", "http://192.168.1.*:3000", "https://*.example.*"} {
		if _, err := NewCORS(WithAllowOrigins(pattern), WithAllowCredentials(true)); !errors.Is(err, ErrWildcardWithCredentials) {
			t.Errorf("NewCORS(%q, credentials) err = %v, want ErrWildcardWithCredentials", pattern, err)
		}
		if _, err := NewCORS(WithAllowOrigins(pattern)); err != nil {
			t.Errorf("NewCORS(%q) err = %v, want it accepted without credentials", pattern, err)
		}
	}
}

func TestCORSEmptyMethodListAdvertisesOptions(t *testing.T) {
	t.Parallel()

	mw, err := NewCORS(WithAllowOrigins("https://app.example.com"), WithAllowMethods())
	if err != nil {
		t.Fatal(err)
	}
	ctx := newRequestContext(http.MethodOptions, map[string]string{
		"Origin":                        "https://app.example.com",
		"Access-Control-Request-Method": http.MethodGet,
	})
	if err := httpxmock.Run(ctx, func(httpx.Context) error { return nil }, mw); err != nil {
		t.Fatal(err)
	}
	if got := ctx.Result().Header.Get("Access-Control-Allow-Methods"); got != http.MethodOptions {
		t.Fatalf("Access-Control-Allow-Methods = %q, want %q", got, http.MethodOptions)
	}
}
