package safe

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sphere/sphere/log"
)

// TestMain silences the global logger so the panic-recovery tests, which
// deliberately panic, do not spray stack traces over the test output.
func TestMain(m *testing.M) {
	log.InitWithBackends(log.NewNopBackend())
	m.Run()
}

// TestRunRecoversPanics pins the core promise of the package: a panic in the
// wrapped function is contained and the caller keeps running.
func TestRunRecoversPanics(t *testing.T) {
	ran := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panic escaped Run: %v", r)
			}
		}()
		Run(func() {
			ran = true
			panic("boom")
		})
	}()
	if !ran {
		t.Fatal("the wrapped function did not run")
	}
}

// recordingBackend keeps the attrs of every entry written to it.
type recordingBackend struct {
	mu      sync.Mutex
	entries []map[string]string
}

func (b *recordingBackend) Log(_ context.Context, level log.Level, _ string, attrs ...log.Attr) {
	entry := map[string]string{"level": fmt.Sprint(level)}
	for _, a := range attrs {
		entry[a.Key] = a.Value.String()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = append(b.entries, entry)
}
func (b *recordingBackend) Sync() error                    { return nil }
func (b *recordingBackend) With(...log.Option) log.Backend { return b }

// TestRecoverLogsPanics pins that a swallowed panic leaves a trace: an Error
// entry with the value and the stack of the panic site. One raised by an onError
// callback gets its own.
func TestRecoverLogsPanics(t *testing.T) {
	backend := &recordingBackend{}
	log.InitWithBackends(backend)
	t.Cleanup(func() { log.InitWithBackends(log.NewNopBackend()) })

	func() {
		defer Recover(func(any) { panic("in callback") })
		panic("boom")
	}()

	if len(backend.entries) != 2 {
		t.Fatalf("logged %d entries, want 2: %v", len(backend.entries), backend.entries)
	}
	for i, want := range []string{"boom", "in callback"} {
		got := backend.entries[i]
		if got["error"] != want || got["level"] != fmt.Sprint(log.LevelError) || !strings.Contains(got["stack"], "TestRecoverLogsPanics") {
			t.Errorf("entry %d = %v, want an error entry for %q with its stack", i, got, want)
		}
	}
}

// TestRunWithoutPanic pins that wrapping a clean function changes nothing.
func TestRunWithoutPanic(t *testing.T) {
	ran := false
	Run(func() { ran = true })
	if !ran {
		t.Fatal("the wrapped function did not run")
	}
}

// TestRecoverReportsPanicValue pins that a custom handler receives the original
// panic value, and that a clean return never invokes it.
func TestRecoverReportsPanicValue(t *testing.T) {
	t.Run("panic value is forwarded", func(t *testing.T) {
		var got any
		func() {
			defer Recover(func(err any) { got = err })
			panic("the value")
		}()
		if got != "the value" {
			t.Fatalf("handler got %v, want the panic value", got)
		}
	})

	t.Run("no panic calls no handler", func(t *testing.T) {
		called := false
		func() {
			defer Recover(func(any) { called = true })
		}()
		if called {
			t.Fatal("handler was called without a panic")
		}
	})
}

// TestGoRecoversGoroutinePanics pins that a panic on a goroutine started through
// Go cannot take the process down. The deferred send only runs during panic
// unwinding, so observing it proves the panic both happened and was contained:
// an uncontained panic in a goroutine terminates the whole process and the test
// run with it.
func TestGoRecoversGoroutinePanics(t *testing.T) {
	var ran atomic.Bool
	done := make(chan struct{})

	Go(func() {
		defer close(done)
		ran.Store(true)
		panic("background boom")
	})

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the goroutine never completed")
	}
	if !ran.Load() {
		t.Fatal("the goroutine body did not run")
	}
}

// TestRecover_MultipleCallbacks tests that all callbacks passed to Recover are invoked in order.
func TestRecover_MultipleCallbacks(t *testing.T) {
	var results []string
	func() {
		defer Recover(
			func(err any) { results = append(results, "first:"+err.(string)) },
			func(err any) { results = append(results, "second:"+err.(string)) },
			func(err any) { results = append(results, "third:"+err.(string)) },
		)
		panic("multi")
	}()

	if len(results) != 3 {
		t.Fatalf("expected 3 callback invocations, got %d", len(results))
	}
	if results[0] != "first:multi" || results[1] != "second:multi" || results[2] != "third:multi" {
		t.Fatalf("unexpected callback results: %v", results)
	}
}

// TestLogRecovered directly executes LogRecovered to verify structured format logging without panic.
func TestLogRecovered(t *testing.T) {
	// Should not panic
	LogRecovered("test_module", "something broke")
}

// TestSafeStress_ConcurrentRecoverCallbacks tests safe.Recover with multiple handlers under load.
func TestSafeStress_ConcurrentRecoverCallbacks(t *testing.T) {
	const count = 16
	var wg sync.WaitGroup

	var totalCallbacks atomic.Int64

	for val := range count {
		wg.Go(func() {
			defer Recover(
				func(err any) {
					totalCallbacks.Add(1)
				},
				func(err any) {
					totalCallbacks.Add(1)
				},
				func(err any) {
					totalCallbacks.Add(1)
				},
			)
			panic(fmt.Sprintf("panic-val-%d", val))
		})
	}

	wg.Wait()

	if totalCallbacks.Load() != int64(count*3) {
		t.Fatalf("expected %d callbacks invoked, got %d", count*3, totalCallbacks.Load())
	}
}

func TestSafeNilGuards(t *testing.T) {
	Run(nil)
	Go(nil)
	called := false
	func() {
		defer Recover(nil, func(any) { called = true }, nil)
		panic("boom")
	}()
	if !called {
		t.Fatal("non-nil callback in Recover was not called")
	}

	var secondCalled bool
	func() {
		defer Recover(
			func(any) { panic("callback panic") },
			func(any) { secondCalled = true },
		)
		panic("outer panic")
	}()
	if !secondCalled {
		t.Fatal("panicking onError callback aborted subsequent Recover callbacks")
	}
}
