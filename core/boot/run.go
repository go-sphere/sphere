package boot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/go-sphere/sphere/core/safe"
	"github.com/go-sphere/sphere/log"
)

// run drives app: before-start hooks, Start, wait for a reason to shut down,
// before-stop hooks, Stop, after-stop hooks. Every reason, a failed task
// included, takes the same way out.
func run(ctx context.Context, app *Application, options *options) error {
	if ctx.Err() != nil {
		return skipStart(options)
	}
	// A hook that fails because ctx ended (a readiness probe given ctx returns
	// ctx.Err()) is a cancellation, not a failed start.
	if err := runHooks(ctx, options.beforeStart, "beforeStart"); err != nil && (ctx.Err() == nil || !onlyCancellation(err, ctx.Err())) {
		return release(options, fmt.Errorf("before start hooks failed: %w", err))
	}
	if ctx.Err() != nil {
		return skipStart(options)
	}

	var quit chan os.Signal
	if len(options.signals) > 0 {
		quit = make(chan os.Signal, 1)
		signal.Notify(quit, options.signals...)
		defer signal.Stop(quit)
	}

	// The end of ctx is a shutdown request, handled below like a signal, so it
	// must not make Start return on its own.
	started := make(chan error, 1)
	go func() { started <- app.Start(context.WithoutCancel(ctx)) }()

	var (
		startErr    error
		startJoined bool
		signalled   bool
	)
	select {
	case sig := <-quit:
		// Hand later signals back to the OS default so a second one can
		// terminate a shutdown that hangs.
		signal.Stop(quit)
		signalled = true
		log.Infof("Shutting down: received signal %v", sig)
	case startErr = <-started:
		startJoined = true
		if startErr != nil {
			log.Info("Shutting down: a task failed")
		} else {
			log.Info("Shutting down: all tasks completed")
		}
	case <-ctx.Done():
		log.Info("Shutting down: context cancelled")
	}
	if quit != nil && !signalled {
		// The shutdown was not started by a signal, so quit is still subscribed
		// and would swallow every later one. Absorb a first signal as a repeat
		// request and hand the next to the runtime's default action, as in the
		// signal-initiated case, so a hung shutdown can still be terminated.
		runDone := make(chan struct{})
		defer close(runDone)
		go func() {
			select {
			case <-quit:
				signal.Stop(quit)
			case <-runDone:
			}
		}()
	}

	// Before-stop hooks get their own shutdown window, so a hanging hook
	// cannot stall shutdown indefinitely or eat into Stop's budget.
	hookCtx, hookCancel := newShutdownContext(options.shutdownTimeout)
	defer hookCancel()
	hookErr := runHooks(hookCtx, options.beforeStop, "beforeStop")

	stopCtx, stopCancel := newShutdownContext(options.shutdownTimeout)
	defer stopCancel()
	stopErr := app.Stop(stopCtx)
	if !startJoined {
		// Stop has returned, so Start returns too, whatever the tasks do.
		startErr = <-started
	}

	return finish(stopCtx, options,
		wrapErr("task start", startErr),
		wrapErr("before stop hooks", hookErr),
		wrapErr("task stop", stopErr),
	)
}

// skipStart ends a run whose context ended before Start was called.
func skipStart(options *options) error {
	log.Info("Context cancelled before start; skipping start")
	return release(options, nil)
}

// release ends a run whose tasks were never started. The builder has already
// acquired its resources, so the after-stop hooks still run.
func release(options *options, err error) error {
	ctx, cancel := newShutdownContext(options.shutdownTimeout)
	defer cancel()
	return finish(ctx, options, err)
}

// finish runs the after-stop hooks and flushes the logger. The hooks get what is
// left of ctx, or a short fresh context when that is next to nothing.
func finish(ctx context.Context, options *options, errs ...error) error {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < minAfterStopTimeout {
		fresh, cancel := context.WithTimeout(context.Background(), minAfterStopTimeout)
		defer cancel()
		ctx = fresh
	}
	errs = append(errs, wrapErr("after stop hooks", runHooks(ctx, options.afterStop, "afterStop")))
	syncLoggerBackend(options.loggerBackend)
	return errors.Join(errs...)
}

func wrapErr(phase string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", phase, err)
}

// onlyCancellation reports whether every hook failure in err is ctxErr, so that
// a hook that merely noticed the context end does not turn a cancellation into
// a failed start, and a real failure from another hook is never hidden by one.
func onlyCancellation(err, ctxErr error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			if !errors.Is(e, ctxErr) {
				return false
			}
		}
		return true
	}
	return errors.Is(err, ctxErr)
}

// Run configures build-time facilities such as logging, builds an Application
// from conf, and drives its lifecycle: before-start hooks, Start, wait for a
// shutdown signal or task exit, before-stop hooks, Stop, after-stop hooks.
// When a before-start hook fails, Start and Stop are skipped but the after-stop
// hooks still run. A builder that returns a nil Application without an error
// is reported as a build failure.
//
// Run uses context.Background(); use [RunContext] to also stop on a context.
// It stops on SIGTERM, SIGQUIT, or SIGINT (override with WithShutdownSignals)
// or when Start returns. Passing no signals to WithShutdownSignals disables boot's signal
// handling rather than subscribing to every signal. Once the first shutdown
// signal arrives, Run stops handling signals, so a second one gets the
// operating system's default action (for SIGINT and SIGTERM, terminating the
// process) even while shutdown is still in progress.
//
// A task that fails shuts the application down in the same way: the hooks run
// and WithShutdownTimeout applies. Run returns nil after a clean shutdown,
// whatever requested it, and otherwise the errors of the hooks and of the tasks'
// Start and Stop, including those that occur during the shutdown.
//
// Run returns even if a task never does: WithShutdownTimeout says when.
func Run[T any](conf *T, builder func(*T) (*Application, error), options ...Option) error {
	return RunContext(context.Background(), conf, builder, options...)
}

// RunContext is [Run] with a parent context whose cancellation requests a
// shutdown, for tests and for programs that embed the application.
//
// Cancelling ctx is handled like a shutdown signal: before-stop hooks, Stop
// bounded by WithShutdownTimeout, after-stop hooks, and nil for a clean
// shutdown. Because a signal did not start that shutdown, the first signal that
// arrives during it is absorbed as a repeated request and the next one gets the
// operating system's default action, which ends a shutdown that hangs.
// The tasks' Start context is not cancelled by ctx; it is cancelled after the
// task's Stop returns, so in-flight work drains under the shutdown budget rather
// than being cut off. Signal handling stays active alongside ctx; pass
// WithShutdownSignals() with no signals to stop on ctx alone.
//
// A ctx that is already done when RunContext is called returns nil without
// calling builder. One that ends after the build but before Start, including
// while the before-start hooks run, skips Start and Stop and runs the
// after-stop hooks. The before-start hooks receive ctx; builder takes no
// context and is not interrupted. A nil ctx is treated as context.Background().
func RunContext[T any](ctx context.Context, conf *T, builder func(*T) (*Application, error), options ...Option) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}
	opts := newOptions(options...)
	initLoggerBackend(opts.loggerBackend)
	app, err := callBuilder(conf, builder)
	if err != nil {
		buildErr := fmt.Errorf("failed to build application: %w", err)
		return handleBuildFailure(opts, buildErr)
	}
	if app == nil {
		buildErr := fmt.Errorf("failed to build application: %w", errors.New("builder returned a nil application"))
		return handleBuildFailure(opts, buildErr)
	}
	return run(ctx, app, opts)
}

func callBuilder[T any](conf *T, builder func(*T) (*Application, error)) (app *Application, err error) {
	if builder == nil {
		return nil, errors.New("builder is nil")
	}
	defer func() {
		if r := recover(); r != nil {
			safe.LogRecovered("builder", r)
			if recErr, ok := r.(error); ok {
				err = fmt.Errorf("builder panic: %w", recErr)
			} else {
				err = fmt.Errorf("builder panic: %v", r)
			}
			app = nil
		}
	}()
	return builder(conf)
}

// handleBuildFailure flushes the logger the builder may have written to and
// returns the build error. Nothing the builder acquired is released here: a
// build that fails is expected to clean up after itself.
func handleBuildFailure(opts *options, buildErr error) error {
	syncLoggerBackend(opts.loggerBackend)
	return buildErr
}

// newShutdownContext builds the context bounding graceful shutdown. A
// non-positive timeout disables the bound rather than expiring immediately.
func newShutdownContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), timeout)
}
