# MCP protocol translation end-to-end test

Run `make test-e2e-mcp-translation` at the repository root. This opt-in test creates a disposable, single-node kind cluster with a private kubeconfig. It needs Linux, Bash, Docker, kind, kubectl, Helm 3, Go, OpenSSL, curl, jq, envsubst and tar. Use a Docker daemon with the same architecture as the build host. Allow several minutes for the deployments, approval checks and rollouts.

The runner pins Helm to the temporary kubeconfig and kind context. It clears inherited `HELM_KUBE*` overrides inside each install and upgrade. To check the harness and fixtures locally without a cluster, run the following commands from the repository root.

```sh
bash tests/e2e-mcp-translation/checks_test.sh
go test -race ./tests/internal/testmcp ./tests/e2e-mcp-translation/fixture
```

The suite builds the controller, external processor and test backend from this checkout. It uses the Envoy Gateway version selected by `make envoy-gateway-version` and Envoy from `.envoy-version`. It creates two Envoy Pods, each with an external processor. Each check targets a specific Pod via a loopback port forward. The exit handler removes the cluster, local build tags and temporary credentials.

## Client matrix

The same Go test runs with the legacy-only MCP Go SDK v1.6.0 using a temporary module file and with the SDK pinned in the repository. It checks the negotiated protocol before testing tools, resource listing, templates and reads, prompt listing and retrieval, and both completion targets.

| Client     | Route     | Backend                 | Expected behavior                       |
| ---------- | --------- | ----------------------- | --------------------------------------- |
| 2025-11-25 | `/native` | 2025-11-25              | Native, no translation fields           |
| 2025-11-25 | `/modern` | 2026-07-28              | LegacyToModern                          |
| 2026-07-28 | `/modern` | 2026-07-28              | Native, same endpoint as legacy callers |
| 2026-07-28 | `/legacy` | Two 2025-11-25 Services | ModernToLegacy with operator approvals  |

The legacy client initializes on one replica and continues on the other. The test also replays the session ID on a different route and checks the rejection. Anonymous translated requests must use separate upstream sessions. Both approved Services point at one test Pod with a single session store and distinct call and cleanup credentials. The fixture associates each session with the Service and call certificate revision. It counts a cleanup only after the corresponding cleanup certificate matches and the SDK accepts the DELETE. The modern fixture checks the protocol version, client metadata, method, name or URI and absence of a legacy session header.

## Auto discovery and recovery

After the explicit matrix and outage checks, the runner updates the three existing routes to `protocolTranslation: Auto` and removes the backend version pins. It adds an `auto-` prefix to each path to distinguish the new routes during propagation. The same client and backend assertions run on both Pods for all four combinations.

A new path alone cannot prove that a Pod loaded Auto. On each Pod a raw modern `tools/list` request to `/auto-native` and `/auto-modern` carries `X-Test-Deny-Discovery: 1`. The fixtures reject only a marked `server/discover`. The gateway must report the discovery failure as HTTP 502 with the original request ID. A stale route that skips the probe fails this check.

The legacy SDK connects to `/auto-native` and `/auto-modern`. The modern SDK connects to `/auto-modern` and `/auto-legacy`. On the last route, both approved Services expose the stateful SDK over mutual TLS. The fixture accepts `server/discover` only with the Auto call credentials. The test withdraws one approval, checks that neither Service receives new authenticated requests, and restores both approvals.

A separate `/switching` route exercises a controlled backend with no session approvals. A Pod port-forward targets its loopback-only control listener. The runner changes the advertised protocol without editing Kubernetes resources, which could otherwise reset discovery caches. It counts discoveries and calls, checks the upstream `echo` name, headers and arguments, and echoes the submitted text. Each round records the initial counts and forwards a fresh `X-Test-Run` value to isolate its discovery cache. The runner executes two rounds against the same Pods. Two independent proxy instances run the same checks under `make test` without a cluster. To run just that test, use the following command.

```sh
go test -race -count=3 -run '^TestAutoTransitions$' ./tests/internal/testmcp
```

Each replica must reject a forbidden, uncorrelated or malformed discovery without a tool call. A legacy response needs approval. After an upgrade, two calls reuse one public discovery. On downgrade, the first call returns error `-32022` without replay. Only the next request may probe again. The test repeats this cycle for an HTTP 200 error envelope and for the SDK's HTTP 400 response with `data.requested` and `data.supported`. Each upgrade must restore service. This fixture simulates protocol changes for a single tool. The SDK matrix separately checks real negotiation and the full single-round operations.

## Rollout and recovery

By default the suite rolls the current image. For a version upgrade, supply a compatible, locally available **tagged** extproc image with a fully qualified registry name. The previous image must support the native MCP route, session encryption and current controller arguments.

```sh
MCP_PREVIOUS_EXTPROC_IMAGE=docker.io/local/mcp:previous make test-e2e-mcp-translation
```

The chart starts with the current controller and CRDs. The script opens a native session, rolls both proxies, verifies that the previous session still works and then creates the translation routes. It checks empty approvals, rotation, partial withdrawal, a stale Service resource version, reapproval and a backend Pod outage. For each replica and Service, the script correlates a unique echo with the certificate used on that request. During withdrawal it verifies rejection on all four paths and checks that the backend sees no new requests after convergence. It polls for convergence because the filter bundle and xDS resources propagate separately.

For a cluster without registry access, set `MCP_KIND_IMAGE` to a local kind node image, `MCP_EG_CHART` to the matching chart archive, and `MCP_EG_IMAGE` and `MCP_ENVOY_IMAGE` to fully qualified local image tags. The Go modules, including the legacy SDK, must be available to the build host.

The fixtures use short-lived test certificates. The assertions cover single-round requests, replica handoff and recovery. They do not measure uninterrupted availability during the rollout, authenticated tenant isolation or distributed backend quotas.
