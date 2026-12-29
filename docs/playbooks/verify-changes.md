# Playbook: verify a change

Run the checks for every component you touched, then report the **actual** results. A check
you couldn't run is reported as "not run (reason)", never as passing. Everything below runs on
macOS (Apple Silicon) and Linux.

| Paths changed | Run (from repo root) |
|---|---|
| `controlplane/**` | `make lint-cp test-cp build-all` (`make test-cp-pg` too if `store/` or `migrations/` changed; the SQLite store's tests always run). If the gateway (`access/`), the hub (`cluster/agents/`), the agent transport or relay, the API's hot paths, or a store changed, `make load-test` too, and compare its numbers with `controlplane/README.md#load`; for a store, `make load-test-pg` as well (needs Docker; otherwise say CI's run covers it) |
| `images/catalog.yaml` | `make test-cp` (the tests load the real catalog), and with Docker, `sh images/containers/pullable.sh` (CI's `catalog` workflow runs it otherwise) |
| `images/containers/**`, `.github/workflows/images.yml` | `uvx --from shellcheck-py shellcheck images/containers/*.sh`, `uvx --from actionlint-py actionlint .github/workflows/images.yml`, and on Linux with Docker, `sh images/containers/build.sh <image> <cpu or cuda>` for each changed image. CI's `images` workflow builds and checks all variants |
| `ml/**` | `make lint-ml test-ml` |
| `sdk/python/**`, or an API response (`controlplane/internal/api`) | `make lint-sdk test-sdk` (needs Go: the tests build `einsora` and drive `einsora dev`) |
| `web/**` | `make lint-web test-web` and `cd web && npm run build` |
| `deploy/**` | `make deploy-check` |
| `infra/**` | `cd infra/ansible && uvx --with ansible==15.0.0 ansible-lint --offline`, plus `shellcheck infra/scripts/*.sh` |
| `packaging/**`, `.goreleaser.yaml`, `.github/workflows/release.yml` | `make test-packaging`, `uvx --from shellcheck-py shellcheck packaging/*.sh packaging/homebrew/*.sh`, and `make release-check` if GoReleaser is installed (CI's `packaging` job runs it otherwise: say which). CI's `macos` job builds and installs the Homebrew formula; don't run `packaging/homebrew/install_test.sh` locally, since it changes the machine's Homebrew |
| Any `*.yaml` | `make lint-yaml` |
| Docs only | Check that links resolve and that code references (paths, function names) still exist |

Also check these when they apply:

- **API shape changed:** `web/src/api/types.ts` matches `controlplane/internal/api/json.go`.
- **New cluster kind:** `kube.allowed` and the controller ClusterRole were both updated (`TestBuildersOnlyEmitAllowedKinds` passes).
- **Lifecycle changed:** the diagram in `docs/architecture/control-plane.md` matches `domain/state.go`.
- **Region or fallback logic changed:** there's a test that one region never sees another's workloads, and a test that fallbacks are recorded (`placed_class`) and accounted as what ran (rules 9 and 10).
- **OS-specific code added:** it's behind build tags in a driver package, and `make build-all` still passes (rule 11).
- **Nothing costs money:** no pricing, payment, or paid-tier logic appears (rule 12).
- **Workload behavior changed:** each new decision shows up in the timeline with a specific reason from a fixed vocabulary (never raw runtime text), any new user input is in the export, and secrets in it are redacted and listed (rule 14). Check with `einsora events <id>` and `einsora export <id>` against `make dev`.
- **Isolation-sensitive paths changed** (see `CONTRIBUTING.md`): run the `tenancy-reviewer`.

## Missing tools

`make doctor` lists what's missing on this machine.

| Tool | Install |
|---|---|
| Go 1.27+ | https://go.dev/dl or `brew install go` |
| uv | `curl -LsSf https://astral.sh/uv/install.sh \| sh` or `brew install uv` |
| Node 22+ | https://nodejs.org or `brew install node` |
| golangci-lint | `brew install golangci-lint` |
| helm, kubeconform | `brew install helm kubeconform` |
