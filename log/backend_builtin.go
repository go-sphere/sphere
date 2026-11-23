package log

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
)

type nopBackend struct{}

// NewNopBackend discards every log entry. Pass it to InitWithBackends to
// silence logging on purpose.
func NewNopBackend() Backend {
	return nopBackend{}
}

func (nopBackend) Log(context.Context, Level, string, ...Attr) {}

func (nopBackend) Enabled(Level) bool { return false }

func (nopBackend) Sync() error {
	return nil
}

func (n nopBackend) With(options ...Option) Backend {
	return n
}

func isNilBackend(b Backend) bool {
	if b == nil {
		return true
	}
	v := reflect.ValueOf(b)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	default:
		return false
	}
}

// MultiBackend fans each log entry out to its child backends in order.
// Create it with NewMultiBackend; it is safe for concurrent use when every
// child is.
type MultiBackend struct {
	backends []Backend
}

// Backends returns a snapshot of child backends.
func (m *MultiBackend) Backends() []Backend {
	if m == nil {
		return nil
	}
	out := make([]Backend, len(m.backends))
	copy(out, m.backends)
	return out
}

// NewMultiBackend creates a backend that writes to all provided backends.
// Nil entries are skipped. With no non-nil backend it returns the same
// discarding backend as NewNopBackend; with exactly one it returns that
// backend unwrapped; otherwise it returns a *MultiBackend.
func NewMultiBackend(backends ...Backend) Backend {
	clean := make([]Backend, 0, len(backends))
	for _, b := range backends {
		if !isNilBackend(b) {
			clean = append(clean, b)
		}
	}
	if len(clean) == 0 {
		return nopBackend{}
	}
	if len(clean) == 1 {
		return clean[0]
	}
	return &MultiBackend{backends: clean}
}

// Enabled reports true when any child backend is enabled for level (or does not
// expose a level check).
func (m *MultiBackend) Enabled(level Level) bool {
	for _, b := range m.backends {
		if le, ok := b.(levelEnabler); !ok || le.Enabled(level) {
			return true
		}
	}
	return false
}

// Log forwards the entry to every child in order.
func (m *MultiBackend) Log(ctx context.Context, level Level, msg string, attrs ...Attr) {
	for _, b := range m.backends {
		b.Log(ctx, level, msg, attrs...)
	}
}

// Sync syncs every child, even after a failure, and joins their errors.
func (m *MultiBackend) Sync() error {
	errs := make([]error, 0, len(m.backends))
	for _, b := range m.backends {
		if err := b.Sync(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close closes every child backend that implements io.Closer and joins their
// errors. Children without a Close are skipped. Without this, wrapping backends
// in a MultiBackend would silently drop the capability for the whole set.
// Close does not flush; call Sync first if buffered entries must reach their
// destination.
func (m *MultiBackend) Close() error {
	errs := make([]error, 0, len(m.backends))
	for _, b := range m.backends {
		closer, ok := b.(io.Closer)
		if !ok {
			continue
		}
		if err := closer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SlogLogger implements SlogBackend with the slog bridge of the first child
// that has one, passing options through. Children that are themselves multi or
// context-merge backends are searched through, so one without a bridge does not
// shadow a later sibling that has one. When no child has one it returns
// slog.Default(), so installing the result leaves slog unchanged.
func (m *MultiBackend) SlogLogger(options ...Option) *slog.Logger {
	if l, ok := slogBridgeOf(m, options); ok {
		return l
	}
	return slog.Default()
}

// slogBridgeOf returns the slog bridge of b and reports whether there is one.
// *MultiBackend and the context-merge wrapper always implement SlogBackend, so
// the type assertion alone cannot tell a bridge from the slog.Default fallback;
// they are searched through instead.
func slogBridgeOf(b Backend, options []Option) (*slog.Logger, bool) {
	switch v := b.(type) {
	case *MultiBackend:
		for _, child := range v.backends {
			if l, ok := slogBridgeOf(child, options); ok {
				return l, true
			}
		}
		return nil, false
	case *contextMergeBackend:
		return slogBridgeOf(v.next, options)
	case SlogBackend:
		return v.SlogLogger(options...), true
	default:
		return nil, false
	}
}

// With derives every child with options and combines the results with
// NewMultiBackend.
func (m *MultiBackend) With(options ...Option) Backend {
	next := make([]Backend, 0, len(m.backends))
	for _, b := range m.backends {
		next = append(next, b.With(options...))
	}
	return NewMultiBackend(next...)
}
