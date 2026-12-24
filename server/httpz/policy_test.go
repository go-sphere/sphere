package httpz

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/stdx"
)

var errPolicyTest = errors.New("raw detail")

func teapotParser(error) (int32, int32, string) {
	return 7, http.StatusTeapot, "teapot"
}

// policyEngine serves one route per path an error can take to the client.
func policyEngine(m ...httpx.Middleware) httpx.Engine {
	engine := stdx.New(stdx.WithErrorHandler(AbortWithJsonError))
	engine.Use(m...)
	r := engine.Group("")
	r.GET("/wrapped", WithJson(func(httpx.Context) (string, error) { return "", errPolicyTest }))
	r.GET("/returned", func(httpx.Context) error { return errPolicyTest })
	r.GET("/panic", WithJson(func(httpx.Context) (string, error) { panic(errPolicyTest) }))
	r.GET("/sse", WithSSE(func(httpx.Context) (SSEStream[sseMsg], error) {
		return func(send func(sseMsg) error) error {
			if err := send(sseMsg{Msg: "one"}); err != nil {
				return err
			}
			return errPolicyTest
		}, nil
	}))
	r.GET("/sse-eager", WithSSE(func(httpx.Context) (SSEStream[sseMsg], error) {
		return func(func(sseMsg) error) error { return errPolicyTest }, nil
	}, WithSSEEagerCommit()))
	return engine
}

// policyEnvelope requests target and returns the status with the error
// envelope, taken from the terminal event when the response is a stream.
func policyEnvelope(t *testing.T, engine httpx.Engine, target string) (int, ErrorResponse) {
	t.Helper()
	status, _, body := sseDo(t, engine, target)
	if _, event, ok := strings.Cut(body, "event: "+SSEEventError+"\ndata: "); ok {
		body, _, _ = strings.Cut(event, "\n")
	}
	var resp ErrorResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("GET %s: body %q: %v", target, body, err)
	}
	return status, resp
}

// TestWithErrorPolicyIsPerEngine pins that a policy reaches every path that
// renders an error, and that another engine in the process is unaffected.
func TestWithErrorPolicyIsPerEngine(t *testing.T) {
	custom := policyEngine(WithErrorPolicy(ErrorPolicy{Parser: teapotParser, Debug: true}))
	plain := policyEngine()

	for _, tc := range []struct {
		target                  string
		customStatus, plainCode int
	}{
		{"/wrapped", http.StatusTeapot, http.StatusInternalServerError},
		{"/returned", http.StatusTeapot, http.StatusInternalServerError},
		{"/panic", http.StatusTeapot, http.StatusInternalServerError},
		{"/unmatched", http.StatusTeapot, http.StatusNotFound},
		{"/sse", http.StatusOK, http.StatusOK},
		{"/sse-eager", http.StatusOK, http.StatusOK},
	} {
		t.Run(tc.target, func(t *testing.T) {
			status, resp := policyEnvelope(t, custom, tc.target)
			if status != tc.customStatus || resp.Code != 7 || resp.Message != "teapot" || resp.Error == "" {
				t.Errorf("custom engine = %d %+v, want %d with the policy's envelope and the raw error", status, resp, tc.customStatus)
			}
			status, resp = policyEnvelope(t, plain, tc.target)
			if status != tc.plainCode || resp.Code != 0 || resp.Message == "teapot" || resp.Error != "" {
				t.Errorf("plain engine = %d %+v, want %d with the process-wide envelope", status, resp, tc.plainCode)
			}
		})
	}
}

// TestWithErrorPolicyOverridesProcessSettings pins which fields inherit: a nil
// Parser does, Debug never does, and a group's policy replaces the engine's.
// Not parallel: it changes the process-wide settings.
func TestWithErrorPolicyOverridesProcessSettings(t *testing.T) {
	SetDefaultErrorParser(teapotParser)
	SetDebugMode(true)
	t.Cleanup(func() {
		SetDefaultErrorParser(ParseError)
		SetDebugMode(false)
	})

	engine := policyEngine(WithErrorPolicy(ErrorPolicy{}))
	engine.Group("/inner", WithErrorPolicy(ErrorPolicy{Parser: ParseError, Debug: true})).
		GET("/returned", func(httpx.Context) error { return errPolicyTest })

	if status, resp := policyEnvelope(t, engine, "/wrapped"); status != http.StatusTeapot || resp.Error != "" {
		t.Errorf("zero policy = %d %+v, want the process-wide parser and no raw error", status, resp)
	}
	if status, resp := policyEnvelope(t, engine, "/inner/returned"); status != http.StatusInternalServerError || resp.Error != errPolicyTest.Error() {
		t.Errorf("inner policy = %d %+v, want 500 with the raw error", status, resp)
	}
}
