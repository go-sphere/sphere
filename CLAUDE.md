# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

The behavioral rules are adapted from
[andrej-karpathy-skills](https://github.com/forrestchang/andrej-karpathy-skills).

**Tradeoff:** These guidelines bias toward caution over speed. For trivial tasks, use judgment.

## 1. Think Before Coding

**Don't assume. Don't hide confusion. Surface tradeoffs.**

Before implementing:
- State your assumptions explicitly. If uncertain, ask.
- If multiple interpretations exist, present them - don't pick silently.
- If a simpler approach exists, say so. Push back when warranted.
- If something is unclear, stop. Name what's confusing. Ask.

## 2. Simplicity First

**Minimum code that solves the problem. Nothing speculative.**

- No features beyond what was asked.
- No abstractions for single-use code.
- No "flexibility" or "configurability" that wasn't requested.
- No error handling for impossible scenarios.
- If you write 200 lines and it could be 50, rewrite it.

Ask yourself: "Would a senior engineer say this is overcomplicated?" If yes, simplify.

## 3. Go Coding Rules

**Defend where the risk is real, validate at the boundary, abstract only when it pays.**

- **No over-defense.** Handle risk from the current requirements, the input contract, and the
  real call paths. Do not add fallbacks, retries, locks, or concurrency for imagined scenarios.
  Before adding an extra defense, state its trigger condition, risk evidence, and complexity
  cost, and get the user's approval. Necessary error handling, resource release, and
  concurrency safety are always kept.
- **Validate at the boundary, trust the contract inside.** Validate external input once, where
  it enters trusted business logic. Inside, pass guarantees through explicit types and function
  contracts. Do not re-check, layer by layer, a condition that is already guaranteed and has not
  changed. Validate business constraints a type cannot express explicitly. Re-validate when
  state changes or data crosses a new trust boundary.
- **No premature abstraction.** Implement simple, single-use logic where it is used. Extract a
  function or introduce an abstraction only when it clearly improves readability, removes real
  duplication, or isolates a real dependency. Do not add helpers, interfaces, generics, or
  layers for imagined reuse or extension.
- **Explicit errors, simple flow.** Report ordinary failure through `error`. Check every error
  and return early to keep nesting shallow. Never swallow an error. Never use `panic`/`recover`
  in place of ordinary error handling. Never drop a necessary `if err != nil`. Keep logic that
  one function expresses clearly in one function; split by responsibility only when it is complex.

To audit existing code against these rules, use the `go-simplify` skill.

## 4. Surgical Changes

**Touch only what you must. Clean up only your own mess.**

When editing existing code:
- Don't "improve" adjacent code, comments, or formatting.
- Don't refactor things that aren't broken.
- Match existing style, even if you'd do it differently.
- If you notice unrelated dead code, mention it - don't delete it.

When your changes create orphans:
- Remove imports/variables/functions that YOUR changes made unused.
- Don't remove pre-existing dead code unless asked.

The test: Every changed line should trace directly to the user's request.

## 5. Goal-Driven Execution

**Define success criteria. Loop until verified.**

Transform tasks into verifiable goals:
- "Add validation" → "Write tests for invalid inputs, then make them pass"
- "Fix the bug" → "Write a test that reproduces it, then make it pass"
- "Refactor X" → "Ensure tests pass before and after"

For multi-step tasks, state a brief plan:
```
1. [Step] → verify: [check]
2. [Step] → verify: [check]
3. [Step] → verify: [check]
```

Strong success criteria let you loop independently. Weak criteria ("make it work") require constant clarification.

## Repository Overview

This is the `github.com/go-sphere/sphere` Go module — a library-only collection of building blocks for a Protobuf-first Go service framework. There is no `main` package here; the module is consumed by service projects generated from `sphere-layout`, `sphere-simple-layout`, etc. Code generators (`protoc-gen-sphere*`) and the project scaffolder (`sphere-cli`) live in separate repos under the `go-sphere` org.

## Commands

- `go test ./...` — full test suite.
- `go test ./<pkg>/...` — scope tests to one package (e.g. `go test ./cache/...`). Use this while iterating.
- `go test -run TestName ./<pkg>` — run a single test.
- `make deps-update` — update direct dependencies and tidy the module. Rewrites `go.mod`; run only when asked.
- `make tidy-check` — non-mutating `go mod tidy -diff`; `make build` — `go build ./...`.
- `make fmt` — format Go code and imports.
- `make lint` — run non-mutating format, vet, golangci-lint, and nilaway checks.
- `make test` — run the full test suite.
- `make check` — the standard green gate: verify dependencies, lint, and test.
- `make verify` — run `make check` plus race-enabled tests.
- `make api-compat` — check public Go API compatibility against the tagged baseline via `apidiff`.
- `make cover` — coverage via `-coverpkg`, so drivers exercised only by the `<pkg>/test` contract suites are credited (plain `go test -cover` shows them at 0%). Writes `coverage.out`; informational, not a CI gate.
- `TAG=v0.0.1 make add-tags` / `make del-tags` — release tag management (signed tags pushed to origin). Never run without explicit approval.

CI (`.github/workflows/build.yml`) runs tidy-check, build, lint, test, `go test -race ./...` and `make api-compat`, so `make verify && make api-compat` reproduces it locally.

`nilaway` is part of the lint gate; new code must keep nil-handling explicit or it will fail there.

The Makefile exports `GOWORK=off`, so `make` targets build against the versions pinned in `go.mod`. A local, gitignored `go.work` may point at sibling checkouts (`../httpx`, `../httpx/stdx`); bare `go test` / `go build` then use those, which can hide or cause differences from CI. Prefix with `GOWORK=off` when results must match CI.

## Architecture

### Lifecycle model (`core/task` + `core/boot`)

Everything that runs is modeled as a `task.Task` with `Identifier()`, `Start(ctx)`, `Stop(ctx)`. Composition is done with `task.Group`: `Start` starts the stages in order and returns when a member fails or all are done, and `Stop` is the only teardown (per stage in reverse: `Stop`, cancel `Start`'s ctx, wait for `Start`). `boot.Application` is a `Task` wrapping a `Group`; `boot.Run(conf, builder, options...)` (or `boot.RunContext` with a parent context whose cancellation acts like a signal) wires signal handling, before/after hooks, and a bounded shutdown timeout around it. When adding a new long-running component (HTTP server, MQ consumer, background worker), implement `task.Task` rather than inventing a parallel lifecycle, and check it with `core/task/tasktest.AssertLifecycleContract`.

`core/safe` provides panic-safe goroutine launchers and deferred cleanup helpers that the task layer relies on; reach for them instead of bare `go func()` in library code.

### Server layer (`server/`)

- `server/httpz` is a thin convention layer on top of `github.com/go-sphere/httpx` (a framework-agnostic HTTP abstraction whose default engine is `httpx/stdx` over net/http, with Gin/Fiber/Echo/Hertz adapters). It defines the standard `DataResponse[T]` / `ErrorResponse` envelopes and the `WithJson` / `WithText` / `WithRecover` handler wrappers. Handlers return `(T, error)`; errors flow through `defaultErrorParser` (overridable via `SetDefaultErrorParser`, or per engine or group with `WithErrorPolicy`) and become JSON error responses. New endpoints should be exposed via these wrappers rather than calling `ctx.JSON` directly so the response envelope stays consistent.
- `server/auth/authorizer` is generic over the user-ID type (`UID` constraint: integer or string). `Data[I]` is stored on `context.Context` via a private `authKey`. Use `authorizer.ContextUtils[I]{}` helpers (`GetCurrentID`, `CheckAuthID`, `GetCurrentSubject`, …) instead of reading the context value directly.
- `server/auth/jwtauth` and `server/auth/acl` plug into that contract; `server/middleware/{auth,cors,deadline,logger,online,ratelimiter,requestid,selector,telemetry}` are httpx middlewares built on the same primitives. `server/middleware/stack` fixes the engine-level order (Tracing, Metrics, RequestID, Log, Recovery); `server/ops` serves healthz and opt-in pprof on a separate listener, never the business engine.
- `server/service/{docs,file}` are reusable mountable services (Swagger docs, file uploader).

### Pluggable infra interfaces

Each backend-bound package exposes a small generic interface and one or more drivers. When adding a new driver, satisfy the interface — don't widen it.

- `cache` — `Cache[S]` (= `Core[S] + Bulk[S] + TTL[S] + Evictor + io.Closer`), `ExpirableCache[S]`, and aliases `ByteCache` / `ExpirableByteCache`. Drivers: `memory`, `mcache`, `redis`, `badgerdb`, `nscache` (namespaced), `nocache`. `codec_cache.go` and `loader.go` layer serialization and read-through loading on top.
- `mq` — `Queue[T]`, `PubSub[T]`, combined `MessageQueue[T]`. Drivers: `memory`, `redis`.
- `storage` — `Storage` (upload/download/delete/move/copy) and `CDNStorage` (+ `URLHandler` + `UploadAuthorizer` for direct-to-storage uploads). Drivers: `local`, `s3`, `qiniu`, `kvcache` (stores blobs in a `cache.ByteCache`). `fileserver` exposes HTTP upload/download routes and `CDNStorage`; `urlhandler` and `storageerr` are shared helpers.
- `infra` — client constructors for `infra/redis` and `infra/sqlite`.
- `log` — `Logger` interface (`BaseLogger + ContextLogger + FormatLogger`) over a `Backend`. Package-level functions (`log.Info`, `log.Errorf`, …) use an `atomic.Pointer[coreLogger]` global initialized to a `StdioBackend`; call `log.InitWithBackends(...)` early in `main` to swap it. `log/zapx` is the zap-backed implementation; structured attrs are constructed with `log.String`, `log.Any`, `log.Err`, etc.

### Test layout

Tests are co-located with source as `_test.go` files. Cross-driver contract tests live under `<pkg>/test/` (`cache/test`, `mq/test`, `storage/test`, each with a `factory_test.go` listing the drivers) and exercise every driver against the same interface; when adding a new driver, register it with these contract tests instead of writing parallel ad-hoc cases. Shared fixtures like an embedded Redis live in `internal/redistest`. Prefer table-driven tests with `t.Run` (existing suites in `cache/test` and `utils` are the pattern to follow).

## Compatibility and change records

The public API is a contract with downstream layouts; preserve backward compatibility of exported identifiers unless a break has been explicitly approved.

- `make api-compat` (`scripts/check-api-compat.sh`) diffs the API against the latest `v*` tag with `apidiff`. Every reported incompatibility must be listed in `compat/api-incompatibilities.txt`, and every entry there must still be reported — stale entries fail the check. The list is reset in the first commit after each release tag.
- Runtime behaviour changes with an unchanged signature go in `compat/behavior-changes.md` under `## Unreleased`, each with a `Contract test:` line naming the test that pins it (or `none`).
- User-visible changes go in the `## Unreleased` section of `CHANGELOG.md`.
- `internal/compatconsumer` is a compile-only consumer of the primary public contracts; update it when such a contract changes on purpose.

## Conventions

- Single Go module at the repo root; do not introduce nested modules or `go.work`.
- Constructors are `New<Type>`; context is always the first parameter on context-aware funcs.
- Imports are managed by `goimports` via `make fmt` — do not hand-order them.
- Commits use Conventional Commits with the package as scope: `<type>(<scope>): <imperative summary>` (e.g. `fix(storage): …`, `feat(cache): …`); from v0.1.0, `!` plus a `BREAKING CHANGE:` footer for approved breaks. PRs should include the `go test ./...` evidence and call out which top-level packages were touched.
- `code_review/` and `.agents/` (both gitignored) hold past review notes and agent scratch, not a description of the current code.
- `core/boot` has no package init side effects: the process timezone is the host's unless `main` calls `boot.InitTimezone` (templates call `boot.InitTimezone(boot.DefaultTimezone)`, i.e. `Asia/Shanghai`, first thing in `main`).

---

**These guidelines are working if:** fewer unnecessary changes in diffs, fewer rewrites due to overcomplication, and clarifying questions come before implementation rather than after mistakes.
