package task_test

import (
	"context"
	"fmt"

	"github.com/go-sphere/sphere/core/task"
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
