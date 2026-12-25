package task_test

import (
	"context"
	"fmt"
	"time"

	"github.com/go-sphere/sphere/core/task"
	"github.com/go-sphere/sphere/log"
)

// Stages start in order and stop in reverse. boot.Run makes these two calls for
// an application built with boot.NewStagedApplication.
func ExampleNewStagedGroup() {
	step := func(name string) task.Task {
		return task.NewFunc(name, func(context.Context) error {
			fmt.Println("start", name)
			return nil
		}, func(context.Context) error {
			fmt.Println("stop", name)
			return nil
		})
	}
	g := task.NewStagedGroup(
		[]task.Task{step("database")},
		[]task.Task{step("server")},
	)

	ctx := context.Background()
	startErr := g.Start(ctx)
	stopErr := g.Stop(ctx) // always, also when Start failed
	fmt.Println(startErr, stopErr)
	// Prints: start database, start server, stop server, stop database.
}

// A worker that watches ctx needs no stop callback: the runner cancels ctx.
func ExampleNewFunc() {
	jobs := make(chan string)
	worker := task.NewFunc("worker", func(ctx context.Context) error {
		for {
			select {
			case <-ctx.Done():
				return nil
			case job := <-jobs:
				fmt.Println(job)
			}
		}
	}, nil)
	fmt.Println(worker.Identifier())
	// Output: worker
}

// A periodic job is a loop over a ticker. Runs never overlap: a run that takes
// longer than the interval delays the next one. Start blocks until ctx is
// cancelled, so the job belongs in the last stage of a staged application.
func ExampleNewFunc_periodic() {
	cleanup := func(ctx context.Context) error { return ctx.Err() }

	job := task.NewFunc("cleanup", func(ctx context.Context) error {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				// Returning the error would stop the whole application.
				if err := cleanup(ctx); err != nil {
					log.ErrorContext(ctx, "cleanup failed", log.Err(err))
				}
			}
		}
	}, nil)
	fmt.Println(job.Identifier())
	// Output: cleanup
}
