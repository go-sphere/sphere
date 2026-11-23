package selector

import (
	"slices"

	"github.com/go-sphere/httpx"
)

// Matcher defines the interface for request matching logic.
// Implementations determine whether a given request context matches specific criteria.
// Match runs on the request path, possibly concurrently, and should not write
// the response.
type Matcher interface {
	Match(ctx httpx.Context) bool
}

// MatchFunc is a function type that implements the Matcher interface.
// This allows functions to be used directly as matchers without defining new types.
type MatchFunc func(ctx httpx.Context) bool

// Match implements the Matcher interface for MatchFunc.
func (m MatchFunc) Match(ctx httpx.Context) bool {
	if m == nil {
		return false
	}
	return m(ctx)
}

// NewContextMatcher matches when the httpx context value for key equals value.
// The stored value must have type T.
func NewContextMatcher[T comparable](key string, value T) Matcher {
	return MatchFunc(func(ctx httpx.Context) bool {
		if ctx == nil {
			return false
		}
		v, ok := ctx.Get(key)
		if !ok {
			return false
		}
		typedValue, ok := v.(T)
		if !ok {
			return false
		}
		return typedValue == value
	})
}

// NewLogicalNotMatcher creates a matcher that inverts the result of another matcher.
func NewLogicalNotMatcher(matcher Matcher) Matcher {
	return MatchFunc(func(ctx httpx.Context) bool {
		if matcher == nil {
			return false
		}
		return !matcher.Match(ctx)
	})
}

// NewLogicalOrMatcher returns a matcher that is true if any matcher matches. An empty list is false.
func NewLogicalOrMatcher(matchers ...Matcher) Matcher {
	matchers = slices.Clone(matchers)
	return MatchFunc(func(ctx httpx.Context) bool {
		for _, m := range matchers {
			if m != nil && m.Match(ctx) {
				return true
			}
		}
		return false
	})
}

// NewLogicalAndMatcher returns a matcher that is true only if every matcher matches. An empty list is true.
func NewLogicalAndMatcher(matchers ...Matcher) Matcher {
	matchers = slices.Clone(matchers)
	return MatchFunc(func(ctx httpx.Context) bool {
		for _, m := range matchers {
			if m == nil || !m.Match(ctx) {
				return false
			}
		}
		return true
	})
}

// NewSelectorMiddleware returns one wrapper per input middleware: each wrapper
// runs the inner middleware only when matcher.Match is true, and otherwise
// continues the chain directly. A nil matcher (including a nil MatchFunc)
// matches every request, so a matcher that was never assigned cannot silently
// switch the wrapped middleware (typically authentication) off. A matcher that
// is built from a nil one, such as NewLogicalNotMatcher(nil), answers false as
// usual. Each wrapper evaluates matcher independently,
// so matcher runs once per wrapped middleware per request. Pass the result to
// Use with the spread operator:
//
//	router.Use(selector.NewSelectorMiddleware(matcher, authMiddleware, permissionMiddleware)...)
func NewSelectorMiddleware(matcher Matcher, middlewares ...httpx.Middleware) []httpx.Middleware {
	// A nil MatchFunc is a non-nil interface that answers false; for the
	// wrapper it is as unassigned as an untyped nil.
	if f, ok := matcher.(MatchFunc); ok && f == nil {
		matcher = nil
	}
	val := make([]httpx.Middleware, 0, len(middlewares))
	for _, m := range middlewares {
		if m == nil {
			continue
		}
		val = append(val, func(next httpx.Handler) httpx.Handler {
			// Composed once at registration, so a request only pays for the
			// match.
			matched := m(next)
			return func(ctx httpx.Context) error {
				if matcher == nil || matcher.Match(ctx) {
					return matched(ctx)
				}
				return next(ctx)
			}
		})
	}
	return val
}
