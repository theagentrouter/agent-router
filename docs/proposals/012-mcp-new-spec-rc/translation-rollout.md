# Roll out MCP protocol translation

Start with a separate path and a read-only tool. Keep the existing endpoint available until both client versions can use the new path on every proxy replica. Upgrade the CRDs, controller and proxies before applying translation fields.

## Choose a route

The direction runs from client to backend. A dual-era endpoint can accept both client protocols while each backend still serves a single era. Leave translation fields unset for native traffic.

| Client | Selected backends | Explicit route   | `Auto` behavior                                                |
| ------ | ----------------- | ---------------- | -------------------------------------------------------------- |
| Legacy | Legacy            | Native           | Native legacy session                                          |
| Legacy | Modern            | `LegacyToModern` | Discover modern capabilities and issue a downstream session    |
| Modern | Legacy            | `ModernToLegacy` | Initialize approved legacy sessions and keep their IDs private |
| Modern | Modern            | Native           | Native modern request                                          |

Modern means `2026-07-28`. The supported legacy versions for translation are `2025-06-18` and `2025-11-25`. For a known backend version, use the [explicit route examples](session-profiles.md#select-translation-on-an-mcproute) and pin every backend. An explicit translation route also serves clients that match the backend era through the native path.

Use [Auto discovery](session-profiles.md#detect-the-backend-protocol) when the backend protocol can change. Omit version pins. All backends selected for a request must resolve to one era. A failed discovery can prevent even a direct tool call. If a legacy service denies discovery with HTTP 401 or 403, pin its version with `ModernToLegacy`.

## Prepare a canary

This example enables both optional features on an OAuth-protected Auto route. Replace the Gateway, Service, issuer, audience and public resource URL with deployment values. The Service and Gateway are in the `team` namespace. The issuer must publish metadata for signing key discovery.

```yaml
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: tools-canary
  namespace: team
spec:
  parentRefs:
    - name: gateway
  path: /tools-canary
  protocolTranslation: Auto
  translationCallbacks: true
  translationSubscriptions: true
  securityPolicy:
    oauth:
      issuer: https://auth.example.com
      audiences:
        - https://gateway.example.com/tools-canary
      protectedResourceMetadata:
        resource: https://gateway.example.com/tools-canary
  backendRefs:
    - name: tools
      port: 8443
      path: /mcp
```

For single-round calls, omit both switches. Enable [callbacks](session-profiles.md#enable-interactive-calls) and [subscriptions](session-profiles.md#enable-subscriptions) independently. Keep route OAuth for either feature. Use verified tokens with `iss`, `tid`, `sub` and a valid `exp`. Keep the claims and forwarded headers stable. Route all requests for a pending interaction or a subscription to its owning replica.

Read the stored route back before approving it. Check the generation, backend references, translation mode and both switches. To serve modern clients against legacy backends, [enroll the Gateway](session-profiles.md#enroll-a-gateway) and [approve every backend](session-profiles.md#prepare-a-revision) at that generation. Renew approvals after a generation change. Wait for both the proxy filter configuration and Envoy's listener and clusters to converge.

## Check each replica before shifting traffic

Run the checks on each replica with a backend of each era, using separate paths or separate runs. Each backend exercises one translation direction and one native path. A legacy client on Auto uses the ordinary backend listener for discovery and initialization. Verify that listener can reach the Service even when the approved mutual TLS path works.

Use test backends with known capabilities. Inspect the JSON-RPC body even for HTTP 200. Compare the backend's call count with its completed effects.

| Check                                                            | Expected outcome                                                                                                                                                                                                           |
| ---------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Omit the token on the protected path                             | The gateway returns HTTP 401.                                                                                                                                                                                              |
| Connect a legacy client and a modern client separately           | The legacy client negotiates a supported version with `initialize`. The modern client uses `server/discover`. Check each client's advertised capabilities before using them.                                               |
| List tools and call a read-only tool once with the returned name | Both clients see the expected result. The backend records one execution per call. Check every expected backend because an aggregate list can be partial.                                                                   |
| Request input during a translated tool call                      | A legacy client receives the question over the original POST's SSE stream. A modern client receives `input_required` and answers with a fresh ID, `requestState` and `inputResponses`. The operation finishes once.        |
| Subscribe to an advertised resource and change it                | A legacy client opens a GET before subscribing on the same session. A modern client checks the acknowledged filter on `subscriptions/listen`. Each receives the gateway URI. Close the stream and verify upstream cleanup. |

In an isolated deployment, withdraw a required approval while a modern client has a pending callback and a subscription against legacy backends. Wait for the filter and Envoy updates. Verify that the upstream streams close and a new tool call never reaches the legacy tool.

- `ModernToLegacy` returns HTTP 503 for a missing binding.
- `Auto` uses the ordinary listener for discovery after withdrawal. Expect HTTP 503 if discovery identifies a legacy backend. Inconclusive or denied discovery returns HTTP 502. Check the installed bindings and backend call counts before concluding that withdrawal succeeded.

Restore fresh approvals, verify that the old answer is rejected, then start a new interaction and resubscribe.

The [end-to-end suite](../../../tests/e2e-mcp-translation/README.md) exercises explicit and Auto routes, two proxy replicas, approval changes and reconnects. Its single-node setup does not establish cross-node failover or distributed quota enforcement.

## Stop or roll back

If a check fails, keep traffic on the previous path. Use the [troubleshooting table](translation-limits.md#troubleshooting) to distinguish discovery, approval and stream failures. Check the backend before retrying an operation with an uncertain outcome. The gateway does not replay a failed business request across protocols.

Drain active interactions and streams. Before changing an approved route, [withdraw its revisions](session-profiles.md#rotate-or-withdraw) in one update, keeping the entries for other routes. Wait for the proxy filter and Envoy to remove the affected bindings and clusters. Editing the route first can leave a stale revision that invalidates approvals for the whole Gateway.

Remove both optional switches, the translation mode and backend pins together. Keep the deployment pin while other routes use it. When retiring the whole Gateway profile, wait for [full withdrawal](session-profiles.md#rotate-or-withdraw) before removing the pin. Check native traffic on each replica before reverting binaries. After reconnecting, refresh lists and resources to cover any gap in notifications.
