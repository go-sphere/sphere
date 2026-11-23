package httpz

import (
	"errors"
	"net/http"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/sphere/log"
)

var errInternalServerPanic = errors.New("ServerError:PANIC")

// panicError is the error a recovered panic is reported as.
func panicError() error {
	return httpx.InternalServerError(errInternalServerPanic, "internal server error")
}

// AbortWithPanic finishes a request whose handler panicked: it renders the
// standard 500 envelope through AbortWithJsonError. It is the render step of
// HandlePanic for every recover site (WithRecover, logger.RecoveryLog), so a
// recovered panic looks the same on the wire wherever it is caught. The panic
// value is never part of the response.
func AbortWithPanic(ctx httpx.Context) {
	AbortWithJsonError(ctx, panicError())
}

// Value retrieves a typed value stored under key in the request-scoped
// httpx context store (ctx.Set / ctx.Get). It returns the zero value and false
// when the key is missing or the stored value is not a T.
func Value[T any](ctx httpx.Context, key string) (T, bool) {
	v, exists := ctx.Get(key)
	var zero T
	if !exists {
		return zero, false
	}
	if i, ok := v.(T); ok {
		return i, true
	}
	return zero, false
}

// WithRecover wraps an httpx handler with panic recovery and error rendering.
// A non-nil error from handler is written with AbortWithJsonError. A panic is
// logged at Error level under message, with the panic value and stack, and
// written as a JSON 500 — except http.ErrAbortHandler, which is re-panicked so
// net/http can drop the connection. If handler already committed the response
// before failing, the error is logged and nothing more is written (see
// AbortWithJsonError). The returned handler always returns nil, so the
// engine's error handler never sees errors that WithRecover rendered.
func WithRecover(message string, handler func(ctx httpx.Context) error) httpx.Handler {
	return func(ctx httpx.Context) error {
		defer func() {
			if rec := recover(); rec != nil {
				HandlePanic(ctx, rec, true,
					func(rec any, stack string) {
						log.ErrorContext(
							ctx.Context(),
							message,
							log.Any("error", rec),
							log.String("stack", stack),
						)
					},
					AbortWithPanic,
				)
			}
		}()
		err := handler(ctx)
		if err != nil {
			AbortWithJsonError(ctx, err)
		}
		return nil
	}
}

// WithJson wraps a (T, error) handler as an httpx handler that writes
// DataResponse[T] with Success set on success and AbortWithJsonError on
// failure. Panics are handled as described on WithRecover.
//
// The success status is 200 unless the handler set a status in the 200–599
// range through ctx.Status (for example 201). A status of 204 or 304 is
// written with no body instead of the envelope. When the handler already
// committed the response itself (a redirect, a file), nothing more is written.
func WithJson[T any](handler func(ctx httpx.Context) (T, error)) httpx.Handler {
	return WithRecover("WithJson panic", func(ctx httpx.Context) error {
		data, err := handler(ctx)
		if err != nil {
			return err
		}
		if ctx.Committed() {
			return nil
		}
		status := resolveSuccessStatus(ctx)
		if status == http.StatusNoContent || status == http.StatusNotModified {
			return ctx.NoContent(status)
		}
		return ctx.JSON(status, DataResponse[T]{
			Success: true,
			Data:    data,
		})
	})
}

// WithText wraps a (string, error) handler as an httpx handler that writes
// the string as a text response on success and AbortWithJsonError on failure.
// Like WithJson, the success status is 200 unless the handler set a status in
// the 200–599 range through ctx.Status (for example 201), and 204 or 304 is
// written with no body. Nothing is written when the handler already committed
// the response. Panics are handled as described on WithRecover.
func WithText(handler func(ctx httpx.Context) (string, error)) httpx.Handler {
	return WithRecover("WithText panic", func(ctx httpx.Context) error {
		data, err := handler(ctx)
		if err != nil {
			return err
		}
		if ctx.Committed() {
			return nil
		}
		status := resolveSuccessStatus(ctx)
		if status == http.StatusNoContent || status == http.StatusNotModified {
			return ctx.NoContent(status)
		}
		return ctx.Text(status, data)
	})
}

// resolveSuccessStatus returns a valid status set via ctx.Status (200–599) or
// defaults to 200 OK.
func resolveSuccessStatus(ctx httpx.Context) int {
	if code := ctx.StatusCode(); code >= 200 && code <= 599 {
		return code
	}
	return http.StatusOK
}
