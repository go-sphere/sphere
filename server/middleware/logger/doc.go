// Package logger provides httpx access-log and panic-recovery middleware that
// write to a log.BaseLogger.
//
// [New] (and [Log], which is New without options) records one entry per
// request after the downstream chain: Error when the response status is 5xx,
// Info otherwise, with any error as the error attr. [WithoutQuery] and [WithQueryKeys] keep query strings, or
// all but named parameters, out of the entry. [RecoveryLog] recovers a panic
// so the process stays up, logs it at Error, and finishes the request as a
// JSON 500 error envelope; http.ErrAbortHandler is re-panicked, as in
// httpz.WithRecover. [RecoveryLogErr] does the same and returns the panic to
// the chain as a [PanicError].
//
// # Usage
//
//	import (
//		"github.com/go-sphere/httpx/stdx"
//		"github.com/go-sphere/sphere/log"
//		"github.com/go-sphere/sphere/server/middleware/logger"
//	)
//
//	lg := log.With(log.WithName("http"))
//	engine := stdx.New()
//	engine.Use(logger.Log(lg), logger.RecoveryLog(lg, true))
//
// Register the recovery middleware inside Log, as above. The access entry of a
// panicking request is Error because its status is 500; the panic itself, with
// its stack, is logged at Error by RecoveryLog. RecoveryLog returns nil after
// recovering; use RecoveryLogErr when the outer Log should also see the panic
// as the entry's error attr. The response is already committed, so the engine's
// error handler writes nothing more.
//
// Handlers wrapped by server/httpz (WithJson and friends) already recover
// their own panics and render errors, so for them Log records the written
// status, with the rendered error as the error attr.
//
// For an error the chain returns before anything is written, the logged status
// is the one httpz.ErrorStatusFor resolves. That is the status the client gets
// when httpz.AbortWithJsonError is the engine's error handler (for example
// stdx.WithErrorHandler(httpz.AbortWithJsonError)); an engine left on its own
// default handler may answer differently.
package logger
