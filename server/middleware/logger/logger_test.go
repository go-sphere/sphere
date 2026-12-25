package logger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/httpxmock"
	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/server/httpz"
)

// The request accessRequest stands for, stated once so the attr assertions do
// not read their expectations back off the context under test.
const (
	accessMethod    = http.MethodGet
	accessPath      = "/users"
	accessQuery     = "q=alice"
	accessIP        = "203.0.113.10"
	accessUserAgent = "logger-test/1.0"
)

type entry struct {
	level log.Level
	msg   string
	attrs []log.Attr
}

// recordingLogger is a log.BaseLogger that records Info/Error (and the other
// levels so the interface is satisfied).
type recordingLogger struct {
	entries []entry
}

func (r *recordingLogger) Debug(msg string, attrs ...log.Attr) {
	r.entries = append(r.entries, entry{level: log.LevelDebug, msg: msg, attrs: slices.Clone(attrs)})
}

func (r *recordingLogger) Info(msg string, attrs ...log.Attr) {
	r.entries = append(r.entries, entry{level: log.LevelInfo, msg: msg, attrs: slices.Clone(attrs)})
}

func (r *recordingLogger) Warn(msg string, attrs ...log.Attr) {
	r.entries = append(r.entries, entry{level: log.LevelWarn, msg: msg, attrs: slices.Clone(attrs)})
}

func (r *recordingLogger) Error(msg string, attrs ...log.Attr) {
	r.entries = append(r.entries, entry{level: log.LevelError, msg: msg, attrs: slices.Clone(attrs)})
}

var _ log.BaseLogger = (*recordingLogger)(nil)

func requireAttr(t *testing.T, attrs []log.Attr, key string) slog.Value {
	t.Helper()
	for _, a := range attrs {
		if a.Key == key {
			return a.Value
		}
	}
	t.Fatalf("missing attr %q", key)
	return slog.Value{}
}

func hasAttr(attrs []log.Attr, key string) bool {
	return slices.ContainsFunc(attrs, func(a log.Attr) bool {
		return a.Key == key
	})
}

func accessRequest(ctx context.Context) *httpxmock.Context {
	return httpxmock.NewRequest(accessMethod, accessPath+"?"+accessQuery, nil,
		httpxmock.WithHeader("User-Agent", accessUserAgent),
		httpxmock.WithClientIP(accessIP),
		httpxmock.WithContext(ctx),
	)
}

func assertAccessAttrs(t *testing.T, attrs []log.Attr, status int) {
	t.Helper()
	if got := requireAttr(t, attrs, "method").String(); got != accessMethod {
		t.Errorf("method = %q, want %q", got, accessMethod)
	}
	if got := requireAttr(t, attrs, "path").String(); got != accessPath {
		t.Errorf("path = %q, want %q", got, accessPath)
	}
	if got := requireAttr(t, attrs, "query").String(); got != accessQuery {
		t.Errorf("query = %q, want %q", got, accessQuery)
	}
	if got := requireAttr(t, attrs, "ip").String(); got != accessIP {
		t.Errorf("ip = %q, want %q", got, accessIP)
	}
	if got := requireAttr(t, attrs, "user-agent").String(); got != accessUserAgent {
		t.Errorf("user-agent = %q, want %q", got, accessUserAgent)
	}
	statusVal := requireAttr(t, attrs, "status")
	if statusVal.Kind() != slog.KindInt64 {
		t.Errorf("status kind = %v, want Int64", statusVal.Kind())
	}
	if got := statusVal.Int64(); got != int64(status) {
		t.Errorf("status = %d, want %d", got, status)
	}
	latency := requireAttr(t, attrs, "latency")
	if latency.Kind() != slog.KindDuration {
		t.Errorf("latency kind = %v, want Duration", latency.Kind())
	}
	if d := latency.Duration(); d < 0 {
		t.Errorf("latency = %v, want non-negative", d)
	}
}

// TestLogSuccess pins that a successful chain produces exactly one Info
// access entry with the request fields the middleware is documented to log.
func TestLogSuccess(t *testing.T) {
	t.Parallel()

	rec := &recordingLogger{}
	ctx := accessRequest(t.Context())
	next := func(c httpx.Context) error {
		c.Status(http.StatusOK)
		return nil
	}

	if err := httpxmock.Run(ctx, next, Log(rec)); err != nil {
		t.Fatalf("Log: %v", err)
	}
	if len(rec.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(rec.entries))
	}
	got := rec.entries[0]
	if got.level != log.LevelInfo {
		t.Errorf("level = %v, want LevelInfo", got.level)
	}
	assertAccessAttrs(t, got.attrs, http.StatusOK)
	if hasAttr(got.attrs, "error") {
		t.Error("success path must not include an error attr")
	}
}

// TestLogCarriesHandledError pins that the cause of a request an httpz wrapper
// failed is recorded. The wrapper renders the error and returns nil, so the
// chain looks successful; the entry is Error because the status is 500, and
// without the error attr the cause appeared in no log at all.
func TestLogCarriesHandledError(t *testing.T) {
	t.Parallel()

	rec := &recordingLogger{}
	ctx := accessRequest(t.Context())
	cause := errors.New("pq: connection refused")
	next := httpz.WithJson(func(httpx.Context) (int, error) { return 0, cause })

	if err := httpxmock.Run(ctx, next, Log(rec)); err != nil {
		t.Fatalf("Log: %v", err)
	}
	if len(rec.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(rec.entries))
	}
	got := rec.entries[0]
	if got.level != log.LevelError {
		t.Errorf("level = %v, want LevelError for a 500", got.level)
	}
	assertAccessAttrs(t, got.attrs, http.StatusInternalServerError)
	if errVal := requireAttr(t, got.attrs, "error").Any(); errVal != cause {
		t.Errorf("error attr = %#v, want the handler's error", errVal)
	}
}

// TestLogLevelFollowsStatus pins that the entry's level is decided by the
// status the client receives, not by whether the chain returned an error: a
// 4xx is Info however it came about, a 5xx is Error, and an error stays the
// error attr in both.
func TestLogLevelFollowsStatus(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		next      httpx.Handler
		wantLevel log.Level
		wantErr   bool
	}{
		"404 returned by the chain": {
			next:      func(httpx.Context) error { return httpx.NewNotFoundError("gone") },
			wantLevel: log.LevelInfo,
			wantErr:   true,
		},
		"401 rendered by a wrapper": {
			next: httpz.WithJson(func(httpx.Context) (int, error) {
				return 0, httpx.UnauthorizedError(errors.New("no token"))
			}),
			wantLevel: log.LevelInfo,
			wantErr:   true,
		},
		"500 returned by the chain": {
			next:      func(httpx.Context) error { return errors.New("boom") },
			wantLevel: log.LevelError,
			wantErr:   true,
		},
		"200": {
			next:      func(c httpx.Context) error { c.Status(http.StatusOK); return nil },
			wantLevel: log.LevelInfo,
		},
	} {
		rec := &recordingLogger{}
		_ = httpxmock.Run(accessRequest(t.Context()), tc.next, Log(rec))
		if len(rec.entries) != 1 {
			t.Fatalf("%s: entries = %d, want 1", name, len(rec.entries))
		}
		got := rec.entries[0]
		if got.level != tc.wantLevel {
			t.Errorf("%s: level = %v, want %v", name, got.level, tc.wantLevel)
		}
		if hasAttr(got.attrs, "error") != tc.wantErr {
			t.Errorf("%s: error attr present = %v, want %v", name, hasAttr(got.attrs, "error"), tc.wantErr)
		}
	}
}

// TestLogChainError pins that an error returned by the rest of the chain that
// resolves to a 5xx is logged with Error with the same request fields plus the
// chain error, and that the error is still returned to the caller. The handler only sets
// Status(400) without writing a response, so the engine renders the error
// later with httpz.ErrorStatus (500 for an unclassified error); that is the
// status the client sees and therefore the one logged.
func TestLogChainError(t *testing.T) {
	t.Parallel()

	chainErr := errors.New("handler failed")
	rec := &recordingLogger{}
	ctx := accessRequest(t.Context())
	next := func(c httpx.Context) error {
		c.Status(http.StatusBadRequest)
		return chainErr
	}

	err := httpxmock.Run(ctx, next, Log(rec))
	if !errors.Is(err, chainErr) {
		t.Fatalf("Log() error = %v, want %v", err, chainErr)
	}
	if len(rec.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(rec.entries))
	}
	got := rec.entries[0]
	if got.level != log.LevelError {
		t.Errorf("level = %v, want LevelError", got.level)
	}
	assertAccessAttrs(t, got.attrs, http.StatusInternalServerError)
	errVal := requireAttr(t, got.attrs, "error").Any()
	gotErr, ok := errVal.(error)
	if !ok {
		t.Fatalf("error attr type = %T, want error", errVal)
	}
	if !errors.Is(gotErr, chainErr) {
		t.Errorf("error attr = %v, want %v", gotErr, chainErr)
	}
}

// TestLogStatusWithError pins the logged status when the chain returns an
// error: a committed response keeps its recorded status because the error is
// never rendered over it, while an uncommitted one is rendered later with
// httpz.ErrorStatus regardless of a Status the handler set.
func TestLogStatusWithError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		next httpx.Handler
		want int
	}{
		{
			name: "committed 200 then error",
			next: func(c httpx.Context) error {
				_ = c.Text(http.StatusOK, "done")
				return errors.New("late failure")
			},
			want: http.StatusOK,
		},
		{
			name: "uncommitted status then error",
			next: func(c httpx.Context) error {
				c.Status(http.StatusNotFound)
				return httpx.NewWithStatus(http.StatusConflict, "conflict")
			},
			want: httpz.ErrorStatus(httpx.NewWithStatus(http.StatusConflict, "conflict")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := &recordingLogger{}
			if err := httpxmock.Run(accessRequest(t.Context()), tt.next, Log(rec)); err == nil {
				t.Fatal("Log() error = nil, want the chain error")
			}
			if len(rec.entries) != 1 {
				t.Fatalf("entries = %d, want 1", len(rec.entries))
			}
			if got := requireAttr(t, rec.entries[0].attrs, "status").Int64(); got != int64(tt.want) {
				t.Fatalf("logged status = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestRecoveryLogPanic pins that a panic from the rest of the chain is
// recovered, logged with Error with the panic value, and finished as HTTP 500.
func TestRecoveryLogPanic(t *testing.T) {
	t.Parallel()

	const panicValue = "boom from handler"
	rec := &recordingLogger{}
	ctx := accessRequest(t.Context())
	next := func(httpx.Context) error {
		panic(panicValue)
	}

	if err := httpxmock.Run(ctx, next, RecoveryLog(rec, false)); err != nil {
		t.Fatalf("RecoveryLog returned %v, want nil after recover", err)
	}
	if ctx.StatusCode() != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", ctx.StatusCode())
	}
	if len(rec.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(rec.entries))
	}
	got := rec.entries[0]
	if got.level != log.LevelError {
		t.Errorf("level = %v, want LevelError", got.level)
	}
	if got := requireAttr(t, got.attrs, "error").Any(); got != panicValue {
		t.Errorf("error attr = %#v, want %#v", got, panicValue)
	}
}

// TestRecoveryLogStackOption pins that a stack attr is present only when the
// stack option is enabled.
func TestRecoveryLogStackOption(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		stack bool
	}{
		{name: "stack on", stack: true},
		{name: "stack off", stack: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := &recordingLogger{}
			ctx := accessRequest(t.Context())
			next := func(httpx.Context) error {
				panic("stack-option")
			}

			if err := httpxmock.Run(ctx, next, RecoveryLog(rec, tt.stack)); err != nil {
				t.Fatalf("RecoveryLog: %v", err)
			}
			if len(rec.entries) != 1 {
				t.Fatalf("entries = %d, want 1", len(rec.entries))
			}
			got := rec.entries[0]
			if got.level != log.LevelError {
				t.Errorf("level = %v, want LevelError", got.level)
			}
			if requireAttr(t, got.attrs, "error").Any() != "stack-option" {
				t.Errorf("error attr = %#v, want %#v", requireAttr(t, got.attrs, "error").Any(), "stack-option")
			}
			present := hasAttr(got.attrs, "stack")
			if present != tt.stack {
				t.Fatalf("stack attr present = %v, want %v", present, tt.stack)
			}
			if tt.stack {
				stack := requireAttr(t, got.attrs, "stack").String()
				if !strings.Contains(stack, "goroutine") {
					t.Errorf("stack attr %q does not look like a stack trace", stack)
				}
			}
		})
	}
}

// TestRecoveryLogRepanicsErrAbortHandler pins that RecoveryLog, like
// httpz.WithRecover, lets http.ErrAbortHandler propagate so net/http can drop
// the connection, and does not log it or write a 500.
func TestRecoveryLogRepanicsErrAbortHandler(t *testing.T) {
	t.Parallel()

	rec := &recordingLogger{}
	ctx := accessRequest(t.Context())
	next := func(httpx.Context) error {
		panic(http.ErrAbortHandler)
	}

	defer func() {
		if got := recover(); got != http.ErrAbortHandler {
			t.Fatalf("recovered %v, want http.ErrAbortHandler", got)
		}
		if len(rec.entries) != 0 {
			t.Fatalf("entries = %d, want 0 for an aborted handler", len(rec.entries))
		}
		if ctx.StatusCode() == http.StatusInternalServerError {
			t.Fatal("an aborted handler must not be finished as 500")
		}
	}()
	_ = httpxmock.Run(ctx, next, RecoveryLog(rec, false))
	t.Fatal("RecoveryLog swallowed http.ErrAbortHandler")
}

// TestLogUsesInstalledErrorParser pins that the logged status for a chain
// error that wrote no status comes from the parser installed with
// httpz.SetDefaultErrorParser, i.e. the status the client is sent. Not
// parallel: it swaps the process-wide parser.
func TestLogUsesInstalledErrorParser(t *testing.T) {
	t.Cleanup(func() { httpz.SetDefaultErrorParser(httpz.ParseError) })
	httpz.SetDefaultErrorParser(func(error) (int32, int32, string) {
		return 0, http.StatusTeapot, "teapot"
	})

	rec := &recordingLogger{}
	ctx := accessRequest(t.Context())
	chainErr := errors.New("unclassified")
	next := func(httpx.Context) error { return chainErr }

	if err := httpxmock.Run(ctx, next, Log(rec)); !errors.Is(err, chainErr) {
		t.Fatalf("Log() error = %v, want %v", err, chainErr)
	}
	if len(rec.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(rec.entries))
	}
	if got := requireAttr(t, rec.entries[0].attrs, "status").Int64(); got != http.StatusTeapot {
		t.Fatalf("logged status = %d, want %d from the installed parser", got, http.StatusTeapot)
	}
}

// TestLogUsesErrorPolicy pins that the logged status follows the policy an
// inner httpz.WithErrorPolicy installed for the request.
func TestLogUsesErrorPolicy(t *testing.T) {
	rec := &recordingLogger{}
	next := func(httpx.Context) error { return errors.New("unclassified") }
	policy := httpz.WithErrorPolicy(httpz.ErrorPolicy{Parser: func(error) (int32, int32, string) {
		return 0, http.StatusTeapot, "teapot"
	}})

	_ = httpxmock.Run(accessRequest(t.Context()), next, Log(rec), policy)
	if len(rec.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(rec.entries))
	}
	if got := requireAttr(t, rec.entries[0].attrs, "status").Int64(); got != http.StatusTeapot {
		t.Fatalf("logged status = %d, want %d from the policy", got, http.StatusTeapot)
	}
}

// recoveryEntries runs the same panicking chain through both recover entry
// points so their shared behaviour is pinned in one place.
var recoveryEntries = map[string]func(rec *recordingLogger, next httpx.Handler) httpx.Handler{
	"RecoveryLog": func(rec *recordingLogger, next httpx.Handler) httpx.Handler {
		return RecoveryLog(rec, false)(next)
	},
	"RecoveryLogErr": func(rec *recordingLogger, next httpx.Handler) httpx.Handler {
		return RecoveryLogErr(rec, false)(next)
	},
	"WithRecover": func(_ *recordingLogger, next httpx.Handler) httpx.Handler {
		return httpz.WithRecover("panic", next)
	},
}

// TestRecoveryEntriesAgree pins that every recover entry point turns a panic
// into a 500, re-panics http.ErrAbortHandler, and leaves a committed response
// untouched.
func TestRecoveryEntriesAgree(t *testing.T) {
	for name, build := range recoveryEntries {
		t.Run(name+"/500", func(t *testing.T) {
			ctx := accessRequest(t.Context())
			h := build(&recordingLogger{}, func(httpx.Context) error { panic("boom") })
			_ = h(ctx)
			if ctx.StatusCode() != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500", ctx.StatusCode())
			}
			var body httpz.ErrorResponse
			if err := json.Unmarshal([]byte(ctx.BodyString()), &body); err != nil {
				t.Fatalf("unmarshal 500 error body %q: %v", ctx.BodyString(), err)
			}
			if body.Success || body.Message != "internal server error" {
				t.Fatalf("unexpected 500 body = %+v", body)
			}
		})
		t.Run(name+"/abort", func(t *testing.T) {
			h := build(&recordingLogger{}, func(httpx.Context) error { panic(http.ErrAbortHandler) })
			defer func() {
				if got := recover(); got != http.ErrAbortHandler {
					t.Fatalf("recovered %v, want http.ErrAbortHandler", got)
				}
			}()
			_ = h(accessRequest(t.Context()))
			t.Fatal("http.ErrAbortHandler was swallowed")
		})
		t.Run(name+"/committed", func(t *testing.T) {
			ctx := accessRequest(t.Context())
			h := build(&recordingLogger{}, func(c httpx.Context) error {
				_ = c.Text(http.StatusOK, "partial")
				panic("late")
			})
			_ = h(ctx)
			if ctx.StatusCode() != http.StatusOK || ctx.BodyString() != "partial" || len(ctx.Writes()) != 1 {
				t.Fatalf("committed response was rewritten: status=%d body=%q writes=%d",
					ctx.StatusCode(), ctx.BodyString(), len(ctx.Writes()))
			}
		})
	}
}

// TestRecoveryLogErr pins the opt-in error form: the panic is returned as a
// *PanicError (unwrapping a panicked error) while RecoveryLog still returns nil.
func TestRecoveryLogErr(t *testing.T) {
	t.Parallel()

	cause := errors.New("cause")
	next := func(httpx.Context) error { panic(cause) }

	ctx := accessRequest(t.Context())
	err := httpxmock.Run(ctx, next, RecoveryLogErr(&recordingLogger{}, false))
	var pe *PanicError
	if !errors.As(err, &pe) || !errors.Is(err, cause) {
		t.Fatalf("err = %v, want *PanicError wrapping cause", err)
	}
	if ctx.StatusCode() != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", ctx.StatusCode())
	}
	if err := httpxmock.Run(accessRequest(t.Context()), next, RecoveryLog(&recordingLogger{}, false)); err != nil {
		t.Fatalf("RecoveryLog err = %v, want nil", err)
	}
}

// TestRecoveryLogCommittedStillLogs pins that a panic after the response was
// committed is logged even though no 500 is written.
func TestRecoveryLogCommittedStillLogs(t *testing.T) {
	t.Parallel()

	rec := &recordingLogger{}
	ctx := accessRequest(t.Context())
	next := func(c httpx.Context) error {
		_ = c.Text(http.StatusOK, "partial")
		panic("late")
	}
	if err := httpxmock.Run(ctx, next, RecoveryLog(rec, false)); err != nil {
		t.Fatalf("RecoveryLog: %v", err)
	}
	if len(rec.entries) != 1 || rec.entries[0].level != log.LevelError {
		t.Fatalf("entries = %+v, want one Error entry", rec.entries)
	}
	if ctx.StatusCode() != http.StatusOK || len(ctx.Writes()) != 1 {
		t.Fatalf("committed response was rewritten: status=%d writes=%d", ctx.StatusCode(), len(ctx.Writes()))
	}
}

type ctxEntry struct {
	level log.Level
	ctx   context.Context
	attrs []log.Attr
}

// ctxRecordingLogger additionally implements log.ContextLogger; the plain
// methods record into the embedded logger so a test can tell which path ran.
type ctxRecordingLogger struct {
	recordingLogger
	ctxEntries []ctxEntry
}

func (r *ctxRecordingLogger) DebugContext(ctx context.Context, _ string, attrs ...log.Attr) {
	r.ctxEntries = append(r.ctxEntries, ctxEntry{log.LevelDebug, ctx, slices.Clone(attrs)})
}

func (r *ctxRecordingLogger) InfoContext(ctx context.Context, _ string, attrs ...log.Attr) {
	r.ctxEntries = append(r.ctxEntries, ctxEntry{log.LevelInfo, ctx, slices.Clone(attrs)})
}

func (r *ctxRecordingLogger) WarnContext(ctx context.Context, _ string, attrs ...log.Attr) {
	r.ctxEntries = append(r.ctxEntries, ctxEntry{log.LevelWarn, ctx, slices.Clone(attrs)})
}

func (r *ctxRecordingLogger) ErrorContext(ctx context.Context, _ string, attrs ...log.Attr) {
	r.ctxEntries = append(r.ctxEntries, ctxEntry{log.LevelError, ctx, slices.Clone(attrs)})
}

type reqKey struct{}

// TestLogUsesContextLogger pins that a logger implementing log.ContextLogger
// receives the request context and the plain methods are not used.
func TestLogUsesContextLogger(t *testing.T) {
	t.Parallel()

	rec := &ctxRecordingLogger{}
	ctx := accessRequest(context.WithValue(t.Context(), reqKey{}, "v"))
	next := func(c httpx.Context) error { c.Status(http.StatusOK); return nil }
	if err := httpxmock.Run(ctx, next, Log(rec)); err != nil {
		t.Fatal(err)
	}
	if len(rec.entries) != 0 || len(rec.ctxEntries) != 1 {
		t.Fatalf("plain=%d ctx=%d, want 0/1", len(rec.entries), len(rec.ctxEntries))
	}
	got := rec.ctxEntries[0]
	if got.level != log.LevelInfo || got.ctx.Value(reqKey{}) != "v" {
		t.Errorf("level=%v ctx value=%v", got.level, got.ctx.Value(reqKey{}))
	}
	assertAccessAttrs(t, got.attrs, http.StatusOK)

	// Error path and recovery path.
	rec = &ctxRecordingLogger{}
	ctx = accessRequest(context.WithValue(t.Context(), reqKey{}, "v"))
	_ = httpxmock.Run(ctx, func(httpx.Context) error { return errors.New("x") }, Log(rec))
	ctx = accessRequest(context.WithValue(t.Context(), reqKey{}, "v"))
	_ = httpxmock.Run(ctx, func(httpx.Context) error { panic("boom") }, RecoveryLog(rec, false))
	if len(rec.entries) != 0 || len(rec.ctxEntries) != 2 {
		t.Fatalf("plain=%d ctx=%d, want 0/2", len(rec.entries), len(rec.ctxEntries))
	}
	for _, e := range rec.ctxEntries {
		if e.level != log.LevelError || e.ctx.Value(reqKey{}) != "v" {
			t.Errorf("entry level=%v ctx value=%v", e.level, e.ctx.Value(reqKey{}))
		}
	}
}

// TestLogRouteAttr pins the route attr: the matched pattern, or the fixed
// UnmatchedRoute value so unknown paths cannot inflate cardinality.
func TestLogRouteAttr(t *testing.T) {
	t.Parallel()

	rec := &recordingLogger{}
	ctx := httpxmock.NewRequest(http.MethodGet, "/users/42", nil,
		httpxmock.WithContext(t.Context()), httpxmock.WithFullPath("/users/:id"))
	if err := httpxmock.Run(ctx, func(httpx.Context) error { return nil }, Log(rec)); err != nil {
		t.Fatal(err)
	}
	if got := requireAttr(t, rec.entries[0].attrs, "route").String(); got != "/users/:id" {
		t.Errorf("route = %q", got)
	}

	rec = &recordingLogger{}
	ctx = httpxmock.NewRequest(http.MethodGet, "/nope/123", nil, httpxmock.WithContext(t.Context()))
	if err := httpxmock.Run(ctx, func(httpx.Context) error { return nil }, Log(rec)); err != nil {
		t.Fatal(err)
	}
	if got := requireAttr(t, rec.entries[0].attrs, "route").String(); got != UnmatchedRoute {
		t.Errorf("route = %q, want %q", got, UnmatchedRoute)
	}
}

func TestNilBaseLoggerFallback(t *testing.T) {
	t.Parallel()

	ctx := accessRequest(t.Context())
	if err := httpxmock.Run(ctx, func(c httpx.Context) error {
		c.Status(http.StatusOK)
		return nil
	}, Log(nil)); err != nil {
		t.Fatalf("Log(nil) success path: %v", err)
	}

	errBoom := errors.New("boom")
	if err := httpxmock.Run(accessRequest(t.Context()), func(httpx.Context) error {
		return errBoom
	}, Log(nil)); !errors.Is(err, errBoom) {
		t.Fatalf("Log(nil) error path = %v, want %v", err, errBoom)
	}

	recCtx := accessRequest(t.Context())
	if err := httpxmock.Run(recCtx, func(httpx.Context) error {
		panic("kaboom")
	}, RecoveryLog(nil, true)); err != nil {
		t.Fatalf("RecoveryLog(nil) = %v", err)
	}
	if recCtx.StatusCode() != http.StatusInternalServerError {
		t.Fatalf("RecoveryLog(nil) status = %d, want 500", recCtx.StatusCode())
	}

	err := httpxmock.Run(accessRequest(t.Context()), func(httpx.Context) error {
		panic("kaboom")
	}, RecoveryLogErr(nil, false))
	var pe *PanicError
	if !errors.As(err, &pe) {
		t.Fatalf("RecoveryLogErr(nil) = %v, want *PanicError", err)
	}
}

// queryOf runs one request through New(opts...) and returns the query attr of
// its access entry, and whether the entry has one.
func queryOf(t *testing.T, target string, opts ...Option) (string, bool) {
	t.Helper()
	rec := &recordingLogger{}
	ctx := httpxmock.NewRequest(http.MethodGet, target, nil)
	next := func(c httpx.Context) error {
		c.Status(http.StatusOK)
		return nil
	}
	if err := httpxmock.Run(ctx, next, New(rec, opts...)); err != nil {
		t.Fatalf("New: %v", err)
	}
	if len(rec.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(rec.entries))
	}
	if !hasAttr(rec.entries[0].attrs, "query") {
		return "", false
	}
	return requireAttr(t, rec.entries[0].attrs, "query").String(), true
}

// TestNewQueryOptions pins what reaches the query attr: everything by default,
// nothing with WithoutQuery, and with WithQueryKeys only the named parameters,
// so a secret or an undecodable pair in the query string is never logged.
func TestNewQueryOptions(t *testing.T) {
	t.Parallel()

	const target = "/search?token=s3cret&page=2&q=a+b&bad=%zz"

	if got, ok := queryOf(t, target); !ok || got != "token=s3cret&page=2&q=a+b&bad=%zz" {
		t.Errorf("default query = %q, %v; want the raw query", got, ok)
	}
	if got, ok := queryOf(t, target, WithoutQuery()); ok {
		t.Errorf("WithoutQuery: query attr = %q, want none", got)
	}
	if got, ok := queryOf(t, target, WithQueryKeys("q", "page")); !ok || got != "page=2&q=a+b" {
		t.Errorf("WithQueryKeys(q, page) = %q, %v; want page=2&q=a+b", got, ok)
	}
	if got, ok := queryOf(t, target, WithQueryKeys("bad")); !ok || got != "" {
		t.Errorf("WithQueryKeys(bad) = %q, %v; want an empty query for the undecodable pair", got, ok)
	}
	if got, ok := queryOf(t, target, WithQueryKeys()); !ok || got != "" {
		t.Errorf("WithQueryKeys() = %q, %v; want an empty query", got, ok)
	}
	if got, ok := queryOf(t, target, WithQueryKeys("q"), nil); !ok || got != "q=a+b" {
		t.Errorf("nil option: query = %q, %v; want q=a+b", got, ok)
	}
}

// The path is client controlled and decoded, and a console encoder writes the
// message as it is, so a line break in it would forge an entry.
func TestLogEscapesControlCharactersInMessage(t *testing.T) {
	t.Parallel()

	for target, want := range map[string]string{
		"/a%0a2026%09error%1b[31m":   "/a" + "\\n2026" + "\\terror" + "\\x1b[31m",
		"/files/%E6%8A%A5%20%22x%5C": "/files/报 \"x\\",
	} {
		rec := &recordingLogger{}
		ctx := httpxmock.NewRequest(http.MethodGet, target, nil)
		if err := httpxmock.Run(ctx, func(httpx.Context) error { return nil }, Log(rec)); err != nil {
			t.Fatal(err)
		}
		if got := rec.entries[0].msg; got != want {
			t.Errorf("%s: message = %q, want %q", target, got, want)
		}
		if got := requireAttr(t, rec.entries[0].attrs, "path").String(); got != ctx.Path() {
			t.Errorf("%s: path attr = %q, want the path as received %q", target, got, ctx.Path())
		}
	}
}

// Only the client's own cancellation is not a server failure: a context the
// service cancelled itself, and a deadline, stay at Error.
func TestLogLevelOfCanceledRequest(t *testing.T) {
	t.Parallel()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithTimeout(t.Context(), 0)
	defer cancelExpired()
	render := func(c httpx.Context) error {
		httpz.AbortWithJsonError(c, fmt.Errorf("query: %w", context.Canceled))
		return nil
	}

	for _, tc := range []struct {
		name string
		ctx  context.Context
		next httpx.Handler
		want log.Level
	}{
		{"client left, error returned", canceled, func(c httpx.Context) error { return c.Context().Err() }, log.LevelInfo},
		{"client left, error rendered by a wrapper", canceled, render, log.LevelInfo},
		{"client left, unrelated failure", canceled, func(httpx.Context) error { return errors.New("boom") }, log.LevelError},
		{"canceled inside the service", t.Context(), render, log.LevelError},
		{"canceled context set by an inner layer", t.Context(), func(c httpx.Context) error {
			c.SetContext(canceled)
			return context.Canceled
		}, log.LevelError},
		{"deadline", expired, func(c httpx.Context) error { return c.Context().Err() }, log.LevelError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingLogger{}
			_ = httpxmock.Run(accessRequest(tc.ctx), tc.next, Log(rec))
			got := rec.entries[0]
			if got.level != tc.want {
				t.Errorf("level = %v, want %v", got.level, tc.want)
			}
			if !hasAttr(got.attrs, "error") {
				t.Error("missing error attr")
			}
		})
	}
}
