package task

import (
	"context"
)

// Task is a lifecycle-managed component: a server, worker, or one-shot job.
// The package comment shows the order in which a runner calls it. NewFunc builds
// a Task from callbacks when a dedicated type is not needed.
type Task interface {
	// Identifier names the task in logs and errors.
	Identifier() string

	// Start runs the task. It may block until shutdown (an HTTP listener, a
	// ticker loop) or return when its work is done. An error means the task
	// failed and makes the runner shut everything down.
	//
	// Start must return once Stop has been called and ctx has been cancelled.
	// Either one may be what ends it: a listener ignores ctx and returns when
	// Stop closes it, a loop may watch only ctx. When Stop came first, Start
	// must return promptly.
	Start(ctx context.Context) error

	// Stop drains the task and releases what it holds, until ctx ends. Start's
	// ctx is still live while Stop runs, so a Stop that waits for Start to
	// return must make it return itself.
	//
	// Stop must be idempotent, safe for concurrent use, and safe at any point:
	// before Start, while Start runs, and after Start has returned or failed.
	Stop(ctx context.Context) error
}
