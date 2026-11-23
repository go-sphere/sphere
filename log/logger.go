package log

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
)

// BaseLogger defines structured logging methods.
type BaseLogger interface {
	Debug(msg string, attrs ...Attr)
	Info(msg string, attrs ...Attr)
	Warn(msg string, attrs ...Attr)
	Error(msg string, attrs ...Attr)
}

// ContextLogger defines context-aware structured logging methods.
type ContextLogger interface {
	DebugContext(ctx context.Context, msg string, attrs ...Attr)
	InfoContext(ctx context.Context, msg string, attrs ...Attr)
	WarnContext(ctx context.Context, msg string, attrs ...Attr)
	ErrorContext(ctx context.Context, msg string, attrs ...Attr)
}

// FormatLogger defines printf-style logging methods.
type FormatLogger interface {
	Debugf(format string, args ...any)
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
	Errorf(format string, args ...any)
}

// Logger combines structured, context-aware, and printf-style logging over
// one [Backend]. Backend returns that backend for bridge adapters. With
// returns a child Logger whose backend is Backend().With(options...); the
// receiver is unchanged. Sync flushes the backend. Loggers built by this
// package are safe for concurrent use when their backend is.
type Logger interface {
	BaseLogger
	ContextLogger
	FormatLogger

	Backend() Backend
	With(options ...Option) Logger
	Sync() error
}

type levelEnabler interface {
	Enabled(Level) bool
}

type coreLogger struct {
	backend Backend
}

func (l *coreLogger) enabled(level Level) bool {
	if le, ok := l.backend.(levelEnabler); ok {
		return le.Enabled(level)
	}
	return true
}

// Backend returns the underlying backend for bridge adapters.
func (l *coreLogger) Backend() Backend {
	return l.backend
}

func (l *coreLogger) Debug(msg string, attrs ...Attr) {
	l.backend.Log(context.Background(), LevelDebug, msg, attrs...)
}

func (l *coreLogger) Info(msg string, attrs ...Attr) {
	l.backend.Log(context.Background(), LevelInfo, msg, attrs...)
}

func (l *coreLogger) Warn(msg string, attrs ...Attr) {
	l.backend.Log(context.Background(), LevelWarn, msg, attrs...)
}

func (l *coreLogger) Error(msg string, attrs ...Attr) {
	l.backend.Log(context.Background(), LevelError, msg, attrs...)
}

func (l *coreLogger) logContext(ctx context.Context, level Level, msg string, attrs []Attr) {
	// Merging the context's attrs allocates, so an entry that will be dropped
	// does not get that far.
	if !l.enabled(level) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	l.backend.Log(ctx, level, msg, withContextAttrs(ctx, attrs)...)
}

func (l *coreLogger) DebugContext(ctx context.Context, msg string, attrs ...Attr) {
	l.logContext(ctx, LevelDebug, msg, attrs)
}

func (l *coreLogger) InfoContext(ctx context.Context, msg string, attrs ...Attr) {
	l.logContext(ctx, LevelInfo, msg, attrs)
}

func (l *coreLogger) WarnContext(ctx context.Context, msg string, attrs ...Attr) {
	l.logContext(ctx, LevelWarn, msg, attrs)
}

func (l *coreLogger) ErrorContext(ctx context.Context, msg string, attrs ...Attr) {
	l.logContext(ctx, LevelError, msg, attrs)
}

func (l *coreLogger) Debugf(format string, args ...any) {
	if !l.enabled(LevelDebug) {
		return
	}
	l.backend.Log(context.Background(), LevelDebug, fmt.Sprintf(format, args...))
}

func (l *coreLogger) Infof(format string, args ...any) {
	if !l.enabled(LevelInfo) {
		return
	}
	l.backend.Log(context.Background(), LevelInfo, fmt.Sprintf(format, args...))
}

func (l *coreLogger) Warnf(format string, args ...any) {
	if !l.enabled(LevelWarn) {
		return
	}
	l.backend.Log(context.Background(), LevelWarn, fmt.Sprintf(format, args...))
}

func (l *coreLogger) Errorf(format string, args ...any) {
	if !l.enabled(LevelError) {
		return
	}
	l.backend.Log(context.Background(), LevelError, fmt.Sprintf(format, args...))
}

func (l *coreLogger) With(options ...Option) Logger {
	return &coreLogger{backend: l.backend.With(options...)}
}

// NewLogger wraps a Backend as a Logger without touching the global logger.
// Use it at the boundary where a caller has a Backend but a consumer wants
// BaseLogger or Logger. backend must be non-nil; logging through a Logger
// built from nil panics.
func NewLogger(backend Backend) Logger {
	return &coreLogger{backend: backend}
}

func (l *coreLogger) Sync() error {
	return l.backend.Sync()
}

var std atomic.Pointer[coreLogger]

func init() {
	std.Store(&coreLogger{backend: &StdioBackend{}})
}

// InitWithBackends initializes global logger with custom backend(s).
//
// Backends are owned by the caller, not by this package: swapping does not close
// the previously installed backend, because InitWithBackends never created it and
// cannot know whether the caller still holds a reference. It also cannot know
// whether another goroutine is mid-Log through the old backend, which a close
// here would race with.
//
// To release resources on a hot swap, close the old backend yourself once no
// goroutine can still be logging through it. Backends holding an OS handle expose
// Close for exactly this — see MultiBackend.Close and zapx.Backend.Close.
//
// Calling it with no usable backend — an empty list, or only nil values — leaves
// the current logger in place and reports the problem on stderr, so a
// misconfigured builder cannot silently disable logging. Pass NewNopBackend()
// to discard logs deliberately.
func InitWithBackends(backends ...Backend) {
	// Counted on the input rather than checked on the result: NewMultiBackend
	// collapses "nothing usable" to the same nopBackend an explicit
	// NewNopBackend() produces, and refusing that would break the documented way
	// to silence logging on purpose.
	usable := 0
	for _, b := range backends {
		if !isNilBackend(b) {
			usable++
		}
	}
	if usable == 0 {
		fmt.Fprintln(os.Stderr, "log: InitWithBackends called with no usable backend; keeping the current one. Pass NewNopBackend() to discard logs deliberately.")
		return
	}
	std.Store(&coreLogger{backend: NewMultiBackend(backends...)})
}

func logger() *coreLogger {
	if l := std.Load(); l != nil {
		return l
	}
	fallback := &coreLogger{backend: &StdioBackend{}}
	std.Store(fallback)
	return fallback
}

// Debug logs at LevelDebug through the global logger.
func Debug(msg string, attrs ...Attr) {
	logger().backend.Log(context.Background(), LevelDebug, msg, attrs...)
}

// DebugContext logs at LevelDebug with ctx (for context-merge backends) and
// appends the attrs attached with [ContextWithAttrs].
func DebugContext(ctx context.Context, msg string, attrs ...Attr) {
	logger().logContext(ctx, LevelDebug, msg, attrs)
}

// Debugf logs at LevelDebug using fmt.Sprintf. It does not take a context.
func Debugf(format string, args ...any) {
	l := logger()
	if !l.enabled(LevelDebug) {
		return
	}
	l.backend.Log(context.Background(), LevelDebug, fmt.Sprintf(format, args...))
}

// Info logs at LevelInfo through the global logger.
func Info(msg string, attrs ...Attr) {
	logger().backend.Log(context.Background(), LevelInfo, msg, attrs...)
}

// InfoContext logs at LevelInfo with ctx (for context-merge backends) and
// appends the attrs attached with [ContextWithAttrs].
func InfoContext(ctx context.Context, msg string, attrs ...Attr) {
	logger().logContext(ctx, LevelInfo, msg, attrs)
}

// Infof logs at LevelInfo using fmt.Sprintf. It does not take a context.
func Infof(format string, args ...any) {
	l := logger()
	if !l.enabled(LevelInfo) {
		return
	}
	l.backend.Log(context.Background(), LevelInfo, fmt.Sprintf(format, args...))
}

// Warn logs at LevelWarn through the global logger.
func Warn(msg string, attrs ...Attr) {
	logger().backend.Log(context.Background(), LevelWarn, msg, attrs...)
}

// WarnContext logs at LevelWarn with ctx (for context-merge backends) and
// appends the attrs attached with [ContextWithAttrs].
func WarnContext(ctx context.Context, msg string, attrs ...Attr) {
	logger().logContext(ctx, LevelWarn, msg, attrs)
}

// Warnf logs at LevelWarn using fmt.Sprintf. It does not take a context.
func Warnf(format string, args ...any) {
	l := logger()
	if !l.enabled(LevelWarn) {
		return
	}
	l.backend.Log(context.Background(), LevelWarn, fmt.Sprintf(format, args...))
}

// Error logs at LevelError through the global logger.
func Error(msg string, attrs ...Attr) {
	logger().backend.Log(context.Background(), LevelError, msg, attrs...)
}

// ErrorContext logs at LevelError with ctx (for context-merge backends) and
// appends the attrs attached with [ContextWithAttrs].
func ErrorContext(ctx context.Context, msg string, attrs ...Attr) {
	logger().logContext(ctx, LevelError, msg, attrs)
}

// Errorf logs at LevelError using fmt.Sprintf. It does not take a context.
func Errorf(format string, args ...any) {
	l := logger()
	if !l.enabled(LevelError) {
		return
	}
	l.backend.Log(context.Background(), LevelError, fmt.Sprintf(format, args...))
}

// With returns a Logger derived from the backend installed at call time.
// A later InitWithBackends does not affect the returned Logger.
func With(options ...Option) Logger {
	return logger().With(options...)
}

// Sync flushes the global backend and returns its error.
func Sync() error {
	return logger().Sync()
}
