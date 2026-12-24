// Package task defines [Task], the lifecycle every server, worker and one-shot
// job shares, and [Group], which runs several of them as one.
//
// Programs normally do not drive a Group themselves: they pass tasks to
// boot.NewApplication or boot.NewStagedApplication and let boot.Run call Start
// and Stop. This package is what they implement tasks against.
//
// # Lifecycle
//
// A runner calls Start once and Stop once, and always calls Stop for a task
// whose Start it called, also when Start has failed or returned on its own.
//
//	runner                task
//	  │
//	  ├── Start(ctx) ───▶ runs; may block until shutdown
//	  │                     │
//	  │   (shutdown is requested, a task fails, or Start returns)
//	  │                     │
//	  ├── Stop(ctx) ────▶ drains; Start's ctx is still live
//	  │◀─────────────── returns, or Stop's ctx ends
//	  │
//	  ├── cancel Start's ctx
//	  │
//	  └── wait for Start to return
//
// Stop comes before the cancellation so that work in flight can finish. A task
// that only watches Start's ctx therefore needs no Stop of its own, while a Stop
// that waits for Start to return must first make it return.
//
// # Group
//
// Tasks of one stage start and stop together. Stages start in order, each once
// every Start of the previous one has returned, and stop in reverse:
//
//	Start:  stage 0 ──▶ stage 1 ──▶ last stage (servers block here)
//	                                     │
//	        Start returns: a task failed, ctx ended, or all have returned
//	                                     │
//	Stop:   stage 0 ◀── stage 1 ◀── last stage
//
//	        for each stage: Stop its tasks ─▶ cancel their Start ctx
//	                        ─▶ wait for their Starts ─▶ previous stage
//
// Group.Start only starts and reports; Group.Stop is the only teardown. A Start
// that returned, with or without an error, may leave other tasks running until
// Stop is called.
//
// The ctx of Stop bounds the teardown. Tasks that did not stop in time are named
// in the error and abandoned if they are still running shortly after, and earlier
// stages still get a short time of their own, so Stop returns even if a task
// never does.
//
// # Usage
//
//	import (
//		"github.com/go-sphere/sphere/core/boot"
//		"github.com/go-sphere/sphere/core/task"
//	)
//
//	migrate := task.NewFunc("migrate", func(ctx context.Context) error {
//		return runMigrations(ctx)
//	}, nil)
//	err := boot.Run(conf, func(*Config) (*boot.Application, error) {
//		return boot.NewStagedApplication(
//			[]task.Task{migrate},
//			[]task.Task{httpServer, consumer},
//		), nil
//	})
package task
