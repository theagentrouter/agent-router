// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kyaml "sigs.k8s.io/yaml"
)

func TestValidate(t *testing.T) {
	const basicConfig = "testdata/translate_basic.in.yaml"
	const mcpConfig = "testdata/validate_mcp_parent.yaml"

	const gatewayKind = "      kind: Gateway"
	const parentRefs = `  parentRefs:
    - name: %s
      kind: Gateway
      group: gateway.networking.k8s.io
`
	aiParents := fmt.Sprintf(parentRefs, "envoy-ai-gateway-basic")
	mcpParents := fmt.Sprintf(parentRefs, "aigw-run")
	const missingMCPParents = `MCPRoute "mcp-route" spec.parentRefs must contain at least one Gateway reference`

	// Change only the route's parent references. Keep its Gateway and backends in the input.
	writeParentVariant := func(configPath, original, replacement string) string {
		t.Helper()
		config, err := os.ReadFile(configPath)
		require.NoError(t, err)
		config = bytes.ReplaceAll(config, []byte("\r\n"), []byte("\n"))
		require.Equal(t, 1, bytes.Count(config, []byte(original)))
		path := filepath.Join(t.TempDir(), filepath.Base(configPath))
		variant := bytes.Replace(config, []byte(original), []byte(replacement), 1)
		require.NoError(t, os.WriteFile(path, variant, 0o600))
		return path
	}

	for _, tc := range []struct {
		name   string
		paths  []string
		expErr string
		expOut string
	}{
		{
			name:   "valid basic config",
			paths:  []string{basicConfig},
			expOut: "OK: config is valid\n",
		},
		{
			name:   "HTTPRoute parent kind with existing Gateway and backends",
			paths:  []string{writeParentVariant(basicConfig, gatewayKind, "      kind: HTTPRoute")},
			expErr: "only Gateway is supported",
		},
		{
			name:   "omitted parent kind defaults to Gateway",
			paths:  []string{writeParentVariant(basicConfig, gatewayKind, "")},
			expOut: "OK: config is valid\n",
		},
		{
			name:   "AIGatewayRoute with omitted parentRefs",
			paths:  []string{writeParentVariant(basicConfig, aiParents, "")},
			expOut: "OK: config is valid\n",
		},
		{
			name:   "MCPRoute with Gateway parent",
			paths:  []string{mcpConfig},
			expOut: "OK: config is valid\n",
		},
		{
			name:   "MCPRoute with omitted parent kind",
			paths:  []string{writeParentVariant(mcpConfig, gatewayKind, "")},
			expOut: "OK: config is valid\n",
		},
		{
			name:   "MCPRoute with HTTPRoute parent",
			paths:  []string{writeParentVariant(mcpConfig, gatewayKind, "      kind: HTTPRoute")},
			expErr: `MCPRoute "mcp-route" spec.parentRefs[0].kind "HTTPRoute": only Gateway is supported`,
		},
		{
			name:   "MCPRoute with empty parentRefs",
			paths:  []string{writeParentVariant(mcpConfig, mcpParents, "  parentRefs: []\n")},
			expErr: missingMCPParents,
		},
		{
			name:   "MCPRoute with omitted parentRefs",
			paths:  []string{writeParentVariant(mcpConfig, mcpParents, "")},
			expErr: missingMCPParents,
		},
		{
			name:   "AIGatewayRoute with numeric parent kind",
			paths:  []string{writeParentVariant(basicConfig, gatewayKind, "      kind: 42")},
			expErr: `AIGatewayRoute "envoy-ai-gateway-basic"`,
		},
		{
			name:   "AIGatewayRoute with scalar parentRefs",
			paths:  []string{writeParentVariant(basicConfig, aiParents, "  parentRefs: invalid\n")},
			expErr: `AIGatewayRoute "envoy-ai-gateway-basic"`,
		},
		{
			name:   "MCPRoute with numeric parent kind",
			paths:  []string{writeParentVariant(mcpConfig, gatewayKind, "      kind: 42")},
			expErr: `MCPRoute "mcp-route"`,
		},
		{
			name:   "MCPRoute with scalar parentRefs",
			paths:  []string{writeParentVariant(mcpConfig, mcpParents, "  parentRefs: invalid\n")},
			expErr: `MCPRoute "mcp-route"`,
		},
		{
			name:   "invalid parentRef kind",
			paths:  []string{"testdata/validate_invalid_parent_ref.yaml"},
			expErr: "config validation failed",
		},
		{
			name:   "file not found",
			paths:  []string{"testdata/does_not_exist.yaml"},
			expErr: "error reading file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := validate(context.Background(), &cmdValidate{Paths: tc.paths}, &stdout, &stderr)
			if tc.expErr != "" {
				require.ErrorContains(t, err, tc.expErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expOut, stdout.String())
			}
		})
	}
}

func TestValidateManyRoutes(t *testing.T) {
	for _, routeKind := range []string{"AIGatewayRoute", "MCPRoute"} {
		t.Run(routeKind, func(t *testing.T) {
			route, _, dependencies := readValidateFixture(t, routeKind)
			for _, count := range []int{100, 101} {
				t.Run(fmt.Sprint(count), func(t *testing.T) {
					routes := make([]*unstructured.Unstructured, 0, count)
					for i := range count {
						r := route.DeepCopy()
						r.SetName(fmt.Sprintf("route-%d", i))
						routes = append(routes, r)
					}
					routesPath := writeValidateObjects(t, "routes.yaml", routes)
					dependenciesPath := writeValidateObjects(t, "dependencies.yaml", dependencies)
					for _, paths := range [][]string{{routesPath, dependenciesPath}, {dependenciesPath, routesPath}} {
						var stdout bytes.Buffer
						err := validate(t.Context(), &cmdValidate{Paths: paths}, &stdout, io.Discard)
						require.NoError(t, err)
						require.Equal(t, "OK: config is valid\n", stdout.String())
					}
				})
			}
		})
	}
}

func TestValidateParentLimit(t *testing.T) {
	for _, routeKind := range []string{"AIGatewayRoute", "MCPRoute"} {
		t.Run(routeKind, func(t *testing.T) {
			for _, count := range []int{16, 17} {
				t.Run(fmt.Sprint(count), func(t *testing.T) {
					route, gateway, dependencies := readValidateFixture(t, routeKind)
					parents := make([]any, 0, count)
					for i := range count {
						gw := gateway.DeepCopy()
						gw.SetName(fmt.Sprintf("gateway-%d", i))
						dependencies = append(dependencies, gw)
						parents = append(parents, map[string]any{"name": gw.GetName(), "kind": "Gateway", "group": "gateway.networking.k8s.io"})
					}
					require.NoError(t, unstructured.SetNestedSlice(route.Object, parents, "spec", "parentRefs"))
					paths := []string{
						writeValidateObjects(t, "routes.yaml", []*unstructured.Unstructured{route}),
						writeValidateObjects(t, "dependencies.yaml", dependencies),
					}
					var stdout bytes.Buffer
					err := validate(t.Context(), &cmdValidate{Paths: paths}, &stdout, io.Discard)
					if count == 17 {
						require.ErrorContains(t, err, fmt.Sprintf("%s %q spec.parentRefs must contain at most 16 Gateway references", routeKind, route.GetName()))
						require.Empty(t, stdout.String())
					} else {
						require.NoError(t, err)
						require.Equal(t, "OK: config is valid\n", stdout.String())
					}
				})
			}
		})
	}
}

func readValidateFixture(t *testing.T, routeKind string) (route, gateway *unstructured.Unstructured, dependencies []*unstructured.Unstructured) {
	t.Helper()
	path := "testdata/translate_basic.in.yaml"
	if routeKind == "MCPRoute" {
		path = "testdata/validate_mcp_parent.yaml"
	}
	config, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, doc := range strings.Split(string(config), "\n---\n") {
		obj := &unstructured.Unstructured{}
		require.NoError(t, kyaml.Unmarshal([]byte(doc), &obj.Object))
		if obj.GetKind() == routeKind {
			route = obj
		} else {
			dependencies = append(dependencies, obj)
			if obj.GetKind() == "Gateway" {
				gateway = obj
			}
		}
	}
	require.NotNil(t, route)
	require.NotNil(t, gateway)
	return
}

func writeValidateObjects(t *testing.T, name string, objects []*unstructured.Unstructured) string {
	t.Helper()
	var buf bytes.Buffer
	for _, obj := range objects {
		doc, err := kyaml.Marshal(obj.Object)
		require.NoError(t, err)
		buf.WriteString("---\n")
		buf.Write(doc)
	}
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o600))
	return path
}
