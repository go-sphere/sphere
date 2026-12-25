package requestid_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/go-sphere/httpx"
	"github.com/go-sphere/httpx/stdx"
	"github.com/go-sphere/sphere/server/httpz"
	"github.com/go-sphere/sphere/server/middleware/requestid"
)

// A well-formed ID sent by the client is kept, visible to the handler, and
// sent back in the response header.
func ExampleNew() {
	engine := stdx.New()
	engine.Use(requestid.New())
	engine.Group("").GET("/", httpz.WithText(func(ctx httpx.Context) (string, error) {
		return "handling " + requestid.FromContext(ctx.Context()), nil
	}))

	tr, ok := httpx.AsTestRequester(engine)
	if !ok {
		fmt.Println("engine does not support in-process dispatch")
		return
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(requestid.DefaultHeader, "order-42")
	resp, err := tr.Do(req)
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
	fmt.Println(string(body))
	fmt.Println(resp.Header.Get(requestid.DefaultHeader))
	// Output:
	// handling order-42
	// order-42
}
