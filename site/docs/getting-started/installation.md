---
id: installation
title: Installation
sidebar_position: 3
---

import Link from '@docusaurus/Link';
import Admonition from '@theme/Admonition';
import CodeBlock from '@theme/CodeBlock';
import vars from '../\_vars.json';

export const sourceImageTag = vars.aigwGitRef === 'main' ? 'latest' : `v${vars.aigwVersion}`;

This guide will walk you through installing Agent Router and its required components.

## Installing Agent Router

The easiest way to install Agent Router on Kubernetes is using the Helm charts. You need to install the CRDs first, followed by the AI Gateway controller.

If you want to run Agent Router as a standalone proxy outside Kubernetes, use [`aigw run`](../cli/run.md). The CLI can run directly on Linux and macOS, or from the Docker Compose examples in [`cmd/aigw`](https://github.com/theagentrouter/agent-router/tree/main/cmd/aigw). Those examples include an Ollama-backed stack and an OpenTelemetry stack for local traces and metrics.

### Step 1: Install AI Gateway CRDs

First, install the CRD Helm chart (`ai-gateway-crds-helm`) which manages all Custom Resource Definitions:

<CodeBlock language="shell">
{`helm upgrade -i aieg-crd oci://docker.io/envoyproxy/ai-gateway-crds-helm \\
    --version v${vars.aigwVersion} \\
    --namespace envoy-ai-gateway-system \\
    --create-namespace`}
</CodeBlock>

### Step 2: Install AI Gateway Resources

After the CRDs are installed, install the AI Gateway Helm chart:

<CodeBlock language="shell">
{`helm upgrade -i aieg oci://docker.io/envoyproxy/ai-gateway-helm \\
    --version v${vars.aigwVersion} \\
    --namespace envoy-ai-gateway-system \\
    --create-namespace`}
</CodeBlock>

{vars.aigwGitRef === 'main' && (
<Admonition type="tip" title="Pin a development build">
The <code>v0.0.0-latest</code> charts track the main branch. To install a fixed development build, use
the same <code>v0.0.0-&lt;full-commit-sha&gt;</code> version for both charts.
</Admonition>
)}

### Install from a Git checkout

If Helm cannot fetch the OCI charts from Docker Hub, install the

<Link href={`https://github.com/theagentrouter/agent-router/tree/${vars.aigwGitRef}/manifests/charts/ai-gateway-crds-helm`}>CRD chart</Link>
and
<Link href={`https://github.com/theagentrouter/agent-router/tree/${vars.aigwGitRef}/manifests/charts/ai-gateway-helm`}>controller chart</Link>
from a Git checkout. The controller and ext-proc images still need to be available to the cluster.

<CodeBlock language="shell">
{`git clone --depth 1 --branch ${vars.aigwGitRef} https://github.com/theagentrouter/agent-router.git
cd agent-router

helm upgrade -i aieg-crd ./manifests/charts/ai-gateway-crds-helm \\
--namespace envoy-ai-gateway-system \\
--create-namespace

helm upgrade -i aieg ./manifests/charts/ai-gateway-helm \\
--namespace envoy-ai-gateway-system \\
--set-string controller.image.tag=${sourceImageTag} \\
    --set-string extProc.image.tag=${sourceImageTag}`}
</CodeBlock>

### Verify installation

Wait for the controller Deployment to become available and check the Pods in the installation namespace.

```shell
kubectl wait --timeout=2m -n envoy-ai-gateway-system deployment/ai-gateway-controller --for=condition=Available
kubectl get pods -n envoy-ai-gateway-system
```

:::note Upgrading from Previous Versions

If you installed AI Gateway with only `ai-gateway-helm` previously, first install the CRD chart with `--take-ownership` to transfer CRD ownership, then upgrade the main chart:

<CodeBlock language="shell">
{`helm upgrade -i aieg-crd oci://docker.io/envoyproxy/ai-gateway-crds-helm --version v${vars.aigwVersion} --namespace envoy-ai-gateway-system --take-ownership
helm upgrade -i aieg oci://docker.io/envoyproxy/ai-gateway-helm --version v${vars.aigwVersion} --namespace envoy-ai-gateway-system`}
</CodeBlock>

:::

## Next Steps

After completing the installation:

- Continue to [Basic Usage](./basic-usage.md) to learn how to make your first request
- Or jump to [Connect Providers](./connect-providers) to set up OpenAI and AWS Bedrock integration
