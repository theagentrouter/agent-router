---
slug: stateless-mcp
date: 2026-12-20
title: "Stateless MCP: one gateway endpoint for every era"
authors: [hritik003, aish1331]
tags: [features, news]
og_subtitle: Agent Router now speaks the stateless 2026-07-28 MCP spec, alongside the classic flow you already use.
image: /img/og/blog/stateless-mcp.png
description: >-
  Agent Router now supports the stateless 2026-07-28 Model Context Protocol
  alongside the classic session-based flow. Use the pairing that matches your
  clients and backends. The gateway handles each one cleanly.
---

![Stateless MCP on Agent Router](/img/og/blog/stateless-mcp.png)

The [Model Context Protocol](https://modelcontextprotocol.io/) is how AI agents call tools for searching your docs, querying a database, opening a ticket, and so on.

Until recently, every MCP connection started with a handshake. The client sent `initialize`, the server sent back a session ID, and every call after had to carry it. Lose it and you started over. Agent Router kept the upstream session state in an encrypted ID itself, so any Agent Router replica could handle the next call, but renewing or re-establishing a session was still an extra step. Upstream MCP servers often still held their own in-memory sessions, so those backends still needed sticky routing or a shared session store.

The **2026-07-28** revision, shaped by the MCP working groups, takes that away. There is no session to create or keep. Each request carries everything it needs and stands on its own.

**Agent Router now supports this stateless flow as well as the classic one you already use.** You can keep existing agents and backends where they are, and build new ones on the simpler protocol on the same Gateway, with the same policy and observability around both.

<!-- truncate -->

## Why sessions became a production bottleneck

The session model made sense when MCP was young. It gave client and server a place to agree on capabilities up front, and it fit a single client talking to a single local server over `stdio`.

At gateway scale, with many agents, many backends, and many replicas, the same model starts to fight the way cloud-native systems are supposed to work. That is not just our experience. A growing set of operator writeups keep landing on the same bottlenecks:

- [Google's Transports Working Group post](https://developers.googleblog.com/scaling-ai-agent-infrastructure-with-the-mcp-stateless-updates/) frames sticky affinity, pod restarts that wipe in-memory sessions, and Redis (or similar) session stores as the tax of protocol-level sessions at cloud scale.
- [DigitalOcean's migration guide](https://www.digitalocean.com/community/conceptual-articles/migrate-mcp-server-beyond-sticky-sessions) shows the failure mode concretely: `initialize` lands on one replica, the next `POST` round-robins to another, and the client gets `404` / `Session terminated` before it can list a single tool. Sticky cookies help browsers more than agents, and they leave load uneven across pods.
- [Ben Greenberg's gateway-focused note](https://dev.to/bengreenberg/what-stateless-mcp-changes-for-gateways-74h) (looking at Agent Router's own design) points out that even when a gateway packs upstream session IDs into an encrypted client token, backends that still keep sessions force sticky upstream routing, and the handshake still fans out `initialize` before the first real tool call.
- Others, from [load-balancer / sticky-session explainers](https://bex.co/blog/2026/07/09/mcp-stateless-spec-freeze-load-balancers) to [Kuadrant's scaling guide](https://github.com/kuadrant/mcp-gateway/blob/main/docs/guides/scaling.md), draw the same line: classic `2025-11-25` traffic needs affinity or a shared session store before you scale replicas; `2026-07-28` traffic does not.

Put together, the recurring costs look like this:

- an extra round trip before the first real tool call
- a new kind of error when a session expired or landed on the wrong replica
- more for the gateway to do for tracking sessions and encrypting them, and more pressure to pin traffic to the right MCP server replica when that server kept session state in memory
- sticky routing or shared stores on the MCP server side so round-robin did not return "session not found"
- weak fault tolerance: if an MCP server pod crashed, in-memory sessions disappeared and active clients had to reconnect
- more to think about during upgrades to find out which clients and backends are on which version

Agent Router's classic path already avoided sticky routing across Agent Router replicas by packing per-backend session IDs into the encrypted client token. The remaining pain was often upstream: MCP servers that still required sessions, and the handshake cost before the first real tool call.

If you have built a regular HTTP API before, you already know the simpler alternative: send a request, get a response, done. That is what the new spec brings to MCP, and what you need if tool traffic is going to scale like the rest of your stack.

## What changed in 2026-07-28

Three changes make the flow simpler for clients, servers, and intermediaries:

- **No session.** The gateway does not create one and the client does not send one. `initialize` / `initialized` and `Mcp-Session-Id` are gone from the modern path.
- `server/discover` **replaces** `initialize`. One call asks "what do you support?" instead of a handshake that also set up state.
- **Identity travels with every request.** The protocol version, client name, and capabilities go in `_meta` and a few `Mcp-*` headers on each call, instead of being negotiated once and remembered.

Those headers matter for gateways especially. `Mcp-Protocol-Version`, `Mcp-Method`, and `Mcp-Name` (for tool, resource, or prompt targeting) are mirrored with the JSON-RPC body so proxies can **route, rate-limit, and audit without deep packet inspection**. On Agent Router, tool names already look like `backend__tool`, so `Mcp-Name` and the body name both point at the same upstream.

If a request carries those headers and the `_meta` block, the gateway handles it on the stateless path. If it carries a session ID and the classic `initialize` shape, it follows the familiar session path. Each request is handled for what it is.

![Session-anchored vs self-describing MCP requests](/img/blog/mcp-stateless-request-flow.png)

## Pair your clients and backends by era. Dual-era fits either

You do not have to move everything at once. MCP servers fall into three buckets:

| Backend kind | Speaks classic (session) | Speaks 2026-07-28 (stateless) |
| ------------ | ------------------------ | ----------------------------- |
| **Legacy**   | Yes                      | No                            |
| **Modern**   | No                       | Yes                           |
| **Dual-era** | Yes                      | Yes                           |

The rule for Agent Router is simple: **keep each `MCPRoute`'s backends in the same era family.**

- A **classic** route may reference **legacy** backends, **dual-era** backends (speaking the classic protocol), or both.
- A **stateless** route may reference **modern** backends, **dual-era** backends (speaking 2026-07-28), or both.
- Do **not** put a modern-only backend on a classic route, or a legacy-only backend on a stateless route.

Dual-era backends are the bridge. Use them with classic routes today and with stateless routes tomorrow, or run both routes side by side while you roll things out.

![Classic MCPRoute vs stateless MCPRoute era pairings](/img/blog/mcp-route-era-pairings.png)

**On the classic, session-based flow**

- An `MCPRoute` whose backends are **legacy**, or **legacy + dual-era**
- Existing agents keep working exactly as they do today

**On the new stateless flow (2026-07-28)**

- An `MCPRoute` whose backends are **modern**, or **modern + dual-era**
- New agents skip the handshake and each call stands alone

Both routes live on the same Gateway. Point classic clients at the classic path and modern clients at the stateless path. Move a group of clients and their backends when they are ready. Leave the rest on the classic flow for now.

## What you get from this

**If you build agents**, the new flow is simply less to manage:

- No handshake before your first tool call
- No "session expired, please reconnect" to handle
- Simpler clients, especially for short-lived or serverless agents that start and exit quickly
- Optional `server/discover` when you want capabilities up front. It does not pin you to a replica

**If you run the gateway or the MCP servers behind it**, there is less to operate on the new flow:

- Any Agent Router replica can handle any stateless request. There is no gateway session store to share
- Any MCP server replica can answer the next call too. No sticky routing to a particular backend pod, and no Redis session store just to keep MCP sessions alive
- Better fault tolerance: if an MCP server pod crashes, there is no in-memory session to lose. The next request goes to a healthy replica
- Horizontal scale gets boring again. Add or remove MCP server replicas behind ordinary round-robin load balancing
- No session tokens to rotate or let expire on the modern path
- Fan-out (`server/discover`, `tools/list`, and the other list methods) re-evaluates backends **per request**, so a revoked token stops seeing a backend on the next call instead of waiting for a session to die
- Classic and stateless traffic share the same Gateway and the same dashboards, so you can roll out gradually and keep an eye on both

**If you secure and observe the edge**, mirrored `Mcp-*` headers mean method- and tool-aware policy can sit where the rest of your HTTP policy already lives, without parsing every JSON-RPC body at the gateway layer.

## Try it on your MCP route

Your agents still connect to your MCP route, for example `http://localhost:1975/mcp` with `aigw run`, or `https://<gateway>/mcp` in a cluster.

With the new flow, a client does three things: ask what the server supports, list the available tools, and call one. There is no session header and no step before the first one.

You don't need to hand-write these headers in regular code. Most MCP SDKs will set them for you. The examples below use `curl` so you can see what goes over the wire.

Set the endpoint for your stateless route once:

```bash
MCP_URL="http://localhost:1975/mcp"
```

### 1. Ask what the server supports

This replaces the classic `initialize` call. The `_meta` block just tells the server who you are and which protocol version you speak.

```bash
curl -s "$MCP_URL" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json" \
  -H "Mcp-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: server/discover" \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "server/discover",
    "params": {
      "_meta": {
        "io.modelcontextprotocol/protocolVersion": "2026-07-28",
        "io.modelcontextprotocol/clientInfo": {
          "name": "demo-agent",
          "version": "1.0.0"
        },
        "io.modelcontextprotocol/clientCapabilities": {}
      }
    }
  }'
```

The gateway replies with the protocol versions and capabilities available on that route, typically by discovering each selected backend and merging the answers.

### 2. List the available tools

Same pattern, different method. You are asking "what tools can I call?", again with your identity in `_meta` so the gateway doesn't need to remember it from the previous step.

```bash
curl -s "$MCP_URL" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json" \
  -H "Mcp-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: tools/list" \
  -d '{
    "jsonrpc": "2.0",
    "id": 2,
    "method": "tools/list",
    "params": {
      "_meta": {
        "io.modelcontextprotocol/protocolVersion": "2026-07-28",
        "io.modelcontextprotocol/clientInfo": {
          "name": "demo-agent",
          "version": "1.0.0"
        },
        "io.modelcontextprotocol/clientCapabilities": {}
      }
    }
  }'
```

Merged tool names keep the `backend__tool` prefix so a later `tools/call` knows where to go. Cache hints from the new spec (`ttlMs`, `cacheScope`) merge conservatively: the shortest TTL and the most restrictive scope win.

### 3. Call a tool

Pick a tool from the list you just got. Names like `search-service__search` tell the gateway which backend should handle the call. On the stateless path that name also appears in the `Mcp-Name` header, so the gateway can route it without opening the body.

```bash
curl -s "$MCP_URL" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json" \
  -H "Mcp-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: tools/call" \
  -H "Mcp-Name: search-service__search" \
  -d '{
    "jsonrpc": "2.0",
    "id": 3,
    "method": "tools/call",
    "params": {
      "name": "search-service__search",
      "arguments": {
        "q": "otters"
      },
      "_meta": {
        "io.modelcontextprotocol/protocolVersion": "2026-07-28",
        "io.modelcontextprotocol/clientInfo": {
          "name": "demo-agent",
          "version": "1.0.0"
        },
        "io.modelcontextprotocol/clientCapabilities": {}
      }
    }
  }'
```

Each call above is self-contained. Send any one of them to any healthy Agent Router replica and it works. Use a tool name that actually appears in your `tools/list` response for the same route.

## How the gateway handles it

You don't flip a switch to turn on stateless MCP. You don't reconfigure an existing classic route.

For each request the gateway looks at what actually arrived:

- A new-style request (`Mcp-Protocol-Version: 2026-07-28`, `Mcp-Method`, and the `_meta` block) follows the stateless path.
- A classic request (`Mcp-Session-Id` and `initialize`) follows the session path it already knows.

Under the classic path, Agent Router still packs per-backend session IDs into its encrypted client-facing session so any Agent Router replica can continue the conversation. Under the modern path, that scaffolding is unnecessary: route comes from the request, the target backend comes from the namespaced tool name, capabilities come from `server/discover`, and identity comes from the bearer token on the call.

Each `MCPRoute` serves the era it was set up for. Keep your classic routes running. Add stateless routes where you are ready. Both sit on the same Gateway, behind the same policy.

## What you configure

Nothing extra for the protocol itself. Just keep each route's backends in the same era family.

A classic route might look like this (legacy servers, dual-era servers speaking classic, or both):

```yaml
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: mcp-route-classic
  namespace: default
spec:
  parentRefs:
    - name: aigw-run
      kind: Gateway
      group: gateway.networking.k8s.io
  # pick whatever path fits your Gateway; it just needs to match the
  # MCPRoute you create (e.g. /mcp/classic below)
  path: "/mcp/classic"
  backendRefs:
    - name: github # classic MCP server
      kind: Backend
      group: gateway.envoyproxy.io
      path: "/mcp/readonly"
    - name: internal-tools # classic or dual-era, speaking the classic protocol
      kind: Backend
      group: gateway.envoyproxy.io
      path: "/mcp"
```

A stateless route follows the same shape, pointing at modern or dual-era backends that speak 2026-07-28. Give it its own path so each style has a clear address:

```yaml
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: mcp-route-stateless
  namespace: default
spec:
  parentRefs:
    - name: aigw-run
      kind: Gateway
      group: gateway.networking.k8s.io
  # a second path for the new style; keep the classic one above
  path: "/mcp"
  backendRefs:
    - name: context7 # modern or dual-era server
      kind: Backend
      group: gateway.envoyproxy.io
      path: "/mcp"
    - name: search-service # add more without touching clients
      kind: Backend
      group: gateway.envoyproxy.io
      path: "/mcp"
```

For a quick local try with both paths, use a config file that declares the two routes explicitly. The `aigw run --mcp-json` shortcut is handy for a single route, but it only creates `/mcp`. To keep classic traffic on `/mcp/classic` and new traffic on `/mcp`, point `aigw run` at a YAML config containing both `MCPRoute`s above (see `internal/autoconfig/config.yaml.tmpl` in the repo for the pattern).

Point classic clients at the classic path and stateless clients at the stateless path. Both live on the same Gateway.

## Before and after at a glance

|                     | Session-based (classic)                   | Stateless (`2026-07-28`) on Agent Router                     |
| ------------------- | ----------------------------------------- | ------------------------------------------------------------ |
| How you start       | `initialize` and get a session ID         | `server/discover` (no session)                               |
| What follows        | Include `Mcp-Session-Id` each time        | No session header                                            |
| Who you are         | Agreed once, remembered                   | Sent on every request in `_meta` and headers                 |
| Gateway work        | Track and route sessions                  | Route each request on its own                                |
| Backend set         | Fixed for the life of the session         | Re-evaluated per request                                     |
| Routing at the edge | Often needs body inspection               | `Mcp-Method` / `Mcp-Name` headers                            |
| MCP server scale    | Sticky sessions or a shared session store | Plain round-robin; any replica can answer                    |
| Running both styles | Each style has its own route              | Both routes live on the same Gateway, same observability     |
| Allowed backends    | Legacy + dual-era                         | Modern + dual-era                                            |
| If something fails  | Session lost; reconnect and start over    | Retry an idempotent call, or use app-level dedupe for writes |

## Wrapping up

Stateless MCP makes agent-to-tool traffic feel like the rest of your HTTP services: request in, response out, no sticky state in between. That is the direction the wider ecosystem is moving, from the [2026-07-28 specification](https://modelcontextprotocol.io/specification) through cloud providers documenting how to [scale agent infrastructure without sessions](https://developers.googleblog.com/scaling-ai-agent-infrastructure-with-the-mcp-stateless-updates/).

Agent Router now gives you both options on the same Gateway. Keep what you have on the classic flow, build new agents on 2026-07-28 starting with `server/discover`, and use dual-era backends wherever you want a smooth path between the two. Keep each `MCPRoute` era-clean (legacy + dual-era on one path, modern + dual-era on the other) and adopt the new flow at your own pace.

Learn more in the [MCP Gateway docs](/docs/capabilities/mcp) and the [MCP specification](https://modelcontextprotocol.io/specification). If you try it, we'd love to hear how it goes. Open an issue or find us in the project community.
