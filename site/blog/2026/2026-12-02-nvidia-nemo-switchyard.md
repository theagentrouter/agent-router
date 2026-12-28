---
slug: nvidia-nemo-switchyard
date: 2026-12-02
title: "Smart routing in Agent Router, powered by NVIDIA NeMo Switchyard"
authors: [nacx, missberg]
tags: [announcements, features]
og_title: Agent Router, powered by NVIDIA NeMo Switchyard
og_subtitle: Per-turn model routing, running inside the Envoy proxies that already carry your agent traffic.
image: /img/og/blog/nvidia-nemo-switchyard.png
description: >-
  Tetrate and NVIDIA are making smart routing powered by NVIDIA NeMo Switchyard available to Agent
  Router. It ships as a Built On Envoy extension that runs Switchyard's routing algorithms inside
  the Envoy proxies that already carry your agent traffic, with no extra service, sidecar, or Agent
  Router changes.
---

![Agent Router, powered by NVIDIA NeMo Switchyard](/img/og/blog/nvidia-nemo-switchyard.png)

Today, Tetrate and NVIDIA are making smart routing powered by
[NVIDIA NeMo Switchyard](https://github.com/NVIDIA-NeMo/Switchyard) available to Agent Router.
The integration is a [Built On Envoy](https://builtonenvoy.io) extension, a native Rust module that
runs Switchyard's routing algorithms inside the Envoy proxies that already carry your agent traffic.
You don't run another service or sidecar, and you don't change Agent Router.

As maintainers, this is the kind of news we love to share. Industry-leading companies are
collaborating to bring their solutions to Agent Router, and they're doing it on the same open
extension points that every Agent Router user has. That's what an open gateway is for.

<!-- truncate -->

## Why you'd want it

Agents don't make one kind of model call. A coding agent spends most of its turns on routine work,
like reading a file or listing a directory, that a small, efficient model handles well. Then a tool
call fails or the agent stalls, and that turn needs a more capable model.

If you pick one model per agent, you get one of two outcomes:

- **You pick the capable model** and pay frontier prices for every routine turn.
- **You pick the efficient model** and the agent struggles on exactly the turns that matter.

Agent Router powered by NVIDIA NeMo Switchyard lets you stop choosing. Switchyard picks a model for
each request, so routine turns go to an efficient model and hard turns go to a capable one.

The gateway is the right place for that decision:

- **Every request already passes through it.** There's nothing new to deploy in the request path.
- **One policy covers every agent.** You configure routing once, instead of writing routing logic
  into each agent or SDK.
- **It works with the APIs your agents already speak.** The extension handles OpenAI Chat
  Completions, OpenAI Responses and Anthropic Messages requests.

## How it fits into Agent Router

<div className="ar-diagram">

```mermaid
%%{init: {"flowchart": {"wrappingWidth": 340}}}%%
flowchart LR
    A["<b>Agent</b><br/>asks for model: coding-auto"] --> S
    subgraph E["Envoy proxy, already in your request path"]
        direction LR
        S["<b>Switchyard extension</b><br/>Built On Envoy module<br/>picks the model for this turn<br/>rewrites the model field"] --> R["<b>Agent Router</b><br/>routes to the chosen model<br/>credentials, limits, observability"]
    end
    R -->|"routine turn"| M1["<b>Efficient model</b>"]
    R -->|"hard turn"| M2["<b>Capable model</b>"]

    classDef arNode stroke-width:1px
    classDef arBrand stroke-width:2px
    classDef arZone stroke-width:1px
    class A,R,M1,M2 arNode
    class S arBrand
    class E arZone
```

</div>

The routing decision happens inside the Envoy proxy that already carries the request. There's no
extra hop, service or sidecar between your agent and Agent Router.

Your clients ask for a virtual model, such as `coding-auto`. The Switchyard extension chooses the
real model for that turn and rewrites the request's `model` field. From there, Agent Router routes
the request exactly as if the client had asked for that model, so your existing backends,
credentials, rate limits and observability all keep working.

The default algorithm, `stage_router`, starts on an efficient model, escalates to a capable one
after tool failures or stalls, and steps back down. The extension also
supports other Switchyard algorithms, and it reports each decision in headers, metadata and metrics
so you can see why a turn went where it did.

Because Agent Router doesn't change, setup is configuration: an `EnvoyProxy` that loads the
module, an `EnvoyExtensionPolicy` with your virtual model, and an `AIGatewayRoute` with a rule per
target model.

## Try it

- **Run it locally.** The [switchyard extension page](https://builtonenvoy.io/extensions/switchyard)
  on Built On Envoy has a script that brings up the whole setup in a local kind cluster.
- **Wire it into your gateway.** The
  [extension's README](https://github.com/tetratelabs/built-on-envoy/tree/main/extensions/switchyard#using-with-agent-router)
  walks through the Agent Router configuration.
- **Go deeper.** Tetrate's post,
  [Smart Routing in Agent Router, powered by NVIDIA NeMo Switchyard](https://tetrate.io/blog/switchyard-agent-router-built-on-envoy),
  covers the problem, how the extension works, the supported algorithms, and what the team saw in
  testing.

We'd love to hear how you route your agents' traffic, and which models you pair together. Come say
hello in the [Agent Router community](https://github.com/theagentrouter/agent-router/discussions),
and let us know what you build.
