package task

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-sphere/sphere/core/task/multierr"
	"github.com/go-sphere/sphere/log"
)

var (
	// ErrGroupAlreadyStarted indicates the group has already entered its run lifecycle.
	ErrGroupAlreadyStarted = errors.New("task group already started")
	// ErrGroupAlreadyStopped indicates the group has already completed its lifecycle.
	ErrGroupAlreadyStopped = errors.New("task group already stopped")
	// ErrStartTimeout indicates a non-final stage did not finish Start within
	// the budget set by WithStartTimeout.
	ErrStartTimeout = errors.New("task group start timed out")
)

type groupState uint8

const (
	groupStateInit groupState = iota
	groupStateRunning
	groupStateStopping
	groupStateStopped
)

// GroupOption customizes group runtime behavior.
type GroupOption func(*groupOptions)

type groupOptions struct {
	cleanupTimeout time.Duration
	startTimeout   time.Duration
}

// defaultCleanupTimeout bounds the ctx handed to each task's Stop when the
// caller configures nothing. Start waits on the cleanup to finish and takes no
// context of its own, so without a bound one task whose Stop honours its context
// but never completes would leave the group stopping — and Start blocked —
// forever. It matches defaultManagerCleanupTimeout, which exists for the same
// reason on the same lifecycle.
const defaultCleanupTimeout = 30 * time.Second

// fallbackCleanupBudget bounds the context shared by the waves whose Stop
// begins after the shared cleanup budget has already been exhausted (see
// stopTasks). It mirrors core/boot's after-stop fallback so post-deadline
// cleanup still runs under a live, bounded context, and the whole post-deadline
// overrun stays within the window boot waits for Start.
const fallbackCleanupBudget = 2 * time.Second

// WithCleanupTimeout bounds the context each member Stop receives.
//
// It does not bound how long Group.Stop waits: that wait uses the caller's ctx.
// An external Stop(ctx) with a deadline also bounds member Stop, as
// min(ctx deadline, this timeout). A Group nested in another Group is bounded
// by the enclosing group's teardown in the same way. When the group tears
// itself down otherwise (task failure, cancellation of its Start context,
// natural complete) this timeout applies alone.
//
// A non-positive duration disables the bound. Group.Start waits on cleanup
// with no context of its own, so an unbounded budget lets one task that never
// returns from Stop keep the group stopping permanently. That is why the
// default is defaultCleanupTimeout (30s), matching WithManagerCleanupTimeout.
func WithCleanupTimeout(timeout time.Duration) GroupOption {
	return func(o *groupOptions) {
		o.cleanupTimeout = timeout
	}
}

// WithStartTimeout bounds how long a non-final staged group stage may spend
// in Start before the group aborts that stage and tears down everything
// already launched. The last stage is exempt: a long-running server's Start
// is expected not to return until shutdown, so a deadline there would stop
// the group after it was already serving. NewGroup is a single stage, so
// this option has no effect on it.
//
// A non-positive duration disables the bound (the default). The error
// returned on timeout wraps ErrStartTimeout and names the tasks still inside
// Start.
func WithStartTimeout(timeout time.Duration) GroupOption {
	return func(o *groupOptions) {
		o.startTimeout = timeout
	}
}

// Group manages the lifecycle of multiple tasks as a coordinated unit.
// Tasks in one stage start together; staged groups start stages in order and
// stop them in reverse. Start does not return until every started member has
// been stopped. The group implements Task, so it can be nested or passed to
// boot.NewApplication.
//
// Create a Group with NewGroup, NewStagedGroup, or their WithOptions variants.
// A Group is single-use (Start runs once) and
// its methods are safe for concurrent use.
//
// See the package comment for the one-shot and HTTP-process recipes.
type Group struct {
	// waves defines the staged lifecycle order. Tasks within a stage start and
	// stop concurrently; stages start in order (each stage fully started before
	// the next begins) and stop in reverse order (last stage first), each stage
	// draining fully before the previous begins.
	waves [][]Task
	opts  groupOptions

	mu        sync.Mutex
	state     groupState
	stopReqCh chan struct{}
	doneCh    chan struct{}
	resultErr error
	// stopPending records a Stop that arrived before Start completed its state
	// transition. Start consumes it so the group tears down immediately instead
	// of running forever: Stop is the only way in, and stopReqCh does not exist
	// until Start creates it, so a dropped early Stop would be unrecoverable.
	stopPending bool
	// stopCleanupCtx is the ctx from the first Stop that requested shutdown
	// while running. beginStop uses it to bound member Stop; waitForDone still
	// uses each caller's ctx independently.
	stopCleanupCtx context.Context
}

// NewGroup creates a group that starts and stops all tasks concurrently.
// For ordered drain (HTTP before a closer it still uses), use NewStagedGroup.
func NewGroup(tasks ...Task) *Group {
	return NewGroupWithOptions(tasks)
}

// NewGroupWithOptions creates a task group with explicit options.
func NewGroupWithOptions(tasks []Task, options ...GroupOption) *Group {
	opts := groupOptions{cleanupTimeout: defaultCleanupTimeout}
	for _, option := range options {
		if option == nil {
			continue
		}
		option(&opts)
	}
	return &Group{
		waves: [][]Task{slices.Clone(tasks)},
		opts:  opts,
		state: groupStateInit,
	}
}

// NewStagedGroup creates a task group whose members are organized into ordered
// lifecycle stages. Stages start in order: every task in a stage must finish
// Start successfully before the next stage begins, so a stage can rely on the
// resources its predecessors advertise. Stages stop in reverse order: the last
// stage drains fully before the previous one begins stopping, and tasks within
// a stage stop concurrently. This lets dependents (for example an HTTP server)
// drain before their dependencies (for example a database or cache cleaner) are
// torn down.
//
// Start semantics within a stage match NewGroup: tasks in the same stage start
// concurrently, and a failure in any task tears down every started stage in
// reverse order. Stages whose start never began receive neither Start nor Stop.
// Every task whose Start was invoked is stopped, including one-shot tasks
// whose Start returned on its own. A task that only returns from Start when
// the whole group is stopping (a long-running server, for example) must sit
// in the last stage, or every stage after it is unreachable. Passing a single
// stage is equivalent to NewGroup.
func NewStagedGroup(waves ...[]Task) *Group {
	return NewStagedGroupWithOptions(waves)
}

// NewStagedGroupWithOptions creates a staged task group with explicit options.
// See NewStagedGroup for the staged lifecycle semantics.
func NewStagedGroupWithOptions(waves [][]Task, options ...GroupOption) *Group {
	opts := groupOptions{cleanupTimeout: defaultCleanupTimeout}
	for _, option := range options {
		if option == nil {
			continue
		}
		option(&opts)
	}

	copiedWaves := make([][]Task, 0, len(waves))
	for _, wave := range waves {
		copiedWaves = append(copiedWaves, slices.Clone(wave))
	}

	return &Group{
		waves: copiedWaves,
		opts:  opts,
		state: groupStateInit,
	}
}

// Identifier returns the fixed string "group".
func (g *Group) Identifier() string {
	return "group"
}

// Stop gracefully shuts down all tasks in the group.
// It blocks until shutdown completes or the provided context expires.
// If ctx has a deadline, member Stop calls are bounded by min(that deadline,
// WithCleanupTimeout). The same ctx still bounds this caller's wait.
// Calling Stop before Start records the request and returns nil: a subsequent
// Start returns without launching members.
func (g *Group) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	g.mu.Lock()
	if g.state == groupStateInit {
		// Nothing is running yet, so there is nothing to wait for. Record the
		// request under the same lock Start uses for its transition, otherwise a
		// Stop that loses this race would be dropped and the group could never be
		// stopped again.
		g.stopPending = true
		g.mu.Unlock()
		return nil
	}
	if g.state == groupStateRunning && g.stopCleanupCtx == nil {
		g.stopCleanupCtx = ctx
	}
	state := g.state
	stopReqCh := g.stopReqCh
	doneCh := g.doneCh
	resultErr := g.resultErr
	g.mu.Unlock()

	switch state {
	case groupStateRunning:
		// stopReqCh is non-nil whenever the state is Running: it is created in
		// beginLifecycle and cleared in finishLifecycle, each under the same
		// mutex this state was read under.
		select {
		case stopReqCh <- struct{}{}:
		default:
		}
		return g.waitForDone(ctx, doneCh)
	case groupStateStopping:
		return g.waitForDone(ctx, doneCh)
	case groupStateStopped:
		return resultErr
	default:
		return errors.New("task group in unknown state")
	}
}

// IsStarted reports whether Start has entered the lifecycle. It stays true
// after the group has fully stopped. A Start that fails validation never
// leaves init, so IsStarted is then false.
func (g *Group) IsStarted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state == groupStateRunning || g.state == groupStateStopping || g.state == groupStateStopped
}

// IsStopped reports whether the group has fully completed shutdown.
func (g *Group) IsStopped() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state == groupStateStopped
}

// waitForDone is only called with the doneCh captured under the same mutex as
// a Running or Stopping state, so done is never nil here.
func (g *Group) waitForDone(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.resultErr
	case <-ctx.Done():
		select {
		case <-done:
			g.mu.Lock()
			defer g.mu.Unlock()
			return g.resultErr
		default:
			return ctx.Err()
		}
	}
}

// stopTasks stops stages up to and including stage index upToWave, honouring
// staged shutdown order: stages stop in reverse order (last stage first), each
// stage draining fully before the previous begins, while tasks within a stage
// stop concurrently. ids holds the Identifier of each member of waves. Stages
// beyond upToWave were never started and receive no Stop call. The provided
// ctx (the cleanup context) is the shared shutdown budget across every stage;
// a stage whose Stop begins after that budget is exhausted receives a short
// fresh context instead of an expired one (see stopWave).
func (g *Group) stopTasks(ctx context.Context, waves [][]Task, ids [][]string, stopErrs *multierr.Error, upToWave int) {
	var inMu sync.Mutex
	inFlight := make(map[string]int)
	mark := func(id string, delta int) {
		inMu.Lock()
		inFlight[id] += delta
		if inFlight[id] <= 0 {
			delete(inFlight, id)
		}
		inMu.Unlock()
	}

	var reportMu sync.Mutex
	reported := false
	// Wait under reportMu on exit so an AfterFunc firing right as the last task
	// finishes either observes reported=true or completes before stopTasks returns.
	stopReport := context.AfterFunc(ctx, func() {
		reportMu.Lock()
		defer reportMu.Unlock()
		if reported || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return
		}
		reported = true
		inMu.Lock()
		names := slices.Sorted(maps.Keys(inFlight))
		inMu.Unlock()
		if len(names) == 0 {
			return
		}
		stopErrs.Add(fmt.Errorf("cleanup timed out, still stopping: %s: %w", strings.Join(names, ", "), context.DeadlineExceeded))
	})
	defer func() {
		stopReport()
		reportMu.Lock()
		reported = true
		reportMu.Unlock()
	}()

	_, hadBudget := ctx.Deadline()
	// Waves whose Stop begins after the shared budget is spent share one fresh
	// bound, created when the first of them needs it. Stages stop one after
	// another, so a bound of their own each would let the whole shutdown run for
	// as many fallback budgets as there are stages, past the window core/boot
	// waits for Start.
	var (
		fallbackCtx    context.Context
		fallbackCancel = func() {}
	)
	defer func() { fallbackCancel() }()
	stopWave := func(waveIdx int, wave []Task, waveIDs []string) {
		// The cleanup context is shared across every wave, and waves stop in
		// reverse order, so an early-stopping (last) wave that drains slowly can
		// exhaust the budget before the earlier stages it must protect begin
		// stopping. Handing those waves an already-expired context would make
		// every ctx-honouring Stop return DeadlineExceeded immediately and skip
		// the cleanup it exists to perform. Once a shared budget is exhausted by
		// an earlier wave, the remaining waves share a short fresh bound instead.
		// The bound is shared, not per wave, so one slow wave can leave the next a
		// context that is already spent; that is the price of keeping the whole
		// post-deadline overrun within one fallback budget.
		waveCtx := ctx
		if hadBudget && waveIdx < upToWave && ctx.Err() != nil {
			if fallbackCtx == nil {
				fallbackCtx, fallbackCancel = context.WithTimeout(context.Background(), fallbackCleanupBudget)
			}
			waveCtx = fallbackCtx
		}

		var stopWG sync.WaitGroup
		for i, t := range wave {
			task := t
			id := waveIDs[i]
			stopWG.Go(func() {
				mark(id, 1)
				defer mark(id, -1)
				err := execute(waveCtx, id, task, func(taskCtx context.Context, current Task) error {
					log.Infof("<task> %s stopping", id)
					return current.Stop(taskCtx)
				})
				if err != nil {
					stopErrs.Add(err)
				}
			})
		}
		stopWG.Wait()
	}
	if upToWave < 0 {
		return
	}
	if upToWave >= len(waves) {
		upToWave = len(waves) - 1
	}
	for i := upToWave; i >= 0; i-- {
		stopWave(i, waves[i], ids[i])
	}
}

func (g *Group) cleanupTimeout() time.Duration {
	return g.opts.cleanupTimeout
}

func (g *Group) cleanupContext(outer context.Context) (context.Context, context.CancelFunc) {
	if outer == nil {
		outer = context.Background()
	}
	timeout := g.cleanupTimeout()
	if timeout <= 0 {
		return context.WithCancel(outer)
	}
	return context.WithTimeout(outer, timeout)
}
