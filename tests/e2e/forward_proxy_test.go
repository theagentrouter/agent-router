// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/tests/internal/e2elib"
	"github.com/envoyproxy/ai-gateway/tests/internal/testupstreamlib"
)

// forwardProxyCaseManifest is the GatewayConfig, Gateway and AIGatewayRoute of one case of
// Test_ForwardProxy, formatted with the case name and the forward proxy address. The GatewayConfig
// comes first, so it exists when the Gateway referencing it is created.
const forwardProxyCaseManifest = `
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: GatewayConfig
metadata:
  name: forward-proxy-%[1]s
  namespace: forward-proxy
spec:
  forwardProxy:
    address: %[2]s
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: forward-proxy-%[1]s
  namespace: forward-proxy
  annotations:
    aigateway.envoyproxy.io/gateway-config: forward-proxy-%[1]s
spec:
  gatewayClassName: forward-proxy
  listeners:
    - name: http
      protocol: HTTP
      port: 80
  infrastructure:
    parametersRef:
      group: gateway.envoyproxy.io
      kind: EnvoyProxy
      name: forward-proxy
---
apiVersion: aigateway.envoyproxy.io/v1beta1
kind: AIGatewayRoute
metadata:
  name: forward-proxy-%[1]s
  namespace: forward-proxy
spec:
  parentRefs:
    - name: forward-proxy-%[1]s
      kind: Gateway
      group: gateway.networking.k8s.io
  rules:
    - matches:
        - headers:
            - type: Exact
              name: x-ai-eg-model
              value: forward-proxy-model
      backendRefs:
        - name: forward-proxy-backend
`

// Test_ForwardProxy checks that upstream traffic goes through the forward proxy configured by the
// Gateway's GatewayConfig.
//
// The backend's address is unreachable and the proxy forwards to the testupstream whatever
// destination it is asked for (see testdata/forward_proxy.yaml), so a successful response proves
// the request went through the proxy. If Envoy does not use the proxy, for example because it
// rejected the configuration and kept serving an older one, every request fails.
//
// Each case creates its own Gateway, and so its own Envoy, rather than changing the proxy of a
// running one: the result then does not depend on how a configuration change reaches Envoy.
func Test_ForwardProxy(t *testing.T) {
	const manifest = "testdata/forward_proxy.yaml"
	require.NoError(t, e2elib.KubectlApplyManifest(t.Context(), manifest))
	t.Cleanup(func() {
		_ = e2elib.KubectlDeleteManifest(context.Background(), manifest)
	})
	e2elib.RequireWaitForPodReady(t, "forward-proxy", "app=forward-proxy")
	e2elib.RequireWaitForPodReady(t, "forward-proxy", "app=forward-proxy-testupstream")

	// The ClusterIP is assigned by Kubernetes, so it is read rather than fixed in the manifest,
	// where it could collide with another Service.
	cmd := e2elib.Kubectl(t.Context(), "get", "service", "-n", "forward-proxy", "forward-proxy",
		"-o", "jsonpath={.spec.clusterIP}")
	cmd.Stdout = nil
	out, err := cmd.Output()
	require.NoError(t, err)
	proxyIP := strings.TrimSpace(string(out))
	require.NotEmpty(t, proxyIP)

	for _, tc := range []struct {
		name    string
		address string
	}{
		{name: "ip", address: proxyIP + ":3128"},
		{name: "hostname", address: "forward-proxy.forward-proxy.svc.cluster.local:3128"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caseManifest := fmt.Sprintf(forwardProxyCaseManifest, tc.name, tc.address)
			require.NoError(t, e2elib.KubectlApplyManifestStdin(t.Context(), caseManifest))
			t.Cleanup(func() {
				_ = e2elib.KubectlDeleteManifestStdin(context.Background(), caseManifest)
			})

			egSelector := "gateway.envoyproxy.io/owning-gateway-namespace=forward-proxy," +
				"gateway.envoyproxy.io/owning-gateway-name=forward-proxy-" + tc.name
			e2elib.RequireWaitForGatewayPodReady(t, egSelector)
			fwd := e2elib.RequireNewHTTPPortForwarder(t, e2elib.EnvoyGatewayNamespace, egSelector, e2elib.EnvoyGatewayDefaultServicePort)
			defer fwd.Kill()

			// A request that does not go through the proxy waits for Envoy's connect timeout to the
			// unreachable backend, so the client timeout is above it.
			client := &http.Client{Timeout: 30 * time.Second}
			const wantBody = `{"choices":[{"message":{"content":"Through the forward proxy."}}]}`
			require.Eventually(t, func() bool {
				req, err := http.NewRequest(http.MethodPost, fwd.Address()+"/v1/chat/completions", strings.NewReader(
					`{"messages":[{"role":"user","content":"Say this is a test"}],"model":"forward-proxy-model"}`))
				require.NoError(t, err)
				req.Header.Set(testupstreamlib.ResponseBodyHeaderKey, base64.StdEncoding.EncodeToString([]byte(wantBody)))
				resp, err := client.Do(req)
				if err != nil {
					t.Logf("request error: %v", err)
					return false
				}
				defer func() { _ = resp.Body.Close() }()

				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Logf("reading the response: %v", err)
					return false
				}
				if resp.StatusCode != http.StatusOK {
					t.Logf("status %d: %s", resp.StatusCode, body)
					return false
				}
				return true
			}, 3*time.Minute, 2*time.Second)
		})
	}
}
