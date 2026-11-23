package log

import "maps"

// AddCallerStatus represents the state of caller information in log entries.
type AddCallerStatus int

const (
	// AddCallerStatusKeep maintains the current caller setting without changes.
	AddCallerStatusKeep AddCallerStatus = iota
	// AddCallerStatusEnable adds caller information to log entries.
	AddCallerStatusEnable
	// AddCallerStatusDisable removes caller information from log entries.
	AddCallerStatusDisable
)

// Options is the materialized option set consumed by backend adapters.
// Obtain it from NewOptions; backend implementers read it, callers pass
// Option values instead.
type Options struct {
	// Name is the logger name; empty means unchanged. Built-in backends join
	// nested names with ".".
	Name string
	// AddCaller enables, disables, or keeps caller reporting.
	AddCaller AddCallerStatus
	// AddStackAt is the level at and above which a stack is attached; nil
	// means unchanged.
	AddStackAt *Level
	// DisableStack clears any inherited AddStackAt setting.
	DisableStack bool
	// MinLevel is the minimum emitted level; nil means unchanged. Not every
	// sink can lower below its root threshold (zapx applies it at construction
	// and can tighten via With).
	MinLevel *Level
	// Attrs are preset fields added to every entry; later options win on
	// key collisions.
	Attrs map[string]any
}

// Option configures a backend at construction or through With. Options are
// applied in order; for scalar settings the last one wins. A nil Option is
// ignored.
type Option = func(*Options)

// WithName sets the logger name for identification purposes.
// Empty names leave the current logger name unchanged.
func WithName(name string) Option {
	return func(o *Options) {
		if name != "" {
			o.Name = name
		}
	}
}

// AddCaller enables caller information in log entries.
// This includes file names and line numbers where the log call was made. The
// built-in backends report the first stack frame outside the log package tree,
// so wrappers such as MultiBackend do not shift it.
func AddCaller() Option {
	return func(o *Options) {
		o.AddCaller = AddCallerStatusEnable
	}
}

// DisableCaller removes caller information from log entries.
// This can improve performance when caller information is not needed.
func DisableCaller() Option {
	return func(o *Options) {
		o.AddCaller = AddCallerStatusDisable
	}
}

// WithStackAt enables stack trace logging at the specified level and above.
// Stack traces help debug issues by showing the full call chain.
// It only controls stack trace attachment; it does not filter out log entries.
//
// Use WithMinLevel to filter entries; combine the two when both are wanted:
//
//	NewStdioBackend(WithMinLevel(LevelInfo), WithStackAt(LevelError))
func WithStackAt(level Level) Option {
	return func(o *Options) {
		l := level
		o.AddStackAt = &l
		o.DisableStack = false
	}
}

// DisableStack removes automatic stack trace attachment from log entries,
// clearing any threshold inherited from a parent logger.
func DisableStack() Option {
	return func(o *Options) {
		o.DisableStack = true
		o.AddStackAt = nil
	}
}

// WithMinLevel sets the minimum level for log entries to be emitted.
// Built-in backends (including StdioBackend, logbuffer, and zapx) honor it;
// on derived zapx backends, WithMinLevel can raise the threshold above the
// sink's level. WithStackAt is not a level filter.
//
// A level above LevelError is not a way to silence a backend: entries are
// clamped to LevelError, which zapx also does to the minimum, so it still emits
// errors, while StdioBackend and logbuffer compare the unclamped minimum and
// drop everything. Use NewNopBackend to emit nothing.
func WithMinLevel(level Level) Option {
	return func(o *Options) {
		l := level
		o.MinLevel = &l
	}
}

// WithAttrs adds structured attributes to all log messages from this logger.
// The map is copied when the option is applied; a nil map is ignored.
func WithAttrs(attrs map[string]any) Option {
	return func(o *Options) {
		if attrs != nil {
			if o.Attrs == nil {
				o.Attrs = make(map[string]any)
			}
			maps.Copy(o.Attrs, attrs)
		}
	}
}

// NewOptions applies opts to the defaults (AddCallerStatusKeep, no name,
// no level settings, empty Attrs) and returns a copy that shares no mutable
// state with the options, so backend adapters can retain it.
func NewOptions(opts ...Option) Options {
	o := Options{
		AddCaller: AddCallerStatusKeep,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	attrs := make(map[string]any, len(o.Attrs))
	maps.Copy(attrs, o.Attrs)
	var stackAt *Level
	if o.AddStackAt != nil {
		l := *o.AddStackAt
		stackAt = &l
	}
	var minLevel *Level
	if o.MinLevel != nil {
		l := *o.MinLevel
		minLevel = &l
	}
	return Options{
		Name:         o.Name,
		AddCaller:    o.AddCaller,
		AddStackAt:   stackAt,
		DisableStack: o.DisableStack,
		MinLevel:     minLevel,
		Attrs:        attrs,
	}
}
