# Operator approvals for MCP session bindings

Session bindings are disabled by default. They prepare a dedicated loopback listener and non-secret filter bindings for a single Gateway snapshot. The route owner must opt in to protocol translation separately.

Use the [rollout guide](translation-rollout.md) to choose a route and verify each proxy replica before switching traffic.

## Select translation on an MCPRoute

Upgrade the CRDs, proxy and controller on every replica before setting the new fields. An older API client that replaces an entire object can drop fields it does not know. Check the stored route after updating it. Omit `spec.protocolTranslation`, `spec.backendRefs[].protocolVersion`, `spec.translationCallbacks` and `spec.translationSubscriptions` to keep the existing same-era behavior.

For legacy clients using a modern backend, configure the following route. The proxy requires a successful `server/discover` advertising `2026-07-28` and capabilities before creating a translated session. This direction does not require operator session bindings.

```yaml
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: modern-tools
  namespace: team
spec:
  parentRefs:
    - name: gateway
  path: /modern
  protocolTranslation: LegacyToModern
  backendRefs:
    - name: modern
      port: 8080
      protocolVersion: "2026-07-28"
```

For modern clients using legacy backends, set the direction and each backend version before preparing the operator revisions. Use a separate route for modern backends. The legacy versions `2025-06-18` and `2025-11-25` can coexist on a single route. Each upstream handshake requests the configured version and rejects a different reply.

```yaml
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: legacy-tools
  namespace: team
spec:
  parentRefs:
    - name: gateway
  path: /legacy
  protocolTranslation: ModernToLegacy
  backendRefs:
    - name: legacy
      port: 443
      protocolVersion: "2025-11-25"
```

Both directions cover single-round tools, resources, prompts and completion. [Interactive calls](#enable-interactive-calls) and [subscriptions](#enable-subscriptions) each require a separate opt-in. See [translation limits](translation-limits.md) for the supported methods, cancellation behavior and timeouts. Same-era clients retain the native path. With `ModernToLegacy`, the proxy rejects modern requests with HTTP 503 when the filter snapshot lacks any required binding. Notifications receive no JSON-RPC body. Publishing that state retires existing sessions. A stale dependency can withdraw approvals across the enrolled Gateway. The filter and xDS updates arrive independently. A missing listener or mismatched revision can cause a handshake failure (HTTP 500) while the filter still has a binding. Wait for both updates before routing traffic.

Removing even one approval from a `ModernToLegacy` route withdraws the dedicated clusters for every backend on that route. If the proxy rejects a filter update because another route is invalid, it still disables translations with missing or changed bindings or protocol versions. The proxy retires sessions on the affected routes. Unchanged routes keep their previous configuration and sessions. Fix the invalid configuration and reload the complete set of approvals to restore service.

`aigw run` and `aigw translate` validate the direction and backend versions for both API versions before reconciliation. For `ModernToLegacy`, use Services in the route namespace with explicit ports and no backend `securityPolicy`. Validating a route locally grants no session approval.

Before rolling back to older binaries, drain translated traffic and [withdraw the route's approvals before editing it](translation-rollout.md#stop-or-roll-back). Remove both optional switches, the translation direction and backend versions together.

## Detect the backend protocol

Set `protocolTranslation: Auto` to serve one backend era without configuring its version. Use Services in the route namespace with explicit ports and omit `backendRefs[].protocolVersion` and backend `securityPolicy`. To translate [interactive calls](#enable-interactive-calls), enable `translationCallbacks` and configure OAuth. To translate [subscriptions](#enable-subscriptions), enable `translationSubscriptions` and configure OAuth.

```yaml
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: automatic
  namespace: team
spec:
  parentRefs:
    - name: gw
  protocolTranslation: Auto
  backendRefs:
    - name: tools
      port: 8080
```

The gateway applies `backendSelector` first. It checks every selected Service with `server/discover` within a shared five-second deadline, even for direct tool calls. Public discovery results can be reused for the advertised TTL up to one minute. Private results and failures stay within the request. During discovery and initialization, the gateway discards backend `_meta` and limits the combined serialized results to 4 MiB per request. A protocol version rejection invalidates the cached result for the next request. A legacy client keeps its initial selection for the life of its session.

A valid modern response selects the native modern path or legacy-to-modern translation. A legacy rejection permits an `initialize` handshake. A complete discovery response also permits a handshake if it lists only known legacy versions and includes `2025-06-18` or `2025-11-25`. If only one supported legacy version is listed, the handshake must use that version. For a modern client, [approve every backend](#prepare-a-revision) before using legacy servers. With complete approvals the gateway probes through the revision-bound mutual TLS listener. If this returns a modern result, the native path must confirm it before serving modern requests. Legacy clients and unbound probes use the ordinary backend listener. Make sure that listener can reach the Services for those clients.

A modern client receives HTTP 503 if a legacy rejection requires missing bindings. A configuration change or approval withdrawal during discovery can also interrupt the request with HTTP 503. Mixed eras, inconclusive responses, authorization failures during discovery, oversized discoveries and timeouts return HTTP 502. No business request is replayed across protocols. For a legacy server that rejects discovery with HTTP 401 or 403, use `ModernToLegacy` and pin the version.

## Enable interactive calls

On a translated route with `spec.securityPolicy.oauth` configured, set `spec.translationCallbacks: true`. Both API versions default to single-round calls. Changing the route generation requires fresh binding approvals for legacy backends. Legacy clients must initialize a new session after enabling callbacks.

The gateway can translate `roots/list`, flat form elicitation and basic sampling during `tools/call`, `resources/read` and `prompts/get`. Clients must advertise the corresponding capabilities. Legacy clients must accept `text/event-stream` on the original POST and send answers in separate POSTs on the same session. Modern clients return `inputResponses` and `requestState` with a fresh request ID. State-only retries, URL elicitation and sampling with tools are unsupported.

Use a verified token with nonempty `iss`, `tid` and `sub` claims and a valid `exp`. Keep the verified claims and forwarded headers stable across requests. An incomplete identity can still make authorized single-round calls. A backend that needs an answer cannot complete such a call.

Route every request in an interaction to the same gateway replica. Pending calls live in memory for at most two minutes and can end earlier on token expiry, timeouts, cancellation, reload or shutdown. A different replica cannot accept an answer. Do not restart the original operation automatically after losing state, as it may already have produced side effects.

A call permits up to ten rounds. A modern backend can request up to eight inputs per round. Each intermediate result and each round of answers is limited to 64 KiB. A legacy backend sends one question per round, with a 64 KiB limit per callback event. If a configuration update fails validation, the proxy withdraws callbacks on changed or removed routes. Restoring the route cannot revive a pending exchange.

For modern backends, the proxy and Envoy match translated interactive requests against the same route revision. Changing the route generation, replacing the route or changing a backend port or path invalidates the previous match. An interactive call can fail while the listener and proxy receive different revisions. Wait for both updates before starting another call.

With `Auto`, the gateway checks the selected protocol before resuming an interaction. For a legacy client it sends a fresh `server/discover` to the original modern target before forwarding each round of answers. A failed probe, a protocol change or loss of the required capability ends that call. For a modern client the gateway reserves the `agent-router:mcp:callback:v1:` prefix in `requestState`. A retry with that prefix cannot be forwarded to a native modern backend. If discovery confirms an upgrade, the gateway rejects the answer and retires the matching interaction after validating the caller and the pending round. Switching the backend back to the legacy protocol cannot revive that interaction. Keep native application state outside this namespace.

## Enable subscriptions

Set `spec.translationSubscriptions: true` on an `Auto`, `LegacyToModern` or `ModernToLegacy` route with `spec.securityPolicy.oauth`. This works independently of `spec.translationCallbacks`. Both default to false.

For example, merge the following patch into the `modern-tools` route above to enable subscriptions only. Replace the issuer and public route URL with your own values. This example uses the issuer's metadata to discover its signing keys.

```yaml
spec:
  translationSubscriptions: true
  securityPolicy:
    oauth:
      issuer: https://auth.example.com
      audiences:
        - https://gateway.example.com/modern
      protectedResourceMetadata:
        resource: https://gateway.example.com/modern
```

Use verified tokens with nonempty `iss`, `tid` and `sub` and an unexpired `exp`. Check the stored route and wait for the proxy and Envoy to receive the same revision.

- For `LegacyToModern` or a legacy client reaching modern backends through `Auto`, initialize a new client session. Open a GET with `Accept: text/event-stream` and the returned `Mcp-Session-Id`. Wait for success before sending `resources/subscribe` on the same session and replica. Use the URI returned by `resources/list`.
- For `ModernToLegacy` or a modern client reaching legacy backends through `Auto`, [approve fresh revisions](#prepare-a-revision) for every backend at the new route generation. The controller derives GET permission from the approved route generation and the enabled subscription setting. The proxy uses the call identity for the backend GET. Run `server/discover`, then send `subscriptions/listen` and check the acknowledged filter before relying on updates.

With subscriptions enabled, `Auto` probes the selected backends again for each modern `subscriptions/listen` request. A legacy client keeps the protocol selected at `initialize`. Before opening each upstream list or URI stream for that client, the gateway sends a fresh `server/discover` to the same route revision. If the target has changed protocol or lost the required capability, the new stream fails. The gateway does not migrate an active stream or replay a subscription. After a backend upgrade or downgrade, rediscover or start a new session and restore the subscriptions.

To disable subscriptions, drain streams and [withdraw any approvals for this route](#rotate-or-withdraw) before changing its generation. Remove `spec.translationSubscriptions` or set it to false. Keep `spec.translationCallbacks` if interactive calls are still needed. Renew approvals for legacy backends at the new generation. Rediscover or reinitialize and verify that the translated endpoint no longer advertises subscriptions.

## Trust boundary

The operator owns the controller deployment and the approval Secret. Restrict writes to both. Protect the extension server with mutual TLS and a dedicated client CA trusted only for Envoy Gateway. Secure the downstream xDS connection and restrict access to snapshots, logs, diagnostics and the proxy network namespace. The xDS clusters contain private keys. Only trusted processes may connect to port `10089` on loopback.

Use a backend with shared session storage, enforced aggregate quota and a known upper bound on session lifetime. The operator attests these properties. The controller can check the declaration but cannot independently measure them.

## Enroll a Gateway

Create a mutable approval Secret in an operator-controlled namespace. Start with an empty revision list.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: approvals
  namespace: ops
type: aigateway.envoyproxy.io/mcp-session-approvals
stringData:
  gateway: team/gateway
  revisions: ""
```

Read its UID from the API server. Set `--mcpSessionProfile=team/gateway=ops/approvals@<approval-uid>` on every controller replica, or supply these Helm values after replacing the placeholder. Repeat the flag once per Gateway. When the controller watches selected namespaces, include both namespaces.

```yaml
controller:
  extensionServer:
    tls:
      secretName: extension-tls
      clientCAName: ca.crt
  mcpSessionProfiles:
    - "team/gateway=ops/approvals@<approval-uid>"
```

Configure the corresponding client certificate on Envoy Gateway. Wait for the controller rollout before approving any revision. The controller reads only the configured approval by name and UID, using the API reader. Deleting and recreating that Secret requires updating the deployment pin.

## Prepare a revision

Create an immutable Secret in the Gateway namespace. Set its controller owner reference to the Gateway, including its UID and `gateway.networking.k8s.io/v1` API version. Use fresh credentials for each revision. Include the following keys.

| Key                          | Contents                                                                                  |
| ---------------------------- | ----------------------------------------------------------------------------------------- |
| `binding.json`               | [MCPSessionContract](../../../internal/controller/mcp_session_binding.go) encoded as JSON |
| `ca.crt`                     | Backend trust bundle in PEM format                                                        |
| `tls.crt`, `tls.key`         | Client certificate and private key for calls                                              |
| `cleanup.crt`, `cleanup.key` | Separate certificate and private key for cleanup                                          |

Read the actual Gateway and MCPRoute UIDs and generations, plus the Service UID and resource version, from the API server. Use a same-namespace TCP Service with a ClusterIP and an explicit port. The route must point to the Gateway and name the Service once. Use a fixed path and no backend security policy on that reference.

The contract must include `gatewayUID`, `gatewayGeneration`, `route`, `routeUID`, `routeGeneration`, `service`, `serviceUID`, `serviceVersion` and `serverSPKI` (base64 SHA-256 of the backend TLS SubjectPublicKeyInfo). Set `sharedStore` and `trustedLoopback` to true only after verifying them. Set `domain` to the stable quota domain, `enforcedQuota` to the positive aggregate limit and `remoteTtlMillis` to a conservative lifetime including refresh, delivery delay and clock skew.

## Rotate or withdraw

Update `stringData.revisions` on the existing approval Secret. Supply one `secret-name@<revision-uid>` per line, up to 256 entries. Replace the entire list in one update. Use a new immutable Secret and UID even for rollback. Retire old Secrets and revoke their credentials after rotation. The controller does not maintain a durable history of retired UIDs.

The controller rechecks enrolled Gateways every 30 seconds and on Gateway events. A missing or invalid dependency withdraws the whole set for that Gateway. A revision digest in `gateway.envoyproxy.io/aigateway-mcp-session-revisions` triggers a new translation, while a separate event refreshes the filter bundle. Both projections independently verify the current approval and dependencies. The annotation alone grants no authority.

When the filter bundle loses a binding during an independent read failure, the next successful check queues another bundle update. An extension replica that returns an empty projection can request retranslation on the next 30-second tick using `gateway.envoyproxy.io/aigateway-mcp-session-retry`. This signal carries a random identifier. It leaves the approval digest intact and cannot restore a binding. Replicas also request one refresh of active Gateways on startup. A withdrawn Gateway is skipped.

Set `revisions` to the empty string to withdraw all bindings. Keep the deployment pin in place until the Gateway stamp reads `withdrawn`, the filter bundle has no bindings, and Envoy has acknowledged removal of the listener and both clusters per revision. Removing the flag directly can release the reserved port too early. A control-plane outage or failed xDS delivery can leave a previously accepted snapshot in use. For urgent revocation, block the credentials at the backend as well.
