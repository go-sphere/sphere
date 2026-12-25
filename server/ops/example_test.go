package ops_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/go-sphere/sphere/core/boot"
	"github.com/go-sphere/sphere/core/task"
	"github.com/go-sphere/sphere/server/ops"
)

// The ops listener is one more task beside the business server. It binds to
// loopback because pprof must not be reachable from the internet.
func ExampleNewServer() {
	api := task.NewFunc("api", func(ctx context.Context) error {
		<-ctx.Done() // the business server
		return nil
	}, nil)
	app := boot.NewApplication(
		api,
		ops.NewServer("127.0.0.1:6060", ops.WithPprof()),
	)
	fmt.Println(app.Identifier()) // hand app to boot.Run from its builder
}

func ExampleHandler() {
	w := httptest.NewRecorder()
	ops.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, ops.HealthzPath, nil))
	fmt.Println(w.Code, w.Body.String())
	// Output: 200 ok
}
