package httpz

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/httpxmock"
)

// TestAbortedErrorReportsTheRenderedError pins the accessor middleware uses to
// see an error a handler wrapper rendered itself: the wrapper returns nil to
// the chain, so without it a failed request looks like a successful one.
func TestAbortedErrorReportsTheRenderedError(t *testing.T) {
	cause := errors.New("pq: connection refused")

	ctx := httpxmock.New(nil)
	if err := WithJson(func(httpx.Context) (int, error) { return 0, cause })(ctx); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if got := AbortedError(ctx); got != cause {
		t.Fatalf("AbortedError = %v, want the handler's error", got)
	}

	ctx = httpxmock.New(nil)
	if err := WithJson(func(httpx.Context) (int, error) { return 1, nil })(ctx); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if got := AbortedError(ctx); got != nil {
		t.Fatalf("AbortedError after a successful handler = %v, want nil", got)
	}
}

// TestAbortWithJsonError_AfterDeadlineIs504 pins that a handler failing after
// the request deadline renders as 504 whatever error it returned. The deadline
// middleware documents this, but it only sees errors that reach the chain, and
// the httpz wrappers render theirs first.
func TestAbortWithJsonError_AfterDeadlineIs504(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	errDriver := errors.New("driver: query interrupted")
	run := func(reqCtx context.Context, err error) *httpxmock.Context {
		t.Helper()
		ctx := httpxmock.NewRequest(http.MethodGet, "/slow", nil, httpxmock.WithContext(reqCtx))
		if got := WithJson(func(httpx.Context) (int, error) { return 0, err })(ctx); got != nil {
			t.Fatalf("handler: %v", got)
		}
		return ctx
	}

	ctx := run(expired, errDriver)
	if ctx.StatusCode() != http.StatusGatewayTimeout {
		t.Errorf("status after the deadline = %d, want 504", ctx.StatusCode())
	}
	if got := AbortedError(ctx); !errors.Is(got, errDriver) || !errors.Is(got, context.DeadlineExceeded) {
		t.Errorf("AbortedError = %v, want the handler's error and context.DeadlineExceeded", got)
	}

	if ctx := run(expired, httpx.NewNotFoundError("gone")); ctx.StatusCode() != http.StatusNotFound {
		t.Errorf("explicit status after the deadline = %d, want 404", ctx.StatusCode())
	}
	if ctx := run(context.Background(), errDriver); ctx.StatusCode() != http.StatusInternalServerError {
		t.Errorf("status without a deadline = %d, want 500", ctx.StatusCode())
	}
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if ctx := run(canceled, errDriver); ctx.StatusCode() != http.StatusInternalServerError {
		t.Errorf("status on a cancelled request = %d, want 500", ctx.StatusCode())
	}
}

// TestWithSSERetryBelowResolutionIsIgnored pins that a retry too small to
// encode is skipped. It used to be sent as an empty event, which the writer
// rejects, so every stream on the route committed a 200 and ended with no
// frames at all.
func TestWithSSERetryBelowResolutionIsIgnored(t *testing.T) {
	engine := sseEngines()["stdx"]()
	engine.Group("").GET("/sse", WithSSE(func(httpx.Context) (SSEStream[sseMsg], error) {
		return func(send func(sseMsg) error) error {
			return send(sseMsg{Msg: "one"})
		}, nil
	}, WithSSEHeartbeat(0), WithSSERetry(3))) // 3ns, not 3s

	status, _, body := sseDo(t, engine, "/sse")
	want := "data: {\"msg\":\"one\"}\n\n" + "event: done\ndata: {}\n\n"
	if status != http.StatusOK || body != want {
		t.Fatalf("status = %d, body = %q, want 200 and %q", status, body, want)
	}
}

// TestFinishSSE pins how a committed stream ends once its producer returned.
// With the request context already done, the pump's select picks between the
// producer's result and the request context at random, so both must end the
// stream the same way: silently.
func TestFinishSSE(t *testing.T) {
	live := context.Background()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	boom := errors.New("boom")

	for name, tc := range map[string]struct {
		reqCtx context.Context
		err    error
		want   string
	}{
		"success":                {live, nil, "event: done"},
		"failure":                {live, boom, "event: error"},
		"success, request ended": {ended, nil, ""},
		"failure, request ended": {ended, boom, ""},
	} {
		var buf bytes.Buffer
		if err := finishSSE(httpx.NewSSEWriter(&buf), tc.reqCtx, nil, tc.err); err != nil {
			t.Errorf("%s: finishSSE = %v", name, err)
		}
		if got := buf.String(); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: wrote %q, want %q", name, got, tc.want)
		}
	}
}
