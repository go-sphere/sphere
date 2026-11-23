package docs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/stdx"
	"github.com/go-sphere/sphere/core/task"
	"github.com/go-sphere/sphere/core/task/tasktest"
	"github.com/swaggo/swag"
)

func TestWebLifecycleContract(t *testing.T) {
	tasktest.AssertLifecycleContract(t, func() task.Task {
		return NewWebServer(Config{Address: "127.0.0.1:0"})
	})
}

func TestWeb_Identifier(t *testing.T) {
	t.Parallel()
	web := NewWebServer(Config{})
	if got := web.Identifier(); got != "docs" {
		t.Fatalf("web.Identifier() = %q, want docs", got)
	}
}

// TestRegisterTargetRejectsInvalidURLs pins the fail-fast validation: url.Parse
// accepts "localhost:8080" (scheme "localhost", empty host) and bare paths, and
// without the check the misconfiguration only surfaced as per-request
// "unsupported protocol scheme" proxy failures.
func TestRegisterTargetRejectsInvalidURLs(t *testing.T) {
	t.Parallel()

	spec := &swag.Spec{InfoInstanceName: "TargetV1"}
	for _, target := range []string{"localhost:8080", "/api", "ftp://example.com", "https://"} {
		if err := registerTarget(http.NewServeMux(), spec, target); err == nil {
			t.Errorf("registerTarget(%q) = nil, want an error", target)
		}
	}
}

func TestNewIndexHandler(t *testing.T) {
	t.Parallel()

	body := []byte("<html><body>Docs Index</body></html>")
	handler := newIndexHandler(body)

	t.Run("GET / returns index HTML", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/html" {
			t.Fatalf("Content-Type = %q, want text/html", ct)
		}
		if rec.Body.String() != string(body) {
			t.Fatalf("body = %q, want %q", rec.Body.String(), string(body))
		}
	})

	t.Run("HEAD / returns 200 with empty body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("HEAD body length = %d, want 0", rec.Body.Len())
		}
	})

	t.Run("GET /other returns 404", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/other", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
	})
}

func TestNewHandlerRejectsNilTargetSpec(t *testing.T) {
	t.Parallel()

	web := NewWebServer(Config{Targets: []Target{{Address: "https://api.example.com"}}})
	handler, err := web.newHandler()
	if err == nil {
		t.Fatal("newHandler() error = nil, want template execution error")
	}
	if handler != nil {
		t.Fatalf("newHandler() handler = %v, want nil", handler)
	}
}

func TestWithCORS(t *testing.T) {
	t.Parallel()

	baseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	corsHandler := withCORS(baseHandler)

	t.Run("OPTIONS preflight returns 204", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()
		corsHandler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("Allow-Origin = %q, want *", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Allow-Credentials = %q, want unset", got)
		}
		methods := strings.Split(rec.Header().Get("Access-Control-Allow-Methods"), ", ")
		for _, want := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if !slices.Contains(methods, want) {
				t.Errorf("Allow-Methods = %q, missing %s", methods, want)
			}
		}
		if slices.Contains(methods, "UPDATE") {
			t.Errorf("Allow-Methods = %q, lists non-existent method UPDATE", methods)
		}
		if got, want := rec.Header().Get("Access-Control-Allow-Headers"), "Accept, Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization"; got != want {
			t.Errorf("Allow-Headers = %q, want %q", got, want)
		}
		if slices.Contains(rec.Header().Values("Vary"), "Access-Control-Request-Headers") {
			t.Errorf("Vary = %q, did not expect Access-Control-Request-Headers", rec.Header().Values("Vary"))
		}
	})

	t.Run("OPTIONS preflight echoes custom Access-Control-Request-Headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		req.Header.Set("Access-Control-Request-Headers", "  X-Custom-Header, X-Trace-Id  ")
		rec := httptest.NewRecorder()
		corsHandler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
		if got, want := rec.Header().Get("Access-Control-Allow-Headers"), "X-Custom-Header, X-Trace-Id"; got != want {
			t.Fatalf("Allow-Headers = %q, want %q", got, want)
		}
		if !slices.Contains(rec.Header().Values("Vary"), "Access-Control-Request-Headers") {
			t.Fatalf("Vary = %q, want Access-Control-Request-Headers", rec.Header().Values("Vary"))
		}
	})

	t.Run("OPTIONS preflight with blank Access-Control-Request-Headers uses default", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		req.Header.Set("Access-Control-Request-Headers", "   ")
		rec := httptest.NewRecorder()
		corsHandler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
		if got, want := rec.Header().Get("Access-Control-Allow-Headers"), "Accept, Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization"; got != want {
			t.Fatalf("Allow-Headers = %q, want %q", got, want)
		}
		if slices.Contains(rec.Header().Values("Vary"), "Access-Control-Request-Headers") {
			t.Fatalf("Vary = %q, did not expect Access-Control-Request-Headers", rec.Header().Values("Vary"))
		}
	})

	// Never credentialed: reflecting the Origin together with
	// Access-Control-Allow-Credentials would let any website drive
	// cookie-bearing requests through the docs proxy.
	t.Run("request with Origin stays wildcard without Credentials", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api", nil)
		req.Header.Set("Origin", "https://example.com")
		rec := httptest.NewRecorder()
		corsHandler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("Allow-Origin = %q, want *", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Allow-Credentials = %q, want unset", got)
		}
	})

	t.Run("request without Origin sets wildcard without Credentials", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api", nil)
		rec := httptest.NewRecorder()
		corsHandler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("Allow-Origin = %q, want *", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("Allow-Credentials = %q, want empty", got)
		}
	})
}

// TestEngineModeServesDocs pins the httpx-mounted mode: index, API reverse
// proxy, and the relaxed CORS wrapper must behave like the standalone
// http.Server mode.
func TestEngineModeServesDocs(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("backend:" + r.URL.Path))
	}))
	defer backend.Close()

	engine := stdx.New()
	web, err := NewWebServerWithEngine(Config{
		Targets: []Target{{Address: backend.URL, Spec: &swag.Spec{InfoInstanceName: "EngineV1"}}},
	}, engine)
	if err != nil {
		t.Fatalf("NewWebServerWithEngine: %v", err)
	}
	if web.Identifier() != "docs" {
		t.Fatalf("Identifier = %q", web.Identifier())
	}

	tr, ok := httpx.AsTestRequester(engine)
	if !ok {
		t.Fatal("the engine does not support in-process dispatch")
	}
	do := func(method, target string, origin string) *http.Response {
		t.Helper()
		req := httptest.NewRequest(method, "http://example.com"+target, nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := tr.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		return resp
	}

	// Index page at "/" through the catch-all mount.
	resp := do(http.MethodGet, "/", "")
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / = %d, body=%q", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html" {
		t.Fatalf("GET / Content-Type = %q", ct)
	}
	if !strings.Contains(string(body), "EngineV1") {
		t.Fatalf("index does not list target: %q", body)
	}

	// API reverse proxy strips the instance prefix.
	resp = do(http.MethodGet, "/enginev1/api/users", "")
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "backend:/users" {
		t.Fatalf("proxy = %d %q, want 200 backend:/users", resp.StatusCode, body)
	}

	// CORS preflight is handled by the docs wrapper.
	resp = do(http.MethodOptions, "/enginev1/api/users", "http://localhost:3000")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS preflight = %d, want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Allow-Origin = %q, want *", got)
	}
}

func TestNewWebServerWithEngineNilEnginePanics(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic for nil engine")
		}
	}()
	_, _ = NewWebServerWithEngine(Config{}, nil)
}

func TestRegisterTargetAndProxying(t *testing.T) {
	t.Parallel()

	var receivedHost, receivedPath string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHost = r.Host
		receivedPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("backend payload"))
	}))
	defer backend.Close()

	spec := &swag.Spec{
		InfoInstanceName: "TargetV1",
	}

	mux := http.NewServeMux()
	if err := registerTarget(mux, spec, backend.URL); err != nil {
		t.Fatalf("registerTarget error: %v", err)
	}

	// Test proxy path routing
	req := httptest.NewRequest(http.MethodGet, "/targetv1/api/users", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "backend payload" {
		t.Fatalf("body = %q, want backend payload", rec.Body.String())
	}
	if receivedPath != "/users" {
		t.Fatalf("received path = %q, want /users", receivedPath)
	}

	backendURL, _ := url.Parse(backend.URL)
	if receivedHost != backendURL.Host {
		t.Fatalf("received host = %q, want %q", receivedHost, backendURL.Host)
	}
}

// fakeSwagger is a swag.Swagger whose document the test controls. The library's
// *swag.Spec reads its document from an unexported field, so a document that
// can be served at all has to come from a type of our own.
type fakeSwagger string

func (f fakeSwagger) ReadDoc() string { return string(f) }

// TestSwaggerDocJSONRewritesWithoutMutatingSpec pins both halves of the docs
// proxy contract. The document the UI fetches has to point at the local proxy
// prefix, otherwise "Try it out" calls the target's real host and base path.
// The caller's *swag.Spec must come back unchanged: it is normally the same
// pointer the generated docs package registered in the process-wide swag
// registry, and the API service serves its own /swagger/doc.json from it.
func TestSwaggerDocJSONRewritesWithoutMutatingSpec(t *testing.T) {
	const instance = "DocJSONTargetV1"
	if swag.GetSwagger(instance) == nil {
		swag.Register(instance, fakeSwagger(`{"swagger":"2.0","host":"api.internal","basePath":"/real/base","schemes":["https"],"info":{"title":"t"}}`))
	}

	spec := &swag.Spec{InfoInstanceName: instance, Description: "described", Version: "v1"}
	web := NewWebServer(Config{Targets: []Target{{Address: "https://api.example.com", Spec: spec}}})
	handler, err := web.newHandler()
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/docjsontargetv1/doc/swagger/doc.json", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("doc.json status = %d, want 200", rec.Code)
	}

	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("doc.json is not JSON: %v", err)
	}
	if _, ok := doc["schemes"]; ok {
		t.Fatalf("schemes = %v, want it removed so the UI uses the page's own scheme", doc["schemes"])
	}
	if got := doc["basePath"]; got != "/docjsontargetv1/api" {
		t.Fatalf("basePath = %v, want /docjsontargetv1/api", got)
	}
	if got := doc["host"]; got != "" {
		t.Fatalf("host = %v, want empty", got)
	}

	if spec.BasePath != "" || spec.Host != "" || spec.Description != "described" {
		t.Fatalf("caller spec was mutated: %+v", spec)
	}
}

// TestSwaggerUIsOfSeveralTargetsStayIndependent pins that opening one target's
// Swagger UI does not break another's. Every instance used to share the
// process-global asset handler and take its URL prefix from whichever instance
// was requested first, so the first UI lost its stylesheet and redirected to
// the second one. Requests here carry no RequestURI, as on adapters that build
// them with http.NewRequestWithContext.
func TestSwaggerUIsOfSeveralTargetsStayIndependent(t *testing.T) {
	for _, name := range []string{"UIAlphaV1", "UIBetaV1"} {
		if swag.GetSwagger(name) == nil {
			swag.Register(name, fakeSwagger(`{"swagger":"2.0","info":{"title":"t"}}`))
		}
	}
	web := NewWebServer(Config{Targets: []Target{
		{Address: "http://127.0.0.1:1", Spec: &swag.Spec{InfoInstanceName: "UIAlphaV1"}},
		{Address: "http://127.0.0.1:2", Spec: &swag.Spec{InfoInstanceName: "UIBetaV1"}},
	}})
	handler, err := web.newHandler()
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}
	get := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.RequestURI = ""
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	for _, round := range []string{"first pass", "after the other UI was opened"} {
		for _, name := range []string{"uialphav1", "uibetav1"} {
			base := "/" + name + "/doc/swagger"
			if rec := get(base + "/index.html"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "swagger-ui") {
				t.Fatalf("%s: %s index = %d", round, name, rec.Code)
			}
			if rec := get(base + "/swagger-ui.css"); rec.Code != http.StatusOK {
				t.Fatalf("%s: %s stylesheet = %d, want 200", round, name, rec.Code)
			}
			for _, entry := range []string{base, base + "/"} {
				rec := get(entry)
				if rec.Code != http.StatusFound || rec.Header().Get("Location") != base+"/index.html" {
					t.Fatalf("%s: GET %s = %d %q, want a redirect to its own index", round, entry, rec.Code, rec.Header().Get("Location"))
				}
			}
		}
	}
}

// TestProxyDropsUpstreamCORSHeaders pins that the wrapper's CORS headers are
// the only ones a client sees. An upstream with its own CORS middleware used
// to add a second Access-Control-Allow-Origin, which browsers reject.
func TestProxyDropsUpstreamCORSHeaders(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", r.Header.Get("Origin"))
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()
	mux := http.NewServeMux()
	if err := registerTarget(mux, &swag.Spec{InfoInstanceName: "CORSDupV1"}, backend.URL); err != nil {
		t.Fatalf("registerTarget: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/corsdupv1/api/users", nil)
	req.Header.Set("Origin", "http://localhost:3000")
	rec := httptest.NewRecorder()
	withCORS(mux).ServeHTTP(rec, req)

	if got := rec.Header().Values("Access-Control-Allow-Origin"); len(got) != 1 || got[0] != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want exactly [*]", got)
	}
	if got := rec.Header().Values("Access-Control-Allow-Credentials"); len(got) != 0 {
		t.Fatalf("Access-Control-Allow-Credentials = %q, want none", got)
	}
	if rec.Body.String() != "ok" {
		t.Fatalf("body = %q", rec.Body.String())
	}
}

func TestProxyPreservesEscapedPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		target     string
		wantURI    string
		wantPath   string
		wantRawSet bool
	}{
		{"encoded slash", "/escproxyv1/api/files/a%2Fb", "/files/a%2Fb", "/files/a/b", true},
		{"plain", "/escproxyv1/api/files/ab", "/files/ab", "/files/ab", false},
		{"bare prefix", "/escproxyv1/api", "/", "/", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var gotURI, gotPath, gotRaw string
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotURI = r.RequestURI
				gotPath = r.URL.Path
				gotRaw = r.URL.RawPath
			}))
			defer backend.Close()

			mux := http.NewServeMux()
			if err := registerTarget(mux, &swag.Spec{InfoInstanceName: "EscProxyV1"}, backend.URL); err != nil {
				t.Fatalf("registerTarget error: %v", err)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.target, nil))

			if gotURI != tt.wantURI {
				t.Fatalf("RequestURI = %q, want %q", gotURI, tt.wantURI)
			}
			if gotPath != tt.wantPath {
				t.Fatalf("Path = %q, want %q", gotPath, tt.wantPath)
			}
			if (gotRaw != "") != tt.wantRawSet {
				t.Fatalf("RawPath = %q, set = %v, want set = %v", gotRaw, gotRaw != "", tt.wantRawSet)
			}
		})
	}
}

func TestSwaggerDocJSONKeepsLargeIntegers(t *testing.T) {
	const instance = "DocBigIntTargetV1"
	if swag.GetSwagger(instance) == nil {
		swag.Register(instance, fakeSwagger(`{"swagger":"2.0","info":{"title":"t"},"definitions":{"X":{"type":"integer","example":1234567890123456789,"maximum":9223372036854775807}}}`))
	}

	web := NewWebServer(Config{Targets: []Target{{Address: "https://api.example.com", Spec: &swag.Spec{InfoInstanceName: instance}}}})
	handler, err := web.newHandler()
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docbiginttargetv1/doc/swagger/doc.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("doc.json status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"1234567890123456789", "9223372036854775807"} {
		if !strings.Contains(body, want) {
			t.Fatalf("doc.json lost %s: %s", want, body)
		}
	}
}

func TestNewHandlerRejectsInvalidInstanceNames(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"", "a/b", "/lead", "trail/"} {
		web := NewWebServer(Config{Targets: []Target{{
			Address: "https://api.example.com",
			Spec:    &swag.Spec{InfoInstanceName: name},
		}}})
		if _, err := web.newHandler(); err == nil {
			t.Errorf("newHandler(%q) = nil, want error", name)
		}
	}
}

func TestIndexAndDocHandlersMethodRestrictions(t *testing.T) {
	t.Parallel()

	const instance = "MethodDocsTargetV1"
	if swag.GetSwagger(instance) == nil {
		swag.Register(instance, fakeSwagger(`{"swagger":"2.0","info":{"title":"t"}}`))
	}
	web := NewWebServer(Config{Targets: []Target{{
		Address: "https://api.example.com",
		Spec:    &swag.Spec{InfoInstanceName: instance},
	}}})
	handler, err := web.newHandler()
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}

	t.Run("index POST returns 405 with Allow", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("status=%d Allow=%q", rec.Code, rec.Header().Get("Allow"))
		}
	})

	t.Run("doc.json HEAD returns 200 empty body and POST returns 405", func(t *testing.T) {
		headRec := httptest.NewRecorder()
		handler.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/methoddocstargetv1/doc/swagger/doc.json", nil))
		if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
			t.Fatalf("HEAD status=%d bodyLen=%d", headRec.Code, headRec.Body.Len())
		}
		if ct := headRec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("HEAD Content-Type = %q", ct)
		}

		postRec := httptest.NewRecorder()
		handler.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/methoddocstargetv1/doc/swagger/doc.json", nil))
		if postRec.Code != http.StatusMethodNotAllowed || postRec.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("POST status=%d Allow=%q", postRec.Code, postRec.Header().Get("Allow"))
		}
	})
}

func TestProxyHandlerClonesInboundRequest(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.URL.Path))
	}))
	defer backend.Close()

	mux := http.NewServeMux()
	if err := registerTarget(mux, &swag.Spec{InfoInstanceName: "CloneV1"}, backend.URL); err != nil {
		t.Fatalf("registerTarget: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://public.example.com/clonev1/api/items", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "/items" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if req.URL.Path != "/clonev1/api/items" || req.Host != "public.example.com" {
		t.Fatalf("inbound request was mutated: path=%q host=%q", req.URL.Path, req.Host)
	}
}

func TestWebStartTwiceReturnsError(t *testing.T) {
	web := NewWebServer(Config{Address: "127.0.0.1:0"})
	errCh := make(chan error, 1)
	go func() { errCh <- web.Start(t.Context()) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		web.mu.Lock()
		srv := web.server
		web.mu.Unlock()
		if srv != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server never initialized")
		}
		time.Sleep(time.Millisecond)
	}
	defer func() {
		_ = web.Stop(context.Background())
		if err := <-errCh; err != nil && err != http.ErrServerClosed {
			t.Errorf("first Start returned unexpected error: %v", err)
		}
	}()
	if err := web.Start(t.Context()); err == nil {
		t.Fatal("second Start succeeded, want error")
	}
}

func TestDocsRejectsInvalidInstanceNamesAndClonesTargets(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "v1/", "v1/.."} {
		w := NewWebServer(Config{Targets: []Target{{
			Address: "http://127.0.0.1:8080",
			Spec:    &swag.Spec{InfoInstanceName: bad},
		}}})
		if _, err := w.newHandler(); err == nil {
			t.Fatalf("newHandler accepted invalid instance name %q", bad)
		}
	}

	targets := []Target{{
		Address: "http://127.0.0.1:8080",
		Spec:    &swag.Spec{InfoInstanceName: "svc1"},
	}}
	w := NewWebServer(Config{Targets: targets})
	targets[0].Address = "http://127.0.0.1:8082"
	if w.config.Targets[0].Address != "http://127.0.0.1:8080" {
		t.Fatalf("Targets slice was not cloned by NewWebServer: %+v", w.config.Targets)
	}

	targets2 := []Target{{
		Address: "http://127.0.0.1:8080",
		Spec:    &swag.Spec{InfoInstanceName: "svc2"},
	}}
	w2, err := NewWebServerWithEngine(Config{Targets: targets2}, stdx.New())
	if err != nil {
		t.Fatalf("NewWebServerWithEngine: %v", err)
	}
	targets2[0].Address = "http://127.0.0.1:8081"
	if w2.config.Targets[0].Address != "http://127.0.0.1:8080" {
		t.Fatalf("Targets slice was not cloned by NewWebServerWithEngine: %+v", w2.config.Targets)
	}
}
