# WebSocket Gateway (Realtime and Responses WebSocket)

## Table of Contents

- [WebSocket Gateway (Realtime and Responses WebSocket)](#websocket-gateway-realtime-and-responses-websocket)
  - [Table of Contents](#table-of-contents)
  - [Status](#status)
  - [Summary](#summary)
  - [Goals](#goals)
  - [Non-goals](#non-goals)
  - [Background](#background)
  - [Why not use Envoy's native mechanisms](#why-not-use-envoys-native-mechanisms)
  - [Architecture](#architecture)
    - [Connection lifecycle](#connection-lifecycle)
    - [Per-response tracking](#per-response-tracking)
  - [Session policy hook](#session-policy-hook)
    - [Enforcement semantics](#enforcement-semantics)
    - [Interrupted responses](#interrupted-responses)
    - [Implementations](#implementations)
    - [Model and tool authorization](#model-and-tool-authorization)
  - [Credentials and identity](#credentials-and-identity)
  - [API and configuration](#api-and-configuration)
    - [Interaction with other policies](#interaction-with-other-policies)
  - [Compatibility](#compatibility)
  - [Observability](#observability)
  - [Operational concerns](#operational-concerns)
  - [Phasing](#phasing)
    - [Scope](#scope)
    - [Deferred](#deferred)
    - [Sequencing](#sequencing)
  - [Alternatives considered](#alternatives-considered)
  - [Open questions](#open-questions)
  - [Testing](#testing)

## Status

Proposed

## Summary

A growing share of model APIs are WebSocket-based:

- The OpenAI [Realtime API] (`/v1/realtime`), used for low-latency speech-to-speech and audio applications.
- The OpenAI [Responses WebSocket mode] (`/v1/responses`), used by agentic clients that run many responses over one
  long-lived connection.
- Other vendors' realtime APIs, such as Azure OpenAI Realtime and the Gemini Live API.

The gateway currently supports HTTP and SSE only. On `AIGatewayRoute` routes today, a WebSocket upgrade either gets
`404` (paths without a processor, such as `/v1/realtime`) or hangs (registered paths such as `/v1/responses`). Even if
the upgrade went through, none of the gateway's LLM features would apply after it: model routing, quota, usage metrics
and tracing all work per HTTP request.

This proposal describes a **WebSocket Proxy**, modeled on the [MCP Gateway] design. It terminates client WebSocket
connections inside the existing sidecar, understands the message protocol, and enforces policy and
accounting **per response**, not per connection. It is meant as a shared foundation for WebSocket APIs, so Realtime
and Responses WebSocket become two protocol adapters on top of it.

We need Realtime and intend to implement it, along with the shared foundation and the external session policy hook.

Related: [#2810] (Responses WebSocket transport), [#1594] (Realtime client secrets, closed).

## Goals

- Support WebSocket transport for `/v1/realtime` against OpenAI, Azure OpenAI and compatible self-hosted upstreams,
  and for `/v1/responses` against OpenAI and compatible upstreams.
- Authenticate and authorize the connection at the handshake with the security policies already attached to the
  `AIGatewayRoute`, and keep the caller's identity for the whole connection.
- Route on the requested model through the existing `AIGatewayRoute` rules, `AIServiceBackend` and
  `BackendSecurityPolicy` resources, so upstream credentials never come from the client.
- **Enforce quota and account usage per response within a connection.** A connection can last a long time, and
  clients reconnect. Charging once on close is not acceptable: the caller can overrun a budget by the whole
  connection's cost before any charge happens.
- Make per-response admission and accounting **pluggable**. The built-in `QuotaPolicy` is one implementation; an
  external gRPC service is another, for deployments that keep budgets outside the gateway.
- Emit response-level metrics and spans alongside connection-level telemetry.
- Leave existing HTTP and SSE behavior unchanged, and make WebSocket upgrades on routes without WebSocket enabled fail
  fast instead of hanging.
- Work in `aigw run` standalone mode, like the LLM and MCP gateways.

## Non-goals

- WebRTC and SIP transports for Realtime, and the client secrets endpoint ([#1594]). The other Realtime handshake modes
  are out of scope too: `call_id` (attach to a WebRTC/SIP call, whose audio never passes through the gateway) and
  `intent=transcription`. They are rejected at the handshake.
- Realtime input audio transcription, initially. It needs two things this proposal doesn't provide:
  - authorization of its model, which the client chooses in-band (see [Open questions](#open-questions));
  - accounting for its usage, which arrives outside `response.done` and is sometimes billed by duration.

  Until then, a `session.update` that turns it on is refused as a whole, with a clear error, so the client gets none of
  that update's other settings either. Clients that enable transcription by default, as some samples do, need to turn
  it off. Realtime translation sessions, a separate endpoint (`/v1/realtime/translations`), are out of scope too.

- Browser clients. Browsers can't set `Authorization` on a WebSocket, and cookie-authenticated routes would also need an
  `Origin` policy. Initially, server-side clients are the target.
- Translating between WebSocket protocols, for example OpenAI Realtime to Gemini Live. Initially only
  passthrough-compatible upstreams are supported.
- Storing conversation state, executing tools, or replaying requests on reconnect. That stays with the upstream, as
  #2810 proposes.
- Inspecting or changing message content (guardrails, redaction). The proxy only touches messages where accounting
  or routing requires it: correlation identifiers, and `model` for backends with `modelNameOverride`. It can also
  refuse to forward an event it doesn't allow, with an `error` event to the client:
  - a denied `response.create`;
  - session configuration that would change the session's model or type, or turn on transcription;
  - tool declarations of a type that isn't authorized, wherever they appear (see
    [Model and tool authorization](#model-and-tool-authorization));
  - references to stored prompt templates (`prompt`), initially;
  - a known model or tool field without the expected shape, and client events of a type it doesn't recognize;
  - on Responses WebSocket (phase 3), a `response.create` without a `model`, with a `stream_id`, or a
    `response.steer`.

## Background

|                 | Realtime (`/v1/realtime`)                                                                                                                      | Responses WebSocket (`/v1/responses`)                                                                |
| --------------- | ---------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------- |
| Model selection | Query parameter at handshake; OpenAI doesn't allow changing it later, and the proxy enforces that for every upstream                           | `model` field of each `response.create`                                                              |
| Response start  | Client `response.create`, **or the server**: with turn detection (the default for voice), the server starts a response at the end of each turn | Client `response.create`, or a successor started by `response.steer`                                 |
| Usage           | Reported when a response ends (`response.done`), with audio and text breakdowns. Transcription (out of scope for now) reports separately.      | Terminal event (`response.completed` / `failed` / `incomplete`)                                      |
| Concurrency     | One response at a time on the default conversation; out-of-band responses run in parallel                                                      | Default lane serial; named lanes (`stream_id`) run in parallel                                       |
| Cancel          | `response.cancel`                                                                                                                              | None; only closing the socket stops work                                                             |
| Upstream state  | One session per connection                                                                                                                     | Connection-local cache; with `store=false`, `previous_response_id` only works on the same connection |

Two properties shape the design:

1. **Cost grows with connection length.** Each Realtime response's input includes the accumulated conversation
   context, so later responses in a long session cost more than early ones.
2. **The upstream can start a response without a client request.** With turn detection there is no client message to
   approve before the work starts.

## Why not use Envoy's native mechanisms

The current LLM path routes from the request body in the router-level ExtProc, and charges quota through the
rate-limit filter with `apply_on_stream_done`. Tests on the pinned Envoy version show that none of this fits
WebSocket:

- **Routing.** An upgrade request has no body. With a `BUFFERED` request body mode, Envoy waits for one indefinitely
  and never contacts the upstream. For Responses WebSocket, the
  model only arrives in later messages, after Envoy has already picked and connected to an upstream.
- **Message visibility.** After the upgrade, an ExtProc only gets raw WebSocket frame bytes, with client frames
  masked, so it would have to parse frames itself. Enforcement also needs to hold back a client event until a policy
  decision arrives, which rules out observability mode, so every chunk of latency-sensitive audio would wait on a gRPC
  round trip.
- **Accounting.** `apply_on_stream_done` fires once, when the connection ends: quota is checked at the handshake and
  charged at the end, which is exactly the overrun this proposal must prevent. It is worse than that in practice. The
  charged cost is derived from response bodies, which a WebSocket connection never has, so the charge at the end is
  effectively zero.
- **Sending messages.** Enforcing quota mid-connection means sending protocol messages (an `error` event, a
  `response.cancel`, a close frame) on an open stream, on the proxy's own initiative. ExtProc can only modify chunks
  that are passing through; the MCP proposal describes the same limitation for SSE.

A native C++ filter is ruled out for the same reasons as in the MCP proposal. A [dynamic module] (the direction
tracked in [#90]) is the more serious alternative, and the design doesn't preclude it. The proxy is chosen for now
because the work needs to:

- originate frames on an otherwise idle stream;
- hold and reorder client events while an asynchronous policy decision is pending;
- reuse the existing Go translators, `BackendSecurityPolicy` handlers and quota code in the same process;
- stay symmetric with the MCP Proxy.

The hook API and the configuration are independent of where the proxy runs, so it could move into a dynamic module
later without user-facing changes. The extra loopback hops through Envoy add small, constant latency.

## Architecture

```mermaid
flowchart TB
    client([Client])

    subgraph envoy_in["Envoy: main listener"]
        sec["Route's security policies<br/>(authentication, authorization)"]
        wsrule["WebSocket rule of the<br/>AIGatewayRoute<br/>(path + upgrade: websocket)"]
    end

    subgraph sidecar["Gateway sidecar"]
        proxy["WebSocket Proxy<br/>protocol adapter (Realtime / Responses)<br/>per-response tracking"]
        hook["Session policy hook"]
    end

    rls[("Built-in quota<br/>(QuotaPolicy)")]
    ext[("External policy service<br/>(gRPC)")]

    subgraph envoy_out["Envoy: loopback listener"]
        uproute["AIGatewayRoute rules<br/>(backend selection)"]
        upfilter["Backend cluster + existing upstream ExtProc<br/>(credentials, path rewrite)"]
    end

    upstream([Upstream: OpenAI, Azure OpenAI, ...])

    client -- "WebSocket" --> sec --> wsrule
    wsrule --> proxy
    proxy <--> hook
    hook -- "check / charge per response" --> rls
    hook -- "session events" --> ext
    proxy -- "WebSocket" --> uproute
    uproute --> upfilter
    upfilter --> upstream
```

- **WebSocket Proxy.** A Go server in the existing sidecar process, next to the MCP Proxy, listening like it on
  loopback or a Unix socket only.
  It terminates the client WebSocket, runs the protocol adapter, and opens one upstream WebSocket per client
  connection.
- **Inbound rule.** For an `AIGatewayRoute` with WebSocket enabled, the controller adds a single WebSocket rule to the
  `HTTPRoute` it already generates, pointing at the proxy. The handshake must be covered by the same `SecurityPolicy`
  authentication and authorization as the rules whose models it can reach, including policies that target a single
  named rule; where that can't be guaranteed, WebSocket is refused for the route. The one difference is that checks
  that read the request body see an empty body (see [Interaction with other policies](#interaction-with-other-policies)).
  - The router-level AI ExtProc runs on the handshake without buffering. For Realtime, the model from `?model=` is
    visible to authorization that runs after it (such as RBAC rules on the model header), as on HTTP; earlier filters
    see it only in the request path.
  - Envoy never charges quota for WebSocket traffic, on this rule or on the loopback listener; the proxy does it per
    response.
  - The rule must not capture upgrades meant for another `AIGatewayRoute` on the same Gateway, and a connection must
    reach the route that serves its model, as HTTP requests do. How the generated rule achieves that is left to the
    implementation; configurations where it can't are refused.
- **Loopback listener.** Outbound, the proxy goes back through Envoy, as the MCP Proxy does. A loopback listener carries
  the route's rules, so Envoy still selects the backend (weights, priorities, retry on connect failure). The proxy must
  learn which backend was selected before it admits or charges the first response, since quota is per backend; how that
  information reaches it is left to the implementation. The existing upstream ExtProc on the backend cluster injects
  credentials from the `BackendSecurityPolicy` and rewrites the path for the backend schema. The upstream connection
  gets Envoy's TLS, connection handling and observability. The listener is pod-local, as the MCP backend listener is,
  so whatever else runs in the pod is trusted to the same degree as the sidecar.

### Connection lifecycle

1. **Handshake.** Envoy authenticates and authorizes the upgrade and forwards it to the proxy, with the caller identity
   in trusted headers. The proxy opens a session with the policy hook, which can reject it before the upgrade.
2. **Upstream connect.**
   - Realtime: the model is known, so the proxy connects upstream before answering the client.
   - Responses WebSocket: the proxy accepts the client, waits for the first `response.create`, and connects upstream
     with that model. A later `response.create` for a different model gets an `error` event (backend affinity, as
     #2810 proposes).
   - Retries and fallback to another backend happen only before the upstream connection is established. A connected
     session is never moved to another backend.
3. **Relay.** Frames are relayed in both directions. Text frames are parsed as JSON events to track responses.
   Client events are forwarded only if the proxy recognizes their type; the set of client events is small and fixed,
   so a new event type can't introduce a model choice the proxy doesn't check. Unrecognized server events pass through
   unchanged.
4. **Close.** When the client closes, the proxy first settles any response still in flight, keeping the upstream open
   to collect its usage (see [Interrupted responses](#interrupted-responses)), and only then closes the upstream. When
   the upstream closes, the proxy closes the client. Either way, it then ends the hook session.

### Per-response tracking

The protocol adapter turns the event stream into a sequence of **responses**, each with an ID, model, backend, timing,
outcome and usage. Admission happens before a response exists upstream, so the proxy correlates each admitted client
request with the response it produces. A response that appears without a matching admission is server-started and is
checked on its own.

- **Realtime.** Responses can run in parallel, so correlation uses an identifier carried in the response's
  `metadata`. The proxy reserves one metadata key for it and removes it from events sent to the client. A
  `response.create` that cannot carry the key (it is already in use, or metadata is at the protocol's limit) is
  refused with an `error` event. A request that the upstream rejects before creating a response is reported against
  the request's `event_id`, not against a response, so the proxy tracks that identifier too (assigning one when the
  client omitted it) and releases the admission on the rejection. An admission therefore never outlives its request: it
  is released by its response, by a rejection, or when the session ends.
- **Responses WebSocket.** Initially only the default lane is supported, which upstream runs one response at a time,
  in order. Named lanes (`stream_id`) and `response.steer` are rejected with a clear error and left for later. So
  Responses should have no server-started responses; any unmatched response is still checked as one. A request the
  upstream rejects before creating a response releases its admission as well.

## Session policy hook

The hook is the core of this proposal: it is how admission and accounting happen per response.

| Event                 | When                                                                                         | Decision                                                                                            |
| --------------------- | -------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------- |
| `SessionStart`        | After Envoy admits the upgrade request, before the `101`                                     | Allow or deny (becomes an HTTP error on the handshake)                                              |
| `ResponseStart`       | Before a client `response.create` is forwarded; when a server-started response is first seen | Allow or deny; includes the tool types the request declares and, for Responses WebSocket, its model |
| `CapabilitySelection` | Before forwarding Realtime session configuration that declares tools                         | Allow or deny                                                                                       |
| `ResponseEnd`         | When a response ends, or is settled at disconnect                                            | Accepted, or exhausted (usage is charged here)                                                      |
| `SessionEnd`          | When the connection closes                                                                   | None                                                                                                |

A Realtime session with one client-started response, one server-started response, and quota running out:

```mermaid
sequenceDiagram
    participant C as Client
    participant P as WebSocket Proxy
    participant H as Session policy hook
    participant U as Upstream

    C->>P: upgrade /v1/realtime?model=...
    P->>H: SessionStart (identity, model)
    H-->>P: allow
    P->>U: upgrade (through Envoy)
    U-->>P: 101
    P-->>C: 101

    Note over C,U: Client-started response
    C->>P: response.create
    P->>H: ResponseStart
    H-->>P: allow
    P->>U: response.create
    U-->>P: response.created ... response.done (usage)
    P-->>C: events relayed
    P->>H: ResponseEnd (usage)
    H-->>P: accepted

    Note over C,U: Server-started response (turn detection)
    U-->>P: response.created
    P->>H: ResponseStart (server-started)
    P-->>C: events relayed while the decision is pending
    H-->>P: deny (quota exhausted, e.g. by the caller's other sessions)
    P->>U: response.cancel
    U-->>P: response.done (status = cancelled, usage)
    P->>H: ResponseEnd (usage)
    P-->>C: error event
    P--xC: close (policy violation)
    P--xU: close
    P->>H: SessionEnd
```

### Enforcement semantics

- **Handshake.** `SessionStart` applies the same pre-check an HTTP request would, as far as it can be evaluated before
  a backend is chosen, so a caller whose quota is exhausted is refused at the handshake, as on HTTP.
- **Client-started responses.** Each `response.create` is checked before it is forwarded, adding one hook round trip. On
  deny, it is not forwarded; the client gets an `error` event and the connection stays open, so a later request succeeds
  once the quota window resets. Client events sent while the decision is pending are held in order. Audio appends are
  forwarded right away to avoid jitter, unless an earlier held event could change how they are interpreted; then they
  queue in order too. The wait is bounded by the hook's timeout, and the held events by size, which is never smaller
  than the per-event limit, so any single allowed event can be held. A connection that exceeds it is closed, whatever
  the hook's failure mode. A `response.create` that is still held when the client disconnects is dropped, not forwarded.
- **Server-started responses (Realtime).** These are already running, so their events are relayed while the decision
  is pending and voice turns get no added latency. On deny, the proxy cancels the response, waits a bounded time for
  its final usage and charges it, sends an `error` event, then closes the connection. Closing immediately would lose
  that usage, including the whole input context the response had already consumed. Keeping the connection open
  instead would only let the server start, and the proxy cancel, one costly response per turn.
- **Exhaustion reported by a charge.** `ResponseEnd` can answer that the quota is now exhausted.
  Client-started responses need nothing more, because each is checked anyway. When the server starts responses
  itself (turn detection on), waiting for the next one would let it consume the whole accumulated context before being
  cancelled. So the session is closed right away, once responses in flight are settled.
- **Overshoot.** Usage is known only when a response ends, so each admitted response can finish over the remaining
  quota by up to its own cost. Responses admitted concurrently against the same quota can each overshoot. On HTTP that
  is bounded by how many requests a caller runs at once. A single WebSocket connection could start many out-of-band
  Realtime responses at no extra cost, so each session also has a limit on responses in flight.
  Client-started responses beyond it are refused with an `error` event; a server-started response beyond it is
  cancelled, charged and reported.

### Interrupted responses

- **Client disconnect.** The proxy keeps the upstream side open to collect the final usage of responses in flight:
  - **Realtime.** It cancels them, then waits a bounded time for their `response.done`.
  - **Responses WebSocket.** There is no cancel, so a response keeps running upstream. The proxy keeps reading until
    its terminal event, or until the upstream's own session limit, and charges it. `maxSessionDuration` is set below
    that limit, so the proxy ends sessions itself, with time to settle.

  Disconnecting should not let a client avoid charges. A session that is settling still counts toward the session
  limits until it ends, and settling has a hard time bound, so a response that outlives it is recorded as interrupted.
  How far the gateway narrows that window, for example by not admitting responses that can't finish before the session
  ends, is left to the implementation.

- **Other ends.** Every end initiated by the proxy (an idle or duration limit, drain, exhaustion, a limit violation)
  settles responses in flight the same way, within the same bounds. For Responses WebSocket, where nothing can be
  cancelled, the client is closed right away and the upstream is read to the terminal event. Responses still unsettled
  at drain, or after a crash, are recorded as interrupted.

- **Charging.** A response that still ends without usage, because the upstream failed or timed out, is charged nothing
  rather than an arbitrary estimate. It is recorded with an interrupted outcome, never as a success, and counted in a
  metric, so operators can see how often it happens.
- **Attributed once.** Each response's usage is attributed exactly once. A failed built-in charge follows the
  configured failure mode: failing open means the usage is not charged (logged and counted in a metric); failing
  closed means the session is treated as exhausted. Deliveries to an external hook may repeat, and carry an
  idempotency key so the service counts them once.
- **Sidecar crash.** Usage for responses in flight is lost; the under-count is bounded by those responses. Every
  admission and charge is logged, so the loss can be found afterwards.

### Implementations

**Built-in (`QuotaPolicy`).** Existing `QuotaPolicy` objects apply to WebSocket traffic, using the same buckets and
cost expressions as the HTTP path. `ResponseStart` is a zero-cost check; `ResponseEnd` charges the evaluated cost. It
keeps the existing quota timeout and failure mode, so WebSocket and HTTP
traffic are enforced the same way. A slow rate-limit service therefore delays every client `response.create` by up to
that timeout. A few additions are needed:

- **New cost-expression variables.** For audio and image tokens, so they can be priced differently from text. With
  the default expression, audio counts the same as text.
- **Tool call counts.** Provider-side tools (web search, code interpreter and so on) are billed separately from
  tokens. The proxy counts each response's tool calls by type and exposes the counts to cost expressions. Types that
  didn't occur count as `0`, and the HTTP Responses path fills the same variable, so one expression prices both. The
  counts are a first approximation, since not every tool is billed per call.
- **Descriptors in the sidecar.** The sidecar needs the route's quota descriptor rules, so the proxy can charge the
  same buckets Envoy would.
- **Limits from dynamic metadata.** A `QuotaPolicy` can take its limit per request from metadata that a preceding
  filter produces during the handshake (`fromMetadata`). Such limits must apply for the whole session, or the route is
  refused (`WebSocketAccepted=False`). Falling back to the static limit, which would ignore per-caller limits including
  suspension (a limit of zero), is not acceptable. The choice is left to the implementation.

**External (gRPC).** A gRPC service receives the five events; the message and stream shape are left to the phase 2
review. This is what lets deployments with their own billing, budget or access-control
service enforce per-response limits, authorize in-band model and tool choices, and bound concurrent sessions across
all pods (in `SessionStart`). `ResponseEnd` includes the tool call counts, so external billing can price them too.

- **Blocking events.** `SessionStart`, `ResponseStart` and `CapabilitySelection` wait for a decision. For a
  server-started response, events are relayed while the decision is pending. A missing or late decision is handled by
  the configured failure mode. It defaults to fail closed, unlike the built-in quota, because an external hook is
  typically the billing system of record.
- **Charging event.** `ResponseEnd` is delivered at least once, with identifiers the service uses to deduplicate. It
  doesn't block the connection.

The message definitions are left to a dedicated API review (phase 2). Both implementations can be enabled together,
for example gateway quotas plus external billing; a deny from either is a deny. Whether the two checks run in
parallel or in series is left to the implementation.

### Model and tool authorization

Every model a session uses, and every tool it declares, is authorized, whether chosen at the handshake or in-band.

**Models:**

- **The handshake model** (Realtime `?model=`) is authorized as on HTTP by authorization that runs after the AI
  filter, such as RBAC rules on the model header.
- **No other model choices in phase 1.** Changing the session's own model is always refused, and transcription,
  whose model the client would choose in the session configuration, is off. So a Realtime session uses only the model
  its handshake was authorized for.
- **Stored prompt templates.** A `prompt` reference pulls in configuration stored in the upstream account, which the
  gateway can't see or check. `model` is optional in a Responses request, so a template may supply it. Such references
  are refused initially.
- **The Responses WebSocket model** (phase 3) is part of every `ResponseStart`, together with the other fields that
  choose a model in a Responses request: `moderation.model`, and the model setting of tools such as image generation.
  A `response.create` without a `model` is refused, since routing and backend affinity need it.
  An external hook can authorize them; how the built-in path should, so that the route's per-caller policies apply,
  is an open question.

The proxy keeps an explicit list of the fields that choose a model or declare tools. Unknown event types are refused,
but unknown fields can't be, because providers add options often, so that list has to follow the upstream APIs.

**Tools.** Tools are declared in-band too. Some run on the client (`function`). Others run on the provider's side,
out of the gateway's reach:

- remote MCP servers (`mcp`, in both protocols), which bypass the gateway's own MCP Gateway and its policies, and can
  send data to any server URL;
- web search, file search, code interpreter, image generation and others (Responses), which are also billed per call.

Tool types are checked wherever a client declares them, before the event is forwarded:

- in the Realtime session configuration (`CapabilitySelection`);
- in every `response.create`, in both protocols (`ResponseStart`): Realtime responses can declare their own tools,
  including remote MCP servers;
- in Responses input items that carry tool definitions, including nested ones.

Tools declared in stored state, through `previous_response_id` or `conversation`, can't be seen by the gateway. That is
a known limit, shared with HTTP.

Known model and tool fields must have the expected shape, or the event is refused; client events of an unknown type
are refused too. Unknown fields pass, as noted above.

**Deciding what is allowed:**

- **Built-in:** a route-level `allowedToolTypes` list, defaulting to `[function]` only. `["*"]` (on its own) allows
  anything. Every other type is refused unless listed, including other client-executed ones. Agentic clients such as
  coding assistants typically need several of these, so their routes have to list them. A new provider-side tool type is
  refused until an operator allows it.
- **External hook:** the operator's own access-control service decides, so a deployment with central model or tool
  allowlists applies them to in-band choices too. The built-in list is applied first; the hook still receives the
  event, and a deny from either is a deny.

## Credentials and identity

- **Header trust.** Internal headers supplied by the client are stripped on the handshake. The proxy trusts only
  headers that Envoy sets and headers named in configuration, such as the caller identity header. A configured header
  must be set or overwritten by a filter the client can't bypass; otherwise a client could forge another caller's
  identity, and the per-caller limit would be meaningless.
- **No client credentials upstream.** The proxy never forwards client credentials upstream. `Authorization`,
  `api-key`, a query-string credential and credential-carrying subprotocols are
  stripped, and redacted from the proxy's logs. Envoy's own access logs, and the filters that run before the proxy, can
  still see a query parameter, so operators should keep query strings out of access logs. Upstream credentials always
  come from the `BackendSecurityPolicy`. Unlike HTTP rules, a WebSocket route to a backend without a
  `BackendSecurityPolicy` therefore connects without credentials.
- **Upstream handshake.** The proxy builds the upstream handshake itself: path and query come from the authorized
  model and the backend's schema, never copied from the client. So a client can't smuggle a second `model`, a
  `call_id` or an `intent` past the checks. It passes through only what the protocol needs to the provider, such as the
  negotiated subprotocol and beta opt-ins. The request to the loopback listener must also carry whatever the route's
  rules match on (routing headers that aren't credentials, or an internal rule-selection context), so that the same
  rule is selected as for HTTP; that context is removed before the request reaches the provider.
- **Identity lifetime.** Authentication happens once, at the handshake, and holds for the session, which
  `maxSessionDuration` bounds. Token expiry, revocation and policy changes take effect on the next connection. Closing
  sessions when the client's token expires is possible later work.
- **Browser clients.** Left for later (see [Non-goals](#non-goals)), together with ephemeral client secrets ([#1594]).

## API and configuration

All changes are additive and off by default. A starting point:

```yaml
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: AIGatewayRoute
metadata:
  name: realtime
spec:
  parentRefs:
    - name: my-gateway
  webSocket:
    allowedToolTypes: [function, mcp] # default [function]; ["*"] allows any
  rules:
    - matches:
        - headers:
            - name: x-ai-eg-model
              value: gpt-realtime
      backendRefs:
        - name: openai
---
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: GatewayConfig
metadata:
  name: my-gateway-config # referenced by the Gateway's aigateway.envoyproxy.io/gateway-config annotation
spec:
  webSocket: # illustrative values
    maxSessionDuration: 55m # keep below the upstreams' own session limits
    idleTimeout: 5m
    maxSessionsPerPod: 500
    maxSessionsPerCaller: 20 # per pod; needs callerIdentityHeader
    callerIdentityHeader: x-caller-id # trusted header set by an authentication filter
    maxResponsesInFlight: 4 # per session
    # plus size limits for messages and held events; every limit has a finite default
    drainGracePeriod: 30s
    sessionPolicy: # phase 2
      backendRefs:
        - group: gateway.envoyproxy.io
          kind: Backend
          name: billing-session-policy
          port: 9000
      timeout: 1s
      failOpen: false
```

- `AIGatewayRoute.spec.webSocket` enables WebSocket on the route, for every endpoint that supports it: `/v1/realtime`
  in phase 1, and `/v1/responses` from phase 3. Only upgrade requests are affected; HTTP requests on the same paths
  behave as before. The explicit opt-in means no route gets the new transport just by upgrading the gateway.
  - **Endpoints added later.** A route that already has `webSocket` gets WebSocket on endpoints added in later
    releases, the same way every route gets new HTTP endpoints today. Release notes will call this out.
  - **Settings.** Its only setting is `allowedToolTypes` (see
    [Model and tool authorization](#model-and-tool-authorization)). `webSocket: {}` enables WebSocket with function
    tools only.
- `GatewayConfig.spec.webSocket` holds gateway-wide session settings and the external hook reference.
- **Session limits.**
  - `idleTimeout` is enforced by the proxy: a session with no application messages in either direction for that long
    is closed. Pings don't count; a response in flight keeps the session from counting as idle.
  - Envoy-level idle timeouts don't cut healthy sessions.
  - `maxSessionDuration` is set below the shortest session limit of the upstreams in use, so that the proxy ends
    sessions itself and can settle responses in flight.
  - When `maxSessionsPerPod` is reached, new handshakes get `503`.
  - `maxSessionsPerCaller` bounds concurrent sessions per caller on a pod, so that one caller can't use up
    `maxSessionsPerPod` and leave everyone else with `503`. A caller is identified by the value of
    `callerIdentityHeader`, a header that an authentication filter sets; without it the limit isn't applied. Handshake
    rate limiting can't do this, because sessions can be held open for up to `maxSessionDuration`. The count is per pod;
    an external hook can enforce a limit across all pods.
  - Settings from several `GatewayConfig`s that apply to the same Envoy deployment (for example with `mergeGateways`)
    must not conflict. How they are resolved (the most restrictive wins, or the route is refused) is left to the
    implementation.
- **Status.** Today an `AIGatewayRoute` carries a single condition, of type `Accepted` or `NotAccepted`; that stays as
  it is. A second, independent condition type, `WebSocketAccepted`, is added:
  - `True` when every WebSocket endpoint is served;
  - `False` with a reason naming the endpoints, rules or backends that aren't.

  Refusal is per endpoint: a route whose Responses WebSocket can't be served keeps its Realtime WebSocket match. HTTP
  rules are never affected. A refused endpoint behaves as on a route without WebSocket: upgrades get the immediate
  `400` and are never connected. Policy changes, including a refusal that starts to apply, affect new sessions only, as
  with identity. Condition handling changes accordingly: the controller keeps both conditions instead of replacing the
  list, and the documentation that says at most one condition is set is updated. A route that isn't accepted, or has
  no `webSocket`, has no `WebSocketAccepted` condition.

### Interaction with other policies

Each existing feature that meets a WebSocket rule is either refused, documented as behaving differently, or a
documented requirement. None is served silently with different semantics.

Refusals cover configuration the controller can see (policies that target the route's `HTTPRoute` or its Gateway, as
far as that can be resolved); for anything else, the operator requirements below are the guarantee. Whether a refusal
applies to the whole route or only to the rules WebSocket can reach is left to the implementation, and a route that
mixes unsupported and supported configuration may need to be split.

**Refused** (`WebSocketAccepted=False`, for the affected endpoints) initially:

- usage-based rate limiting from `llmRequestCosts`, set on the route or in `GatewayConfig.spec.globalLLMRequestCosts`.
  Its charge reads a cost that is never filled in on WebSocket. `globalLLMRequestCosts` applies to every route on the
  Gateway, so it refuses all of that Gateway's WebSocket routes. That is deliberately conservative, since the
  controller can't tell whether a rate limit reads the costs.
- `bodyMutation`, on `backendRefs[]` or on the `AIServiceBackend`. Operators use it to enforce settings (for example
  forcing `store: false` or removing fields), and it can't apply to WebSocket messages, so serving the route would
  silently drop the control.
- `BackendSecurityPolicy` `credentialOverride`;
- backend schemas other than OpenAI and Azure OpenAI;
- `InferencePool` backends, whose endpoint picker needs the request body;
- upstream clusters that use HTTP/2;
- a `BackendTrafficPolicy` that disables WebSocket upgrades on the route (for example with `requestBuffer`);
- in phase 3, Responses WebSocket on routes that authorize on the model (as far as that can be detected), unless an
  external hook is configured (see [Phasing](#phasing));
- `QuotaPolicy` limits taken from dynamic metadata (`fromMetadata`), unless the implementation forwards that metadata
  to the proxy (see [Implementations](#implementations)).

**Different on WebSocket** (documented):

- request-count rate limits count a whole connection as one request;
- the backend is chosen once, at connect, by weight and priority. A session stays on it and is denied once its quota is
  exhausted, where HTTP requests would fall back (quota-aware routing, see [Deferred](#deferred));
- a rule's request `timeouts` and `streamIdleTimeout` don't end WebSocket sessions; the session limits govern them,
  while Envoy's idle timeouts still apply and the proxy's pings keep them from firing;
- `headerMutation`, on `backendRefs[]` or on the `AIServiceBackend`, applies to the upstream handshake only.

**Requirements for operators:**

- **Filters that read request bodies don't see WebSocket messages.** Envoy filters see the handshake, which has an
  empty body, and never the messages exchanged after it. Guardrails, prompt and PII filters, and authorization that
  reads the body (for example ext_authz `with_request_body`) therefore check nothing on a WebSocket connection. The
  gateway can't detect such filters, so operators who rely on one should not enable WebSocket on those routes. A
  per-message inspection hook (see [Phasing](#phasing)) is the way to support them later.
- **Stream duration limits must exceed `maxSessionDuration`.** Limits on the total duration of a stream, such as a
  `BackendTrafficPolicy` `maxStreamDuration`, reset WebSocket sessions without a close frame. Request timeouts and
  connection duration limits don't end an upgraded session (tested).
- **Buffering filters stall the upgrade.** Another ExtProc attached to the Gateway that buffers request bodies must
  skip body processing on WebSocket handshakes.
- **Model checks must deny a missing model, unless models are authorized per response.** A Responses WebSocket
  handshake carries no model. Authorization that checks the model, such as an ext_authz service, must deny a
  `/v1/responses` upgrade without one, or WebSocket must stay off that route. The exception is a route where each
  response's model is authorized when it is chosen, such as through the external session hook: there, the handshake
  only authenticates and authorizes the caller. The gateway can't see model authorization inside an external service.

The #2810 example deployment uses llm-d (`InferencePool`) behind an upstream that implements Responses WebSocket.
Through the gateway, that upstream can be an ordinary backend; picking endpoints per connection with an
`InferencePool` is later work.

## Compatibility

All changes are additive. Existing `AIGatewayRoute` and `GatewayConfig` objects, and HTTP and SSE traffic, behave as
before, with two exceptions:

- A WebSocket upgrade on a route without `webSocket` gets an immediate `400` on paths the gateway serves, where it hangs
  today. Paths without a processor keep returning `404`, until phase 1 adds `/v1/realtime`, which then gets the same
  `400`.
- Enabling `webSocket` on the first route of a Gateway changes the sidecar's configuration and rolls that Gateway's
  Envoy pods, as enabling MCP does.

A route that enables `webSocket` has one fewer routing rule available than usual (14 instead of 15). The WebSocket rule
shares the 16 rules an `HTTPRoute` allows with the rule the controller already adds for unmatched requests. It also
uses part of the match budget Gateway API allows per rule and per route, so routes close to those limits may not be
able to enable WebSocket. Validation reflects the limits. They don't affect how many backends a rule can have.

The Envoy behavior this design relies on was tested on the pinned version; the data-plane tests pin it, so an Envoy
upgrade that changes it is caught.

## Observability

- **Connection level:** active sessions, session duration, close codes, denied handshakes, responses in flight.
- **Response level:** the existing `gen_ai.*` token usage and duration metrics, recorded once per response. There is a
  new `realtime` operation and a modality attribute for audio and image tokens.
- **Tracing:** one span per connection and a child span per response.
- **Access logs:** Envoy logs a connection as one upgraded request on each of its two listeners, so per-response usage
  appears in the proxy's logs and spans, not in Envoy access logs. A long session appears in Envoy access logs only
  when it ends.

## Operational concerns

- **Graceful drain.** On shutdown, the proxy stops accepting sessions, lets in-flight responses finish within a grace
  period (`drainGracePeriod`), then closes connections with a going-away status so clients reconnect elsewhere. This
  must happen while Envoy still forwards traffic. When the sidecar runs as a native sidecar, it is stopped only after
  Envoy, so drain has to be triggered by Envoy's shutdown (see [Open questions](#open-questions)). Rollouts disconnect
  active sessions, and clients are expected to reconnect.
- **Reconnects.** A reconnect is a new session and may land on another backend. For Responses WebSocket with
  `store=false`, `previous_response_id` from the earlier connection then fails. To avoid reconnect storms after a
  rollout, or when sessions that started together expire together, session lifetimes are jittered, retryable closes
  (going away) are distinguishable from policy closes, handshake `503`s can carry `Retry-After`, and clients are
  expected to back off with jitter.
- **Timeouts.** Envoy's idle timeouts reset quiet upgraded connections without a close frame. The proxy's pings keep
  them from firing on healthy sessions, and the proxy enforces `idleTimeout` itself, with a proper close. Route request
  timeouts don't end upgraded connections (tested), so a rule's default request timeout doesn't limit sessions.
- **Resource usage.** Each session holds two WebSocket connections and some state in the sidecar, which also serves HTTP
  traffic. Every limit will have a finite default, and pod memory is bounded by the session limits times the per-session
  limits, so operators size the sidecar accordingly. Sessions also share connection limits with HTTP traffic on the same
  backends. Scaling is horizontal, as for MCP.
- **Standalone mode.** `aigw run` runs the WebSocket Proxy. The built-in quota hook isn't available there, as
  `QuotaPolicy` isn't today; the external hook needs `aigw` support, as part of phase 2.

## Phasing

### Scope

| Phase       | Objective                                                                                                                                                                                                         | Outcome                                                                                                                                 |
| ----------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------- |
| **Phase 0** | WebSocket upgrades on routes without WebSocket get an immediate `400` on paths the gateway serves                                                                                                                 | Fast failure instead of a hang; small and independent                                                                                   |
| **Phase 1** | The WebSocket Proxy, inbound rules, loopback listener and upstream integration; the Realtime adapter; the session policy hook with the built-in `QuotaPolicy` implementation; metrics, tracing, drain, `aigw run` | Realtime WebSocket with per-response quota (where `QuotaPolicy` applies); delivered as a series of PRs                                  |
| **Phase 2** | The external session policy: gRPC API and configuration, reviewed as an API on its own                                                                                                                            | Deployments with their own billing or access control can enforce per response                                                           |
| **Phase 3** | Responses WebSocket: deferred upstream connect, model affinity, default lane only, per-response model authorization through the hook ([#2810] acceptance criteria)                                                | Responses over WebSocket; refused on model-authorized routes until the built-in policy is agreed, unless an external hook is configured |

The API that enables WebSocket routes is only exposed once quota enforcement is in, so the feature never ships in a
state where quotas can be bypassed (where `QuotaPolicy` applies).

### Deferred

Each of these is its own proposal or PR:

- Realtime transcription, first, once in-band model authorization and its accounting are settled;
- stored prompt templates;
- named lanes and `response.steer`;
- quota-aware routing at connect time and HTTP/2 upstreams;
- `llmRequestCosts` rate limiting;
- forwarding `fromMetadata` quota limits to the proxy, if the first implementation refuses such routes;
- browser clients;
- a per-message inspection and mutation hook (guardrails, redaction);
- protocol translation (for example Gemini Live);
- WebRTC/SIP and client secrets.

### Sequencing

Delivering one endpoint at a time, complete with its user-facing docs, follows how the maintainers have sequenced
earlier endpoint work ([#1594 comment][1594-comment]).

Realtime comes first because it's what we will implement (phases 0, 1 and 2). It is also the simpler first protocol:
it knows its model at the handshake, so it exercises the whole foundation (proxy, listeners, upstream integration and
per-response quota) without also needing deferred connects and per-message model authorization. Responses WebSocket
is then mostly a new adapter on that foundation. [#2810] asks for it, and a contributor has offered to work on it
there. Once the foundation and the hook are agreed, the Responses adapter can be built in parallel with the Realtime
one, and we'd welcome coordinating on it in #2810.

## Alternatives considered

- **Plain Envoy passthrough** (route the upgrade on the query-string model, inject credentials upstream). A small
  change that gives Realtime connectivity, but quota is charged once per connection and Responses WebSocket can't be
  routed. Rejected as the end state; if it ever shipped alone, it would have to refuse routes with quotas, so they
  aren't silently bypassed.
- **Parsing frames in ExtProc.** Fragile (masking, fragmentation, compression), adds a gRPC round trip per chunk on
  latency-sensitive audio, and still can't send protocol messages to the client.
- **Native C++ filter.** Same trade-off as in the MCP proposal: higher maintenance cost, slower iteration, fewer
  contributors.
- **Dynamic module** ([#90]). Viable, and not precluded: see
  [Why not use Envoy's native mechanisms](#why-not-use-envoys-native-mechanisms) for why the proxy comes first.
- **A separate route kind** (like `MCPRoute`). WebSocket endpoints serve the same models, backends, credentials and
  policies as the HTTP ones, so a field on `AIGatewayRoute` reuses all of it; MCP needed a separate kind because its
  backends and routing are different.
- **A standalone WebSocket gateway service.** Adds a component to deploy and scale. Running in the sidecar matches the
  MCP Proxy, and lets the proxy reuse the existing upstream ExtProc in-process.

## Open questions

- **Built-in authorization of in-band model choices.** This covers the Responses WebSocket model (phase 3), and the
  transcription model once transcription is supported. An external hook can authorize them, but the route's
  `SecurityPolicy` only runs at the handshake, and model access is often granted per caller, not per route. Options
  for the built-in path:
  - **Replay through the route's `SecurityPolicy`** (preferred). The proxy re-evaluates the route's policies for
    the chosen model, using the caller's handshake credentials. Per-caller model access then applies as on HTTP,
    including revocations since the handshake. Caveats:
    - the proxy holds the caller's credentials for the session, and the check must be reachable only by the proxy;
    - an expired credential fails the check, which makes token expiry take effect mid-session for in-band choices;
    - authorization based on the connection itself (client address, mTLS client certificate) can't be replayed from
      loopback;
    - replays must be excluded from request-count rate limits and marked in audit logs.

    The check would run on `CapabilitySelection`, which would then also carry in-band model choices.

  - **An optional model hint on the handshake**, checked by the `SecurityPolicy`, with later messages pinned to it.
    Simpler, but non-standard for clients.
  - **A route-level list of models.** Simplest, but a second allowlist that ignores per-caller access.

- **Drain trigger.** How does the proxy learn that Envoy has started draining, when the sidecar is terminated after
  Envoy? For example through Envoy's admin interface, or a hook in Envoy Gateway's shutdown sequence.
- **HTTP/2.** Is HTTP/1.1 upgrade enough for clients in phase 1, or is HTTP/2 extended CONNECT (RFC 8441) needed too?

## Testing

- Unit tests per protocol adapter against recorded event streams, including malformed and unknown events.
- Data-plane tests pinning the Envoy behavior the design relies on: upgrades with the AI ExtProc configured for
  WebSocket rules, the upstream ExtProc on upgrades, idle timeouts and pings, and retries on connect failure.
- e2e tests with a WebSocket mock upstream:
  - sessions: multiple sequential responses, server-started responses, parallel Realtime responses, long quiet
    sessions, a session outliving its rule's request timeout, graceful drain, and `modelNameOverride`;
  - refusals: transcription, session model or type changes, `prompt` references, malformed model or tool fields,
    unknown client events, `call_id` and `intent` handshakes and, in phase 3, `stream_id`, `response.steer` and a
    missing `model`;
  - tool types outside `allowedToolTypes` refused wherever they are declared, and the same when the external hook
    denies them;
  - ordering and limits: held events bounded, an audio append never overtaking a held commit, clear or configuration
    update, a correlation key that can't be added refused, `maxResponsesInFlight` and `maxSessionsPerCaller` enforced
    (with one caller holding sessions while others keep connecting), and a route with more routing rules than
    WebSocket allows rejected by validation;
  - accounting: quota exhaustion mid-connection for client-started and server-started responses; a disconnect,
    including during a long Responses response, settling responses in flight before the upstream is closed, with no
    double charge; provider-side tool calls counted and charged; hook failures; and a `QuotaPolicy` with `fromMetadata`
    either applying the per-caller limit or being refused, never the static limit;
  - limits and status: the handshake quota pre-check, the `503` at the per-pod session limit, session duration and
    idle timeouts (including with a response in flight), proxy-initiated closes settling responses, drain with a
    response in flight, `WebSocketAccepted` transitions and per-endpoint refusal, identity-header forgery, conflicting
    settings under `mergeGateways`, and connection duration limits not ending sessions;
  - client credentials never reaching the upstream, and an upgrade never captured by another route's WebSocket rule
    on the same Gateway.
- Regression tests: HTTP and SSE on the same paths are unaffected, and upgrades on routes without WebSocket get a
  `400` on endpoint paths.

[Realtime API]: https://platform.openai.com/docs/guides/realtime
[Responses WebSocket mode]: https://developers.openai.com/api/docs/guides/websocket-mode
[MCP Gateway]: ../006-mcp-gateway/proposal.md
[dynamic module]: https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/advanced/dynamic_modules
[#90]: https://github.com/theagentrouter/agent-router/issues/90
[#2810]: https://github.com/theagentrouter/agent-router/issues/2810
[#1594]: https://github.com/theagentrouter/agent-router/pull/1594
[1594-comment]: https://github.com/theagentrouter/agent-router/pull/1594#issuecomment-3607688418
