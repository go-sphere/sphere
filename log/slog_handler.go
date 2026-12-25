package log

import (
	"context"
	"log/slog"
	"slices"
)

// NewSlogHandler returns a slog.Handler that writes records to backend the way
// the Context methods of a [Logger] do: they reach every child of a
// MultiBackend, pass through a context-merge extractor, and carry the attrs
// attached with [ContextWithAttrs]. A level between two of this package's
// levels counts as the lower one. The entry time is the time of the call, not
// Record.Time. With [AddCaller] the caller is the slog call site, or the handler
// wrapped around this one if there is one.
//
// backend must be non-nil and must not log through the slog.Logger the handler
// serves, which would recurse without end.
func NewSlogHandler(backend Backend) slog.Handler {
	return &slogHandler{backend: backend, scopes: []slogScope{{}}}
}

// slogScope is what WithAttrs and WithGroup collected at one nesting level.
type slogScope struct {
	group string
	attrs []Attr
}

type slogHandler struct {
	backend Backend
	// scopes holds the top level first and then each open group. It is never
	// empty and never modified in place, because derived handlers share it.
	scopes []slogScope
}

func (h *slogHandler) Enabled(_ context.Context, level slog.Level) bool {
	if le, ok := h.backend.(levelEnabler); ok {
		return le.Enabled(levelFromSlog(level))
	}
	return true
}

func (h *slogHandler) Handle(ctx context.Context, r slog.Record) error {
	last := len(h.scopes) - 1
	attrs := make([]Attr, 0, len(h.scopes[last].attrs)+r.NumAttrs())
	attrs = append(attrs, h.scopes[last].attrs...)
	r.Attrs(func(a Attr) bool {
		attrs = append(attrs, a)
		return true
	})
	for i := last; i > 0; i-- {
		attrs = append(slices.Clip(h.scopes[i-1].attrs), Group(h.scopes[i].group, attrs...))
	}
	h.backend.Log(ctx, levelFromSlog(r.Level), r.Message, withContextAttrs(ctx, attrs)...)
	return nil
}

func (h *slogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	scopes := slices.Clone(h.scopes)
	last := &scopes[len(scopes)-1]
	last.attrs = slices.Concat(last.attrs, attrs)
	return &slogHandler{backend: h.backend, scopes: scopes}
}

func (h *slogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	scopes := slices.Concat(h.scopes, []slogScope{{group: name}})
	return &slogHandler{backend: h.backend, scopes: scopes}
}

func levelFromSlog(level slog.Level) Level {
	switch {
	case level >= slog.LevelError:
		return LevelError
	case level >= slog.LevelWarn:
		return LevelWarn
	case level >= slog.LevelInfo:
		return LevelInfo
	default:
		return LevelDebug
	}
}
