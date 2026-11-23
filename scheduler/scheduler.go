package scheduler

import (
	"context"
	"errors"
	"io"
)

// HandlerFunc is shared by cron-style periodic tasks and asynchronous tasks
// that do not need a payload.
type HandlerFunc func(ctx context.Context) error

// PayloadHandlerFunc handles asynchronous tasks routed by kind.
type PayloadHandlerFunc func(ctx context.Context, payload []byte) error

// Cron registers periodic tasks using cron expressions. Implementations must
// reject duplicate names with ErrDuplicateName, reject Register after Start
// or Close with ErrAfterStart / ErrClosed, and treat unknown Unregister as a
// no-op.
//
// Whether a tick that fires while the job's previous run is still going
// starts a second run is driver-specific: scheduler/cron skips that tick,
// scheduler/asynq enqueues it and the runs overlap. A handler that must not
// overlap itself has to guard against it.
type Cron interface {
	Register(name, spec string, handler HandlerFunc) error
	Unregister(name string) error
}

// Producer enqueues asynchronous tasks.
type Producer interface {
	// Enqueue returns the task id of the enqueued task; taskID is empty when
	// err != nil. A task rejected as a duplicate (WithUniqueFor, WithTaskID)
	// fails with an error matching ErrDuplicateName.
	Enqueue(ctx context.Context, kind string, payload []byte, opts ...EnqueueOption) (taskID string, err error)
}

// Consumer registers asynchronous task handlers by exact kind. Implementations
// must reject Handle after Start with ErrAfterStart and after Close with
// ErrClosed, and a duplicate kind with ErrDuplicateName.
type Consumer interface {
	Handle(kind string, handler PayloadHandlerFunc) error
}

// Scheduler is Cron + Producer + Consumer + io.Closer. It is not task.Task;
// drivers add Identifier/Start/Stop separately. cron.Scheduler implements
// Cron only.
type Scheduler interface {
	Cron
	Producer
	Consumer
	io.Closer
}

var (
	// ErrDuplicateName is returned by Cron.Register when name is already
	// registered, by Consumer.Handle when kind already has a handler, and by
	// Producer.Enqueue when the task is rejected as a duplicate.
	ErrDuplicateName = errors.New("scheduler: duplicate task name")
	// ErrAfterStart is returned by Register/Handle after Start has been called.
	ErrAfterStart = errors.New("scheduler: cannot register after start")
	// ErrClosed is returned by Register/Unregister/Enqueue/Handle after Close.
	// Once Close has occurred, ErrClosed takes precedence over ErrAfterStart.
	ErrClosed = errors.New("scheduler: closed")
)
