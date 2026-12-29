# Sphere

**Sphere** is a thin integration layer for building Protobuf-first Go services. It is designed as a "frameworkless framework": the stable parts are contracts, adapters, generators, and project conventions; the runtime remains ordinary Go code composed from mature third-party libraries.

Sphere is not meant to replace Go's standard toolchain, Makefiles, Buf, Docker, Ent, [Silk](https://github.com/wireinject/silk) (a lightweight alternative to Wire), or other focused tools. Instead, it gives them a consistent place to meet.

## Design Principles

- **Thin core**: keep Sphere small and avoid owning behavior that existing Go libraries already solve well.
- **Replaceable defaults**: templates choose practical defaults, but the defaults are not the framework boundary.
- **Contract-first codegen**: Protobuf files describe service contracts; generators create repeatable plumbing while business code stays handwritten.
- **Makefile as the workflow entrypoint**: generated projects use `make init`, `make gen/*`, `make run`, `make lint`, and `make build` for day-to-day work.
- **No platform lock-in**: deployment, CI, database, frontend client generation, and observability are integrated through templates and recipes, not hidden behind a monolithic CLI.

## What Sphere Provides

### Protoc Code Generation Plugins

- [**`protoc-gen-sphere`**](https://github.com/go-sphere/protoc-gen-sphere) - Generate HTTP handlers, route registration, and Swagger annotations from proto services.
- [**`protoc-gen-route`**](https://github.com/go-sphere/protoc-gen-route) - Generate routing contracts for custom transports and protocol-specific dispatch.
- [**`protoc-gen-sphere-errors`**](https://github.com/go-sphere/protoc-gen-sphere-errors) - Generate typed Go errors from proto enums.
- [**`protoc-gen-sphere-binding`**](https://github.com/go-sphere/protoc-gen-sphere-binding) - Apply request binding tags to generated Go structs.

### Runtime Glue

- [**`httpx`**](https://github.com/go-sphere/httpx) - A small HTTP adapter contract with a net/http engine (`stdx`, the default) and Gin, Fiber, Echo, and Hertz adapters.
- **`server/httpz`** - Response envelopes and handler wrappers on top of `httpx`.
- **`server/auth`** - JWTs, role tables, and sign-in with GitHub or any OpenID Connect provider.
- **`server/middleware`** - Common middleware such as auth, CORS, request deadlines, logger, online tracking, rate limiting, request ID, telemetry (tracing and metrics), and middleware selectors, plus `server/middleware/stack` (standard middleware order) and `server/ops` (healthz and opt-in pprof on a separate listener).
- **`cache`**, **`storage`** - Interfaces and default adapters for common service infrastructure.
- **`log`** and **`log/logbuffer`** - Backend-agnostic logging plus a cursor-addressable in-memory tail for realtime delivery.
- [**`confstore`**](https://github.com/go-sphere/confstore), **`infra`** - Configuration loading and practical wrappers for infrastructure clients (`redis`, `sqlite`).
- **`core`**, **`utils`** - Lifecycle tasks and boot helpers (`core/boot`, `core/task`, `core/safe`), and encoding/security/ID utilities.
- [**`x`**](https://github.com/go-sphere/x) - Larger modules whose API may still change: job scheduling, message queues, search, captcha, and a caching reverse proxy.

### Project Bootstrap and Templates

- [**`sphere-cli`**](https://github.com/go-sphere/sphere-cli) - A small bootstrap tool for creating projects, listing templates, and doing simple generation helpers.
- [**`sphere-layout`**](https://github.com/go-sphere/sphere-layout) - Default template using Ent, net/http (`stdx`), [Silk](https://github.com/wireinject/silk) (lightweight Wire alternative), Buf, Swagger, and TypeScript client generation.
- [**`sphere-simple-layout`**](https://github.com/go-sphere/sphere-simple-layout) - Smaller template for lightweight services.
- [**`sphere-orm-layout`**](https://github.com/go-sphere/sphere-orm-layout) - Template using [protent](https://github.com/go-sphere/protent) instead of Ent: tables are proto messages.
- [**`sphere-telegram-layout`**](https://github.com/go-sphere/sphere-telegram-layout) - Template with a Telegram Bot transport example using Ent and net/http (`stdx`).

## What Sphere Does Not Try To Own

- Build orchestration: use the template Makefile and normal Go commands.
- Deployment orchestration: use Docker, Compose, Kubernetes, Helm, CI/CD, or your existing platform directly.
- Database modeling: Ent and protent templates are provided, but Sphere requires neither.
- Full-stack platform behavior: the CLI is intentionally not a replacement for Make, Buf, Docker, or Kubernetes tooling.
- Runtime lock-in: HTTP routers, persistence, queues, storage, and observability should remain replaceable.

## Stable Contracts

Sphere works best when projects keep these boundaries clear:

- `proto/**`: source-of-truth API contracts and codegen metadata.
- `api/**`, `swagger/**`, generated Ent packages: generated artifacts that can be cleaned and regenerated.
- `internal/service/**`: service method implementations that satisfy generated interfaces.
- `internal/biz/**`: domain logic independent from transport and generated code.
- `Makefile`: the project workflow contract.
- `buf.yaml` and `buf.gen.yaml`: Protobuf dependency and generator contract.

## Documentation

For complete documentation, visit [go-sphere.github.io](https://go-sphere.github.io).

- [Quick Start](https://go-sphere.github.io/docs/getting-started)
- [Development Workflow](https://go-sphere.github.io/docs/getting-started/workflow)
- [API Definitions](https://go-sphere.github.io/docs/guides/api-definitions)
- [HTTP Runtime](https://go-sphere.github.io/docs/guides/http-runtime)
- [Error Handling](https://go-sphere.github.io/docs/guides/error-handling)
- [Logging](https://go-sphere.github.io/docs/guides/logging)
- [Cache, Storage, Boot](https://go-sphere.github.io/docs/guides/infrastructure)
- [Upgrading](https://go-sphere.github.io/docs/guides/upgrading)

## License

**sphere** is released under the MIT license. [See LICENSE](LICENSE) for details.
