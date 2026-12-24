// Package tasktest provides reusable test helpers for task.Task: a [Fake]
// test double and [AssertLifecycleContract] for a subset of the lifecycle
// guarantees documented on the interface.
//
// AssertLifecycleContract checks that Stop is safe before, during and after
// Start, idempotent, and safe for concurrent use; that it does not wait for a
// Start that only watches its ctx; and that Start returns once Stop has been
// called and its ctx cancelled, in whichever order Start and Stop arrive. It
// does not cover a Stop after a failed Start, and it ignores the errors that
// Start and Stop return.
//
// # Usage
//
//	import (
//		"testing"
//
//		"github.com/go-sphere/sphere/core/task"
//		"github.com/go-sphere/sphere/core/task/tasktest"
//	)
//
//	func TestWorkerLifecycle(t *testing.T) {
//		tasktest.AssertLifecycleContract(t, func() task.Task {
//			return NewWorker() // a fresh, not-yet-started task per call
//		})
//	}
//
// Use [NewFake] with a [Mode] to stand in for a dependency when testing a
// runner such as task.Group.
package tasktest
