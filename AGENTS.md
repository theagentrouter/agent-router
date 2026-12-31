# Agent Router — Guide for AI Coding Agents

Instructions for AI coding agents (and humans) working in this repository.
Read this before changing anything. `CONTRIBUTING.md` is the authoritative
source for contribution policy; this file distills it and adds the
repo-specific rules that are easy for an agent to violate.

## What This Project Is

**Agent Router** (formerly *Envoy AI Gateway*) is an open-source control plane
for AI and agent traffic, powered by Envoy. It gives one OpenAI-compatible API
across hosted LLM providers, self-hosted inference, and MCP servers, with
centralized credentials, routing, quotas, failover, and usage attribution.
It is an Agentic AI Foundation project (Apache-2.0).

- Go module: `github.com/envoyproxy/ai-gateway` (module path is frozen, see below).
- Go toolchain: pinned by the `go` directive in `go.mod`.
- Runtime pieces: a **control plane** (Kubernetes controllers that translate CRDs
  into Envoy Gateway config), an **ext-proc data plane** (translates OpenAI-style
  API calls to each provider), and a standalone **`aigw` CLI** (`aigw run` serves
a local OpenAI-compatible router on `http://localhost:1975/v1`).
- Two-tier gateway pattern: Tier One = entry point (auth, top-level routing,
  rate limiting); Tier Two = ingress to self-hosted model serving (EPP support).

## Renaming Rules — Frozen Identifiers (Do Not "Fix" These)

The product name *Agent Router* is a prose-only rename. These identifiers are
deliberately kept from the Envoy AI Gateway era and must never be renamed,
"updated", or "modernized" by an agent:

- API group and annotations: `aigateway.envoyproxy.io/*`.
- All CRD kinds: `AIGatewayRoute`, `AIServiceBackend`, `BackendSecurityPolicy`,
  `MCPRoute`, `GatewayConfig`, `QuotaPolicy`.
- The CLI binary and command name: `aigw` (including its literal `--help` output
  when quoted in docs/tests).
- Kubernetes namespace: `envoy-ai-gateway-system` (and Helm value
  `envoyGateway.namespace`, default `envoy-gateway-system` where relevant).
- Go module path `github.com/envoyproxy/ai-gateway`, image paths
  `docker.io/envoyproxy/ai-gateway-*`, chart names
  `ai-gateway-helm` / `ai-gateway-crds-helm`.
- License headers still read `Copyright Envoy AI Gateway Authors`.

If a task touches the docs site specifically, also follow
[`site/AGENTS.md`](site/AGENTS.md), which governs Docusaurus structure, brand
rules, and `npm run check:brand`.

## Repository Layout

```
agent-router/
├── api/                        # CRD Go types — source of truth for the API
│   ├── v1alpha1/               #   original API version + generated typed client
│   │   └── client/             #   generated clientset/listers/informers (codegen)
│   └── v1beta1/                #   current API version (same kinds, newer shape)
├── cmd/                        # Main packages (unit-test exempt; covered by integration)
│   ├── controller/             #   control-plane binary
│   ├── extproc/                #   external processor (data plane) binary
│   └── aigw/                   #   local standalone router CLI
├── internal/                   # All real logic lives here
│   ├── controller/             #   K8s reconcilers (Gateway, AIGatewayRoute, backends, …)
│   ├── extproc/                #   ext-proc server: request/response processing pipeline
│   ├── translator/             #   OpenAI <-> per-provider API translation
│   ├── backendauth/            #   provider authentication (API keys, AWS, Azure, GCP …)
│   ├── autoconfig/             #   provider auto-detection used by `aigw run`
│   ├── extensionserver/        #   Envoy Gateway extension server (xDS customization)
│   ├── inferencepool/          #   Gateway API Inference Extension (EPP) integration
│   ├── mcpproxy/               #   MCP server proxying/aggregation
│   ├── ratelimit/              #   token-based rate limiting
│   ├── filterapi/              #   config contract shared between control plane and extproc
│   ├── json/                   #   JSON marshal/unmarshal (sonic-based) — REQUIRED, see below
│   ├── testing/                #   shared test helpers (import alias: internaltesting)
│   └── ...                     #   apischema, redaction, tracing, metrics, version, xdg, …
├── manifests/charts/
│   ├── ai-gateway-helm/        # controller + extproc deployment chart (RBAC lives here)
│   └── ai-gateway-crds-helm/   # CRD manifests — GENERATED from ./api, do not hand-edit
├── tests/                      # Integration & e2e suites (see Testing section)
│   ├── controller/             #   envtest-based controller integration tests
│   ├── crdcel/                 #   CEL validation tests for CRDs
│   ├── data-plane/             #   extproc against real Envoy (VCR cassettes in tests/internal/testopenai)
│   ├── data-plane-mcp/         #   MCP data-plane tests
│   ├── e2e*/                   #   kind-cluster end-to-end suites (e2e, e2e-aigw, e2e-namespaced, …)
│   └── internal/               #   test-only libraries: dataplaneenv, e2elib, testopenai, testmcp, …
├── site/                       # Docusaurus docs site (has its own site/AGENTS.md)
├── docs/proposals/             # Numbered design proposals (001-…, one dir each)
├── examples/                   # Runnable example manifests per feature (basic, mcp, cache, …)
├── release-notes/              # Per-version release notes (vX.Y.Z.md)
├── tools/                      # Separate Go module pinning all build/lint tools ($(GO_TOOL))
├── out/                        # Build/test artifacts (gitignored; `make clean` resets it)
├── .github/workflows/          # CI: build_and_test, precommit_check, pr_style_check, release, codeql
├── Makefile                    # The ONLY way to run anything (see below)
├── CONTRIBUTING.md             # Contribution policy (DCO, AI policy, review flow)
├── .golangci.yml               # Linter config — CI-enforced, read it before "fixing" style
└── .licenserc.yaml             # license-eye header config (applies `make format`)
```

## Everything Goes Through `make`

Prerequisites: latest Go toolchain, `make`, `docker`. Nothing else is run by
hand; all tools are auto-installed via the `tools/` module (`$(GO_TOOL)`).

```
make help          # list all targets — start here, always
make precommit     # everything CI checks: tidy spellcheck apigen codegen apidoc format lint editorconfig helm-test
make test          # unit tests (go test on the main module)
make clean         # if anything above misbehaves, clean and retry
```

Make `make precommit` pass **before opening or pushing to a PR** — or keep the
PR in draft. Optional pre-commit hook: `cp pre-commit.sh .git/hooks/pre-commit`.

## Coding Rules

The linter config (`.golangci.yml`) is CI-enforced. Key rules an agent will trip
over — do not "clean up" these decisions:

- **Formatting**: `gofumpt` + `gci` via `make format` (`golangci-lint fmt`).
  Never format by hand; import order is `std` → third-party →
  `github.com/envoyproxy/ai-gateway`.
- **JSON**: `encoding/json` and `github.com/bytedance/sonic` are **banned by
  depguard**. Always use `github.com/envoyproxy/ai-gateway/internal/json`
  (drop-in equivalents).
- **Other banned deps**: `gogo/protobuf`, `gopkg.in/yaml.v2`,
  `gopkg.in/yaml.v3` (use `sigs.k8s.io/yaml`), `k8s.io/utils/pointer`
  (use `k8s.io/utils/ptr`).
- **Import aliases are mandatory** (the `ImportAs` linter, `no-unaliased: true`): e.g.
  `gwapiv1`, `gwapiv1a2`, `gwapiv1b1`, `egv1a1`, `aigv1a1`, `metav1`,
  `apierrors`, `internaltesting`, `clusterv3`, `routev3`, and
  `k8s.io/api/<group>/<version>` → `<group><version>` (e.g. `corev1`).
- **Linters enabled**: `bodyclose`, `copyloopvar`, `depguard`, `errorlint`,
  `gocritic` (incl. performance tag), `gosec`, `ImportAs`, `misspell`,
  `revive`, `staticcheck`, `testifylint`, `unconvert`, plus `govet`
  `enable-all` except `fieldalignment`.
- **License header required** on every source file (Apache-2.0, owner
  `Envoy AI Gateway Authors`). `make format` runs `license-eye header fix` —
  don't paste headers manually into new files, let the target add them.
- **Comments policy** (from the AI-use policy in CONTRIBUTING.md): comments must
  add value to the codebase. Never leave comments that only serve an AI's
  interaction with the code, and never comment obvious code.
- **EditorConfig** (`make editorconfig`): UTF-8, LF, final newline, no trailing
  whitespace.
- **Spellcheck** (`make spellcheck`, misspell): CI runs it; keep
  `.misspellignore` edits intentional.

### Generated Code — Never Hand-Edit

Regenerate with `make precommit` (or the individual targets); committing
generated drift fails CI:

| Generated artifact | Source | Regenerate via |
|---|---|---|
| `api/*/zz_generated.deepcopy.go` | CRD Go types | `make apigen` |
| CRD YAMLs in `manifests/charts/ai-gateway-crds-helm/templates/` | CRD Go types | `make apigen` |
| `api/v1alpha1/client/` typed clients | CRD Go types | `make codegen` |
| `site/docs/api/api.mdx` API reference | CRD Go types | `make apidoc` |

When changing anything under `api/`, always run the regeneration and include
the output in the same commit.

### Helm Charts

Charts in `manifests/charts/` are validated by `make helm-test`, which greps
`helm template` output of the packaged chart for expected resources
(assertions live in the `Makefile`). Chart changes also run through
`make helm-lint` / `make helm-package` as part of `helm-test`. If a PR touches
RBAC, values, or templates, update/extend the helm-test assertions so the
rendered output is pinned by CI.

## Testing Rules

- **Tests are required for all new main code paths, including bug fixes.**
- Coverage floors (`.testcoverage.yml`, `make test-coverage`): 70% per file,
  81% per package, 86% total. `cmd/` and generated code are excluded.
- Unit tests live next to the code (`internal/**/*_test.go`). Controller tests
  use fake clientsets (`fake2.NewClientset()`) and `k8stesting` reactors for
  API-error paths; add tests for error branches you introduce.
- Integration/e2e suites (run these in addition to `make test` when your change
  touches the area, they need docker and sometimes `kubectl`/`kind`):
  - `make test-controller` — envtest against the control plane
  - `make test-crdcel` — CRD CEL validation rules
  - `make test-data-plane` / `make test-data-plane-mcp` — extproc + real Envoy
  - `make test-e2e`, `make test-e2e-aigw`, `make test-e2e-namespaced`,
    `make test-e2e-inference-extension`, `make test-e2e-upgrade`
- Some data-plane/e2e cases need real provider credentials; they **skip
  themselves** when credentials are absent and print which ones they need.
  Never hardcode credentials; VCR cassettes live in `tests/internal/testopenai`.

## Contribution Rules (PR Lifecycle)

Full policy: [CONTRIBUTING.md](CONTRIBUTING.md). Summary of what is enforced:

1. **DCO signoff on every commit**: `git commit -s` (real name/email, see
   developercertificate.org). Commits without `Signed-off-by` fail CI.
2. **PR title** must follow `<tag>: add foo for bar` (e.g. `fix: scope gateway
   workload RBAC to the Envoy Gateway namespace`) and is checked by the
   `pr_style_check` workflow. The title + description become the squashed
   commit message on merge — write them to be readable as one.
3. **AI transparency is mandatory**: if generative AI helped write the code or
   the PR responses, disclose it in the PR description. You must fully
   understand and own every submitted change and be able to revise it yourself.
4. **During review**: push **incremental commits only** — no squashing, no
   rebasing, no force-pushing. If the branch falls behind `main`, `git merge`
   it in. The only exception: amending a commit to add a missing signoff line.
5. A PR needs a Maintainer's approval to merge (a Reviewer usually reviews
   first). Roles and process: `COMMUNITY_ROLES.md`, `MAINTAINERS.md`.
6. Keep changes small and consistent with the surrounding code's structure,
   naming, and patterns; new features generally need a design proposal under
   `docs/proposals/` first.

## Agent Working Tips

- Search before assuming: the extproc pipeline, translator, and reconcilers
  have established patterns — copy an existing, adjacent implementation.
- Do not delete or rewrite the frozen identifiers listed above even when a
  linter or spellchecker complains about "outdated" naming.
- Do not add TODO/FIXME comments referencing internal tasks; if something must
  be flagged, make the comment explain a durable invariant.
- Build artifacts go to `out/`; never commit files from there, and never commit
  changes that `make precommit` produced *outside* the intended scope without
  reviewing them (codegen jobs touch many files by design — include them only
  when they correspond to your `api/` change).
- When in doubt, `make help` lists every sanctioned command.
