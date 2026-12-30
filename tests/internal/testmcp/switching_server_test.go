// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package testmcp

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/mcpproxy"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

type traffic struct {
	Probes     int `json:"probes"`
	Calls      int `json:"calls"`
	Unexpected int `json:"unexpected"`
}

// Keep the Service and route unchanged so a configuration reload cannot
// substitute for invalidating the cached modern discovery result.
func TestAutoTransitions(t *testing.T) {
	handler, control := NewSwitchingBackend()
	backend := httptest.NewServer(handler)
	defer backend.Close()
	admin := httptest.NewServer(control)
	defer admin.Close()
	var endpoints []string
	for range 2 {
		cfg, mux, err := mcpproxy.NewMCPProxy(slog.Default(), metrics.NewMCP(noop.Meter{}, nil), tracingapi.NoopMCPTracer{}, nil, nil)
		require.NoError(t, err)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			require.NoError(t, cfg.ShutdownSessions(ctx))
		})
		route := filterapi.MCPRoute{
			Name: "switching", AutoTranslation: true,
			Backends: []filterapi.MCPBackend{{
				Name: "switching", ForwardHeaders: []filterapi.MCPHeaderForward{{Name: "X-Test-Run"}},
			}},
			DiscoveryProtocols: map[string]string{"switching": "auto"},
		}
		require.NoError(t, cfg.LoadConfig(t.Context(), &filterapi.Config{MCPConfig: &filterapi.MCPConfig{
			BackendListenerAddr: backend.URL, Routes: []filterapi.MCPRoute{route},
		}}))
		pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set(internalapi.MCPRouteHeader, "switching")
			mux.ServeHTTP(w, r)
		}))
		defer pod.Close()
		endpoints = append(endpoints, pod.URL)
	}
	// Repeat against the same proxies, with the first round's cache still warm.
	for range 2 {
		checkAutoTransitions(t, admin.URL, endpoints)
	}
}

func TestAutoClusterTransitions(t *testing.T) {
	control := os.Getenv("MCP_TEST_CONTROL")
	if control == "" {
		t.Skip("use run.sh to provision the test cluster")
	}
	checkAutoTransitions(t, control, strings.Fields(os.Getenv("MCP_TEST_ENDPOINTS")))
}

func checkAutoTransitions(t *testing.T, control string, endpoints []string) {
	t.Helper()
	require.Len(t, endpoints, 2)
	require.NotEqual(t, endpoints[0], endpoints[1])
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	counts := func(mode string) traffic {
		t.Helper()
		method, url := http.MethodGet, control
		if mode != "" {
			method, url = http.MethodPost, control+"?mode="+mode
		}
		req, err := http.NewRequestWithContext(ctx, method, url, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var got traffic
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
		return got
	}
	// Use a raw request with a unique ID. No client-side discovery or
	// retry should mask a replay or a silent downgrade by the gateway.
	// A forwarded header partitions discovery without a route reload.
	// Keep the same value throughout a round, including on cache hits.
	run := uuid.NewString()
	want := counts("")
	id := 0
	for _, step := range []struct {
		mode          string
		status, code  int
		probes, calls int
	}{
		{"denied", 502, -32603, 1, 0},
		{"wrong-id", 502, -32603, 1, 0},
		{"malformed", 502, -32603, 1, 0},
		{"legacy", 503, -32603, 1, 0}, // no approval for this route
		{"modern", 200, 0, 1, 1},
		{"modern", 200, 0, 0, 1},              // cache hit
		{"legacy", 200, -32022, 0, 1},         // stale result, no replay
		{"legacy", 503, -32603, 1, 0},         // rejection evicted the cache
		{"modern", 200, 0, 1, 1},              // upgrade again
		{"legacy-http400", 400, -32022, 0, 1}, // SDK transport error, no replay
		{"legacy-http400", 503, -32603, 1, 0}, // the next call must probe
		{"modern", 200, 0, 1, 1},
	} {
		require.Equal(t, want, counts(step.mode))
		for i, endpoint := range endpoints {
			id++
			t.Logf("request %d pod %d backend %s expect HTTP %d, code %d", id, i, step.mode, step.status, step.code)
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{
                "name":"switching__echo","arguments":{"text":"test"},"_meta":{
                "io.modelcontextprotocol/protocolVersion":"2026-07-28",
                "io.modelcontextprotocol/clientInfo":{"name":"probe","version":"1"},
                "io.modelcontextprotocol/clientCapabilities":{}}}}`, id)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/switching", strings.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json")
			req.Header.Set("Mcp-Method", "tools/call")
			req.Header.Set("Mcp-Name", "switching__echo")
			req.Header.Set("X-Test-Run", run)
			req.Header.Set("Mcp-Protocol-Version", modernProtocolVersion)
			resp, err := client.Do(req)
			require.NoError(t, err)
			data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			require.NoError(t, err)
			require.Equal(t, step.status, resp.StatusCode, string(data))
			var reply struct {
				ID    int `json:"id"`
				Error *struct {
					Code int                                 `json:"code"`
					Data *mcp.UnsupportedProtocolVersionData `json:"data"`
				} `json:"error"`
				Result *struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal(data, &reply))
			require.Equal(t, id, reply.ID, string(data))
			if step.code != 0 {
				require.Nil(t, reply.Result)
				require.NotNil(t, reply.Error)
				require.Equal(t, step.code, reply.Error.Code)
				if step.status == http.StatusBadRequest {
					require.Equal(t, &mcp.UnsupportedProtocolVersionData{
						Supported: []string{"2025-11-25"}, Requested: modernProtocolVersion,
					}, reply.Error.Data)
				}
			} else {
				require.Nil(t, reply.Error)
				require.NotNil(t, reply.Result)
				require.Len(t, reply.Result.Content, 1)
				require.Equal(t, "test", reply.Result.Content[0].Text)
			}
			want.Probes += step.probes
			want.Calls += step.calls
			require.Equal(t, want, counts(""), "unexpected backend traffic on request %d", id)
		}
	}
}

// The ordinary listener must stay legacy-only even when the mTLS
// fixture reuses this SDK server for stateful discovery.
func TestStatefulDiscovery(t *testing.T) {
	t.Setenv("TEST_API_KEY", "")
	t.Setenv("TEST_EXPECTED_CLAIM_HEADERS", "")
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", allow), func(t *testing.T) {
			server, s := NewServer(&Options{AllowStatefulDiscovery: allow, DisableLog: true})
			defer server.Close()
			discover := func(h http.Handler) string {
				t.Helper()
				body := `{"jsonrpc":"2.0","method":"server/discover","id":"probe","params":{"_meta":{
                    "io.modelcontextprotocol/protocolVersion":"2026-07-28",
                    "io.modelcontextprotocol/clientInfo":{"name":"probe","version":"1"},
                    "io.modelcontextprotocol/clientCapabilities":{}}}}`
				r := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Accept", "application/json, text/event-stream")
				r.Header.Set("Mcp-Method", "server/discover")
				r.Header.Set("Mcp-Protocol-Version", modernProtocolVersion)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				require.Equal(t, 200, rec.Code, rec.Body.String())
				require.Empty(t, rec.Header().Get("Mcp-Session-Id"))
				return rec.Body.String()
			}
			require.Contains(t, discover(server.Handler), `"code":-32601`)
			raw := discover(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{JSONResponse: true}))
			var reply struct {
				Result *mcp.DiscoverResult `json:"result"`
				Error  json.RawMessage     `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &reply))
			if allow {
				require.Empty(t, reply.Error)
				require.NotNil(t, reply.Result)
				require.Equal(t, "complete", string(reply.Result.ResultType))
				require.Contains(t, reply.Result.SupportedVersions, "2025-11-25")
				require.NotContains(t, reply.Result.SupportedVersions, modernProtocolVersion)
			} else {
				require.Nil(t, reply.Result)
				require.NotEmpty(t, reply.Error)
			}
		})
	}
}

func TestSwitchingToolContract(t *testing.T) {
	handler, control := NewSwitchingBackend()
	control.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/?mode=modern", nil))
	for _, tc := range []struct {
		name, header, tool, args string
		status                   int
	}{
		{"echo", "echo", "echo", `{"text":"test"}`, 200},
		{"missing header", "", "echo", `{"text":"test"}`, 400},
		{"wrong body", "echo", "other", `{"text":"test"}`, 400},
		{"wrong tool", "other", "other", `{"text":"test"}`, 400},
		{"prefix retained", "switching__echo", "switching__echo", `{"text":"test"}`, 400},
		{"missing text", "echo", "echo", `{}`, 400},
		{"wrong text", "echo", "echo", `{"text":"changed"}`, 400},
		{"extra argument", "echo", "echo", `{"text":"test","extra":"value"}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{
                "name":%q,"arguments":%s,"_meta":{
                "io.modelcontextprotocol/protocolVersion":"2026-07-28",
                "io.modelcontextprotocol/clientInfo":{"name":"probe","version":"1"},
                "io.modelcontextprotocol/clientCapabilities":{}}}}`, tc.tool, tc.args)
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			req.Header.Set(mcpMethodHeader, "tools/call")
			req.Header.Set(mcpProtocolVerHeader, modernProtocolVersion)
			if tc.header != "" {
				req.Header.Set(mcpNameHeader, tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
		})
	}
}
