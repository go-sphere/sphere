package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sphere/sphere/log"
)

var (
	// ErrGroupAlreadyStarted is returned by a second Start.
	ErrGroupAlreadyStarted = errors.New("task group already started")
	// ErrGroupAlreadyStopped is returned by a second Start once the group has
	// been stopped.
	ErrGroupAlreadyStopped = errors.New("task group already stopped")
	// ErrStartTimeout indicates a non-final stage did not finish Start within
	// the budget set by WithStartTimeout.
	ErrStartTimeout = errors.New("task group start timed out")
)

const (
	// slowStartWarning is how long a stage may hold back the ones after it
	// before the group logs which tasks they are waiting for.
	slowStartWarning = 10 * time.Second

	// lateStageBudget is the time stages share when the stages after them have
	// used up the Stop ctx, or all but this much of it.
	lateStageBudget = 2 * time.Second

	// settleTime is how long a stage is waited for after its ctx has ended, so
	// that tasks which honour the ctx finish before the previous stage stops.
	settleTime = 500 * time.Millisecond
)

// GroupOption customizes a Group.
type GroupOption func(*groupOptions)

type groupOptions struct {
	startTimeout time.Duration
}

// WithStartTimeout bounds how long a non-final stage may spend in Start. When it
// is exceeded, Group.Start returns an error that wraps ErrStartTimeout and names
// the tasks still starting. The last stage is exempt, because a server's Start
// does not return until shutdown, so the option has no effect on NewGroup.
//
// A non-positive duration disables the bound, which is the default: a slow stage
// is then only logged, once, after ten seconds.
func WithStartTimeout(timeout time.Duration) GroupOption {
	return func(o *groupOptions) {
		o.startTimeout = timeout
	}
}

// Group runs several tasks as one. Tasks in a stage start and stop together;
// stages start in order and stop in reverse. The package comment shows the
// sequence. A Group is itself a Task, so it can be nested or passed to
// boot.NewApplication.
//
// Prefer one staged group to nested ones. When a nested group uses up the Stop
// ctx, the enclosing group abandons it shortly after and stops its own previous
// stage, while the nested group may still be stopping its earlier stages. Errors
// from then on are only logged.
//
// Create a Group with NewGroup, NewStagedGroup, or their WithOptions variants.
// It runs once, and its methods are safe for concurrent use.
type Group struct {
	stages [][]Task
	opts   groupOptions

	failed   chan struct{} // closed when the first Start fails
	stopping chan struct{} // closed by the first Stop
	stopped  chan struct{} // closed when the teardown is over

	mu       sync.Mutex
	started  bool
	launched []*stage
	errs     []error // failures that neither Start nor Stop has returned yet

	stopErr error // Stop's result; set before stopped is closed
}

// stage is a stage whose tasks have been started.
type stage struct {
	members []*member
	cancel  context.CancelFunc // cancels the members' Start ctx
	started chan struct{}      // closed when every Start has returned
}

type member struct {
	id        string
	task      Task
	startDone chan struct{}
	stopDone  chan struct{}
	// cut is set when Stop returned nil only after its ctx had ended: the drain
	// was cut short, or finished too late, and the task did not say so.
	cut atomic.Bool
}

// NewGroup creates a group of one stage: all tasks start and stop together. For
// an ordered shutdown use NewStagedGroup.
func NewGroup(tasks ...Task) *Group {
	return NewGroupWithOptions(tasks)
}

// NewGroupWithOptions is NewGroup with options.
func NewGroupWithOptions(tasks []Task, options ...GroupOption) *Group {
	return NewStagedGroupWithOptions([][]Task{tasks}, options...)
}

// NewStagedGroup creates a group of ordered stages. Every Start in a stage must
// return without an error before the next stage starts, and a stage stops only
// after the ones that follow it are done. A server can so rely on what earlier
// stages set up, and drain before they are torn down.
//
// A task whose Start blocks until shutdown belongs in the last stage. In an
// earlier one it keeps the later stages from ever starting; the group logs a
// warning naming it after ten seconds.
func NewStagedGroup(stages ...[]Task) *Group {
	return NewStagedGroupWithOptions(stages)
}

// NewStagedGroupWithOptions is NewStagedGroup with options.
func NewStagedGroupWithOptions(stages [][]Task, options ...GroupOption) *Group {
	g := &Group{
		stages:   make([][]Task, 0, len(stages)),
		failed:   make(chan struct{}),
		stopping: make(chan struct{}),
		stopped:  make(chan struct{}),
	}
	for _, option := range options {
		if option != nil {
			option(&g.opts)
		}
	}
	for _, tasks := range stages {
		g.stages = append(g.stages, slices.Clone(tasks))
	}
	return g
}

// Identifier returns the fixed string "group".
func (g *Group) Identifier() string {
	return "group"
}

// Start starts the stages in order and blocks until there is nothing left to
// wait for. It does not stop any task: call Stop afterwards in every case.
//
// It returns nil when every task's Start has returned nil, or when Stop was
// called, in which case it returns after the teardown and Stop reports the
// errors. Otherwise it returns as soon as a task fails, with that error; when
// WithStartTimeout is exceeded; or when ctx ends, with ctx.Err(). The other
// tasks are still running then.
//
// Tasks receive a ctx that carries ctx's values but not its cancellation or
// deadline. It is cancelled during Stop, after the task's own Stop.
//
// A nil task, or one whose Identifier panics, is an error before anything
// starts. A second Start returns ErrGroupAlreadyStarted or
// ErrGroupAlreadyStopped.
func (g *Group) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ids, err := identifiers(g.stages)
	if err != nil {
		return err
	}
	if err := g.begin(); err != nil {
		return err
	}
	for i := range g.stages {
		if err := ctx.Err(); err != nil {
			return err
		}
		s := g.launch(ctx, i, ids[i])
		if s == nil {
			<-g.stopped
			return nil
		}
		err := g.await(ctx, i, s)
		if g.isStopping() {
			<-g.stopped
			return nil
		}
		if err := errors.Join(g.takeErrs(), err); err != nil {
			return err
		}
	}
	return nil
}

// Stop stops the started stages in reverse order: it stops a stage's tasks
// concurrently, cancels their Start ctx, and waits for their Starts to return
// before it turns to the previous stage.
//
// The first call's ctx bounds the teardown and is passed to the tasks, so
// cancelling it cuts their drains short. Tasks that did not stop in time are
// named in the returned error; those that do not finish shortly after ctx ends
// are abandoned. Stages that come up when ctx has ended, or is about to, share two
// seconds instead of being handed a dead ctx.
//
// Stop returns the tasks' Stop errors and any Start failure that Start has not
// already returned. Later calls wait for the same teardown under their own ctx
// and return the same result. Stop before Start makes Start return nil without
// starting anything.
//
// A task must not call Stop on the group it belongs to: the group would wait
// for that task until ctx ends. It returns an error from Start instead.
func (g *Group) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	launched, first := g.beginStop()
	if !first {
		if !waitFor(ctx, g.stopped) {
			return ctx.Err()
		}
		return g.stopErr
	}

	var late context.Context
	for i, s := range slices.Backward(launched) {
		stageCtx := ctx
		if i < len(launched)-1 && nearlySpent(ctx) {
			if late == nil {
				var cancel context.CancelFunc
				late, cancel = context.WithTimeout(context.WithoutCancel(ctx), lateStageBudget)
				defer cancel()
			}
			stageCtx = late
		}
		g.stopStage(stageCtx, s)
	}
	g.stopErr = g.takeErrs()
	close(g.stopped)
	return g.stopErr
}

// IsStarted reports whether Start has been called and passed validation. It
// stays true after the group has stopped.
func (g *Group) IsStarted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.started
}

// IsStopped reports whether Stop has finished.
func (g *Group) IsStopped() bool {
	return isClosed(g.stopped)
}

func (g *Group) isStopping() bool {
	return isClosed(g.stopping)
}

func (g *Group) begin() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.started {
		if g.IsStopped() {
			return ErrGroupAlreadyStopped
		}
		return ErrGroupAlreadyStarted
	}
	g.started = true
	return nil
}

// beginStop marks the group as stopping, so that no further stage starts, and
// returns the started ones. first is false when another Stop came before.
func (g *Group) beginStop() (launched []*stage, first bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.isStopping() {
		return nil, false
	}
	close(g.stopping)
	return g.launched, true
}

// launch starts the tasks of stage i. It returns nil when Stop came first.
func (g *Group) launch(ctx context.Context, i int, ids []string) *stage {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.isStopping() {
		return nil
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s := &stage{cancel: cancel, started: make(chan struct{})}
	var starts sync.WaitGroup
	for j, t := range g.stages[i] {
		m := &member{id: ids[j], task: t, startDone: make(chan struct{}), stopDone: make(chan struct{})}
		s.members = append(s.members, m)
		starts.Go(func() {
			defer close(m.startDone)
			log.Infof("<task> %s starting", m.id)
			if err := guard(runCtx, m.id, m.task.Start); err != nil && !g.provoked(err) {
				g.fail(m.id, err)
			}
		})
	}
	go func() {
		starts.Wait()
		close(s.started)
	}()
	g.launched = append(g.launched, s)
	return s
}

// provoked reports whether a Start error is only the cancellation that the
// group's own teardown causes. A Canceled that arrives while nobody is stopping
// the group, and any panic, is a failure.
func (g *Group) provoked(err error) bool {
	return errors.Is(err, context.Canceled) && !isTaskPanic(err) && g.isStopping()
}

// await blocks until stage i has started or there is a reason to stop waiting.
// The error is only set when that reason is ctx or the start timeout.
func (g *Group) await(ctx context.Context, i int, s *stage) error {
	var slow, timeout <-chan time.Time
	waiting := len(g.stages) - 1 - i
	if waiting > 0 {
		slow = time.After(slowStartWarning)
		if g.opts.startTimeout > 0 {
			timeout = time.After(g.opts.startTimeout)
		}
	}
	for {
		select {
		case <-s.started:
			return nil
		case <-g.failed:
			return nil
		case <-g.stopping:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return fmt.Errorf("%w: stage %d still starting: %s", ErrStartTimeout, i, s.names((*member).starting))
		case <-slow:
			log.Warnf("<task> stage %d still starting: %s; %d later stage(s) are waiting for it", i, s.names((*member).starting), waiting)
		}
	}
}

// stopStage returns when every task of s is done, or shortly after ctx ends.
func (g *Group) stopStage(ctx context.Context, s *stage) {
	for _, m := range s.members {
		go func() {
			defer close(m.stopDone)
			log.Infof("<task> %s stopping", m.id)
			begin := time.Now()
			err := guard(ctx, m.id, m.task.Stop)
			log.Infof("<task> %s stopped in %v", m.id, time.Since(begin).Round(time.Millisecond))
			if err != nil {
				g.record(m.id, err)
			} else {
				m.cut.Store(ctx.Err() != nil)
			}
		}()
	}
	for _, m := range s.members {
		waitFor(ctx, m.stopDone)
	}
	s.cancel()
	if !s.wait(ctx) {
		settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTime)
		defer cancel()
		s.wait(settleCtx)
	}
	if late := s.names((*member).late); late != "" {
		g.record(g.Identifier(), fmt.Errorf("stop timed out: %s: %w", late, ctx.Err()))
	}
}

// fail records a Start failure and wakes Start.
func (g *Group) fail(id string, err error) {
	g.record(id, err)
	g.mu.Lock()
	defer g.mu.Unlock()
	if !isClosed(g.failed) {
		close(g.failed)
	}
}

func (g *Group) record(id string, err error) {
	log.Error(id+" error", log.String("task", id), log.Err(err))
	g.mu.Lock()
	defer g.mu.Unlock()
	g.errs = append(g.errs, err)
}

// takeErrs returns the recorded failures and forgets them, so that each is
// reported by either Start or Stop.
func (g *Group) takeErrs() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	err := errors.Join(g.errs...)
	g.errs = nil
	return err
}

// wait reports whether every Start and Stop of the stage returned before ctx
// ended.
func (s *stage) wait(ctx context.Context) bool {
	for _, m := range s.members {
		if !waitFor(ctx, m.stopDone) || !waitFor(ctx, m.startDone) {
			return false
		}
	}
	return true
}

// starting reports whether Start has not returned.
func (m *member) starting() bool {
	return !isClosed(m.startDone)
}

// late reports whether a task that was told to stop is still running, or
// stopped only after its time was up.
func (m *member) late() bool {
	return m.starting() || !isClosed(m.stopDone) || m.cut.Load()
}

// names lists the ids of the matching members.
func (s *stage) names(match func(*member) bool) string {
	var ids []string
	for _, m := range s.members {
		if match(m) {
			ids = append(ids, m.id)
		}
	}
	slices.Sort(ids)
	return strings.Join(ids, ", ")
}

// nearlySpent reports whether ctx has ended or leaves less than lateStageBudget.
func nearlySpent(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && time.Until(deadline) < lateStageBudget
}

// waitFor reports whether done was closed before ctx ended.
func waitFor(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return isClosed(done)
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// identifiers returns the Identifier of every task. It rejects nil tasks and
// those whose Identifier panics.
func identifiers(stages [][]Task) ([][]string, error) {
	ids := make([][]string, len(stages))
	index := 0
	for i, tasks := range stages {
		for _, t := range tasks {
			if isNilTask(t) {
				return nil, fmt.Errorf("task at index %d is nil", index)
			}
			id, err := taskIdentifier(t)
			if err != nil {
				return nil, fmt.Errorf("task at index %d: %w", index, err)
			}
			ids[i] = append(ids[i], cmp.Or(id, "task"))
			index++
		}
	}
	return ids, nil
}

func isNilTask(t Task) bool {
	if t == nil {
		return true
	}
	v := reflect.ValueOf(t)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	default:
		return false
	}
}

func taskIdentifier(t Task) (id string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("identifier panic: %v", r)
		}
	}()
	return t.Identifier(), nil
}
