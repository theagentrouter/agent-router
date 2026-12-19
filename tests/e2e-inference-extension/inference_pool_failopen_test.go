// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2e

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/tests/internal/e2elib"
)

// TestInferencePoolFailOpen tests that a FailOpen InferencePool keeps serving requests while its
// endpoint picker is down, and that a client can't choose the destination meanwhile. It reuses the
// pools of examples/inference-pool and restores them when it is done.
func TestInferencePoolFailOpen(t *testing.T) {
	require.NoError(t, e2elib.KubectlApplyManifest(t.Context(), "../../examples/inference-pool/base.yaml"))
	for _, tc := range []struct{ name, pool, model string }{
		{"httproute", "vllm-llama3-8b-instruct", "meta-llama/Llama-3.1-8B-Instruct"},
		{"aigwroute", "mistral", "mistral:latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := "../../examples/inference-pool/" + tc.name + ".yaml"
			egSelector := "gateway.envoyproxy.io/owning-gateway-name=inference-pool-with-" + tc.name
			endpointPicker := "deployment/" + tc.pool + "-epp"
			kubectl := func(ctx context.Context, args ...string) error {
				return e2elib.Kubectl(ctx, append(args, "-n", inferenceGatewayNamespace)...).Run()
			}
			setFailureMode := func(ctx context.Context, failureMode string) error {
				return kubectl(ctx, "patch", "inferencepool", tc.pool, "--type=merge",
					"-p", `{"spec":{"endpointPickerRef":{"failureMode":"`+failureMode+`"}}}`)
			}
			require.NoError(t, e2elib.KubectlApplyManifest(t.Context(), manifest))
			e2elib.RequireWaitForPodReady(t, inferenceGatewayNamespace, egSelector)
			t.Cleanup(func() {
				ctx := context.Background()
				_ = setFailureMode(ctx, "FailClose")
				_ = kubectl(ctx, "scale", endpointPicker, "--replicas=1")
				// The tests that run after this one use the same endpoint picker.
				_ = kubectl(ctx, "rollout", "status", endpointPicker, "--timeout=3m")
				_ = e2elib.KubectlDeleteManifest(ctx, manifest)
			})

			require.NoError(t, setFailureMode(t.Context(), "FailOpen"))
			testInferenceGatewayConnectivityByModel(t, egSelector, tc.model, nil, http.StatusOK)

			// Without the endpoint picker. Wait until its Pod is gone: while it terminates it can
			// still answer on connections Envoy already has.
			require.NoError(t, kubectl(t.Context(), "scale", endpointPicker, "--replicas=0"))
			require.NoError(t, kubectl(t.Context(), "wait", "--for=delete", "pod", "-l", "app="+tc.pool+"-epp", "--timeout=3m"))
			testInferenceGatewayConnectivityByModel(t, egSelector, tc.model, nil, http.StatusOK)

			// Nothing listens on this address (TEST-NET-1), so the request fails if Envoy follows the
			// header, which the endpoint picker isn't there to overwrite.
			testInferenceGatewayConnectivityByModel(t, egSelector, tc.model,
				map[string]string{internalapi.EndpointPickerHeaderKey: "192.0.2.1:9"}, http.StatusOK)
		})
	}
}
