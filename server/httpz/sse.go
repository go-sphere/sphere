package httpz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/sphere/log"
)

// SSE event types used by WithSSE beyond the default (unnamed) message
// events. Clients must understand both: a stream always terminates with
// either a "done" or an "error" event; a missing terminator means the
// connection was interrupted.
const (
	// SSEEventDone terminates a successful stream. Its data is an empty
	// JSON object.
	SSEEventDone = "done"
	// SSEEventError terminates a failed stream. Its data is the standard
	// ErrorResponse envelope, rendered exactly like AbortWithJsonError
	// renders unary errors (parser, code normalization, debug mode).
	SSEEventError = "error"
)

// defaultSSEHeartbeat is the default comment-frame interval that keeps idle
// streams alive through proxies and load balancers.
const defaultSSEHeartbeat = 15 * time.Second

// errSSEStreamEnded is the cancel cause installed when the response-side
// pump stops (stream complete or client gone); sends observe it as their
// termination reason.
var errSSEStreamEnded = errors.New("httpz: SSE stream ended")

// SSEStream is the second phase of a WithSSE handler: a push-style producer
// that emits messages through send. It runs on its own goroutine and must
// only use values captured in phase one (the standard context, the bound
// request) — never the httpx.Context.
//
// send blocks until the response side takes the message, which it does only
// after writing the previous one (natural backpressure), and returns a non-nil
// error when the stream is dead (client disconnected, request canceled, an
// earlier message failed to write); the producer should stop promptly and
// return. A nil result therefore means the message was accepted, not that it
// reached the client. Returning nil terminates the stream with a "done" event; returning
// an error terminates it with an "error" event (or, when nothing was sent
// yet, with a plain JSON error response).
type SSEStream[T any] func(send func(T) error) error

type sseOptions struct {
	heartbeat   time.Duration
	retry       time.Duration
	eagerCommit bool
}

// SSEOption configures WithSSE. A nil SSEOption is ignored.
type SSEOption func(*sseOptions)

// WithSSEHeartbeat sets the interval between keep-alive comment frames on an
// idle stream. Zero or negative disables heartbeats. The default is 15s.
func WithSSEHeartbeat(d time.Duration) SSEOption {
	return func(o *sseOptions) {
		o.heartbeat = d
	}
}

// WithSSERetry advertises a client reconnection delay by emitting a "retry:"
// frame when the stream commits. The field has millisecond resolution, so a
// value below one millisecond (zero is the default) emits nothing.
func WithSSERetry(d time.Duration) SSEOption {
	return func(o *sseOptions) {
		o.retry = d
	}
}

// WithSSEEagerCommit commits the event stream as soon as the handler runs,
// before the producer's first message. By default the response stays
// uncommitted until the first send, which lets a producer error before any
// message become a regular JSON error status; the cost is that an idle
// stream — one whose backfill is empty and that never sends until an event
// arrives later — never commits, so its heartbeat never starts and proxies
// may drop it. Enable this for push-style endpoints that must hold the
// connection open across arbitrary silence: the response is then always a
// committed 200 stream, and errors surface as in-stream "error" events.
func WithSSEEagerCommit() SSEOption {
	return func(o *sseOptions) {
		o.eagerCommit = true
	}
}

const streamShutdownKey = "sphere.httpz.stream_shutdown"

// errStreamShutdown is the cancel cause of a stream ended by WithStreamShutdown,
// and the 503 answered when that happens before the stream has started.
var errStreamShutdown = httpx.WithStatus(http.StatusServiceUnavailable, errors.New("httpz: server is shutting down"), "server is shutting down")

// WithStreamShutdown returns middleware that ends the [WithSSE] streams passing
// through it when ctx is done; other requests are not affected. An engine's
// Stop waits for requests in flight, so one open stream holds it until its
// deadline. Cancel ctx just before calling Stop to avoid that:
//
//	streams, endStreams := context.WithCancel(context.Background())
//	engine.Use(httpz.WithStreamShutdown(streams))
//	// on shutdown
//	endStreams()
//	err := engine.Stop(stopCtx)
//
// The producer's context is canceled and the response ends without a "done" or
// "error" event, which tells the client that the stream was interrupted and may
// be reopened. A stream that has not sent anything yet answers 503.
func WithStreamShutdown(ctx context.Context) httpx.Middleware {
	return func(next httpx.Handler) httpx.Handler {
		return func(reqCtx httpx.Context) error {
			reqCtx.Set(streamShutdownKey, ctx)
			return next(reqCtx)
		}
	}
}

// withStreamShutdown returns the request's context, canceled as well when the
// context installed by WithStreamShutdown is done, and a function that stops
// watching the latter.
func withStreamShutdown(ctx httpx.Context) (context.Context, func()) {
	shutdown, ok := Value[context.Context](ctx, streamShutdownKey)
	if !ok {
		return ctx.Context(), func() {}
	}
	streamCtx, cancel := context.WithCancelCause(ctx.Context())
	stop := context.AfterFunc(shutdown, func() { cancel(errStreamShutdown) })
	return streamCtx, func() { stop() }
}

// WithSSE wraps a two-phase server-streaming handler as an httpx handler
// producing a Server-Sent Events response.
//
// Phase one (prepare) runs on the handler goroutine with the httpx.Context:
// bind and validate the request there. A prepare error is rendered by
// AbortWithJsonError as a regular JSON error status — nothing has been
// committed yet.
//
// Phase two (the returned SSEStream) runs on its own goroutine. The response
// is committed lazily on the first send: an SSEStream error before any send
// still produces a plain JSON error status, while a later error is delivered
// in-stream as a terminal "error" event (the HTTP status is already 200 by
// then). A successful stream — including one that never sends — terminates
// with a "done" event. WithSSEEagerCommit commits the response up front for
// endpoints that must hold idle connections open; see its doc for the
// trade-off. Messages are encoded with the same JSON encoding as WithJson and
// delivered as unnamed (default "message" type) events.
//
// Operational notes: the wrapper emits heartbeat comments (see
// WithSSEHeartbeat) so idle streams survive proxy idle timeouts, and the
// response sets X-Accel-Buffering: no for nginx-style proxies; other
// buffering middleware (e.g. gzip) must be skipped for these routes. The
// server's write timeout must exceed the stream lifetime. Producers must honor
// send errors and context cancellation. Graceful shutdown waits for in-flight
// streams until its deadline unless [WithStreamShutdown] ends them.
func WithSSE[T any](prepare func(ctx httpx.Context) (SSEStream[T], error), opts ...SSEOption) httpx.Handler {
	conf := sseOptions{heartbeat: defaultSSEHeartbeat}
	for _, opt := range opts {
		if opt != nil {
			opt(&conf)
		}
	}
	return WithRecover("WithSSE panic", func(ctx httpx.Context) error {
		if _, ok := httpx.AsStreamer(ctx); !ok {
			// Fail before running prepare: without the capability the
			// endpoint cannot work at all, and a JSON 500 beats a panic.
			return httpx.InternalServerError(httpx.ErrStreamerNotSupported, "streaming is not supported by this server")
		}
		handlerCtx := ctx.Context()
		reqCtx, unwatch := withStreamShutdown(ctx)
		prodCtx, cancel := context.WithCancelCause(reqCtx)
		// The producer context is canceled on every way out, also where the pump
		// outlives the handler, so it is what releases the shutdown watch.
		context.AfterFunc(prodCtx, unwatch)
		ctx.SetContext(prodCtx)
		started := false
		defer func() {
			if !started {
				ctx.SetContext(handlerCtx)
				cancel(nil)
			}
		}()
		stream, err := prepare(ctx)
		ctx.SetContext(handlerCtx)
		if err != nil {
			return err
		}
		if stream == nil {
			return httpx.NewInternalServerError("WithSSE prepare returned a nil stream")
		}
		started = true
		// Read here: the pump may run after the handler returned, when ctx is
		// no longer valid.
		policy := errorPolicyOf(ctx)

		frames := make(chan T)
		result := make(chan error, 1)
		// done closes once result holds the stream's outcome. frames is never
		// closed: a helper goroutine may still call send after the stream
		// function returned, and a send on a closed channel would panic.
		done := make(chan struct{})
		// sendMu orders sends against the stream's return. A send holds the read
		// side while it hands a frame to the pump; the producer takes the write
		// side once the stream function returned and then sets ended, so a send
		// that starts after the return can never be accepted by the pump racing
		// the done signal. A send already in flight when the stream returns
		// completes normally and its frame is delivered.
		var (
			sendMu sync.RWMutex
			ended  bool
		)

		go func() {
			defer close(done)
			defer func() {
				if r := recover(); r != nil {
					// The producer goroutine has no net/http recovery above
					// it, so even http.ErrAbortHandler must be absorbed here;
					// it still terminates the stream via the error frame.
					log.ErrorContext(
						reqCtx,
						"WithSSE stream panic",
						log.Any("error", r),
						log.String("stack", string(debug.Stack())),
					)
					result <- panicError()
				}
			}()
			send := func(msg T) error {
				sendMu.RLock()
				defer sendMu.RUnlock()
				if ended {
					// The stream function already returned: wait for the
					// teardown and report why, as for any other dead stream.
					<-prodCtx.Done()
					return context.Cause(prodCtx)
				}
				// Check for death first: a pump still receiving after cancel
				// makes both select cases ready at once, and Go picks
				// pseudo-randomly, letting send report nil on a dead stream
				// about half the time.
				if err := context.Cause(prodCtx); err != nil {
					return err
				}
				select {
				case frames <- msg:
					return nil
				case <-prodCtx.Done():
					return context.Cause(prodCtx)
				}
			}
			err := func() error {
				// Also runs when stream panics, so a late send cannot slip
				// through on the panic path.
				defer func() {
					sendMu.Lock()
					ended = true
					sendMu.Unlock()
				}()
				return stream(send)
			}()
			result <- err
		}()

		// Eager mode commits before the first frame: the pump waits for the
		// producer itself. A pre-frame producer error is delivered in-stream
		// as an "error" event rather than a JSON status, because the response
		// is already committed — the point of the mode.
		if conf.eagerCommit {
			return serveSSE(ctx, conf, cancel, func(w *httpx.SSEWriter) error {
				return pumpSSEEager(w, conf, reqCtx, policy, frames, done, result, cancel)
			})
		}

		// Gate: hold the response uncommitted until the producer either
		// emits its first message or finishes.
		select {
		case <-done:
			cancel(errSSEStreamEnded)
			if err := <-result; err != nil {
				return err // pre-frame failure: plain JSON error status
			}
			return serveSSE(ctx, conf, cancel, func(w *httpx.SSEWriter) error {
				return w.SendJSON(SSEEventDone, struct{}{})
			})
		case first := <-frames:
			// Encode the first frame before the response commits. A message
			// that cannot be JSON-serialized is a handler programming error;
			// once the stream is committed it can only surface as a log line
			// behind an empty 200 stream. Failing here keeps the error on the
			// WithRecover path, which renders a plain JSON 500.
			rawFirst, err := json.Marshal(first)
			if err != nil {
				cancel(errSSEStreamEnded)
				drainSSE(result)
				return fmt.Errorf("httpz: WithSSE first message is not JSON-serializable: %w", err)
			}
			return serveSSE(ctx, conf, cancel, func(w *httpx.SSEWriter) error {
				return pumpSSE(w, conf, reqCtx, policy, first, json.RawMessage(rawFirst), frames, done, result, cancel)
			})
		case <-reqCtx.Done():
			cancel(context.Cause(reqCtx))
			drainSSE(result)
			// No explicit status: the error parser maps the cause, so a
			// deadline renders 504 like any other handler's.
			return fmt.Errorf("httpz: request canceled before the stream started: %w", context.Cause(reqCtx))
		}
	})
}

// serveSSE commits the event stream and runs fn, optionally prefixed with a
// retry frame. Once ServerSentEvents has been called the response is
// committed on the sync adapters and owned by the framework on fiber, so
// errors from this point are not returned to the WithRecover error path —
// write failures normally just mean the client went away. They are logged at
// Error level because an aborted stream after commit is invisible to the
// client-side caller: the response already carries 200, so a later failure
// would otherwise leave no trace louder than a Debug line. A first-frame
// encode failure never reaches this point: WithSSE detects it in the gate
// before committing.
func serveSSE(ctx httpx.Context, conf sseOptions, cancel context.CancelCauseFunc, fn func(w *httpx.SSEWriter) error) error {
	// Fiber runs the callback after the handler returned and drops its error, so
	// a failure has to cancel the producer from inside the callback; the error
	// returned by ServerSentEvents only covers a failure to start the stream.
	reqCtx := ctx.Context()
	var reported atomic.Bool
	fail := func(err error) {
		// The pump cancels the producer itself, but a failure before it ran (the
		// retry frame, the initial flush) never reaches it.
		cancel(err)
		reported.Store(true)
		log.ErrorContext(reqCtx, "httpz: SSE stream terminated with error", log.Err(err))
	}
	err := httpx.ServerSentEvents(ctx, func(w *httpx.SSEWriter) error {
		// A retry below the field's millisecond resolution encodes to an empty
		// event, which Send rejects.
		if conf.retry >= time.Millisecond {
			if err := w.Send(&httpx.SSEEvent{Retry: conf.retry}); err != nil {
				fail(err)
				return err
			}
		}
		err := fn(w)
		if err != nil {
			fail(err)
		}
		return err
	})
	if err != nil && !ctx.Committed() {
		cancel(err)
		return err
	}
	if err != nil && !reported.Load() {
		fail(err)
	}
	return nil
}

// pumpSSE is the response-side pump: it writes the first message, then
// forwards producer messages, heartbeats, and the terminal done/error event.
// All response writes happen here, on the single goroutine the adapter runs
// the stream callback on.
func pumpSSE[T any](
	w *httpx.SSEWriter,
	conf sseOptions,
	reqCtx context.Context,
	policy *ErrorPolicy,
	first T,
	firstRaw json.RawMessage,
	frames <-chan T,
	done <-chan struct{},
	result <-chan error,
	cancel context.CancelCauseFunc,
) error {
	defer cancel(errSSEStreamEnded)
	abort := func(reason error) error {
		cancel(reason)
		drainSSE(result)
		return reason
	}

	var firstErr error
	if firstRaw != nil {
		firstErr = w.SendJSON("", firstRaw)
	} else {
		firstErr = w.SendJSON("", first)
	}
	if firstErr != nil {
		// Best effort terminator: in eager-commit mode the first frame was not
		// pre-marshaled in the gate, so an encode failure reaches pumpSSE with
		// the stream already committed and the client still listening.
		_, resp := buildErrorResponse(policy, firstErr)
		_ = w.SendJSON(SSEEventError, resp)
		return abort(firstErr)
	}

	var ticker *time.Ticker
	var heartbeat <-chan time.Time
	if conf.heartbeat > 0 {
		ticker = time.NewTicker(conf.heartbeat)
		defer ticker.Stop()
		heartbeat = ticker.C
	}

	for {
		select {
		case <-done:
			return finishSSE(w, reqCtx, policy, <-result)
		case msg := <-frames:
			if err := w.SendJSON("", msg); err != nil {
				// Best effort terminator: the failure can be an encode error
				// with the client still listening (only a write error means it
				// is gone), and the documented contract is a terminal "error"
				// event. A second failure is ignored for the same reason.
				_, resp := buildErrorResponse(policy, err)
				_ = w.SendJSON(SSEEventError, resp)
				return abort(err)
			}
			// Heartbeats are for idle streams; a message already kept the
			// connection alive.
			if ticker != nil {
				ticker.Reset(conf.heartbeat)
			}
		case <-heartbeat:
			if err := w.Comment(""); err != nil {
				return abort(err)
			}
		case <-reqCtx.Done():
			// The client went away or the request was canceled: routine, not
			// a stream failure worth an Error log (same as pumpSSEEager).
			cancel(context.Cause(reqCtx))
			drainSSE(result)
			return nil
		}
	}
}

// pumpSSEEager is the response-side pump for eager-commit streams: the
// response is already committed, so it first waits for the producer's first
// frame (or its completion / the request context), then hands off to the same
// pump loop pumpSSE runs from that frame onward.
//
// Heartbeats must run during this wait. The reason eager-commit exists is
// that an idle producer — empty backfill, first event arrives later — would
// otherwise hold a committed stream with no traffic, and proxies would drop
// it. pumpSSE only starts its ticker after the first message, so the wait
// loop has to keep the connection alive itself.
func pumpSSEEager[T any](
	w *httpx.SSEWriter,
	conf sseOptions,
	reqCtx context.Context,
	policy *ErrorPolicy,
	frames <-chan T,
	done <-chan struct{},
	result <-chan error,
	cancel context.CancelCauseFunc,
) error {
	// Release the producer context on every exit, like pumpSSE does. cancel is
	// idempotent and first-cause-wins, so the explicit cancel calls below (and
	// the one pumpSSE defers after handoff) keep their cause.
	defer cancel(errSSEStreamEnded)
	var ticker *time.Ticker
	var heartbeat <-chan time.Time
	if conf.heartbeat > 0 {
		ticker = time.NewTicker(conf.heartbeat)
		defer ticker.Stop()
		heartbeat = ticker.C
	}

	for {
		select {
		case <-done:
			if ticker != nil {
				ticker.Stop()
			}
			// The producer finished without sending anything. Deliver its
			// outcome as the terminal event: the response is committed, so
			// there is no JSON status left to fall back on.
			return finishSSE(w, reqCtx, policy, <-result)
		case first := <-frames:
			if ticker != nil {
				ticker.Stop()
			}
			return pumpSSE(w, conf, reqCtx, policy, first, nil, frames, done, result, cancel)
		case <-heartbeat:
			if err := w.Comment(""); err != nil {
				cancel(err)
				drainSSE(result)
				return err
			}
		case <-reqCtx.Done():
			cancel(context.Cause(reqCtx))
			drainSSE(result)
			return nil
		}
	}
}

// finishSSE ends a committed stream whose producer returned err: a "done"
// event, or an "error" event carrying the envelope AbortWithJsonError would
// render. An error that maps to a 5xx is logged, because the response already
// carries 200 and the client only ever sees the sanitized envelope.
//
// When the request context has ended, the producer returned because of it and
// the pump's select could as well have taken the reqCtx case, so the stream
// ends the way that case does: no terminal event, no error log.
func finishSSE(w *httpx.SSEWriter, reqCtx context.Context, policy *ErrorPolicy, err error) error {
	if reqCtx.Err() != nil {
		return nil
	}
	if err == nil {
		return w.SendJSON(SSEEventDone, struct{}{})
	}
	status, resp := buildErrorResponse(policy, err)
	if status >= http.StatusInternalServerError {
		log.ErrorContext(reqCtx, "httpz: SSE stream failed", log.Int("status", status), log.Err(err))
	}
	return w.SendJSON(SSEEventError, resp)
}

// drainSSE waits for the producer's result so its goroutine has exited. The
// caller must have canceled the producer context first: send then returns the
// cancellation cause instead of blocking on frames, so nothing needs draining.
// The stream's error is dropped: the caller already reported the reason
// through abort or the pump.
func drainSSE(result <-chan error) {
	<-result //nolint:errcheck // dropped on purpose; the caller already reported the reason
}
