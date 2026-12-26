package task_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-sphere/sphere/core/task"
	"github.com/go-sphere/sphere/core/task/tasktest"
	"github.com/go-sphere/sphere/log"
)

// The tests run in a synctest bubble: time is virtual, so the durations below
// are exact and cost nothing.

// timeline records what happened and when, relative to its creation.
type timeline struct {
	start  time.Time
	mu     sync.Mutex
	events []string
}

func newTimeline() *timeline { return &timeline{start: time.Now()} }

func (l *timeline) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, fmt.Sprintf("%v %s", time.Since(l.start), event))
}

func (l *timeline) want(t *testing.T, want ...string) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if !slices.Equal(l.events, want) {
		t.Errorf("timeline:\n  got  %q\n  want %q", l.events, want)
	}
}

// start runs g.Start in the background and returns its result channel once
// every task that can start has done so.
func start(ctx context.Context, g *task.Group) <-chan error {
	done := make(chan error, 1)
	go func() { done <- g.Start(ctx) }()
	synctest.Wait()
	return done
}

func requireBlocked(t *testing.T, done <-chan error) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-done:
		t.Fatalf("Start returned %v, want it to block", err)
	default:
	}
}

func timeoutCtx(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// server is a task whose Start only returns after Stop, which takes drain.
func server(id string, drain time.Duration) *tasktest.Fake {
	f := tasktest.NewFake(id)
	f.Mode = tasktest.ModeServer
	f.StopFunc = func(context.Context) error {
		time.Sleep(drain)
		return nil
	}
	return f
}

// setup is a task whose Start returns at once.
func setup(id string) *tasktest.Fake {
	f := tasktest.NewFake(id)
	f.Mode = tasktest.ModeOneshot
	return f
}

func TestStagedGroupStartsInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newTimeline()
		slow := func(id string, d time.Duration) task.Task {
			return task.NewFunc(id, func(context.Context) error {
				time.Sleep(d)
				l.add(id)
				return nil
			}, nil)
		}
		g := task.NewStagedGroup(
			[]task.Task{slow("a", time.Second), slow("b", 2*time.Second)},
			[]task.Task{slow("c", time.Second)},
		)
		if err := g.Start(t.Context()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		l.want(t, "1s a", "2s b", "3s c")
	})
}

// A stage is only torn down once the tasks after it have fully ended, their
// Start included: a worker may still use the database after its Stop returned.
func TestStagedGroupStopsStageAfterLaterStartsReturned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newTimeline()
		db := task.NewFunc("db", nil, func(context.Context) error {
			l.add("db closed")
			return nil
		})
		worker := task.NewFunc("worker", func(ctx context.Context) error {
			<-ctx.Done()
			time.Sleep(3 * time.Second) // finishes the item it is working on
			l.add("worker done")
			return nil
		}, nil)
		g := task.NewStagedGroup([]task.Task{db}, []task.Task{worker})
		done := start(t.Context(), g)
		if err := g.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("Start: %v", err)
		}
		l.want(t, "3s worker done", "3s db closed")
	})
}

// Start's ctx outlives the task's own Stop, and an earlier stage keeps its ctx
// until the later ones are done.
func TestGroupCancelsStartCtxAfterStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newTimeline()
		watch := func(id string, block bool, drain time.Duration) task.Task {
			return task.NewFunc(id, func(ctx context.Context) error {
				context.AfterFunc(ctx, func() { l.add(id + " ctx cancelled") })
				if block {
					<-ctx.Done()
				}
				return nil
			}, func(context.Context) error {
				time.Sleep(drain)
				l.add(id + " stopped")
				return nil
			})
		}
		g := task.NewStagedGroup(
			[]task.Task{watch("early", false, time.Second)},
			[]task.Task{watch("last", true, 4*time.Second)},
		)
		done := start(t.Context(), g)
		if err := g.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("Start = %v, want nil", err)
		}
		synctest.Wait()
		l.want(t, "4s last stopped", "4s last ctx cancelled", "5s early stopped", "5s early ctx cancelled")
	})
}

// A failure is reported at once, while the other tasks are still running, so
// that the caller decides how they are shut down. Stop does not repeat it.
func TestGroupStartReportsFailureWithoutStopping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		bad := tasktest.NewFake("bad")
		bad.StartFunc = func(context.Context) error {
			time.Sleep(time.Second)
			return boom
		}
		srv := server("http", 0)
		g := task.NewGroup(srv, bad)

		begin := time.Now()
		if err := g.Start(t.Context()); !errors.Is(err, boom) || err.Error() != "bad: boom" {
			t.Fatalf("Start = %v, want bad: boom", err)
		}
		if took := time.Since(begin); took != time.Second {
			t.Errorf("Start returned after %v, want 1s", took)
		}
		synctest.Wait()
		if srv.IsStopped() || bad.IsStopped() {
			t.Error("Start stopped a task")
		}
		if err := g.Stop(t.Context()); err != nil {
			t.Errorf("Stop = %v, want nil: Start has reported the failure", err)
		}
		if srv.StopCount() != 1 || bad.StopCount() != 1 {
			t.Errorf("Stop counts = %d, %d, want 1, 1", srv.StopCount(), bad.StopCount())
		}
	})
}

// Failures that happen together are each reported once, by Start or by Stop.
func TestGroupReportsEveryFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fail := func(id string) task.Task {
			return task.NewFunc(id, func(context.Context) error {
				time.Sleep(time.Second)
				return errors.New("boom")
			}, nil)
		}
		g := task.NewGroup(fail("a"), fail("b"))
		startErr := g.Start(t.Context())
		if startErr == nil {
			t.Error("Start = nil, want a failure")
		}
		synctest.Wait()
		err := errors.Join(startErr, g.Stop(t.Context()))
		for _, want := range []string{"a: boom", "b: boom"} {
			if err == nil || strings.Count(err.Error(), want) != 1 {
				t.Errorf("errors = %v, want %q once", err, want)
			}
		}
	})
}

func TestStagedGroupFailureKeepsLaterStagesFromStarting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		first, bad, never := setup("first"), setup("bad"), setup("never")
		bad.StartErr = boom
		g := task.NewStagedGroup([]task.Task{first}, []task.Task{bad}, []task.Task{never})
		if err := g.Start(t.Context()); !errors.Is(err, boom) {
			t.Fatalf("Start = %v, want %v", err, boom)
		}
		if err := g.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if first.StopCount() != 1 || bad.StopCount() != 1 {
			t.Errorf("Stop counts of started tasks = %d, %d, want 1, 1", first.StopCount(), bad.StopCount())
		}
		if never.IsStarted() || never.IsStopped() {
			t.Error("a stage that never started was started or stopped")
		}
	})
}

func TestGroupCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		jobs := []*tasktest.Fake{setup("a"), setup("b")}
		jobs[1].StopErr = errors.New("cleanup failed")
		g := task.NewStagedGroup([]task.Task{jobs[0]}, []task.Task{jobs[1]})
		if err := g.Start(t.Context()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if g.IsStopped() || jobs[0].IsStopped() || jobs[1].IsStopped() {
			t.Error("Start stopped the tasks")
		}
		if err := g.Stop(t.Context()); !errors.Is(err, jobs[1].StopErr) {
			t.Errorf("Stop = %v, want %v", err, jobs[1].StopErr)
		}
		if jobs[0].StopCount() != 1 || jobs[1].StopCount() != 1 {
			t.Error("a finished task was not stopped once")
		}
	})
}

// One task returning nil leaves the others running.
func TestGroupKeepsRunningWhenOneTaskCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := task.NewGroup(setup("job"), server("http", 0))
		done := start(t.Context(), g)
		requireBlocked(t, done)
		if err := g.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("Start: %v", err)
		}
	})
}

func TestGroupLifecycleState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := task.NewGroup(server("http", 0))
		if g.IsStarted() || g.IsStopped() {
			t.Error("a new group is started or stopped")
		}
		done := start(t.Context(), g)
		if !g.IsStarted() || g.IsStopped() {
			t.Error("a running group is not started, or stopped")
		}
		if err := g.Start(t.Context()); !errors.Is(err, task.ErrGroupAlreadyStarted) {
			t.Errorf("second Start = %v, want ErrGroupAlreadyStarted", err)
		}
		if err := g.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("Start = %v, want nil", err)
		}
		if !g.IsStarted() || !g.IsStopped() {
			t.Error("a stopped group is not started and stopped")
		}
		if err := g.Start(t.Context()); !errors.Is(err, task.ErrGroupAlreadyStopped) {
			t.Errorf("Start after Stop = %v, want ErrGroupAlreadyStopped", err)
		}
	})
}

func TestGroupStopBeforeStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := server("http", 0)
		g := task.NewGroup(f)
		if err := g.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if err := g.Start(t.Context()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if f.IsStarted() || f.IsStopped() {
			t.Error("a task was started or stopped")
		}
	})
}

func TestStagedGroupStopDuringEarlyStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		early, last := tasktest.NewFake("early"), server("last", 0)
		g := task.NewStagedGroup([]task.Task{early}, []task.Task{last})
		done := start(t.Context(), g)
		if err := g.Stop(t.Context()); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("Start: %v", err)
		}
		if last.IsStarted() || last.IsStopped() {
			t.Error("the last stage was started or stopped")
		}
	})
}

// The end of Start's ctx ends Start, not the tasks: they drain under Stop.
func TestGroupStartContextEnds(t *testing.T) {
	tests := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		{"cancelled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(time.Second, cancel)
			return ctx, cancel
		}, context.Canceled},
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), time.Second)
		}, context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				type key struct{}
				ctx, cancel := tt.ctx()
				defer cancel()
				loop := tasktest.NewFake("loop")
				var value any
				loop.StartFunc = func(ctx context.Context) error {
					value = ctx.Value(key{})
					<-ctx.Done()
					return ctx.Err()
				}
				g := task.NewGroup(loop)
				if err := g.Start(context.WithValue(ctx, key{}, "v")); !errors.Is(err, tt.want) {
					t.Fatalf("Start = %v, want %v", err, tt.want)
				}
				synctest.Wait()
				select {
				case <-loop.Returned():
					t.Error("the end of Start's ctx reached the task")
				default:
				}
				if err := g.Stop(context.Background()); err != nil {
					t.Errorf("Stop: %v", err)
				}
				if value != "v" {
					t.Errorf("task ctx value = %v, want v", value)
				}
			})
		})
	}
}

func TestGroupStartOnEndedContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := setup("job")
	g := task.NewGroup(f)
	if err := g.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Start = %v, want context.Canceled", err)
	}
	// Stop waits for every task that was started.
	if err := g.Stop(t.Context()); err != nil {
		t.Errorf("Stop: %v", err)
	}
	if f.IsStarted() || f.IsStopped() {
		t.Error("a task was started or stopped")
	}
}

// A Start that ends because of Stop returns after the teardown, so nothing is
// running any more when both have returned.
func TestGroupStartReturnsAfterTeardown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := setup("db")
		db.StopFunc = func(context.Context) error {
			time.Sleep(3 * time.Second)
			return nil
		}
		g := task.NewStagedGroup([]task.Task{db}, []task.Task{server("http", time.Second)})
		done := start(t.Context(), g)
		begin := time.Now()
		go func() { _ = g.Stop(context.Background()) }()
		if err := <-done; err != nil {
			t.Errorf("Start: %v", err)
		}
		if took := time.Since(begin); took != 4*time.Second || !g.IsStopped() {
			t.Errorf("Start returned after %v, stopped = %v; want 4s, true", took, g.IsStopped())
		}
	})
}

func TestGroupNilContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ctx context.Context
		g := task.NewGroup(server("http", 0))
		done := start(ctx, g)
		if err := g.Stop(ctx); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("Start: %v", err)
		}
	})
}

// Only the cancellation that the teardown causes is dropped.
func TestGroupCanceledErrors(t *testing.T) {
	wrapped := fmt.Errorf("upstream: %w", context.Canceled)

	t.Run("while running is a failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := setup("client")
			f.StartErr = wrapped
			g := task.NewGroup(f, server("http", 0))
			if err := g.Start(t.Context()); !errors.Is(err, wrapped) {
				t.Errorf("Start = %v, want %v", err, wrapped)
			}
			if err := g.Stop(t.Context()); err != nil {
				t.Errorf("Stop: %v", err)
			}
		})
	})
	t.Run("during the teardown is not", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// The task's own Stop ends it, before the group cancels its ctx.
			f := server("client", time.Second)
			f.StartErr = wrapped
			g := task.NewGroup(f)
			done := start(t.Context(), g)
			if err := errors.Join(g.Stop(t.Context()), <-done); err != nil {
				t.Errorf("err = %v, want nil", err)
			}
		})
	})
	t.Run("in a panic always is", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := task.NewGroup(task.NewFunc("p", func(ctx context.Context) error {
				<-ctx.Done()
				panic(ctx.Err())
			}, nil))
			start(t.Context(), g)
			err := g.Stop(t.Context())
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "p panic: ") {
				t.Errorf("Stop = %v, want the panic", err)
			}
		})
	})
}

func TestGroupReportsPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		g := task.NewGroup(task.NewFunc("p",
			func(context.Context) error { panic(boom) },
			func(context.Context) error { panic("stop") },
		))
		if err := g.Start(t.Context()); !errors.Is(err, boom) {
			t.Errorf("Start = %v, want the panic value", err)
		}
		if err := g.Stop(t.Context()); err == nil || err.Error() != "p panic: stop" {
			t.Errorf("Stop = %v, want p panic: stop", err)
		}
	})
}

// A failure that Start could not return, because it had returned already or
// because Stop came first, is returned by Stop, next to the Stop errors.
func TestGroupStopReportsLateStartFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		late, stopErr := errors.New("late"), errors.New("stop failed")
		f := server("http", 0)
		f.StartErr = late
		f.StopFunc = func(context.Context) error { return stopErr }
		g := task.NewGroup(f)
		done := start(t.Context(), g)
		if err := g.Stop(t.Context()); !errors.Is(err, late) || !errors.Is(err, stopErr) {
			t.Errorf("Stop = %v, want both errors", err)
		}
		if err := <-done; err != nil {
			t.Errorf("Start = %v, want nil", err)
		}
	})
}

// A task that honours the Stop ctx is reported and waited for; one that does
// not is reported and abandoned. Either way the stage before it is stopped with
// a live ctx, and Stop returns.
func TestStagedGroupStopDeadline(t *testing.T) {
	tests := []struct {
		name string
		stop func(ctx context.Context) error // of the last stage
		// When the first stage is stopped, and how long its ctx has left.
		at, left time.Duration
		wantErr  bool
	}{
		{"in time", func(context.Context) error { time.Sleep(time.Second); return nil }, time.Second, 4 * time.Second, false},
		{"almost late", func(context.Context) error { time.Sleep(4900 * time.Millisecond); return nil }, 4900 * time.Millisecond, 2 * time.Second, false},
		{"honours ctx", func(ctx context.Context) error { <-ctx.Done(); return nil }, 5 * time.Second, 2 * time.Second, true},
		{"ignores ctx", func(context.Context) error { time.Sleep(time.Hour); return nil }, 5500 * time.Millisecond, 2 * time.Second, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var at, left time.Duration
				begin := time.Now()
				db := task.NewFunc("db", nil, func(ctx context.Context) error {
					deadline, _ := ctx.Deadline()
					at, left = time.Since(begin), time.Until(deadline)
					return ctx.Err()
				})
				g := task.NewStagedGroup([]task.Task{db}, []task.Task{task.NewFunc("http", func(ctx context.Context) error {
					<-ctx.Done()
					return nil
				}, tt.stop)})
				start(t.Context(), g)

				err := g.Stop(timeoutCtx(t, 5*time.Second))
				if tt.wantErr {
					if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "stop timed out: http:") {
						t.Errorf("Stop = %v, want a deadline error naming http", err)
					}
				} else if err != nil {
					t.Errorf("Stop: %v", err)
				}
				if at != tt.at || left != tt.left {
					t.Errorf("first stage stopped at %v with %v left, want %v with %v", at, left, tt.at, tt.left)
				}
				time.Sleep(time.Hour) // the bubble must outlive the abandoned Stop
			})
		})
	}
}

// A cancelled Stop ctx has no deadline to tell that its time is up. The stages
// that are left still get a live ctx.
func TestStagedGroupStopCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var saw error
		var left time.Duration
		db := task.NewFunc("db", nil, func(ctx context.Context) error {
			deadline, _ := ctx.Deadline()
			saw, left = ctx.Err(), time.Until(deadline)
			return nil
		})
		http := task.NewFunc("http", nil, func(ctx context.Context) error {
			<-ctx.Done()
			return nil
		})
		g := task.NewStagedGroup([]task.Task{db}, []task.Task{http})
		start(t.Context(), g)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(time.Second, cancel)
		if err := g.Stop(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("Stop = %v, want context.Canceled for http", err)
		}
		if saw != nil || left != 2*time.Second {
			t.Errorf("first stage got a ctx with err %v and %v left, want a live one with 2s", saw, left)
		}
	})
}

// The error names every late task in a stable order, one without an id included.
func TestGroupStopNamesLateTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tasks []task.Task
		for _, id := range []string{"", "b", "c", "a"} {
			tasks = append(tasks, task.NewFunc(id, nil, func(ctx context.Context) error {
				<-ctx.Done()
				return nil
			}))
		}
		g := task.NewGroup(tasks...)
		start(t.Context(), g)
		if err := g.Stop(timeoutCtx(t, time.Second)); err == nil || !strings.Contains(err.Error(), "stop timed out: a, b, c, task:") {
			t.Errorf("Stop = %v, want it to name a, b, c, task", err)
		}
	})
}

// A Start that never returns is abandoned like a Stop that never does.
func TestGroupStopAbandonsStuckStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := task.NewGroup(task.NewFunc("stuck", func(context.Context) error {
			time.Sleep(time.Hour)
			return nil
		}, nil))
		done := start(t.Context(), g)
		begin := time.Now()
		if err := g.Stop(timeoutCtx(t, 5*time.Second)); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Stop = %v, want DeadlineExceeded", err)
		}
		if err := <-done; err != nil {
			t.Errorf("Start = %v, want nil", err)
		}
		if took := time.Since(begin); took != 5500*time.Millisecond {
			t.Errorf("Stop took %v, want 5.5s", took)
		}
		time.Sleep(time.Hour) // the bubble must outlive the abandoned Start
	})
}

// The stages left when the Stop ctx is spent share one budget, so the overrun
// does not grow with their number.
func TestStagedGroupLateStagesShareOneBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stages := make([][]task.Task, 4)
		for i := range stages {
			stages[i] = []task.Task{task.NewFunc(fmt.Sprint("s", i), nil, func(ctx context.Context) error {
				<-ctx.Done()
				return nil
			})}
		}
		g := task.NewStagedGroup(stages...)
		if err := g.Start(t.Context()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		begin := time.Now()
		_ = g.Stop(timeoutCtx(t, 5*time.Second))
		if took := time.Since(begin); took != 7*time.Second {
			t.Errorf("Stop took %v, want 5s plus one shared 2s", took)
		}
	})
}

// Ending the Stop ctx early cuts the drain short; without a deadline a drain
// takes as long as it needs.
func TestGroupStopContextIsTheOnlyBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := task.NewGroup(server("http", 10*time.Minute))
		start(t.Context(), g)
		begin := time.Now()
		if err := g.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
		if took := time.Since(begin); took != 10*time.Minute {
			t.Errorf("Stop took %v, want 10m", took)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(time.Second, cancel)
		var saw error
		g := task.NewGroup(task.NewFunc("http", nil, func(ctx context.Context) error {
			<-ctx.Done()
			saw = ctx.Err()
			return nil
		}))
		start(t.Context(), g)
		if err := g.Stop(ctx); !errors.Is(err, context.Canceled) || !errors.Is(saw, context.Canceled) {
			t.Errorf("Stop = %v, task saw %v, want context.Canceled for both", err, saw)
		}
	})
}

func TestGroupConcurrentStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopErr := errors.New("stop failed")
		f := server("http", 5*time.Second)
		f.StopFunc = func(context.Context) error {
			time.Sleep(5 * time.Second)
			return stopErr
		}
		g := task.NewGroup(f)
		start(t.Context(), g)

		results := make(chan error, 8)
		for range cap(results) {
			go func() { results <- g.Stop(context.Background()) }()
		}
		synctest.Wait()
		// A later caller's ctx bounds its own wait, not the teardown.
		if err := g.Stop(timeoutCtx(t, time.Second)); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("impatient Stop = %v, want DeadlineExceeded", err)
		}
		for range cap(results) {
			if err := <-results; !errors.Is(err, stopErr) {
				t.Errorf("Stop = %v, want %v", err, stopErr)
			}
		}
		ended, cancel := context.WithCancel(context.Background())
		cancel()
		if err := g.Stop(ended); !errors.Is(err, stopErr) {
			t.Errorf("Stop after the end = %v, want the same result", err)
		}
		if f.StopCount() != 1 {
			t.Errorf("task stopped %d times, want 1", f.StopCount())
		}
	})
}

func TestNestedGroup(t *testing.T) {
	t.Run("failure is reported once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bad := setup("bad")
			bad.StartErr = errors.New("boom")
			inner := server("inner", 0)
			outer := task.NewGroup(task.NewGroup(bad, inner), server("http", 0))
			err := errors.Join(outer.Start(t.Context()), outer.Stop(t.Context()))
			if err == nil || strings.Count(err.Error(), "boom") != 1 {
				t.Errorf("errors = %v, want boom once", err)
			}
			if inner.StopCount() != 1 {
				t.Error("the nested group was not stopped")
			}
		})
	})
	t.Run("stop deadline reaches nested tasks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var left time.Duration
			f := server("inner", 0)
			f.StopFunc = func(ctx context.Context) error {
				deadline, _ := ctx.Deadline()
				left = time.Until(deadline)
				return nil
			}
			g := task.NewGroup(task.NewGroup(f))
			start(t.Context(), g)
			if err := g.Stop(timeoutCtx(t, 5*time.Second)); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if left != 5*time.Second {
				t.Errorf("nested task had %v to stop, want 5s", left)
			}
		})
	})
}

func TestStagedGroupStartTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stuck := tasktest.NewFake("stuck")
		g := task.NewStagedGroupWithOptions([][]task.Task{
			{setup("fast"), stuck},
			{server("http", 0)},
		}, task.WithStartTimeout(5*time.Second), nil)
		err := g.Start(t.Context())
		if !errors.Is(err, task.ErrStartTimeout) || !strings.HasSuffix(err.Error(), "still starting: stuck") {
			t.Errorf("Start = %v, want ErrStartTimeout naming stuck only", err)
		}
		if err := g.Stop(t.Context()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
}

func TestStartTimeoutDoesNotApplyToLastStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := task.NewStagedGroupWithOptions([][]task.Task{
			{setup("db")},
			{server("http", 0)},
		}, task.WithStartTimeout(time.Second))
		done := start(t.Context(), g)
		time.Sleep(time.Hour)
		requireBlocked(t, done)
		if err := errors.Join(g.Stop(t.Context()), <-done); err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	})
}

// recorder keeps the messages of the entries it is given at one level.
type recorder struct {
	level log.Level
	mu    sync.Mutex
	msgs  []string
}

func (r *recorder) Log(_ context.Context, level log.Level, msg string, _ ...log.Attr) {
	if level == r.level {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.msgs = append(r.msgs, msg)
	}
}

func (*recorder) Sync() error                      { return nil }
func (r *recorder) With(...log.Option) log.Backend { return r }

// A long-running task in an early stage keeps the later ones from starting. That
// is logged once, and only when stages are waiting.
func TestStagedGroupWarnsAboutBlockedStages(t *testing.T) {
	original := log.With().Backend()
	t.Cleanup(func() { log.InitWithBackends(original) })

	run := func(t *testing.T, wait time.Duration, stages func() [][]task.Task) []string {
		r := &recorder{level: log.LevelWarn}
		log.InitWithBackends(r)
		synctest.Test(t, func(t *testing.T) {
			g := task.NewStagedGroup(stages()...)
			start(t.Context(), g)
			time.Sleep(wait)
			if err := g.Stop(t.Context()); err != nil {
				t.Errorf("Stop: %v", err)
			}
		})
		return r.msgs
	}
	blocked := func() [][]task.Task {
		return [][]task.Task{{setup("db"), server("tracker", 0)}, {server("http", 0)}}
	}

	if warns := run(t, 9*time.Second, blocked); len(warns) != 0 {
		t.Errorf("warnings after 9s = %q, want none", warns)
	}
	warns := run(t, time.Hour, blocked)
	if len(warns) != 1 || !strings.Contains(warns[0], "stage 0 still starting: tracker; 1 later stage(s)") {
		t.Errorf("warnings after 1h = %q, want one naming tracker", warns)
	}
	if warns := run(t, time.Hour, func() [][]task.Task {
		return [][]task.Task{{setup("db")}, {server("http", 0)}}
	}); len(warns) != 0 {
		t.Errorf("warnings with a blocking last stage = %q, want none", warns)
	}
}

// The log shows what each task takes of the shutdown timeout, also when it fails.
func TestGroupLogsStopDuration(t *testing.T) {
	original := log.With().Backend()
	t.Cleanup(func() { log.InitWithBackends(original) })
	r := &recorder{level: log.LevelInfo}
	log.InitWithBackends(r)
	synctest.Test(t, func(t *testing.T) {
		bad := task.NewFunc("bad", nil, func(context.Context) error {
			time.Sleep(time.Second)
			return errors.New("stop failed")
		})
		g := task.NewGroup(server("http", 1500*time.Millisecond), bad)
		start(t.Context(), g)
		_ = g.Stop(t.Context())
	})
	for _, want := range []string{"<task> http stopped in 1.5s", "<task> bad stopped in 1s"} {
		if !slices.Contains(r.msgs, want) {
			t.Errorf("log = %q, want %q", r.msgs, want)
		}
	}
}

// The group keeps its own copy of the stages it is given.
func TestStagedGroupCopiesStages(t *testing.T) {
	kept, other := setup("kept"), setup("other")
	stage := []task.Task{kept}
	g := task.NewStagedGroup(stage)
	stage[0] = other
	if err := errors.Join(g.Start(t.Context()), g.Stop(t.Context())); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if !kept.IsStarted() || other.IsStarted() {
		t.Error("a change to the caller's slice reached the group")
	}
}

func TestGroupRejectsInvalidTasks(t *testing.T) {
	var typedNil *task.Func
	tests := []struct {
		name string
		bad  task.Task
		want string
	}{
		{"nil", nil, "task at index 1 is nil"},
		{"typed nil", typedNil, "task at index 1 is nil"},
		{"panicking identifier", badID{}, "task at index 1: identifier panic: bad id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok := setup("ok")
			g := task.NewStagedGroup([]task.Task{ok}, []task.Task{tt.bad})
			if err := g.Start(t.Context()); err == nil || err.Error() != tt.want {
				t.Errorf("Start = %v, want %q", err, tt.want)
			}
			if ok.IsStarted() || g.IsStarted() {
				t.Error("a group with an invalid task was started")
			}
		})
	}
}

type badID struct{}

func (badID) Identifier() string          { panic("bad id") }
func (badID) Start(context.Context) error { return nil }
func (badID) Stop(context.Context) error  { return nil }

func TestGroupHonorsLifecycleContract(t *testing.T) {
	tasktest.AssertLifecycleContract(t, func() task.Task {
		return task.NewStagedGroup([]task.Task{setup("db")}, []task.Task{server("http", 0), tasktest.NewFake("loop")})
	})
}

func TestEmptyGroup(t *testing.T) {
	g := task.NewGroup()
	if err := errors.Join(g.Start(t.Context()), g.Stop(t.Context())); err != nil {
		t.Errorf("err = %v, want nil", err)
	}
	if g.Identifier() != "group" {
		t.Errorf("Identifier = %q, want group", g.Identifier())
	}
}
