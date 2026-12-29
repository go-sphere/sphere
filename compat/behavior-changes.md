# Behaviour Changes since v0.0.3

`api-incompatibilities-from-v0.0.3.txt` is produced by `apidiff` and only sees **signature**
changes. This file records changes where the signature is identical but the
runtime behaviour is not — exactly the changes a compiler cannot catch and an
upgrade can silently break.

Scope: this file records runtime behaviour changes since `v0.0.3` (and `v0.0.5` for
the `httpx` upgrade) across `cache/` and confirmed cross-package security,
correctness, and lifecycle fixes across `core/`, `infra/`, `log/`, `mq/`,
`scheduler/`, `search/`, `server/`, `storage/`, and `utils/`.

From v0.0.7 every runtime behaviour change recorded here must name the contract
test that pins it, on a `Contract test:` line directly under its heading. A
change with no test says `none` rather than pointing at an unrelated one; add
the test before, not after, the next entry that relies on it.

Everything is measured from `v0.0.3` except "The `httpx` v0.0.5 upgrade", which
is measured from `v0.0.5`.

## Unreleased

### Error envelopes are always labelled JSON

Contract test: `TestAbortWithJsonError_ReplacesAbandonedContentType` (`server/httpz`).

`httpz.AbortWithJsonError` replaces a `Content-Type` the handler set before it
failed with `application/json; charset=utf-8`. It used to keep it, so the body
did not match its label.

### Read-through loaders log a failed write-back

Contract test: `TestGetExLogsFailedWriteBack` (`cache`).

`cache.GetEx`, `GetObjectEx` and `GetJsonEx` used to drop the error of the
cache write that follows a successful build. They now log it at Warn level as
`cache: write-back failed` with the key and the error. The return values are
unchanged: the built value, `found=true` and a nil error. A cache whose writes
keep failing now produces one Warn entry per rebuilt key.

### `redis.ByteCache.DelAll` no longer clears the database

Contract test: `TestByteCacheCoreContract` (`cache/test`), `TestFlushDBOnlyClearsSelectedDatabase` (`cache/redis`).

It returns `cache.ErrNotSupported` and deletes nothing; it used to run `FLUSHDB`,
which also deletes queues and other data in the same database. This applies to a
`cache.CodecCache` over redis too. `nscache.NSCache.DelAll` over redis is
unchanged. Call `FlushDB` to clear the database.

### Shared read-through builds

Contract test: `TestGetJsonExSharedBuildReturnsCopies`, `TestGetExSingleflightUsesValueStoredMeanwhile`, `TestGetExSingleflightBoundsCacheCalls` (`cache`).

With `cache.WithSingleflight`, the cache is read a second time before the builder
runs, and a value found there is returned without building. Callers that share a
build through `GetJsonEx` or `GetObjectEx` each get a copy that went through the
codec, so fields it does not encode are zero, as they are on a cache hit; they
used to share the builder's value. `GetEx` still shares it, except for `[]byte`.

### `memory` stores large batches completely

Contract test: `TestMultiSetLargerThanWriteBuffer` (`cache/memory`).

`MultiSet` with more entries than ristretto's write buffer holds (32768) used to
drop some of them silently.

### File server uploads: request errors are 400, and `PutBase` is validated

Contract test: `TestFileServerUploadFailureStatus` (`storage/test`), `TestClient_OverlongNameCannotBeWritten` (`storage/local`), `TestNewCDNAdapter_ValidateDependencies`, `TestGenerateUploadAuth_PathBaseGivesSameOriginURLs` (`storage/fileserver`).

An upload whose body breaks off, or whose key the store refuses with
`storageerr.ErrFileNameInvalid`, answers 400; it used to answer 500. Alerts on
5xx no longer fire when a client loses its connection. `storage/local` reports a
name longer than the filesystem allows as `ErrFileNameInvalid` when writing; it
used to return the raw I/O error.

`fileserver.NewCDNAdapter` rejects a `PutBase` that is neither an absolute http(s)
URL nor a path starting with `/`, or that has a query or fragment. `files` used
to give upload URLs relative to the current page.

### A path such as `/files` is a valid public base, and maps back to the key

Contract test: `TestHandler_PathBase` (`storage/urlhandler`), `TestNewClientRequiresAbsolutePublicBase` (`storage/qiniu`).

`urlhandler.NewHandler` accepts it, so `fileserver` and `s3` do too; v0.0.8
refused it. Up to v0.0.7 it was accepted, but `ExtractKeyFromURL("/files/a.png")`
returned `files/a.png`, so a value that went through the client once gained the
base path. It now returns `a.png`. Keys stored by the old code still carry the
extra prefix.

### Access and recovery logs carry `route` and the request context

Contract test: `TestLogRouteAttr`, `TestLogUsesContextLogger` (`server/middleware/logger`).

`logger.Log` adds a `route` attr (the `FullPath()` pattern, or `unmatched`) to
every access entry; log pipelines that match on a fixed field set may need
updating. When the logger passed to `logger.Log` or `logger.RecoveryLog`
implements `log.ContextLogger` (every `log.Logger` does), entries are written
with `InfoContext`/`ErrorContext` and the request context, so backends that read
the context (trace IDs, `log.ContextWithAttrs`) now see it. Loggers that
implement only `log.BaseLogger` are unaffected. Loggers from the `log` package
now also append attrs attached with `log.ContextWithAttrs` to `*Context`
entries; nothing attaches attrs unless `requestid.New` or the caller does.

### A request whose client left is not logged at Error

Contract test: `TestLogLevelOfCanceledRequest` (`server/middleware/logger`).

A request that fails with `context.Canceled` because its client disconnected is
logged at Info instead of Error, with the same status and `error` attr.

### slog records are written like log entries

Contract test: `log`: `TestSlogRecordsAreWrittenLikeEntries`, `TestWrappersBridgeSlogWhenAChildDoes`; `log/zapx`: `TestStandardLibraryCallSites`, `TestSlogSurvivesPanickingAttr`.

`SlogLogger` of `MultiBackend` returned the bridge of its first child that had
one; records now reach every child, such as a `logbuffer`, through its `Log`. All
bridges, `zapx.Backend.SlogHandler` included, add the attrs attached with
`log.ContextWithAttrs` and those of a context-merge extractor. A backend that
itself logs through `slog.Default()` must not be combined with one that has a
bridge: it would receive its own records.

With `log.AddCaller` the caller is the first frame outside the `log` tree and the
standard library's `log` and `log/slog`. That is the same call site as before,
unless another handler is wrapped around the bridge; then it is that handler.

### `logbuffer` cuts long text

Contract test: `log/logbuffer`: `TestBufferBoundsTextSize`, `TestCaptureCutsBetweenCharacters`, `TestBufferDoesNotKeepTheSourceOfAShortText`.

A message, a string, an error message or the JSON of a value over 8 KiB is cut
there and ends with `...[truncated]`; JSON that was cut is a string, not a
`json.RawMessage`. The other backends still write everything.

### The zapx console escapes control characters in messages

Contract test: `log/zapx`: `TestConsoleEscapesControlCharactersInMessage`, `TestConsoleStacktraceKeepsLineBreaks`.

A line break in a message is printed as `\n` on the console, as in the JSON file,
so a message printed on purpose over several lines is now one. Stacks keep their
line breaks.

### `NewRateLimiterByClientIP` limits IPv6 clients per /64

Contract test: `TestNewRateLimiterByClientIPGroupsAddresses` (`server/middleware/ratelimiter`).

All addresses of one IPv6 /64 share a bucket, and an IPv4 address mapped into
IPv6 shares the bucket of the IPv4 address. Each address used to have its own,
so an IPv6 client could avoid the limit by changing address. To key on something
else, use `NewRateLimiter`.

### `idgenerator` stays within 100 ms of the clock

Contract test: `TestBurstStaysCloseToTheClock` (`utils/idgenerator`).

A burst of more than 59 IDs per millisecond takes IDs from the time ahead of the
clock. That lead was up to 2 seconds, and a process restarted within it with the
same worker ID issued the same IDs again. It is now at most 100 milliseconds, so
generating more than about 6000 IDs at once waits for the clock. IDs keep their
layout and stay above those already issued.

### `MatchOperation` panics on an operation missing from its endpoints

Contract test: `TestMatchOperationPanicsOnUnknownOperation` (`server/httpz`).

`httpz.MatchOperation` used to accept an operation that is not in `endpoints`,
as when the table and the constant come from different services. The predicate
then never matched it, so the middleware it selects did not run for it. It now
panics at setup, naming the operation. Pass the endpoints of every service whose
operations you name.

### Multipart uploads are limited while they are read

Contract test: `TestWithFormFileReaderStopsReadingChunkedBody` (`server/httpz`).

`httpz.WithFormFileReader` and `WithFormFileBytes` apply `WithFormMaxSize` plus
1 MiB as a limit on the request body, through `httpx.BodyLimiter`. A body without
a `Content-Length` used to be stored completely before it was refused. The answer
is still 413; a file within the limit whose other form fields take more than the
extra 1 MiB is now refused as well.

### CORS answers only preflights

Contract test: `TestCORS_OnlyPreflightsAreAnswered` (`server/middleware/cors`).

`cors.NewCORS` answers an `OPTIONS` request with 204 only when it carries
`Origin` and `Access-Control-Request-Method`, as every browser preflight does. It
used to answer all of them, which hid `OPTIONS` routes and answered 204 for paths
that do not exist. A plain `OPTIONS` request now gets what the router gives it: its
route, 405 or 404. A health check or script that relied on the 204 has to send
both headers, or use another method.

### CORS refuses credentials with a wildcard that ends the host

Contract test: `TestNewCORSRejectsTrailingHostWildcardWithCredentials` (`server/middleware/cors`).

`cors.NewCORS` returns `ErrWildcardWithCredentials` for `WithAllowCredentials(true)`
with an origin such as `https://example.*` or `http://192.168.1.*:3000`, which
also match `https://example.evil.com` and `http://192.168.1.evil.com:3000`. List
the origins instead. A port wildcard (`http://localhost:*`) is still accepted.

### `task.Group.Start` leaves the teardown to `Stop`

Contract test: `core/task`: `TestGroupStartReportsFailureWithoutStopping`, `TestGroupCompletion`, `TestGroupStartContextEnds`, `TestGroupStartReturnsAfterTeardown`.

`Start` used to stop every task before it returned, whether one had failed, all
had finished, or its context had ended. It now returns right away and stops
nothing; the caller must call `Stop`. When its context ends it returns
`ctx.Err()`, where it used to return nil for a cancellation, and that context's
cancellation and deadline no longer reach the tasks. `Start` and `Stop` used to
return the same error; each failure is now returned by one of them. The same
holds for `boot.Application`. `boot.Run` always called both.

### A task's `Start` context is cancelled after its `Stop`

Contract test: `core/task`: `TestGroupCancelsStartCtxAfterStop`, `TestStagedGroupStopsStageAfterLaterStartsReturned`.

The context of every stage used to be cancelled before the first `Stop` was
called, so a worker that watches it was cut off instead of drained. Now a stage's
`Stop` calls come first, then the cancellation, then the wait for its `Start`s,
and only then the stage before it: a database closed by an early stage is no
longer closed under a worker that is finishing its last item.

A `Stop` that waits for `Start`, where `Start` only watches its context, relied on
the old order. It now blocks until the shutdown timeout and is reported as timed
out. Let `Stop` end `Start` itself, or return without waiting.

### `boot.Run` treats a failed task like a signal

Contract test: `core/boot`: `TestRunShutsDownWhenATaskFails`, `TestRunReturnsWhenATaskHangs`.

The before-stop hooks run before the other tasks are stopped, and
`WithShutdownTimeout` bounds the shutdown. The hooks used to run after everything
had stopped, the group's own 30 seconds applied instead of the configured
timeout, and `Run` never returned if another task ignored its context.

### The first failing before-start hook ends the phase

Contract test: `core/boot`: `TestRun_BeforeStartStopsAtFirstFailure`, `TestRunContextCancelledDuringBeforeStartHook`.

Before-start hooks all ran even if one had failed, and `boot.Run` returned their
errors joined. The hooks after the first failure are now skipped, and so are those
after `RunContext`'s context has ended. The after-stop hooks still run: one that
releases what a before-start hook acquires must cope with that hook not having run.

### The shutdown timeout: default, cap and minimum

Contract test: `core/boot`: `TestRunShutdownTimeout`, `TestRunAfterStopHookBudget`; `core/task`: `TestStagedGroupStopDeadline`, `TestStagedGroupLateStagesShareOneBudget`.

`boot.WithShutdownTimeout` defaults to 10 seconds instead of 30, and a longer
value is no longer capped at 30. Tasks that do not finish are abandoned half a
second after the timeout, and the stages before them are stopped even though such
a task may still be running. Earlier stages, and the after-stop hooks, get two
seconds when less than that is left; they used to get the remainder, however
short, unless it was zero.

### Silent changes in the audit fixes

Each keeps its signature and changes what a caller observes.

- **Handler errors reach the access log, and the level follows the status.**
  Contract tests: `TestLogCarriesHandledError`, `TestLogLevelFollowsStatus`
  (`server/middleware/logger`). An error rendered by `httpz.WithJson` and the other
  wrappers is now the `error` attr of the access entry. The entry is Error for a
  5xx and Info otherwise, whether or not the chain returned an error: a 404 or
  401 returned by the chain used to be Error, and a 500 rendered by `WithJson`
  used to be Info. Alerts on Error-level access entries change accordingly.
- **`auth` keeps explicit statuses; `selector` fails closed.** Contract tests:
  `TestUnauthorizedErrorKeepsExplicitStatus` (`auth`), `TestSelectorNilGuards`.
  A parser or loader error that carries a status (500, 403, 429) is returned as
  it is, not rewritten to 401. A nil matcher in `NewSelectorMiddleware` runs the
  wrapped middleware on every request; it used to skip it.
- **Log formatting.** Contract test: `TestFormatAnyFollowsFmtNotTheObjectGraph`
  (`log`). A value with an `Error`/`String`/`Format` method is formatted by its
  method, and a pointer below the top level is not followed, so values that used
  to log as `<unformattable T: cyclic or deeper than 128 levels>` (protobuf
  messages after use, errors holding a request, contexts, entities holding a DB
  handle) log their text. A `String()` that recurses through itself is no longer
  caught by the guard. `StdioBackend`'s `stack` attr starts at the call site.
- **Reverse-proxy cache.** Requests with `Range` bypass it (they get the
  upstream's 206 every time), `Expires` in the past or invalid ends caching when
  there is no `max-age`, an entry whose body is gone is a miss (matching
  `ErrCacheNotFound` and `storageerr.ErrNotFound`) and its header is removed,
  and `Delete`/`Save` return `ctx.Err()` if their context ends while waiting
  for a key's lock.
- **Upload names and URLs.** Contract tests: `TestInvalidUploadNamesMatchErrFileNameInvalid`
  (`storage`), `TestHandler_ExtractKeyFromURLWithMode` (`urlhandler`). An invalid
  client-supplied `file_name`/`biz_dir` is `ErrFileNameInvalid` (400, was 500). Keys
  extracted from URLs, and URLs generated from keys, use `NormalizeKey`'s form:
  `a//b/` is `a/b`, and `GenerateURL("a/./b")` returns a URL.
- **CORS headers.** Contract tests: `TestCORS_OptionsPreflight`,
  `TestCORS_ActualGetRequest`, `TestCORS_NoOriginGetsNoCORSHeaders`,
  `TestCORS_OriginListBoundaries`. Preflight-only headers go on OPTIONS only,
  Expose-Headers on actual responses only, nothing but `Vary` on a request whose
  origin is not allowed; sub-second max age omits the header; a trailing slash on
  an allowed origin is ignored; `https://*example.com` with credentials is
  rejected by `NewCORS`.
- **Storage local.** Contract tests: `TestClient_KeyReplacesEmptyLeftoverDirectory`,
  `TestClient_ReservedTempPrefixIsRejected` (`storage/local`),
  `TestStorageNilContextIsBackground` (`storage/test`). `local` now removes an empty
  directory standing where a key is written (upload, copy, move) instead of failing,
  and refuses a key whose file name starts with `.sphere-tmp-` with `ErrFileNameInvalid`.
- **`boot.RunContext`.** Contract test: `TestRunContextCancelledDuringBeforeStartHook`
  (`core/boot`). It returns nil when its context ends during a before-start hook.
- **Late errors render as 504.** Contract test: `TestAbortWithJsonError_AfterDeadlineIs504`
  (`server/httpz`). `AbortWithJsonError` wraps an error with
  `context.DeadlineExceeded` when the request deadline has passed, so an
  unclassified error there is 504, not 500. An explicit status still wins.
- **CORS with `"*"` plus other origins.** Contract test:
  `TestResolveOriginWildcardNeverReflects` (`server/middleware/cors`). The
  response is always `Access-Control-Allow-Origin: *`; it used to echo a listed
  origin that came before `"*"`.
- **Unknown download type.** Contract test:
  `TestFileServerDownloadWithoutKnownTypeIsOctetStream`. The file server answers
  `application/octet-stream` for a key with no known type; it used to leave the
  type to net/http's body sniffing.
- **Range downloads.** Contract test: `TestFileServerDownloadRange`
  (`storage/test`). The file server answers a single byte `Range` with 206, or
  416 beyond the end, when the store's reader can seek (`local`, `kvcache`); it
  used to ignore the header and answer 200 with the whole object.
- **Telemetry span name.** A request with a non-standard method is named
  `HTTP` (plus the route), as the semantic conventions require, not `_OTHER`.
- **Pointer JWT claims.** Contract test:
  `TestJwtAuth_PointerClaimsValidateThroughTheirOwnMethods`. `NewJwtAuth[*T]`
  validates through `T`'s own `jwt.Claims` methods, like `NewJwtAuth[T]`. A
  token whose `exp` is only visible to those methods is now accepted, and one
  the type reports as expired is now rejected even when the payload also
  carries a future `exp`. A forged signature plus trailing payload bytes still
  fails on the signature.
- **`WithSSERetry` below 1ms** is ignored; it used to end every stream empty.
- **Reverse-proxy cache.** The 512 KiB bound counts bytes, so responses that
  arrive in small reads are cached.
- **Docs service.** The wrapper's CORS headers are the only ones a proxied
  response carries, and the Swagger UI index redirects with 302.
- **`boot.Run`.** After a shutdown started by context cancellation or by the
  task exiting, the first signal is absorbed and the second takes the default
  action, as after a signal-started shutdown.
- **Singleflight write-back.** The write runs without the starter's deadline,
  so a build that outlasts it is now stored.

## The `httpx` v0.0.5 upgrade

`apidiff` reports no incompatibility for anything in this section, including the
change that stops dependent code from compiling. The blind spot is a second one,
distinct from the "same signature, different behaviour" case the rest of this
file records: the type that changed is defined in another module. Every sphere
signature still reads `httpx.Middleware`, and the tool matches external types by
name, so it sees an unchanged API.

Sphere's own module graph also stopped carrying `httpx/ginx` and `httpx/fiberx`.
Those were test-only dependencies — no released sphere package ever imported an
adapter — so this narrows what a consumer downloads and does not choose an
engine for anyone. `httpx/stdx`, the net/http engine, takes their place in the
tests and in the layout templates.

### `httpx.Middleware` changed shape, so middleware must be rewritten

Contract test: `server/middleware/selector`: `TestNewSelectorMiddleware`; `server/middleware/auth`: `TestNewAuthMiddleware`, `TestNewPermissionMiddleware`; `server/middleware/cors`: `TestCORS_OptionsPreflight`; `server/middleware/logger`: `TestLogSuccess`.

```
v0.0.4:  type Middleware func(Context) error
v0.0.5:  type Middleware func(next Handler) Handler
```

A middleware no longer receives the request and calls `ctx.Next()`; it receives
the next handler and returns its replacement. `auth.NewAuthMiddleware`,
`auth.NewPermissionMiddleware`, `cors.NewCORS`, `logger.Log`,
`logger.RecoveryLog`, `online.NewOnline`, `ratelimiter.NewRateLimiter`,
`ratelimiter.NewRateLimiterByClientIP` and `selector.NewSelectorMiddleware` all
return the new form under sphere-side signatures that are textually unchanged.
Middleware written against the old shape does not compile, and nothing bridges
the two — move the body into an inner closure and return `next(ctx)` where it
used to return `ctx.Next()`:

```go
// before
func mw(ctx httpx.Context) error {
	// ...
	return ctx.Next()
}

// after
func mw(next httpx.Handler) httpx.Handler {
	return func(ctx httpx.Context) error {
		// ...
		return next(ctx)
	}
}
```

The wrappers `selector.NewSelectorMiddleware` returns now compose the inner
middleware once at registration instead of once per request, so a request that
does not match pays only for `Matcher.Match`.

### A custom error parser's message is no longer second-guessed

Contract test: `server/httpz`: `TestAbortWithJsonError_CustomParserMessageKept`, `TestAbortWithJsonError_ParserEchoingRawErrorIsKept`.

`httpz.AbortWithJsonError` used to drop a parser-supplied message when it was
byte-identical to `err.Error()`, falling back to the generic status text. That
filter existed because `httpx.ParseError` returned `err.Error()` for an
unclassified error, which would have put driver and database strings in front of
clients — see "Responses no longer leak raw error text" below. From httpx
v0.0.5 `ParseError` returns an empty message for an error carrying no
`httpx.MessageError`, so the leak is closed at the source and the filter is
gone: a message from `SetDefaultErrorParser` is now treated as authoritative and
reaches `ErrorResponse.Message` verbatim.

The default parser is unaffected. A **custom** parser that returns `err.Error()`
as the message changes direction: what used to be replaced by the status text is
now returned to the client. Audit any custom parser for errors it does not
classify, and return an empty message for those.

### `EndpointsToMatches` indexes only the registered path

Contract test: `server/httpz`: `TestEndpointsToMatchesWildcardVerbatim`.

Named-wildcard routes used to be indexed twice, verbatim (`/files/*name`) and in
anonymous form (`/files/*`), because echox and fiberx rewrote the pattern at
registration and reported the rewritten form from `FullPath`. All five adapters
now report what the caller registered, so the anonymous key is no longer
produced — and no longer matches. Code that read the returned map directly and
looked up the anonymous spelling gets nothing back; `MatchOperation` is
unaffected.

### The anonymous wildcard is rejected at registration

Contract test: none.

`httpx.FixWildcardPathIfNeed` produced the anonymous form, which httpx now
refuses: gin and hertz never accepted it, and the three adapters that did
disagreed on the parameter's key. `fileserver.RegisterFileDownloader` registers
`/*filename` as-is. A caller that ran the same fix-then-register dance on its own
routes now fails at registration rather than silently binding a pattern the
adapters read differently; register the named form and drop the call.

### A rate-limiter key no longer loses its burst to a race

Contract test: `server/middleware/ratelimiter`: `TestRateLimiter_FlightRechecksCacheBeforeCreating`, `TestNewRateLimiterCacheErrors`.

`ratelimiter.NewRateLimiter` re-reads the cache inside the singleflight before
building a limiter. `singleflight` only deduplicates *overlapping* calls, so a
request that missed the cache just before another flight's write could lead a
second flight once that one finished, create a second limiter for the same key,
and hand the caller a fresh full burst. The re-read closes that window; a cache
error raised by it now fails the request instead of being skipped.

### `ClientIP` on `stdx` ignores forwarding headers until proxies are trusted

Contract test: none.

This is a property of the engine, not of sphere, and it matters for
`NewRateLimiterByClientIP`. `stdx` uses the direct peer address and ignores
`X-Forwarded-For` and `X-Real-IP` unless `stdx.WithTrustedProxies` is set; gin,
echo and hertz trust every peer by default. Moving from one of those to `stdx`
therefore *tightens* rate limiting — a client can no longer mint a fresh bucket
per forged header — but behind a real reverse proxy, and without
`WithTrustedProxies`, every request now shares the proxy's address and so shares
one bucket. Configure the trusted proxies, or key the limiter on something the
caller cannot forge.

## The v0.0.7 breaking release

Measured from v0.0.6. These remove process-global side effects from package
init and stop the storage layer from carrying HTTP semantics. Several are
silent: the code compiles unchanged and the difference shows up at runtime.
Signature removals are in `api-incompatibilities-from-v0.0.3.txt`; the upgrade steps are
summarized in `CHANGELOG.md`.

### Importing `core/boot` no longer sets the timezone

Contract test: `core/boot`: `TestImportLeavesTimezoneAlone`.

`core/boot` used to run `InitTimezone(DefaultTimezone)` from its package init,
so every binary that linked it — directly or through any package that imports
boot — had `time.Local` set to `Asia/Shanghai` and `TZ=Asia/Shanghai` exported
before `main` ran, whatever the host was configured with. The init is gone.
`InitTimezone` and `DefaultTimezone` are unchanged and still exported, but
nothing calls them for you: without an explicit call the process runs in the
host's zone (`TZ`, or `/etc/localtime`; UTC in most container images).

This is silent. Anything that formats or interprets wall-clock time through
`time.Local` shifts — log timestamps, `time.Now().Format(...)`, date
truncation, `cron`/`asynq` schedulers whose `Timezone` is empty (they use the
process local zone), and database drivers configured with `loc=Local`. To keep
the old behaviour, call it first thing in `main`, before anything else reads
`time.Local`:

```go
func main() {
	if err := boot.InitTimezone(boot.DefaultTimezone); err != nil {
		// tzdata-less image: embed time/tzdata or keep the host default.
		fmt.Fprintf(os.Stderr, "cannot load timezone %s: %v\n", boot.DefaultTimezone, err)
	}
	// ...
}
```

The old init printed `boot: cannot load timezone ...` to stderr when the lookup
failed; that message is gone with it — the error is now returned to the caller.
`idgenerator`'s epoch is a fixed instant and never read `time.Local`, so
generated IDs are unaffected.

### `idgenerator` builds its global generator on first use

Contract test: `utils/idgenerator`: `TestImportHasNoSideEffects`, `TestNextIdLazilyInitializesFromEnv`, `TestInit`, `TestInitRacesLazyNextId`.

The package init used to read `WORKER_ID`, panic on a malformed or out-of-range
value, and register a process-global generator in yitter's package
(`idgen.SetIdGenerator`). Any binary that linked the package — whether or not it
ever generated an ID — therefore crashed at startup on a bad `WORKER_ID`.

Importing the package now does nothing. The global generator behind `NextId` is
built exactly once, by whichever comes first:

- `idgenerator.InitFromEnv()` — reads `WORKER_ID` with the same rules as before
  (unset means 1, `[0, 63]`, anything else is an error) and **returns** the
  error instead of panicking;
- `idgenerator.Init(workerID)` — uses an explicit worker ID in `[0, 63]`;
- the first `NextId()` — reads `WORKER_ID` lazily. A malformed value panics
  there, and on every later call, never falling back to some worker ID.

Calling `Init`/`InitFromEnv` once initialization has run — including a lazy
`NextId`, and including an attempt that failed — returns
`idgenerator.ErrAlreadyInitialized` and leaves the outcome unchanged. Generated IDs are unchanged for the
same worker ID: the epoch and bit layout are the same.

What moves is *when* a bad `WORKER_ID` fails. It used to fail at process start;
without an explicit call it now fails at the first insert that needs an ID —
typically an ent `DefaultFunc(idgenerator.NextId)` — as a panic on a request
path. To keep failing at boot, call `InitFromEnv` early in `main` and exit on
its error:

```go
if err := idgenerator.InitFromEnv(); err != nil {
	log.Fatalf("idgenerator: %v", err)
}
```

The package also stopped writing yitter's own global, so code calling
`github.com/yitter/idgenerator-go/idgen.NextId` directly no longer gets the
generator sphere configured (no caller exists in the go-sphere organization).

### Storage sentinels no longer carry an HTTP status

Contract test: `storage/storageerr`: `TestSentinelsMatchThroughWrapping`; `server/httpz`: `TestStorageSentinelsRenderWithHTTPStatus`.

`storageerr.ErrNotFound`, `ErrDestExists` and `ErrFileNameInvalid` used to be
`httpx.NotFoundError(...)`/`httpx.BadRequestError(...)` values, so the storage
contract package imported the HTTP transport and any code path that returned
one of them to a handler rendered as 404/400 through `httpx.ParseError`. They
are now plain `errors.New` sentinels: `errors.Is` matches exactly as before,
but they no longer implement `httpx.StatusError`/`httpx.Error`.

The status mapping moved to the server side, into the new `httpz.ParseError`,
which is now the default error parser: it is `httpx.ParseError` plus
`errors.Is` mapping of `ErrNotFound` to 404 and `ErrDestExists`/
`ErrFileNameInvalid` to 400 (an explicit `httpx.StatusError` anywhere in the
chain still wins). With the default parser the rendered response — status,
`Code` 0, `Message` the status text — is unchanged. `fileserver`'s download
endpoint already mapped the sentinels explicitly and is unaffected;
`logger.Log` now derives the status it logs for an unwritten error from
`httpz.ParseError`, so it keeps logging 404/400 for these.

**This is silent for custom error parsers.** A parser installed with
`httpz.SetDefaultErrorParser` that falls back to `httpx.ParseError` — the shape
every layout template used — no longer sees a status on these errors, so a
missing storage key, a name collision or an invalid upload file name (for
example from `fileserver.GenerateUploadAuth`) now renders as **500** instead of
404/400. Fall back to `httpz.ParseError` instead:

```go
httpz.SetDefaultErrorParser(func(err error) (int32, int32, string) {
	// ... application-specific mappings ...
	return httpz.ParseError(err) // was: httpx.ParseError(err)
})
```

Likewise, code that read the status off a storage error directly
(`errors.As(err, &statusErr)` or `httpx.ParseError(err)`) gets nothing / 500
now; use `httpz.ParseError` or `errors.Is` against the sentinels.

## Read this first — silent changes

These compile cleanly, raise no error at runtime, and change what ends up
stored. They are the ones worth auditing call sites for.

### Entries that used to expire may now live forever

Contract test: `cache/test`: `TestByteCacheTTLContract`, `TestByteCacheTTLZeroNeverExpires`.

The TTL contract was unified across drivers (`cache/cache.go`): `expiration > 0`
expires, `expiration == 0` never expires **and clears any existing TTL**, and
`expiration < 0` returns the new `cache.ErrInvalidTTL` without writing.

Three drivers changed as a result, and all three fail in the same direction —
keys that previously disappeared now persist:

| Driver | `Set` / `SetWithTTL(…, 0)` before | after |
| --- | --- | --- |
| `redis` | `Set` issued `SET … KEEPTTL`, preserving the existing TTL | `SET` without `EX`/`PX`, clearing the TTL |
| `mcache` | `0` recorded an expiry of *now*, so the entry was immediately gone | never expires |
| `badgerdb` | `WithTTL(0)` set `ExpiresAt = now`, so the write was unreadable straight away | never expires |

Audit any call site that writes with a computed or zero TTL. Under `redis` a
`Set` used to top up a value while keeping its original expiry; it now makes the
key permanent. Under `mcache` and `badgerdb` a computed `0` used to mean "do not
keep this"; it now means "keep this forever".

### `-1` no longer means "never expire" on mcache

Contract test: `cache/test`: `TestByteCacheNegativeTTLRejected`.

`mcache` previously treated any negative expiration as "never expire" and `0` as
"already expired" — the exact inverse of the new contract. `SetWithTTL(…, -1)`
now returns `cache.ErrInvalidTTL` and stores nothing. Code written against
the old convention may still pass `-1`; use `0` for entries that never
expire.

### `Close()` no longer closes what it did not create

Contract test: `cache/test`: `TestWrapperCloseLeavesBackendOpen`; `cache/redis`, `cache/badgerdb`, `cache/memory`: `TestCloseOwnership`.

Ownership is now explicit: a constructor that **creates** a resource closes it;
a constructor that **receives** one does not. This applies at both layers.

Drivers — `Close()` is a no-op when the resource was injected:

- `redis.NewByteCache(client)` — use `redis.NewByteCacheWithOptions(opts)` to
  get a cache that owns and closes its client.
- `badgerdb.NewDatabaseWithBadger(db)` — `NewDatabase` and
  `NewDatabaseWithOptions` still own and close theirs.
- `memory.NewMemoryCacheWithRistretto(cache, …)` — `NewMemoryCache` and
  `NewMemoryCacheWithCost` still own and close theirs.

Wrappers — `Close()` is always a no-op, because they can only ever wrap an
injected cache:

- `cache.CodecCache` (`NewCodecCache`, `NewJsonCache`)
- `nscache.NSCache` (`NewNSCache`)

Consequence: there is no longer any way to close a backend *through* a wrapper.
Whoever constructed the backend must close it. The failure mode if you miss
this is a leak, not an error — and on `memory` the opposite mistake was silent
too: a propagated `Close` turned every sibling cache into a permanent miss with
no error, because ristretto reports reads on a closed cache as not-found.

## Silent changes outside `cache/`

All entries below are signature-preserving behaviour changes verified against the
source and recorded here because nothing else in this file covers them.

### Redis connectivity is no longer verified at construction

Contract test: `infra/redis`: `TestNewClientParsesValidURL`.

`infra/redis.NewClient` used to parse the URL, create the client, and run a
`Ping` — an unreachable server or bad credentials failed at construction, which
for most deployments means failed at boot. It now only parses the URL and
builds the client; go-redis connects lazily on first use, so the error surfaces
at the first command instead. For a background consumer that can be minutes
later and surface only as a log line; on a request path it is a 500 that
startup never noticed. Callers that used the constructor as a connectivity
check must `Ping` explicitly — the return is a plain `*redis.Client`, so
`client.Ping(ctx).Err()` is available. (`infra/redis/client.go:21`)

### Meilisearch `Index`/`Delete` no longer ignore a failed task

Contract test: `search/meilisearch`: `TestTaskError`, `TestSearchTaskErrorAllStatuses`.

`Searcher.Index`/`Delete` waited for the indexing task and discarded the
result. `WaitForTaskWithContext` returns `(task, nil)` even for `failed`/
`canceled` terminal states, so a rejected task was reported as success — the
document silently absent from the index, a `Delete` Meilisearch refused
indistinguishable from a real one. Both now pass the result through
`taskError`, which returns `meilisearch: task N <status>: <message> (<code>)`
for anything but `TaskStatusSucceeded`. Writes that previously returned nil
when the task failed now fail loudly, with a message that names the status and
the server's error code, and a caller that reasoned "nil means accepted" has
to distinguish "accepted and indexed" from "accepted then failed".
(`search/meilisearch/meili.go:97`, `:126`)

### `boot.Run` no longer swallows `context.Canceled` from `Start`

Contract test: `core/boot`: `TestApplicationStartPreservesUnexpectedWrappedCancellation`; `core/task`: `TestGroupWrappedCanceledCountsAsFailure`.

`Application.Start` used to return nil for any error satisfying
`errors.Is(err, context.Canceled)`. It now defers to the group: only
cancellation the group's own teardown provoked is discarded, and a `Canceled`
result that arrives while the run context is still live counts as a failure —
even when wrapped. A clean signal shutdown still returns nil, because the group
already filters the cancellation its own teardown causes. What changed is the
race: a task reporting a wrapped `context.Canceled` at about the same time the
signal arrives used to be dropped and the run exited 0; it now surfaces in
`Run`'s result, and a program that maps a non-nil result to a non-zero exit
code fails a shutdown that used to look clean. (`core/boot/app.go:56`,
`core/boot/run.go:193`; the group's own filter is `core/task/group_run.go:260`)

### `ErrorResponse.Code` is 0 for unclassified errors

Contract test: none.

`AbortWithJsonError` used to take the parser's code verbatim. `httpx.ParseError`
falls back to `code = status` when the error does not implement
`httpx.CodeError`, so an unclassified 500 was also reported with an application
code of 500 — conflating the transport status with the value `Code` exists to
carry. The code is now normalized: when the error does not implement
`httpx.CodeError` and the parser returns `code == status`, `Code` becomes 0.
A custom `SetDefaultErrorParser` can return a distinct application code, which
is preserved. Clients that matched on status-like codes now see 0.
(`server/httpz/error.go:169`)

### Base32 identifiers changed alphabet — old values no longer decode

Contract test: `utils/encoding/baseconv`: `TestAlphabetBase32IsCrockford`.

`AlphabetBase32` is a different alphabet. v0.0.3's was 33 symbols — `L` present,
`U` absent, contradicting its own comment that excluded both — and v0.0.4's is
32-symbol Crockford base32 (I, L, O, U excluded, which is what the comment
always claimed). This is a data-format change, not a constant rename:

- A v0.0.3 string containing `L` fails to decode outright — `DecodeString`
  rejects any character outside the current alphabet with
  `invalid character 'L'` (`utils/encoding/baseconv/baseconv.go:200-204`).
- Every other v0.0.3 string decodes to **different bytes**: removing `L` shifts
  the per-character value of `M`–`Z` by one, and the base itself changed 33→32,
  so the byte packing differs for every multi-character string. (Single
  characters coincide, by their digit value being unchanged.)

Any identifier persisted under v0.0.3 — an ID, a code, a cache key — is not
readable under v0.0.4: it stops decoding or silently maps to different data.
Re-encode, or keep the v0.0.3 alphabet around as a migration table.
(`utils/encoding/baseconv/basenum.go:5`; the constant change is also in
`api-incompatibilities-from-v0.0.3.txt`)

### `afterStop` hooks no longer share an expired shutdown context

Contract test: `core/boot`: `TestRun_AfterStopHookGetsLiveContextWhenStopTimesOut`.

When `Stop` consumes the whole `WithShutdownTimeout` budget, `afterStop` used
to observe `context.DeadlineExceeded` on the same context. Hooks that honoured
the context — a final flush — failed and could turn a late shutdown into a
non-zero exit. They now get a short fresh context (2s) in that case. A hook
that must still run longer needs its own timeout.

### `Group.Stop(ctx)` bounds member `Stop`, not only the caller's wait

Contract test: `core/task`: `TestGroupStopContextBoundsMemberStop`; `core/boot`: `TestRun_ShutdownTimeoutBoundsGroupedTaskStop`.

The ctx passed to `Group.Stop` used to bound only `waitForDone`. Member
`Task.Stop` always received a separate `WithCleanupTimeout` context from
`Background` (default 30s). `boot.WithShutdownTimeout(5s)` therefore returned
in 5s while members still believed they had 30s, and `Run` could return while
`Group.Start` was still in `stopTasks`.

A `Stop(ctx)` that requested shutdown now hands members
`min(ctx deadline, cleanup timeout)`. Internal teardown (task failure, parent
cancel, natural complete) still uses cleanup timeout alone. `boot.Run` calls
`Stop` before cancelling the run context so that deadline is the one members
see. Tasks that ignore their `Stop` ctx still run as long as they like;
`waitForDone` still returns when the caller ctx expires.

Callers that relied on "Run already returned, handlers still draining on the
cleanup clock" must set a longer `WithShutdownTimeout` (or 0 for unbounded).
(`core/task/group.go`, `core/boot/run.go`)

### `Stop` before `Start` no longer launches members

Contract test: `core/task`: `TestGroupStopBeforeStart`, `TestGroupStartOnCanceledContextDoesNotStartMembers`, `TestStagedGroupPendingStopStartsNoStage`.

A `Group.Stop` that arrived before `Start` used to start the first stage and
immediately stop it, so a one-shot's `Start`/`Stop` both ran. Stages whose
start never began now receive neither call, matching the staged-group contract
already documented for later waves. A parent context that is already cancelled
when `Start` is invoked likewise starts nobody. (`core/task/group_run.go`)

### Scheduler `Start` no longer tears the runtime down

Contract test: `scheduler/test`: `TestSchedulerLifecycleContract`, `TestCronContractDrainAfterStopTimeoutReleasesStart`.

`scheduler/cron` and `scheduler/asynq` `Start` used to call `Stop` with
`context.WithoutCancel` after the run context ended, so a Group's cleanup
timeout could not bound drain: `Start` waited on an unbounded `Stop`. They now
return when the run context is done. `Stop` is the cleanup half of `task.Task`;
cancelling the context without `Stop` leaves cron/asynq live. `boot.Run` and
`task.Group` always `Stop`. (`scheduler/cron/scheduler.go`,
`scheduler/asynq/scheduler.go`)

### `WithFormFileReader` answers an oversize file with 413, not 400

Contract test: `server/httpz`: `TestWithFormFileReader`, `TestWithFormFileReaderDeclaredLengthTooLarge`.

`httpz.WithFormFileReader` and `WithFormFileBytes` used to reject a file larger
than `WithFormMaxSize` with 400. They now answer 413, and a declared
`Content-Length` above the limit plus 1 MiB is rejected before the multipart
body is parsed. Clients matching on 400 for this case must also accept 413.
(`server/httpz/file.go`)

### `jwtauth.ParseToken` errors render 401, not 500

Contract test: `server/auth/jwtauth`: `TestJwtAuth_ParseErrorsAreUnauthorized`.

`ParseToken` used to return the bare golang-jwt error, which `httpz` renders as
500. It now returns a 401 `httpx.StatusError` wrapping it;
`errors.Is(err, jwt.ErrTokenExpired)` and similar still match. A handler that
returns the error unchanged (for example a refresh endpoint given an expired
token) now answers 401. (`server/auth/jwtauth/jwt.go`)

### Read-through loaders rebuild an undecodable entry

Contract test: `cache`: `TestGetExCodecCacheDecodeErrorIsMiss`, `TestGetJsonExCorruptEntry`, `TestGetJsonExNilBuilderDecodeError`.

`cache.GetEx`, `GetObjectEx` and `GetJsonEx` used to return the decode error
when a cached entry could not be decoded (for example one written under an
older schema), so every read failed until the entry expired. They now treat it
as a miss: the builder runs and the entry is overwritten. Callers that relied
on seeing the decode error no longer get it unless the builder is nil, in
which case the decode error is still returned. `GetObject`, `GetJson` and
`CodecCache.Get` still return it, wrapping the new `cache.ErrDecode`, and now
return the zero value alongside it instead of whatever the codec had partially
decoded before failing. (`cache/loader.go`, `cache/codec_cache.go`)

## Per package

### `cache` (contract, wrappers, loader)

Contract test: `cache/test`: `TestSetObjectDynamicTTLUsesOriginalValue`, `TestDynamicTTLTypeMismatch`, `TestDynamicTTLNilCalculator`; `cache`: `TestCodecCacheKeys`.

- New: `cache.ErrInvalidTTL`, `cache.ErrNotSupported`,
  `cache.ErrTTLCalculatorType`, and the optional `cache.KeyLister` interface.
- `WithDynamicTTL` + `SetObject`/`SetJson`/`GetObjectEx`/`GetJsonEx`: the
  calculator now receives the **original value** `T` rather than the encoded
  bytes. This is the fix that makes `WithDynamicTTL[T]` usable — previously it
  panicked on that path and only `WithDynamicTTL[[]byte]` worked. A calculator
  instantiated for the wrong type now fails the write with
  `ErrTTLCalculatorType` instead of panicking.
- `WithDynamicTTL` given a nil calculator: the write now fails with
  `ErrTTLCalculatorType` instead of panicking on the nil call. The same
  caveat as the type mismatch applies on the `GetEx` family: the setter
  error is logged at Warn level and not returned there, so a nil calculator
  yields a successful load that just skips the cache write.
- `CodecCache.Keys` forwards prefix listing to the underlying byte cache, or
  returns `ErrNotSupported` when it has no `KeyLister`.
- `CodecCache.Close` is a no-op — see above.

### `cache/redis`

Contract test: `cache/redis`: `TestDelAllOnlyFlushesSelectedDatabase`, `TestKeys`, `TestKeysGlobEscaping`; `cache/test`: `TestByteCacheNegativeTTLRejected`.

- `Set`/`MultiSet` clear the TTL instead of preserving it — see above. There is
  no longer any way to express `KEEPTTL` through this API; hold your own
  `*redis.Client` if you need it.
- `SetWithTTL`/`MultiSetWithTTL` reject a negative expiration with
  `ErrInvalidTTL`. `redis.KeepTTL` is `-1`, so explicit uses now fail.
- `DelAll` issues `FLUSHDB` instead of `FLUSHALL`: it no longer wipes every
  database on the instance. It still clears the whole selected database, which
  is wider than the cache if that database holds anything else.
- `MultiGet`/`MultiDel` with an empty key slice return an empty result / do
  nothing, instead of failing with a wrong-number-of-arguments protocol error.
- `Close` does not close an injected client — see above.
- New: `Keys(prefix)`, backed by `SCAN` with glob metacharacters escaped.

### `cache/mcache`

Contract test: `cache/mcache`: `TestConcurrentExpiredReads`, `TestReadsShareReadLock`, `TestKeys`.

- TTL semantics for `0` and negative values are inverted relative to v0.0.3 —
  see above.
- `Get`/`MultiGet`/`Exists` take the read lock (`RLock`), so live concurrent
  reads run in parallel; only entries found past their TTL upgrade to the write
  lock afterwards (`deleteExpired`), re-checking expiration under the write lock
  so a concurrent refresh is not deleted.
- New: `Keys(prefix)`. Note it returns `[]string`; for a `Map` with a non-string
  key type the keys are rendered with `fmt.Sprint` and cannot be fed back into
  `MultiDel`.

### `cache/badgerdb`

Contract test: `cache/badgerdb`: `TestKeys`, `TestCloseOwnership`; `cache/test`: `TestByteCacheGetDelExactlyOnce`.

- `SetWithTTL`/`MultiSetWithTTL` with `0` store a permanent entry instead of one
  that is immediately expired — see above. Negative expirations return
  `ErrInvalidTTL`.
- `GetDel` retries internally on `badger.ErrConflict`. BadgerDB runs `Update`
  transactions optimistically and `GetDel` is the only method whose read set
  overlaps its write set, so concurrent callers on one key previously saw a
  retryable conflict surface as a plain error.
- `Close` does not close an injected `*badger.DB` — see above.
- New: `Keys(prefix)`.

### `cache/memory`

Contract test: `cache/memory`: `TestGetDelIsAtomicWithSet`, `TestSetAllowAsyncWritesConcurrent`, `TestCloseOwnership`.

- `Set`/`MultiSet` no longer return an error when ristretto drops the write.
  A dropped write is normal under load — ristretto's `true` return does not
  guarantee retention either — so it is reported as success rather than as a
  non-deterministic error. Callers that branched on that error now see `nil`.
- `MultiSet`/`MultiSetWithTTL` respect `allowAsyncWrites`. They previously
  always waited for the write buffer to drain regardless of the setting, so
  with async writes enabled a read immediately after `MultiSet` may now miss.
- `SetWithTTL`/`MultiSetWithTTL` reject a negative expiration.
- `GetDel` is atomic: an entry is reported as found to at most one caller.
  It previously read and deleted without a lock, so concurrent callers could
  each consume the same one-shot entry.
- `SetAllowAsyncWrites` is safe to call concurrently with `Set`/`MultiSet`.
- `Close` does not close an injected ristretto cache — see above.
- This driver does not implement `KeyLister`, which is what makes
  `NSCache.DelAll` return `ErrNotSupported` over a memory backend.

### `cache/nocache`

Contract test: `cache/test`: `TestNoCacheContract`, `TestByteCacheNegativeTTLRejected`.

- `SetWithTTL`/`MultiSetWithTTL` reject a negative expiration with
  `ErrInvalidTTL` instead of accepting it. Turning caching off should change
  what is persisted, not which arguments are legal, so a latent negative TTL is
  no longer masked by switching to this driver.

### `cache/nscache`

Contract test: `cache/nscache`: `TestNSCacheDelAllUnsupportedBackend`, `TestNSCacheDelAllOverNoCache`.

- `DelAll` deletes only the keys in its own namespace instead of delegating to
  the backend's `DelAll`. Sharing one backend between namespaces is now safe.
  It requires the wrapped cache to implement `KeyLister`, so over a `memory`
  backend it returns `ErrNotSupported` where it previously wiped the
  backend. It is also not atomic: keys written between the scan and the delete
  survive.
- New: `Keys(prefix)`, with the namespace prefix stripped from the result so an
  `NSCache` can be nested inside another one.
- Namespaces must be flat and must not contain `":"`. Isolation is by key
  prefix, so with namespaces `a` and `a:b` the keys of `a:b` also carry the
  `a:` prefix and `DelAll`/`Keys` on `a` would reach into `a:b`.
- `Close` is a no-op — see above.

## Security and correctness fixes

Each of these closes a defect that was reachable from ordinary usage. Several
tighten what is accepted, so a deployment that relied on the old, broken
behaviour will now see an error where it previously saw silent success.

### Responses no longer leak raw error text

Contract test: `server/httpz`: `TestAbortWithJsonError_UnclassifiedDoesNotLeak`, `TestAbortWithJsonError_WrappedUnclassifiedDoesNotLeak`, `TestStressNoLeakageUnderNonDebug`.

`httpz.AbortWithJsonError` used to place `err.Error()` in `ErrorResponse.Message`
for any error that does not implement `httpx.MessageError` — the debug-mode
guard only ever covered the `Error` field. Driver and database strings
(credentials, hostnames, SQL) were therefore returned to clients in production.
`Message` now falls back to the generic HTTP status text unless the error
carries an explicit user-facing message, which also replaces the empty `Message`
that classified-but-message-less errors used to produce.

### A token without a `uid` claim is rejected

Contract test: `server/auth/jwtauth`: `TestGetUIDRejectsZeroValue`, `TestParsedTokenWithoutUIDIsRejected`; `server/middleware/auth`: `TestParserTokenClaimsErrors`.

`jwtauth.RBACClaims.GetUID` returned `(zero, nil)`. Because the claim is
serialized with `omitempty`, any token signed with the same key for another
purpose (password reset, email verification, an internal service token) parsed
into UID 0 and authenticated as that user. It now returns
`authorizer.MissingUIDError`, which the auth middleware turns into a 401.
Callers that legitimately use 0 or `""` as a user ID must switch to a non-zero
identifier.

### CORS rejects `"*"` combined with credentials

Contract test: `server/middleware/cors`: `TestNewCORSRejectsWildcardWithCredentials`.

`cors.NewCORS` now returns `(httpx.Middleware, error)` and fails with
`cors.ErrWildcardWithCredentials` for that combination. Previously it reflected
the caller's own `Origin` back with `Access-Control-Allow-Credentials: true`,
which let any site read authenticated responses using the victim's cookies.
Per-origin wildcards such as `https://*.example.com` are unaffected.

### The reverse-proxy cache no longer stores private responses

Contract test: `server/service/reverseproxy`: `TestDefaultResponseCacheCheck`, `TestServeCacheReverseProxy_CredentialedResponseNotReplayed`.

The default response check rejects a response when the request carried
`Authorization` or `Cookie`, when the response sets a cookie or declares
`no-store`/`private`, or when it carries a `Vary` the URI-only cache key cannot
satisfy. `Set-Cookie` is also stripped before persisting, covering custom
checkers. Previously a credentialed response — body and session cookie — was
cached under the request URI and replayed to anonymous callers. Deployments that
intentionally cached per-user responses must supply their own
`WithCacheKeyFunc`/`WithResponseCacheCheck`.

`no-cache`, `must-revalidate` and `proxy-revalidate` are rejected as well, as is
a `max-age`/`s-maxage` that is missing, malformed or non-positive, and a body
carrying a `Content-Encoding`. The cache cannot revalidate, and it stores under a
key with no encoding dimension, so a `must-revalidate` response could otherwise be
replayed after its freshness expired and an encoded one sent to a client that
never offered that encoding. Responses cacheable only by virtue of those headers
are fetched from the upstream on every request instead.

### File downloads are served as attachments

Contract test: `storage/test`: `TestFileServerDownloadIsNotRenderable`, `TestFileServerInlineDownloadOptOut`.

`fileserver`'s download endpoint now always sends
`X-Content-Type-Options: nosniff` and, by default,
`Content-Disposition: attachment`. The content type is derived from the key's
extension, so an uploaded `.html` or `.svg` previously executed on the origin
serving `GetBase` — which the bundled file service points at the same base URL
as uploads. Use `WithInlineDownload()` to restore inline rendering when
`GetBase` is a session-free origin.

### `WORKER_ID` accepts 0 and rejects garbage

Contract test: `utils/idgenerator`: `TestParseWorkerID`, `TestInvalidWorkerID`.

`idgenerator` treated `WORKER_ID=0` as invalid and fell back to 1, so under the
standard StatefulSet pattern of deriving the value from a pod ordinal, pod-0 and
pod-1 shared a worker ID and emitted colliding snowflake IDs. Zero is now valid
(the generator's range is `[0, 63]`), and a malformed or out-of-range value
panics during package init instead of silently falling back — guessing an ID
cannot preserve the uniqueness this package exists to provide. (From v0.0.7 the
panic moves to the first `NextId`, or becomes an error from `InitFromEnv`; see
"`idgenerator` builds its global generator on first use".)

### ID generation counts from a fixed epoch

Contract test: `utils/idgenerator`: `TestBaseTimeIsAbsolute`.

`idgenerator` derived its epoch from `time.Date(2024, 1, 1, 0, 0, 0, 0,
time.Local)`, so the tick a process counted from depended on import order
(`boot.InitTimezone` assigns `time.Local` from another package's init) and on the
container's tzdata: the same instant became ticks hours apart, and a restart
under a different zone could re-issue tick ranges the same `WORKER_ID` had
already used. The epoch is now the absolute instant `2023-12-31T10:00:00Z` — the
earliest moment that is 2024-01-01 anywhere on Earth — which also keeps generated
ticks no lower than the old expression at the same instant. Generated values
change. This does not make duplicate worker IDs, clock rollback, or rolling
back to an older epoch safe; worker IDs must remain unique across live instances.

### Captcha rejects empty codes and normalizes its config

Contract test: `utils/exp/captcha`: `TestZeroConfigDoesNotDisableVerification`, `TestNegativeConfigDoesNotPanic`, `TestEmptyCodeIsNeverStored`, `TestRandomCode`.

`NewManager` now defaults non-positive `CodeLength`/`CodeExpiresIn` to
`DefaultCodeLength`/`DefaultCodeExpiresIn`. A zero `CodeLength` used to generate
an empty code that `Verify` then accepted from anyone; a zero `CodeExpiresIn`
expired every code as it was stored. `SaveCode` refuses an empty code and
`Verify` never matches one, and `RandomCode` returns `""` for a non-positive
length instead of panicking.

### `cache/memory` reports use after close

Contract test: `cache/memory`: `TestCloseConcurrentOperations`, `TestCloseIsIdempotent`.

Every method now takes a read lock and returns `cache.ErrClosed` once `Close`
has run, instead of reaching a half-torn-down ristretto. Concurrent
`Close`+`Set` used to park forever on `Wait`, and `Close`+`Del`/`DelAll` panicked
with "send on closed channel" — a routine sequence, since `task.Group` cancels
its members concurrently. `Close` is idempotent and still leaves an injected
ristretto cache open for its owner.

### `task.Group` always stops tasks whose Start ran

Contract test: `core/task`: `TestGroupNaturalCompleteStopsAllTasks`, `TestStagedGroupStartTimeoutAbortsNonFinalStage`, `TestStagedGroupStartTimeoutDoesNotApplyToLastStage`.

If every member's `Start` returned on its own, the group used to mark itself
stopped without calling `Stop`, and a later `Group.Stop` was a no-op. One-shot
tasks (migrations, warmup) never released. `Start` now runs `Stop` for every
task it launched, matching `Manager` and the `Task` contract. `boot.Run` of an
all-oneshot application therefore flushes in `Start` rather than skipping
cleanup.

`WithStartTimeout` is a new opt-in bound on non-final staged-group stages
only. A long-running last-stage `Start` (HTTP, workers) is exempt, and
`NewGroup` is a single stage so the option has no effect there. The error
wraps `ErrStartTimeout` and names the tasks still inside `Start`.

### `task.execute` names the task and stops logging provoked cancellation

Contract test: `core/task`: `TestExecuteWrapsErrorWithName`, `TestExecuteKeepsProvokedCancelAsCanceled`.

Start/Stop errors are wrapped as `<identifier>: <err>` so `errors.Join` still
identifies the member. `errors.Is` / `As` are unchanged. A `context.Canceled`
that the runner itself provoked is no longer logged at Error — a graceful
shutdown no longer looks like every task crashed. A `Canceled` that arrives
while the run context is still live is still a failure and still logged.

### `task.Group.Stop` before `Start` is honoured

Contract test: `core/task`: `TestGroupStopBeforeStart`.

`Stop` returned `ErrGroupNotStarted` and did nothing if it arrived before
`Start` completed its state transition; the group then ran with no way to stop
it, because `Stop` is the only entry point and its channel does not exist until
`Start` creates it. `Stop` now records the request and returns nil, and `Start`
tears the group down immediately. `ErrGroupNotStarted` is removed. This also
stops a nested group from contributing a spurious error to a successful
cascading shutdown.

### `task.Manager` no longer discards wrapped cancellation errors

Contract test: none.

A task returning an error that wraps `context.Canceled` while its run context
was still live had that failure dropped: `Wait`, `GetTaskResult` and `StopTask`
all reported success. The guard now matches `Group`'s and only ignores
cancellation that this run actually caused.

### `mq/redis` `Consume` observes context cancellation

Contract test: `mq/test`: `TestQueueBlockingConsume`.

`BLPOP` was issued with an unlimited timeout, and go-redis applies no read
deadline to it, so cancelling the context did not interrupt a call already in
flight — a consumer parked on an empty queue leaked its goroutine for the life
of the process. It now polls with a bounded block and re-checks the context
between rounds, so cancellation is observed within about a second rather than
never.

### `qiniu` downloads report a real size and a real 404

Contract test: `storage/qiniu`: `TestClientDownloadFallsBackToStat`, `TestIsDownloadNotFoundError`.

`DownloadFile` read `ContentLength` from a field the SDK did not fill, so it was
0 — which the HTTP layer turns into `Content-Length: 0` and an empty response
body for every download served through this driver. It now reports the length
the SDK reads from the HEAD it already performs before requesting the body, and
falls back to a `Stat` only when that length is unknown (a chunked transfer) or
the stored content type is empty. A missing key on the download path answers
with HTTP 404 rather than Qiniu's 612, so it is now mapped to
`storageerr.ErrNotFound` instead of surfacing as a generic 500.

### `qiniu` server-side uploads overwrite existing keys

Contract test: `storage/qiniu`: `TestClientUploadOverwrites`.

`UploadFile` and `UploadLocalFile` signed upload tokens scoped to the bucket
alone, which Kodo treats as insert-only: re-uploading an existing key with
different content failed with 614 instead of replacing the object as `local`,
`kvcache` and `s3` do. Tokens are now scoped to the target key, so an upload
replaces whatever was stored there. Client upload tokens from
`GenerateUploadAuth` are unchanged.

### `qiniu` reports a truncated download as `io.ErrUnexpectedEOF`

Contract test: `storage/qiniu`: `TestClientDownloadReportsTruncation`.

The SDK closes its download pipe without an error before it records a failure
(an ETag mismatch, a failed ranged GET), so a broken download used to read as a
short body followed by a clean `io.EOF` — a download racing an overwrite could
return an empty file and no error. The reader now returns an error wrapping
`io.ErrUnexpectedEOF` when the body ends before the reported `Size`.

### `qiniu` `MoveFile` onto itself is a no-op

Contract test: `storage/qiniu`: `TestClientMoveToSameKey`.

`MoveFile(k, k, false)` reached Kodo, which refused it because the
"destination" exists, so the driver returned `ErrDestExists`. A self-move now
returns nil when the key exists and `storageerr.ErrNotFound` when it does not,
as `s3` already did.

### `s3` downloads fetch body and metadata in one request

Contract test: `storage/s3`: `TestS3ClientDownloadSurvivesOverwrite`.

`DownloadFile` issued a HEAD and returned a lazy `minio.Object` whose body GET
ran on the first `Read`, pinned to the HEAD's ETag; an overwrite in between
failed the read mid-stream with 412 after `Size` and `MIME` had already been
reported for the old version. A single GET now supplies both, which also drops
a round trip. The returned `Reader` is a plain `io.ReadCloser` and no longer
implements `io.Seeker`; type-assert callers must buffer instead.

### `s3` `UploadFile` buffers 16 MiB instead of ~537 MiB

Contract test: `storage/s3`: `TestNewClientPartSize`, `TestS3ClientUploadFileUsesPartSize`.

`UploadFile` streams a reader of unknown length, for which minio-go sizes
multipart parts for a 5 TiB object and holds one ~537 MiB part in memory per
upload, so a handful of concurrent uploads could exhaust a container. The new
`Config.PartSize` (default 16 MiB, minimum 5 MiB, validated by `NewClient`)
sets the part size. The trade-off is a size cap: `UploadFile` now rejects
objects larger than `PartSize * 10000` (~156 GiB by default); raise `PartSize`
if you need more. `UploadLocalFile` knows the file size and is unaffected.

## Contract and robustness fixes

Lower-severity than the section above, but several change what callers observe.

### Cache

Contract test: `cache/test`: `TestByteCacheValueOwnership`; `cache`: `TestCodecCacheCorruptEntry`; `cache/nscache`: `TestNSCacheDelAllOverNoCache`.

- **Byte caches now hold copies.** `mcache` and `memory` stored and returned the
  caller's own slice, while `redis` and `badgerdb` produced fresh ones. Reusing
  an encoding buffer after `Set`, or appending to a value from `Get`, therefore
  corrupted the cache on some backends and not others. Both in-process drivers
  now copy `[]byte`; `Core` documents the rule, and it applies only to byte
  slices — values of other types are still stored as given.
- **`CodecCache.MultiGet` no longer fails a whole batch** because one entry
  cannot be decoded. The bad entry is logged and skipped but left in place:
  deleting it could race a concurrent write of a good value, and `Get` likewise
  returns the decode error without deleting. Previously a single value
  written under an older schema discarded every other result, and one stored without a TTL did so
  permanently, since the loader only rebuilds on a miss.
- **`nocache` implements `KeyLister`**, so `nscache.NSCache.DelAll` works over
  it instead of returning `ErrNotSupported`. Turning caching off by
  configuration used to break `DelAll` on a cache holding nothing.

### Lifecycle

Contract test: `core/task`: `TestGroupCleanupTimeoutOption`; `core/boot`: `TestRun_ShutdownTimeout`; `server/service/file`: `TestWebStopReleasesOwnedUploadTokenCache`; `storage/fileserver`: `TestFileServerCloseOwnsCacheOnlyWhenAsked`.

- **`task.NewGroup` defaults its cleanup timeout to 30s**, matching
  `WithManagerCleanupTimeout`. It was unbounded, so a task whose `Stop` honoured
  its context but never returned left the group stopping — and `Start` blocked —
  forever. Pass `WithCleanupTimeout(0)` for the old behaviour.
- **`boot.WithShutdownTimeout` treats a non-positive duration as unbounded**,
  matching `task.WithCleanupTimeout`. It previously produced an already-expired
  context that skipped graceful shutdown entirely.
- **`file.Web.Stop` releases the upload-token cache, and
  `fileserver.FileServer` has a `Close`.** `NewLocalFileService` allocated an
  in-memory cache whose only owner was the adapter, and the adapter had no
  lifecycle hook, so each service construction left the cache's background
  goroutine and buffers behind for the life of the process. The new
  `fileserver.WithOwnedCache` marks a cache as the adapter's to close; without
  it `Close` does nothing, so a `FileServer` built on a cache you supplied (a
  shared or durable one) still leaves it open. `Close` is idempotent, and after
  it the upload-token path reports the cache's closed error.

### Scheduler

Contract test: `scheduler/asynq`: `TestUnregisteredKindIsNotPrefixRouted`, `TestHandleRejectsEmptyKind`; `scheduler/test`: `TestCronContractStopTimeoutThenRetrySucceeds`.

- **Routing is by exact kind.** asynq's ServeMux falls back to longest-prefix
  matching, and the dispatcher resolved handlers from the matched pattern, so an
  unregistered kind was delivered to a handler registered under a prefix of it —
  `user.email.welcome.v2` landing in the handler for `user.email`.
- **A task with no handler is reported as a failure**, so asynq retries and then
  archives it, matching what the documentation always described. It was
  acknowledged as completed and discarded with only a log line. This also covers
  a task queued before its handler was unregistered, which now surfaces instead
  of vanishing.
- **`Start` returns when the run context is done and does not drain.** An
  earlier release called `Stop(WithoutCancel)` from `Start` so a cancelled
  parent would tear the runtime down, but that made Group/boot shutdown
  budgets unreachable. Call `Stop`. `boot.Run` and `task.Group` always do.
- **`Handle` rejects an empty or blank kind** instead of panicking inside asynq.
- **`Close` takes the same lock `Start` uses**, and a `Stop` that times out no
  longer cancels the shared run context, which used to abort handlers another
  concurrent `Stop` was still legitimately draining.
- The `scheduler` package documentation (`scheduler/scheduler.go`) now states
  that periodic jobs require a single instance. Neither driver coordinates
  across processes, so N replicas run each job N times per tick.

### Messaging

Contract test: `mq/memory`: `TestPubSubIgnoresInvalidQueueSize`.

- **`mq/redis` reports undecodable messages with their raw bytes** through
  `*redis.DecodeError`, and `TryConsume` returns `found=true` for them. It
  previously returned `found=false` with the element already popped and
  destroyed, so the payload was unrecoverable and the caller was told nothing
  had been waiting.
- **`memory.WithQueueSize` ignores sizes below 1.** Zero produced an unbuffered
  channel, and since `Broadcast` sends non-blockingly, an idle subscriber
  silently dropped most messages; negative panicked on first use.
- **`redis.PubSub.Subscribe` performs its round trip outside the lock**, so an
  unresponsive Redis no longer blocks `Close`/`UnsubscribeAll`. A `Subscribe`
  completing after `Close` now returns `redis.ErrPubSubClosed` rather than
  registering a connection nothing would close.

### Log

Contract test: `log`: `TestInitWithBackendsKeepsCurrentOnEmpty`, `TestQuoteIfNeededEscapesStructuralAndControlCharacters`, `TestContextMergeBackendForwardsClose`; `log/zapx`: `TestGroupAttrsKeepTypedEncoding`, `TestSyncSucceedsWithConsoleSink`.

- **`InitWithBackends` with no usable backend keeps the current one** and warns
  on stderr, instead of installing a silent logger and discarding every
  subsequent line. Pass `NewNopBackend()` to discard deliberately.
- **The stdio line format quotes attribute keys that need it** — a key holding a
  space, comma, brace or quote, whether it comes from `With` or from a group —
  so a crafted key can no longer make the line ambiguous. Values were already
  quoted on the same rule.
- **`zapx` encodes a slog group with the same encoders as a top-level
  attribute.** Flattening the group into a `map[string]any` first handed it to
  zap's reflection path, which rendered a nested `time.Duration` as its
  nanosecond count, dropped nested errors, and collapsed duplicate keys, so the
  output depended on how deeply a value was nested.
- **`WrapBackendWithContextMerge` forwards `Close`**, so the documented release
  pattern reaches the wrapped backend's file handle.
- **`zapx.Sync` no longer fails because of the console sink.** Syncing stdout
  issues an fsync the kernel rejects for a pipe, which under a container or CI
  is what stdout always is, so `Sync` used to fail every time and mask a real
  file-sink failure.
- **`zapx.SlogHandler` carries the backend's logger name**, which the bridge
  dropped because zap keeps the name outside the Core.

### HTTP and storage

Contract test: `server/httpz`: `TestWithRecoverRepanicsAbortHandler`; `server/service/reverseproxy`: `TestCacheSaveFailureDoesNotTruncateResponse`, `TestReverseProxyStalledCacheDoesNotStallClient`, `TestWithSaveTimeout`; `storage/fileserver`: `TestUploadTokensAreNamespaced`; `infra/sqlite`: `TestPackageLevelRegistrationsApply`.

- **`WithRecover` re-panics on `http.ErrAbortHandler`**, letting net/http drop
  the connection as intended rather than logging a full stack trace and writing
  500 to a client that already disconnected.
- **The reverse proxy no longer truncates a response when the cache write
  fails.** Both sinks shared an `io.MultiWriter`, which fails as a whole, so a
  rejected cache write cut off the client mid-body while the 200 was already
  sent. Cache saves are now bounded by `WithSaveTimeout` (30s default) and both
  `With*ErrorHandler` options ignore a nil handler and have working defaults.
- **A slow cache no longer throttles the reverse proxy's client.** The body was
  handed to `Cache.Save` through an `io.Pipe`, whose writes return only once the
  reader consumes them, and `Save` reads between writes to the backend: a cache
  that stalled — a congested link, a lock held by another writer, a backend that
  ignored its context — parked the copy loop and with it the client's download.
  Bodies now go through a bounded queue (16 chunks, 32 KiB each) that never
  blocks; once it is full the cache is abandoned and the entry is not stored,
  which the error handler reports as "reverseproxy: cache queue is full". A
  cache backend that is persistently slower than the upstream therefore stops
  populating the cache rather than slowing the response.
- **`kvcache.MoveFile` onto the same key is a no-op** instead of copy-then-delete,
  which reported success while destroying the object.
- **The one-time upload token is consumed with `GetDel`**, closing the window in
  which two concurrent requests could both redeem it.
- **`infra/sqlite` delegates to modernc's registered driver instance**, so
  package-level registrations (scalar functions, collations, connection hooks)
  apply. A zero-value driver carried none of them, and a missing custom
  collation quietly fell back to byte ordering.

### Captcha

Contract test: `utils/exp/captcha`: `TestVerifyLockoutPreservesOutstandingCodes`, `TestRateLimitWindowRolls`, `TestSaveCodeSupersedesPreviousCodes`, `TestSaveCodeLazySweepWithoutManager`.

- **Too many failed attempts freeze verification for 15 minutes instead of
  invalidating the outstanding codes.** Destroying them let anyone who knew a
  phone number wipe the code its owner had just received and, with the send
  limit blocking a resend, keep them locked out indefinitely at no cost.
- **The send limits are rolling windows.** A counter was only reset once it had
  already hit its limit, so a number used a couple of times a day accumulated
  across days until it was refused for a "daily" limit it never reached on any
  single day.
- **Issuing a new code supersedes previous codes for that number, and
  `SaveCode` lazily sweeps expired state.** At most one active code is kept per
  number, preventing brute-force odds from multiplying across resends, and
  `SaveCode` runs `CleanExpired` at most once per minute even when
  `Manager.Start` is not started.

## Contract decisions

Where the repository previously held two answers to the same question, these
settle on one.

### `Close` waits for in-flight handlers

Contract test: `mq/test`: `TestPubSubStopWaitsForRunningHandler`, `TestPubSubClose`.

`mq`'s pubsub drivers returned from `Close`/`UnsubscribeAll` while handlers were
still executing (measured at ~30µs, with the handler mid-run), whereas
`scheduler` already committed to draining. Ordered shutdown needs the stricter
reading — but the ordering is not what the default group provides.
`boot.Application` is a plain `NewGroup`, and a group without stages stops all
its members concurrently; there is no guaranteed order between closing the
pubsub and closing the database or the log backend. An application that needs
the pubsub drained before the database and log backends close must arrange it
itself: nest a `NewStagedGroup` through `boot.NewApplication` and put the
pubsub in the **last** stage, since staged shutdown runs in reverse — the last
stage stops first. Either way, a `Close` that returned while handlers were
still executing pulled the database and log backends out from under a running
handler, so both drivers now wait. `mq.PubSub` documents it, and a shared
contract test covers them. `Close` can now block for as long as a handler runs
— a handler that never returns will stall shutdown, so bound them.

The redis driver's `UnsubscribeAll` waits for every consumer currently draining,
not only the topic's: go-redis signals a closed subscription solely by closing
its message channel, so per-topic accounting is not available. In teardown,
where `UnsubscribeAll` is used, that is the intended effect anyway.

### `TryConsume` reports failure through the error, not the bool

Contract test: `mq/test`: `TestQueueTryConsumeCanceledContext`, `TestQueueClose`.

The documented rule ("when bool is false, error should be nil") was violated by
both drivers and by the contract test that pinned them, and following it
literally produced a loop that spun forever after `Close` while swallowing every
transport error. The contract now matches the implementations and Go's usual
`(T, bool, error)` shape: check the error first; the bool is meaningful only
when the error is nil. No driver behaviour changed — the documentation did.

### Encoded identifiers have exactly one spelling

Contract test: `utils/encoding/baseconv`: `TestDecodeStringRejectsNonCanonicalPadding`; `utils/encoding/numconv`: `TestDecodeRejectsNonCanonicalForms`.

`baseconv` decoding now rejects input the encoder could not have produced
(`ErrNonCanonical`): a trailing partial group whose padding bits are not zero,
input long enough to carry a character that encodes nothing, and a padding
count that is not exactly what the encoder emits — previously any run of
trailing pad characters was stripped, so `"00"` and `"00======"` (and, for the
mathematical path, `"1"` and `"1="`) decoded identically. `numconv`
requires the full eight-byte form, so `Base32ToInt64`/`Base62ToInt64` no longer
accept a value written without its leading zeros. A base32 leftover-bits failure
is wrapped so `errors.Is` matches `numconv.ErrNonCanonical` as well as
`baseconv.ErrNonCanonical`; the error text for that case gains the `numconv:`
prefix.

Previously `"5"` and `"00000005"` both decoded to 5, and two base32 strings
differing only in a discarded bit decoded identically — so distinct strings
denoted the same value and slipped past any deduplication, idempotency key or
cache lookup done on the string, which is what these identifiers exist for.
**Strings produced by this package are unaffected**; only hand-written or
externally generated forms that were never canonical stop decoding.

### `online` must be started

Contract test: `server/middleware/online`: `TestOnlineLifecycleContract`, `TestSweepReclaimsExpiredEntries`.

`online.Online` implements `core/task.Task` and requires `Start` for its storage
to stay bounded. The middleware only writes, and the backing cache reclaims an
expired entry only when that key is read again or the map is swept, so nothing
reclaimed anything: every key ever seen stayed resident, which for a client IP
or session id is unbounded. `Start` sweeps on a timer (`WithTrimInterval`,
default one minute), keeping the full-map scan off the request path. Return the
tracker from the application builder alongside the server. `NewOnline` now takes
options.

## Remaining contract decisions

### PubSub shutdown is two-phase and subscription contexts own delivery

Contract test: `mq/test`: `TestPubSubSubscriptionContextOwnsLifetime`, `TestPubSubStopHonorsContext`, `TestPubSubStopDropsBufferedMessages`, `TestPubSubTaskLifecycle`.

`mq.PubSub` no longer embeds `io.Closer`. `Subscribe` returns a
`mq.Subscription`, and the context passed to `Subscribe` now controls the full
subscription lifetime and is passed to every handler invocation. Cancelling it
or calling `Subscription.Stop` stops that subscription; `Subscription.Done`
closes after its consumer and any running handler return.

Whole-instance shutdown follows the same two phases. `PubSub.RequestStop` and
`StopTopic` only request cancellation, so either is safe to call synchronously
from a handler. `Done` and the channel returned by `StopTopic` report actual
quiescence. `PubSub` now implements `core/task.Task`: `Start` is its blocking
lifecycle wait and `Stop(ctx)` requests cancellation then waits for quiescence
within the caller's deadline. Calling task `Stop` from a handler would wait for
that same handler; handlers must call non-blocking `RequestStop` instead.

Subscribe and Broadcast are deliberately available before `Start`, so an
application can register handlers while building its dependency graph and then
return the PubSub from its `boot.Run` builder. `WithIdentifier` sets the task
identifier when multiple PubSub instances share one task group.

Both drivers now reject Broadcast and Subscribe after RequestStop with
`mq.ErrPubSubClosed`. RequestStop drops buffered messages that have not entered
a handler; PubSub remains best-effort and never drains queued delivery during
shutdown. Redis `StopTopic` waits only for that topic rather than the old
process-wide handler WaitGroup. `MessageQueue.Close` closes the Queue and
requests PubSub stop; task `MessageQueue.Stop(ctx)` is the quiescing form.

### Object keys are normalized, and `UploadFile` returns the normalized key

Contract test: `storage/test`: `TestStorageKeyNormalization`.

`storage.NormalizeKey` defines one rule for every driver: a leading `/` is
dropped, repeated separators and `.` segments collapse, a trailing `/` is
removed, a `..` segment is rejected rather than resolved, and a key that
normalizes to nothing is rejected.

The drivers previously disagreed. `local` folded `"a/"` and `"d//x"` through
`filepath.Clean` but returned the caller's raw key from `UploadFile`, so a key
persisted in a database resolved here — it was normalized again on the way back
in — and 404'd on `s3` or `kvcache`, which kept keys verbatim. An empty key was
rejected by `local` while `kvcache` stored an object reachable only by the empty
string. **Persist the key `UploadFile` returns, not the one passed in.**

Listing prefixes are not keys and are unaffected: an empty prefix still means
"list everything", so `ListFiles` only strips a leading separator.

### Batch cache operations are documented as non-atomic

Contract test: none.

`Bulk` now states that `MultiSet`/`MultiDel` are not atomic: a non-nil error
means at least one entry failed, entries that succeeded may already be visible,
and nothing is rolled back. No driver changed. The contract follows what redis
can actually offer — a pipeline cannot revert commands already sent — so
compensating for a failed batch by deleting what it "would have" written is
unsafe. `mcache` remains atomic in practice, while `badgerdb` writes one
transaction when a batch fits within badger's transaction size limit and splits
larger batches across transactions; do not rely on batch atomicity.

### `badgerdb.DelAll` no longer uses `DropAll`

Contract test: `cache/badgerdb`: `TestDelAllBatches`.

It enumerates and deletes in batches, like `nscache.DelAll`. badger documents
`DropAll` as unsafe against concurrent reads — the caller must guarantee none are
in flight or it may panic — and that guarantee cannot be offered through
`Evictor`, a required member of the `Cache` interface that any holder of a
`cache.ByteCache` can call without knowing the driver underneath. Like the
nscache equivalent it is not atomic: a key written between the scan and the
delete survives.

### A log call cannot abort the goroutine that made it

Contract test: `log`: `TestLogSurvivesPanickingAttr`, `TestLogSurvivesSelfReferentialValue`; `log/zapx`: `TestLogSurvivesPanickingAttr`.

Both backends recover around attribute rendering and emit an `attr_error` field
instead. Attribute values are arbitrary caller data, so a `Stringer` or
`MarshalJSON` of their own can panic; previously that propagated out of `Log` on
the zapx backend while the stdio backend degraded, so swapping backends changed
whether an application survived its own logging. For zapx the recover has to
wrap the write, because `zap.Any` is lazy and the value is encoded at write time.

`formatAny` also refuses to format a value that is cyclic or nested deeper than
32 levels, reporting it instead. `fmt.Sprint` has no cycle detection, and the
resulting stack overflow is fatal to the process and cannot be recovered — it
has to be prevented before formatting starts.

### `local` writes survive power loss

Contract test: none.

`writeFileAtomic` now fsyncs the parent directory after the rename. Syncing the
file only covers its contents; the directory entry could still be in the page
cache, so the durability the doc comment promised held against a process crash
but not against power loss.

### `search.Result.Total` is documented as an estimate

Contract test: none.

It always was one — Meilisearch clamps it to `pagination.maxTotalHits`, 1000 by
default — but the field was documented as an exact count, so paginating on it
ran off the end of the results. No behaviour changed.

### `RecoveryLog` leaves a committed response alone

Contract test: `server/middleware/logger`: `TestRecoveryEntriesAgree`.

`RecoveryLog` and `httpz.WithRecover` now share `httpz.HandlePanic`. A panic
after the response was committed is still logged, but `RecoveryLog` no longer
calls `Status(500)` / `NoContent(500)` on top of the bytes already sent.

### Deadline expiry renders as 504

Contract test: `server/httpz`: `TestParseError_DeadlineExceededIs504`.

`httpz.ParseError` maps an error matching `context.DeadlineExceeded` to 504
Gateway Timeout; it was 500. An `httpx.StatusError` in the chain still wins, and
`context.Canceled` is unchanged. Custom parsers that fall back to `ParseError`
inherit the change; clients or alerts keyed on 500 for timeouts must also
accept 504.

### Reverse-proxy cache keys include the Host

Contract test: `server/service/reverseproxy`: `TestDefaultCacheKey`, `TestServeCacheReverseProxy_HostIsPartOfDefaultKey`.

The default cache key is the inbound Host followed by the request URI; it was
the URI alone, which let one request with a forged Host (forwarded upstream as
`X-Forwarded-Host`) store the page every client is served. Entries stored under
the old key are no longer found, and their bodies stay in storage until removed.

### Call-site log attrs win over context attrs

Contract test: `log`: `TestContextAttrsYieldToCallSiteAttrs`.

An attr passed at the call site wins over a `ContextWithAttrs` attr with the
same key, and each key appears once per entry. With
`WrapBackendWithContextMerge` the context value used to win; without it both
were written, giving duplicate JSON keys in zap.

### `logbuffer` captures attr values when they are logged

Contract test: `log/logbuffer`: `TestBufferCapturesValuesWhenLogged`, `TestBufferEntryJSONIsUnchangedByCapture`.

`Entry.Attrs` keeps nil, strings, booleans, numbers, `time.Time` and
`time.Duration` as they are and errors as their message; every other value is
stored as the `json.RawMessage` of its JSON encoding (or as text when it cannot
be encoded). The buffer used to keep the caller's own maps, slices and pointers
and encode them later, so a caller mutating a logged map could crash the process
while the tail serialized it, and history changed after the fact. The JSON of an
entry is unchanged; code that type-asserted non-scalar values in `Entry.Attrs`
must decode the `json.RawMessage` instead.

### Out-of-range log levels clamp to the nearest level

Contract test: `log`: `TestStdioBackendClampsOutOfRangeLevels`; `log/zapx`: `TestOutOfRangeLevelsClampToNearest`; `log/logbuffer`: `TestBufferClampsOutOfRangeLevels`.

A level below `LevelDebug` is logged as debug and one above `LevelError` as
error by every backend. zapx used to log both as info, and stdio and logbuffer
dropped levels below debug and printed others as "unknown".

### Public base URLs must be absolute http(s) URLs

Contract test: `storage/urlhandler`: `TestNewHandler`; `storage/qiniu`: `TestNewClientRequiresAbsolutePublicBase`.

`urlhandler.NewHandler` returns an error unless the base has an http or https
scheme and a host. A relative base generated URLs that `ExtractKeyFromURL`
turned into a different key. qiniu with an empty or relative `PublicBase`, and
a fileserver with a relative `GetBase`, now fail at construction. A path starting
with `/` is accepted again after v0.0.8; see "Unreleased".

### s3 presigned uploads require the signed Content-Type

Contract test: `storage/s3`: `TestS3ClientGenerateUploadAuthSignsContentType`.

`GenerateUploadAuth` signs a Content-Type derived from the file extension into
the presigned PUT and returns it in `UploadAuthorization.Headers`; active
content (HTML, SVG, XML, scripts) and unknown extensions get
`application/octet-stream`, so an upload cannot be served as a page on the
bucket's origin. Clients must send the returned headers exactly, or S3 answers
403.

### `ListFiles` returns only addressable keys

Contract test: `storage/test`: `TestFileListerSkipsUnaddressableKeys`.

s3 and qiniu skip keys that are not in `storage.NormalizeKey` form, such as
console folder markers (`photos/`) or `a//b`. Every other method normalizes its
key first, so such a key could be listed but not deleted or read, and a
list-then-delete loop never finished.

### A custom error parser's message wins over `MessageError`

Contract test: `server/httpz`:
`TestAbortWithJsonError_CustomParserMessageBeatsMessageError`.

When the parser installed with `SetDefaultErrorParser` returns a non-empty
message, it is written as is; an `httpx.MessageError` in the chain only fills
in an empty one. It used to replace the parser's message, so a parser could not
localize or rewrite those errors. Parsers that fall back to `httpz.ParseError`
are unaffected.

### `NewRBACClaims` sets `iat` instead of `nbf`

Contract test: `server/auth/jwtauth`:
`TestNewRBACClaimsToleratesIssuerClockAhead`.

Tokens built with `NewRBACClaims` no longer carry `nbf`, which was the issue
time and rejected a fresh token on a server whose clock ran behind the issuer's.
They carry `iat`, which `ParseToken` does not validate. Existing tokens with
`nbf` still validate as before.

### `reverseproxy` bypasses shared cache lookup on credentialed requests

Contract test: `server/service/reverseproxy`: `TestServeCacheReverseProxy_CredentialedRequestBypassesCachedAnonymousResponse`.

`defaultCacheKey` now returns `""` when the inbound request carries
`Authorization` or `Cookie` headers, matching `defaultResponseCacheCheck` on the
write side so credentialed requests no longer replay cached anonymous GET
responses.

### `cors` rejects unbounded wildcard patterns with `AllowCredentials`

Contract test: `server/middleware/cors`: `TestNewCORSRejectsBroadWildcardsWithCredentials`.

When `WithAllowCredentials(true)` is enabled, `NewCORS` now returns
`ErrWildcardWithCredentials` for any wildcard origin lacking a fixed
non-wildcard host label (such as `"**"`, `"https://*"`, `"*://*"`, `"*:*"`,
`"*.*"`), while concrete subdomain/port wildcards like `"https://*.example.com"`
and `"http://localhost:*"` remain valid.

### `urlhandler` rejects non-HTTP(S) schemes, protocol-relative URLs, and empty hosts

Contract test: `storage/urlhandler`: `TestHandler_ExtractKeyFromURLWithMode`.

`ExtractKeyFromURLWithMode` now rejects non-`http`/`https` URL schemes (e.g.
`ftp://...`, `file:///...`), protocol-relative URLs (`//host/...`), and empty-host
HTTP(S) URLs (`https:///...`) in both strict and non-strict modes.

### `ratelimiter` defaults to `mcache` with throttled cleanup

Contract test: `server/middleware/ratelimiter`: `TestNewRateLimiterDefaultMapCacheDeterministicAndTrims`.

When `WithCache` is omitted, `NewRateLimiter` and `NewRateLimiterByClientIP`
now default to `mcache.NewMapCache` trimmed lazily on writes at a 1-minute
throttle instead of `memory.NewMemoryCache` (Ristretto), eliminating leaked
background goroutines and probabilistic write admission drops under key bursts.

### `authorizer` default error messages are now English

Contract test: `server/auth/authorizer`: `TestAuthorizerSentinelErrorMessages`.

`TokenNotFoundError`, `NeedLoginError`, `PermissionError`, and
`MissingUIDError` now use English default messages while preserving their
HTTP status codes, internal causes, and `errors.Is` identity.

### `scheduler` `Start` returns `nil` on `Stop`, honors `WithMaxRetry(0)`, and rejects blank job names

Contract test: `scheduler/test`: `TestSchedulerStartReturnsNilOnStopAndCtxErrOnCancel`, `TestCronContractValidationAndAfterStartErrors`; `scheduler/asynq`: `TestEnqueueWithMaxRetryZeroDisablesRetries`.

- `scheduler/cron` and `scheduler/asynq` now return `nil` from `Start` when
  stopped via `Stop` (while preserving `ctx.Err()` on external context
  cancellation without `Stop`).
- `scheduler.WithMaxRetry(0)` now sets `asynq.MaxRetry(0)` instead of falling
  back to Asynq's default 25 retries.
- `Register` in both `scheduler/cron` and `scheduler/asynq` now rejects empty or
  whitespace-only job names.

### `task.Group.Start` propagates parent `DeadlineExceeded` regardless of member mode

Contract test: `core/task`: `TestGroupStartParentDeadlineExceededWithServerTasks`.

When a parent context expires with a non-cancel error such as
`context.DeadlineExceeded`, `Group.Start` now returns that error even if all
members are `Stop`-driven server tasks that return `nil` on shutdown. Ordinary
parent `context.Canceled` still resolves to `nil`.

### Fail-fast dependency checks in `kvcache`/`nscache` and normalized `HashExt` input

Contract test: `storage/kvcache`: `TestNewClientRequiresNonNilCache`; `cache/nscache`: `TestNewNSCacheCheckedValidatesNamespace`; `storage`: `TestBuildUploadFileName`.

- `kvcache.NewClient` and `nscache.NewNSCacheChecked` now reject `nil` (and
  typed-nil) caches at construction; `NewNSCacheChecked` also rejects empty
  namespaces with `ErrInvalidNamespace`. `fileserver.NewCDNAdapter` likewise
  guards against typed-nil dependencies before running cleanup.
- `BuildUploadFileName` with `UploadNamingStrategyHashExt` now hashes
  `path.Base(fileName)` instead of the unstripped path string, matching
  `UploadNamingStrategyOriginal`.

### Server handler and recovery response consistency

Contract test: `server/httpz`: `TestWithText`, `TestWithFormOptionsDefaults`; `server/middleware/logger`: `TestRecoveryEntriesAgree`.

- `httpz.WithText` now honors status codes in `200..599` set via `ctx.Status`
  (writing `NoContent` for `204`/`304`), matching `httpz.WithJson`.
- `httpz.WithFormAllowExtensions` now replaces earlier allowlists (and passing
  none clears the allowlist) rather than merging them.
- `logger.RecoveryLog` and `logger.RecoveryLogErr` now emit `httpz.ErrorResponse`
  JSON 500 bodies via `httpz.AbortWithJsonError` instead of an empty 500 body.

### `log.DisableStack()` and `zapx` `WithMinLevel` support

Contract test: `log`: `TestStdioBackendDisableStackClearsInheritedStackAt`; `log/zapx`: `TestDisableStackAndWithMinLevelAcrossZapxPaths`.

Added `log.DisableStack()` so child loggers can clear inherited `WithStackAt`
thresholds across both `StdioBackend` and `zapx`. `zapx.NewBackend`, `With`,
and `SlogHandler` now honor `log.WithMinLevel` (overriding `Config.Level` at
construction and tightening thresholds on derived instances).

### `baseconv.DecodeString` error order and `numconv` CSPRNG sampling

Contract test: `utils/encoding/baseconv`: `TestDecodeStringInvalidCharPrecedesPaddingLength`; `utils/encoding/numconv`: `TestRandomGenerators`.

- `baseconv.DecodeString` now validates alphabet characters before checking
  canonical padding length, so strings like `"!=="` report the invalid
  character rather than `ErrNonCanonical` (padding-only inputs like `"========"`
  still fail with `ErrNonCanonical`).
- `numconv.RandomBase32` and `numconv.RandomBase62` now draw uniformly from
  `crypto/rand` via rejection sampling instead of `math/rand/v2`.

## Known limitations (unchanged since v0.0.3, not regressions)

- `mcache.Map` has no size bound and no background eviction. Expired entries are
  reclaimed only by `Trim` or when that key is accessed again (`Count`
  deliberately does not reclaim).
- `badgerdb.Database` never runs `RunValueLogGC` and does not expose it, so the
  value log is not reclaimed.
- The `redis` driver takes a `*redis.Client`, so Cluster and Sentinel
  deployments are not supported.
