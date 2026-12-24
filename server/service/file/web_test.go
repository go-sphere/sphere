package file

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/stdx"
	"github.com/go-sphere/sphere/cache"
	"github.com/go-sphere/sphere/core/task"
	"github.com/go-sphere/sphere/core/task/tasktest"
	"github.com/go-sphere/sphere/storage"
)

var _ task.Task = (*Web)(nil)
var _ httpx.Engine = (*stubEngine)(nil)

func TestWebLifecycleContract(t *testing.T) {
	tasktest.AssertLifecycleContract(t, func() task.Task {
		storage, err := NewLocalFileService(LocalFileServiceConfig{
			RootDir:    t.TempDir(),
			PublicBase: "http://127.0.0.1/",
		})
		if err != nil {
			t.Fatalf("NewLocalFileService: %v", err)
		}
		return NewWebServer(newStubEngine(), storage)
	})
}

func TestWebStopReleasesOwnedUploadTokenCache(t *testing.T) {
	t.Parallel()

	adapter, err := NewLocalFileService(LocalFileServiceConfig{
		RootDir:    t.TempDir(),
		PublicBase: "http://127.0.0.1/",
	})
	if err != nil {
		t.Fatalf("NewLocalFileService: %v", err)
	}
	web := NewWebServer(newStubEngine(), adapter)
	ctx := context.Background()

	if _, err := adapter.GenerateUploadAuth(ctx, storage.UploadAuthRequest{FileName: "a.txt"}); err != nil {
		t.Fatalf("GenerateUploadAuth before Stop: %v", err)
	}

	if err := web.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := adapter.GenerateUploadAuth(ctx, storage.UploadAuthRequest{FileName: "b.txt"}); !errors.Is(err, cache.ErrClosed) {
		t.Fatalf("GenerateUploadAuth after Stop = %v, want cache.ErrClosed", err)
	}

	// A task can be stopped repeatedly; the owned cache must not be closed
	// twice or turn the second Stop into an error.
	if err := web.Stop(ctx); err != nil {
		t.Fatalf("second Stop = %v, want nil", err)
	}
}

// TestLocalFileServiceOverHTTP drives the assembled service through its routes:
// a one-time upload, then a public, cacheable download.
func TestLocalFileServiceOverHTTP(t *testing.T) {
	t.Parallel()
	adapter, err := NewLocalFileService(LocalFileServiceConfig{
		RootDir:    t.TempDir(),
		PublicBase: "http://files.test/",
	})
	if err != nil {
		t.Fatalf("NewLocalFileService: %v", err)
	}
	engine := stdx.New(stdx.WithAddr("127.0.0.1:0"))
	web := NewWebServer(engine, adapter)
	started := make(chan error, 1)
	go func() { started <- web.Start(t.Context()) }()
	for !engine.IsRunning() {
		select {
		case err := <-started:
			t.Fatalf("Start: %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	defer func() {
		if err := errors.Join(web.Stop(context.Background()), <-started); err != nil {
			t.Errorf("Stop: %v", err)
		}
	}()

	do := func(method, url, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		engine.(http.Handler).ServeHTTP(rec, httptest.NewRequest(method, url, strings.NewReader(body)))
		return rec
	}
	auth, err := adapter.GenerateUploadAuth(t.Context(), storage.UploadAuthRequest{FileName: "a.txt", Dir: "u/1"})
	if err != nil {
		t.Fatalf("GenerateUploadAuth: %v", err)
	}
	if rec := do(http.MethodPut, auth.Authorization.Value, "payload"); rec.Code != http.StatusOK {
		t.Fatalf("upload = %d %s, want 200", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPut, auth.Authorization.Value, "again"); rec.Code != http.StatusBadRequest {
		t.Errorf("second upload with the same token = %d, want 400", rec.Code)
	}
	rec := do(http.MethodGet, auth.File.URL, "")
	if rec.Code != http.StatusOK || rec.Body.String() != "payload" {
		t.Errorf("download = %d %q, want 200 payload", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "max-age=3600" {
		t.Errorf("Cache-Control = %q, want max-age=3600", got)
	}
}

type failingStopEngine struct {
	*stubEngine
	err error
}

func (e failingStopEngine) Stop(context.Context) error { return e.err }

// TestWebStopReportsEngineError pins that a drain that failed is not hidden by
// the FileServer closing cleanly.
func TestWebStopReportsEngineError(t *testing.T) {
	t.Parallel()
	adapter, err := NewLocalFileService(LocalFileServiceConfig{
		RootDir:    t.TempDir(),
		PublicBase: "http://127.0.0.1/",
	})
	if err != nil {
		t.Fatalf("NewLocalFileService: %v", err)
	}
	web := NewWebServer(failingStopEngine{newStubEngine(), context.DeadlineExceeded}, adapter)
	if err := web.Stop(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Stop = %v, want context.DeadlineExceeded", err)
	}
}

func TestWeb_Identifier(t *testing.T) {
	t.Parallel()
	web := NewWebServer(newStubEngine(), nil)
	if got := web.Identifier(); got != "file" {
		t.Fatalf("web.Identifier() = %q, want file", got)
	}
}

// TestWebStartNilFileServer pins that Start reports a nil FileServer as an
// error instead of panicking on the nil receiver.
func TestWebStartNilFileServer(t *testing.T) {
	t.Parallel()
	engine := newStubEngine()
	web := NewWebServer(engine, nil)
	if err := web.Start(context.Background()); err == nil {
		t.Fatal("Start with a nil FileServer = nil, want an error")
	}
	if n := engine.groups.Load(); n != 0 {
		t.Fatalf("Start with a nil FileServer registered %d route groups, want 0", n)
	}
	if err := web.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after failed Start: %v", err)
	}
}

func TestWebNilEngineGuards(t *testing.T) {
	t.Parallel()

	adapter, err := NewLocalFileService(LocalFileServiceConfig{
		RootDir:    t.TempDir(),
		PublicBase: "http://127.0.0.1/",
	})
	if err != nil {
		t.Fatalf("NewLocalFileService: %v", err)
	}
	web := NewWebServer(nil, adapter)
	if err := web.Start(context.Background()); !errors.Is(err, errNilFileEngine) {
		t.Fatalf("Start with nil engine = %v, want %v", err, errNilFileEngine)
	}
	if err := web.Stop(context.Background()); err != nil {
		t.Fatalf("Stop with nil engine = %v, want nil", err)
	}
	// Owned cache should be closed even when engine was nil.
	if _, err := adapter.GenerateUploadAuth(context.Background(), storage.UploadAuthRequest{FileName: "a.txt"}); !errors.Is(err, cache.ErrClosed) {
		t.Fatalf("GenerateUploadAuth after Stop = %v, want cache.ErrClosed", err)
	}

	bothNil := NewWebServer(nil, nil)
	if err := bothNil.Stop(context.Background()); err != nil {
		t.Fatalf("Stop(nil, nil) = %v, want nil", err)
	}
}

// TestWebStartRegistersRoutesOnce pins that a repeated Start does not
// register the upload and download routes a second time (most routers panic
// on a duplicate route).
func TestWebStartRegistersRoutesOnce(t *testing.T) {
	t.Parallel()
	adapter, err := NewLocalFileService(LocalFileServiceConfig{
		RootDir:    t.TempDir(),
		PublicBase: "http://127.0.0.1/",
	})
	if err != nil {
		t.Fatalf("NewLocalFileService: %v", err)
	}
	engine := newStubEngine()
	web := NewWebServer(engine, adapter)
	// Stop first so each Start returns immediately from the stub engine.
	if err := web.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	for range 2 {
		if err := web.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}
	if n := engine.groups.Load(); n != 2 {
		t.Fatalf("route groups after two Starts = %d, want 2 (uploader + downloader once)", n)
	}
}

// stubEngine is an HTTP-style Engine: Start ignores context and only returns
// after Stop, matching ListenAndServe. Stop is idempotent and safe before Start.
type stubEngine struct {
	stopOnce sync.Once
	stopped  chan struct{}
	groups   atomic.Int32 // Group calls, i.e. route registrations by Start
}

func newStubEngine() *stubEngine {
	return &stubEngine{stopped: make(chan struct{})}
}

func (e *stubEngine) Use(...httpx.Middleware) {}

func (e *stubEngine) Group(string, ...httpx.Middleware) httpx.Router {
	e.groups.Add(1)
	return stubRouter{}
}

func (e *stubEngine) Start() error {
	<-e.stopped
	return nil
}

func (e *stubEngine) Stop(context.Context) error {
	e.stopOnce.Do(func() { close(e.stopped) })
	return nil
}

func (e *stubEngine) IsRunning() bool { return false }

type stubRouter struct{}

func (stubRouter) Use(...httpx.Middleware)                        {}
func (stubRouter) Handle(string, string, httpx.Handler)           {}
func (stubRouter) Any(string, httpx.Handler)                      {}
func (stubRouter) Static(string, string)                          {}
func (stubRouter) StaticFS(string, fs.FS)                         {}
func (stubRouter) BasePath() string                               { return "/" }
func (stubRouter) Group(string, ...httpx.Middleware) httpx.Router { return stubRouter{} }
func (stubRouter) SupportsRouterFeature(httpx.RouterFeature) bool { return true }
func (stubRouter) GET(string, httpx.Handler)                      {}
func (stubRouter) POST(string, httpx.Handler)                     {}
func (stubRouter) PUT(string, httpx.Handler)                      {}
func (stubRouter) DELETE(string, httpx.Handler)                   {}
func (stubRouter) PATCH(string, httpx.Handler)                    {}
func (stubRouter) HEAD(string, httpx.Handler)                     {}
func (stubRouter) OPTIONS(string, httpx.Handler)                  {}
