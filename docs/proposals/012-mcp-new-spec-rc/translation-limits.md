# MCP protocol translation limits

Use [protocol translation](session-profiles.md#select-translation-on-an-mcproute) when a client and its backends speak different MCP versions. The direction in `MCPRoute.spec.protocolTranslation` runs from client to backend. Translation is off by default. Same-era clients keep the native path.

This guide covers the opt-in implementation of [Phase 2](proposal.md#phase-24-deferred-documented-for-architectural-context). Check that your CRDs, controller and proxy support the fields before rollout.

For a complete OAuth-protected Auto route and checks for both clients, see the [rollout guide](translation-rollout.md).

## Choose a direction

[`Auto`](session-profiles.md#detect-the-backend-protocol) selects the appropriate column below when the client and all selected backends use different protocol eras. It requires one era across the selected backends. With OAuth, enable `translationCallbacks` for interactive calls and `translationSubscriptions` for notifications. Both switches work independently in either direction.

| Client operation                                | `LegacyToModern`                                                                                                                           | `ModernToLegacy`                                                                                                                        |
| ----------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ | --------------------------------------------------------------------------------------------------------------------------------------- |
| Establish capabilities                          | The legacy client sends `initialize`. Agent Router discovers `2026-07-28` backends with `server/discover` and issues a gateway session ID. | The `2026-07-28` client sends `server/discover`. Agent Router initializes approved legacy backends and keeps their session IDs private. |
| List tools, resources, templates and prompts    | `tools/list`, `resources/list`, `resources/templates/list` and `prompts/list` aggregate backend pages.                                     | Same four methods. Each backend walk stays on one legacy session.                                                                       |
| Invoke a tool, read a resource or get a prompt  | `tools/call`, `resources/read` and `prompts/get` return a legacy result or error.                                                          | The same methods return a modern result or error.                                                                                       |
| Complete a prompt argument or resource template | `completion/complete` uses the gateway name or URI.                                                                                        | Same method and naming rules.                                                                                                           |
| Request input during a call                     | With callbacks enabled, the original POST carries server requests over SSE.                                                                | With callbacks enabled, the client receives `input_required` and answers in a new POST.                                                 |
| Receive list changes or resource updates        | With subscriptions enabled, open a GET and use `resources/subscribe` and `resources/unsubscribe`.                                          | With subscriptions enabled, send `subscriptions/listen` and read its SSE response.                                                      |

For legacy clients, check the version returned by `initialize`. The gateway negotiates no lower than `2025-06-18`. Callback negotiation recognizes `2025-06-18` and `2025-11-25`.

Choose one backend era per route. Pin every backend to `2026-07-28` for `LegacyToModern`. For `ModernToLegacy`, pin each backend to `2025-06-18` or `2025-11-25` and [approve every binding](session-profiles.md#prepare-a-revision). A legacy backend must negotiate its configured version. The gateway does not switch directions and replay a failed operation.

On the modern side, each request carries its own protocol metadata. Agent Router supplies `_meta` and MCP headers for a legacy caller. A modern caller must keep `Mcp-Protocol-Version` and `Mcp-Method` consistent with the body. For `tools/call`, `prompts/get` and `resources/read`, `Mcp-Name` mirrors the name or URI.

Use the names and URIs returned by the gateway. For example, if `tools/list` returns `b__echo`, pass `b__echo` to `tools/call`. Omit `cursor` on list requests. The gateway follows up to 32 pages per backend and returns no client cursor. If one backend fails, the aggregate can still contain results from other backends. Verify backend health before treating a missing entry as a deletion.

## Cancellation and progress

**A lost reply leaves the outcome of a tool call uncertain.** Check the effect at the backend before repeating a call that changes state. The gateway can stop waiting even if the backend has already performed the action.

| Client | How to stop work                                                                                          | What the gateway can cancel                                                                                                                                                                             |
| ------ | --------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Legacy | Send `notifications/cancelled` on the same session with the original `requestId`. Preserve its JSON type. | A matching interactive call or pending resource subscription on that replica. An accepted notification does not guarantee cancellation of an ordinary single-round call.                                |
| Legacy | Unsubscribe the URI, close the notification GET or delete the session.                                    | Unsubscribe removes one interest. Closing GET releases its streams. Session DELETE also cancels matching interactive calls.                                                                             |
| Modern | Close the HTTP response stream for the active request.                                                    | The gateway can stop that exchange or subscription group. A separate cancellation POST cannot target it by JSON-RPC ID. After `input_required` the response has already ended. Abandoned state expires. |

Neither direction relays `notifications/progress` end to end. For a modern client, the gateway removes `_meta.progressToken` before sending the legacy request. A legacy client's token can reach a modern backend. The gateway returns the matching result or error and skips intermediate progress events. Callback IDs and subscription IDs cannot substitute for progress tokens. Silence does not imply failure. Progress cannot extend the gateway's deadlines.

## Timeouts and session lifetime

Client, proxy and backend deadlines can expire independently. The gateway does not translate a client timeout into an equivalent timeout on every upstream request. These are implementation limits. Earlier cancellation, token expiry or transport timeouts can shorten them.

| Operation                | Limit and scope                                                                                                                                                                                                                  |
| ------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Modern backend discovery | A live discovery probe has 5 seconds.                                                                                                                                                                                            |
| Legacy session setup     | The gateway allows 10 seconds to acquire a session, including up to 5 seconds for a new handshake. Each modern discovery or list request shares one 10-second budget across all legacy backends and pages.                       |
| Legacy session reuse     | The pool retires idle sessions after one minute. The lifetime is at most 15 minutes, bounded by the approved remote lifetime and token expiry. A dedicated legacy subscription session also has this lifetime limit.             |
| Interactive call         | At most two minutes across all input rounds. A reply does not restart the timer.                                                                                                                                                 |
| Subscription setup       | A modern client's group has 10 seconds to open. For a legacy client each upstream listen has 10 seconds to acknowledge. For legacy clients on Auto routes this includes the fresh discovery probe. These timers end after setup. |

The gateway removes the total request timeout and retry policy from the client-facing Envoy route for a translated subscription. The downstream idle timeout remains in effect. Keep-alives do not extend credentials or session leases. Ordinary calls keep their route timeouts.

## Interactive calls

[Enable callbacks](session-profiles.md#enable-interactive-calls) for `tools/call`, `resources/read` and `prompts/get`. The client must advertise the requested capability. Supported requests are `roots/list` with file URIs, `elicitation/create` with a flat form and basic `sampling/createMessage`. URL elicitation, sampling with tools, task execution and state-only retries are unsupported.

- **Legacy client.** Advertise capabilities during initialization and accept `text/event-stream` on the call POST. Answer each server request by a separate POST on that session. The gateway collects the answers and uses Multi Round-Trip Requests (MRTR) to continue the operation on the modern backend. A modern backend may request up to eight inputs per round.
- **Modern client.** The gateway holds the original legacy exchange open and returns one question per round. Repeat the method with a fresh JSON-RPC ID, the latest `requestState` and matching `inputResponses`. Preserve the original parameter values, including their JSON encoding and `_meta`. The gateway rechecks authorization on each POST and consumes each accepted state once.

Both directions allow up to ten rounds. See the [per-round size limits](session-profiles.md#enable-interactive-calls). Keep the same verified identity, claims, forwarded headers and gateway replica throughout. A changed route, restart or different replica can invalidate the exchange. An authorized single-round call can still run without a reusable identity and fail later if the backend asks for input.

## Subscriptions and recovery

[Enable subscriptions](session-profiles.md#enable-subscriptions) separately from callbacks. Both features require route OAuth and verified `iss`, `tid`, `sub` and `exp` claims. For list changes and resource updates the gateway applies backend selection, authorization and capability checks. An upstream setup failure on a required target aborts the group before acknowledgement.

- **Legacy client.** Open one SSE GET per session. Send URI changes to the same replica with the same session ID, claims and forwarded headers. The gateway combines list interests into one stream per backend and opens a separate stream for each subscribed URI. If a URI stream ends unexpectedly, the gateway closes the GET so the client can reconnect.
- **Modern client.** Request up to 64 distinct gateway resource URIs per `subscriptions/listen`. The encoded acknowledgement, including the ID and URIs, must fit in 64 KiB. Read `notifications/subscriptions/acknowledged` to see which interests were accepted. One GET to a legacy backend can serve multiple URIs. If a backend issues no session ID, the gateway skips it for list changes and fails setup if a URI explicitly targets it.

Each proxy process allows up to four live upstream subscription streams per principal, 16 per route and 64 overall. A single client stream may consume several slots. Idle legacy GET registrations waiting for a URI have separate limits of the same size. Discovery does not reserve capacity.

For a legacy client, the gateway omits `listChanged` flags at initialization if more than four backends would need list streams. With exactly four, it also omits them when it advertises `resources.subscribe`, leaving room for a URI. The gateway omits `resources.subscribe` if more than four backends offer resource subscriptions.

For a modern client, count distinct backends targeted by URI, then add any other eligible list sources. Five URIs on one backend can fit in one slot. URIs on five different backends exceed the four-slot limit. A list request can span five configured backends if only one provides the requested events.

A slow reader can lose its stream if the event queue fills. A clean end to one legacy backend's GET can leave other sources running. There is no event replay or cross-replica handoff. After a disconnect, open a fresh stream, restore subscriptions and refresh the affected lists or resources. Omit `Last-Event-ID` on a translated GET. Updates during the gap may have been lost.

## Troubleshooting

Inspect the JSON-RPC body as well as HTTP status. A legacy POST can return HTTP 200 with an error.

| Symptom                                                 | What to check                                                                                                                                                                                                                                           |
| ------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| HTTP 503 on modern requests                             | Check [binding approvals](session-profiles.md#rotate-or-withdraw) for every legacy backend. A missing binding disables the whole route for modern clients. A capacity refusal carries `Retry-After: 1`. Check session and stream usage before retrying. |
| HTTP 400 on a continuation                              | Check the replica, original parameters, current state, answers, fresh ID and token lifetime. Avoid restarting the original tool without checking its outcome.                                                                                           |
| HTTP 403 on a legacy resource subscription              | Check authorization for the original `resources/subscribe` and the generated `subscriptions/listen`. A successful GET alone grants no URI access.                                                                                                       |
| HTTP 406 or 409 on a legacy GET                         | Explicitly accept `text/event-stream`. Close any existing GET for the same session before reconnecting.                                                                                                                                                 |
| HTTP 429 on a legacy GET or HTTP 503 on a modern listen | Reduce simultaneous streams or backend fan-out. Check the principal, route and process limits.                                                                                                                                                          |
| HTTP 502 during subscription setup                      | For a legacy backend, check its session ID and GET response. For a modern backend, check that it acknowledged the requested URI.                                                                                                                        |
| `no matching notification stream`                       | Verify that the GET is live on the replica handling the POST. Check the identity, route revision and forwarded headers.                                                                                                                                 |

Before downgrading, drain translated traffic, disable both optional features and follow the [binding withdrawal procedure](session-profiles.md#rotate-or-withdraw). Remove the direction and backend versions together.
