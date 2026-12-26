package tasktest_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sphere/sphere/core/task"
	"github.com/go-sphere/sphere/core/task/tasktest"
)

// brokenTasks each break the lifecycle contract in one way. The key is the
// subtest of AssertLifecycleContract that must notice, and what it must say.
var brokenTasks = map[string]struct {
	subtest, want string
	newTask       func() task.Task
}{
	"stop before start panics": {
		"StopWithoutStart", "Stop before Start panicked: not started",
		func() task.Task {
			return task.NewFunc("broken", nil, func(context.Context) error { panic("not started") })
		},
	},
	"start ignores stop and ctx": {
		"StartAfterStop", "Start did not return after context cancellation",
		func() task.Task {
			return task.NewFunc("broken", func(context.Context) error { select {} }, nil)
		},
	},
	"start panics": {
		"IdempotentStop", "Start panicked: boom",
		func() task.Task {
			return task.NewFunc("broken", func(context.Context) error { panic("boom") }, nil)
		},
	},
	"stop waits for a start that watches its ctx": {
		"StopWhileRunning", "Stop while Start runs did not complete",
		func() task.Task {
			var running atomic.Bool
			done := make(chan struct{})
			return task.NewFunc("broken", func(ctx context.Context) error {
				time.Sleep(5 * time.Millisecond) // such as binding a listener
				running.Store(true)
				defer close(done)
				<-ctx.Done()
				return nil
			}, func(context.Context) error {
				if running.Load() {
					<-done
				}
				return nil
			})
		},
	},
	"second stop panics": {
		"IdempotentStop", "second Stop panicked: stopped twice", stopOnce,
	},
	"concurrent stop panics": {
		"ConcurrentStop", "concurrent Stop panicked: stopped twice", stopOnce,
	},
	"stop after start panics": {
		"IdempotentStop", "Stop after Start returned panicked: already done",
		func() task.Task {
			var done atomic.Bool
			return task.NewFunc("broken", func(ctx context.Context) error {
				<-ctx.Done()
				done.Store(true)
				return nil
			}, func(context.Context) error {
				if done.Load() {
					panic("already done")
				}
				return nil
			})
		},
	},
}

func stopOnce() task.Task {
	var stopped atomic.Bool
	return task.NewFunc("broken", nil, func(context.Context) error {
		if stopped.Swap(true) {
			panic("stopped twice")
		}
		return nil
	})
}

// TestContractReportsBrokenTasks runs the suite on each broken task in a child
// process, because a failed subtest would fail this test as well.
func TestContractReportsBrokenTasks(t *testing.T) {
	const env = "SPHERE_TASKTEST_BROKEN"
	if name := os.Getenv(env); name != "" {
		tasktest.AssertLifecycleContract(t, brokenTasks[name].newTask)
		return
	}
	for name, tt := range brokenTasks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestContractReportsBrokenTasks$/^"+tt.subtest+"$")
			cmd.Env = append(os.Environ(), env+"="+name)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tt.want) {
				t.Errorf("child: err = %v, want a failure that says %q; output:\n%s", err, tt.want, out)
			}
		})
	}
}
