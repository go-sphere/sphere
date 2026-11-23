package docs

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/sphere/server/httpz"
	swaggerFiles "github.com/swaggo/files"
	httpSwagger "github.com/swaggo/http-swagger"
	"github.com/swaggo/swag"
)

// Target represents a documentation target with its address and Swagger specification.
//
// Address is the base URL of the running API service and must have the form
// http(s)://host[:port], without a path: the proxied path is the spec's
// operations under /<instance>/api, and the spec's own basePath and schemes are
// replaced when its document is served. Spec is required and is only read, never modified; its
// InstanceName (lowercased) becomes the route prefix and must be unique among
// the targets, ignoring case. The UI's doc.json is read from the process-wide
// swag registry under that instance name, which the swag-generated package
// fills in its init function.
type Target struct {
	Address string
	Spec    *swag.Spec
}

// Config contains the configuration for the documentation web service.
// Address is the listen address of the standalone server (for example ":9999");
// NewWebServerWithEngine ignores it. Targets are validated when the handlers
// are built (Start, Register, or NewWebServerWithEngine).
type Config struct {
	Address string
	Targets []Target
}

// Web provides a documentation web server that aggregates multiple Swagger specifications.
// Construct it with NewWebServer or NewWebServerWithEngine. It implements
// core/task.Task with identifier "docs".
type Web struct {
	config  Config
	server  *http.Server
	engine  httpx.Engine
	mu      sync.Mutex
	stopped bool
	started atomic.Bool
}

// indexTarget is the subset of a Target the index page renders. Resolving it up
// front keeps the template from reaching into the caller's *swag.Spec.
type indexTarget struct {
	Name        string
	Description string
	Version     string
	Address     string
}

func (w *Web) newHandler() (http.Handler, error) {
	mux := http.NewServeMux()

	indexes := make([]indexTarget, 0, len(w.config.Targets))
	seen := make(map[string]string, len(w.config.Targets))
	for _, target := range w.config.Targets {
		if target.Spec == nil {
			return nil, fmt.Errorf("docs: target %s has no swagger spec", target.Address)
		}
		name, description := resolveTarget(target.Spec, target.Address)
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || path.Clean(name) != name {
			return nil, fmt.Errorf("docs: target %s has invalid swagger instance name %q", target.Address, name)
		}
		// Route prefixes are the lowercased instance name, so two targets that
		// differ only in case collide as well. http.ServeMux reports a collision
		// by panicking, which would turn a config mistake into a startup crash
		// out of a function that already returns an error.
		key := strings.ToLower(name)
		if previous, duplicate := seen[key]; duplicate {
			return nil, fmt.Errorf("docs: targets %s and %s both use swagger instance name %q; their proxy and UI routes would collide", previous, target.Address, name)
		}
		seen[key] = target.Address
		indexes = append(indexes, indexTarget{
			Name:        name,
			Description: description,
			Version:     target.Spec.Version,
			Address:     target.Address,
		})
	}

	indexRaw, err := createIndex(indexes)
	if err != nil {
		return nil, err
	}
	mux.Handle("/", newIndexHandler(indexRaw))

	for _, target := range w.config.Targets {
		if err := registerTarget(mux, target.Spec, target.Address); err != nil {
			return nil, err
		}
	}

	return withCORS(mux), nil
}

// resolveTarget derives the values the docs server needs from a target: the
// instance name that drives its route prefix, and the description shown for it.
// Both are read-only, so the caller's *swag.Spec is left untouched.
func resolveTarget(spec *swag.Spec, address string) (name, description string) {
	name = spec.InstanceName()
	description = spec.Description
	if description == "" {
		description = fmt.Sprintf(" | proxy for %s", address)
	}
	return name, description
}

// NewWebServer creates a new documentation web server with the given configuration.
// It does not validate conf or listen; Start does both.
func NewWebServer(conf Config) *Web {
	conf.Targets = slices.Clone(conf.Targets)
	return &Web{
		config: conf,
	}
}

// NewWebServerWithEngine serves the documentation on a caller-provided
// httpx.Engine instead of a private http.Server: routes are registered
// immediately via Register, and Start/Stop delegate to the engine, which
// keeps the engine's single-use lifecycle (Start after Stop returns
// httpx.ErrEngineClosed). conf.Address is ignored — the engine owns the
// listener. A nil engine panics: that is a programming error.
func NewWebServerWithEngine(conf Config, engine httpx.Engine) (*Web, error) {
	if engine == nil {
		panic("docs: NewWebServerWithEngine requires a non-nil engine")
	}
	conf.Targets = slices.Clone(conf.Targets)
	w := &Web{
		config: conf,
		engine: engine,
	}
	if err := w.Register(engine.Group("")); err != nil {
		return nil, err
	}
	return w, nil
}

// Register mounts the documentation index, Swagger UI, and API reverse
// proxies (with the same relaxed CORS wrapper as the standalone server) onto
// any httpx.Registrar that supports mounting net/http handlers.
//
// The underlying http.ServeMux dispatches on the full request path, and the
// index page and the document's base path link to root-absolute URLs, so r
// must be a root group: mounting under a prefix is not supported. Only the catch-all
// "/*filepath" is registered — it also matches "/" on every official
// adapter, and registering "/" alongside it makes gin's router panic. The
// catch-all competes with other routes on the same engine (gin panics on
// conflicting wildcards) — prefer a dedicated engine or port for docs.
func (w *Web) Register(r httpx.Registrar) error {
	handler, err := w.newHandler()
	if err != nil {
		return err
	}
	return httpz.MountStdAll(r, "/*filepath", handler)
}

// Identifier returns the service identifier for the documentation web server.
func (w *Web) Identifier() string {
	return "docs"
}

// Start serves the documentation index, Swagger UI, and reverse-proxied APIs.
// In standalone mode a first Start after Stop returns nil without listening, and
// any later Start returns an error; in engine mode (NewWebServerWithEngine) lifecycle is delegated to the engine,
// so a restart returns httpx.ErrEngineClosed instead.
//
// In standalone mode Start validates the targets (returning an error for a nil
// spec, a malformed address, or colliding instance names), then blocks serving
// Config.Address until Stop. ctx is not used; stop the server with Stop.
func (w *Web) Start(ctx context.Context) error {
	if w.engine != nil {
		return w.engine.Start()
	}
	if w.started.Swap(true) {
		return errors.New("docs: server already started")
	}
	handler, err := w.newHandler()
	if err != nil {
		return err
	}

	server := &http.Server{
		Addr:              w.config.Address,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return nil
	}
	w.server = server
	w.mu.Unlock()
	return httpx.Start(server)
}

// Stop gracefully shuts down the documentation web server.
// In standalone mode it waits for in-flight requests until ctx is done and then
// force-closes the server (see httpz.StopServer); Stop before Start makes a
// later Start return nil without listening. In engine mode it delegates to the
// engine's Stop.
func (w *Web) Stop(ctx context.Context) error {
	if w.engine != nil {
		return w.engine.Stop(ctx)
	}
	w.mu.Lock()
	w.stopped = true
	server := w.server
	w.mu.Unlock()
	return httpz.StopServer(ctx, server)
}

func registerTarget(mux *http.ServeMux, spec *swag.Spec, target string) error {
	targetURL, err := url.Parse(target)
	if err != nil {
		return fmt.Errorf("docs: invalid target URL %q: %w", target, err)
	}
	// url.Parse accepts "localhost:8080" (scheme "localhost", empty host) and
	// bare paths; without this check the misconfiguration only surfaces as
	// per-request "unsupported protocol scheme" proxy failures.
	if (targetURL.Scheme != "http" && targetURL.Scheme != "https") || targetURL.Host == "" {
		return fmt.Errorf("docs: invalid target URL %q: must be http(s)://host[:port]", target)
	}

	basePath := "/" + strings.ToLower(spec.InstanceName())

	proxy := httputil.NewSingleHostReverseProxy(targetURL)
	// withCORS answers for the whole docs server. An upstream that sets its own
	// CORS headers would add a second Access-Control-Allow-Origin (and its own
	// credentials flag), which browsers reject, so the wrapper's are the only
	// ones that reach the client.
	proxy.ModifyResponse = func(resp *http.Response) error {
		for key := range resp.Header {
			if strings.HasPrefix(http.CanonicalHeaderKey(key), "Access-Control-") {
				delete(resp.Header, key)
			}
		}
		return nil
	}
	proxyPath := path.Join(basePath, "api")
	proxyHandler := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		out := r.Clone(r.Context())
		out.URL.Path = strings.TrimPrefix(out.URL.Path, proxyPath)
		if out.URL.Path == "" {
			out.URL.Path = "/"
		}
		// RawPath carries the client's original encoding (%2F); keep it
		// trimmed in step with Path so the backend sees the same escapes.
		if raw, ok := strings.CutPrefix(out.URL.RawPath, proxyPath); ok {
			if raw == "" {
				raw = "/"
			}
			out.URL.RawPath = raw
		} else {
			out.URL.RawPath = ""
		}
		out.Host = targetURL.Host
		proxy.ServeHTTP(rw, out)
	})
	mux.Handle(proxyPath, proxyHandler)
	mux.Handle(proxyPath+"/", proxyHandler)

	docPath := path.Join(basePath, "doc", "swagger")
	name, description := resolveTarget(spec, target)
	swaggerHandler := swaggerUIHandler(name, docPath)
	mux.Handle(docPath, swaggerHandler)
	mux.Handle(docPath+"/", swaggerHandler)
	// More specific than the UI subtree above, so it wins for this path only.
	mux.Handle(docPath+"/doc.json", swaggerDocHandler(name, proxyPath, description))

	return nil
}

// swaggerUIMu serializes the Swagger UI index handlers: each one writes the
// prefix of the process-global swaggerFiles.Handler on its first request, which
// is never read here but would be a data race between targets.
var swaggerUIMu sync.Mutex

// swaggerUIHandler serves one target's Swagger UI under docPath. Routing and
// assets are handled here rather than by httpSwagger.Handler alone: that
// handler serves assets through the process-global swaggerFiles.Handler and
// takes its URL prefix from the first request any instance receives, so with
// several targets the first one opened decided the prefix for all of them, and
// the others lost their stylesheet and scripts or redirected to the wrong UI.
// It also indexes a match of the request's RequestURI, which is empty on
// adapters that build requests without one.
func swaggerUIHandler(instanceName, docPath string) http.Handler {
	ui := httpSwagger.Handler(httpSwagger.InstanceName(instanceName))
	assets := swaggerFiles.NewHandler()
	assets.Prefix = docPath + "/"
	index := docPath + "/index.html"
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			rw.Header().Set("Allow", "GET, HEAD")
			http.Error(rw, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		rest, _ := strings.CutPrefix(r.URL.Path, docPath)
		rest = strings.TrimPrefix(rest, "/")
		switch rest {
		case "":
			http.Redirect(rw, r, index, http.StatusFound)
		case "index.html":
			out := r.Clone(r.Context())
			out.Method = http.MethodGet
			out.RequestURI = index
			swaggerUIMu.Lock()
			defer swaggerUIMu.Unlock()
			ui(rw, out)
		default:
			switch path.Ext(rest) {
			case ".css":
				rw.Header().Set("Content-Type", "text/css; charset=utf-8")
			case ".js":
				rw.Header().Set("Content-Type", "application/javascript")
			case ".png":
				rw.Header().Set("Content-Type", "image/png")
			case ".json":
				rw.Header().Set("Content-Type", "application/json; charset=utf-8")
			}
			assets.ServeHTTP(rw, r)
		}
	})
}

// swaggerDocHandler serves the target's Swagger document with the fields that
// only make sense behind this proxy rewritten on the way out: the UI is served
// by the docs server, so "Try it out" has to call back into /<instance>/api
// instead of the target's own host and base path.
//
// Rewriting the response rather than the spec is what keeps the caller's
// *swag.Spec read-only. That spec is usually also the one the generated docs
// package registered in the process-wide swag registry, so editing it would
// change what the API service's own /swagger/doc.json serves — and would race
// with the handler serving that document.
func swaggerDocHandler(instanceName, proxyPath, description string) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			rw.Header().Set("Allow", "GET, HEAD")
			http.Error(rw, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		raw, err := swag.ReadDoc(instanceName)
		if err != nil {
			http.Error(rw, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		var doc map[string]any
		// UseNumber keeps integers beyond 2^53 verbatim on re-encode.
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil {
			http.Error(rw, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		doc["host"] = ""
		doc["basePath"] = proxyPath
		// The UI calls back into this server over whatever scheme the page was
		// loaded with; a scheme list copied from the target (["https"]) would
		// send "Try it out" to https on a plain-http docs server.
		delete(doc, "schemes")
		if info, ok := doc["info"].(map[string]any); ok {
			if current, _ := info["description"].(string); current == "" {
				info["description"] = description
			}
		}
		body, err := json.Marshal(doc)
		if err != nil {
			http.Error(rw, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		rw.Header().Set("Content-Type", "application/json; charset=utf-8")
		rw.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = rw.Write(body)
		}
	})
}

func newIndexHandler(body []byte) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(rw, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			rw.Header().Set("Allow", "GET, HEAD")
			http.Error(rw, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		rw.Header().Set("Content-Type", "text/html")
		rw.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = rw.Write(body)
		}
	})
}

// withCORS wraps the documentation handler with relaxed CORS headers for development/debugging.
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		// For local development and quick debugging of Swagger docs. Allow any
		// origin, but never with credentials: echoing the Origin together with
		// Access-Control-Allow-Credentials would let any website drive
		// cookie-bearing requests through this server to the proxied APIs.
		// Bearer tokens set explicitly by the caller (swagger "Authorize") do
		// not need credentialed CORS.
		rw.Header().Set("Access-Control-Allow-Origin", "*")
		rw.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS, PUT, POST, PATCH, DELETE")
		if reqHeaders := strings.TrimSpace(r.Header.Get("Access-Control-Request-Headers")); reqHeaders != "" {
			rw.Header().Set("Access-Control-Allow-Headers", reqHeaders)
			rw.Header().Add("Vary", "Access-Control-Request-Headers")
		} else {
			rw.Header().Set("Access-Control-Allow-Headers", "Accept, Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization")
		}
		if r.Method == http.MethodOptions {
			rw.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(rw, r)
	})
}

//go:embed index.tmpl
var indexHTML string

var indexTemplate = sync.OnceValue(func() *template.Template {
	return template.Must(template.New("index").Funcs(template.FuncMap{
		"lower": strings.ToLower,
	}).Parse(indexHTML))
})

// createIndex generates an HTML index page listing all available documentation targets.
func createIndex(targets []indexTarget) ([]byte, error) {
	var buf bytes.Buffer
	if err := indexTemplate().Execute(&buf, targets); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
