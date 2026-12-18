# Substrate

Opinionated, versioned framework for [Hollis Labs](https://github.com/hollis-labs) Go apps. An app is a
manifest (`substrate.yaml`) plus its own engine; updating the framework is one version bump.

"Batteries included" means capability and plumbing only. Substrate never owns identity, policy, data or
listeners, and every module is optional: the manifest picks a variant and profiles, the builder generates
a wiring file that imports only what was selected, and `go build` does the rest.

**v0.2.0** · [Release notes and manual upgrades](CHANGELOG.md#020---2026-12-18) · [Module status](docs/status.md)

For an existing Go app, review the [compatibility policy](docs/compat-policy.md) and
run `substrate upgrade -dir . -to v0.2.0 -dry-run` from the app directory with the
Substrate CLI installed. Before 1.0, minor versions may break APIs or the manifest.
See [automatic connection setup](docs/identity.md#automatic-connection-setup) for
one-time pairing with an expected set of scopes.

## Example

```yaml
# substrate.yaml
app: hello-app-host
variant: app-host          # what the binary is
profiles: [minimal]        # module bundles; agentic adds the capability report
config:
  logging: { level: info, format: text }
```

```sh
go run ./cmd/substrate validate -f examples/hello-app-host/substrate.yaml
go run ./cmd/substrate build    -f examples/hello-app-host/substrate.yaml
./examples/hello-app-host/hello-app-host   # serves /healthz
```

## Concepts

| Term | Meaning |
|---|---|
| Module | One optional capability: `modules/<name>`, registered in `catalog/catalog.go`. |
| Profile | A composable module bundle (`minimal`, `agentic`; more planned). `policy`, `database` and `pluginhost` are opt-in under `modules.add`. |
| Variant | What the binary is: `service`, `app-host`, `headless`, `cli`, `microservice`. |
| BOM | `bom/bom.yaml`, the one place version pins live; `substrate pins sync` writes `go.mod` and the CI workflows from it. |

Modules wrap and pin [`libs`](https://github.com/hollis-labs/libs); they do not copy it.

[`kinds`](kinds/README.md) supplies shared operational schemas, types and
validation for project descriptors, tool definitions and typed edges. It is a
pure package; services own the records, storage and review policy.

Agent paths and per-agent state: [`docs/agents.md`](docs/agents.md). The shared
`agents.dir` key defaults to `agents/` beside the host app’s config file.

## Development

```sh
go vet ./... && go test ./...
go run ./cmd/substrate pins check
python3 scripts/scan-public --ref HEAD
```

Moving an existing app onto Substrate: [`docs/adopting-substrate.md`](docs/adopting-substrate.md). See [`docs/writing-a-module.md`](docs/writing-a-module.md), [`docs/compat-policy.md`](docs/compat-policy.md), [`CONTRIBUTING.md`](CONTRIBUTING.md), [`AGENTS.md`](AGENTS.md), [`SECURITY.md`](SECURITY.md) and
[`CHANGELOG.md`](CHANGELOG.md). Licensed under the [MIT License](LICENSE).


## Project scaffolding

[Folio](folio/README.md) lives in the independent `folio/` Go module. It owns
the generator and generic presets; Surface owns its own preset pack. Folio
checks run separately from the root framework and keep generated-app conformance.


[connect-matrix](conformance/connect-matrix/README.md) is an independent auth
conformance probe. It checks admission, audience isolation and revocation using
local mocks in CI; it is not part of framework runtime boot.
