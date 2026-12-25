package logger

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/server/httpz"
)

// UnmatchedRoute is the route attr value logged when the request matched no
// route pattern, so the field stays low-cardinality.
const UnmatchedRoute = "unmatched"

// logWith writes through the Context methods when lg implements
// log.ContextLogger, so request-scoped attrs (see log.ContextWithAttrs) and
// trace correlation reach the backend; otherwise it uses the plain methods.
func logWith(lg log.BaseLogger, ctx httpx.Context, level log.Level, msg string, attrs []log.Attr) {
	if cl, ok := lg.(log.ContextLogger); ok {
		c := ctx.Context()
		if level == log.LevelError {
			cl.ErrorContext(c, msg, attrs...)
		} else {
			cl.InfoContext(c, msg, attrs...)
		}
		return
	}
	if level == log.LevelError {
		lg.Error(msg, attrs...)
	} else {
		lg.Info(msg, attrs...)
	}
}

type config struct {
	noQuery   bool
	queryKeys map[string]struct{} // nil logs the raw query
}

// Option configures [New]. A nil Option is ignored.
type Option func(*config)

// WithoutQuery drops the query attr from access entries. Use it when query
// strings can carry credentials or personal data (tokens, signed URLs, search
// terms) that must not reach the log sinks.
func WithoutQuery() Option {
	return func(c *config) { c.noQuery = true }
}

// WithQueryKeys logs only the named query parameters. The query attr becomes
// those parameters re-encoded (sorted by name, percent-encoded); every other
// parameter, and any pair that does not decode, is left out, so a request
// carrying none of the names logs an empty query. Names are matched exactly.
// Calling it with no names logs an empty query for every request.
func WithQueryKeys(keys ...string) Option {
	set := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		set[k] = struct{}{}
	}
	return func(c *config) { c.queryKeys = set }
}

// filterQuery returns the parameters of raw whose names are in keys.
func filterQuery(raw string, keys map[string]struct{}) string {
	if raw == "" || len(keys) == 0 {
		return ""
	}
	// ParseQuery reports the first malformed pair but still returns the pairs
	// that decoded; the malformed ones are simply not logged.
	values, _ := url.ParseQuery(raw)
	for name := range values {
		if _, ok := keys[name]; !ok {
			delete(values, name)
		}
	}
	return values.Encode()
}

// Log is [New] without options: the raw query string is logged as received.
func Log(lg log.BaseLogger) httpx.Middleware {
	return New(lg)
}

// New returns middleware that writes one access log after the downstream chain.
// The level follows the status the client receives: Error for 5xx, Info
// otherwise, so a 404 or a 401 is not an Error entry while a 500 is, whether the
// chain returned an error (which is still returned to the caller) or a handler
// wrapper rendered it. A request that failed with context.Canceled because its
// client went away is Info as well, whatever the status. An error, from either
// source, is the error attr. Each entry includes status, method, path, query,
// client IP, user-agent, and latency; the message is the request path, with
// control characters escaped. Path and query are captured before the chain runs. The route attr is the matched
// pattern (FullPath), or UnmatchedRoute when none matched, so it is safe as a
// metrics-style label. When lg implements log.ContextLogger the entry is
// written with InfoContext or ErrorContext using the request's context. When
// the chain returns an error before the response is committed, the status
// logged is the one httpz.ErrorStatusFor resolves, which consults a parser
// installed with httpz.WithErrorPolicy or httpz.SetDefaultErrorParser.
//
// An error that httpz.WithJson, WithText or another httpz wrapper rendered
// itself never reaches the chain; the entry still carries it as the error attr.
//
// The query attr is the raw query string unless [WithoutQuery] or
// [WithQueryKeys] narrows it. A nil lg logs to a stdio logger.
func New(lg log.BaseLogger, opts ...Option) httpx.Middleware {
	if lg == nil {
		lg = log.NewLogger(log.NewStdioBackend())
	}
	var cfg config
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			start := time.Now()
			// Held from here: an inner layer may replace the request context with
			// one it cancels itself, as the deadline middleware does.
			reqCtx := ctx.Context()
			// Capture path and query before the chain: downstream middleware can
			// rewrite the request URL the same way gin-contrib/zap snapshots them
			// first.
			path := ctx.Path()
			var query string
			if !cfg.noQuery {
				query = ctx.RawQuery()
				if cfg.queryKeys != nil {
					query = filterQuery(query, cfg.queryKeys)
				}
			}
			chainErr := next(ctx)
			err := chainErr
			status := responseStatus(ctx, chainErr)
			// FullPath is read after the chain: routers resolve the pattern
			// while routing, and middleware registered globally runs before
			// that on some adapters.
			route := ctx.FullPath()
			if route == "" {
				route = UnmatchedRoute
			}
			attrs := make([]log.Attr, 0, 9)
			attrs = append(attrs,
				log.Int("status", status),
				log.String("method", ctx.Method()),
				log.String("path", path),
				log.String("route", route),
			)
			if !cfg.noQuery {
				attrs = append(attrs, log.String("query", query))
			}
			attrs = append(attrs,
				log.String("ip", ctx.ClientIP()),
				log.String("user-agent", ctx.Header("User-Agent")),
				log.Duration("latency", time.Since(start)),
			)
			// A handler wrapper rendered the handler's error itself and returned
			// nil; this entry is the only place its cause can appear.
			if err == nil {
				err = httpz.AbortedError(ctx)
			}
			if err != nil {
				attrs = append(attrs, log.Err(err))
			}
			level := log.LevelInfo
			clientLeft := errors.Is(err, context.Canceled) && errors.Is(reqCtx.Err(), context.Canceled)
			if status >= http.StatusInternalServerError && !clientLeft {
				level = log.LevelError
			}
			logWith(lg, ctx, level, escapeControl(path), attrs)
			return chainErr
		}
	}
}

// escapeControl escapes a string that holds control characters as a Go string
// literal would. A console encoder writes the message as it is, and a line
// break decoded from the path would forge a log entry.
func escapeControl(s string) string {
	if !strings.ContainsFunc(s, unicode.IsControl) {
		return s
	}
	quoted := strconv.Quote(s)
	return quoted[1 : len(quoted)-1]
}

// responseStatus reports the status the client will see. Where the response is
// already committed the recorded status is authoritative: a later error is not
// rendered over it. Otherwise an error the chain returned is rendered later by
// the engine, so the status httpz.ErrorStatusFor resolves — the one
// httpz.AbortWithJsonError writes with the installed error parser — wins over
// any status set but not yet written.
func responseStatus(ctx httpx.Context, err error) int {
	if err != nil && !ctx.Committed() {
		return httpz.ErrorStatusFor(ctx, err)
	}
	return ctx.StatusCode()
}

// RecoveryLog returns middleware that recovers panics from the downstream chain.
// The panic is logged with Error with the panic value; when stack is true
// the entry also includes a stack trace. The request is finished as a JSON 500
// error envelope via httpz.AbortWithJsonError, unless the response is already
// committed, in which case nothing more is written. The middleware returns nil,
// so enclosing middleware sees a successful chain; use RecoveryLogErr to
// surface the panic as an error. A response cut short by a panic while it was
// being streamed still ends normally on the wire, so its client cannot tell it
// from a complete one. When lg implements log.ContextLogger the entry
// is written with ErrorContext using the request's context. Like
// httpz.WithRecover, it re-panics http.ErrAbortHandler without logging it, so
// net/http can drop the connection.
func RecoveryLog(lg log.BaseLogger, stack bool) httpx.Middleware {
	return recoveryLog(lg, stack, false)
}

// PanicError is the error RecoveryLogErr returns for a recovered panic.
type PanicError struct {
	// Value is the value passed to panic.
	Value any
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("panic: %v", e.Value)
}

// Unwrap returns Value when it is an error, so errors.Is and errors.As see
// through a panic(err).
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

// RecoveryLogErr behaves like RecoveryLog — same logging, same JSON 500 error
// envelope — but returns a *PanicError for a recovered panic instead of nil,
// so enclosing middleware (for example Log) records the request as failed.
func RecoveryLogErr(lg log.BaseLogger, stack bool) httpx.Middleware {
	return recoveryLog(lg, stack, true)
}

func recoveryLog(lg log.BaseLogger, stack, asError bool) httpx.Middleware {
	if lg == nil {
		lg = log.NewLogger(log.NewStdioBackend())
	}
	return func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) (err error) {
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				httpz.HandlePanic(ctx, rec, stack,
					func(rec any, st string) {
						attrs := []log.Attr{log.Any("error", rec)}
						if stack {
							attrs = append(attrs, log.String("stack", st))
						}
						logWith(lg, ctx, log.LevelError, "[Recovery from panic]", attrs)
					},
					httpz.AbortWithPanic,
				)
				if asError {
					err = &PanicError{Value: rec}
				}
			}()
			return next(ctx)
		}
	}
}
