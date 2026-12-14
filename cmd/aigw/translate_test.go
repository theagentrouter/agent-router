// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwapiv1a3 "sigs.k8s.io/gateway-api/apis/v1alpha3"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
)

func Test_translate(t *testing.T) {
	for _, tc := range []struct {
		name, in, out string
	}{
		{
			name: "basic",
			in:   "testdata/translate_basic.in.yaml",
			out:  "testdata/translate_basic.out.yaml",
		},
		{
			name: "basic_v1alpha1",
			in:   "testdata/translate_basic_v1alpha1.in.yaml",
			out:  "testdata/translate_basic.out.yaml", // Output should be identical for both API versions
		},
		{
			name: "nonairesources",
			in:   "testdata/translate_nonairesources.yaml",
			// The result should be the same as the input.
			out: "testdata/translate_nonairesources.yaml",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			// Multiple files should be supported and duplicated resources should be deduplicated.
			err := translate(t.Context(), []string{tc.in, tc.in}, buf, os.Stderr)
			require.NoError(t, err)
			outBuf, err := os.ReadFile(tc.out)
			require.NoError(t, err)

			outHTTPRoutes, outEnvoyExtensionPolicy, outHTTPRouteFilter,
				outConfigMaps, outSecrets, outDeployments, outServices,
				outBackends, outBackendTLSPolicy, outGatewayClass, outGateway, outEnvoyProxy, outBackendTrafficPolicy, outSecurityPolicy := requireCollectTranslatedObjects(t, buf.String())
			expHTTPRoutes, expEnvoyExtensionPolicy, expHTTPRouteFilter,
				expConfigMaps, expSecrets, expDeployments, expServices,
				expBackends, expBackendTLSPolicy, expGatewayClass, expGateway, expEnvoyProxy, expBackendTrafficPolicy, expSecurityPolicy := requireCollectTranslatedObjects(t, string(outBuf))
			assert.ElementsMatch(t, expHTTPRoutes, outHTTPRoutes)
			assert.ElementsMatch(t, expEnvoyExtensionPolicy, outEnvoyExtensionPolicy)
			assert.ElementsMatch(t, expHTTPRouteFilter, outHTTPRouteFilter)
			assert.ElementsMatch(t, expConfigMaps, outConfigMaps)
			assert.ElementsMatch(t, expSecrets, outSecrets)
			assert.ElementsMatch(t, expDeployments, outDeployments)
			assert.ElementsMatch(t, expServices, outServices)
			assert.ElementsMatch(t, expBackends, outBackends)
			assert.ElementsMatch(t, expBackendTLSPolicy, outBackendTLSPolicy)
			assert.ElementsMatch(t, expGatewayClass, outGatewayClass)
			assert.ElementsMatch(t, expGateway, outGateway)
			assert.ElementsMatch(t, expEnvoyProxy, outEnvoyProxy)
			assert.ElementsMatch(t, expBackendTrafficPolicy, outBackendTrafficPolicy)
			assert.ElementsMatch(t, expSecurityPolicy, outSecurityPolicy)
		})
	}
}

func Test_collectObjects_MCPRouteNamespaces(t *testing.T) {
	const route = `apiVersion: aigateway.envoyproxy.io/v1beta1
kind: MCPRoute
metadata:
  name: mcp-route
  namespace: team-%[1]s
spec:
  parentRefs:
    - name: gateway-%[1]s
  backendRefs:
    - name: backend-%[1]s
      kind: Backend
      group: gateway.envoyproxy.io
      path: /mcp
`
	a, b := fmt.Sprintf(route, "a"), fmt.Sprintf(route, "b")
	for _, tc := range []struct {
		name  string
		input string
		want  []string
	}{
		{"A+B", a + "---\n" + b, []string{"team-a/mcp-route", "team-b/mcp-route"}},
		{"B+A", b + "---\n" + a, []string{"team-a/mcp-route", "team-b/mcp-route"}},
		{"A+A", a + "---\n" + a, []string{"team-a/mcp-route"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, routes, _, _, _, _, _, _, _, _, err := collectObjects(tc.input, io.Discard, slog.New(slog.DiscardHandler))
			require.NoError(t, err)
			var got []string
			for _, route := range routes {
				got = append(got, route.Namespace+"/"+route.Name)
			}
			require.ElementsMatch(t, tc.want, got)
		})
	}
}

func requireCollectTranslatedObjects(t *testing.T, yamlInput string) (
	outHTTPRoutes []gwapiv1.HTTPRoute,
	outEnvoyExtensionPolicy []egv1a1.EnvoyExtensionPolicy,
	outHTTPRouteFilter []egv1a1.HTTPRouteFilter,
	outConfigMaps []corev1.ConfigMap,
	outSecrets []corev1.Secret,
	outDeployments []appsv1.Deployment,
	outServices []corev1.Service,
	outBackends []egv1a1.Backend,
	outBackendTLSPolicy []gwapiv1a3.BackendTLSPolicy,
	outGatewayClasses []gwapiv1.GatewayClass,
	outGateway []gwapiv1.Gateway,
	outEnvoyProxy []egv1a1.EnvoyProxy,
	outBackendTrafficPolicy []egv1a1.BackendTrafficPolicy,
	outSecurityPolicy []egv1a1.SecurityPolicy,
) {
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader([]byte(yamlInput)), 4096)
	for {
		var rawObj runtime.RawExtension
		err := decoder.Decode(&rawObj)
		if errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Fatal(err)
		}

		if len(rawObj.Raw) == 0 {
			continue
		}

		obj := &unstructured.Unstructured{}
		_, _, err = unstructured.UnstructuredJSONScheme.Decode(rawObj.Raw, nil, obj)
		require.NoError(t, err)
		switch obj.GetKind() {
		case "HTTPRoute":
			mustExtractAndAppend(obj, &outHTTPRoutes)
		case "HTTPRouteFilter":
			mustExtractAndAppend(obj, &outHTTPRouteFilter)
		case "EnvoyExtensionPolicy":
			mustExtractAndAppend(obj, &outEnvoyExtensionPolicy)
		case "ConfigMap":
			mustExtractAndAppend(obj, &outConfigMaps)
		case "Secret":
			mustExtractAndAppend(obj, &outSecrets)
		case "Deployment":
			mustExtractAndAppend(obj, &outDeployments)
		case "Service":
			mustExtractAndAppend(obj, &outServices)
		case "Backend":
			mustExtractAndAppend(obj, &outBackends)
		case "BackendTLSPolicy":
			mustExtractAndAppend(obj, &outBackendTLSPolicy)
		case "GatewayClass":
			mustExtractAndAppend(obj, &outGatewayClasses)
		case "Gateway":
			mustExtractAndAppend(obj, &outGateway)
		case "EnvoyProxy":
			mustExtractAndAppend(obj, &outEnvoyProxy)
		case "BackendTrafficPolicy":
			mustExtractAndAppend(obj, &outBackendTrafficPolicy)
		case "SecurityPolicy":
			mustExtractAndAppend(obj, &outSecurityPolicy)
		default:
			t.Fatalf("Skipping unknown kind %q", obj.GetKind())
		}
	}
}

func Test_readYamlsAsString(t *testing.T) {
	tmpDir := t.TempDir()
	p1 := tmpDir + "/file1.yaml"
	err := os.WriteFile(p1, []byte("foo"), 0o600)
	require.NoError(t, err)
	p2 := tmpDir + "/file2.yaml"
	err = os.WriteFile(p2, []byte("bar"), 0o600)
	require.NoError(t, err)

	got, err := readYamlsAsString([]string{p1, p2})
	require.NoError(t, err)
	assert.Equal(t, `foo
---
bar
---
`, got)
}

func Test_translateCustomResourceObjects_GatewayConfig(t *testing.T) {
	basic, err := os.ReadFile("testdata/translate_basic.in.yaml")
	require.NoError(t, err)
	annotatedGateway := strings.Replace(string(basic), `kind: Gateway
metadata:
  name: envoy-ai-gateway-basic
  namespace: default
`, `kind: Gateway
metadata:
  name: envoy-ai-gateway-basic
  namespace: default
  annotations:
    aigateway.envoyproxy.io/gateway-config: gateway-config
`, 1)
	require.NotEqual(t, string(basic), annotatedGateway, "testdata Gateway no longer matches; update the replacement")

	const gatewayConfig = `
---
apiVersion: aigateway.envoyproxy.io/%s
kind: GatewayConfig
metadata:
  name: gateway-config
  namespace: default
spec:
  globalLLMRequestCosts:
    - metadataKey: global_test_cost
      type: InputToken
`
	for _, tc := range []struct {
		name           string
		input          string
		wantConfigUsed bool
	}{
		{name: "v1beta1", input: annotatedGateway + fmt.Sprintf(gatewayConfig, "v1beta1"), wantConfigUsed: true},
		{name: "v1alpha1", input: annotatedGateway + fmt.Sprintf(gatewayConfig, "v1alpha1"), wantConfigUsed: true},
		{name: "annotation without GatewayConfig", input: annotatedGateway},
		{name: "GatewayConfig without annotation", input: string(basic) + fmt.Sprintf(gatewayConfig, "v1beta1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := slog.New(slog.DiscardHandler)
			aigwRoutes, mcpRoutes, aigwBackends, bsps, btps, referenceGrants, gws, secrets, _, gatewayConfigs, err := collectObjects(tc.input, io.Discard, logger)
			require.NoError(t, err)
			fakeClient, _, _, _, _, _, translatedSecrets, _, _, err := translateCustomResourceObjects(t.Context(),
				aigwRoutes, mcpRoutes, aigwBackends, bsps, btps, referenceGrants, gws, gatewayConfigs, secrets, logger)
			require.NoError(t, err)

			if strings.Contains(tc.input, "kind: GatewayConfig") {
				var got aigv1b1.GatewayConfig
				require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "gateway-config"}, &got))
				require.Len(t, got.Spec.GlobalLLMRequestCosts, 1)
			}

			var extProcConfigs strings.Builder
			for i := range translatedSecrets.Items {
				for _, v := range translatedSecrets.Items[i].StringData {
					extProcConfigs.WriteString(v)
				}
				for _, v := range translatedSecrets.Items[i].Data {
					extProcConfigs.Write(v)
				}
			}
			require.NotEmpty(t, extProcConfigs.String())
			require.Equal(t, tc.wantConfigUsed, strings.Contains(extProcConfigs.String(), "global_test_cost"))
		})
	}
}

// The fake client does not run the CRD's validation, so aigw run checks what it would reject.
func Test_collectObjects_GatewayConfigValidation(t *testing.T) {
	const gatewayConfig = `apiVersion: aigateway.envoyproxy.io/v1beta1
kind: GatewayConfig
metadata:
  name: gateway-config
  namespace: default
spec:
%s`
	for _, tc := range []struct {
		name, spec, wantErr string
	}{
		{name: "empty spec", spec: "  {}\n"},
		{name: "forward proxy", spec: "  forwardProxy:\n    address: proxy.internal:3128\n"},
		{
			name:    "forward proxy without address",
			spec:    "  forwardProxy: {}\n",
			wantErr: "GatewayConfig default/gateway-config: forwardProxy.address must be set",
		},
		{
			// A wrong field name leaves the address empty.
			name:    "forward proxy with a wrong field name",
			spec:    "  forwardProxy:\n    addr: proxy.internal:3128\n",
			wantErr: "GatewayConfig default/gateway-config: forwardProxy.address must be set",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, _, _, _, _, _, _, gatewayConfigs, err := collectObjects(fmt.Sprintf(gatewayConfig, tc.spec), io.Discard, slog.New(slog.DiscardHandler))
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, gatewayConfigs, 1)
		})
	}
}

func Test_collectObjects_GatewayConfigFilterPosition(t *testing.T) {
	const gatewayConfig = `apiVersion: aigateway.envoyproxy.io/v1beta1
kind: GatewayConfig
metadata:
  name: gateway-config
  namespace: default
spec:
  extProc:
    filterPosition: %s
`
	for _, tc := range []struct {
		position string
		wantErr  string
	}{
		{position: "BeforeUserExtProcs"},
		{position: "AfterUserExtProcs"},
		{position: `""`},
		{
			position: "AfterUserExtProc",
			wantErr: `GatewayConfig default/gateway-config: invalid extProc.filterPosition "AfterUserExtProc": ` +
				`must be BeforeUserExtProcs or AfterUserExtProcs`,
		},
	} {
		t.Run(tc.position, func(t *testing.T) {
			_, _, _, _, _, _, _, _, _, gatewayConfigs, err := collectObjects(fmt.Sprintf(gatewayConfig, tc.position), io.Discard, slog.New(slog.DiscardHandler))
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, gatewayConfigs, 1)
		})
	}

	t.Run("without extProc", func(t *testing.T) {
		_, _, _, _, _, _, _, _, _, gatewayConfigs, err := collectObjects(`apiVersion: aigateway.envoyproxy.io/v1beta1
kind: GatewayConfig
metadata:
  name: gateway-config
  namespace: default
spec: {}
`, io.Discard, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		require.Len(t, gatewayConfigs, 1)
	})
}
