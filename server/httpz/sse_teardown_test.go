package httpz

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/stdx"
	"github.com/go-sphere/sphere/log"
)

// breakableWriter fails every write once broken is set, as a connection whose
// client went away without the server having noticed yet.
type breakableWriter struct {
	*httptest.ResponseRecorder
	broken atomic.Bool
}

func (w *breakableWriter) Write(p []byte) (int, error) {
	if w.broken.Load() {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

// TestWithSSETeardownWaitsForTheProducer pins every way a stream can die while
// its producer is still running: the producer's context is canceled with the
// reason, a failed write is logged, and the handler returns only after the producer did, so nothing the
// producer uses outlives the request.
func TestWithSSETeardownWaitsForTheProducer(t *testing.T) {
	gone := errors.New("client gone")
	heartbeat := WithSSEHeartbeat(5 * time.Millisecond)

	for name, tc := range map[string]struct {
		opts  []SSEOption
		sends int  // messages accepted before the stream is broken
		again bool // the producer then sends once more instead of waiting
		kill  func(w *breakableWriter, cancel context.CancelCauseFunc)
		want  error
	}{
		"message write fails": {
			opts: []SSEOption{WithSSEHeartbeat(0)}, sends: 1, again: true,
			kill: func(w *breakableWriter, _ context.CancelCauseFunc) { w.broken.Store(true) },
			want: io.ErrClosedPipe,
		},
		"heartbeat write fails": {
			opts: []SSEOption{heartbeat}, sends: 1,
			kill: func(w *breakableWriter, _ context.CancelCauseFunc) { w.broken.Store(true) },
			want: io.ErrClosedPipe,
		},
		"heartbeat write fails before the first message": {
			opts: []SSEOption{heartbeat, WithSSEEagerCommit()},
			kill: func(w *breakableWriter, _ context.CancelCauseFunc) { w.broken.Store(true) },
			want: io.ErrClosedPipe,
		},
		"request ends": {
			opts: []SSEOption{WithSSEHeartbeat(0)}, sends: 1,
			kill: func(_ *breakableWriter, cancel context.CancelCauseFunc) { cancel(gone) },
			want: gone,
		},
		"request ends before the first message": {
			opts: []SSEOption{WithSSEHeartbeat(0)},
			kill: func(_ *breakableWriter, cancel context.CancelCauseFunc) { cancel(gone) },
			want: gone,
		},
		"request ends before the first message, committed": {
			opts: []SSEOption{WithSSEHeartbeat(0), WithSSEEagerCommit()},
			kill: func(_ *breakableWriter, cancel context.CancelCauseFunc) { cancel(gone) },
			want: gone,
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := &breakableWriter{ResponseRecorder: httptest.NewRecorder()}
			reqCtx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			capture := &ctxCapture{ctxs: map[string]context.Context{}}
			log.InitWithBackends(capture)
			t.Cleanup(func() { log.InitWithBackends(&log.StdioBackend{}) })

			var exited atomic.Bool
			cause := make(chan error, 1)
			engine := stdx.New()
			engine.Group("").GET("/sse", WithSSE(func(ctx httpx.Context) (SSEStream[sseMsg], error) {
				streamCtx := ctx.Context()
				return func(send func(sseMsg) error) error {
					for range tc.sends {
						if err := send(sseMsg{Msg: "ok"}); err != nil {
							t.Errorf("send = %v", err)
						}
					}
					// Let the pump finish writing what it has accepted.
					time.Sleep(20 * time.Millisecond)
					tc.kill(w, cancel)
					if tc.again {
						_ = send(sseMsg{Msg: "lost"})
					}
					<-streamCtx.Done()
					cause <- context.Cause(streamCtx)
					// Long enough for a handler that does not wait to return first.
					time.Sleep(20 * time.Millisecond)
					exited.Store(true)
					return nil
				}, nil
			}, tc.opts...))

			handled := make(chan bool, 1)
			go func() {
				engine.(http.Handler).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://example.com/sse", nil).WithContext(reqCtx))
				handled <- exited.Load()
			}()
			select {
			case producerExited := <-handled:
				if !producerExited {
					t.Error("the handler returned while the producer was still running")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the handler did not return")
			}
			if got := <-cause; !errors.Is(got, tc.want) {
				t.Errorf("producer context cause = %v, want %v", got, tc.want)
			}
			// A client leaving is routine; a failed write leaves a trace.
			_, logged := capture.requestID("httpz: SSE stream terminated with error")
			if want := tc.want == io.ErrClosedPipe; logged != want {
				t.Errorf("stream failure logged = %v, want %v", logged, want)
			}
		})
	}
}

// TestWithSSELogsServerFailures pins that a stream failing with a 5xx leaves an
// Error entry, because its response already said 200, while a client error does
// not.
func TestWithSSELogsServerFailures(t *testing.T) {
	const msg = "httpz: SSE stream failed"
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"server error": {errors.New("db down"), true},
		"client error": {httpx.NewBadRequestError("bad cursor"), false},
	} {
		t.Run(name, func(t *testing.T) {
			capture := &ctxCapture{ctxs: map[string]context.Context{}}
			log.InitWithBackends(capture)
			t.Cleanup(func() { log.InitWithBackends(&log.StdioBackend{}) })

			engine := stdx.New()
			engine.Group("").GET("/sse", WithSSE(func(httpx.Context) (SSEStream[sseMsg], error) {
				return func(send func(sseMsg) error) error {
					_ = send(sseMsg{Msg: "one"})
					return tc.err
				}, nil
			}))
			sseDo(t, engine, "/sse")
			if _, logged := capture.requestID(msg); logged != tc.want {
				t.Errorf("logged = %v, want %v", logged, tc.want)
			}
		})
	}
}

// startEngine serves engine, built for the returned address, until the test ends.
func startEngine(t *testing.T, register func(httpx.Engine)) (httpx.Engine, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	engine := stdx.New(stdx.WithAddr(addr))
	register(engine)
	go func() { _ = engine.Start() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = engine.Stop(ctx)
	})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
			return engine, "http://" + addr
		}
		if time.Now().After(deadline) {
			t.Fatalf("engine did not start: %v", err)
		}
	}
}

// TestWithStreamShutdown pins the point of the middleware: with a stream open
// and an ordinary request in flight, Stop returns as soon as the ordinary
// request is done. The stream ends without a terminal event, so the client
// takes it for an interruption.
func TestWithStreamShutdown(t *testing.T) {
	streams, endStreams := context.WithCancel(t.Context())
	defer endStreams()
	entered, release := make(chan struct{}), make(chan struct{})
	engine, base := startEngine(t, func(engine httpx.Engine) {
		engine.Use(WithStreamShutdown(streams))
		engine.Group("").GET("/sse", WithSSE(func(ctx httpx.Context) (SSEStream[sseMsg], error) {
			streamCtx := ctx.Context()
			return func(send func(sseMsg) error) error {
				if err := send(sseMsg{Msg: "one"}); err != nil {
					return err
				}
				<-streamCtx.Done()
				return streamCtx.Err()
			}, nil
		}))
		engine.Group("").GET("/slow", WithText(func(ctx httpx.Context) (string, error) {
			close(entered)
			<-release
			return "finished", ctx.Context().Err()
		}))
	})

	get := func(path string) (*http.Response, error) {
		return (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get(base + path)
	}
	stream, err := get("/sse")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Body.Close() }()
	slow := make(chan string, 1)
	go func() {
		resp, err := get("/slow")
		if err != nil {
			slow <- err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		slow <- string(body)
	}()
	<-entered

	endStreams()
	body, err := io.ReadAll(stream.Body)
	if err != nil {
		t.Fatalf("reading the stream: %v", err)
	}
	if got, want := string(body), "data: {\"msg\":\"one\"}\n\n"; got != want {
		t.Errorf("stream = %q, want %q and no terminal event", got, want)
	}

	stopCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- engine.Stop(stopCtx) }()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if got := <-slow; got != "finished" {
		t.Errorf("request in flight answered %q, want %q", got, "finished")
	}
	if err := <-stopped; err != nil || stopCtx.Err() != nil {
		t.Errorf("Stop = %v (deadline: %v), want a clean drain", err, stopCtx.Err())
	}
}

// TestWithStreamShutdownBeforeTheFirstMessage pins the answer of a stream ended
// while nothing was sent, whether it was open at the time or arrived later.
func TestWithStreamShutdownBeforeTheFirstMessage(t *testing.T) {
	for name, early := range map[string]bool{"open stream": false, "late request": true} {
		t.Run(name, func(t *testing.T) {
			streams, endStreams := context.WithCancel(t.Context())
			defer endStreams()
			if early {
				endStreams()
			}
			engine := stdx.New()
			engine.Use(WithStreamShutdown(streams))
			engine.Group("").GET("/sse", WithSSE(func(ctx httpx.Context) (SSEStream[sseMsg], error) {
				streamCtx := ctx.Context()
				return func(func(sseMsg) error) error {
					endStreams()
					<-streamCtx.Done()
					// Outlast the handler's own look at the ended request.
					time.Sleep(20 * time.Millisecond)
					return nil
				}, nil
			}))
			status, _, body := sseDo(t, engine, "/sse")
			if status != http.StatusServiceUnavailable || !strings.Contains(body, "server is shutting down") {
				t.Errorf("got %d %q, want 503", status, body)
			}
		})
	}
}

// countedContext counts the AfterFunc registrations still pending on it.
type countedContext struct {
	context.Context
	mu      sync.Mutex
	pending int
}

func (c *countedContext) AfterFunc(func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending++
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.pending--
		return true
	}
}

// TestWithStreamShutdownReleasesFinishedStreams pins that the process-lifetime
// context does not accumulate one registration per stream served.
func TestWithStreamShutdownReleasesFinishedStreams(t *testing.T) {
	streams := &countedContext{Context: t.Context()}
	engine := stdx.New()
	engine.Use(WithStreamShutdown(streams))
	engine.Group("").GET("/sse", WithSSE(func(httpx.Context) (SSEStream[sseMsg], error) {
		return func(send func(sseMsg) error) error { return send(sseMsg{Msg: "one"}) }, nil
	}))
	engine.Group("").GET("/bad", WithSSE(func(httpx.Context) (SSEStream[sseMsg], error) {
		return nil, httpx.NewBadRequestError("bad input")
	}))
	sseDo(t, engine, "/sse")
	sseDo(t, engine, "/bad")

	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		streams.mu.Lock()
		pending := streams.pending
		streams.mu.Unlock()
		if pending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d registrations left after the streams ended", pending)
		}
	}
}
