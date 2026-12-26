// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

const (
	legacyInit    = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"sampling":{}},"clientInfo":{"name":"old","version":"1"}}}`
	legacyList    = `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
	legacyCall    = `{"jsonrpc":"2.0","id":"call","method":"tools/call","params":{"name":"b__echo","arguments":{"n":9007199254740991,"unmirrored":9007199254740993,"info":{"who":"你好"}},"extra":true,"_meta":{"io.modelcontextprotocol/clientCapabilities":{"sampling":{}},"trace-test":"keep"}}}`
	toolDiscovery = `{"supportedVersions":["2026-07-28"],"capabilities":{"tools":{"listChanged":true},"prompts":{},"resources":{"subscribe":true}},"instructions":"example"}`
	listedTools   = `{"tools":[{"name":"echo","inputSchema":{"type":"object","properties":{"n":{"type":"integer","x-mcp-header":"Num"},"info":{"type":"object","properties":{"who":{"type":"string","x-mcp-header":"Who"}}}}}}]}`
)

func testTranslationGateway(t *testing.T, addr string, route *filterapi.MCPRoute) http.Handler {
	t.Helper()
	return testTranslationGatewayMetrics(t, addr, route, stubMetrics{})
}

func testTranslationGatewayMetrics(t *testing.T, addr string, route *filterapi.MCPRoute, recorder metrics.MCPMetrics) http.Handler {
	t.Helper()
	cfg, mux, err := NewMCPProxy(slog.Default(), recorder, noopTracer, NewPBKDF2AesGcmSessionCrypto("shared", 100), nil)
	require.NoError(t, err)
	require.NoError(t, cfg.LoadConfig(t.Context(), &filterapi.Config{MCPConfig: &filterapi.MCPConfig{BackendListenerAddr: addr, Routes: []filterapi.MCPRoute{*route}}}))
	return mux
}

func testTranslationRequest(t *testing.T, h http.Handler, method, sessionID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, "/mcp", strings.NewReader(body))
	req.Header.Set(internalapi.MCPRouteHeader, "route")
	req.Header.Set(internalapi.MCPSubjectHeader, "user")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Backend-Auth", "caller")
	req.Header.Set("Mcp-Param-Spoof", "forged")
	if sessionID != "" {
		req.Header.Set(sessionIDHeader, sessionID)
		req.Header.Set(mcpProtocolVersionHeader, protocolVersion20251125)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func translationRoute() *filterapi.MCPRoute {
	return &filterapi.MCPRoute{Name: "route", LegacyToModern: true, ForwardHeaders: []string{"X-Backend-Auth"}, Backends: []filterapi.MCPBackend{{Name: "b"}}}
}

func TestTranslatedLegacyToolSession(t *testing.T) {
	var calls, probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "caller", r.Header.Get("X-Backend-Auth"))
		assert.Equal(t, "b", r.Header.Get(internalapi.MCPBackendHeader))
		assert.Equal(t, protocolVersion20260728, r.Header.Get(mcpProtocolVersionHeader))
		assert.Empty(t, r.Header.Values(sessionIDHeader))
		assert.Empty(t, r.Header.Values(lastEventIDHeader))
		assert.Empty(t, r.Header.Values("Mcp-Param-Spoof"))
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta      map[string]json.RawMessage `json:"_meta"`
				Name      string                     `json:"name"`
				Arguments json.RawMessage            `json:"arguments"`
				Extra     bool                       `json:"extra"`
			} `json:"params"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
			return
		}
		assert.Equal(t, msg.Method, r.Header.Get(mcpMethodHeader))
		assert.JSONEq(t, `"2026-07-28"`, string(msg.Params.Meta[metaProtocolVersion]))
		assert.JSONEq(t, `{}`, string(msg.Params.Meta[metaClientCapabilities]))
		var result string
		switch msg.Method {
		case "server/discover":
			probes.Add(1)
			result = toolDiscovery
		case "tools/list":
			result = listedTools
		case "tools/call":
			calls.Add(1)
			assert.Equal(t, "echo", msg.Params.Name)
			assert.Equal(t, "echo", r.Header.Get(mcpNameHeader))
			assert.Equal(t, "9007199254740991", r.Header.Get("Mcp-Param-Num"))
			assert.Equal(t, "=?base64?5L2g5aW9?=", r.Header.Get("Mcp-Param-Who"))
			assert.Contains(t, string(msg.Params.Arguments), "9007199254740993")
			assert.True(t, msg.Params.Extra)
			assert.JSONEq(t, `"keep"`, string(msg.Params.Meta["trace-test"]))
			result = `{"resultType":"complete","ttlMs":50,"cacheScope":"public","content":[{"type":"text","text":"ok"}],"structuredContent":{"x":1}}`
		default:
			t.Errorf("unexpected upstream method %s", msg.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)
	}))
	defer server.Close()
	route := translationRoute()
	route.DiscoveryProtocols = map[string]string{"b": protocolVersion20260728}
	route.ForwardHeaders = append(route.ForwardHeaders, sessionIDHeader, "Mcp-Param-Spoof")
	a := testTranslationGateway(t, server.URL, route)
	b := testTranslationGateway(t, server.URL, route)
	init := testTranslationRequest(t, a, http.MethodPost, "", legacyInit)
	require.Equal(t, http.StatusOK, init.Code, init.Body.String())
	token := init.Header().Get(sessionIDHeader)
	require.NotEmpty(t, token)
	var got struct {
		Result struct {
			Version string          `json:"protocolVersion"`
			Caps    json.RawMessage `json:"capabilities"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(init.Body.Bytes(), &got))
	require.Equal(t, protocolVersion20251125, got.Result.Version)
	require.JSONEq(t, `{"tools":{},"resources":{},"prompts":{}}`, string(got.Result.Caps))

	post := func(body string) *httptest.ResponseRecorder {
		return testTranslationRequest(t, b, http.MethodPost, token, body)
	}
	require.Equal(t, http.StatusAccepted, post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`).Code)
	list := post(legacyList)
	require.Equal(t, 200, list.Code, list.Body.String())
	require.Contains(t, list.Body.String(), "b__echo")
	require.NotContains(t, list.Body.String(), "resultType")
	call := post(legacyCall)
	require.Equal(t, 200, call.Code, call.Body.String())
	require.JSONEq(t, `{"jsonrpc":"2.0","id":"call","result":{"content":[{"type":"text","text":"ok"}],"structuredContent":{"x":1}}}`, call.Body.String())
	require.Contains(t, post(`{"jsonrpc":"2.0","id":7,"method":"resources/subscribe"}`).Body.String(), "-32601")
	require.Equal(t, 405, testTranslationRequest(t, b, http.MethodGet, token, "").Code)
	require.Equal(t, 200, testTranslationRequest(t, b, http.MethodDelete, token, "").Code)
	route.LegacyToModern = false
	old := testTranslationGateway(t, server.URL, route)
	require.Equal(t, 404, testTranslationRequest(t, old, http.MethodPost, token, legacyCall).Code)
	require.EqualValues(t, 1, calls.Load())
	require.EqualValues(t, 1, probes.Load())
}

func TestTranslatedToolFailuresAreNotRetried(t *testing.T) {
	for _, tc := range []struct {
		name               string
		status             int
		response, expected string
	}{
		{"input required", 200, `"result":{"resultType":"input_required","requestState":"opaque"}`, "-32603"},
		{"backend error", 400, `"error":{"code":-32602,"message":"invalid input"}`, "-32602"},
		{"temporary redirect", 307, `"error":{"code":-32603,"message":"redirect"}`, "-32603"},
		{"permanent redirect", 308, `"error":{"code":-32603,"message":"redirect"}`, "-32603"},
		{"outage", 503, `"error":{"code":-32603,"message":"down"}`, "-32603"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				var msg struct {
					ID json.RawMessage `json:"id"`
				}
				if !assert.NoError(t, json.Unmarshal(body, &msg)) {
					return
				}
				payload := `"result":` + toolDiscovery
				switch r.Header.Get(mcpMethodHeader) {
				case "server/discover":
				case "tools/list":
					payload = `"result":` + listedTools
				case "tools/call":
					calls.Add(1)
					payload = tc.response
					if tc.status == 307 || tc.status == 308 {
						w.Header().Set("Location", "/redirect")
					}
					w.WriteHeader(tc.status)
				default:
					t.Error("unexpected protocol fallback")
				}
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, msg.ID, payload)
			}))
			defer server.Close()
			h := testTranslationGateway(t, server.URL, translationRoute())
			init := testTranslationRequest(t, h, http.MethodPost, "", legacyInit)
			rr := testTranslationRequest(t, h, http.MethodPost, init.Header().Get(sessionIDHeader), legacyCall)
			require.Contains(t, rr.Body.String(), tc.expected)
			require.NotContains(t, rr.Body.String(), "opaque")
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestTranslationRespectsAuthorization(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "server/discover", r.Header.Get(mcpMethodHeader))
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			return
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, toolDiscovery)
	}))
	defer server.Close()

	route := translationRoute()
	deny := &filterapi.MCPRouteAuthorization{DefaultAction: filterapi.AuthorizationActionDeny}
	route.BackendSelector = deny
	h := testTranslationGateway(t, server.URL, route)
	require.Equal(t, http.StatusForbidden, testTranslationRequest(t, h, http.MethodPost, "", legacyInit).Code)
	require.Zero(t, requests.Load(), "an excluded backend must not be probed")

	route.BackendSelector = nil
	route.Authorization = deny
	h = testTranslationGateway(t, server.URL, route)
	init := testTranslationRequest(t, h, http.MethodPost, "", legacyInit)
	require.Equal(t, http.StatusOK, init.Code)
	token := init.Header().Get(sessionIDHeader)
	require.Equal(t, http.StatusForbidden, testTranslationRequest(t, h, http.MethodPost, token, legacyCall).Code)
	route.Authorization = nil
	route.Backends[0].ToolSelector = &filterapi.MCPToolSelector{Include: []string{"other"}}
	h = testTranslationGateway(t, server.URL, route)
	require.Equal(t, http.StatusBadRequest, testTranslationRequest(t, h, http.MethodPost, token, legacyCall).Code)
	require.EqualValues(t, 1, requests.Load(), "a denied tool must not trigger a schema lookup or invocation")
}

func TestTranslatedSessionRejectsIncompatibleDiscovery(t *testing.T) {
	for _, response := range []string{
		`{"supportedVersions":["2025-11-25"],"capabilities":{"tools":{}}}`,
		`{"supportedVersions":["2026-07-28"]}`,
		`{}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "server/discover", r.Header.Get(mcpMethodHeader))
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
				return
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, response)
		}))
		t.Cleanup(server.Close)
		for _, protocols := range []map[string]string{nil, {"b": protocolVersion20260728}} {
			route := translationRoute()
			route.DiscoveryProtocols = protocols
			h := testTranslationGateway(t, server.URL, route)
			rr := testTranslationRequest(t, h, http.MethodPost, "", legacyInit)
			require.Equal(t, http.StatusInternalServerError, rr.Code)
			require.Empty(t, rr.Header().Get(sessionIDHeader))
		}
	}
}

func TestModernBackendMarkerDoesNotAliasLegacy(t *testing.T) {
	entries := []compositeSessionEntry{{backendName: "a"}, {backendName: "b", sessionID: modernBackendMarker}, {backendName: "c", modern: true}}
	sid := clientToGatewaySessionIDFromEntries("user@example.org", entries, "route")
	decoded, route, subject, err := sid.backendSessionIDs()
	require.NoError(t, err)
	require.Equal(t, "user@example.org", subject)
	require.Equal(t, "route", route)
	require.False(t, decoded["a"].modern)
	require.False(t, decoded["b"].modern)
	require.Equal(t, gatewayToMCPServerSessionID(modernBackendMarker), decoded["b"].sessionID)
	require.True(t, decoded["c"].modern)
	require.Empty(t, decoded["c"].sessionID)
}

type translatedTestRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Cursor string          `json:"cursor"`
		Score  json.RawMessage `json:"score"`
		Meta   map[string]any  `json:"_meta"`
	} `json:"params"`
	backend string
}

// Discovery is common to every session. Returning an empty string lets a test
// stream its own response instead of writing a JSON result.
func translatedTestSession(t *testing.T, route *filterapi.MCPRoute, recorder metrics.MCPMetrics, respond func(http.ResponseWriter, translatedTestRequest) string) func(string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg translatedTestRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
			return
		}
		msg.backend = r.Header.Get(internalapi.MCPBackendHeader)
		result := toolDiscovery
		if msg.Method != "server/discover" {
			result = respond(w, msg)
		}
		if result != "" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)
		}
	}))
	t.Cleanup(server.Close)
	h := testTranslationGatewayMetrics(t, server.URL, route, recorder)
	init := testTranslationRequest(t, h, http.MethodPost, "", legacyInit)
	token := init.Header().Get(sessionIDHeader)
	require.NotEmpty(t, token, init.Body.String())
	return func(body string) string {
		return testTranslationRequest(t, h, http.MethodPost, token, body).Body.String()
	}
}

func TestTranslatedSSEStopsAtMatchingResponse(t *testing.T) {
	for _, tc := range []struct{ name, terminal, want string }{
		{"complete", `"result":{"resultType":"complete","content":[]}`, `"content":[]`},
		{"error", `"error":{"code":-32602,"message":"bad input"}`, `"code":-32602`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			var calls atomic.Int32
			post := translatedTestSession(t, translationRoute(), stubMetrics{}, func(w http.ResponseWriter, msg translatedTestRequest) string {
				if msg.Method == "tools/list" {
					return listedTools
				}
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: "+`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":1,"progress":0.5}}`+"\n\n")
				_, _ = fmt.Fprint(w, "data: "+`{"jsonrpc":"2.0","id":"other","result":{"unexpected":true}}`+"\n\n")
				_, _ = fmt.Fprintf(w, "data: "+`{"jsonrpc":"2.0","id":%s,%s}`+"\n\n", msg.ID, tc.terminal)
				w.(http.Flusher).Flush()
				<-release
				return ""
			})
			done := make(chan string, 1)
			go func() { done <- post(legacyCall) }()
			select {
			case rr := <-done:
				require.Contains(t, rr, tc.want)
				require.NotContains(t, rr, "notifications/progress")
				require.NotContains(t, rr, "unexpected")
				require.EqualValues(t, 1, calls.Load())
			case <-time.After(3 * time.Second):
				t.Fatal("translated call waited for EOF")
			}
		})
	}
}

func TestTranslatedPagination(t *testing.T) {
	route := translationRoute()
	route.Backends = append(route.Backends, filterapi.MCPBackend{Name: "c"})
	for i := range route.Backends {
		route.Backends[i].ToolSelector = &filterapi.MCPToolSelector{Include: []string{"echo"}}
	}
	var pages, calls atomic.Int32
	post := translatedTestSession(t, route, stubMetrics{}, func(_ http.ResponseWriter, msg translatedTestRequest) string {
		if msg.Method == "tools/call" {
			calls.Add(1)
			return `{"content":[]}`
		}
		pages.Add(1)
		assert.Equal(t, protocolVersion20260728, msg.Params.Meta[metaProtocolVersion])
		assert.NotNil(t, msg.Params.Meta[metaClientInfo])
		if msg.Params.Cursor == "" {
			return fmt.Sprintf(`{"tools":[{"name":"hidden","inputSchema":{"type":"object"}}],"nextCursor":"%s-next"}`, msg.backend)
		}
		assert.Equal(t, msg.backend+"-next", msg.Params.Cursor)
		return listedTools
	})
	list := post(legacyList)
	require.Contains(t, list, "b__echo")
	require.Contains(t, list, "c__echo")
	require.NotContains(t, list, "hidden")
	require.EqualValues(t, 4, pages.Load())
	require.Contains(t, post(legacyCall), `"content":[]`)
	require.EqualValues(t, 6, pages.Load())
	require.EqualValues(t, 1, calls.Load())
	require.Contains(t, post(`{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{"cursor":"foreign"}}`), "-32602")
	require.EqualValues(t, 6, pages.Load())
}

func TestTranslatedPaginationBounds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int32
	}{{"cycle", 2}, {"limit", 32}} {
		t.Run(tc.name, func(t *testing.T) {
			var pages atomic.Int32
			post := translatedTestSession(t, translationRoute(), stubMetrics{}, func(_ http.ResponseWriter, _ translatedTestRequest) string {
				n := pages.Add(1)
				if tc.name == "cycle" {
					n = 1
				}
				return fmt.Sprintf(`{"tools":[],"nextCursor":"%d"}`, n)
			})
			require.Contains(t, post(legacyList), "-32603")
			require.Equal(t, tc.limit, pages.Load())
		})
	}
}

func TestTranslatedSchemaChecksBeforeInvocation(t *testing.T) {
	var calls atomic.Int32
	post := translatedTestSession(t, translationRoute(), stubMetrics{}, func(_ http.ResponseWriter, msg translatedTestRequest) string {
		if msg.Method == "tools/list" {
			return `{"tools":[
				{"name":"invalid","inputSchema":{"type":"object","properties":{"x":{"type":"number","x-mcp-header":"Size"}}}},
				{"name":"echo","inputSchema":{"type":"object","properties":{"n":{"type":"integer","x-mcp-header":"N"},"payload":true,"info":{"type":["string","object"],"properties":{"k":{"type":"string"}}}}}}
			]}`
		}
		calls.Add(1)
		return `{"content":[]}`
	})
	list := post(legacyList)
	require.NotContains(t, list, "b__invalid")
	require.Contains(t, list, "b__echo")
	require.Contains(t, post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"b__invalid"}}`), "-32602")
	require.Contains(t, post(strings.Replace(legacyCall, "9007199254740991", "9007199254740993", 1)), "-32602")
	require.Zero(t, calls.Load())
	require.Contains(t, post(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"b__echo","arguments":{"info":"text","payload":false}}}`), `"content":[]`)
	require.EqualValues(t, 1, calls.Load())
}

func TestTranslatedConcurrentSchemaRequestIDs(t *testing.T) {
	ids := make(chan string, 2)
	release := make(chan struct{})
	post := translatedTestSession(t, translationRoute(), stubMetrics{}, func(_ http.ResponseWriter, msg translatedTestRequest) string {
		if msg.Method == "tools/list" {
			ids <- string(msg.ID)
			<-release
			return listedTools
		}
		return `{"content":[]}`
	})
	done := make(chan string, 2)
	for _, id := range []string{"A", "B"} {
		go func() { done <- post(strings.Replace(legacyCall, `"id":"call"`, `"id":"`+id+`"`, 1)) }()
	}
	var seen []string
	for range 2 {
		select {
		case id := <-ids:
			seen = append(seen, id)
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("did not observe both outstanding schema requests")
		}
	}
	close(release)
	for range 2 {
		require.Contains(t, <-done, `"content":[]`)
	}
	require.NotEqual(t, seen[0], seen[1])
}

type translatedTestMetrics struct {
	stubMetrics
	initialized, capabilities, rejected, unnamed atomic.Int32
}

func (m *translatedTestMetrics) WithRequestAttributes(*http.Request) metrics.MCPMetrics { return m }
func (m *translatedTestMetrics) WithBackend(string) metrics.MCPMetrics                  { return m }
func (m *translatedTestMetrics) RecordServerCapabilities(context.Context, *mcp.ServerCapabilities, mcp.Params) {
	m.capabilities.Add(1)
}

func (m *translatedTestMetrics) RecordMethodCount(_ context.Context, method string, _ mcp.Params) {
	switch method {
	case "initialize":
		m.initialized.Add(1)
	case "":
		m.unnamed.Add(1)
	}
}

func (m *translatedTestMetrics) RecordMethodErrorCount(_ context.Context, method string, _ mcp.Params, status metrics.MCPStatusType) {
	if method == "resources/subscribe" && status == metrics.MCPStatusError {
		m.rejected.Add(1)
	}
}

func TestTranslatedMetrics(t *testing.T) {
	recorder := &translatedTestMetrics{}
	route := translationRoute()
	route.Backends = append(route.Backends, filterapi.MCPBackend{Name: "c"})
	post := translatedTestSession(t, route, recorder, func(http.ResponseWriter, translatedTestRequest) string {
		t.Error("unexpected upstream message")
		return ""
	})
	require.EqualValues(t, 2, recorder.initialized.Load())
	require.EqualValues(t, 2, recorder.capabilities.Load())
	require.Empty(t, post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	require.Contains(t, post(`{"jsonrpc":"2.0","id":7,"method":"resources/subscribe"}`), "-32601")
	require.EqualValues(t, 1, recorder.rejected.Load())
	require.Zero(t, recorder.unnamed.Load())
}
