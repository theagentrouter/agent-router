---
id: security
title: Security
---

# Security

As Agent Router is built on Envoy Gateway, you can leverage the Envoy Gateway Security Policy by attaching them to the Gateway and/or generated HTTPRoutes.

:::tip
View all **[Envoy Gateway Security Docs](https://gateway.envoyproxy.io/docs/tasks/security/)** to learn more what security configurations are available to you.
:::

## Common Security Docs

Below are a list of common security configurations that can be useful when securing your gateway leveraging Envoy Gateway configurations.

### Access Control

- [JWT Validation](https://gateway.envoyproxy.io/docs/tasks/security/jwt-authentication/) - _Validate signed JWT tokens_
- [JWT Claim Based Authorization](https://gateway.envoyproxy.io/docs/tasks/security/jwt-claim-authorization/) - _Assert values of claims in JWT tokens_
- [Mutual TLS](https://gateway.envoyproxy.io/docs/tasks/security/mutual-tls/) - _Certificate based access control_
- [Integrate with External Authorization Service](https://gateway.envoyproxy.io/docs/tasks/security/ext-auth/) - _Useful for custom logic to your business_
- [OIDC Provider Integration](https://gateway.envoyproxy.io/docs/tasks/security/oidc/) - _When you want to have integration with a login flow for an end-user_
- [Require Basic Auth](https://gateway.envoyproxy.io/docs/tasks/security/basic-auth/)
- [Require API Key](https://gateway.envoyproxy.io/docs/tasks/security/apikey-auth/)
- [IP Allowlist/Denylist](https://gateway.envoyproxy.io/docs/tasks/security/restrict-ip-access/)

### Select requests for external authorization

An `MCPRoute` can send selected JSON-RPC requests to an HTTP authorization service. This example checks `tools/list` and calls to tools whose public names start with `catalog__write`.

```yaml
spec:
  securityPolicy:
    extAuth:
      http:
        backendRefs:
          - name: authorization
            port: 8080
      matches:
        - methods: [tools/list]
        - methods: [tools/call]
          tools: ["catalog__write*"]
```

On an `AIGatewayRoute`, use `matches: [{ models: ["research-model"] }]` to check an exact public model name before backend overrides. Omit `matches` to check every request on the route. A tool pattern matches the complete name, with `*` for zero or more characters and `?` for one.

Requests with an unknown model, including model catalog reads, go to the authorization service. The gateway also checks MCP requests with an incomplete, encoded, or ambiguous JSON-RPC body, or a body of 64 KiB or more. The native `bodyToExtAuth` setting controls whether the service receives the body. Selectors require HTTP authorization and a stable route with `recomputeRoute` unset or false.

### TLS

- [Setup TLS Certificate](https://gateway.envoyproxy.io/docs/tasks/security/secure-gateways/)
- [Using TLS cert-manager](https://gateway.envoyproxy.io/docs/tasks/security/tls-cert-manager/)
