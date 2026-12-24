package httpz

import "github.com/go-sphere/httpx"

// ErrorPolicy is how errors are rendered for the requests [WithErrorPolicy]
// covers. It replaces both process-wide settings for them.
type ErrorPolicy struct {
	// Parser maps errors as [SetDefaultErrorParser] describes. When nil, the
	// process-wide parser is used.
	Parser ErrorParser
	// Debug exposes raw error text to clients, as [SetDebugMode] does. False
	// hides it even when the process-wide debug mode is on.
	Debug bool
}

const errorPolicyKey = "sphere.httpz.error_policy"

// WithErrorPolicy returns middleware that applies policy to the requests
// passing through it, so engines or route groups in one process can render the
// same error differently. The policy covers [AbortWithJsonError], and through
// it the handler wrappers and an engine error handler it is installed as, SSE
// error events, and [ErrorStatusFor]. An inner policy replaces an outer one.
//
// Install it on the engine to cover unmatched routes too. A request refused
// before any middleware runs, such as one declaring a body over the engine's
// size limit, is rendered with the process-wide settings.
func WithErrorPolicy(policy ErrorPolicy) httpx.Middleware {
	return func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			ctx.Set(errorPolicyKey, &policy)
			return next(ctx)
		}
	}
}

// errorPolicyOf returns the policy installed for the request, or nil when the
// process-wide settings apply.
func errorPolicyOf(ctx httpx.Context) *ErrorPolicy {
	policy, _ := Value[*ErrorPolicy](ctx, errorPolicyKey)
	return policy
}

func (p *ErrorPolicy) parse(err error) (code, status int32, message string) {
	if p != nil && p.Parser != nil {
		return p.Parser(err)
	}
	return (*defaultErrorParser.Load())(err)
}

func (p *ErrorPolicy) debug() bool {
	if p != nil {
		return p.Debug
	}
	return debugMode.Load()
}
