package deadline_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/stdx"
	"github.com/go-sphere/sphere/server/httpz"
	"github.com/go-sphere/sphere/server/middleware/deadline"
)

// The bound applies to the calls a handler passes its context to. Here the
// wait on ctx.Done stands for a slow database query.
func ExampleNew() {
	engine := stdx.New(stdx.WithErrorHandler(httpz.AbortWithJsonError))
	api := engine.Group("/api", deadline.New(10*time.Millisecond))
	api.GET("/report", httpz.WithJson(func(ctx httpx.Context) (string, error) {
		<-ctx.Context().Done()
		return "", ctx.Context().Err()
	}))

	tr, ok := httpx.AsTestRequester(engine)
	if !ok {
		fmt.Println("engine does not support in-process dispatch")
		return
	}
	resp, err := tr.Do(httptest.NewRequest(http.MethodGet, "/api/report", nil))
	if err != nil {
		fmt.Println("request:", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Println("read:", err)
		return
	}
	fmt.Println(resp.StatusCode, strings.TrimSpace(string(body)))
	// Output:
	// 504 {"success":false,"code":0,"message":"Gateway Timeout"}
}
