// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package dataplanemcp

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/tests/internal/testmcp"
)

// Exercise the legacy wire protocol explicitly. A dual-era SDK may otherwise
// negotiate the modern protocol and leave the adapter untested.
func TestLegacyToModernTools(t *testing.T) {
	env := newModernMCPEnv(t, 1200*time.Second, defaultMCPPath, true)
	const protocol = "2025-11-25"
	var token string
	post := func(body string, status int) string {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, env.baseURL, strings.NewReader(body))
		require.NoError(t, err)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			r.Header.Set("Mcp-Session-Id", token)
			r.Header.Set("MCP-Protocol-Version", protocol)
		}
		resp, err := http.DefaultClient.Do(r)
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, status, resp.StatusCode, string(data))
		if token == "" {
			token = resp.Header.Get("Mcp-Session-Id")
			require.NotEmpty(t, token)
		}
		return string(data)
	}
	init := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"legacy","version":"1"}}}`, http.StatusOK)
	var response struct {
		Result struct {
			ProtocolVersion string          `json:"protocolVersion"`
			Capabilities    json.RawMessage `json:"capabilities"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(init), &response))
	require.Equal(t, protocol, response.Result.ProtocolVersion)
	require.JSONEq(t, `{"tools":{},"prompts":{},"resources":{},"completions":{}}`, string(response.Result.Capabilities))
	post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, http.StatusAccepted)
	tools := post(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, http.StatusOK)
	tool := defaultMCPBackendResourcePrefix + testmcp.ToolEcho.Tool.Name
	require.Contains(t, tools, tool)
	require.Contains(t, tools, "dumb-mcp-backend__"+testmcp.ToolDumbEcho.Tool.Name)
	reply := post(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":{"text":"hello"}}}`, tool), http.StatusOK)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"hello"}]}}`, reply)

	// Exercise the same translated session across all single-round methods.
	rpc := func(id int, method, params string, dst any) {
		t.Helper()
		body := post(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, id, method, params), http.StatusOK)
		var rr struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &rr))
		require.Equal(t, id, rr.ID)
		require.NotEmpty(t, rr.Result, body)
		require.NotContains(t, body, "resultType")
		require.NotContains(t, body, "cacheScope")
		require.NoError(t, json.Unmarshal(rr.Result, dst))
	}
	var resources mcp.ListResourcesResult
	rpc(4, "resources/list", "{}", &resources)
	var uri string
	for _, resource := range resources.Resources {
		if resource.Name == defaultMCPBackendResourcePrefix+testmcp.DummyResource.Name {
			uri = resource.URI
		}
	}
	require.Equal(t, defaultMCPBackendResourceURIPrefix+testmcp.DummyResource.URI, uri)
	var read mcp.ReadResourceResult
	rpc(5, "resources/read", fmt.Sprintf(`{"uri":%q}`, uri), &read)
	require.Len(t, read.Contents, 1)
	require.Equal(t, uri, read.Contents[0].URI)
	require.Equal(t, []byte("dummy"), read.Contents[0].Blob)

	var templates mcp.ListResourceTemplatesResult
	rpc(6, "resources/templates/list", "{}", &templates)
	require.Len(t, templates.ResourceTemplates, 1)
	template := templates.ResourceTemplates[0].URITemplate
	require.Equal(t, defaultMCPBackendResourceURIPrefix+testmcp.DummyResourceTemplate.URITemplate, template)
	var prompts mcp.ListPromptsResult
	rpc(7, "prompts/list", "{}", &prompts)
	require.Len(t, prompts.Prompts, 1)
	prompt := prompts.Prompts[0]
	require.Equal(t, defaultMCPBackendResourcePrefix+testmcp.CodeReviewPrompt.Name, prompt.Name)
	require.Len(t, prompt.Arguments, 1)
	arg := prompt.Arguments[0].Name
	var get mcp.GetPromptResult
	rpc(8, "prompts/get", fmt.Sprintf(`{"name":%q,"arguments":{%q:"1+1"}}`, prompt.Name, arg), &get)
	require.Len(t, get.Messages, 1)
	require.Equal(t, &mcp.TextContent{Text: "Please review the following code: 1+1"}, get.Messages[0].Content)
	var promptResult, resourceResult mcp.CompleteResult
	rpc(9, "completion/complete", fmt.Sprintf(`{"ref":{"type":"ref/prompt","name":%q},"argument":{"name":%q,"value":"pr"}}`, prompt.Name, arg), &promptResult)
	require.Equal(t, []string{"print()", "printf()"}, promptResult.Completion.Values)
	rpc(10, "completion/complete", fmt.Sprintf(`{"ref":{"type":"ref/resource","uri":%q},"argument":{"name":"name","value":"23"}}`, template), &resourceResult)
	require.Equal(t, []string{"file:///23.txt"}, resourceResult.Completion.Values)
	invalid := post(fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"method":"completion/complete","params":{"ref":{"type":"ref/prompt","name":%q},"argument":{"name":"unknown","value":"pr"}}}`, prompt.Name), http.StatusOK)
	require.Contains(t, invalid, `"code":-32602`)

	// Modern callers on this very same route must still get the native behavior.
	require.NotEmpty(t, env.modernCli.serverDiscover(t)["supportedVersions"])
	result := env.modernCli.callTool(t, tool, testmcp.ToolEchoArgs{Text: "modern"})
	require.Len(t, result.Content, 1)
	require.Equal(t, "modern", result.Content[0].Text)
}
