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

The [Model Context Protocol](https://modelcontextprotocol.io/) is how AI agents call tools: searching docs, querying a database, opening a ticket, and so on.

Until recently, every MCP connection started with a handshake. The client sent `initialize`, the server sent back a session ID, and every call after had to carry it. Lose it and you started over. Agent Router already packed upstream session details into an encrypted client token so any Agent Router replica could continue the conversation, but the handshake was still an extra step, and many MCP servers still kept their own in-memory sessions.

The **2026-07-28** revision takes that away. Each request carries what it needs and stands on its own.

**Agent Router now supports this stateless flow alongside the classic one you already use.** Keep existing agents where they are, build new ones on the simpler protocol, and run both on the same Gateway with the same policy and observability.

<!-- truncate -->

## Why sessions got in the way

The session model made sense when MCP was young. It gave client and server a place to agree on capabilities up front, and it worked fine for a single client talking to a single local server over `stdio`.

At production scale, across the community, people running remote MCP keep running into the same friction. **Session management** is the root of it. You pay for an `initialize` round trip before the first real tool call. You carry `Mcp-Session-Id` forever after. When that ID expires, lands on a process that never saw it, or disappears with a restart, the client has to reconnect and start over. Gateways end up tracking and encrypting session state. MCP servers that keep sessions in memory push you toward sticky routing or a shared store just so the next request finds the right MCP server replica.

That spills straight into **scalability**. Round-robin is the boring default for HTTP, but a process-local session breaks it: `initialize` hits one pod, the next `POST` hits another, and you get `404` / "session not found" before the agent lists a single tool. Sticky affinity hides the bug and creates a new one. Load piles onto the pods that already hold sessions, while new replicas sit idle. A Redis (or similar) session store can share state across instances, but that is more infrastructure, more latency, and another thing that has to stay up for tool traffic to work.

**Fault tolerance** suffers for the same reason. If an MCP server pod crashes or rolls during a deploy, every in-memory session on that pod is gone. Active agents see errors mid-conversation and have to re-handshake. You wanted another replica for resilience. Instead, the session model made every replica a single point of failure for the clients pinned to it.

That leftover friction was mostly on the MCP servers and in the handshake before useful work. If you have built a regular HTTP API, you already know the simpler shape. Send a request, get a response, done. That is what the new spec brings to MCP.

## What changed in 2026-07-28

The modern path drops protocol sessions entirely. Clients skip the `initialize` / `initialized` handshake and the `Mcp-Session-Id` header. `server/discover` is how a client asks what the server supports, as a one-shot call that leaves server-side state alone. Who you are travels on every call: protocol version, client info, and capabilities live in `_meta`, with mirrored `Mcp-Protocol-Version`, `Mcp-Method`, and `Mcp-Name` headers so a gateway can route, rate-limit, and audit from those headers alone. On Agent Router, tool names already look like `backend__tool`, so the header and the body name point at the same upstream.

If a request looks modern, the gateway takes the stateless path. If it looks classic, it takes the session path it already knows. Each request is handled for what it is.

![Session-anchored vs self-describing MCP requests](/img/blog/mcp-stateless-request-flow.png)

## Pair clients and backends by era

You can move at your own pace. MCP servers are **legacy** (classic sessions), **modern** (2026-07-28), or **dual-era** (both). Dual-era backends are the bridge: use them on classic routes today and on stateless routes tomorrow.

The rule is simple. Keep each `MCPRoute` in one era family. Pair a classic route with **legacy** and **dual-era** backends speaking the classic protocol. Pair a stateless route with **modern** and **dual-era** backends speaking 2026-07-28.

![Classic MCPRoute vs stateless MCPRoute era pairings](/img/blog/mcp-route-era-pairings.png)

Both routes live on the same Gateway. Point classic clients at the classic path and modern clients at the stateless path. Move a group when it is ready, and leave the rest where it is.

## What gets easier

For **agents**, the new flow is mostly less ceremony. They go straight to useful work on the first tool call, and they skip the "session expired, please reconnect" loop. Short-lived and serverless agents especially benefit: they can start, call a tool, and exit while treating each call as self-contained. `server/discover` is optional when you want capabilities up front, and every call stays free to land on any healthy Agent Router or MCP server replica.

For **operators**, the wins line up with the pain above. **Scalability** becomes ordinary again: any Agent Router replica and any MCP server replica can answer the next call behind plain round-robin balancing. **Session management** shrinks on the modern path to self-describing requests, and fan-out methods like `server/discover` and `tools/list` re-check backends per request when the caller's presented claims or route policy change. **Fault tolerance** improves because the next request after a pod crash or rollout simply goes to a healthy MCP server replica.

Mirrored `Mcp-*` headers also mean method- and tool-aware policy can sit with the rest of your HTTP edge controls, using the same header-based view the gateway already has.

## Try it

Agents still connect to your MCP route, for example `http://localhost:1975/mcp` with `aigw run`, or `https://<gateway>/mcp` in a cluster. With the new flow you discover, list tools, and call one. Most SDKs set the headers for you. The `curl` examples below are just so you can see the wire format.

```bash
MCP_URL="http://localhost:1975/mcp"
```

Ask what the route supports with `server/discover`:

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

List tools the same way, with `Mcp-Method: tools/list` and the same `_meta` block. Merged names keep the `backend__tool` prefix so a later call knows where to go. Cache hints (`ttlMs`, `cacheScope`) merge conservatively: the shortest TTL and the most restrictive scope win.

Then call a tool that actually appeared in that list. On the `/mcp` route below, that might look like `search-service__search`:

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

Each call is self-contained. Any healthy Agent Router replica can handle it. If a response is lost, retry only when the operation is safe to repeat, or rely on application-level deduplication for writes.

## What you configure

Nothing extra for the protocol itself. Keep each route's backends in the same era family, and give each style its own path.

A classic route (legacy servers, dual-era servers speaking classic, or both):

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

A stateless route for modern or dual-era backends on 2026-07-28:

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
    - name: search-service # add more; clients keep the same path
      kind: Backend
      group: gateway.envoyproxy.io
      path: "/mcp"
```

For a local try with both paths, point `aigw run` at a YAML config that declares both routes. The `--mcp-json` shortcut creates a single `/mcp` route; use the YAML form when you want `/mcp` and `/mcp/classic` together (see `internal/autoconfig/config.yaml.tmpl` for the pattern).

## At a glance

|                     | Classic (session)                       | Stateless (`2026-07-28`)                                 |
| ------------------- | --------------------------------------- | -------------------------------------------------------- |
| Start               | `initialize` + session ID               | `server/discover`                                        |
| Later calls         | Carry `Mcp-Session-Id`                  | Self-describing `_meta` + `Mcp-*` headers                |
| Session management  | Handshake, tokens, expiry, reconnect    | Self-describing requests on the modern path              |
| Scalability         | Sticky routing or a shared session store | Plain round-robin; any MCP server replica can answer     |
| Fault tolerance     | Pod loss drops in-memory sessions       | Next request goes to a healthy MCP server replica        |
| Allowed backends    | Legacy + dual-era                       | Modern + dual-era                                        |
| If something fails  | Reconnect and start over                | Retry an idempotent call, or dedupe writes in the app    |

## Wrapping up

Stateless MCP makes agent-to-tool traffic feel like the rest of your HTTP services: request in, response out, with each call free to land anywhere healthy. That is where the [2026-07-28 specification](https://modelcontextprotocol.io/specification) is pointed, and it is how you get simpler **session management**, ordinary **scalability**, and better **fault tolerance** for the MCP servers behind the gateway.

Agent Router gives you both options on the same Gateway. Keep classic routes running, add stateless routes when you are ready, and use dual-era backends as the bridge. Keep each `MCPRoute` era-clean, and move at your own pace.

Learn more in the [MCP Gateway docs](/docs/capabilities/mcp) and the [MCP specification](https://modelcontextprotocol.io/specification). If you try it, we'd love to hear how it goes. Open an issue or find us in the project community.
