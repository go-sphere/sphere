package httpz

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/storage/storageerr"
)

// ErrorParser is a function type that extracts error information for HTTP responses.
// It returns, in order, the application error code, the HTTP status code, and
// the user-facing message for err. AbortWithJsonError replaces a status outside
// 100–599 with 500, an empty message with the status text, and a code equal to
// the status (when err carries no httpx.CodeError) with 0. When the returned
// message is empty, a non-empty httpx.MessageError message in err's chain is
// used before the status text.
type ErrorParser func(error) (int32, int32, string)

// Both globals are read by AbortWithJsonError on every request and may be written
// from application setup code, so they are swapped atomically rather than left as
// plain variables.
var (
	defaultErrorParser atomic.Pointer[ErrorParser]
	debugMode          atomic.Bool
)

func init() {
	var parser ErrorParser = ParseError
	defaultErrorParser.Store(&parser)
}

// ParseError is the default ErrorParser: httpx.ParseError plus the HTTP
// status of sentinel errors defined below the transport layer, which carry no
// status of their own. It maps (via errors.Is):
//
//   - storageerr.ErrNotFound to 404;
//   - storageerr.ErrDestExists and storageerr.ErrFileNameInvalid to 400;
//   - context.DeadlineExceeded to 504. context.Canceled is left to
//     httpx.ParseError.
//
// An httpx.StatusError anywhere in err's chain takes precedence, so a handler
// that wraps a storage error with an explicit status keeps that status.
//
// A custom parser installed with SetDefaultErrorParser replaces this one
// entirely. It must fall back to ParseError, not httpx.ParseError, for errors
// it does not handle itself — otherwise a missing storage key renders as 500:
//
//	httpz.SetDefaultErrorParser(func(err error) (int32, int32, string) {
//		if ve, ok := errors.AsType[*protovalidate.ValidationError](err); ok {
//			return 0, http.StatusBadRequest, ve.Error()
//		}
//		return httpz.ParseError(err)
//	})
func ParseError(err error) (code int32, status int32, message string) {
	code, status, message = httpx.ParseError(err)
	if _, ok := errors.AsType[httpx.StatusError](err); ok {
		return code, status, message
	}
	switch {
	case errors.Is(err, storageerr.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, storageerr.ErrDestExists), errors.Is(err, storageerr.ErrFileNameInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
	}
	return code, status, message
}

// SetDefaultErrorParser sets the global error parser function for the package.
// A nil parser is ignored, leaving the current one in place. The parser
// replaces ParseError entirely; fall back to ParseError for unhandled errors.
// The parser is process-wide and swapped atomically, so it is safe to call
// while requests are served; it affects every later AbortWithJsonError call
// and SSE error event, except where [WithErrorPolicy] sets another parser.
func SetDefaultErrorParser(parser ErrorParser) {
	if parser == nil {
		return
	}
	defaultErrorParser.Store(&parser)
}

// SetDebugMode controls whether raw error details are exposed to clients.
// When disabled (the default), the ErrorResponse.Error field is left empty, so
// that unclassified error strings and panic details are not leaked to callers.
// Enable it only in development to include err.Error() in responses.
// ErrorResponse.Message is the same in both modes: the error's explicit
// user-facing message, or the generic status text. The setting is process-wide
// and safe for concurrent use; [WithErrorPolicy] overrides it per request.
func SetDebugMode(enabled bool) {
	debugMode.Store(enabled)
}

// DebugMode reports whether raw error details are exposed to clients.
func DebugMode() bool {
	return debugMode.Load()
}

// AbortWithJsonError writes an ErrorResponse and is the error path for
// WithJson/WithText/WithRecover. Status is clamped to 100–599 (invalid values
// become 500). A nil err logs a warning and writes a 500.
//
// When ctx.Committed reports true, the status and part of the body are on the
// wire, so AbortWithJsonError only logs err at Warn level and writes nothing;
// a second document would be appended to the body that was sent.
//
// When the request context's deadline has passed, err is treated as a timeout
// whatever the handler's last call happened to return: it is wrapped so
// errors.Is(err, context.DeadlineExceeded) holds, which ParseError maps to 504
// unless err carries an explicit status. The rendered error is kept on ctx for
// AbortedError.
//
// A Content-Type the handler had set describes the response it gave up, so it is
// replaced with the JSON one.
//
// Its signature matches httpx.ErrorHandler, so it can be installed as an
// engine's error handler (for example stdx.WithErrorHandler) to render errors
// returned by middleware with the same envelope.
func AbortWithJsonError(ctx httpx.Context, err error) {
	if ctx.Committed() {
		log.WarnContext(
			ctx.Context(),
			"AbortWithJsonError skipped: response already committed",
			log.Int("status", ctx.StatusCode()),
			log.Any("error", err),
		)
		return
	}
	// Responder.JSON keeps a Content-Type that is already set.
	ctx.SetHeader("Content-Type", "application/json; charset=utf-8")
	if err == nil {
		log.WarnContext(ctx.Context(), "AbortWithJsonError called with nil error")
		_ = ctx.JSON(http.StatusInternalServerError, ErrorResponse{
			Code:    0,
			Message: http.StatusText(http.StatusInternalServerError),
		})
		return
	}
	if errors.Is(ctx.Context().Err(), context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
	}
	ctx.Set(abortedErrorKey, err)
	status, resp := buildErrorResponse(errorPolicyOf(ctx), err)
	_ = ctx.JSON(status, resp)
}

// abortedErrorKey is the request state key AbortWithJsonError stores its error
// under.
const abortedErrorKey = "sphere.httpz.aborted_error"

// AbortedError returns the error AbortWithJsonError rendered for this request,
// or nil when it rendered none. WithJson, WithText, WithRecover and the other
// handler wrappers render a handler's error themselves and return nil to the
// chain, so this is how middleware that logs or meters a request learns that
// the handler failed, and why.
func AbortedError(ctx httpx.Context) error {
	err, _ := Value[error](ctx, abortedErrorKey)
	return err
}

// ErrorStatus reports the HTTP status AbortWithJsonError writes for err: the
// status from the parser installed with SetDefaultErrorParser (ParseError by
// default), with values outside 100–599 replaced by 500. A nil err reports 500.
// It does not see a policy installed with [WithErrorPolicy]; where the request
// is at hand use [ErrorStatusFor].
func ErrorStatus(err error) int {
	return errorStatus(nil, err)
}

// ErrorStatusFor is [ErrorStatus] under the policy [WithErrorPolicy] installed
// for ctx, if any. Middleware that logs or meters a handler error should use it
// so the recorded status matches the response.
func ErrorStatusFor(ctx httpx.Context, err error) int {
	return errorStatus(errorPolicyOf(ctx), err)
}

func errorStatus(policy *ErrorPolicy, err error) int {
	if err == nil {
		return http.StatusInternalServerError
	}
	_, status, _ := policy.parse(err)
	if status < 100 || status > 599 {
		return http.StatusInternalServerError
	}
	return int(status)
}

// buildErrorResponse maps err to an HTTP status and the standard
// ErrorResponse envelope using policy's parser and debug mode. It is
// shared by AbortWithJsonError and the in-stream SSE error frame so both
// paths render errors identically.
func buildErrorResponse(policy *ErrorPolicy, err error) (int, ErrorResponse) {
	code, status, message := policy.parse(err)
	if status < 100 || status > 599 {
		status = http.StatusInternalServerError
	}
	// Unify the semantics of ErrorResponse.Code: it carries an application
	// specific error code and is 0 when the error is unclassified, so the HTTP
	// status alone carries the transport-level semantics. A parser that reports
	// code == status has conflated the two and is normalized to 0; any other
	// code is taken as the parser's deliberate application code.
	if _, ok := errors.AsType[httpx.CodeError](err); !ok && code == status {
		code = 0
	}
	// Message is user-facing. Prefer the parser's message (a custom parser is
	// trusted application code and may localize or rewrite), then an explicit
	// MessageError, then the generic status text. The default parser never
	// returns raw err.Error() text, so driver and database strings cannot leak
	// here (TestAbortWithJsonError_UnclassifiedDoesNotLeak).
	if message == "" {
		if me, ok := errors.AsType[httpx.MessageError](err); ok && me.GetMessage() != "" {
			message = me.GetMessage()
		} else {
			message = http.StatusText(int(status))
		}
	}
	resp := ErrorResponse{
		Code:    int(code),
		Message: message,
	}
	if policy.debug() {
		resp.Error = err.Error()
	}
	return int(status), resp
}
