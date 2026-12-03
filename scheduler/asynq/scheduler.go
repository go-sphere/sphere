package asynq

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sphere/sphere/core/safe"
	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/scheduler"
	sasynq "github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

const (
	defaultQueue = "default"
)

const (
	stateInit int32 = iota
	stateRunning
	stateStopping
	stateClosed
)

// Config configures the asynq worker and periodic scheduler.
//
// Queues must include "default"; periodic tasks are enqueued there. An empty
// map becomes {"default": 1}. Concurrency defaults to runtime.NumCPU.
// ShutdownTimeout defaults to 30s. Timezone is the cron location; empty uses
// time.Local.
type Config struct {
	Concurrency     int            `json:"concurrency" yaml:"concurrency"`
	Queues          map[string]int `json:"queues" yaml:"queues"`
	StrictPriority  bool           `json:"strict_priority" yaml:"strict_priority"`
	ShutdownTimeout time.Duration  `json:"shutdown_timeout" yaml:"shutdown_timeout"`
	Timezone        string         `json:"timezone" yaml:"timezone"`
}

// Scheduler is a scheduler.Scheduler backed by hibiken/asynq. It also
// implements task.Task. WithClient is required; the Redis client is never
// closed here. Create it with NewScheduler; the zero value is not usable.
// Methods are safe for concurrent use.
type Scheduler struct {
	client *sasynq.Client
	server *sasynq.Server
	mux    *sasynq.ServeMux
	cron   *sasynq.Scheduler

	mu       sync.Mutex
	handlers map[string]scheduler.PayloadHandlerFunc
	// cronFuncs holds the periodic handlers keyed by their generated task kind,
	// mirroring cronIDs (which is keyed by the user-facing name).
	cronFuncs map[string]scheduler.HandlerFunc
	// mounted records the kinds already attached to the ServeMux. asynq's mux
	// panics on a duplicate pattern and cannot detach a handler, so each kind is
	// mounted at most once for the lifetime of the scheduler.
	mounted map[string]struct{}
	cronIDs map[string]string
	// jobTimeout is the run limit of periodic jobs; zero leaves asynq's default.
	jobTimeout time.Duration
	state      atomic.Int32
	stopped    atomic.Bool
	handlerCtx atomic.Pointer[context.Context]
	cancel     context.CancelFunc
	stopDone   <-chan struct{}
	// stopErr is the teardown outcome; it is written before stopDone is closed
	// and read only after receiving from it.
	stopErr error
	// stopPending records a Stop that arrived before Start; Start then returns
	// nil without starting the runtime.
	stopPending bool
}

// NewScheduler builds a Scheduler after applying Config defaults. It returns
// an error when WithClient was not supplied, when Queues does not include
// "default" or contains a non-positive priority or blank queue name, when
// LogLevel or GroupGracePeriod is invalid, or when Timezone cannot be loaded.
// Nil options are ignored. It does not contact Redis. The injected Redis client
// is not closed by Close.
func NewScheduler(conf Config, opts ...Option) (*Scheduler, error) {
	conf = applyDefaults(conf)
	if err := validateQueues(conf.Queues); err != nil {
		return nil, err
	}

	applied := options{
		logger:   sphereLogAdapter{},
		logLevel: sasynq.InfoLevel,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&applied)
		}
	}

	sched := &Scheduler{
		mux:        sasynq.NewServeMux(),
		handlers:   make(map[string]scheduler.PayloadHandlerFunc),
		cronFuncs:  make(map[string]scheduler.HandlerFunc),
		mounted:    make(map[string]struct{}),
		cronIDs:    make(map[string]string),
		jobTimeout: applied.jobTimeout,
	}

	client, server, cron, err := newAsynqRuntime(conf, applied, &sched.handlerCtx)
	if err != nil {
		return nil, err
	}
	sched.client = client
	sched.server = server
	sched.cron = cron
	return sched, nil
}

func newAsynqRuntime(cfg Config, applied options, baseCtxStore *atomic.Pointer[context.Context]) (*sasynq.Client, *sasynq.Server, *sasynq.Scheduler, error) {
	if applied.client == nil {
		return nil, nil, nil, errors.New("scheduler/asynq: redis client is required")
	}

	serverCfg := sasynq.Config{
		Concurrency:     cfg.Concurrency,
		Queues:          maps.Clone(cfg.Queues),
		StrictPriority:  cfg.StrictPriority,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          applied.logger,
		LogLevel:        applied.logLevel,
		ErrorHandler:    applied.errorHandler,
	}
	for _, fn := range applied.serverConfig {
		fn(&serverCfg)
	}
	if serverCfg.BaseContext == nil {
		serverCfg.BaseContext = func() context.Context {
			if ptr := baseCtxStore.Load(); ptr != nil {
				return *ptr
			}
			return context.Background()
		}
	}
	if err := validateQueues(serverCfg.Queues); err != nil {
		return nil, nil, nil, err
	}
	if err := validateLogLevel(serverCfg.LogLevel); err != nil {
		return nil, nil, nil, err
	}
	if err := validateLogLevel(applied.logLevel); err != nil {
		return nil, nil, nil, err
	}
	if serverCfg.GroupGracePeriod != 0 && serverCfg.GroupGracePeriod < time.Second {
		return nil, nil, nil, fmt.Errorf("scheduler/asynq: group grace period must be 0 or >= 1s, got %s", serverCfg.GroupGracePeriod)
	}

	location := time.Local
	if cfg.Timezone != "" {
		loc, err := time.LoadLocation(cfg.Timezone)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("scheduler/asynq: load timezone: %w", err)
		}
		location = loc
	}

	schedulerOpts := &sasynq.SchedulerOpts{
		Location: location,
		Logger:   applied.logger,
		LogLevel: applied.logLevel,
	}

	return sasynq.NewClientFromRedisClient(applied.client),
		sasynq.NewServerFromRedisClient(applied.client, serverCfg),
		sasynq.NewScheduler(sharedRedisConnOpt{client: applied.client}, schedulerOpts),
		nil
}

func validateQueues(queues map[string]int) error {
	if _, ok := queues[defaultQueue]; !ok {
		return fmt.Errorf("scheduler/asynq: queues must include %q for periodic tasks", defaultQueue)
	}
	for name, prio := range queues {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("scheduler/asynq: queue name must not be empty")
		}
		if prio <= 0 {
			return fmt.Errorf("scheduler/asynq: queue %q priority must be positive, got %d", name, prio)
		}
	}
	return nil
}

func validateLogLevel(level sasynq.LogLevel) error {
	if level == 0 {
		return nil
	}
	if level < sasynq.DebugLevel || level > sasynq.FatalLevel {
		return fmt.Errorf("scheduler/asynq: invalid log level %d", level)
	}
	return nil
}

// sharedRedisConnOpt hands asynq's Scheduler a client it may close. asynq's
// NewSchedulerFromRedisClient marks the connection shared and then, on every
// Shutdown, still tries to close it and logs the refusal at error level.
// Treating the connection as owned lets that Close succeed, while
// sharedRedisClient keeps it from reaching the caller's client.
type sharedRedisConnOpt struct {
	client *redis.Client
}

func (o sharedRedisConnOpt) MakeRedisClient() any {
	return sharedRedisClient{UniversalClient: o.client}
}

// sharedRedisClient is the injected client with Close disabled; the caller
// owns the connection pool (see WithClient).
type sharedRedisClient struct {
	redis.UniversalClient
}

func (sharedRedisClient) Close() error {
	return nil
}

// Identifier returns "scheduler/asynq".
func (s *Scheduler) Identifier() string {
	return "scheduler/asynq"
}

// Register schedules a periodic job named name with cron spec. The job is
// stored under mux kind scheduler.cron:<name> and enqueued on the "default"
// queue with no retries. Each tick enqueues a task whether or not the previous
// run has finished, so runs of one job can overlap, and each run's context is
// cancelled after asynq's default 30 minutes unless WithJobTimeout sets another
// limit. Duplicate names and collisions with Handle kinds
// return scheduler.ErrDuplicateName; Register after Start returns
// scheduler.ErrAfterStart and after Close scheduler.ErrClosed. A nil handler
// or an invalid spec is rejected with an error.
func (s *Scheduler) Register(name, spec string, handler scheduler.HandlerFunc) error {
	if handler == nil {
		return fmt.Errorf("scheduler/asynq: nil handler")
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("scheduler/asynq: empty job name")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch s.state.Load() {
	case stateClosed:
		return scheduler.ErrClosed
	case stateInit:
	default:
		return scheduler.ErrAfterStart
	}
	if _, ok := s.cronIDs[name]; ok {
		return scheduler.ErrDuplicateName
	}

	kind := cronKind(name)
	// A cron name and an async kind share one mux pattern, so a collision between
	// the two must be rejected rather than silently shadowing one of them.
	if _, ok := s.handlers[kind]; ok {
		return scheduler.ErrDuplicateName
	}

	jobOpts := []sasynq.Option{sasynq.MaxRetry(0)}
	if s.jobTimeout > 0 {
		jobOpts = append(jobOpts, sasynq.Timeout(s.jobTimeout))
	}
	entryID, err := s.cron.Register(spec, sasynq.NewTask(kind, nil), jobOpts...)
	if err != nil {
		return err
	}
	s.cronFuncs[kind] = scheduler.RecoverHandler(handler)
	s.cronIDs[name] = entryID
	s.mount(kind)
	return nil
}

// Unregister drops the periodic job named name. An unknown name is a no-op.
// The ServeMux entry is left mounted; the kind is inert until registered again.
// It returns scheduler.ErrClosed after Close or once a Stop's drain has
// finished.
func (s *Scheduler) Unregister(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.state.Load() == stateClosed {
		return scheduler.ErrClosed
	}
	entryID, ok := s.cronIDs[name]
	if !ok {
		return nil
	}
	if err := s.cron.Unregister(entryID); err != nil {
		return err
	}
	delete(s.cronIDs, name)
	// The mux entry for this kind intentionally stays mounted (asynq cannot
	// detach it); dropping the handler is what makes the kind inert, and it
	// allows the same name to be registered again later.
	delete(s.cronFuncs, cronKind(name))
	return nil
}

// Handle binds handler to an exact task kind. asynq prefix matching is not
// used: user.email does not receive user.email.welcome. A nil handler or
// blank kind is an error; a duplicate kind (including a Register kind) returns
// scheduler.ErrDuplicateName; Handle after Start returns
// scheduler.ErrAfterStart and after Close scheduler.ErrClosed. Unregistered
// kinds error at dispatch so asynq retries or archives. A handler panic is
// recovered and reported to asynq as an error.
func (s *Scheduler) Handle(kind string, handler scheduler.PayloadHandlerFunc) error {
	if handler == nil {
		return fmt.Errorf("scheduler/asynq: nil handler")
	}
	// asynq's ServeMux panics on an empty or blank pattern. A kind read from
	// configuration can easily be empty, and this runs inside the application
	// builder, so the panic takes the process down at startup instead of
	// reporting a configuration error the way the nil-handler check does.
	if strings.TrimSpace(kind) == "" {
		return fmt.Errorf("scheduler/asynq: empty task kind")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch s.state.Load() {
	case stateClosed:
		return scheduler.ErrClosed
	case stateInit:
	default:
		return scheduler.ErrAfterStart
	}
	if _, ok := s.handlers[kind]; ok {
		return scheduler.ErrDuplicateName
	}
	if _, ok := s.cronFuncs[kind]; ok {
		return scheduler.ErrDuplicateName
	}

	s.handlers[kind] = scheduler.RecoverPayloadHandler(handler)
	s.mount(kind)
	return nil
}

// mount attaches a dispatcher for kind to the ServeMux exactly once. asynq's
// ServeMux panics on a duplicate pattern and provides no way to detach a
// handler, so the mux entry must outlive individual Register/Unregister calls
// and the dispatcher resolves the currently bound handler at delivery time.
// Callers must hold s.mu.
func (s *Scheduler) mount(kind string) {
	if _, ok := s.mounted[kind]; ok {
		return
	}
	s.mounted[kind] = struct{}{}
	s.mux.HandleFunc(kind, func(ctx context.Context, task *sasynq.Task) error {
		return s.dispatch(ctx, task)
	})
}

// dispatch runs the handler bound to the task's own kind.
//
// It resolves the handler from task.Type() rather than from the pattern the mux
// matched, because asynq's ServeMux falls back to longest-prefix matching when
// no pattern matches exactly: keyed on the pattern, an unregistered
// "user.email.welcome.v2" would land in the handler for "user.email". The
// Consumer contract routes by exact kind.
func (s *Scheduler) dispatch(ctx context.Context, task *sasynq.Task) error {
	kind := task.Type()

	s.mu.Lock()
	cronHandler := s.cronFuncs[kind]
	payloadHandler := s.handlers[kind]
	s.mu.Unlock()

	switch {
	case cronHandler != nil:
		return cronHandler(ctx)
	case payloadHandler != nil:
		return payloadHandler(ctx, task.Payload())
	default:
		// Nothing is bound to this kind: either it was unregistered while the
		// task sat in the queue, or the mux prefix-matched a kind that was never
		// registered at all. Report it so asynq applies its normal failure
		// handling (retry, then archive) instead of acknowledging a task no one
		// processed, which erased it with no trace beyond a log line.
		return fmt.Errorf("scheduler/asynq: no handler registered for kind %q", kind)
	}
}

// Enqueue publishes a task of kind with payload and returns the asynq task
// ID. A blank kind is rejected with an error. It may be called before Start
// and from processes that never Start; it returns scheduler.ErrClosed after
// Close or once a Stop's drain has finished, even if every Stop caller timed
// out first. A WithUniqueFor collision or a WithTaskID conflict matches
// scheduler.ErrDuplicateName via errors.Is, and still matches asynq's own
// error (asynq.ErrDuplicateTask or asynq.ErrTaskIDConflict respectively).
// WithDelay is rounded up to whole seconds because asynq stores Unix-second
// timestamps. A task enqueued without WithTimeout or WithDeadline gets asynq's
// default timeout: its handler's context is cancelled after 30 minutes.
func (s *Scheduler) Enqueue(ctx context.Context, kind string, payload []byte, opts ...scheduler.EnqueueOption) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(kind) == "" {
		return "", fmt.Errorf("scheduler/asynq: empty task kind")
	}
	if s.state.Load() == stateClosed {
		return "", scheduler.ErrClosed
	}

	applied := scheduler.ApplyEnqueueOptions(opts...)
	asynqOpts := make([]sasynq.Option, 0, 7)
	if applied.Delay > 0 {
		// Asynq persists scheduled timestamps as Unix seconds. Round the
		// absolute deadline up so sub-second delays never execute early.
		deadline := time.Now().Add(applied.Delay)
		processAt := deadline.Truncate(time.Second)
		if deadline.After(processAt) {
			processAt = processAt.Add(time.Second)
		}
		asynqOpts = append(asynqOpts, sasynq.ProcessAt(processAt))
	}
	if !applied.Deadline.IsZero() {
		asynqOpts = append(asynqOpts, sasynq.Deadline(applied.Deadline))
	}
	if applied.Timeout > 0 {
		asynqOpts = append(asynqOpts, sasynq.Timeout(applied.Timeout))
	}
	if applied.HasMaxRetry() {
		asynqOpts = append(asynqOpts, sasynq.MaxRetry(applied.MaxRetry))
	}
	if applied.Queue != "" {
		asynqOpts = append(asynqOpts, sasynq.Queue(applied.Queue))
	}
	if applied.UniqueFor > 0 {
		asynqOpts = append(asynqOpts, sasynq.Unique(applied.UniqueFor))
	}
	if applied.Retention > 0 {
		asynqOpts = append(asynqOpts, sasynq.Retention(applied.Retention))
	}
	if applied.TaskID != "" {
		asynqOpts = append(asynqOpts, sasynq.TaskID(applied.TaskID))
	}

	info, err := s.client.EnqueueContext(ctx, sasynq.NewTask(kind, payload), asynqOpts...)
	if errors.Is(err, sasynq.ErrDuplicateTask) || errors.Is(err, sasynq.ErrTaskIDConflict) {
		// %w twice keeps the sentinel and the underlying asynq cause matchable;
		// the rendered message is unchanged from %v.
		return "", fmt.Errorf("%w: %w", scheduler.ErrDuplicateName, err)
	}
	if err != nil {
		return "", err
	}
	if info == nil {
		return "", fmt.Errorf("scheduler/asynq: enqueue returned nil task info")
	}
	return info.ID, nil
}

// Start starts the asynq server and cron scheduler, then blocks until ctx is
// cancelled or Stop begins, returning nil when Stop triggered the shutdown and
// ctx.Err() when ctx was cancelled without Stop. Returning does not mean asynq
// has drained; Stop reports that.
// Start after a Stop that came first returns nil without starting the runtime;
// a second Start returns scheduler.ErrAfterStart and Start after Close
// scheduler.ErrClosed. Cancelling ctx without Stop leaves the runtime live —
// call Stop or Close.
func (s *Scheduler) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// The state transition and the underlying startup must happen together under
	// the mutex. If a Stop interleaved between them it would observe stateRunning
	// and "shut down" a server asynq still considers new — both Stop and Shutdown
	// return immediately in that state — and then Start would bring the server up
	// with the scheduler already marked closed and nobody left to stop it. The
	// leaked server keeps a subscriber goroutine on the injected Redis client,
	// which panics inside asynq once that client is closed.
	s.mu.Lock()
	if !s.state.CompareAndSwap(stateInit, stateRunning) {
		state := s.state.Load()
		stopPending := s.stopPending
		s.mu.Unlock()
		if stopPending {
			return nil
		}
		if state == stateClosed {
			return scheduler.ErrClosed
		}
		return scheduler.ErrAfterStart
	}

	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	hctx := context.WithoutCancel(ctx)
	s.handlerCtx.Store(&hctx)

	if err := s.server.Start(s.mux); err != nil {
		s.state.Store(stateClosed)
		s.mu.Unlock()
		cancel()
		return err
	}
	if err := s.cron.Start(); err != nil {
		s.state.Store(stateClosed)
		// Unlock before Shutdown: it waits for in-flight workers, and a worker
		// blocked in dispatch (which takes s.mu) would deadlock against us.
		s.mu.Unlock()
		s.server.Shutdown()
		cancel()
		return err
	}
	s.mu.Unlock()

	<-runCtx.Done()
	// Stop is the cleanup half of the Task contract. Returning here instead of
	// draining lets the runner (Group, boot.Run) apply its shutdown budget to
	// Stop. Cancelling the parent context without Stop leaves the runtime live.
	if s.stopped.Load() {
		return nil
	}
	return ctx.Err()
}

// Stop shuts the scheduler down and waits for the asynq server to drain.
//
// A nil return means the drain finished. A panic in any teardown step is
// returned as an error (the remaining steps still run) and leaves the scheduler
// unclosed, so the Redis client must then be treated as still in use. If ctx expires first Stop returns
// ctx.Err() and the shutdown continues in the background — the scheduler is not
// yet quiesced. Because the Redis client is injected and not owned (see
// WithClient), callers must not close that client until a Stop returns nil or
// Close returns: asynq's subscriber goroutine is still using it, and closing it
// underneath asynq panics inside the library. Retrying Stop with a longer budget
// waits on the same shutdown. Stop before Start returns nil and closes the
// scheduler, so a later or racing Start returns nil without starting the
// runtime (as with task.Group).
func (s *Scheduler) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	// The state transition and the recording of the shutdown-completion channel
	// happen under the mutex so that concurrent (and repeated) Stop/Close calls
	// all observe and wait on the same underlying shutdown signal.
	s.mu.Lock()
	switch s.state.Load() {
	case stateInit:
		// Nothing is running yet. Record the request under the same lock Start
		// uses for its transition so that a later (or racing) Start returns
		// without bringing the runtime up, as task.Group does. Dropping it left
		// a runtime that nobody would stop.
		s.stopped.Store(true)
		s.state.Store(stateClosed)
		s.stopPending = true
		s.mu.Unlock()
		return nil
	case stateClosed:
		s.stopped.Store(true)
		s.mu.Unlock()
		return nil
	case stateRunning:
		// First Stop call: trigger the underlying shutdown exactly once and record
		// the channel that reports when the server has fully drained.
		s.stopped.Store(true)
		s.state.Store(stateStopping)
		// Start assigns s.cancel under s.mu in the same critical section that
		// enters stateRunning, so it is set here.
		s.cancel()

		// The whole teardown runs off the lock and off the caller's goroutine:
		// cron.Shutdown and server.Stop wait on Redis I/O and ignore ctx, so
		// running them here would hold mu and defeat the ctx select below.
		// server.Stop goes first so no new task is pulled while cron.Shutdown
		// waits on Redis. Each step recovers on its own so a panic in one (a
		// logger, say) still lets the remaining steps run, and is reported
		// through stopErr instead of letting Stop claim a clean drain. The
		// goroutine owns the final transition, so the scheduler closes once the
		// drain succeeds even if every Stop caller has already timed out.
		done := make(chan struct{})
		safe.Go(func() {
			defer close(done)
			var errs []error
			for _, step := range []func(){s.server.Stop, s.cron.Shutdown, s.server.Shutdown} {
				if err := runStep(step); err != nil {
					errs = append(errs, err)
				}
			}
			s.stopErr = errors.Join(errs...)
			if s.stopErr == nil {
				s.state.Store(stateClosed)
			}
		})
		s.stopDone = done
	case stateStopping:
		// Shutdown already in progress; fall through to wait on the same channel.
	}
	// Every path reaching here either installed stopDone while transitioning from
	// running or observed that same channel in stateStopping while holding mu.
	done := s.stopDone
	s.mu.Unlock()

	select {
	case <-done:
		return s.stopErr
	default:
	}

	select {
	case <-done:
		// A failed teardown leaves the scheduler in stateStopping: it is not
		// quiesced, and every later Stop reports the same error.
		return s.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close shuts the scheduler down, waiting for an in-flight drain to finish. The
// Redis client is injected and not owned (see WithClient), so it is deliberately
// left open for its owner to close.
func (s *Scheduler) Close() error {
	// The state is read and written under the same mutex Start uses for its own
	// transition. Reading it unlocked let a Close that observed stateInit race a
	// concurrent Start: the CAS then failed silently, Close still reported
	// success, and the caller — told by this type's own contract that it may
	// release the injected Redis client once Close returns — pulled the client
	// out from under a server asynq had just brought up.
	s.mu.Lock()
	switch s.state.Load() {
	case stateClosed:
		s.mu.Unlock()
		return scheduler.ErrClosed
	case stateInit:
		s.state.Store(stateClosed)
		s.mu.Unlock()
		return nil
	default:
		s.mu.Unlock()
		return s.Stop(context.Background())
	}
}

// runStep calls fn and reports a panic as an error.
func runStep(fn func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			safe.LogRecovered("scheduler/asynq", r)
			if recErr, ok := r.(error); ok {
				err = fmt.Errorf("scheduler/asynq: shutdown step panicked: %w", recErr)
				return
			}
			err = fmt.Errorf("scheduler/asynq: shutdown step panicked: %v", r)
		}
	}()
	fn()
	return nil
}

func applyDefaults(cfg Config) Config {
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = runtime.NumCPU()
	}
	if len(cfg.Queues) == 0 {
		cfg.Queues = map[string]int{defaultQueue: 1}
	} else {
		cfg.Queues = maps.Clone(cfg.Queues)
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 30 * time.Second
	}
	return cfg
}

func cronKind(name string) string {
	return "scheduler.cron:" + name
}

type sphereLogAdapter struct{}

func (sphereLogAdapter) Debug(args ...any) {
	log.Debug(fmt.Sprint(args...))
}

func (sphereLogAdapter) Info(args ...any) {
	log.Info(fmt.Sprint(args...))
}

func (sphereLogAdapter) Warn(args ...any) {
	log.Warn(fmt.Sprint(args...))
}

func (sphereLogAdapter) Error(args ...any) {
	log.Error(fmt.Sprint(args...))
}

func (sphereLogAdapter) Fatal(args ...any) {
	log.Error(fmt.Sprint(args...))
}
