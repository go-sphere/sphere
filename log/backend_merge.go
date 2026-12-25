package log

import (
	"context"
	"log/slog"
	"maps"
	"slices"
)

// ContextAttrExtractor extracts attributes from context for context-aware logging.
type ContextAttrExtractor func(ctx context.Context) []Attr

// ContextMapExtractor extracts key-value pairs from context for logging.
type ContextMapExtractor func(ctx context.Context) map[string]any

// MapContextAttrExtractor adapts a map extractor into an attr extractor that
// emits Any attrs in sorted key order. A nil extractor yields nil.
func MapContextAttrExtractor(extractor ContextMapExtractor) ContextAttrExtractor {
	if extractor == nil {
		return nil
	}
	return func(ctx context.Context) []Attr {
		m := extractor(ctx)
		if len(m) == 0 {
			return nil
		}
		keys := slices.Sorted(maps.Keys(m))
		attrs := make([]Attr, 0, len(m))
		for _, k := range keys {
			attrs = append(attrs, Any(k, m[k]))
		}
		return attrs
	}
}

// MergeAttrs merges base attrs with explicit attrs. Explicit attrs override
// same-key values from base in place, keeping the first position of each key.
// Attrs with an empty key (inline groups) are never collapsed. When either
// slice is empty the other is returned unchanged (not copied).
func MergeAttrs(base []Attr, explicit []Attr) []Attr {
	if len(base) == 0 {
		return explicit
	}
	if len(explicit) == 0 {
		return base
	}
	total := len(base) + len(explicit)
	out := make([]Attr, 0, total)
	if total <= 8 {
		for _, slice := range [][]Attr{base, explicit} {
			for _, a := range slice {
				if a.Key == "" {
					out = append(out, a)
					continue
				}
				if idx := slices.IndexFunc(out, func(c Attr) bool { return c.Key == a.Key }); idx >= 0 {
					out[idx] = a
					continue
				}
				out = append(out, a)
			}
		}
		return out
	}

	index := make(map[string]int, total)
	for _, slice := range [][]Attr{base, explicit} {
		for _, a := range slice {
			if a.Key == "" {
				out = append(out, a)
				continue
			}
			// A repeated key in base overwrites its earlier slot instead of
			// appending: two attrs under one key are what the merge exists to
			// avoid, and leaving both would let a later explicit override patch
			// only the last one.
			if i, ok := index[a.Key]; ok {
				out[i] = a
				continue
			}
			index[a.Key] = len(out)
			out = append(out, a)
		}
	}
	return out
}

// WrapBackendWithContextMerge returns a backend that calls extractor on the
// Log context and merges the result before the explicit attrs, which win on
// key collisions (see MergeAttrs). If backend or extractor is nil it returns
// backend unchanged. The wrapper keeps the extractor across With, forwards Sync
// and Close to the wrapped backend, and bridges slog when that one does. Only the Context logging methods carry a caller context; the others
// pass context.Background to the extractor.
func WrapBackendWithContextMerge(backend Backend, extractor ContextAttrExtractor) Backend {
	if isNilBackend(backend) || extractor == nil {
		return backend
	}
	return &contextMergeBackend{next: backend, extractor: extractor}
}

// WrapBackendWithContextMapMerge is WrapBackendWithContextMerge with a
// map-based extractor; map entries become attrs in sorted key order.
func WrapBackendWithContextMapMerge(backend Backend, extractor ContextMapExtractor) Backend {
	return WrapBackendWithContextMerge(backend, MapContextAttrExtractor(extractor))
}

type contextMergeBackend struct {
	next      Backend
	extractor ContextAttrExtractor
}

func (b *contextMergeBackend) Log(ctx context.Context, level Level, msg string, attrs ...Attr) {
	// The extractor (trace IDs, request attrs) is not called for an entry the
	// wrapped backend would drop.
	if le, ok := b.next.(levelEnabler); ok && !le.Enabled(level) {
		return
	}
	b.next.Log(ctx, level, msg, MergeAttrs(b.extractor(ctx), attrs)...)
}

func (b *contextMergeBackend) Enabled(level Level) bool {
	if le, ok := b.next.(levelEnabler); ok {
		return le.Enabled(level)
	}
	return true
}

func (b *contextMergeBackend) Sync() error {
	return b.next.Sync()
}

func (b *contextMergeBackend) With(options ...Option) Backend {
	return &contextMergeBackend{
		next:      b.next.With(options...),
		extractor: b.extractor,
	}
}

// Close forwards to the wrapped backend when it owns a handle, mirroring
// MultiBackend.Close, so type-asserting the installed backend to io.Closer
// still releases a wrapped backend's file handle. It returns nil when the
// wrapped backend has no Close.
func (b *contextMergeBackend) Close() error {
	if closer, ok := b.next.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

// SlogLogger implements SlogBackend: when the wrapped backend has an slog
// bridge it returns a logger on [NewSlogHandler] whose records pass through the
// extractor, with options applied as by With. Otherwise it returns
// slog.Default(), so installing the result leaves slog unchanged.
func (b *contextMergeBackend) SlogLogger(options ...Option) *slog.Logger {
	return wrapperSlogLogger(b, options)
}
