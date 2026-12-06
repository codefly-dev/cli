# Codefly local dashboard

A small single-page web UI, bundled inside the CLI, for inspecting what Codefly
is running locally: services, live and historical logs, the dependency graph,
injected configuration and network mappings, plus flow controls (stop/destroy).

The CLI prints the dashboard URL for the workspace when you run
`codefly server` or `codefly run service <name> --cli-server`.

## How it fits together

- **Backend:** the CLI exposes the `codefly.cli.v1.CLI` service over the
  [Connect](https://connectrpc.com) protocol (`pkg/web/go-grpc/connect.go`).
- **Client:** this app talks Connect directly over `fetch`
  (`src/api/connect.ts`) — a small, dependency-free client for the CLI's narrow,
  stable API. Typed method wrappers and message types live in `src/api/cli.ts`,
  mirroring the proto3 JSON shape of the messages in
  `core/proto/codefly/{cli,observability,base}/v1`.
- **Embedding:** the production build is written to `pkg/web/go-grpc/out/`,
  which the Go package embeds with `//go:embed out/*` and serves at `/`.

Because the client speaks Connect over plain `fetch`, there is no proto codegen
step. If the `codefly.cli.v1.CLI` contract changes, update the types in
`src/api/cli.ts` accordingly.

## Develop

Start `codefly server` in the workspace. In a second terminal, set
`CODEFLY_CLI_SERVER` to the dashboard URL it printed, then run:

```bash
cd web/dashboard
npm ci
npm run dev
```

Vite proxies `/codefly.cli.v1.CLI/*` to that workspace dashboard.

## Build (regenerate the embedded artifact)

```bash
make dashboard         # from the repo root: npm ci && npm run build
```

This writes the static build into `pkg/web/go-grpc/out/`, replacing its
contents. **`pkg/web/go-grpc/out/` is a committed, generated artifact** — after
changing the dashboard source, run `make dashboard` and commit the regenerated
`out/` alongside your source changes so `go:embed` keeps serving the current UI.
