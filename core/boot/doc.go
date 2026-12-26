// Package boot runs tasks as a process: OS signals, lifecycle hooks, and a
// shutdown deadline.
//
// Entry points: [Run] drives an [Application] built by [NewApplication],
// [NewStagedApplication], or [NewApplicationFromGroup]; [Option] values such
// as [WithShutdownTimeout], [WithLoggerBackend], and [AddAfterStop] customize
// it. [DefaultConfigParser] and [InitTimezone] are optional main helpers.
//
// # Usage
//
//	import (
//		"context"
//		"os"
//
//		"github.com/go-sphere/sphere/core/boot"
//	)
//
//	func main() {
//		conf := &Config{}
//		err := boot.Run(conf, func(c *Config) (*boot.Application, error) {
//			httpSrv := newHTTPTask(c) // any task.Task
//			return boot.NewApplication(httpSrv), nil
//		}, boot.AddAfterStop(func(ctx context.Context) error {
//			return db.Close() // clients that are not Tasks close after Stop
//		}))
//		if err != nil {
//			os.Exit(1)
//		}
//	}
//
// Importing this package has no side effects. The process timezone is the
// host's unless main calls InitTimezone, e.g. InitTimezone(DefaultTimezone).
//
// # Lifecycle
//
//	builder ─▶ before-start hooks ─▶ tasks Start
//	                                     │
//	        wait for the first of: a signal, the end of RunContext's ctx,
//	        a task that failed, every Start returned
//	                                     │
//	           before-stop hooks         ▼   (up to the shutdown timeout)
//	                  │
//	                  ▼
//	           tasks Stop, last stage first  (up to the shutdown timeout)
//	                  │
//	                  ▼
//	           after-stop hooks ─▶ flush the logger ─▶ Run returns
//
// Whatever ends the wait, the same steps follow, so before-stop hooks run and
// the shutdown timeout applies also when a task has failed. The package comment
// of core/task shows how each task is started and stopped.
//
// Before-start hooks run in order until one fails. If one does, or RunContext's ctx
// ends before the tasks start, only the after-stop hooks run. If the builder fails, no hook runs.
//
// # One-shot job
//
//	err := boot.Run(conf, func(c *Conf) (*boot.Application, error) {
//	    return boot.NewApplication(migrateTask), nil
//	})
//
// The job's Start returns, Run stops it (cleanup) and exits. A signal during the
// job also stops it: the job's context is cancelled.
//
// # HTTP server and infra
//
//	err := boot.Run(conf, func(c *Conf) (*boot.Application, error) {
//	    return boot.NewApplication(httpTask, consumerTask), nil
//	}, boot.WithLoggerBackend(backend))
//
// Run waits for SIGTERM, SIGQUIT, or SIGINT (the WithShutdownSignals
// default), then stops the tasks; a second signal gets the operating system's
// default action, so it can kill a hung shutdown. Concurrent stop of HTTP and a
// consumer is fine while sql.DB stays open. Close injector-owned clients after the
// tasks have stopped: either AddAfterStop, or:
//
//	app, cleanup, err := Initialize(conf) // Silk injector
//	if err != nil { ... }
//	defer cleanup()
//	err = boot.Run(conf, func(*Conf) (*boot.Application, error) {
//	    return app, nil
//	})
//
// Use NewStagedApplication when one task's Stop tears down something another
// task still uses while draining (last stage stops first).
//
// # Timeouts
//
// WithShutdownTimeout (default 10s) applies once to the before-stop hooks and
// once to stopping the tasks. Tasks still running after that are reported and
// abandoned, so Run returns after at most about twice the timeout plus five
// seconds, provided the hooks honour their context.
//
// WithShutdownSignals() with no arguments disables boot's signal handling
// rather than subscribing to every signal.
package boot
