package cron

import rcron "github.com/robfig/cron/v3"

// Option configures a Scheduler.
type Option func(*options)

type options struct {
	logger rcron.Logger
}

// WithLogger replaces the default sphere log adapter that reports a tick
// skipped because the job's previous run is still going. Handler errors and
// panics are logged through sphere's package log regardless, and robfig/cron's
// internal schedule loop keeps its default logger. A nil logger is ignored.
func WithLogger(logger rcron.Logger) Option {
	return func(o *options) {
		if logger != nil {
			o.logger = logger
		}
	}
}
