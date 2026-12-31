// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

const catalogDiscovery = `{"supportedVersions":["2026-07-28"],"capabilities":{"prompts":{"listChanged":true},"resources":{"subscribe":true,"listChanged":true},"completions":{},"logging":{}}}`

func TestTranslatedCatalogSession(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta      map[string]any    `json:"_meta"`
				URI       string            `json:"uri"`
				Name      string            `json:"name"`
				Reference map[string]string `json:"ref"`
				Extra     json.RawMessage   `json:"extra"`
				Arguments map[string]string `json:"arguments"`
			} `json:"params"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
			return
		}
		requests.Add(1)
		assert.Equal(t, msg.Method, r.Header.Get(mcpMethodHeader))
		assert.Equal(t, protocolVersion20260728, r.Header.Get(mcpProtocolVersionHeader))
		assert.Equal(t, protocolVersion20260728, msg.Params.Meta[metaProtocolVersion])
		assert.Equal(t, "caller", r.Header.Get("X-Backend-Auth"))
		assert.Empty(t, r.Header.Values(sessionIDHeader))
		assert.Empty(t, r.Header.Values("Mcp-Param-Spoof"))
		name := r.Header.Get(mcpNameHeader)
		var result string
		switch msg.Method {
		case "server/discover":
			result = catalogDiscovery
		case "resources/read":
			assert.Equal(t, "ui://widget", msg.Params.URI)
			assert.Equal(t, msg.Params.URI, name)
			assert.Equal(t, "9007199254740993", string(msg.Params.Extra))
			assert.Equal(t, "keep", msg.Params.Meta["trace-test"])
			result = `{"resultType":"complete","cacheScope":"public","ttlMs":123,"contents":[{"uri":"ui://widget","text":"example"},{"uri":"file:///x","blob":"eA=="}]}`
		case "prompts/get":
			assert.Equal(t, "review", msg.Params.Name)
			assert.Equal(t, msg.Params.Name, name)
			assert.Equal(t, "1+1", msg.Params.Arguments["code"])
			result = `{"resultType":"complete","messages":[{"role":"user","content":{"type":"resource_link","uri":"file:///x","name":"x"}},{"role":"user","content":{"type":"resource","resource":{"uri":"ui://widget","text":"hello"}}}]}`
		case "completion/complete":
			assert.Empty(t, name)
			assert.Equal(t, "keep", msg.Params.Reference["x-ref"])
			switch msg.Params.Reference["type"] {
			case "ref/resource":
				assert.Equal(t, "file:///{id}", msg.Params.Reference["uri"])
			case "ref/prompt":
				assert.Equal(t, "review", msg.Params.Reference["name"])
			default:
				t.Error("unexpected reference")
			}
			result = `{"resultType":"complete","completion":{"values":["example"]}}`
		default:
			t.Errorf("unexpected backend method %q", msg.Method)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)
	}))
	defer server.Close()
	route := translationRoute()
	route.ForwardHeaders = append(route.ForwardHeaders, sessionIDHeader, "Mcp-Param-Spoof")
	first := testTranslationGateway(t, server.URL, route)
	init := testTranslationRequest(t, first, http.MethodPost, "", legacyInit)
	token := init.Header().Get(sessionIDHeader)
	require.NotEmpty(t, token)
	var handshake struct {
		Result struct {
			Caps json.RawMessage `json:"capabilities"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(init.Body.Bytes(), &handshake))
	require.JSONEq(t, `{"prompts":{},"resources":{},"completions":{}}`, string(handshake.Result.Caps))

	second := testTranslationGateway(t, server.URL, route)
	post := func(method, params string) string {
		t.Helper()
		r := testTranslationRequest(t, second, http.MethodPost, token, fmt.Sprintf(`{"jsonrpc":"2.0","method":%q,"id":"req","params":%s}`, method, params))
		require.Equal(t, http.StatusOK, r.Code, r.Body.String())
		return r.Body.String()
	}
	read := post("resources/read", `{"uri":"ui://b/widget","extra":9007199254740993,"_meta":{"trace-test":"keep"}}`)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":"req","result":{"contents":[{"uri":"ui://b/widget","text":"example"},{"uri":"b+file:///x","blob":"eA=="}]}}`, read)
	prompt := post("prompts/get", `{"name":"b__review","arguments":{"code":"1+1"}}`)
	require.Contains(t, prompt, "b+file:///x")
	require.Contains(t, prompt, "ui://b/widget")
	require.NotContains(t, prompt, "resultType")
	for _, ref := range []string{`{"type":"ref/resource","uri":"b+file:///{id}","x-ref":"keep"}`, `{"type":"ref/prompt","name":"b__review","x-ref":"keep"}`} {
		require.JSONEq(t, `{"jsonrpc":"2.0","id":"req","result":{"completion":{"values":["example"]}}}`, post("completion/complete", fmt.Sprintf(`{"ref":%s,"argument":{"name":"id","value":"a"}}`, ref)))
	}
	require.Contains(t, post("tools/call", `{"name":"b__echo"}`), "-32601")
	require.Contains(t, post("resources/read", `{"uri":"b+file:///x","requestState":"unsafe"}`), "-32602")
	badRef := testTranslationRequest(t, second, http.MethodPost, token, `{"jsonrpc":"2.0","id":2,"method":"completion/complete","params":{"ref":{"type":"ref/other"}}}`)
	require.Equal(t, http.StatusBadRequest, badRef.Code)
	require.Contains(t, post("resources/subscribe", `{"uri":"b+file:///x"}`), "-32601")
	require.EqualValues(t, 5, requests.Load())
}

func TestTranslatedCatalogPaginationAndFilters(t *testing.T) {
	route := translationRoute()
	route.Backends[0].PromptSelector = &filterapi.MCPPromptSelector{Include: []string{"public"}}
	route.Backends = append(route.Backends, filterapi.MCPBackend{Name: "c"})
	allowB := `request.mcp.backend == "b" && (request.mcp.method.endsWith("/list") || (request.mcp.method == "resources/read" && request.mcp.params.uri == "b+file:///visible"))`
	route.Authorization = &filterapi.MCPRouteAuthorization{DefaultAction: filterapi.AuthorizationActionDeny, Rules: []filterapi.MCPRouteAuthorizationRule{{Action: filterapi.AuthorizationActionAllow, CEL: &allowB}}}
	var calls atomic.Int32
	post := translatedTestSession(t, route, stubMetrics{}, func(_ http.ResponseWriter, msg translatedTestRequest) string {
		calls.Add(1)
		assert.Equal(t, "b", msg.backend)
		if msg.Method == "resources/read" {
			return `{"contents":[{"uri":"file:///visible","text":"ok"}]}`
		}
		if msg.Params.Cursor == "" {
			return `{"resources":[],"resourceTemplates":[],"prompts":[{"name":"hidden"}],"nextCursor":"second"}`
		}
		assert.Equal(t, "second", msg.Params.Cursor)
		assert.Equal(t, protocolVersion20260728, msg.Params.Meta[metaProtocolVersion])
		return `{"resources":[{"name":"doc","uri":"file:///visible"}],"resourceTemplates":[{"name":"page","uriTemplate":"file:///{id}"}],"prompts":[{"name":"public"}],"ttlMs":123,"cacheScope":"public","resultType":"complete"}`
	})
	for method, want := range map[string]string{"resources/list": "b+file:///visible", "resources/templates/list": "b+file:///{id}", "prompts/list": "b__public"} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":%q,"params":{}}`, method)
		list := post(body)
		require.Contains(t, list, want)
		for _, s := range []string{"hidden", "resultType", "cacheScope", "ttlMs", "nextCursor"} {
			require.NotContains(t, list, s)
		}
		require.Contains(t, post(strings.Replace(body, `"params":{}`, `"params":{"cursor":"foreign"}`, 1)), "-32602")
	}
	require.Contains(t, post(`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"b+file:///visible"}}`), "b+file:///visible")
	require.Contains(t, post(`{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"b+file:///hidden"}}`), "access denied")
	require.Contains(t, post(`{"jsonrpc":"2.0","id":5,"method":"prompts/get","params":{"name":"b__hidden"}}`), "invalid prompt name")
	require.Contains(t, post(`{"jsonrpc":"2.0","id":6,"method":"completion/complete","params":{"ref":{"type":"ref/prompt","name":"b__hidden"}}}`), "invalid prompt name")
	require.EqualValues(t, 7, calls.Load())
}

func TestTranslatedCatalogRejectsPartialResults(t *testing.T) {
	post := translatedTestSession(t, translationRoute(), stubMetrics{}, func(_ http.ResponseWriter, msg translatedTestRequest) string {
		if msg.Method == "prompts/list" {
			return `{"resultType":"input_required","requestState":"opaque"}`
		}
		return `{"inputRequests":[],"requestState":"opaque"}`
	})
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"prompts/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"b__review"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"b+file:///doc"}}`,
	} {
		result := post(body)
		require.Contains(t, result, "-32603")
		require.NotContains(t, result, "opaque")
	}
}

func TestTranslatedCatalogAuthorizationInput(t *testing.T) {
	route := translationRoute()
	// Allow a specific client-side view, or a request without the extension.
	// Backend names and URIs must still include their client-facing prefix.
	rule := `(request.mcp.method == "resources/read" && request.mcp.params.uri == "b+file:///x" && request.mcp.params.view == "summary") ||
		(request.mcp.method == "prompts/list" && !has(request.mcp.params.view)) ||
		(request.mcp.method == "completion/complete" && request.mcp.params.ref.name == "b__review" && !has(request.mcp.params.ref.view) &&
			(!has(request.mcp.params.ref.ids) || request.mcp.params.ref.ids[0] == 9007199254740992))`
	route.Authorization = &filterapi.MCPRouteAuthorization{
		DefaultAction: filterapi.AuthorizationActionDeny,
		Rules:         []filterapi.MCPRouteAuthorizationRule{{Action: filterapi.AuthorizationActionAllow, CEL: &rule}},
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg translatedTestRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
			return
		}
		var result string
		switch msg.Method {
		case "server/discover":
			result = catalogDiscovery
		case "resources/read":
			result = `{"contents":[{"uri":"file:///x","text":"summary"}]}`
		case "prompts/list":
			result = `{"prompts":[{"name":"review"}]}`
		case "completion/complete":
			result = `{"completion":{"values":["ok"]}}`
		default:
			t.Errorf("unexpected method %s", msg.Method)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)
	}))
	defer server.Close()
	gw := testTranslationGateway(t, server.URL, route)
	init := testTranslationRequest(t, gw, http.MethodPost, "", legacyInit)
	token := init.Header().Get(sessionIDHeader)
	require.NotEmpty(t, token)
	post := func(method, params string, status int) string {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":%q,"params":%s}`, method, params)
		rr := testTranslationRequest(t, gw, http.MethodPost, token, body)
		require.Equal(t, status, rr.Code, rr.Body.String())
		return rr.Body.String()
	}
	post("resources/read", `{"uri":"b+file:///x","view":"full"}`, http.StatusForbidden)
	require.Contains(t, post("prompts/list", `{"view":"full"}`, http.StatusOK), `"prompts":[]`)
	post("completion/complete", `{"ref":{"type":"ref/prompt","name":"b__review","view":"full"},"argument":{"name":"code","value":"a"}}`, http.StatusForbidden)
	post("completion/complete", `{"ref":{"type":"ref/prompt","name":"b__review","ids":[9007199254740993]},"argument":{"name":"code","value":"a"}}`, http.StatusForbidden)
	require.EqualValues(t, 1, calls.Load(), "only discovery should reach the backend")
	require.Contains(t, post("resources/read", `{"uri":"b+file:///x","view":"summary"}`, http.StatusOK), "summary")
	require.Contains(t, post("prompts/list", `{}`, http.StatusOK), "b__review")
	require.Contains(t, post("completion/complete", `{"ref":{"type":"ref/prompt","name":"b__review"},"argument":{"name":"code","value":"a"}}`, http.StatusOK), `"ok"`)
	require.Contains(t, post("completion/complete", `{"ref":{"type":"ref/prompt","name":"b__review","ids":[9007199254740992]},"argument":{"name":"code","value":"a"}}`, http.StatusOK), `"ok"`)
	require.EqualValues(t, 5, calls.Load())
}

func TestTranslatedResourceError(t *testing.T) {
	for _, tc := range []struct{ uri, reported, code, wantCode, clientURI string }{
		{"file:///x", "file:///x", "-32602", "-32002", "b+file:///x"},
		{"ui://widget", "ui://widget", "-32602", "-32002", "ui://b/widget"},
		{"file:///x", "file:///x", "-32002", "-32002", "b+file:///x"},
		{"file:///x", "file:///other", "-32602", "-32602", "file:///other"},
	} {
		raw := fmt.Sprintf(`{"code":%s,"message":"Resource not found","data":{"uri":%q,"other":1}}`, tc.code, tc.reported)
		want := fmt.Sprintf(`{"code":%s,"message":"Resource not found","data":{"uri":%q,"other":1}}`, tc.wantCode, tc.clientURI)
		require.JSONEq(t, want, string(legacyReadError(json.RawMessage(raw), tc.uri, "b")))
	}
	for _, raw := range []string{
		`{"code":-32602,"message":"Invalid parameters","data":{"uri":"file:///x"}}`,
		`{"code":-32602,"message":"Resource not found"}`,
		`{"code":-32603,"message":"Resource not found","data":{"uri":"file:///x"}}`,
	} {
		require.Equal(t, raw, string(legacyReadError(json.RawMessage(raw), "file:///x", "b")))
	}
}

func TestTranslatedCatalogResultShapes(t *testing.T) {
	for _, tc := range []struct {
		method, field string
		valid         string
		invalid       []string
	}{
		{"resources/read", "contents", `[]`, []string{`null`, `{}`, `[null]`, `[{"text":"no URI"}]`, `[{"uri":"file:///x"}]`, `[{"uri":"file:///x","blob":"dummy"}]`}},
		{"prompts/get", "messages", `[]`, []string{`null`, `{}`, `[null]`, `[{"role":"user"}]`, `[{"role":"system","content":{"type":"text","text":"no"}}]`}},
		{"completion/complete", "completion", `{"values":[]}`, []string{`null`, `{}`, `{"values":false}`, `{"values":null}`, `{"values":[null]}`, `{"values":[],"hasMore":"true"}`, `{"values":[],"total":"1"}`}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			fields := map[string]json.RawMessage{}
			require.False(t, validTranslatedResult(tc.method, fields))
			for _, invalid := range tc.invalid {
				fields[tc.field] = json.RawMessage(invalid)
				require.False(t, validTranslatedResult(tc.method, fields), invalid)
			}
			fields[tc.field] = json.RawMessage(tc.valid)
			require.True(t, validTranslatedResult(tc.method, fields))
		})
	}
}

func TestTranslatedCatalogNumbers(t *testing.T) {
	raw := []byte(`{"_meta":{"key":9007199254740993},"ids":[-1,9007199254740993,18446744073709551615,0.25]}`)
	params, err := translatedCELParams(raw)
	require.NoError(t, err)
	require.Equal(t, []any{int64(-1), int64(9007199254740993), uint64(18446744073709551615), 0.25}, params["ids"])
	for _, bad := range []string{"18446744073709551616", "9007199254740993.0", "1e400"} {
		_, err = translatedCELParams([]byte(`{"ref":{"ids":[` + bad + `]}}`))
		require.Error(t, err)
	}
	p := &mcp.ListPromptsParams{}
	require.NoError(t, json.Unmarshal(raw, p))
	p.GetMeta()["traceparent"] = "injected"
	req, err := modernizeLegacyRequest(&jsonrpc.Request{Method: "prompts/list", Params: raw}, p, callbackCapabilities{})
	require.NoError(t, err)
	require.Contains(t, string(req.Params), `"key":9007199254740993`)
	require.Contains(t, string(req.Params), `"traceparent":"injected"`)
}
