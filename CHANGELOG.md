# Changelog

This file starts at v0.0.7. Earlier releases had no changelog; their
signature changes are listed in `compat/api-incompatibilities-from-v0.0.3.txt`
and their runtime behaviour changes in `compat/behavior-changes.md`, both
measured from v0.0.3. The section "Earlier changes that shipped without a
changelog" below points at the ones most likely to surprise an upgrade.

## Unreleased

### Breaking changes

- sphere requires `httpx` v0.1.0-rc.2, which contains `httpx/stdx`. Remove
  `github.com/go-sphere/httpx/stdx` from your `go.mod`; with both, the build
  fails with `ambiguous import`. `stdx.New` now returns `*stdx.Engine`, so drop
  assertions such as `stdx.New().(http.Handler)`, and a route that uses one
  parameter name twice panics at registration. The Gin, Echo, Fiber and Hertz
  adapters moved to `github.com/go-sphere/x`. The `httpx` changelog has the
  details.

- `search`, `search/meilisearch`, `server/service/reverseproxy` and
  `utils/exp/captcha` moved to the `github.com/go-sphere/x` module. Update the
  imports:

  | Before | After |
  |---|---|
  | `github.com/go-sphere/sphere/search` | `github.com/go-sphere/x/search` |
  | `github.com/go-sphere/sphere/search/meilisearch` | `github.com/go-sphere/x/search/meilisearch` |
  | `github.com/go-sphere/sphere/server/service/reverseproxy` | `github.com/go-sphere/x/reverseproxy` |
  | `github.com/go-sphere/sphere/utils/exp/captcha` | `github.com/go-sphere/x/captcha` |

  One signature differs: `captcha.Sender.SendCode` and `captcha.Manager.SendCode`
  take a context first, so that a slow SMS provider can be cancelled or timed
  out:

  | Before | After |
  |---|---|
  | `SendCode(number string, code string) error` | `SendCode(ctx context.Context, number string, code string) error` |
  | `manager.SendCode(number)` | `manager.SendCode(ctx, number)` |

  sphere no longer requires `github.com/meilisearch/meilisearch-go`.

- `scheduler`, `scheduler/cron` and `scheduler/asynq` moved to the
  `github.com/go-sphere/x` module, with the same APIs. Update the imports:

  | Before | After |
  |---|---|
  | `github.com/go-sphere/sphere/scheduler` | `github.com/go-sphere/x/scheduler` |
  | `github.com/go-sphere/sphere/scheduler/cron` | `github.com/go-sphere/x/scheduler/cron` |
  | `github.com/go-sphere/sphere/scheduler/asynq` | `github.com/go-sphere/x/scheduler/asynq` |

  sphere no longer requires `github.com/hibiken/asynq` and
  `github.com/robfig/cron/v3`.

- `mq`, `mq/memory` and `mq/redis` moved to the `github.com/go-sphere/x`
  module, with the same APIs. Update the imports:

  | Before | After |
  |---|---|
  | `github.com/go-sphere/sphere/mq` | `github.com/go-sphere/x/mq` |
  | `github.com/go-sphere/sphere/mq/memory` | `github.com/go-sphere/x/mq/memory` |
  | `github.com/go-sphere/sphere/mq/redis` | `github.com/go-sphere/x/mq/redis` |

  No official template uses them, and their interfaces may still change: a
  consumed message is not acknowledged or redelivered.

- `cache.FetchCached`, the builder of `GetEx`, `GetObjectEx` and `GetJsonEx`,
  takes a context:

  | Before | After |
  |---|---|
  | `func() (T, error)` | `func(ctx context.Context) (T, error)` |

  A builder had to capture its caller's ctx, and with `WithSingleflight` that
  made one caller leaving fail the shared build for everyone waiting. The ctx it
  now receives is not canceled with any single caller there; without
  `WithSingleflight` it is the caller's own. Add the parameter and use it in place
  of the captured ctx. A shared build has no deadline, so put a timeout on ctx if
  the work can hang.

- `memory.Cache.SetAllowAsyncWrites` is removed, and
  `memory.NewMemoryCacheWithRistretto` loses its `allowAsyncWrites` parameter:

  | Before | After |
  |---|---|
  | `NewMemoryCacheWithRistretto(cache, calculateCost, false)` | `NewMemoryCacheWithRistretto(cache, calculateCost)` |

  With async writes on, a second `Set` of a new key was discarded and the cache
  kept the old value, and `GetDel` could miss a value that then stayed readable.
  ristretto offers no way around either. Writes are always applied before they
  return, as they were by default.

- `storage.FileLister.ListFiles` returns file metadata instead of keys, and
  `storage.FileInfo` has two more fields, `Key` and `ModTime`, which
  `FileStater.StatFile` fills too:

  | Before | After |
  |---|---|
  | `ListFiles(...) (keys []string, next string, err error)` | `ListFiles(...) (files []storage.FileInfo, next string, err error)` |

  A job that deletes uploads nobody refers to has to skip recent ones, and no
  method told when a file was written; adding up sizes took one `StatFile` per
  file. Read `file.Key` where you used the key. `s3` leaves `MIME` empty in a
  listing, because the S3 list API does not return it. A `FileInfo` literal
  without field names no longer compiles.

- `storage.URLHandler.GenerateURL` and `GenerateURLs` lose their `params`:

  | Before | After |
  |---|---|
  | `GenerateURL(key string, params ...url.Values) string` | `GenerateURL(key string) string` |
  | `GenerateURLs(keys []string, params ...url.Values) []string` | `GenerateURLs(keys []string) []string` |

  Every driver ignored them, so a cache-busting `v=2` never reached the URL.
  Append the query to the result yourself. Calls without `params` need no change;
  a type of your own that implements the interface does.

- `cache/redis`: `DelAll` returns `cache.ErrNotSupported` and deletes nothing. It
  ran `FLUSHDB`, so clearing a cache through the `Cache` interface also deleted
  queues and any other data in the same Redis database. Wrap the cache in
  `nscache`, whose `DelAll` clears one namespace, or call the new
  `ByteCache.FlushDB` to clear the database.

- `task.Group.Start` only starts and reports; `Group.Stop` is the only teardown.

  | | Before | After |
  |---|---|---|
  | A task fails | `Start` stops the others, then returns | `Start` returns at once; call `Stop` |
  | Every task has returned | `Start` stops them, then returns | `Start` returns; call `Stop` |
  | `Start`'s ctx ends | the tasks are cancelled and stopped; nil for `Canceled` | `Start` returns `ctx.Err()`; the tasks run until `Stop` |
  | Errors | returned by `Start` and again by `Stop` | each returned once |

  Two owners of the teardown meant that after a task failed, `boot.Run` learned
  of it only when the group had finished stopping: `WithShutdownTimeout` did not
  apply, the before-stop hooks ran on stopped servers, and one task that never
  returned kept the process alive for good. Programs that use `boot.Run` need no
  change. Code that runs a `Group` or an `Application` itself must call `Stop`
  after `Start`, or use `boot.Run`, also for one-shot jobs.

- `task.WithCleanupTimeout` is removed. The ctx of `Group.Stop` is the only
  bound; with `boot.Run`, set `boot.WithShutdownTimeout`, which is no longer
  capped at 30 seconds.

- A task's `Start` context is cancelled after its `Stop` has returned, no longer
  before, so that work in flight can drain. A `Stop` that waits for a `Start`
  which only watches its context now waits until the shutdown timeout: make
  `Stop` end `Start` (close a channel, cancel a context of your own), or do not
  wait, because the runner does.

- `task.Manager` moved to the `github.com/go-sphere/x` module:

  | Before | After |
  |---|---|
  | `github.com/go-sphere/sphere/core/task` | `github.com/go-sphere/x/taskmanager` |
  | `task.NewManager`, `task.WithManagerCleanupTimeout` | `taskmanager.NewManager`, `taskmanager.WithManagerCleanupTimeout` |
  | `task.ErrTaskAlreadyExists`, `task.ErrTaskNotFound` | `taskmanager.ErrTaskAlreadyExists`, `taskmanager.ErrTaskNotFound` |

- `core/task/multierr` and `core/task/scripttask` are removed. Use
  `errors.Join`, and `tasktest.Fake` with `StartFunc` and `StopFunc`.

- `boot.WithShutdownTimeout` defaults to 10 seconds instead of 30. It is spent
  up to twice, by the before-stop hooks and by `Stop`, so the old default could
  outlast the 30 seconds Kubernetes waits before it kills a pod. Set it if your
  service needs longer to drain.

### Added

- `httpz.WithStreamShutdown(ctx)`: middleware that ends the `httpz.WithSSE`
  streams passing through it when ctx is done. An engine's `Stop` waits for
  requests in flight, so one open stream held it until its deadline; cancel ctx
  just before calling `Stop`. A stream ended this way sends no terminal event,
  and one that has not sent anything answers 503. Other requests are not
  affected.
- `log.NewSlogHandler(backend)`: an `slog.Handler` that writes records to any
  `log.Backend` as the Context methods of a `Logger` do, with the attrs of the
  request context.
- `server/auth/oauth`: sign-in with GitHub or any OpenID Connect provider, by
  authorization code with PKCE. It says who the user is and the application
  issues its own token. The server keeps nothing between the two steps: a secret
  in the browser ties the callback to the sign-in that started it. New
  dependencies are `coreos/go-oidc` and `golang.org/x/oauth2`, which only
  programs that import the package compile in.
- `utils/netguard`: `netguard.DenyPrivate` is a `net.Dialer` `Control` function
  that refuses connections to addresses outside the public internet, for clients
  that request user-supplied URLs such as webhooks (SSRF). It checks the address
  after DNS resolution, so redirects and DNS rebinding are covered. The error
  wraps `netguard.ErrPrivateAddress`. Clear the transport's `Proxy`, or the
  check sees the proxy instead of the target.
- `task.Group` logs a warning that names the tasks when a stage has kept later
  stages from starting for ten seconds, as a server or worker in an early stage
  does.
- `tasktest.AssertLifecycleContract` also checks a `Start` that comes after
  `Stop`, a `Stop` after `Start` has returned, and a `Stop` while `Start` has been
  running for a moment. The last finds a `Stop` that waits for `Start` without
  ending it.
- `boot.RunContext`: `Run` with a parent context. Cancelling it requests the
  same graceful shutdown as a signal (before-stop hooks, `Stop` under the
  shutdown budget, after-stop hooks) and returns nil when that is clean. The
  tasks' `Start` context is cancelled only after `Stop` returns.
- `server/middleware/deadline`: `deadline.New(d)` puts a deadline on the
  request context. It is cooperative: nothing interrupts the handler, and an
  error returned after the deadline renders as 504 unless it carries an
  explicit status.
- `ratelimiter`: a 429 carries `Retry-After`, the seconds until the next token,
  unless the limiter has no burst or no refill. For a frontend on another origin,
  add it to `cors.WithExposeHeaders`.
- `auth`: with `WithAbortOnError(false)`, an ignored error with a 5xx status is in
  the access log as `auth_error`. A session store that was down used to turn
  callers into guests without a trace.
- `logger.New(lg, opts...)` with `logger.WithoutQuery` and
  `logger.WithQueryKeys`, to keep query strings, or all but named parameters,
  out of the access log. `logger.Log(lg)` is unchanged and still logs the raw
  query. `stack.WithAccessLog` passes these options to the stack's access-log
  layer.
- `storage/fileserver`: downloads honour a single byte `Range` (206, or 416
  beyond the end) and send `Accept-Ranges: bytes` when the store's reader can
  seek: `storage/local` and, now, `storage/kvcache`. `s3` and `qiniu` stream
  their objects and still answer with the whole object. Needs the `httpx`
  release that adds `ServeContent`.
- `httpz.WithErrorPolicy(httpz.ErrorPolicy{Parser, Debug})`: middleware that sets
  the error parser and debug mode for one engine or route group, instead of the
  whole process. `httpz.ErrorStatusFor(ctx, err)` resolves a status under it, and
  the access log and telemetry use it. `SetDefaultErrorParser`, `SetDebugMode` and
  `ErrorStatus` are unchanged and remain the default. A request refused before
  middleware runs (a declared body over the engine's limit) still uses the
  process-wide settings.

### Changed

- `boot`: a before-start hook that fails, or during which `RunContext`'s context
  ends, keeps the later before-start hooks from running. They used to run anyway,
  so a warm-up ran after a failed migration, and `Run` returned all their errors;
  it now returns the first. After-stop hooks run as before, and must cope with a
  before-start hook that never ran.
- `boot` logs a warning when a hook is still running half a second after its
  deadline. `Run` waits for hooks, so one that ignores its context holds up the
  shutdown.
- `task.Group` logs how long each task's `Stop` took.
- `log`: `SlogLogger` of `MultiBackend` and the context-merge wrapper, and
  `SlogLogger` and `SlogHandler` of `zapx.Backend`, are built on
  `log.NewSlogHandler`. A record reaches every child instead of the first one with
  a bridge, so `logbuffer` sees it, and carries `request_id` and the like. sphere
  no longer requires `go.uber.org/zap/exp`.
- `logbuffer` cuts a message or attr value at 8 KiB. The ring only counted
  entries, so requests with a large `User-Agent` or path could fill the memory
  through the access log: 400 of them held 350 MiB.
- `zapx`: the console escapes control characters in a message, as the JSON file
  and `StdioBackend` do. A line break in logged input could forge an entry.
- `zapx.NewBackend` warns on stderr when `Config.Level` is not a level, and still
  uses info.
- `cache.WithSingleflight`: a load reads the cache once more before it runs the
  builder, so a caller whose miss is outdated uses the value stored meanwhile. A
  miss costs one more cache read.
- `cache.GetEx`, `GetObjectEx` and `GetJsonEx` log a Warn entry
  (`cache: write-back failed`, with the key and the error) when storing a
  freshly built value fails. The caller still gets the value and a nil error.
- `httpz.AbortWithPanic` is the shared
  render step for a recovered panic (`WithRecover`, `logger.RecoveryLog`).
- `httpz.AbortedError` returns the error `AbortWithJsonError` rendered, and
  `logger.Log` records it as the `error` attr of the access entry: an error
  that `WithJson` and the other wrappers render themselves used to appear in no
  log. `AbortWithJsonError` renders an error that follows the request
  deadline as 504, as the deadline middleware documents.
- `httpz.WithSSE` ends a stream the same way whichever of the producer's
  result and the request context is seen first, and logs a failed stream that
  maps to a 5xx. `WithSSERetry` below one millisecond is ignored instead of
  failing every stream.
- `storage/fileserver` serves a key with no known type as
  `application/octet-stream` rather than letting net/http sniff the body;
  `s3.GenerateUploadAuth` clamps the presign TTL to what S3 accepts (one
  second to seven days).
- `cors` answers only preflights: `OPTIONS` requests with `Origin` and
  `Access-Control-Request-Method`. It used to answer every `OPTIONS` request with
  204, so an `OPTIONS` route of the application never ran. A plain `OPTIONS`
  request now reaches its route, or gets 405 or 404.
- `cors`: a list that contains `"*"` answers every request with the literal
  `*`, whatever else it lists; it used to echo a listed origin without a
  `Vary: Origin`.
- The telemetry span name for a non-standard HTTP method is `HTTP`, as the
  semantic conventions require, instead of `_OTHER`.
- `logger.Log` chooses the level of an access entry from the response status:
  Error for 5xx, Info otherwise, with any error as the `error` attr. A 404 or
  401 is no longer an Error entry, and a 500 rendered by `WithJson` is.
- `auth.NewAuthMiddleware` keeps an explicit status on a parser or loader error
  (a 500 from a failing session store, a 403 for a suspended account) instead of
  rewriting it to 401. `selector.NewSelectorMiddleware` treats a nil matcher as
  matching every request, so the wrapped middleware is not silently skipped.
- `reverseproxy`: requests with a `Range` header bypass the cache, a response
  whose `Expires` is not in the future (and has no `max-age`) is not cached, a
  cache entry whose body is gone reads as a miss and is cleaned up, and
  `CommonCache.Delete` and `Save` honour their context while waiting for a key.
- `fileserver.NewCDNAdapter` checks `PutBase` by the same rules as `GetBase`. A
  relative base such as `files`, or one with a query or fragment, is an error; it
  used to give broken upload URLs.
- `urlhandler.NewHandler` accepts a path such as `/files` as well as an absolute
  URL, and with it `fileserver` (`PutBase`, `GetBase`), `file.NewLocalFileService`
  and `s3`: the URLs have no host, for files served from the page's own origin.
  v0.0.8 refused such a base because `ExtractKeyFromURL("/files/a.png")` returned
  `files/a.png`; it now returns `a.png`. `qiniu` still needs an absolute URL.
- `storage`: an invalid client-supplied upload file name or `biz_dir` matches
  `storageerr.ErrFileNameInvalid` (400 instead of 500). `urlhandler` puts keys
  in the form `storage.NormalizeKey` gives them in both directions, so
  `ExtractKeyFromURL` equals the key `UploadFile` returned and
  `GenerateURL("a/./b")` is the URL of `a/b`.
- `ratelimiter.NewRateLimiterByClientIP` limits IPv6 clients per /64 instead of
  per address, which an IPv6 client can change at will.
- `logger`: a request that failed because its client disconnected
  (`context.Canceled`) is logged at Info instead of Error.
- `cors.NewCORS` rejects credentials with a wildcard that ends the host
  (`https://example.*`), which also matches `https://example.evil.com`.
- `cors`: Allow-Methods, Allow-Headers and Max-Age are sent on preflight
  responses only, Expose-Headers on actual responses only, and a request whose
  origin is not allowed gets only `Vary`. A sub-second `WithMaxAge` omits the
  header instead of sending `0`, an allowed origin written with a trailing
  slash matches, and a credentialed wildcard that runs into the next label
  (`https://*example.com`) is rejected like other unbounded patterns.
- `log`: values with `Error`, `String` or `Format` methods are formatted by
  calling them and no longer replaced by an `<unformattable>` placeholder
  because their object graph has a cycle (protobuf messages, errors holding a
  request, contexts); only containers `fmt` itself would recurse through are
  refused. `StdioBackend` stack traces start at the call site. Entries below the
  minimum level no longer run the context extractor or merge context attrs.
  `zapx/BENCHMARK.md` is removed.
- `task.Group`: a stage is stopped only once every `Start` of the stage after it
  has returned, not just its `Stop`. A stage that comes up when the shutdown
  timeout is spent, or has less than two seconds left, shares two seconds with
  the ones before it, and the after-stop hooks get at least two as well; with
  time left on the clock they used to get only that. The error for tasks that did
  not stop in time reads `stop timed out: <tasks>`.
- `boot` drops its unreachable before-build and after-build-failure hooks, and
  `RunContext` treats a context that ends during a before-start hook as a
  cancellation. `Run`'s error lists a task's failure first.
- `online`: a `Start` that returns because its context ended also stops the
  middleware from recording. `docs`: the served Swagger document drops
  `schemes`. `httpz.StopServer` warns about a forced stop only when the drain
  was really cut short by the context.
- `idgenerator` takes IDs at most 100 milliseconds ahead of the clock in a
  burst, instead of 2 seconds. A process restarted within that time with the same
  worker ID repeats IDs: after a burst of 100,000 and a restart one second later,
  40% were repeated. A burst of up to about 6000 IDs is as fast as before; a
  larger one waits for the clock (100,000 take about 1.7 seconds, not 20
  milliseconds). The sustained rate and the ID layout are unchanged.
- `httpz.MatchOperation` panics when an operation is not in the endpoints it is
  given. It could never match, so the auth or rate limit it selects silently did
  not run.
- `jwtauth` validates the claims of a pointer claims type (`*T`) through the
  type's own `jwt.Claims` methods, as for a value type.

### Fixed

- `httpz.WithFormFileReader` and `WithFormFileBytes` hold a body without a
  `Content-Length` (chunked) to `WithFormMaxSize` plus 1 MiB while reading it.
  They used to store all of it before answering 413.
- `zapx`: a value whose `MarshalJSON` panics no longer panics out of an `slog`
  call; the entry carries `attr_error`, as one logged through `log` does.
- `httpz.AbortWithJsonError` labels its body `application/json` when the handler
  had already set another `Content-Type`, as an export that fails half way does.
  The JSON envelope used to go out as, say, `text/csv`.
- `storage/fileserver`: an upload answers 400 instead of 500 when the client
  disconnects before the end of the body, or when the store refuses the key as
  invalid. `storage/local` fails with `storageerr.ErrFileNameInvalid` when a
  name to write is longer than the filesystem allows.
- `cache.GetJsonEx` and `GetObjectEx` with `WithSingleflight` give each caller of
  a shared build its own decoded copy, as a cache hit does. They handed all of them
  the same pointer, map or slice, so one caller's change reached the others.
- `cache/memory`: `MultiSet` and `MultiSetWithTTL` store batches larger than
  ristretto's write buffer completely. About a fifth of a 100,000-entry batch was
  dropped without an error.
- `storage/fileserver`: `RegisterFileDownloader` also answers HEAD. It
  used to register GET only, and httpx does not answer HEAD for a GET route, so
  a client that asks HEAD for the size before downloading (iOS's installer, for
  one) got 405. HEAD returns the headers GET would, Content-Length included,
  without reading the object.
- `reverseproxy`: the cached copy of a response body is taken on the proxy's
  own read path. A helper goroutine reading the upstream body raced with
  `httputil.ReverseProxy` over `Response.Trailer`. The cache queue is bounded
  in bytes (512 KiB) rather than in chunks, so a response that arrives in small
  reads is no longer dropped from the cache.
- `docs`: with several targets the Swagger UIs no longer take over each
  other's assets and redirects, and the upstream's CORS headers no longer add a
  second `Access-Control-Allow-Origin` to the wrapper's.
- `boot.Run` returns within the shutdown timeout, and runs the before-stop hooks
  while the other tasks still serve, when a task fails. It used to wait up to 30
  seconds, or for good if another task did not stop.
- `task.Group`: a Group nested in another receives the enclosing Stop's
  deadline deterministically; it used to lose it to a race in about a quarter of
  runs.
- `boot.Run`: a repeated signal still terminates a hung shutdown when the
  shutdown was started by context cancellation or by the task exiting.
- `mq` (now in `x`): `StopTopic` called twice waits for the running handlers the second
  time too; `redis` `Subscribe` honours cancellation while waiting for the
  subscription confirmation; the memory `DeleteQueue` releases every blocked
  `Publish` and `Consume`.
- `cache`: a `WithSingleflight` write-back survives the starter's deadline;
  `WithDynamicTTL` accepts a nil value of an interface type; `GetEx` returns
  the zero value with a builder error on both paths; `redis` `Close` is
  idempotent.
- `log`: `MultiBackend` finds the slog bridge of a later child behind one
  without; zapx logs time and duration attrs in their typed form as presets and
  pointers; `logbuffer` captures a value whose `MarshalText` fails as text.
- `infra/redis`: `NewClient` no longer echoes part of a password containing
  `/`, `?` or `#` in its error; `meilisearch` decodes hits with
  `encoding/json` (pointer and `UnmarshalJSON` document types work);
  `idgenerator` records the generator's clock-before-epoch panic as an error.
- `storage`: `qiniu` uploads only the unread remainder of a seekable reader
  that was already read from; `local` reports an over-long name as missing, lets a key replace an empty
  directory left behind by deleted objects, and rejects keys whose file name
  starts with its `.sphere-tmp-` temporary prefix; `s3` and `kvcache` treat a
  nil context as `context.Background()` in every method, like the other
  drivers. The overwrite risk of deterministic upload names is documented on
  `UploadAuthorizer`.
- `scripts/check-api-compat.sh` fails on an allowlist entry apidiff no longer
  reports; `compat/api-incompatibilities.txt` is reset after the v0.0.8
  release, and the v0.0.8 breaking changes that were missing from this file's
  history are listed under v0.0.8.

## v0.0.8 (2026-11-19)

### Breaking changes

Each is described under its own heading in `compat/behavior-changes.md`.

- `logbuffer`: `Entry.Attrs` captures values when they are logged. Scalars,
  time values and errors (as text) are kept; every other value becomes the
  `json.RawMessage` of its JSON encoding, or text when it cannot be encoded.
  The entry JSON is unchanged, but code that type-asserted maps, slices or
  structs in `Entry.Attrs` must decode the raw JSON instead. The buffer used to
  hold the caller's live values, so mutating a logged map could crash the
  process while the log tail serialized it.
- `urlhandler.NewHandler` requires an absolute http or https base with a host;
  qiniu with an empty or relative `PublicBase` and a fileserver with a relative
  `GetBase` fail at construction instead of producing URLs that map back to the
  wrong key.
- `s3.GenerateUploadAuth` signs a Content-Type derived from the file extension
  into the presigned PUT and returns it in `UploadAuthorization.Headers`
  (active content and unknown extensions get `application/octet-stream`).
  Clients must send those headers, or the upload fails with 403.
- Removed unused exported identifiers: `cache.IsZero`, `log.Field`,
  `cache/redis.ErrorType`, `mq/memory.ErrNoMessage` and
  `captcha.VerificationStorage`.
- `mq/redis.ErrPubSubClosed` is removed. It was a Deprecated alias of
  `mq.ErrPubSubClosed`, which is what the redis driver's `Broadcast` and
  `Subscribe` actually return; match `mq.ErrPubSubClosed` instead.
- `cache.SetObject`, `cache.GetObject` and `cache.GetObjectEx` take plain
  `codec.Encoder` / `codec.Decoder` arguments instead of extra `E` / `D` type
  parameters, matching `NewCodecCache[T]`. Calls that spelled those type
  arguments out must drop them, and a bare `json.Marshal` / `json.Unmarshal`
  must be wrapped in `codec.EncoderFunc` / `codec.DecoderFunc` (or use
  `SetJson` / `GetJson` / `GetJsonEx`).
- Removed Deprecated helpers and aliases: `storage.DefaultKeyBuilder` and
  `storage.KeepFileNameKeyBuilder` (use `BuildUploadFileName` with
  `JoinUploadKey`; the old builders collided on concurrent same-second
  uploads) and `urlhandler.ErrorNotVerifyHost` (use
  `ErrHostVerificationFailed`).
- `baseconv.StdRaw32Encoding` and `baseconv.StdRaw62Encoding` are removed.
  "Raw" meant padded there, the opposite of `encoding/base32`; use
  `StdPadded32Encoding` (with `=` padding) and `Std62Encoding` (unpadded).
- The `test/redistest` package moved to `internal/redistest`; it was a test
  fixture for this module and is no longer importable.

### Added

- `stack.New` / `stack.Apply` (`server/middleware/stack`): assemble the
  standard engine-level middleware stack in one documented order, outermost
  first: telemetry Tracing, Metrics, RequestID, access Log, Recovery. Tracing
  and Metrics are opt-in (`WithTracing`, `WithMetrics`); RequestID and
  Recovery are on by default; the access log needs `WithLogger` and Recovery
  falls back to a stdio logger without one. The package documentation states
  the engine-level versus group-level rule (the stack and CORS on the engine,
  auth, rate limiting and selectors on groups). Existing middleware
  constructors are unchanged; layouts adopt it by calling `stack.Apply`.
- `ops.Handler`, `ops.NewServer`, `ops.HealthzHandler` (`server/ops`): a
  `/healthz` liveness endpoint and opt-in (`ops.WithPprof`) `net/http/pprof`
  on a dedicated `http.ServeMux`, served by `ops.Server`, a `task.Task` with
  its own listener. pprof is off by default and no function mounts it on an
  httpx engine; the package documentation spells out the exposure risk.
  Readiness probing is not provided. No new module requirements.
- `telemetry.NewTracing` and `telemetry.NewMetrics`
  (`server/middleware/telemetry`): OpenTelemetry server span and
  `http.server.request.duration` / `http.server.active_requests` middleware on
  the OpenTelemetry API only (no SDK). Spans and metrics are labelled with the
  matched route (`unmatched` in metrics, no `http.route` on unmatched spans),
  5xx marks the span Error and 4xx does not, an unrecovered panic still ends
  the span and records the duration, and `telemetry.TraceAttrs` supplies
  `trace_id`/`span_id` for logs. `go.opentelemetry.io/otel`, `otel/metric` and
  `otel/trace` become direct requirements of `sphere` at the versions it
  already resolved.
- `log.ContextWithAttrs` and `log.AttrsFromContext`: attach attrs to a
  `context.Context`; loggers built by the `log` package append them to every
  `*Context` entry.
- `requestid.New` (`server/middleware/requestid`): request-ID middleware that
  publishes the ID to the context, the httpx state store and the response
  header, and as a `request_id` log attr. Client-supplied IDs are accepted only
  when at most 64 characters of `[A-Za-z0-9._-]`; `WithAlwaysGenerate` never
  trusts the client.
- `logger.UnmatchedRoute`, the `route` value for requests that matched no route.
- `httpz.HandlePanic`, the recover tail shared by `httpz.WithRecover` and
  `logger.RecoveryLog`; `logger.RecoveryLogErr` and `logger.PanicError`, an
  opt-in form of `RecoveryLog` that returns the recovered panic as an error.
- `log.MultiBackend` and the `WrapBackendWithContextMerge` backend implement
  `log.SlogBackend` by forwarding to the wrapped backend (the first child that
  has one), so wrapping a zap backend no longer loses the slog bridge; zapx's
  slog handler inherits the backend's caller and stack settings.

### Changed

- `logger.Log` access entries gain a `route` attr (the matched pattern, or
  `unmatched`). `logger.Log` and `logger.RecoveryLog` write through
  `InfoContext`/`ErrorContext` with the request context when the logger
  implements `log.ContextLogger`, so ctx attrs such as `request_id` appear;
  loggers without it are called as before. Contract tests:
  `TestLogRouteAttr`, `TestLogUsesContextLogger`.
- `logger.RecoveryLog` no longer writes a 500 when the response is already
  committed, matching `httpz.WithRecover`. `httpz.AbortWithJsonError` calls
  `ctx.Committed()` directly instead of asserting an optional interface.
- `httpz.ParseError` maps `context.DeadlineExceeded` to 504 instead of 500.
  An `httpx.StatusError` in the chain still takes precedence, and
  `context.Canceled` is unchanged. Contract test:
  `TestParseError_DeadlineExceededIs504`.
- `reverseproxy`: the default cache key is the inbound Host followed by the
  request URI. The Host is client-chosen and reaches the upstream as
  `X-Forwarded-Host`, so a URI-only key let one forged-Host request poison the
  entry every client is served. Entries stored under the old key are no longer
  found; their bodies stay in storage until removed. A later `WithTargetURL`
  now wins over an earlier one for the default director.
- `cache/memory`: `NewMemoryCache`, `NewByteCache` and `NewMemoryCacheWithCost`
  size ristretto's admission counters for about 100k entries (1e6 counters)
  instead of 1e7, so an empty cache costs about 4 MB of heap instead of 48 MB.
  This also applies to the default cache of the `file` service. Use
  `NewMemoryCacheWithRistretto` for caches far larger than that.
- `ratelimiter`: without `WithCache`, `NewRateLimiter` and
  `NewRateLimiterByClientIP` keep their limiters in an `mcache` map trimmed
  lazily on writes, at most once a minute, instead of a ristretto cache. No
  background goroutine is started, and a burst of new keys no longer loses
  limiters to probabilistic admission.
- `log`: an attr passed at the call site wins over a `ContextWithAttrs` attr
  with the same key, and each key appears once per entry; with
  `WrapBackendWithContextMerge` the context value used to win, and without it
  both were written.
- `boot.Run`: when a before-start hook fails, the after-stop hooks still run
  (so `WithLoggerBackend` syncs and builder-owned clients close), and a
  builder returning a nil `*Application` without an error is a build failure
  instead of a panic.
- `httpz.WithSSE`: a request whose context ends before the first frame is
  rendered by the error parser, so a deadline answers 504 instead of a fixed
  500. A client disconnecting mid-stream is no longer logged at Error level,
  and heartbeat comments are sent only on idle streams.
- `httpz.Fs` returns an error when `emPath` does not name a directory in the
  embedded filesystem, instead of an empty FS that answers 404 for everything.
- `telemetry.NewMetrics` records no `error.type` for a request failed by its
  own client's cancellation, matching `NewTracing`.
- `scheduler/asynq`: once a drain that outlived every `Stop` deadline
  finishes, the scheduler is closed, as with cron: `Register` and `Enqueue`
  return `ErrClosed`, and so does a later `Close`.
- `task.Group.Start` rejects a typed-nil member or one whose `Identifier`
  panics before starting anything, instead of panicking out of `Start` and
  leaving the group unable to stop.
- `cache.WithSingleflight`: a caller whose context ends while waiting for the
  shared build returns `ctx.Err()`; the build and its cache write still
  complete for the other callers. A builder panic reaches every waiter with the
  builder's own panic value.
- `mq/memory`: `Publish` and `Consume` with an already-done context return
  `ctx.Err()` without enqueuing or taking a message, as the redis driver does.
- `s3`, `kvcache`: `CopyFile`/`MoveFile` from a missing source onto an existing
  destination fail with `storageerr.ErrNotFound`, like local and qiniu, instead
  of `ErrDestExists`. `s3` `CopyFile` of a key onto itself no longer sends a
  `CopyObject` that S3 rejects: it succeeds with overwrite and fails with
  `ErrDestExists` without.
- `jwtauth.NewRBACClaims` sets `iat` instead of `nbf`, so a fresh token is
  not rejected by a server whose clock runs behind the issuer's.
- `httpz`: a custom error parser's non-empty message is written as is; an
  `httpx.MessageError` in the chain only fills in an empty message.
- `log`: levels outside Debug–Error clamp to the nearest level in every
  backend.
- `boot.Run` stops handling signals after the first shutdown signal, so a
  second Ctrl-C terminates a shutdown that hangs.
- `s3` and `qiniu` `ListFiles` skip keys that are not in `NormalizeKey` form
  (such as console folder markers), which no other method could address.
- `reverseproxy`: a cache miss cleans up the orphaned body object in the
  background, at most once a minute per key and with bounded concurrency,
  instead of a synchronous storage delete on every miss.
- `mq/memory` `PubSub` reports dropped messages in one warning per topic at
  most every 10s, with the number dropped, instead of one line per message.

### Fixed

- `log`: with caller reporting on, zapx and the stdio backend report the
  user's call site through any number of `MultiBackend` and context-merge
  wrappers, instead of a line inside the log package.
- `qiniu` `UploadFile` streams long unseekable bodies through the resumable
  uploader instead of reading the whole body into memory.
- `s3` `UploadFile` sends a body that fits in one part as a single
  `PutObject` instead of always making three multipart requests and a full
  part-size buffer; `CopyFile`/`MoveFile` copy sources over 5 GiB with a
  multipart copy instead of failing.
- `mcache` reads share a read lock and take the write lock only to delete an
  expired entry.
- `httpz.WithJson`/`WithText` no longer append the success envelope to a
  response the handler already committed itself (a redirect or a file).
- `cors` appends `Origin` to `Vary` instead of replacing headers an outer
  middleware set there, such as compression's `Accept-Encoding`.
- `cache.CodecCache.GetDel` returns the zero value and an error wrapping
  `ErrDecode` for an undecodable entry, like `Get`.
- `badgerdb`: `MultiSet`, `MultiSetWithTTL` and `MultiDel` split a batch that
  exceeds badger's transaction size across several transactions instead of
  failing with `ErrTxnTooBig`.
- `numconv.Base62ToInt64`/`Base32ToInt64` reject oversized input before
  decoding it; a long string from a URL cost CPU quadratic in its length.
  `baseconv` encodes and decodes non-power-of-two bases without allocating on
  every digit.
- `log`: StdioBackend prints errors wrapped dozens of times with `%w` instead
  of the unformattable placeholder, walks shared subtrees once, and bounds the
  work for a `LogValuer` group that refers to itself more than once.
  Backend preset attrs are rendered once, not on every entry.
- `search/meilisearch`: concurrent `Index` calls on one `Searcher` no longer
  race, and `Index`/`Delete` poll task status at the client's default interval
  instead of waiting at least a second.
- `scheduler/cron`: `WithLogger(nil)` keeps the default logger instead of
  crashing the process on the first overlapping run.
- `local`, `s3`: `ListFiles` with a huge `limit` no longer panics or
  preallocates for it, and `s3` requests only one key past the page.
- `docs`: the relaxed CORS wrapper advertises `PATCH` instead of the
  nonexistent `UPDATE`, and echoes non-empty `Access-Control-Request-Headers`
  with `Vary: Access-Control-Request-Headers`.
- `log`, `log/logbuffer`, `log/zapx`: `logbuffer` stores non-finite float
  values (`NaN`, `+Inf`, `-Inf`) as strings so entries remain JSON-marshalable;
  `StdioBackend` and `zapx` skip empty-key non-group attrs and empty groups and
  inline empty-key groups (`slog.Group("", ...)`) at the enclosing level.
- `reverseproxy`: `CreateCacheReverseProxy` clones inbound `X-Forwarded-For`
  headers instead of aliasing the request header slice.
- A nil `Option` is ignored by `boot`, `pool`, `auth`, `ratelimiter`,
  `requestid`, `stack`, `telemetry` and `reverseproxy`, as it already was
  elsewhere.
- Logs written by `httpz.AbortWithJsonError`, `MatchOperation` and the
  `WithSSE` stream carry the request context, so `request_id`/`trace_id`
  appear on them.
- `log`: package-level `DebugContext`/`InfoContext`/`WarnContext`/
  `ErrorContext` include attrs attached with `ContextWithAttrs`. `logbuffer`
  stores error attrs, including preset ones, as their message, so entries
  serialize to JSON as text instead of `{}`; a typed nil error is recorded as
  nil and a panicking attr no longer drops the attrs after it.
- `httpz`: `WithRecover` and `WithSSE` panic logs carry the request context, so
  `request_id`/`trace_id` appear on them. A `send` made after a `WithSSE`
  stream function returned no longer crashes the process with "send on closed
  channel"; it blocks until the stream is torn down and returns the
  cancellation cause, also when the send is made while the pump is still
  writing, and a failure before the pump runs (retry frame, initial flush)
  cancels the producer, including on adapters that run the stream callback
  after the handler returned and drop its error (fiber).
- `logger.Log` records the status the client receives when the chain returns an
  error: the recorded status once the response is committed, otherwise the
  status `httpz.ErrorStatus` resolves.
- `ratelimiter` no longer builds and leaks a default in-memory cache, with its
  background goroutines, when `WithCache` is supplied.
- `jwtauth.ParseToken` decodes JSON numbers exactly when the claims type is a
  pointer such as `*RBACClaims[int64]`, so `int64`/`uint64` IDs above 2^53 are
  no longer rounded through `float64`.
- `docs` proxy keeps percent-encoded path segments such as `%2F` when
  forwarding, and `doc.json` keeps integers beyond 2^53 verbatim.
- `reverseproxy`: `WithSaveTimeout` is an idle timeout that restarts whenever
  body bytes reach the cache, so slow downloads are cached instead of aborted
  at a fixed deadline; a stalled upstream or backend is still abandoned after
  the timeout. The timeout also closes the cache body queue, so a save parked
  in a driver that ignores its context (local storage) is released.
- `jwtauth.ParseToken` rejects a payload with bytes after the JSON object for
  pointer claims too, as it already did for value claims.
- `scheduler/asynq`: `Stop` returns the error of a panicking teardown step
  (the remaining steps still run) instead of reporting a clean drain, and stops
  the server's processor before waiting for cron to shut down.
- `qiniu`: SDK calls (region query, uploads, management and download requests)
  use https instead of the SDK's plaintext http default; users whose hosts
  were reachable only over http must set an explicit `http://` UC host. The
  upload-token TTL doc says it is truncated to whole seconds.
- `local`: `ListFiles` works when `RootDir` is a symlink, and keys whose parent
  path component is a regular file are reported as missing (`IsFileExists`
  false, `ErrNotFound`, idempotent `DeleteFile`) instead of failing with a raw
  "not a directory" error.
- `s3`: `ListFiles` returns the caller's context error when the context ends
  before the listing is exhausted, instead of a truncated page with an empty
  cursor that reads as end of list.
- `cache/memory`: `NewMemoryCacheWithCost(nil)` costs every item as 1 like
  `NewMemoryCache`, and `NewByteCache` costs empty values as 1, so zero-cost
  entries count against `MaxCost` and are evicted.
- `scheduler/asynq`: `Stop` no longer holds the scheduler lock while cron and
  the asynq server drain, so it returns `ctx.Err()` at the caller's deadline
  when Redis stalls and concurrent `Register`, `Unregister` and dispatch are
  not blocked during the drain.

## v0.0.7 (2026-10-08)

The release that removes process-global side effects from package init and
stops the storage layer from carrying HTTP semantics.

This release is **breaking**. Three of the four breaking changes compile
cleanly and only show up at runtime (the storage one only for custom error
parsers); each entry says what to write instead. The full
behaviour notes are under "The v0.0.7 breaking release" in
`compat/behavior-changes.md`.

### Breaking changes

**Importing `core/boot` no longer sets the timezone** (silent)

The package init used to run `InitTimezone(DefaultTimezone)`, forcing
`time.Local` and `TZ` to `Asia/Shanghai` in every binary that linked boot. It
no longer does; without an explicit call the process runs in the host's zone
(UTC in most container images), which shifts log timestamps, date formatting,
and cron/asynq schedules with an empty `Timezone`. `InitTimezone` and
`DefaultTimezone` are still exported. Call it first thing in `main`:

```go
if err := boot.InitTimezone(boot.DefaultTimezone); err != nil {
	// tzdata-less image: embed time/tzdata or accept the host zone.
}
```

**`idgenerator` no longer reads `WORKER_ID` in package init** (silent)

The global generator behind `idgenerator.NextId` is built once, on first use.
New: `idgenerator.Init(workerID uint16) error`, `idgenerator.InitFromEnv()
error` and `idgenerator.ErrAlreadyInitialized`. Without an explicit call the
first `NextId` reads `WORKER_ID` with the same rules as before (unset means 1,
valid `[0, 63]`); a malformed value now panics there — typically inside an ent
`DefaultFunc` on a request path — instead of aborting the process at startup.
`NextId` keeps its `func() int64` shape and IDs are unchanged for the same
worker ID. To keep failing at boot:

```go
if err := idgenerator.InitFromEnv(); err != nil {
	log.Fatalf("idgenerator: %v", err)
}
```

Initializing again (including after a lazy `NextId` or a failed attempt)
returns `ErrAlreadyInitialized`. The package no longer configures yitter's own
`idgen` global.

**`boot.WithLoggerInit` is removed**

It was the Deprecated zap-specific shortcut and the only reason `core/boot`
compiled in zap and lumberjack. Write instead:

```go
boot.WithLoggerBackend(zapx.NewBackend(conf, log.WithAttrs(map[string]any{"version": version})))
```

**Storage sentinels no longer carry an HTTP status; custom error parsers must
fall back to `httpz.ParseError`** (silent for custom parsers)

`storageerr.ErrNotFound`, `ErrDestExists` and `ErrFileNameInvalid` are plain
`errors.New` sentinels and no longer implement `httpx.StatusError`;
`storageerr` no longer imports `httpx`. The mapping (404 / 400 / 400, via
`errors.Is`) moved to the new `httpz.ParseError`, which is now the default
parser, so default rendering is unchanged. A parser registered with
`httpz.SetDefaultErrorParser` that falls back to `httpx.ParseError` now renders
these errors as **500**. Change the fallback:

```go
httpz.SetDefaultErrorParser(func(err error) (int32, int32, string) {
	// ... application-specific mappings ...
	return httpz.ParseError(err) // was: httpx.ParseError(err)
})
```

**`jwtauth.ParseToken` rejects tokens without `exp`** (silent)

A token whose claims carry no `exp` used to validate forever; it now fails
with `jwt.ErrTokenRequiredClaimMissing`. Tokens built with `NewRBACClaims`
always carry `exp` and are unaffected. Set `ExpiresAt` on custom claims.

**`fileserver` namespaces upload tokens; `WithCreateFileKey` only generates
the token**

Upload tokens are stored under the `sphere-upload-token:` prefix in the
injected cache, so the public PUT route can no longer read or delete other
entries of a shared cache by naming their key in the URL. Tokens issued before
the upgrade stop working. `WithCreateFileKey` now takes
`func(ctx context.Context) (string, error)` and returns just the token; the
FileServer stores it with the resolved TTL.

### Fixes

Storage driver fixes since v0.0.6, each described in
`compat/behavior-changes.md` under "Security and correctness fixes":

- `qiniu` server-side uploads overwrite existing keys, as the other drivers do,
  instead of failing with 614.
- `qiniu` reports a truncated download as an error wrapping
  `io.ErrUnexpectedEOF` instead of a short body and a clean `io.EOF`.
- `qiniu` `MoveFile` onto itself is a no-op (or `ErrNotFound` for a missing
  key) instead of `ErrDestExists`.
- `s3` downloads fetch body and metadata in one GET. The returned `Reader` no
  longer implements `io.Seeker`; callers that type-asserted it must buffer.
- `s3` `UploadFile` buffers 16 MiB per upload instead of ~537 MiB. The new
  `Config.PartSize` (default 16 MiB, minimum 5 MiB) sets the buffer and caps
  objects uploaded through `UploadFile` at `PartSize * 10000` (~156 GiB by
  default); `UploadLocalFile` is unaffected.

Other fixes:

- `task.Manager` no longer deadlocks when a running task calls `StartTask`
  while `Wait` or `StopAll` is in progress; `Wait` also waits for tasks
  started that way.
- `urlhandler` (and the s3, qiniu and fileserver URLs built on it) escapes each
  key segment, so keys containing `%`, `?`, `#` or spaces produce URLs that map
  back to the same key instead of a different one or `""`.
- `httpz.WithRecover` (and so `WithJson` and the other wrappers) and
  `httpz.AbortWithJsonError` no longer append a JSON error document to a
  response the handler already committed; the error or panic is logged at
  Warn level and nothing more is written. This needs a context exposing
  `Committed() bool`, which `httpx.Context` gains after v0.0.5; under httpx
  v0.0.5 the error is still written.
- The read-through loaders `cache.GetEx`, `GetObjectEx` and `GetJsonEx` treat
  an undecodable cached entry (for example one written under an older schema)
  as a miss: the builder runs and overwrites it, instead of every read failing
  until the entry expires. New `cache.ErrDecode`: `GetObject`, `GetJson` and
  `CodecCache.Get` return decode failures wrapping it (the codec error is
  still reachable with `errors.As`), together with the zero value instead of
  a partially decoded one. With a nil builder the loaders return the decode
  error, since nothing can rebuild the entry.
- `memory` caches set ristretto's `IgnoreInternalCost`, so `UpdateMaxCost(n)`
  holds n items (`NewMemoryCache`) or n value bytes (`NewByteCache`) instead of
  far fewer once ristretto's per-item overhead was added to each cost.
- `nscache.NSCache.DelAll` deletes in batches of at most 1000 keys, so a large
  namespace over badger no longer fails with `ErrTxnTooBig`.
- `scheduler/cron`: when the last waiting `Stop` times out, the handler
  context is cancelled, so a job watching `ctx.Done()` can abort before the
  process exits instead of running on until it is killed.
- `jwtauth.ParseToken` errors are 401 `httpx.StatusError`s wrapping the
  golang-jwt error (`errors.Is(err, jwt.ErrTokenExpired)` still matches), so a
  handler returning them unchanged, such as a refresh endpoint given an
  expired token, renders 401 instead of 500.
- New `fileserver.WithMaxUploadSize(n)` bounds the `RegisterFileUploader` PUT
  body: a declared `Content-Length` over n answers 413 before the token is
  spent, and a body streaming past n is cut off with 413. Uploads stay
  unbounded by default.
- `httpz.WithFormFileReader`/`WithFormFileBytes` answer an oversize file with
  **413 instead of 400** (behaviour change for clients matching on the status),
  and reject a declared `Content-Length` above `WithFormMaxSize` plus 1 MiB
  before the multipart body is parsed. Chunked bodies are still parsed in full
  by the adapter before the size check.

### Earlier changes that shipped without a changelog

These landed in v0.0.4 and were never announced outside `compat/`. They are
listed here because each changes what an upgrading caller sees:

- **`secure.CryptPassword` returns `(string, error)`.** The old single-value
  form fell back to plaintext on failure; every call site must handle the
  error. (`compat/api-incompatibilities-from-v0.0.3.txt`)
- **Injected cache instances are not closed by `Close()`.**
  `redis.NewByteCache(client)`, `badgerdb.NewDatabaseWithBadger(db)` and
  `memory.NewMemoryCacheWithRistretto(cache, …)` no longer close what they were
  given, and the `CodecCache`/`NSCache` wrappers never close anything. Whoever
  constructed the backend closes it; the failure mode is a silent leak.
  (`compat/behavior-changes.md`, "`Close()` no longer closes what it did not
  create")
- **The HTTP error envelope changed.** `ErrorResponse.Error` is filled only
  with `httpz.SetDebugMode(true)`; `Message` is the status text unless the
  error carries an `httpx.MessageError`; `Code` is 0 for unclassified errors
  rather than repeating the status; a recovered panic answers with the fixed
  message "internal server error" instead of the panic value; and
  `AbortWithJsonError(ctx, nil)` writes a 500 instead of panicking.
  (`compat/behavior-changes.md`, "Responses no longer leak raw error text" and
  "`ErrorResponse.Code` is 0 for unclassified errors")
- **A task's `Start` error wrapping `context.Canceled` counts as a failure**
  while the run context is still live: `task.Group` stops the whole group and
  `boot.Run` returns it, and `task.Manager` reports it instead of discarding
  it. Only cancellation caused by the group's own teardown is ignored.
  (`compat/behavior-changes.md`, "`boot.Run` no longer swallows
  `context.Canceled` from `Start`" and "`task.Manager` no longer discards
  wrapped cancellation errors")
