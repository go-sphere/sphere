package boot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"syscall"
	"time"

	"github.com/go-sphere/sphere/core/safe"
	"github.com/go-sphere/sphere/log"
)

// afterStopFallbackTimeout is used when Stop consumed the whole shutdown
// budget: after-stop hooks are not handed an already-expired context, and
// Start is given the same bound so remaining Group stages can finish.
const afterStopFallbackTimeout = 2 * time.Second

// Hook is a lifecycle callback. All hooks in a phase run even if an earlier
// one failed; Run joins the errors.
type Hook = func(context.Context) error

type options struct {
	shutdownTimeout time.Duration
	loggerBackend   log.Backend
	beforeStart     []Hook
	beforeStop      []Hook
	afterStop       []Hook
	signals         []os.Signal
}

func newOptions(opts ...Option) *options {
	defaults := &options{
		shutdownTimeout: 30 * time.Second,
		signals:         []os.Signal{syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGINT},
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(defaults)
	}
	return defaults
}

// Option configures Run. A nil Option is ignored.
type Option func(*options)

// WithShutdownTimeout bounds the context passed to Task.Stop during graceful
// shutdown. Before-stop hooks receive a separate window of the same length, so
// a hook that honours its context cannot hang shutdown forever, and a slow
// hook cannot consume the budget Task.Stop still needs. It does not kill the
// process or abort goroutines that ignore context: when the deadline expires,
// Stop is asked to return, remaining Group stages get a short join window so
// earlier-stage cleanup can still run, after-stop hooks still run, and Run
// then returns.
//
// A non-positive duration means no limit, matching task.WithCleanupTimeout and
// task.WithManagerCleanupTimeout.
//
// For an Application (a Group), this deadline is also applied to each member
// Stop, capped by the group's WithCleanupTimeout (default 30s as well).
func WithShutdownTimeout(d time.Duration) Option {
	return func(o *options) {
		o.shutdownTimeout = d
	}
}

// WithShutdownSignals replaces the default shutdown signals
// (SIGTERM, SIGQUIT, SIGINT). The first of them starts a graceful shutdown;
// Run then stops handling them, so a repeat gets the operating system's
// default action and can kill a shutdown that hangs. A shutdown that a signal
// did not start (the task returned, or the context given to RunContext ended)
// absorbs the first signal that arrives and gives the next one the default
// action. Passing no signals
// disables boot's signal handling: the exported Run then stops only when the
// task returns. The operating system's default handling of those signals
// still applies (SIGINT typically terminates the process).
//
// An empty list does not subscribe to every signal. signal.Notify with no
// arguments would, including SIGURG used by the Go runtime.
func WithShutdownSignals(sigs ...os.Signal) Option {
	return func(o *options) {
		// A variadic call forwarding the caller's slice would alias it, so a
		// caller that reuses or appends to that slice later would silently change
		// what signal.Notify subscribes to.
		o.signals = slices.Clone(sigs)
	}
}

// AddBeforeStart appends a hook that runs after the builder returns and before
// Task.Start. A nil hook is ignored. Hooks run in registration order; a failure
// does not skip later hooks. If any hook failed, Run skips Start and Stop, runs
// the after-stop hooks, and returns every error joined.
func AddBeforeStart(f Hook) Option {
	return func(o *options) {
		if f != nil {
			o.beforeStart = append(o.beforeStart, f)
		}
	}
}

// AddBeforeStop appends a hook that runs after a shutdown is requested (signal
// or task exit) and before Task.Stop. A nil hook is ignored. Hooks run in
// registration order; a failure does not skip later hooks.
func AddBeforeStop(f Hook) Option {
	return func(o *options) {
		if f != nil {
			o.beforeStop = append(o.beforeStop, f)
		}
	}
}

// AddAfterStop appends a hook that runs after Task.Stop returns, or after a
// before-start hook failed and Start never ran. A nil hook is ignored. Use it
// to close Wire-owned clients (sql.DB, Redis) that are not themselves Tasks.
// Hooks run in registration order; a failure does not skip later hooks. When
// Stop consumes the whole shutdown budget, these hooks receive a short fresh
// context instead of an already-expired one.
func AddAfterStop(f Hook) Option {
	return func(o *options) {
		if f != nil {
			o.afterStop = append(o.afterStop, f)
		}
	}
}

// WithLoggerBackend configures automatic logger initialization with the provided backend.
// It installs the backend as the global logger before the application builder
// runs and syncs it with the after-stop hooks, or after a build failure.
// The caller constructs the backend (for example zapx.NewBackend(conf)), so the
// lifecycle implementation works with any logging driver. When the backend also
// implements log.SlogBackend, its SlogLogger() is installed with slog.SetDefault.
// The global logger stays installed after Run returns.
func WithLoggerBackend(backend log.Backend) Option {
	return func(o *options) {
		if isNilBackend(backend) {
			return
		}
		o.loggerBackend = backend
	}
}

func isNilBackend(backend log.Backend) bool {
	if backend == nil {
		return true
	}
	v := reflect.ValueOf(backend)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	default:
		return false
	}
}

func initLoggerBackend(backend log.Backend) {
	if isNilBackend(backend) {
		return
	}
	log.InitWithBackends(backend)
	if sb, ok := backend.(log.SlogBackend); ok {
		if sl := sb.SlogLogger(); sl != nil {
			slog.SetDefault(sl)
		}
	}
}

func syncLoggerBackend(backend log.Backend) {
	if isNilBackend(backend) {
		return
	}
	_ = log.Sync()
}

func runHooks(ctx context.Context, hooks []Hook, hookType string) error {
	var errs []error
	for i, f := range hooks {
		if f == nil {
			continue
		}
		err := func() (err error) {
			defer func() {
				if rec := recover(); rec != nil {
					safe.LogRecovered(fmt.Sprintf("hook %s[%d]", hookType, i), rec)
					// Preserve error identity like the task-panic path in
					// run.go, so errors.Is/As keep working through Run.
					if recErr, ok := rec.(error); ok {
						err = fmt.Errorf("panic: %w", recErr)
					} else {
						err = fmt.Errorf("panic: %v", rec)
					}
				}
			}()
			return f(ctx)
		}()
		if err != nil {
			log.Errorf("Hook %s[%d] failed: %v", hookType, i, err)
			errs = append(errs, fmt.Errorf("%s hook[%d]: %w", hookType, i, err))
		}
	}
	return errors.Join(errs...)
}
