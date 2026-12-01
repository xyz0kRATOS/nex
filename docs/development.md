# Development

## Tools

| Tool | Version | Install |
|---|---|---|
| Go | 1.26 | https://go.dev/dl/ |
| Docker + Compose v2 | recent | Docker Desktop or Docker Engine |
| Task | v3.54.0 | `go install github.com/go-task/task/v3/cmd/task@v3.54.0` |
| golangci-lint | v2.15.0 | `go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0` |
| Node.js | 22.13+ | for the dashboard (`web/`) |

## Common tasks

```sh
task build      # ./bin/nex-server, ./bin/nex-agent, ./bin/nexctl
task test       # all tests
task cover      # tests with a coverage summary
task lint       # golangci-lint
task fmt        # gofumpt + goimports
task check      # lint + test + compose config validation (what CI runs)
task up         # build images and start the stack, waiting for healthchecks
task down
```

Run a binary locally without Docker (it creates its data dir, so point it
somewhere writable):

```sh
NEX_SERVER_DATA_DIR=./data/server go run ./cmd/nex-server
NEX_AGENT_DATA_DIR=./data/agent   go run ./cmd/nex-agent
```

## Dashboard (web/)

React 19 + TypeScript + Vite. Dependencies are deliberately few: TanStack
Query (data fetching, caching, refresh), TanStack Router (URL state),
uPlot (fast, small charts). Styling is plain CSS with theme variables.

```sh
task web          # npm ci && npm run build -> internal/webui/dist (embedded by go build)
task web:dev      # Vite dev server on :5173 with hot reload, API proxied to localhost:8080
task web:check    # typecheck, ESLint + Prettier, Vitest
```

`go build` works without Node: the binary then serves a "dashboard not built"
page. `task build` and the Docker image build the dashboard first. `web/go.mod`
only exists to keep Go tooling out of `web/node_modules`.

## Conventions

- **Commits:** [Conventional Commits](https://www.conventionalcommits.org/)
  (`feat(config): ...`, `fix(agent): ...`, `docs: ...`).
- **Errors:** wrap with context (`fmt.Errorf("open spool: %w", err)`); no panics
  outside `main`.
- **Logging:** `log/slog`, structured key/value pairs, no secrets.
- **Dependencies:** prefer the standard library. Every new third-party module
  needs a one-line justification in the commit message.
- **Tests:** table-driven where it helps; core packages (storage, query parser,
  fingerprinting, detection, scoring) aim for at least 70% coverage.

## CI

`.github/workflows/ci.yml` runs on pushes to `main` and on pull requests:

- golangci-lint
- the dashboard: typecheck, ESLint, Prettier, Vitest, production build
- tests on Linux (with the race detector) and Windows
- cross-compiling for linux/amd64, linux/arm64 and windows/amd64
- multi-arch image builds
- a compose smoke test that waits for both healthchecks and probes the endpoints

Pushing a `vX.Y.Z` tag runs `release.yml`: GoReleaser publishes binaries
and checksums, and images go to `ghcr.io/xyz0kratos/nex-server` and `nex-agent`.
