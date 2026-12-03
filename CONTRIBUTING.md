# Contributing

Thanks for your interest in improving the NetBox data source for Grafana.

## Reporting bugs and requesting features

Use the [issue templates](https://github.com/netboxlabs/netboxlabs-grafana-datasource/issues/new/choose).
See the README's [Support & contributing](./README.md#support--contributing) section for
where to get help. For anything beyond a small fix, open an issue first so the approach can
be agreed before you invest time in a pull request.

## Development setup

The **Development** section of the [README](./README.md#development) explains how the
plugin is put together and covers the frontend (npm), backend (Go/mage), and the
docker-compose dev Grafana.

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
