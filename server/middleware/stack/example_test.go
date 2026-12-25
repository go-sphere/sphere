package stack_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/stdx"
	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/server/httpz"
	"github.com/go-sphere/sphere/server/middleware/logger"
	"github.com/go-sphere/sphere/server/middleware/requestid"
	"github.com/go-sphere/sphere/server/middleware/stack"
)

// Apply comes before the routes. The stack also covers paths no route
// matched, so the 404 below carries a request ID too.
func ExampleApply() {
	engine := stdx.New(stdx.WithErrorHandler(httpz.AbortWithJsonError))
	// The level hides the Info access entries here, whose times would vary.
	lg := log.NewLogger(log.NewStdioBackend(log.WithMinLevel(log.LevelError)))
	err := stack.Apply(engine,
		stack.WithLogger(lg),
		stack.WithAccessLog(logger.WithoutQuery()),
		stack.WithRequestID(requestid.WithAlwaysGenerate()),
	)
	if err != nil {
		fmt.Println("stack:", err)
		return
	}
	engine.Group("").GET("/hello", httpz.WithText(func(httpx.Context) (string, error) {
		return "hello", nil
	}))

	tr, ok := httpx.AsTestRequester(engine)
	if !ok {
		fmt.Println("engine does not support in-process dispatch")
		return
	}
	for _, path := range []string{"/hello", "/missing"} {
		resp, err := tr.Do(httptest.NewRequest(http.MethodGet, path, nil))
		if err != nil {
			fmt.Println("request:", err)
			return
		}
		_ = resp.Body.Close()
		fmt.Println(path, resp.StatusCode, resp.Header.Get(requestid.DefaultHeader) != "")
	}
	// Output:
	// /hello 200 true
	// /missing 404 true
}
