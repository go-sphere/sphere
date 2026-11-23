package asynq

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-sphere/sphere/internal/redistest"
	"github.com/go-sphere/sphere/scheduler"
	sasynq "github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

func TestEnqueueHandleEndToEnd(t *testing.T) {
	s := newTestScheduler(t)
	got := make(chan string, 1)
	if err := s.Handle("email.welcome", func(_ context.Context, payload []byte) error {
		got <- string(payload)
		return nil
	}); err != nil {
		t.Fatalf("handle: %v", err)
	}
	startTestScheduler(t, s)

	id, err := s.Enqueue(context.Background(), "email.welcome", []byte("hello"))
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if id == "" {
		t.Fatalf("enqueue returned empty task id")
	}

	select {
	case payload := <-got:
		if payload != "hello" {
			t.Fatalf("payload = %q, want hello", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("task was not handled")
	}
}

// TestCronKindCollidesWithHandle checks that a cron name and an async kind that
// map to the same mux pattern are rejected as duplicates instead of panicking
// inside asynq's ServeMux.
func TestCronKindCollidesWithHandle(t *testing.T) {
	t.Run("HandleThenRegister", func(t *testing.T) {
		s := newTestScheduler(t)
		if err := s.Handle(cronKind("report"), func(context.Context, []byte) error { return nil }); err != nil {
			t.Fatalf("handle: %v", err)
		}
		err := s.Register("report", "@every 1s", func(context.Context) error { return nil })
		if !errors.Is(err, scheduler.ErrDuplicateName) {
			t.Fatalf("register colliding name error = %v, want %v", err, scheduler.ErrDuplicateName)
		}
	})

	t.Run("RegisterThenHandle", func(t *testing.T) {
		s := newTestScheduler(t)
		if err := s.Register("report", "@every 1s", func(context.Context) error { return nil }); err != nil {
			t.Fatalf("register: %v", err)
		}
		err := s.Handle(cronKind("report"), func(context.Context, []byte) error { return nil })
		if !errors.Is(err, scheduler.ErrDuplicateName) {
			t.Fatalf("handle colliding kind error = %v, want %v", err, scheduler.ErrDuplicateName)
		}
	})
}

func TestEnqueueWithDelay(t *testing.T) {
	s := newTestScheduler(t)
	got := make(chan time.Time, 1)
	if err := s.Handle("delayed", func(context.Context, []byte) error {
		got <- time.Now()
		return nil
	}); err != nil {
		t.Fatalf("handle: %v", err)
	}
	startTestScheduler(t, s)

	enqueuedAt := time.Now()
	if _, err := s.Enqueue(context.Background(), "delayed", nil, scheduler.WithDelay(250*time.Millisecond)); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	select {
	case handledAt := <-got:
		if elapsed := handledAt.Sub(enqueuedAt); elapsed < 200*time.Millisecond {
			t.Fatalf("delayed task ran after %s, want at least 200ms", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("delayed task was not handled")
	}
}

func TestEnqueueWithUniqueForMapsDuplicate(t *testing.T) {
	s := newTestScheduler(t)
	if _, err := s.Enqueue(context.Background(), "unique", nil, scheduler.WithTaskID("unique-id"), scheduler.WithUniqueFor(time.Minute)); err != nil {
		t.Fatalf("enqueue first: %v", err)
	}
	if _, err := s.Enqueue(context.Background(), "unique", nil, scheduler.WithTaskID("unique-id"), scheduler.WithUniqueFor(time.Minute)); !errors.Is(err, scheduler.ErrDuplicateName) || !errors.Is(err, sasynq.ErrDuplicateTask) {
		t.Fatalf("enqueue duplicate error = %v, want %v wrapping %v", err, scheduler.ErrDuplicateName, sasynq.ErrDuplicateTask)
	}
}

// TestEnqueueWithTaskIDConflictMapsDuplicate pins that WithTaskID behaves as
// the idempotency key it is documented to be: a conflict matches
// scheduler.ErrDuplicateName and still matches asynq.ErrTaskIDConflict.
func TestEnqueueWithTaskIDConflictMapsDuplicate(t *testing.T) {
	s := newTestScheduler(t)
	if _, err := s.Enqueue(context.Background(), "idem", nil, scheduler.WithTaskID("idem-id")); err != nil {
		t.Fatalf("enqueue first: %v", err)
	}
	if _, err := s.Enqueue(context.Background(), "idem", nil, scheduler.WithTaskID("idem-id")); !errors.Is(err, scheduler.ErrDuplicateName) || !errors.Is(err, sasynq.ErrTaskIDConflict) {
		t.Fatalf("enqueue conflict error = %v, want %v wrapping %v", err, scheduler.ErrDuplicateName, sasynq.ErrTaskIDConflict)
	}
}

func TestHandleAfterStartReturnsErrAfterStart(t *testing.T) {
	s := newTestScheduler(t)
	startTestScheduler(t, s)
	if err := s.Handle("late", func(context.Context, []byte) error { return nil }); !errors.Is(err, scheduler.ErrAfterStart) {
		t.Fatalf("handle after start error = %v, want %v", err, scheduler.ErrAfterStart)
	}
}

func TestCloseThenMethodsReturnClosed(t *testing.T) {
	s := newTestScheduler(t)
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := s.Enqueue(context.Background(), "closed", nil); !errors.Is(err, scheduler.ErrClosed) {
		t.Fatalf("enqueue after close error = %v, want %v", err, scheduler.ErrClosed)
	}
	if err := s.Handle("closed", func(context.Context, []byte) error { return nil }); !errors.Is(err, scheduler.ErrClosed) {
		t.Fatalf("handle after close error = %v, want %v", err, scheduler.ErrClosed)
	}
}

func TestWithClientDoesNotCloseRedisClient(t *testing.T) {
	client := redistest.NewTestRedisClient(t)
	s, err := NewScheduler(Config{}, WithClient(client))
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close scheduler: %v", err)
	}
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("shared redis client was closed: %v", err)
	}
}

// recordingLogger is an asynq Logger that records error-level messages.
type recordingLogger struct {
	mu     sync.Mutex
	errors []string
}

func (*recordingLogger) Debug(...any) {}
func (*recordingLogger) Info(...any)  {}
func (*recordingLogger) Warn(...any)  {}
func (l *recordingLogger) Error(args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, fmt.Sprint(args...))
}
func (l *recordingLogger) Fatal(args ...any) { l.Error(args...) }

func (l *recordingLogger) errorMessages() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.errors)
}

// TestStopDoesNotLogSharedClientCloseError pins that a clean Start/Stop logs
// no errors (asynq's scheduler used to report that it could not close the
// shared Redis client) and that the injected client stays open afterwards.
func TestStopDoesNotLogSharedClientCloseError(t *testing.T) {
	client := redistest.NewTestRedisClient(t)
	logger := &recordingLogger{}
	s, err := NewScheduler(Config{ShutdownTimeout: time.Second}, WithClient(client), WithLogger(logger))
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	if err := s.Register("tick", "@every 1h", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("register: %v", err)
	}
	startDone := make(chan error, 1)
	go func() {
		startDone <- s.Start(context.Background())
	}()
	waitFor(t, time.Second, func() bool { return s.state.Load() == stateRunning })
	if err := s.Stop(context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("start = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("start did not return after stop")
	}
	if msgs := logger.errorMessages(); len(msgs) > 0 {
		t.Fatalf("stop logged errors: %q", msgs)
	}
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("shared redis client was closed: %v", err)
	}
}

func TestNewSchedulerRequiresRedisClient(t *testing.T) {
	if _, err := NewScheduler(Config{}); err == nil {
		t.Fatalf("NewScheduler without redis client error = nil, want error")
	}
}

// TestEnqueueWithTimeoutSetsTheTaskTimeout pins that scheduler.WithTimeout
// reaches asynq. Without it every task gets asynq's 30 minute default, which
// cut off longer jobs with no way to change it.
func TestEnqueueWithTimeoutSetsTheTaskTimeout(t *testing.T) {
	client := redistest.NewTestRedisClient(t)
	s, err := NewScheduler(Config{ShutdownTimeout: time.Second}, WithClient(client))
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	inspector := sasynq.NewInspectorFromRedisClient(client)
	t.Cleanup(func() { _ = inspector.Close() })

	for name, tc := range map[string]struct {
		opts []scheduler.EnqueueOption
		want time.Duration
	}{
		"explicit": {[]scheduler.EnqueueOption{scheduler.WithTimeout(2 * time.Hour)}, 2 * time.Hour},
		"default":  {nil, 30 * time.Minute},
	} {
		id, err := s.Enqueue(context.Background(), "t-"+name, nil, tc.opts...)
		if err != nil {
			t.Fatalf("%s: enqueue: %v", name, err)
		}
		info, err := inspector.GetTaskInfo("default", id)
		if err != nil {
			t.Fatalf("%s: GetTaskInfo: %v", name, err)
		}
		if info.Timeout != tc.want {
			t.Errorf("%s: task timeout = %v, want %v", name, info.Timeout, tc.want)
		}
	}
}

// TestWithJobTimeoutAppliesToPeriodicJobs pins that a periodic job is enqueued
// with the limit WithJobTimeout sets.
func TestWithJobTimeoutAppliesToPeriodicJobs(t *testing.T) {
	client := redistest.NewTestRedisClient(t)
	s, err := NewScheduler(Config{ShutdownTimeout: time.Second}, WithClient(client), WithJobTimeout(3*time.Hour))
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	remaining := make(chan time.Duration, 1)
	if err := s.Register("slow-report", "@every 1s", func(ctx context.Context) error {
		if deadline, ok := ctx.Deadline(); ok {
			select {
			case remaining <- time.Until(deadline):
			default:
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	startTestScheduler(t, s)

	select {
	case got := <-remaining:
		if got <= 2*time.Hour+55*time.Minute || got > 3*time.Hour {
			t.Fatalf("periodic job context allows %v, want about 3h", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the periodic job never ran with a deadline on its context")
	}
}

func TestWithMaxRetryRetriesFailures(t *testing.T) {
	client := redistest.NewTestRedisClient(t)
	s, err := NewScheduler(Config{
		ShutdownTimeout: time.Second,
	}, WithClient(client), WithServerConfig(func(cfg *sasynq.Config) {
		cfg.TaskCheckInterval = 50 * time.Millisecond
		cfg.DelayedTaskCheckInterval = 50 * time.Millisecond
		cfg.RetryDelayFunc = func(int, error, *sasynq.Task) time.Duration {
			return 50 * time.Millisecond
		}
	}))
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var calls atomic.Int32
	if err := s.Handle("retry", func(context.Context, []byte) error {
		calls.Add(1)
		return errors.New("boom")
	}); err != nil {
		t.Fatalf("handle: %v", err)
	}
	startTestScheduler(t, s)

	if _, err := s.Enqueue(context.Background(), "retry", nil, scheduler.WithMaxRetry(2)); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	waitFor(t, 10*time.Second, func() bool { return calls.Load() >= 3 })

	inspector := sasynq.NewInspectorFromRedisClient(client)
	t.Cleanup(func() { _ = inspector.Close() })
	waitFor(t, 3*time.Second, func() bool {
		tasks, err := inspector.ListArchivedTasks("default")
		if err != nil {
			return false
		}
		for _, task := range tasks {
			if task.Type == "retry" && task.Retried == 2 {
				return true
			}
		}
		return false
	})
}

func newTestScheduler(t *testing.T) *Scheduler {
	t.Helper()
	client := redistest.NewTestRedisClient(t)
	s, err := NewScheduler(Config{
		ShutdownTimeout: time.Second,
	}, WithClient(client), WithServerConfig(func(cfg *sasynq.Config) {
		cfg.TaskCheckInterval = 50 * time.Millisecond
		cfg.DelayedTaskCheckInterval = 50 * time.Millisecond
		cfg.RetryDelayFunc = func(int, error, *sasynq.Task) time.Duration {
			return 50 * time.Millisecond
		}
	}))
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func startTestScheduler(t *testing.T, s *Scheduler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.Start(ctx)
	}()
	waitFor(t, time.Second, func() bool { return s.state.Load() == stateRunning })
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		_ = s.Stop(stopCtx)
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("start returned: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("scheduler did not stop")
		}
	})
}

func waitFor(tb testing.TB, timeout time.Duration, ok func() bool) {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	tb.Fatalf("condition not met within %s", timeout)
}

// TestUnregisteredKindIsNotPrefixRouted pins that routing is by exact kind.
//
// asynq's ServeMux falls back to longest-prefix matching when no pattern matches
// exactly. Resolving the handler from the matched pattern therefore delivered an
// unregistered kind to whichever registered kind happened to be a prefix of it,
// handing that handler a payload it was never meant to decode. Hierarchical
// names are the documented style, so versioning or subdividing a kind walked
// straight into it.
func TestUnregisteredKindIsNotPrefixRouted(t *testing.T) {
	s := newTestScheduler(t)
	delivered := make(chan []byte, 1)
	if err := s.Handle("user.email", func(_ context.Context, payload []byte) error {
		delivered <- payload
		return nil
	}); err != nil {
		t.Fatalf("handle: %v", err)
	}
	startTestScheduler(t, s)

	if _, err := s.Enqueue(context.Background(), "user.email.welcome.v2", []byte("v2 payload")); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	select {
	case payload := <-delivered:
		t.Fatalf("unregistered kind was routed to the \"user.email\" handler with payload %q", payload)
	case <-time.After(1500 * time.Millisecond):
		// The task must not reach the prefix handler.
	}

	// The exact kind still routes normally.
	if _, err := s.Enqueue(context.Background(), "user.email", []byte("exact")); err != nil {
		t.Fatalf("enqueue exact: %v", err)
	}
	select {
	case payload := <-delivered:
		if string(payload) != "exact" {
			t.Fatalf("payload = %q, want exact", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the exactly matching kind was not handled")
	}
}

// TestHandleRejectsEmptyKind pins that a kind read from configuration cannot
// take the process down. asynq's ServeMux panics on a blank pattern, and Handle
// runs inside the application builder, so the panic surfaced as a startup crash
// instead of the error the nil-handler check already returns.
func TestHandleRejectsEmptyKind(t *testing.T) {
	for _, kind := range []string{"", "   ", "\t"} {
		s := newTestScheduler(t)
		if err := s.Handle(kind, func(context.Context, []byte) error { return nil }); err == nil {
			t.Fatalf("Handle(%q) = nil, want an error", kind)
		}
	}
}

// stallProxy forwards TCP traffic to a backend until freeze is called; from
// then on bytes are read but held back, so a client blocks on I/O exactly as
// it does against an unresponsive Redis. thaw releases the held bytes.
type stallProxy struct {
	ln      net.Listener
	backend string

	mu     sync.Mutex
	gate   chan struct{} // non-nil while frozen; closed by thaw
	conns  []net.Conn
	closed bool
}

func newStallProxy(t *testing.T, backend string) *stallProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	p := &stallProxy{ln: ln, backend: backend}
	go p.serve()
	t.Cleanup(p.close)
	return p
}

func (p *stallProxy) addr() string { return p.ln.Addr().String() }

func (p *stallProxy) serve() {
	for {
		front, err := p.ln.Accept()
		if err != nil {
			return
		}
		back, err := net.Dial("tcp", p.backend)
		if err != nil {
			_ = front.Close()
			continue
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = front.Close()
			_ = back.Close()
			return
		}
		p.conns = append(p.conns, front, back)
		p.mu.Unlock()
		go p.pump(front, back)
		go p.pump(back, front)
	}
}

func (p *stallProxy) pump(src, dst net.Conn) {
	buf := make([]byte, 4096)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			p.mu.Lock()
			gate := p.gate
			p.mu.Unlock()
			if gate != nil {
				<-gate
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *stallProxy) freeze() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gate == nil {
		p.gate = make(chan struct{})
	}
}

func (p *stallProxy) thaw() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gate != nil {
		close(p.gate)
		p.gate = nil
	}
}

func (p *stallProxy) close() {
	p.thaw()
	_ = p.ln.Close()
	p.mu.Lock()
	p.closed = true
	conns := p.conns
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// TestStopHonoursContextWhileRedisStalls pins that Stop returns by its ctx
// deadline when the shutdown of the asynq pieces is blocked on Redis I/O, that
// the scheduler's lock is not held across that drain, and that the drain still
// completes once Redis answers again.
func TestStopHonoursContextWhileRedisStalls(t *testing.T) {
	mini := miniredis.RunT(t)
	proxy := newStallProxy(t, mini.Addr())
	client := redis.NewClient(&redis.Options{
		Addr:        proxy.addr(),
		ReadTimeout: 10 * time.Second,
		MaxRetries:  -1,
	})
	t.Cleanup(func() { _ = client.Close() })

	s, err := NewScheduler(Config{ShutdownTimeout: time.Second}, WithClient(client), WithServerConfig(func(cfg *sasynq.Config) {
		cfg.TaskCheckInterval = 20 * time.Millisecond
	}))
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	// Runs before the client is closed, so a failed run still drains asynq
	// before its subscriber loses the connection.
	t.Cleanup(func() {
		proxy.thaw()
		_ = s.Stop(context.Background())
	})
	if err := s.Register("tick", "@every 1h", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("register: %v", err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- s.Start(context.Background()) }()
	waitFor(t, time.Second, func() bool { return s.state.Load() == stateRunning })
	// Let the processor settle into its polling loop so a Dequeue is in flight
	// when the connection stalls.
	time.Sleep(100 * time.Millisecond)

	proxy.freeze()
	time.Sleep(100 * time.Millisecond)

	const budget = 200 * time.Millisecond
	const slack = 2 * time.Second
	stopCtx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	begin := time.Now()
	stopErr := make(chan error, 1)
	go func() { stopErr <- s.Stop(stopCtx) }()

	select {
	case err := <-stopErr:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(begin); elapsed > slack {
			t.Fatalf("Stop returned after %s, want within %s of a %s budget", elapsed, slack, budget)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not honour its context while Redis stalled")
	}

	// The lock must be free while the drain is still in progress.
	for name, call := range map[string]func() error{
		"Register":   func() error { return s.Register("late", "@every 1h", func(context.Context) error { return nil }) },
		"Unregister": func() error { return s.Unregister("tick") },
		"Handle":     func() error { return s.Handle("late", func(context.Context, []byte) error { return nil }) },
		"Stop": func() error {
			c, f := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer f()
			return s.Stop(c)
		},
	} {
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, scheduler.ErrAfterStart) && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s = %v", name, err)
			}
		case <-time.After(slack):
			t.Fatalf("%s blocked while the drain was in progress", name)
		}
	}

	// Redis recovers: the single background drain finishes and Stop reports it.
	proxy.thaw()
	if err := s.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after recovery: %v", err)
	}
	if got := s.state.Load(); got != stateClosed {
		t.Fatalf("state = %d, want closed", got)
	}
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("Start returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after Stop")
	}
}

// shutdownPanicLogger panics on cron's shutdown message and records the
// messages that show the later teardown steps ran.
type shutdownPanicLogger struct {
	mu   sync.Mutex
	seen []string
}

func (l *shutdownPanicLogger) record(args []any) string {
	msg := fmt.Sprint(args...)
	l.mu.Lock()
	l.seen = append(l.seen, msg)
	l.mu.Unlock()
	return msg
}

func (l *shutdownPanicLogger) index(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Index(l.seen, msg)
}

func (l *shutdownPanicLogger) saw(msg string) bool { return l.index(msg) >= 0 }

func (l *shutdownPanicLogger) Debug(args ...any) { l.record(args) }
func (l *shutdownPanicLogger) Info(args ...any) {
	if l.record(args) == "Scheduler shutting down" {
		panic("logger exploded")
	}
}
func (l *shutdownPanicLogger) Warn(args ...any)  { l.record(args) }
func (l *shutdownPanicLogger) Error(args ...any) { l.record(args) }
func (l *shutdownPanicLogger) Fatal(args ...any) { l.record(args) }

// TestStopReportsTeardownPanic pins that a panic in a shutdown step is returned
// by Stop rather than reported as a clean drain, and that the steps after it
// still run so the server is not left using the Redis client.
func TestStopReportsTeardownPanic(t *testing.T) {
	logger := &shutdownPanicLogger{}
	client := redistest.NewTestRedisClient(t)
	s, err := NewScheduler(Config{ShutdownTimeout: time.Second}, WithClient(client), WithLogger(logger))
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	startTestScheduler(t, s)

	err = s.Stop(context.Background())
	if err == nil || !strings.Contains(err.Error(), "logger exploded") {
		t.Fatalf("Stop = %v, want the teardown panic", err)
	}
	if !logger.saw("Starting graceful shutdown") {
		t.Fatal("server.Shutdown did not run after the cron step panicked")
	}
	// The server stops pulling tasks before cron shutdown can stall on Redis.
	if stopped, cron := logger.index("Processor stopped"), logger.index("Scheduler shutting down"); stopped < 0 || stopped > cron {
		t.Fatalf("processor stopped at %d, cron shutdown at %d; want the processor first", stopped, cron)
	}
	if got := s.state.Load(); got == stateClosed {
		t.Fatal("state = closed after a failed teardown")
	}
	if again := s.Stop(context.Background()); again == nil || again.Error() != err.Error() {
		t.Fatalf("second Stop = %v, want the same error %v", again, err)
	}
}

func TestConfigQueuesValidationCloneAndBlankEnqueueKind(t *testing.T) {
	client := redistest.NewTestRedisClient(t)

	for _, bad := range []Config{
		{Queues: map[string]int{"critical": 2}},
		{Queues: map[string]int{"default": 0}},
		{Queues: map[string]int{"default": 1, "low": -1}},
		{Queues: map[string]int{"default": 1, "  ": 2}},
	} {
		if _, err := NewScheduler(bad, WithClient(client)); err == nil {
			t.Fatalf("NewScheduler(%+v) succeeded, want validation error", bad.Queues)
		}
	}

	callerQueues := map[string]int{"default": 2}
	var seenServerQueues map[string]int
	s, err := NewScheduler(Config{Queues: callerQueues}, WithClient(client), WithServerConfig(func(cfg *sasynq.Config) {
		seenServerQueues = cfg.Queues
		cfg.TaskCheckInterval = 50 * time.Millisecond
	}))
	if err != nil {
		t.Fatalf("NewScheduler(valid): %v", err)
	}
	defer func() { _ = s.Close() }()
	callerQueues["default"] = 0
	if got := seenServerQueues["default"]; got != 2 {
		t.Fatalf("mutating caller Queues changed server Queues to %d, want 2", got)
	}

	for _, kind := range []string{"", "   ", "\t\n"} {
		if _, err := s.Enqueue(context.Background(), kind, nil); err == nil {
			t.Fatalf("Enqueue(%q) succeeded, want empty task kind error", kind)
		}
	}
}

func TestNewSchedulerValidatesServerConfigAndContextPropagation(t *testing.T) {
	client := redistest.NewTestRedisClient(t)

	for _, opt := range []Option{
		WithLogLevel(sasynq.LogLevel(-1)),
		WithLogLevel(sasynq.LogLevel(99)),
		WithServerConfig(func(cfg *sasynq.Config) { cfg.GroupGracePeriod = 500 * time.Millisecond }),
		WithServerConfig(func(cfg *sasynq.Config) { cfg.Queues = map[string]int{"other": 1} }),
	} {
		if _, err := NewScheduler(Config{}, WithClient(client), opt); err == nil {
			t.Fatal("NewScheduler with invalid option/server config succeeded, want error")
		}
	}

	s, err := NewScheduler(Config{ShutdownTimeout: time.Second}, WithClient(client), WithServerConfig(func(cfg *sasynq.Config) {
		cfg.TaskCheckInterval = 50 * time.Millisecond
	}))
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Enqueue(cancelled, "any", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Enqueue(canceled) = %v, want context.Canceled", err)
	}

	type ctxKey struct{}
	gotVal := make(chan string, 1)
	if err := s.Handle("ctx.check", func(ctx context.Context, _ []byte) error {
		v, _ := ctx.Value(ctxKey{}).(string)
		gotVal <- v
		return nil
	}); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	startCtx := context.WithValue(context.Background(), ctxKey{}, "trace-42")
	runCtx, runCancel := context.WithCancel(startCtx)
	defer runCancel()
	startDone := make(chan error, 1)
	go func() { startDone <- s.Start(runCtx) }()
	waitFor(t, time.Second, func() bool { return s.state.Load() == stateRunning })

	if _, err := s.Enqueue(context.Background(), "ctx.check", nil); err != nil {
		t.Fatalf("Enqueue ctx.check: %v", err)
	}
	select {
	case v := <-gotVal:
		if v != "trace-42" {
			t.Fatalf("handler ctx value = %q, want trace-42", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ctx.check task did not run")
	}

	if err := s.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	// Deterministic Stop(expiredCtx) when stopDone is already closed.
	drainedStopDone := make(chan struct{})
	close(drainedStopDone)
	s2, err := NewScheduler(Config{}, WithClient(client))
	if err != nil {
		t.Fatal(err)
	}
	s2.state.Store(stateStopping)
	s2.stopDone = drainedStopDone
	if err := s2.Stop(cancelled); err != nil {
		t.Fatalf("Stop(expired) when already drained = %v, want nil", err)
	}
}

func TestEnqueueWithMaxRetryZeroDisablesRetries(t *testing.T) {
	client := redistest.NewTestRedisClient(t)
	s, err := NewScheduler(Config{
		ShutdownTimeout: time.Second,
	}, WithClient(client), WithServerConfig(func(cfg *sasynq.Config) {
		cfg.TaskCheckInterval = 50 * time.Millisecond
		cfg.DelayedTaskCheckInterval = 50 * time.Millisecond
		cfg.RetryDelayFunc = func(int, error, *sasynq.Task) time.Duration {
			return 50 * time.Millisecond
		}
	}))
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var calls atomic.Int32
	if err := s.Handle("no-retry", func(context.Context, []byte) error {
		calls.Add(1)
		return errors.New("boom")
	}); err != nil {
		t.Fatalf("handle: %v", err)
	}
	startTestScheduler(t, s)

	if _, err := s.Enqueue(context.Background(), "no-retry", nil, scheduler.WithMaxRetry(0)); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	inspector := sasynq.NewInspectorFromRedisClient(client)
	t.Cleanup(func() { _ = inspector.Close() })
	waitFor(t, 5*time.Second, func() bool {
		tasks, err := inspector.ListArchivedTasks("default")
		if err != nil {
			return false
		}
		for _, task := range tasks {
			if task.Type == "no-retry" {
				return task.Retried == 0
			}
		}
		return false
	})
	time.Sleep(150 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1 with WithMaxRetry(0)", got)
	}
}
