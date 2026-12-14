# Using a verified TLS client identity on an OAuth-protected MCP route

## Motivation

A team publishes `https://tools.example.com/mcp` to two clients. A build agent
has a workload certificate and no interactive login. A developer's editor
supports MCP OAuth and has no certificate. Both clients should discover the
same tools at the same URL. The team wants one set of backends, tool policies
and audit settings. Today, maintaining separate endpoints for the two clients
also means keeping those settings in sync.

This proposal lets a route owner accept specific workload identities verified
by the downstream TLS listener. Clients without a certificate continue to use
the existing MCP OAuth flow. Each request has one authenticated principal.
Authorization still decides what that principal can do.

## Scope

The general question is how an HTTP authentication policy can use an identity
that the gateway has already verified. Three kinds of endpoints illustrate
why the choice belongs to the route owner.

| Endpoint          | Managed client    | Client without a certificate |
| ----------------- | ----------------- | ---------------------------- |
| Model inference   | Workload identity | API key or access token      |
| MCP tools         | Workload identity | MCP OAuth access token       |
| Agent application | Workload identity | Interactive OIDC login       |

The initial API change covers `MCPRoute` only. It leaves the listener, model
and application APIs unchanged. A shared mechanism for selecting authentication
filters would also be useful in Envoy Gateway. The other two examples describe
potential consumers of that mechanism.

A workload certificate identifies the TLS peer. It grants no delegated user
identity, OAuth scopes or upstream credentials. Deployments that need both a
workload identity and user consent should keep requiring both credentials.
The certificate path is an explicit deployment extension. On the
[MCP OAuth path](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization),
the client still sends an access token on every protected request. A route
requiring certificate-bound access tokens must continue to verify the token
and its binding to the certificate.

## Proposed API

The listener owner configures
[client certificate validation](https://gateway.envoyproxy.io/latest/api/extension_types/#clientvalidationmodetype)
with `VerifyIfGiven` and an appropriate client CA. The route owner opts in by
listing the exact URI subject alternative names (SANs) allowed to use the
certificate authentication path. The following `MCPRoute` spec fragment
illustrates the new `verifiedClientCertificate` field.

```yaml
spec:
  hostnames:
    - tools.example.com
  path: /mcp
  securityPolicy:
    verifiedClientCertificate:
      allowedURISANs:
        - spiffe://example.org/workload/build-agent
    oauth:
      issuer: https://login.example.com
      audiences:
        - https://tools.example.com/mcp
      protectedResourceMetadata:
        resource: https://tools.example.com/mcp
```

Omitting the field preserves existing behavior, including deployments that
require both mTLS and OAuth. In the first version, the field requires `oauth`,
a nonempty list of unique, exact URI SANs and a compatible terminating HTTPS
listener. Reject combinations with `apiKeyAuth` until their selection semantics
are defined. An existing `extAuth` policy remains in force on both paths.

The controller must check each parent attachment. If it cannot establish the
listener's verification policy or the data plane lacks a required capability,
mark the affected attachment as unaccepted and reject traffic on that attachment.
Never install an unconditional allow rule during reconciliation.

## Request processing

The gateway selects the authentication method before running the route's JWT
filter. Apply the decision to every protected HTTP request, including stream
reconnection and session deletion. Keep OAuth discovery endpoints reachable
without credentials.

| Downstream certificate                                        | Bearer token            | Decision                                                                                                 |
| ------------------------------------------------------------- | ----------------------- | -------------------------------------------------------------------------------------------------------- |
| Absent                                                        | Absent or invalid       | Return the existing OAuth 401 challenge with `resource_metadata`.                                        |
| Absent                                                        | Valid for this resource | Authenticate the OAuth subject and evaluate its permissions.                                             |
| Verified with one allowed identity                            | Absent                  | Authenticate the workload and evaluate its permissions.                                                  |
| Verified with one allowed identity                            | Present                 | Use the workload alone. Discard the bearer credential before downstream policy evaluation or forwarding. |
| Verified but identity is empty, ambiguous or outside the list | Any                     | Deny with 403. Do not retry with OAuth.                                                                  |
| Presented but verification fails                              | Any                     | Reject the TLS handshake.                                                                                |

Require exactly one URI SAN on the leaf certificate for this initial design.
A certificate with two URI SANs is ambiguous even if only one matches.
If the gateway loses the verification state, fail closed. An authorization
denial is final even if the request carries another credential.

For example, the build agent may have permission to read a build log while
only developers can approve a release. A release approval from the build agent
must still fail if the request happens to carry a developer's bearer token.
A developer can approve through a separate connection without a client
certificate using a token with the required permission.

## Implementation boundaries

1. **Listener and filter selection.** Use connection state from the Envoy
   instance terminating client TLS. Envoy's
   [connection attributes](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/advanced/attributes)
   distinguish certificate presentation (`connection.mtls`) from successful
   verification (`connection.peer_certificate_valid`). Use the validated
   leaf certificate to check SAN cardinality and membership. A forwarded
   certificate header or a client-supplied identity header cannot establish
   this identity. A shared TLS-terminating proxy would identify the proxy
   itself, so this mode requires direct client TLS termination at the gateway.
2. **MCP controller.** The [security policy controller](../../../internal/controller/mcp_route_security_policy.go)
   currently generates a JWT provider, protected resource metadata and an
   OAuth challenge. Keep those resources for clients without certificates.
   Scope conditional execution to the route's generated OAuth filter. Preserve
   independent listener policies, external authorization and tool checks.
   Updating the listener or removing the opt-in must revoke the alternative
   path without an interval of anonymous access.
3. **Identity propagation.** Carry the selected authentication method,
   authority and principal in trusted per-request metadata. For OAuth use the
   verified issuer and subject. For a workload use the listener's trust
   context and the allowed URI SAN. The [MCP proxy handoff](../../../internal/extensionserver/mcproute.go)
   must overwrite reserved internal headers, including when metadata is
   absent. Clear JWT-derived claims on the certificate path. Never manufacture
   scopes or pass the incoming bearer credential to an MCP backend.
4. **Authorization and sessions.** A rule requiring JWT claims or a delegated
   token must fail without them. Apply tool and backend restrictions to both
   identities. Bind [MCP sessions](../../../internal/mcpproxy/mcpproxy.go) to
   the route and an unambiguous encoding of the selected identity tuple.
   Identical strings in a URI SAN and an OAuth subject must never identify
   the same session owner. Require reinitialization for sessions whose old
   binding cannot be verified. Record the authentication method and decision
   without logging tokens or certificate contents.

## Alternatives

- **Require both credentials.** Appropriate when a client presents a workload
  identity and acts on behalf of a user. It excludes clients with only one
  credential.
- **Make JWT validation optional.** A separate check must still reject requests
  with neither credential. An invalid token can also fail JWT validation before
  a certificate decision is made. Optional JWT alone cannot express the
  precedence in the table.
- **Delegate everything to external authorization.** An operator can implement
  selection there, but must also preserve the MCP challenge, trusted claim
  propagation and session binding. This is a useful deployment option to
  compare with native support.

## Validation plan

Exercise every row in the table against a single hostname, port and MCP path.
Check both the HTTP outcome and the principal observed by authorization.
Verify that discovery still works and that requests rejected during
authentication or authorization never reach a backend.

Test forged identity headers, an untrusted issuer, a wrong token audience,
multiple URI SANs, missing transport metadata, and two concurrent HTTP/2
streams with different credentials. Attempt session resumption across
authentication methods, issuers, and workload identities. Verify that
removing the opt-in restores the original OAuth behavior and that routes
without the field produce unchanged security policies.

## Questions for maintainers

- Should Envoy Gateway expose a reusable way to select a specific authentication
  filter using verified peer identity, with Agent Router owning MCP discovery,
  authorization context and session binding?
- Is an exact URI SAN list an appropriate initial policy, or should the
  listener owner also have to delegate which identities a route may accept?
- Should a request with both credentials be rejected instead of selecting the
  workload? The proposed precedence accommodates clients that always attach
  an Authorization header.
