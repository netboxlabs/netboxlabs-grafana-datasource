# Contributing

Thanks for your interest in improving the NetBox data source for Grafana.

## Reporting bugs and requesting features

Use the [issue templates](https://github.com/netboxlabs/netboxlabs-grafana-datasource/issues/new/choose).
See the README's [Support & contributing](./README.md#support--contributing) section for
where to get help. For anything beyond a small fix, open an issue first so the approach can
be agreed before you invest time in a pull request.

## Development

The datasource never imports a NetBox client directly. It depends only on the small
[`provider.Provider`](./pkg/provider/provider.go) interface. Today the only
implementation is the **NetBox REST API**. A second backend, a high-volume enrichment
projection of NetBox for NetBox Cloud/Enterprise, is planned, and slots in behind the
same interface as a drop-in rather than a rewrite.

```bash
# Frontend
npm install
npm run dev            # watch build
npm run test:ci        # jest
npm run typecheck
npm run lint

# Backend (Go)
mage -v build:backend  # or: GOOS=… GOARCH=… go build -o dist/gpx_netbox_<os>_<arch> ./pkg
go test ./...

# Run a dev Grafana with the plugin
NETBOX_URL=https://netbox.example.com NETBOX_API_TOKEN=… docker compose up
```

The Go toolchain floor follows the Grafana plugin SDK (currently Go 1.27 / SDK 0.303). If
your local Go is older, build the backend in a container:

```bash
docker run --rm -v "$PWD":/src -w /src -e GOOS=linux -e GOARCH=amd64 -e CGO_ENABLED=0 \
  golang:1.27 go build -o dist/gpx_netbox_linux_amd64 ./pkg
```

`CGO_ENABLED=0` matters here: without it you get a binary dynamically linked against
glibc, and Grafana's own image is musl-based (Alpine), so the plugin backend then fails
`fork/exec` with a misleading "no such file or directory" (the missing piece is the ELF
interpreter, not the binary itself).

## Testing

- **Go** (`go test ./...`): provider discovery/flattening/query/changes against a mock
  NetBox, frame typing & data links, QueryData, resource routes, health.
- **Frontend** (`npm run test:ci`): variable mapping, template interpolation, query gating.
- **E2E** (`npm run e2e`): `@grafana/plugin-e2e` (Playwright) config & query editor smoke.
- **NetBox versions** ([`demo/compat-check.sh`](./demo/compat-check.sh)): boots each NetBox
  4.x minor in turn and checks health, a devices query, annotations and IP enrichment
  through Grafana. Pass one version (`./demo/compat-check.sh v4.6.4-5.0.1`) to check
  just that one.

## Demo

A one-command stack that exercises the README's
[enrichment recipes](./README.md#enrichment-recipes) and
[prefix & IP utilization](./README.md#prefix--ip-utilization) end to end.

**Prerequisites:** Docker Desktop (or an equivalent Docker daemon) running, and Node.js/npm
on `PATH`. `mage`/Go are optional; if `mage` isn't installed, the script builds the backend
in a `golang` container of the version `go.mod` names instead.

- **Full mode** (self-contained): `./demo/run.sh` installs npm dependencies and builds the
  plugin if needed, then brings up a real, seeded NetBox (a multi-site fabric), Prometheus,
  Loki, synthetic telemetry, and Grafana at `http://localhost:3001`
  (anonymous admin) with the demo dashboard and the correlations pre-provisioned. First
  run additionally builds the frontend and both backend binaries (a few minutes, mostly Go
  module/image downloads); after that, NetBox seeding is the only wait, about 2-3 min.

  Once it is up: NetBox is at `http://localhost:8000` (sign in
  `admin` / `admin`), and Grafana is at `http://localhost:3001`
  (anonymous admin, no login). The demo's pre-provisioned API token is
  `0123456789abcdef0123456789abcdef01234567`.

- **Fast / bring-your-own-NetBox mode**: point the stack at your own NetBox instead of the
  bundled one (same script, so the plugin gets built too):
  ```bash
  NETBOX_URL=https://your-netbox NETBOX_TOKEN=... ./demo/run.sh
  ```
  (Equivalent, if the plugin is already built: the same env vars with
  `docker compose -f demo/docker-compose.yaml up`.)
- **Just want the dashboard?** Import
  [demo/netbox-demo-dashboard.json](./demo/netbox-demo-dashboard.json) into any Grafana
  (**Dashboards → Import**). It prompts for your NetBox, Prometheus and Loki datasources.

**Branching.** The bundled demo ships a seeded `demo-branch` that adds a branch-only device,
`AMS1-leaf-99`. To see [branching](./README.md#branches-netbox-branching) in action, pick
the dashboard's **Branch** variable (or set a query's Branch field to the branch's name or
schema id) and switch it to `demo-branch`: `AMS1-leaf-99` appears only while that branch is
selected, and disappears again once you switch back to main.

**Teardown.** Tear the demo stack down with `./demo/run.sh down` (works for both full and
bring-your-own modes, and needs no env vars or setup):

- `./demo/run.sh down` — stop and remove the containers but **keep** the seeded NetBox
  data, so the next `./demo/run.sh` starts fast (no re-seed).
- `./demo/run.sh down -v` — also remove the seeded-data volume for a clean slate (the next
  run re-seeds, ~2-3 min).
- `./demo/run.sh down -v --rmi local` — additionally drop the built NetBox image (~1 GB) to
  reclaim disk. Any extra flags are passed straight through to `docker compose down`.

## Pull requests

- Keep PRs small and focused on one change.
- Use a [Conventional Commits](https://www.conventionalcommits.org/) style title, e.g.
  `fix(query): handle paginated brief responses`. PR titles become the commit history.
- Make sure the checks pass locally before pushing:

  ```bash
  npm run typecheck && npm run lint && npm run test:ci   # frontend
  go test ./...                                          # backend
  ```

- Add or update tests for behavior you change. E2E tests (`npm run e2e`) run in CI.
- Update the README/docs when you change user-facing behavior.
- Add a line under **Unreleased** in `CHANGELOG.md` when the built plugin (`dist/`)
  changes: a bold one-line headline and at most one more sentence on why it matters.
  Leave out changes that don't reach `dist/`, such as dependency bumps confined to build
  and test tooling; say so in the PR description instead.
- Keep links in `README.md` absolute. The plugin catalog renders the packaged README on
  grafana.com, where relative paths do not resolve, and the validator treats a relative
  link as an error.

## Releasing

For maintainers, before tagging a release:

1. **Update the Grafana plugin SDK for Go** (`github.com/grafana/grafana-plugin-sdk-go`) to
   its latest release, then run `go mod tidy`. The catalog's validator warns when the SDK is
   more than two months old. If the new SDK raises the Go version in `go.mod`, also update
   `go-version` in `.github/workflows/release.yml` (it does not read `go.mod`), and check
   that the pinned golangci-lint (`ci.yml`) and gosec (`security.yml`) support that Go. A
   gosec too old for it can't load the packages and fails.
2. **Check the lockfile the way the catalog does.** The validator ignores
   `osv-scanner.toml`. A high or critical advisory blocks the submission unless the package
   comes in through `@grafana/data`, `e2e`, `runtime`, `toolkit` or `ui`, even when the
   Security workflow passes.

## License

By contributing, you agree that your contributions are licensed under the
[Apache-2.0 license](./LICENSE) that covers the project.
