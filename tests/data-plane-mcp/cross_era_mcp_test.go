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
	require.JSONEq(t, `{"tools":{}}`, string(response.Result.Capabilities))
	post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, http.StatusAccepted)
	tools := post(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, http.StatusOK)
	tool := defaultMCPBackendResourcePrefix + testmcp.ToolEcho.Tool.Name
	require.Contains(t, tools, tool)
	require.Contains(t, tools, "dumb-mcp-backend__"+testmcp.ToolDumbEcho.Tool.Name)
	reply := post(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":{"text":"hello"}}}`, tool), http.StatusOK)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"hello"}]}}`, reply)

	// Modern callers on this very same route must still get the native behavior.
	require.NotEmpty(t, env.modernCli.serverDiscover(t)["supportedVersions"])
	result := env.modernCli.callTool(t, tool, testmcp.ToolEchoArgs{Text: "modern"})
	require.Len(t, result.Content, 1)
	require.Equal(t, "modern", result.Content[0].Text)
}
