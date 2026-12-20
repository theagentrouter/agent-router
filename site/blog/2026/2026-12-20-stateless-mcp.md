---
slug: stateless-mcp
date: 2026-12-20
title: "Stateless MCP: one gateway endpoint for every era"
authors: [hritik003]
tags: [features, news]
og_subtitle: Agent Router speaks the 2026-07-28 MCP specification — and makes every mix of modern and legacy just work on the same route.
image: /img/og/blog/mcp-in-envoy-ai-gateway.png
description: >-
  Agent Router now supports the stateless 2026-07-28 Model Context Protocol.
  One MCPRoute handles every combination of modern and legacy clients and backends —
  the gateway classifies each request so you do not have to coordinate eras.
---

![Stateless MCP on Agent Router](/img/og/blog/mcp-in-envoy-ai-gateway.png)

The [Model Context Protocol](https://modelcontextprotocol.io/) is how AI agents call tools.
For a long time that meant a handshake, a session ID, and a sticky conversation — lose the session, start over.

The **2026-07-28** MCP specification removes that ceremony. No `initialize` dance, no `Mcp-Session-Id`, no teardown.
Each request carries what it needs and stands alone.

**Agent Router now speaks that protocol — on the same MCP endpoint you already run — and makes the era disappear for everyone behind the gateway.**

<!-- truncate -->

## The real win: you stop coordinating eras

Shipping a new protocol revision is normally a migration project. You version the endpoint, dual-publish backends, flag-gate clients, and pray the matrix holds during rollout.

Agent Router collapses that matrix to one route.

A single `MCPRoute` at `/mcp` accepts **legacy and modern clients at the same time**, fans out to **legacy and modern backends at the same time**, and classifies **each request on its own** — from its `Mcp-Protocol-Version`, `Mcp-Method`, `_meta`, and session headers. There is no route-level toggle to "enable stateless," no second path to publish, and no requirement that a client and its backend agree on an era.

> Upgrade clients when you want. Upgrade backends when you want. The gateway handles the combinations in between.

## One MCPRoute, every combination

This is what that looks like in practice. All four cells below work against the same gateway path:

| Client → Gateway | Gateway → Backend | What the gateway does |
| --- | --- | --- |
| **Legacy** (session-based) | **Legacy** backend | Classic session path — unchanged |
| **Legacy** client | **Modern / dual-era** backend | Gateway terminates the session and forwards a backend-compatible request |
| **Modern** (`2026-07-28`, stateless) client | **Legacy** backend | Gateway forwards a self-contained request; no session is minted or expected in return |
| **Modern** client | **Modern / dual-era** backend | Pure stateless path — `server/discover` → `tools/list` → `tools/call`, no session header |

You do not need to know which backends have moved. You do not need to keep a compatibility table. Point every agent — old and new — at the same `/mcp` endpoint and let the gateway route each request for what it actually is.

That is the product promise: **Agent Router is the era-agnostic control plane for MCP.** It is the one place where modern, dual-era, and legacy all meet and just work.

## What "stateless" means here

In the older revisions, client and server negotiated a session up front and kept it alive.

In `2026-07-28`:

- There is **no protocol session** between client and gateway
- Capability discovery uses **`server/discover`** instead of `initialize`
- Version, client identity, and capabilities travel on **every request** (`_meta` + `Mcp-*` headers)
- Tool calls, list calls, and prompts are ordinary request/response exchanges

If you have built HTTP APIs before, this will feel familiar: send a request, get a response, done. Nothing to pin, reconnect, or clean up.

## Why that helps

For agent builders:

- Less setup before the first useful tool call — no handshake round-trip
- No "session expired, please reconnect" class of failures
- Simpler clients, especially short-lived or serverless agents

For operators running Agent Router:

- Any replica can handle any modern request — no sticky state, no session store
- No affinity rules, no session-token lifecycle to operate
- Incremental rollout: modern and legacy traffic share the same route, same Gateway, same observability

## Same endpoint, modern conversation

Your agents still connect to the MCP path on the gateway — for example `http://localhost:1975/mcp` with `aigw run`, or `https://<gateway>/mcp` in the cluster.

What changes is the shape of each call. A modern client:

1. Discovers what the server supports
2. Lists tools (or resources / prompts)
3. Calls a tool

No session header. No prior handshake. And crucially — legacy clients hitting the same path in the same second are unaffected.

### 1. Discover

```bash
curl -s http://localhost:1975/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json' \
  -H 'Mcp-Protocol-Version: 2026-07-28' \
  -H 'Mcp-Method: server/discover' \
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

The gateway answers with the protocol versions and capabilities available on that route.
That single call replaces the old `initialize` handshake.

### 2. List tools

```bash
curl -s http://localhost:1975/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json' \
  -H 'Mcp-Protocol-Version: 2026-07-28' \
  -H 'Mcp-Method: tools/list' \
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

Namespaced tool names still tell the gateway which backend to hit
(for example `github__pull_request_read`). On the modern path the same name
also appears in the `Mcp-Name` header so intermediaries can route without
guessing from the body alone:

```bash
curl -s http://localhost:1975/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json' \
  -H 'Mcp-Protocol-Version: 2026-07-28' \
  -H 'Mcp-Method: tools/call' \
  -H 'Mcp-Name: github__pull_request_read' \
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

Every call above is self-contained. Drop any one of them on any healthy gateway
replica and it still works — even while legacy session traffic flows through the same route.

## The gateway does the era work, you do not

Agent Router is **dual-era by design** — per request, not per route.

- Requests that speak the modern protocol (`2026-07-28`, with `Mcp-Protocol-Version`, `Mcp-Method`, and `_meta` fields) take the **stateless** path
- Session-based requests (with `Mcp-Session-Id` / `initialize`) take the **session** path they already know
- A route whose `backendRefs` mix legacy, modern, and dual-era servers fans out correctly for each combination above — no extra `MCPRoute` per era, no header-rewrite workaround

In other words: you do not reconfigure the route to "turn on" stateless MCP.
You do not stand up a parallel endpoint for modern clients.
You point a modern client at the same `/mcp` you already publish, and the gateway classifies the request and handles it accordingly. Older agents keep working while you adopt new clients at your own pace — on the same path, behind the same policy.

## What you configure

Nothing new is required on `MCPRoute` for the modern protocol itself.
If you already have a route like this, every combination above works today:

```yaml
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: mcp-route
  namespace: default
spec:
  parentRefs:
    - name: aigw-run
      kind: Gateway
      group: gateway.networking.k8s.io
  path: "/mcp"
  backendRefs:
    # Mix eras freely — legacy, modern, and dual-era side by side
    - name: github              # e.g. legacy MCP
      kind: Backend
      group: gateway.envoyproxy.io
      path: "/mcp/readonly"
    - name: context7            # e.g. modern / dual-era MCP
      kind: Backend
      group: gateway.envoyproxy.io
      path: "/mcp"
    - name: internal-tools      # add more without touching clients
      kind: Backend
      group: gateway.envoyproxy.io
      path: "/mcp"
```

Locally, the same idea with standalone mode:

```bash
aigw run --mcp-json '{
  "mcpServers": {
    "github": {
      "type": "http",
      "url": "https://api.githubcopilot.com/mcp/readonly",
      "headers": {
        "Authorization": "Bearer '"${GITHUB_ACCESS_TOKEN}"'"
      }
    },
    "context7": {
      "type": "http",
      "url": "https://mcp.context7.com/mcp"
    }
  }
}'
```

Then run the `curl` examples against `http://localhost:1975/mcp` — modern and legacy, side by side.

## A short before / after

| | Session-based MCP | Stateless MCP (`2026-07-28`) on Agent Router |
| --- | --- | --- |
| Start | `initialize` + session ID | `server/discover` — no session |
| Later calls | Must send `Mcp-Session-Id` | No session header |
| Identity / version | Negotiated up front | On every request (`_meta` + headers) |
| Gateway handling | Decode / track session | Route each request on its own |
| Mixed fleet | Separate paths or manual shims | One `MCPRoute` — legacy, modern, dual-era together |
| Failure mode | Lost session → reconnect | Retry the single request |

## Closing

Stateless MCP makes agent-to-tool traffic look like the rest of your HTTP world:
request in, response out, no sticky conversation state in the middle.

Agent Router is how you run that transition without a migration project. One endpoint, one route, one policy surface — and every combination of modern and legacy clients and backends just works, classified per request by the gateway. Build new agents on `2026-07-28` starting with `server/discover`; keep existing agents where they are; let the gateway bridge the eras until you are ready to leave legacy behind entirely.

Learn more in the [MCP Gateway docs](/docs/capabilities/mcp) and the [MCP specification](https://modelcontextprotocol.io/specification).
We welcome feedback and contributions in the project community.
