---
slug: stateless-mcp
date: 2026-12-20
title: "Stateless MCP: one gateway endpoint for every era"
authors: [hritik003]
tags: [features, news]
og_subtitle: Agent Router now speaks the stateless 2026-07-28 MCP spec — alongside the classic flow you already use.
image: /img/og/blog/mcp-in-envoy-ai-gateway.png
description: >-
  Agent Router now supports the stateless 2026-07-28 Model Context Protocol
  alongside the classic session-based flow. Use the pairing that matches your
  clients and backends — the gateway handles each one cleanly.
---

![Stateless MCP on Agent Router](/img/og/blog/mcp-in-envoy-ai-gateway.png)

The [Model Context Protocol](https://modelcontextprotocol.io/) is how AI agents call tools for searching your docs, querying a database, opening a ticket, and so on.

Until recently, every MCP connection started with a handshake. The client sent `initialize`, the server sent back a session ID, and every call after had to carry it. Lose it and you started over. The gateway kept the upstream session state in the encrypted ID itself, so any replica could handle the next call, but renewing or re-establishing a session was still an extra step.

The new version of the spec, **2026-07-28**, takes that away. There is no session to create or keep. Each request carries everything it needs and stands on its own.

**Agent Router now supports this stateless flow as well as the classic one you already use.** You can keep existing agents and backends where they are, and build new ones on the simpler protocol on the same Gateway, with the same policy and observability around both.

<!-- truncate -->

## Sessions were useful until they got in the way

The session model made sense when MCP was young. It gave client and server a place to agree on capabilities up front.

In practice it also meant:

- an extra round trip before the first real tool call
- a new kind of error when a session expired
- more for the gateway to do for tracking sessions, encrypting them, routing them to the right replica
- more to think about during upgrades to find out which clients and backends are on which version?

If you have built a regular HTTP API before, you already know the simpler alternative: send a request, get a response, done. That is what the new spec brings to MCP.

## What changed in 2026-07-28

Three small changes make the flow simpler:

- **No session.** The gateway does not create one and the client does not send one.
- `server/discover` **replaces** `initialize`. One call asks "what do you support?" instead of a handshake that also set up state.
- **Identity travels with every request.** The protocol version, client name, and capabilities go in `_meta` and a few `Mcp-*` headers on each call, instead of being negotiated once and remembered.

If a request carries those headers and the `_meta` block, the gateway handles it on the stateless path. If it carries a session ID and the classic `initialize` shape, it follows the familiar session path. Each request is handled for what it is.

## Pair your clients and backends by era — dual-era fits either

If you are moving to stateless, you don't have to move everything at once. Backends that speak both dialects — often called dual-era, work naturally with either style. That gives you two clean pairings to build on:

**On the classic, session-based flow**

- An MCPRoute whose backends are **legacy**
- Or an MCPRoute whose backends are **dual-era** (speaking the classic protocol)

Your existing agents keep working exactly as they do today.

**On the new stateless flow (2026-07-28)**

- An MCPRoute whose backends are **modern**
- Or an MCPRoute whose backends are **dual-era** (speaking the stateless protocol)

Your new agents skip the handshake and each call stands alone.

Dual-era backends are handy because they speak both. Use them with classic routes today and with stateless routes tomorrow or run both side by side while you roll things out.

You get to choose the rollout. Move a group of clients and their backends to the new flow when they are ready. Leave the rest on the classic flow for now. Both live on the same Gateway.

## What you get from this

**If you build agents**, the new flow is simply less to manage:

- No handshake before your first tool call
- No "session expired, please reconnect" to handle
- Simpler clients, especially for short-lived or serverless agents that start and exit quickly

**If you run the gateway**, there is less to operate on the new flow:

- Any replica can handle any stateless request — no sticky routing, no session store
- No session tokens to rotate or let expire
- Classic and stateless traffic share the same Gateway and the same dashboards, so you can roll out gradually and keep an eye on both

## Try it on your MCP route

Your agents still connect to your MCP route — for example `http://localhost:1975/mcp` with `aigw run`, or `https://<gateway>/mcp` in a cluster.

With the new flow, a client does three things: ask what the server supports, list the available tools, and call one. There is no session header and no step before the first one.

You don't need to hand-write these headers in regular code — most MCP SDKs will set them for you. The examples below use `curl` so you can see what goes over the wire.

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

The gateway replies with the protocol versions and capabilities available on that route.

### 2. List the available tools

Same pattern, different method. You are asking "what tools can I call?" — again with your identity in `_meta` so the gateway doesn't need to remember it from the previous step.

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

### 3. Call a tool

Tool names like `github__pull_request_read` tell the gateway which backend should handle the call. On the stateless path that name also appears in the `Mcp-Name` header, so the gateway can route it without opening the body.

```bash
curl -s "$MCP_URL" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json" \
  -H "Mcp-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: tools/call" \
  -H "Mcp-Name: github__pull_request_read" \
  -d '{
    "jsonrpc": "2.0",
    "id": 3,
    "method": "tools/call",
    "params": {
      "name": "github__pull_request_read",
      "arguments": {
        "method": "get",
        "owner": "envoyproxy",
        "repo": "ai-gateway",
        "pullNumber": 1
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

Each call above is self-contained. Send any one of them to any healthy gateway replica and it works.

## How the gateway handles it

You don't flip a switch to turn on stateless MCP. You don't reconfigure an existing classic route.

For each request the gateway looks at what actually arrived:

- A new-style request — `Mcp-Protocol-Version: 2026-07-28`, `Mcp-Method`, and the `_meta` block — follows the stateless path.
- A classic request — `Mcp-Session-Id` and `initialize` — follows the session path it already knows.

Each `MCPRoute` serves the era it was set up for, and a route that points at dual-era backends works with the protocol those backends speak. Keep your classic routes running. Add stateless routes where you are ready. Both sit on the same Gateway, behind the same policy.

## What you configure

Nothing extra for the protocol itself — just keep each route's backends in the same era family.

A classic route might look like this:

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
  # pick whatever path fits your Gateway — it just needs to match the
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
  # a second path for the new style — keep the classic one above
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

For a quick local try with both paths, use a config file that declares the two routes explicitly. The `aigw run --mcp-json` shortcut is handy for a single route, but it only creates `/mcp` — to keep classic traffic on `/mcp/classic` and new traffic on `/mcp`, point `aigw run` at a YAML config containing both `MCPRoute`s above (see `internal/autoconfig/config.yaml.tmpl` in the repo for the pattern).

Point classic clients at the classic path and stateless clients at the stateless path — both on the same Gateway.

## Before and after at a glance

|                     | Session-based (classic)                 | Stateless (`2026-07-28`) on Agent Router                 |
| ------------------- | --------------------------------------- | -------------------------------------------------------- |
| How you start       | `initialize` and get a session ID       | `server/discover` — no session                           |
| What follows        | Include `Mcp-Session-Id` each time      | No session header                                        |
| Who you are         | Agreed once, remembered                 | Sent on every request in `_meta` and headers             |
| Gateway work        | Track and route sessions                | Route each request on its own                            |
| Running both styles | Each style has its own route            | Both routes live on the same Gateway, same observability |
| If something fails  | Session lost — reconnect and start over | Retry the single request                                 |

## Wrapping up

Stateless MCP makes agent-to-tool traffic feel like the rest of your HTTP services: request in, response out, no sticky state in between.

Agent Router now gives you both options on the same Gateway. Keep what you have on the classic flow, build new agents on 2026-07-28 starting with `server/discover`, and use dual-era backends wherever you want a smooth path between the two. Adopt it at your own pace — the gateway keeps each pairing clean and simple along the way.

Learn more in the [MCP Gateway docs](/docs/capabilities/mcp) and the [MCP specification](https://modelcontextprotocol.io/specification). If you try it, we'd love to hear how it goes — open an issue or find us in the project community.
