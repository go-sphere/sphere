package scheduler

import "time"

// EnqueueOptions is the materialized set consumed by Producer.Enqueue.
// Drivers apply only the fields they support; the asynq driver forwards
// MaxRetry whenever HasMaxRetry reports true (including WithMaxRetry(0), which
// disables retries).
type EnqueueOptions struct {
	Delay       time.Duration
	Deadline    time.Time
	Timeout     time.Duration
	MaxRetry    int
	maxRetrySet bool
	Queue       string
	UniqueFor   time.Duration
	Retention   time.Duration
	TaskID      string
}

// HasMaxRetry reports whether WithMaxRetry was supplied with a non-negative
// retry budget, distinguishing an explicit WithMaxRetry(0) from an unset zero.
func (o EnqueueOptions) HasMaxRetry() bool {
	return o.maxRetrySet || o.MaxRetry > 0
}

// EnqueueOption customizes Producer.Enqueue.
type EnqueueOption func(*EnqueueOptions)

// WithDelay postpones execution by d after Enqueue.
func WithDelay(d time.Duration) EnqueueOption {
	return func(o *EnqueueOptions) {
		o.Delay = d
	}
}

// WithDeadline sets an absolute deadline after which the task is not run. A
// handler that is already running when it passes has its context cancelled.
// Without it, or WithTimeout, the asynq driver gives every task 30 minutes.
func WithDeadline(t time.Time) EnqueueOption {
	return func(o *EnqueueOptions) {
		o.Deadline = t
	}
}

// WithTimeout bounds how long a single run of the task may take: the handler's
// context is cancelled after d. It is the way to give a task a limit that is
// not absolute, as WithDeadline is. A non-positive d leaves the driver's default
// in place (asynq: 30 minutes).
func WithTimeout(d time.Duration) EnqueueOption {
	return func(o *EnqueueOptions) {
		o.Timeout = d
	}
}

// WithMaxRetry sets the retry budget. A non-negative value (including 0 to
// disable retries) is forwarded by the asynq driver; a negative value leaves
// the driver's default retry count in place.
func WithMaxRetry(n int) EnqueueOption {
	return func(o *EnqueueOptions) {
		o.MaxRetry = n
		o.maxRetrySet = n >= 0
	}
}

// WithQueue selects the queue used by Enqueue; it must be one of the queues
// configured on the driver (for example, asynq's Config.Queues). Periodic
// tasks are unaffected and always run on the "default" queue.
func WithQueue(name string) EnqueueOption {
	return func(o *EnqueueOptions) {
		o.Queue = name
	}
}

// WithUniqueFor rejects a task for duration d when an identical one is already
// enqueued. The asynq driver compares queue, kind and payload, so tasks of one
// kind with different payloads are not duplicates of each other.
func WithUniqueFor(d time.Duration) EnqueueOption {
	return func(o *EnqueueOptions) {
		o.UniqueFor = d
	}
}

// WithRetention keeps the task record for d after it reaches a terminal state.
func WithRetention(d time.Duration) EnqueueOption {
	return func(o *EnqueueOptions) {
		o.Retention = d
	}
}

// WithTaskID sets an explicit task id (asynq uniqueness / idempotency key).
func WithTaskID(id string) EnqueueOption {
	return func(o *EnqueueOptions) {
		o.TaskID = id
	}
}

// ApplyEnqueueOptions folds opts into an EnqueueOptions value. Nil options are skipped.
func ApplyEnqueueOptions(opts ...EnqueueOption) EnqueueOptions {
	applied := EnqueueOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&applied)
		}
	}
	return applied
}
