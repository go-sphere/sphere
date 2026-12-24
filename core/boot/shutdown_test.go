package boot_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-sphere/sphere/core/boot"
	"github.com/go-sphere/sphere/core/task"
	"github.com/go-sphere/sphere/core/task/tasktest"
)

// These tests run in a synctest bubble, where time is virtual and exact. They
// request a shutdown through RunContext's ctx; signals cannot enter a bubble.

func runTasks(ctx context.Context, tasks []task.Task, options ...boot.Option) error {
	options = append(options, boot.WithShutdownSignals())
	return boot.RunContext(ctx, &struct{}{}, func(*struct{}) (*boot.Application, error) {
		return boot.NewApplication(tasks...), nil
	}, options...)
}

func failing(after time.Duration, err error) task.Task {
	return task.NewFunc("consumer", func(context.Context) error {
		time.Sleep(after)
		return err
	}, nil)
}

// A failed task takes the same way out as a signal: the before-stop hooks run
// while the other tasks still serve, and the shutdown timeout applies.
func TestRunShutsDownWhenATaskFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		begin := time.Now()
		srv := tasktest.NewFake("http")
		srv.Mode = tasktest.ModeServer
		srv.StopFunc = func(ctx context.Context) error {
			<-ctx.Done() // a request that does not finish
			return nil
		}
		var hookAt time.Duration
		var servingInHook bool
		err := runTasks(t.Context(), []task.Task{srv, failing(time.Second, boom)},
			boot.WithShutdownTimeout(5*time.Second),
			boot.AddBeforeStop(func(context.Context) error {
				hookAt, servingInHook = time.Since(begin), !srv.IsStopped()
				return nil
			}))
		if took := time.Since(begin); took != 6*time.Second {
			t.Errorf("Run took %v, want 1s until the failure plus the 5s timeout", took)
		}
		if hookAt != time.Second || !servingInHook {
			t.Errorf("before-stop hook ran at %v, server still up = %v; want 1s, true", hookAt, servingInHook)
		}
		if !errors.Is(err, boom) || strings.Count(err.Error(), "boom") != 1 {
			t.Errorf("Run = %v, want boom once", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "stop timed out: http") {
			t.Errorf("Run = %v, want a deadline error naming http", err)
		}
	})
}

// The end of RunContext's ctx only requests the shutdown: it is not an error, and
// the tasks keep running until the before-stop hooks are done.
func TestRunContextCancellationIsClean(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		loop := tasktest.NewFake("loop")
		var serving bool
		if err := runTasks(ctx, []task.Task{loop}, boot.AddBeforeStop(func(context.Context) error {
			time.Sleep(time.Second)
			select {
			case <-loop.Returned():
			default:
				serving = true
			}
			return nil
		})); err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
		if !serving {
			t.Error("the task ended before the before-stop hook did")
		}
	})
}

// A failure at the very moment of the shutdown request is reported, whichever
// of the two Run notices first.
func TestRunReportsFailureDuringShutdownRequest(t *testing.T) {
	boom := errors.New("boom")
	for range 50 {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(time.Second, cancel)
			err := runTasks(ctx, []task.Task{failing(time.Second, boom), tasktest.NewFake("loop")})
			if !errors.Is(err, boom) || strings.Count(err.Error(), "boom") != 1 {
				t.Errorf("Run = %v, want boom once", err)
			}
		})
	}
}

// Run returns even though one task never does, whatever started the shutdown.
func TestRunReturnsWhenATaskHangs(t *testing.T) {
	hang := func(context.Context) error { time.Sleep(time.Hour); return nil }
	tests := []struct {
		name  string
		stuck task.Task
	}{
		{"start", task.NewFunc("stuck", hang, nil)},
		{"stop", task.NewFunc("stuck", nil, hang)},
	}
	for _, tt := range tests {
		for _, byFailure := range []bool{true, false} {
			name := tt.name + " after cancellation"
			if byFailure {
				name = tt.name + " after a failure"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					other := task.Task(tasktest.NewFake("other"))
					if byFailure {
						other = failing(time.Second, errors.New("boom"))
					} else {
						time.AfterFunc(time.Second, cancel)
					}
					begin := time.Now()
					err := runTasks(ctx, []task.Task{tt.stuck, other}, boot.WithShutdownTimeout(5*time.Second))
					if took := time.Since(begin); took != 6500*time.Millisecond {
						t.Errorf("Run took %v, want 6.5s", took)
					}
					if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "stop timed out: stuck") {
						t.Errorf("Run = %v, want a deadline error naming stuck", err)
					}
					time.Sleep(2 * time.Hour) // the bubble must outlive the abandoned task
				})
			})
		}
	}
}

// The tasks and the before-stop hooks each get the whole timeout, and nothing
// caps it.
func TestRunShutdownTimeout(t *testing.T) {
	tests := []struct {
		name    string
		options []boot.Option
		want    time.Duration
	}{
		{"default", nil, 10 * time.Second},
		{"longer", []boot.Option{boot.WithShutdownTimeout(2 * time.Minute)}, 2 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				left := func(ctx context.Context) time.Duration {
					deadline, _ := ctx.Deadline()
					return time.Until(deadline)
				}
				var hook, stop time.Duration
				job := task.NewFunc("job", nil, func(ctx context.Context) error {
					stop = left(ctx)
					return nil
				})
				if err := runTasks(t.Context(), []task.Task{job}, append(tt.options,
					boot.AddBeforeStop(func(ctx context.Context) error {
						hook = left(ctx)
						time.Sleep(3 * time.Second)
						return nil
					}))...); err != nil {
					t.Fatalf("Run: %v", err)
				}
				if hook != tt.want || stop != tt.want {
					t.Errorf("hook had %v and Stop %v, want %v each", hook, stop, tt.want)
				}
			})
		})
	}
}

// After-stop hooks release resources, so they get a usable context however much
// of the timeout Stop has used.
func TestRunAfterStopHookBudget(t *testing.T) {
	tests := []struct {
		drain, want time.Duration
	}{
		{time.Second, 4 * time.Second},
		{4900 * time.Millisecond, 2 * time.Second},
		{time.Minute, 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.drain.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var left time.Duration
				_ = runTasks(t.Context(), []task.Task{task.NewFunc("job", nil, func(ctx context.Context) error {
					select {
					case <-time.After(tt.drain):
					case <-ctx.Done():
					}
					return nil
				})}, boot.WithShutdownTimeout(5*time.Second), boot.AddAfterStop(func(ctx context.Context) error {
					deadline, _ := ctx.Deadline()
					left = time.Until(deadline)
					return ctx.Err()
				}))
				if left != tt.want {
					t.Errorf("after-stop hook had %v, want %v", left, tt.want)
				}
			})
		})
	}
}
