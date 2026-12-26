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

const (
	// defaultShutdownTimeout is used twice, for the before-stop hooks and for
	// Stop, and must leave room for the after-stop hooks within the 30 seconds
	// Kubernetes grants a pod by default.
	defaultShutdownTimeout = 10 * time.Second

	// minAfterStopTimeout is what the after-stop hooks get at least, however much
	// of the shutdown budget Stop has used.
	minAfterStopTimeout = 2 * time.Second

	// hookGrace is how long a hook may take to return once its ctx has ended
	// before it is logged.
	hookGrace = 500 * time.Millisecond
)

// Hook is a lifecycle callback. The first before-start hook that fails ends its
// phase. Before-stop and after-stop hooks all run even if an earlier one failed;
// Run joins the errors.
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
		shutdownTimeout: defaultShutdownTimeout,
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

// WithShutdownTimeout bounds a graceful shutdown, whether a signal, the end of
// RunContext's context, or a failed task started it. The default is 10 seconds.
//
// The before-stop hooks get this long, and then Stop gets this long again, so a
// slow hook does not take time from the tasks. Tasks that did not stop in time are
// named in Run's error and, if still running, abandoned. Earlier stages and the
// after-stop hooks still get about two seconds each. The whole shutdown can so
// take twice this duration plus about five seconds; keep that below the time the
// platform waits before it kills the process (30 seconds in Kubernetes).
//
// The bound is passed on as a context. Hooks must honour theirs, because Run
// waits for them and only logs a warning; tasks that ignore it are abandoned. A
// non-positive duration means no limit.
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
// the tasks start. A nil hook is ignored. Hooks run in registration order until one
// fails: Run then skips the remaining ones, Start and Stop, runs the after-stop
// hooks, and returns the error. After-stop hooks must so cope with a before-start
// hook that never ran.
func AddBeforeStart(f Hook) Option {
	return func(o *options) {
		if f != nil {
			o.beforeStart = append(o.beforeStart, f)
		}
	}
}

// AddBeforeStop appends a hook that runs after a shutdown is requested and before
// any task is stopped, also when a failed task is what requested it. A nil hook
// is ignored. Hooks run in registration order; a failure does not skip later
// hooks.
func AddBeforeStop(f Hook) Option {
	return func(o *options) {
		if f != nil {
			o.beforeStop = append(o.beforeStop, f)
		}
	}
}

// AddAfterStop appends a hook that runs after the tasks have stopped, or after a
// before-start hook failed and they never started. A nil hook is ignored. Use it
// to close injector-owned clients (sql.DB, Redis) that are not themselves Tasks.
// Hooks run in registration order; a failure does not skip later hooks. They
// share what Stop has left of the shutdown timeout, and at least two seconds.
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

// runHooks runs every hook, also after one has failed, and joins the errors.
func runHooks(ctx context.Context, hooks []Hook, hookType string) error {
	var errs []error
	for i, f := range hooks {
		if f == nil {
			continue
		}
		if err := runHook(ctx, f, hookType, i); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// runHook runs the i-th hook of a phase. A panic becomes an error. A hook that
// outlives its deadline is logged while it runs, because Run waits for it.
func runHook(ctx context.Context, f Hook, hookType string, i int) (err error) {
	if deadline, ok := ctx.Deadline(); ok {
		overrun := time.AfterFunc(time.Until(deadline)+hookGrace, func() {
			log.Warnf("Hook %s[%d] is still running after its deadline; Run waits until it returns", hookType, i)
		})
		defer overrun.Stop()
	}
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
		if err != nil {
			log.Errorf("Hook %s[%d] failed: %v", hookType, i, err)
			err = fmt.Errorf("%s hook[%d]: %w", hookType, i, err)
		}
	}()
	return f(ctx)
}
