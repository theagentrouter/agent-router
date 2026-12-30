# Unified client authentication for model, tool, and agent gateways

## Motivation

A build agent calls a model, reads a build log through an MCP tool, and
delegates a task to a release agent. It presents the same workload certificate
on each connection. A developer reaches those same services with an inference
API key, an editor that supports MCP OAuth, and a browser that uses OIDC.

The operator wants to publish each service once. Both clients should use the
same hostname, port and path for a given operation. Maintaining separate
routes for each kind of client means keeping backend selection, permissions
and observability settings in sync.

**Let an HTTP route accept an explicitly authorized, verified TLS client
identity in place of one named application authentication step.** When the
client presents no certificate, run that step as usual. Every request still
goes through the route's authorization policy.

| Gateway | Shared endpoint                          | With an accepted certificate | Without a certificate                                            |
| ------- | ---------------------------------------- | ---------------------------- | ---------------------------------------------------------------- |
| Model   | `models.example.com/v1/chat/completions` | Authenticate the workload    | Validate the client's API key or access token, as configured     |
| Tool    | `tools.example.com/mcp`                  | Authenticate the workload    | Run MCP OAuth                                                    |
| Agent   | `agents.example.com/assistant`           | Authenticate the workload    | Run OIDC login or the configured application authentication flow |

All three gateway types are in scope. Each endpoint can use its own listener.
Operators configure one logical route and one set of backends per endpoint.
The control plane can generate multiple internal matches from that route.

## One decision per protected request

The listener owner configures
[client certificate validation](https://gateway.envoyproxy.io/latest/api/extension_types/#clientvalidationmodetype)
with `VerifyIfGiven` and a client CA. The TLS handshake establishes the
peer's identity when a certificate is present. The gateway uses the matched
route's policy to select the authentication method for each request, including
requests on a reused HTTP/2 connection.

| TLS peer state                                                   | Route policy             | Result                                                                             |
| ---------------------------------------------------------------- | ------------------------ | ---------------------------------------------------------------------------------- |
| Any                                                              | No opt-in                | Preserve the existing authentication chain.                                        |
| No certificate                                                   | Opted in                 | Run the configured application method, including its normal challenge or redirect. |
| Verified, exact identity match                                   | Opted in                 | Use the workload principal and omit only the named authentication step.            |
| Verified, identity missing, ambiguous or outside the allowed set | Opted in                 | Return 403. Do not retry with application credentials.                             |
| Certificate fails verification                                   | `VerifyIfGiven` listener | Reject the TLS handshake before routing.                                           |
| Verification state unavailable or inconsistent                   | Opted in                 | Fail closed. Do not interpret unknown state as an absent certificate.              |

When the client provides both credentials, the accepted workload identity
takes precedence. A bearer token, API key or login cookie cannot add a user's
permissions to that identity. Remove the unused credential from the selected
method's inputs before authorization and upstream forwarding. Preserve
unrelated cookies and credentials required by independent policies. Reject
configurations where the gateway cannot safely separate the inputs.

For example, the build agent may read a log but cannot approve a release.
Attaching a developer's login cookie to its request must still result in a
denial. A developer can approve the release through their own authenticated
session. Neither an authentication failure nor an authorization denial
triggers a second attempt under a different identity.

## Proposed policy

Use a common `verifiedClientIdentity` field alongside the application method
it can replace. The following YAML fragments illustrate a proposed API.
They extend existing policies and omit the existing provider and backend
configuration. No field is enabled by default.

- `alternativeTo` identifies one authentication method on the same policy.
  Validate this reference against the effective configuration. A missing
  method or an ambiguous match is a configuration error.
- The initial design requires `allowedURISANs`, a nonempty list of exact URI
  subject alternative names (SANs). The verified leaf must have exactly one
  URI SAN. The listener owner controls which issuing authorities are trusted,
  and each route owner narrows the accepted identities.
- Keep independent authentication requirements, external authorization,
  rate limits and resource permissions in force. Deployments requiring both
  a workload identity and user consent can leave the field unset.

### Model gateway

Apply the policy to the HTTPRoute generated for an
[AIGatewayRoute](../../../api/v1beta1/ai_gateway_route.go). This example
lets a build agent use the same inference route as an API key client.

```yaml
# Envoy Gateway SecurityPolicy for the inference route
spec:
  verifiedClientIdentity:
    alternativeTo: apiKeyAuth
    allowedURISANs:
      - spiffe://example.org/workload/build-agent
```

A workload request still needs permission to use the requested model.
Charge usage to its mapped tenant and enforce that tenant's quota. Do not
inherit the tenant or rate limit bucket of an unused API key. A client
without a certificate follows the existing key validation path. A route
using access tokens could select `jwt` instead. The model provider's
upstream credentials remain independent of client authentication.

### Tool gateway

Expose the same policy in
[MCPRoute security settings](../../../api/v1beta1/mcp_route.go). The route
continues to publish one protected resource and one tool catalog.

```yaml
# MCPRoute with the existing OAuth provider
spec:
  securityPolicy:
    verifiedClientIdentity:
      alternativeTo: oauth
      allowedURISANs:
        - spiffe://example.org/workload/build-agent
```

Clients without a certificate follow the existing
[MCP OAuth flow](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization).
Preserve public discovery, the 401 challenge with `resource_metadata`, audience
validation and token checks on each protected request. Certificate access is
a deployment extension. It grants no OAuth scopes. Apply tool permissions and
backend selection to the chosen identity. A tool requiring a delegated token
must deny a workload that lacks one.

### Agent gateway

Apply the same policy to an HTTPRoute serving an agent application. For an
interactive endpoint, the selected application method can be OIDC.

```yaml
# Envoy Gateway SecurityPolicy for an agent application
spec:
  verifiedClientIdentity:
    alternativeTo: oidc
    allowedURISANs:
      - spiffe://example.org/workload/build-agent
```

A browser without a certificate follows the normal login and session flow.
An accepted workload can call the protected endpoint without a browser
redirect. It cannot create a human login session or acquire a user's task
history. Keep OIDC callbacks and logout handlers separate from the workload
path. For [Agent2Agent traffic](../../../site/docs/capabilities/a2a/index.md),
a noninteractive RPC route could select `jwt` and retain its task ownership
checks. Agent discovery keeps its existing visibility policy.

## Implementation boundaries

### Shared HTTP authentication policy

Envoy Gateway already provides [route security policies](../../../site/docs/capabilities/security/index.md).
A reusable selection mechanism there could serve generated and user-managed
HTTPRoutes alike. Agent Router would translate its higher-level policies
into that mechanism. This design needs coordination with Envoy Gateway before
any new field is exposed.

Use [connection state](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/advanced/attributes)
from the Envoy instance terminating the client's TLS connection.
Ignore client-supplied identity headers. A shared TLS-terminating proxy
identifies the proxy itself, so this design requires direct client TLS
termination at the gateway.

Resolve the policy on each listener attachment. Reject unsupported
attachments, conflicting selectors and combinations that would suppress
an independent requirement. Preserve stronger parent policies. When a
configuration update removes trust or the route opt-in, the old certificate
path must stop admitting requests, including on existing connections.
Never install a temporary anonymous route during reconciliation.

### Using Envoy's TLS route matches

One implementation could use Envoy's
[`RouteMatch.tls_context`](https://www.envoyproxy.io/docs/envoy/latest/api-v3/config/route/v3/route_components.proto#config-route-v3-routematch-tlscontextmatchoptions)
and existing per-route filter settings. On a `VerifyIfGiven` listener, expand
each protected match in place. Keep its original HTTP conditions and priority.
Envoy uses the first matching entry, so keep these entries together in order.

| Additional TLS match                   | Action for the original HTTP match                                                      |
| -------------------------------------- | --------------------------------------------------------------------------------------- |
| `presented: true`, `validated: true`   | Require the route's workload identity check. Omit only the selected application method. |
| `presented: false`, `validated: false` | Run the original application authentication chain.                                      |
| No additional condition                | Return 403 before a less specific route can match.                                      |

Both forwarding entries share the original backends, authorization, quota
and audit policies. Keep discovery, callback and logout routes separate.
This approach lets the control plane choose the authentication method before
a JWT filter can reject a request or an OIDC filter can redirect it.

The two flags describe the connection. The certificate branch still needs a
mandatory check of the verified leaf's URI SAN count and exact value against
the route policy. Reject a mismatch on that branch. If the gateway cannot
enforce the check or isolate the selected method's credentials, reject the
configuration.

Envoy documents that a resumed TLS session can report `validated: false` even
for a previously verified peer. For this implementation, require both
stateful and stateless TLS session resumption to be disabled on the listener.
Reusing an open HTTP/2 connection still allows a separate decision per stream.

### Route adapters and identity consumers

| Route owner                | Policy translation                                                                   | Authorization and accounting                                              |
| -------------------------- | ------------------------------------------------------------------------------------ | ------------------------------------------------------------------------- |
| Model controller           | Preserve the policy on the generated inference HTTPRoute                             | Use the selected principal for model access, quota and usage attribution. |
| MCP controller             | Map `oauth` to the route's generated JWT check and preserve discovery and challenges | Bind tools, backend selection and sessions to the selected principal.     |
| Agent application operator | Apply the policy to the existing application HTTPRoute                               | Preserve application permissions, task ownership and session boundaries.  |

Carry the method, authority and subject in trusted per-request metadata.
For workloads use the listener's trust context and URI SAN. For application
methods retain their own validated principal, such as issuer and subject or
an API key owner's identifier. Keep workload and user identities distinct
even if the subject strings match. Never fabricate JWT claims, reuse an
unused credential for token exchange, or disable certificate binding on
routes requiring certificate-bound tokens.

Overwrite reserved identity headers at internal boundaries, including the
[MCP proxy handoff](../../../internal/extensionserver/mcproute.go). Partition
sessions and caches by route and the selected identity tuple. Reject
resumption if an existing binding cannot be verified. Record the method,
principal identifier and policy result without recording raw credentials.

## Validation plan

Run the decision table against each gateway type with a single URL per
operation. Verify the selected principal at authorization and at the backend.
Check that denied requests never reach a backend. Cover forged headers, two
credentials, untrusted issuers, multiple SANs, missing verification state,
policy removal and concurrent HTTP/2 streams targeting different routes.

For TLS route matching, inspect the generated entries and test them with an
overlapping, less specific route. A failed identity check or inconsistent
peer state must never reach that route. Test a fresh handshake and an attempt
to resume a TLS session. Reject incompatible listener settings. Verify that
both successful paths use the same backend selection and independent controls.

| Gateway | Additional assertions                                                                                                       |
| ------- | --------------------------------------------------------------------------------------------------------------------------- |
| Model   | Changing an unused key cannot change the tenant or quota. Model restrictions and upstream credential injection still apply. |
| Tool    | Discovery and OAuth challenges work. A client cannot resume an MCP session across methods or gain a delegated scope.        |
| Agent   | Only browser clients enter the login flow. A workload cannot reuse a browser session or another principal's task ID.        |

Verify unchanged behavior for existing routes, including routes that require
both mTLS and application credentials.

## Questions for maintainers

- Should the shared selection policy live in Envoy Gateway's `SecurityPolicy`,
  with Agent Router translating route-specific settings for generated routes?
- Should listener owners explicitly delegate which verified workload
  identities a route may accept on shared infrastructure?
- Could a route delegate identity matching to a mandatory authorization policy
  instead of listing `allowedURISANs`? This could support certificates without
  URI SANs. Such a policy would have to map the verified leaf to a unique
  principal and explicitly authorize that principal for the route. A missing
  policy, an ambiguous mapping or an unavailable decision must deny access.
- Should an endpoint reject mixed credentials instead of preferring the
  workload? Some clients attach application credentials to every request.
