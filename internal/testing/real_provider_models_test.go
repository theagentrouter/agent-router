// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package internaltesting

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
)

// The YAML fixtures can't use the Go model constants. Check them even when
// the real-provider tests skip because credentials are unavailable.
func TestRealProviderModelRoutes(t *testing.T) {
	for _, tc := range []struct {
		example, model string
	}{
		{"openai", OpenAIModelName},
		{"openai-spiffe", OpenAIModelName},
		{"anthropic", AnthropicModelName},
	} {
		t.Run("basic/"+tc.example, func(t *testing.T) {
			path := "../../examples/basic/" + tc.example + ".yaml"
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			// Each basic manifest starts with the provider's AIGatewayRoute.
			var route aigv1b1.AIGatewayRoute
			require.NoError(t, yaml.Unmarshal(data, &route))
			require.Equal(t, "AIGatewayRoute", route.Kind, path)

			var models []string
			for i := range route.Spec.Rules {
				for _, match := range route.Spec.Rules[i].Matches {
					for _, h := range match.Headers {
						if h.Name == aigv1b1.AIModelHeaderKey && (h.Type == nil || *h.Type == gwapiv1.HeaderMatchExact) {
							models = append(models, h.Value)
						}
					}
				}
			}
			require.Contains(t, models, tc.model, "%s must match the real-provider model", path)
		})
	}

	const path = "../../tests/data-plane/envoy.yaml"
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	config, err := yaml.YAMLToJSON(data)
	require.NoError(t, err)
	modelsByCluster := make(map[string][]string)
	for _, listener := range gjson.GetBytes(config, "static_resources.listeners").Array() {
		for _, chain := range listener.Get("filter_chains").Array() {
			manager := chain.Get(`filters.#(name=="envoy.filters.network.http_connection_manager").typed_config`)
			routes := manager.Get(`route_config.virtual_hosts.#(name=="local_route").routes`)
			for _, route := range routes.Array() {
				cluster := route.Get("route.cluster").String()
				for _, h := range route.Get("match.headers").Array() {
					if h.Get("name").String() == aigv1b1.AIModelHeaderKey {
						modelsByCluster[cluster] = append(modelsByCluster[cluster], h.Get("string_match.exact").String())
					}
				}
			}
		}
	}
	for _, tc := range []struct {
		cluster, model string
	}{
		{"openai", OpenAIModelName},
		{"anthropic", AnthropicModelName},
	} {
		t.Run("data-plane/"+tc.cluster, func(t *testing.T) {
			require.Contains(t, modelsByCluster[tc.cluster], tc.model, "%s must route the real-provider model to %s", path, tc.cluster)
		})
	}
}
