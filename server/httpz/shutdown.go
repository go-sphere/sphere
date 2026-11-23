package httpz

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-sphere/sphere/log"
)

// StopServer is the net/http graceful-stop sequence used by Kratos:
// Shutdown(ctx) waits for in-flight requests; if that wait is cut short by
// the caller's context, leftover connections are force-closed with Close.
//
// In-flight request contexts are not canceled during the graceful window —
// handlers that can finish in time are allowed to. A force-close resolves the
// stop successfully (the degradation is logged), so a nil result does not
// always mean the drain completed gracefully.
//
// A nil server returns nil, and a nil ctx is treated as
// context.Background (wait without a deadline). When Shutdown fails for a
// reason other than ctx, the server is still closed and that failure is
// returned.
func StopServer(ctx context.Context, server *http.Server) error {
	if server == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	err := server.Shutdown(ctx)
	if err == nil {
		return nil
	}
	// Shutdown failed. If that is the caller's context ending, the drain was cut
	// short and this is a forced stop; otherwise it is a listener or connection
	// close error, which is reported after closing anyway so nothing keeps
	// serving. The warning follows Shutdown's own error, not ctx.Err() afterwards:
	// a ctx that expires just after a clean drain was not a forced stop.
	forced := ctx.Err() != nil && errors.Is(err, ctx.Err())
	if forced {
		log.WarnContext(ctx, "http server couldn't stop gracefully in time, doing force stop")
	}
	closeErr := server.Close()
	if closeErr != nil && errors.Is(closeErr, http.ErrServerClosed) {
		closeErr = nil
	}
	if forced {
		return closeErr
	}
	return errors.Join(err, closeErr)
}
