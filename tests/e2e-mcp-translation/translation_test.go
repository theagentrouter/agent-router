// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translation_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const (
	legacy = "2025-11-25"
	modern = "2026-07-28"
)

// The harness compiles the same assertions with a legacy-only SDK and
// the repository SDK. Check the negotiated version to catch silent fallback.
func TestTranslation(t *testing.T) {
	version := os.Getenv("MCP_TEST_VERSION")
	if version == "" {
		t.Skip("use run.sh to provision the test cluster")
	}
	require.Contains(t, []string{legacy, modern}, version)
	endpoints := strings.Fields(os.Getenv("MCP_TEST_ENDPOINTS"))
	require.Len(t, endpoints, 2)
	prefix := os.Getenv("MCP_TEST_PREFIX")
	require.Contains(t, []string{"", "auto-"}, prefix)
	routes := map[string][]string{"modern": {"modern"}}
	if version == legacy {
		routes["native"] = []string{"native"}
	} else if os.Getenv("MCP_TEST_WITHDRAWN") == "" {
		routes["legacy"] = []string{"legacy", "second"}
	}

	for i, addr := range endpoints {
		for route, backends := range routes {
			t.Run(fmt.Sprintf("pod%d/%s/%s", i, version, prefix+route), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				client := mcp.NewClient(&mcp.Implementation{Name: "translation", Version: "1"}, nil)
				cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
					Endpoint: addr + "/" + prefix + route, DisableStandaloneSSE: true, MaxRetries: -1,
					HTTPClient: &http.Client{Transport: peerTransport(strings.TrimPrefix(endpoints[1-i], "http://"))},
				}, nil)
				require.NoError(t, err)
				defer func() { require.NoError(t, cs.Close()) }()
				require.Equal(t, version, cs.InitializeResult().ProtocolVersion)
				if version == legacy {
					require.NotEmpty(t, cs.ID())
					peer := endpoints[1-i]
					other := "native"
					if route == "native" {
						other = "modern"
					}
					rejectCrossRoute(ctx, t, peer+"/"+prefix+other, cs.ID())
				} else {
					require.Empty(t, cs.ID())
				}
				for _, backend := range backends {
					exercise(ctx, t, cs, backend)
				}
			})
		}
	}
}

// Reuse the encrypted ID on the other Pod without another initialize.
type peerTransport string

func (p peerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Mcp-Session-Id") != "" {
		r = r.Clone(r.Context())
		r.URL.Host = string(p)
		r.Host = r.URL.Host
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A valid ID must not authorize even a read-only operation on another route.
func rejectCrossRoute(ctx context.Context, t *testing.T, url, id string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(
		`{"jsonrpc":"2.0","id":42,"method":"tools/list","params":{}}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", legacy)
	req.Header.Set("Mcp-Session-Id", id)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "session ID was issued for a different route")
}

func exercise(ctx context.Context, t *testing.T, cs *mcp.ClientSession, backend string) {
	t.Helper()
	tools, err := cs.ListTools(ctx, nil)
	require.NoError(t, err)
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	echo := backend + "__echo"
	require.Contains(t, names, echo)
	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: echo, Arguments: map[string]any{"text": t.Name()}})
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Equal(t, []mcp.Content{&mcp.TextContent{Text: t.Name()}}, result.Content)

	resources, err := cs.ListResources(ctx, nil)
	require.NoError(t, err)
	var uris []string
	for _, resource := range resources.Resources {
		uris = append(uris, resource.URI)
	}
	uri := backend + "+file:///dummy.txt"
	require.Contains(t, uris, uri)
	read, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	require.NoError(t, err)
	require.Len(t, read.Contents, 1)
	require.Equal(t, uri, read.Contents[0].URI)
	require.Equal(t, []byte("dummy"), read.Contents[0].Blob)
	templates, err := cs.ListResourceTemplates(ctx, nil)
	require.NoError(t, err)
	var patterns []string
	for _, tpl := range templates.ResourceTemplates {
		patterns = append(patterns, tpl.URITemplate)
	}
	template := backend + "+file:///{name}.txt"
	require.Contains(t, patterns, template)

	prompts, err := cs.ListPrompts(ctx, nil)
	require.NoError(t, err)
	var promptNames []string
	for _, prompt := range prompts.Prompts {
		promptNames = append(promptNames, prompt.Name)
	}
	review := backend + "__code_review"
	require.Contains(t, promptNames, review)
	get, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: review, Arguments: map[string]string{"Code": "1+1"}})
	require.NoError(t, err)
	require.Len(t, get.Messages, 1)
	require.Equal(t, &mcp.TextContent{Text: "Please review the following code: 1+1"}, get.Messages[0].Content)

	// The existing fixtures have distinct completion handlers.
	promptValues := []string{"python", "pytorch", "pyside"}
	resourceValues := []string{"file:///{name}.txt"}
	if backend == "modern" {
		promptValues = []string{"print()", "printf()"}
		resourceValues = []string{"file:///23.txt"}
	}
	for _, tc := range []struct {
		ref         *mcp.CompleteReference
		name, value string
		want        []string
	}{
		{&mcp.CompleteReference{Type: "ref/prompt", Name: review}, "Code", "pr", promptValues},
		{&mcp.CompleteReference{Type: "ref/resource", URI: template}, "name", "23", resourceValues},
	} {
		out, err := cs.Complete(ctx, &mcp.CompleteParams{Ref: tc.ref, Argument: mcp.CompleteParamsArgument{Name: tc.name, Value: tc.value}})
		require.NoError(t, err)
		require.Equal(t, tc.want, out.Completion.Values)
	}
}

// Both old route configurations can pass the SDK operations on a new
// path. Only Auto probes before serving a direct modern tools/list.
func TestAutoRouteDiscovery(t *testing.T) {
	if os.Getenv("MCP_TEST_VERSION") != modern || os.Getenv("MCP_TEST_PREFIX") != "auto-" {
		t.Skip("requires the Auto routes")
	}
	endpoints := strings.Fields(os.Getenv("MCP_TEST_ENDPOINTS"))
	require.Len(t, endpoints, 2)
	require.NotEqual(t, endpoints[0], endpoints[1])
	for i, endpoint := range endpoints {
		for _, route := range []string{"native", "modern"} {
			t.Run(fmt.Sprintf("pod%d/%s", i, route), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/auto-"+route, strings.NewReader(
					`{"jsonrpc":"2.0","id":17,"method":"tools/list","params":{"_meta":{
                    "io.modelcontextprotocol/protocolVersion":"2026-07-28",
                    "io.modelcontextprotocol/clientInfo":{"name":"probe","version":"1"},
                    "io.modelcontextprotocol/clientCapabilities":{}}}}`))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json")
				req.Header.Set("Mcp-Protocol-Version", modern)
				req.Header.Set("Mcp-Method", "tools/list")
				req.Header.Set("X-Test-Deny-Discovery", "1")
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
				require.NoError(t, err)
				require.Equal(t, http.StatusBadGateway, resp.StatusCode, string(body))
				require.JSONEq(t, `{"jsonrpc":"2.0","id":17,"error":{"code":-32603,"message":"could not determine a single MCP backend protocol era"}}`, string(body))
			})
		}
	}
}
