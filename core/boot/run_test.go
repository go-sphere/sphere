package boot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// mockTask implements task.Task for testing
type mockTask struct {
	identifier    string
	startFunc     func(ctx context.Context) error
	stopFunc      func(ctx context.Context) error
	startCalled   atomic.Bool
	stopCalled    atomic.Bool
	startDuration time.Duration
}

func (m *mockTask) Identifier() string {
	return m.identifier
}

func (m *mockTask) Start(ctx context.Context) error {
	m.startCalled.Store(true)
	if m.startDuration > 0 {
		select {
		case <-time.After(m.startDuration):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if m.startFunc != nil {
		return m.startFunc(ctx)
	}
	// Block until context is cancelled
	<-ctx.Done()
	return nil
}

func (m *mockTask) Stop(ctx context.Context) error {
	m.stopCalled.Store(true)
	if m.stopFunc != nil {
		return m.stopFunc(ctx)
	}
	return nil
}

// blockingTask returns a task whose Start blocks until its ctx ends, and a channel
// that is closed once Start runs. run subscribes to signals before that.
func blockingTask() (*mockTask, <-chan struct{}) {
	started := make(chan struct{})
	return &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return nil
		},
	}, started
}

func TestRun_GroupStartErrorNotDuplicated(t *testing.T) {
	expectedErr := errors.New("start failed")
	failing := &mockTask{
		identifier: "failing",
		startFunc: func(context.Context) error {
			return expectedErr
		},
	}
	err := run(context.Background(), NewApplication(failing), newOptions(WithShutdownTimeout(time.Second)))
	if !errors.Is(err, expectedErr) {
		t.Fatalf("error = %v, want %v", err, expectedErr)
	}
	if n := strings.Count(err.Error(), expectedErr.Error()); n != 1 {
		t.Fatalf("error message duplicated %d times: %v", n, err)
	}
}

func TestRun_TaskStartError(t *testing.T) {
	expectedErr := errors.New("start failed")
	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			return expectedErr
		},
	}
	opts := newOptions(WithShutdownTimeout(1 * time.Second))

	err := run(context.Background(), NewApplication(task), opts)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}

	if !errors.Is(err, expectedErr) {
		t.Errorf("Expected error to wrap %v, got: %v", expectedErr, err)
	}

	if !task.startCalled.Load() {
		t.Error("Task Start was not called")
	}
	if !task.stopCalled.Load() {
		t.Error("Task Stop was not called")
	}
}

func TestRun_TaskStartPanic(t *testing.T) {
	panicErr := errors.New("start panic")
	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			panic(panicErr)
		},
	}
	opts := newOptions(WithShutdownTimeout(1 * time.Second))

	err := run(context.Background(), NewApplication(task), opts)
	if err == nil {
		t.Fatal("Expected error from panic, got nil")
	}

	if !errors.Is(err, panicErr) {
		t.Fatalf("error = %v, want wrapped panic %v", err, panicErr)
	}
	if !task.stopCalled.Load() {
		t.Fatal("Task Stop was not called after panic")
	}
}

func TestRun_TaskStopError(t *testing.T) {
	stopErr := errors.New("stop failed")
	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			// Return immediately to trigger shutdown
			return nil
		},
		stopFunc: func(ctx context.Context) error {
			return stopErr
		},
	}
	opts := newOptions(WithShutdownTimeout(1 * time.Second))

	err := run(context.Background(), NewApplication(task), opts)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}

	if !errors.Is(err, stopErr) {
		t.Errorf("Expected error to contain stop error, got: %v", err)
	}
}

func TestRun_BeforeStartHookError(t *testing.T) {
	hookErr := errors.New("before start hook failed")
	task := &mockTask{identifier: "test-task"}
	opts := newOptions(
		WithShutdownTimeout(1*time.Second),
		AddBeforeStart(func(ctx context.Context) error {
			return hookErr
		}),
	)

	err := run(context.Background(), NewApplication(task), opts)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}

	if !errors.Is(err, hookErr) {
		t.Errorf("Expected error to wrap hook error, got: %v", err)
	}

	// Task should not start if before start hook fails
	if task.startCalled.Load() {
		t.Error("Task Start should not be called when beforeStart hook fails")
	}
}

// Later before-start hooks may rely on earlier ones, so a failure ends the phase.
func TestRun_BeforeStartStopsAtFirstFailure(t *testing.T) {
	hookErr := errors.New("migration failed")
	for name, fail := range map[string]Hook{
		"error": func(context.Context) error { return hookErr },
		"panic": func(context.Context) error { panic(hookErr) },
	} {
		t.Run(name, func(t *testing.T) {
			var ran []string
			err := run(context.Background(), NewApplication(&mockTask{identifier: "test-task"}), newOptions(
				AddBeforeStart(func(context.Context) error { ran = append(ran, "first"); return nil }),
				AddBeforeStart(fail),
				AddBeforeStart(func(context.Context) error { ran = append(ran, "last"); return nil }),
				AddAfterStop(func(context.Context) error { ran = append(ran, "after stop"); return nil }),
			))
			if !errors.Is(err, hookErr) {
				t.Errorf("run = %v, want %v", err, hookErr)
			}
			if want := []string{"first", "after stop"}; !slices.Equal(ran, want) {
				t.Errorf("hooks run = %q, want %q", ran, want)
			}
		})
	}
}

func TestRun_BeforeStartHookErrorRunsAfterStopHooks(t *testing.T) {
	hookErr := errors.New("before start hook failed")
	afterErr := errors.New("after stop hook failed")
	task := &mockTask{identifier: "test-task"}
	var afterCtxErr error
	afterRan := false
	opts := newOptions(
		WithShutdownTimeout(time.Second),
		AddBeforeStart(func(ctx context.Context) error {
			return hookErr
		}),
		AddAfterStop(func(ctx context.Context) error {
			afterRan = true
			afterCtxErr = ctx.Err()
			if _, ok := ctx.Deadline(); !ok {
				t.Error("after-stop hook context has no shutdown deadline")
			}
			return afterErr
		}),
	)

	err := run(context.Background(), NewApplication(task), opts)
	if !errors.Is(err, hookErr) || !errors.Is(err, afterErr) {
		t.Fatalf("Expected joined before-start and after-stop errors, got: %v", err)
	}
	if !afterRan {
		t.Fatal("after-stop hook did not run after a before-start failure")
	}
	if afterCtxErr != nil {
		t.Fatalf("after-stop hook got a dead context: %v", afterCtxErr)
	}
	if task.startCalled.Load() || task.stopCalled.Load() {
		t.Error("Start and Stop must not be called when a before-start hook fails")
	}
}

func TestRun_BeforeStopHookError(t *testing.T) {
	hookErr := errors.New("before stop hook failed")
	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			// Return immediately to trigger shutdown
			return nil
		},
	}
	opts := newOptions(
		WithShutdownTimeout(1*time.Second),
		AddBeforeStop(func(ctx context.Context) error {
			return hookErr
		}),
	)

	err := run(context.Background(), NewApplication(task), opts)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}

	if !errors.Is(err, hookErr) {
		t.Errorf("Expected error to contain hook error, got: %v", err)
	}

	if !task.stopCalled.Load() {
		t.Error("Task Stop should still be called even if beforeStop hook fails")
	}
}

func TestRun_BeforeStopHookPanicStillStopsTask(t *testing.T) {
	panicErr := errors.New("beforeStop boom")
	task := &mockTask{
		identifier: "test-task",
		startFunc: func(context.Context) error {
			return nil
		},
	}
	opts := newOptions(
		WithShutdownTimeout(time.Second),
		AddBeforeStop(func(context.Context) error {
			panic(panicErr)
		}),
	)
	err := run(context.Background(), NewApplication(task), opts)
	if !errors.Is(err, panicErr) {
		t.Fatalf("error = %v, want wrapped panic %v", err, panicErr)
	}
	if !strings.Contains(err.Error(), "panic") {
		t.Fatalf("error = %v, want panic details", err)
	}
	if !task.stopCalled.Load() {
		t.Fatal("Task Stop must run after a beforeStop panic")
	}
}

func TestRun_AfterStopHookError(t *testing.T) {
	hookErr := errors.New("after stop hook failed")
	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			// Return immediately to trigger shutdown
			return nil
		},
	}
	opts := newOptions(
		WithShutdownTimeout(1*time.Second),
		AddAfterStop(func(ctx context.Context) error {
			return hookErr
		}),
	)

	err := run(context.Background(), NewApplication(task), opts)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}

	if !errors.Is(err, hookErr) {
		t.Errorf("Expected error to contain hook error, got: %v", err)
	}
}

func TestRun_AfterStopHookContextNotCanceled(t *testing.T) {
	contextChecked := false
	contextValid := false

	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			// Return immediately to trigger shutdown
			return nil
		},
	}
	opts := newOptions(
		WithShutdownTimeout(1*time.Second),
		AddAfterStop(func(ctx context.Context) error {
			contextChecked = true
			// Check if context is still valid (not cancelled yet)
			select {
			case <-ctx.Done():
				// Context is already cancelled - this is the BUG we're testing for
				contextValid = false
			default:
				// Context is still valid - correct behavior
				contextValid = true
			}
			return nil
		}),
	)

	err := run(context.Background(), NewApplication(task), opts)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if !contextChecked {
		t.Fatal("afterStop hook was not executed")
	}

	if !contextValid {
		t.Error("Context passed to afterStop hook was already cancelled - this is the BUG!")
	}
}

func TestRun_MultipleErrors(t *testing.T) {
	startErr := errors.New("start error")
	stopErr := errors.New("stop error")
	hookErr := errors.New("hook error")

	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			return startErr
		},
		stopFunc: func(ctx context.Context) error {
			return stopErr
		},
	}
	opts := newOptions(
		WithShutdownTimeout(1*time.Second),
		AddBeforeStop(func(ctx context.Context) error {
			return hookErr
		}),
	)

	err := run(context.Background(), NewApplication(task), opts)
	if err == nil {
		t.Fatal("Expected error, got nil")
	}

	// All errors should be included
	if !errors.Is(err, startErr) {
		t.Errorf("Expected error to contain start error")
	}
	if !errors.Is(err, stopErr) {
		t.Errorf("Expected error to contain stop error")
	}
	if !errors.Is(err, hookErr) {
		t.Errorf("Expected error to contain hook error")
	}
}

func TestRun_ContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	task, started := blockingTask()
	opts := newOptions(WithShutdownTimeout(1 * time.Second))

	done := make(chan error, 1)
	go func() {
		done <- run(ctx, NewApplication(task), opts)
	}()

	<-started

	// Cancel context
	cancel()

	// Wait for completion
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Expected no error, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Test timed out")
	}

	if !task.startCalled.Load() {
		t.Error("Task Start was not called")
	}
	if !task.stopCalled.Load() {
		t.Error("Task Stop was not called")
	}
}

func TestRun_ShutdownTimeout(t *testing.T) {
	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			// Return immediately to trigger shutdown
			return nil
		},
		stopFunc: func(ctx context.Context) error {
			// Simulate slow shutdown that exceeds timeout
			select {
			case <-time.After(2 * time.Second):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	opts := newOptions(WithShutdownTimeout(100 * time.Millisecond))

	start := time.Now()
	err := run(context.Background(), NewApplication(task), opts)
	duration := time.Since(start)

	if err == nil {
		t.Fatal("Expected timeout error, got nil")
	}

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Expected DeadlineExceeded error, got: %v", err)
	}

	// Should timeout around 100ms, not wait for 2 seconds
	if duration > 500*time.Millisecond {
		t.Errorf("Shutdown took too long: %v", duration)
	}
}

func TestRun_AfterStopHookGetsLiveContextWhenStopTimesOut(t *testing.T) {
	task := &mockTask{
		identifier: "slow-stop",
		startFunc: func(context.Context) error {
			return nil
		},
		stopFunc: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	var afterStopValid bool
	opts := newOptions(
		WithShutdownTimeout(50*time.Millisecond),
		AddAfterStop(func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				afterStopValid = false
			default:
				afterStopValid = true
			}
			return nil
		}),
	)
	err := run(context.Background(), NewApplication(task), opts)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want DeadlineExceeded from stop", err)
	}
	if !afterStopValid {
		t.Fatal("afterStop received an expired context after Stop used the whole budget")
	}
}

func TestRun_HooksExecutionOrder(t *testing.T) {
	var executionOrder []string

	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			executionOrder = append(executionOrder, "start")
			return nil
		},
		stopFunc: func(ctx context.Context) error {
			executionOrder = append(executionOrder, "stop")
			return nil
		},
	}

	opts := newOptions(
		WithShutdownTimeout(1*time.Second),
		AddBeforeStart(func(ctx context.Context) error {
			executionOrder = append(executionOrder, "beforeStart")
			return nil
		}),
		AddBeforeStop(func(ctx context.Context) error {
			executionOrder = append(executionOrder, "beforeStop")
			return nil
		}),
		AddAfterStop(func(ctx context.Context) error {
			executionOrder = append(executionOrder, "afterStop")
			return nil
		}),
	)

	err := run(context.Background(), NewApplication(task), opts)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	expected := []string{"beforeStart", "start", "beforeStop", "stop", "afterStop"}
	if len(executionOrder) != len(expected) {
		t.Fatalf("Expected %d execution steps, got %d: %v", len(expected), len(executionOrder), executionOrder)
	}

	for i, step := range expected {
		if executionOrder[i] != step {
			t.Errorf("Step %d: expected %s, got %s", i, step, executionOrder[i])
		}
	}
}

func TestRun_MultipleHooks(t *testing.T) {
	var beforeStartCount, beforeStopCount, afterStopCount int

	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			return nil
		},
	}

	opts := newOptions(
		WithShutdownTimeout(1*time.Second),
		AddBeforeStart(func(ctx context.Context) error {
			beforeStartCount++
			return nil
		}),
		AddBeforeStart(func(ctx context.Context) error {
			beforeStartCount++
			return nil
		}),
		AddBeforeStop(func(ctx context.Context) error {
			beforeStopCount++
			return nil
		}),
		AddBeforeStop(func(ctx context.Context) error {
			beforeStopCount++
			return nil
		}),
		AddAfterStop(func(ctx context.Context) error {
			afterStopCount++
			return nil
		}),
		AddAfterStop(func(ctx context.Context) error {
			afterStopCount++
			return nil
		}),
	)

	err := run(context.Background(), NewApplication(task), opts)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if beforeStartCount != 2 {
		t.Errorf("Expected 2 beforeStart hooks, got %d", beforeStartCount)
	}
	if beforeStopCount != 2 {
		t.Errorf("Expected 2 beforeStop hooks, got %d", beforeStopCount)
	}
	if afterStopCount != 2 {
		t.Errorf("Expected 2 afterStop hooks, got %d", afterStopCount)
	}
}

func TestRun_TaskCompletesNormally(t *testing.T) {
	task := &mockTask{
		identifier: "test-task",
		startFunc: func(ctx context.Context) error {
			// Task completes without error
			return nil
		},
	}
	opts := newOptions(WithShutdownTimeout(1 * time.Second))

	err := run(context.Background(), NewApplication(task), opts)
	if err != nil {
		t.Errorf("Expected no error when task completes normally, got: %v", err)
	}

	if !task.startCalled.Load() {
		t.Error("Task Start was not called")
	}
	if !task.stopCalled.Load() {
		t.Error("Task Stop was not called after normal completion")
	}
}

func TestRun_HookAccessesValidContext(t *testing.T) {
	tests := []struct {
		name     string
		hookType string
		addHook  func(Hook) Option
	}{
		{
			name:     "beforeStart hook",
			hookType: "beforeStart",
			addHook:  AddBeforeStart,
		},
		{
			name:     "beforeStop hook",
			hookType: "beforeStop",
			addHook:  AddBeforeStop,
		},
		{
			name:     "afterStop hook",
			hookType: "afterStop",
			addHook:  AddAfterStop,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			contextValid := false
			task := &mockTask{
				identifier: "test-task",
				startFunc: func(ctx context.Context) error {
					return nil
				},
			}

			opts := newOptions(
				WithShutdownTimeout(1*time.Second),
				tt.addHook(func(ctx context.Context) error {
					// Verify context has a deadline (for shutdown context)
					// or is not cancelled (for operation contexts)
					select {
					case <-ctx.Done():
						// Already cancelled
						contextValid = false
					default:
						contextValid = true
					}
					return nil
				}),
			)

			err := run(context.Background(), NewApplication(task), opts)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			if !contextValid {
				t.Errorf("%s received invalid/cancelled context", tt.hookType)
			}
		})
	}
}

// TestRun_ContextCancelIsGracefulShutdown pins that a cancelled parent context
// is a shutdown request like a signal: the before-stop hook and Stop run while
// the task's Start context is still live, and Start's context ends only after
// Stop returned.
func TestRun_ContextCancelIsGracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	startCtx := make(chan context.Context, 1)
	var liveInHook, liveInStop atomic.Bool
	task := &mockTask{identifier: "test-task"}
	task.startFunc = func(c context.Context) error {
		startCtx <- c
		<-c.Done()
		return nil
	}
	var running context.Context
	task.stopFunc = func(context.Context) error {
		liveInStop.Store(running.Err() == nil)
		return nil
	}
	opts := newOptions(
		WithShutdownTimeout(time.Second),
		WithShutdownSignals(),
		AddBeforeStop(func(context.Context) error {
			liveInHook.Store(running.Err() == nil)
			return nil
		}),
	)

	done := make(chan error, 1)
	go func() { done <- run(ctx, NewApplication(task), opts) }()
	select {
	case running = <-startCtx:
	case <-time.After(3 * time.Second):
		t.Fatal("Start was not called")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run = %v, want nil for a clean shutdown", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run did not return after the context was cancelled")
	}
	if !liveInHook.Load() {
		t.Error("Start context was already cancelled when the before-stop hook ran")
	}
	if !liveInStop.Load() {
		t.Error("Start context was already cancelled when Stop ran")
	}
	if running.Err() == nil {
		t.Error("Start context still live after run returned")
	}
}

// TestRun_ContextCancelledBeforeStart pins that a context already cancelled
// when run begins skips the before-start hooks, Start and Stop, and still runs
// the after-stop hooks that release what the builder acquired.
func TestRun_ContextCancelledBeforeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var beforeStart, afterStop atomic.Bool
	task := &mockTask{identifier: "test-task"}
	opts := newOptions(
		AddBeforeStart(func(context.Context) error { beforeStart.Store(true); return nil }),
		AddAfterStop(func(context.Context) error { afterStop.Store(true); return nil }),
	)
	if err := run(ctx, NewApplication(task), opts); err != nil {
		t.Fatalf("run = %v, want nil", err)
	}
	if beforeStart.Load() || task.startCalled.Load() || task.stopCalled.Load() {
		t.Errorf("beforeStart=%v start=%v stop=%v, want none to run",
			beforeStart.Load(), task.startCalled.Load(), task.stopCalled.Load())
	}
	if !afterStop.Load() {
		t.Error("after-stop hook did not run")
	}
}

// TestRunContextBeforeStartFailureIsNotHiddenByCancellation pins that a real
// before-start failure is reported although ctx ended while the hook ran.
func TestRunContextBeforeStartFailureIsNotHiddenByCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dbErr := errors.New("db unreachable")
	probe := &mockTask{identifier: "svc", startFunc: func(context.Context) error { return nil }}

	err := RunContext(ctx, &struct{}{}, func(*struct{}) (*Application, error) {
		return NewApplication(probe), nil
	}, WithShutdownSignals(),
		AddBeforeStart(func(context.Context) error {
			cancel()
			return dbErr
		}))
	if !errors.Is(err, dbErr) {
		t.Fatalf("RunContext = %v, want it to report the failing hook", err)
	}
	if probe.startCalled.Load() {
		t.Fatal("the task was started after a failing before-start hook")
	}
}

// TestRunContextCancelledDuringBeforeStartHook pins that a context that ends
// while the before-start hooks run is a cancellation, not a failed start: the
// task is not started, the after-stop hooks run, and the result is nil. A
// readiness probe that returns ctx.Err() used to make Run fail with "before
// start hooks failed".
func TestRunContextCancelledDuringBeforeStartHook(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe := &mockTask{identifier: "svc", startFunc: func(context.Context) error { return nil }}
	var laterHook, afterStop atomic.Bool

	err := RunContext(ctx, &struct{}{}, func(*struct{}) (*Application, error) {
		return NewApplication(probe), nil
	}, WithShutdownSignals(),
		AddBeforeStart(func(hookCtx context.Context) error {
			cancel()
			return hookCtx.Err()
		}),
		AddBeforeStart(func(context.Context) error {
			laterHook.Store(true)
			return nil
		}),
		AddAfterStop(func(context.Context) error {
			afterStop.Store(true)
			return nil
		}))
	if err != nil {
		t.Fatalf("RunContext = %v, want nil for a cancellation", err)
	}
	if probe.startCalled.Load() {
		t.Fatal("the task was started after the context ended")
	}
	if laterHook.Load() {
		t.Fatal("a before-start hook ran after the context ended")
	}
	if !afterStop.Load() {
		t.Fatal("after-stop hooks did not run")
	}
}

// TestRunContext pins the exported entry: a context already done returns nil
// without building, and cancelling a running application shuts it down cleanly.
func TestRunContext(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	built := false
	err := RunContext(cancelled, &struct{}{}, func(*struct{}) (*Application, error) {
		built = true
		return NewApplication(&mockTask{identifier: "never"}), nil
	})
	if err != nil || built {
		t.Fatalf("RunContext(done ctx) = %v, built = %v; want nil, false", err, built)
	}

	ctx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	task := &mockTask{identifier: "test-task"}
	started := make(chan struct{})
	task.startFunc = func(c context.Context) error {
		close(started)
		<-c.Done()
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- RunContext(ctx, &struct{}{}, func(*struct{}) (*Application, error) {
			return NewApplication(task), nil
		}, WithShutdownTimeout(time.Second), WithShutdownSignals())
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("task did not start")
	}
	cancelRun()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunContext = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunContext did not return after the context was cancelled")
	}
	if !task.stopCalled.Load() {
		t.Error("Stop was not called")
	}
}
