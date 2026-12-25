# Operator approvals for MCP session bindings

Session bindings are disabled by default. They prepare a dedicated loopback listener and non-secret filter bindings for a single Gateway snapshot. Neither a binding nor an approval enables protocol translation. There is no new MCPRoute field.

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
