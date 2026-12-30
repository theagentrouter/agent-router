// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

const callbackClaims = `{"iss":"issuer","tid":"org","sub":"test","exp":2100000000}`

func modernCallbackRoute() filterapi.MCPRoute {
	route := translationRoute()
	route.TranslationCallbacks = true
	route.CallbackRoute = "route@revision-a"
	route.DiscoveryProtocols = map[string]string{"b": protocolVersion20260728}
	route.Authorization = &filterapi.MCPRouteAuthorization{VerifiedJWT: true, DefaultAction: filterapi.AuthorizationActionAllow}
	return *route
}

func modernCallbackGateway(t *testing.T, endpoint string) (*ProxyConfig, http.Handler) {
	t.Helper()
	route := modernCallbackRoute()
	return modernCallbackGatewayForRoute(t, endpoint, &route)
}

func modernCallbackGatewayForRoute(t *testing.T, endpoint string, route *filterapi.MCPRoute) (*ProxyConfig, http.Handler) {
	t.Helper()
	cfg, mux, err := NewMCPProxy(slog.Default(), stubMetrics{}, noopTracer, NewPBKDF2AesGcmSessionCrypto("shared", 100), nil)
	require.NoError(t, err)
	require.NoError(t, cfg.LoadConfig(t.Context(), &filterapi.Config{MCPConfig: &filterapi.MCPConfig{BackendListenerAddr: endpoint, Routes: []filterapi.MCPRoute{*route}}}))
	t.Cleanup(cfg.BeginSessionShutdown)
	return cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(internalapi.MCPRouteHeader, "route")
		r.Header.Set(internalapi.MCPSubjectHeader, "test")
		if r.Header.Get(internalapi.MCPJWTClaimsHeader) == "" {
			r.Header.Set(internalapi.MCPJWTClaimsHeader, callbackClaims)
		}
		mux.ServeHTTP(w, r)
	})
}

func TestModernCallbackSDK(t *testing.T) {
	runModernCallbackServer(t, false, func(endpoint string) { callSampleTool(t, endpoint, protocolVersion20251125) })
}

func runModernCallbackServer(t *testing.T, auto bool, runClient func(string)) {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: "modern", Version: "1"}, nil)
	var posts, effects atomic.Int32
	mcp.AddTool(s, &mcp.Tool{Name: "check"}, func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		posts.Add(1)
		inputs := req.Params.InputResponses
		switch req.Params.RequestState {
		case "":
			if len(inputs) != 0 {
				return nil, nil, fmt.Errorf("unexpected inputs")
			}
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"where": &mcp.ListRootsParams{}}, RequestState: "roots"}, nil, nil
		case "roots":
			roots, ok := inputs["where"].(*mcp.ListRootsResult)
			if len(inputs) != 1 || !ok || len(roots.Roots) != 1 || roots.Roots[0].URI != "file:///fixture" {
				return nil, nil, fmt.Errorf("unexpected roots")
			}
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"ask": &mcp.ElicitParams{Message: "Continue?", RequestedSchema: map[string]any{
				"type": "object", "properties": map[string]any{"confirm": map[string]any{"type": "boolean"}}, "required": []string{"confirm"},
			}}}, RequestState: "form"}, nil, nil
		case "form":
			form, ok := inputs["ask"].(*mcp.ElicitResult)
			if len(inputs) != 1 || !ok || form.Action != "accept" || form.Content["confirm"] != true {
				return nil, nil, fmt.Errorf("unexpected form")
			}
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"generate": &mcp.CreateMessageParams{MaxTokens: 16, Messages: []*mcp.SamplingMessage{{Role: "user", Content: &mcp.TextContent{Text: "sample"}}}}}, RequestState: "sample"}, nil, nil
		case "sample":
			sample, ok := inputs["generate"].(*mcp.CreateMessageWithToolsResult)
			if len(inputs) != 1 || !ok || sample.Model != "fixture" {
				return nil, nil, fmt.Errorf("unexpected sample")
			}
			effects.Add(1)
			return &mcp.CallToolResult{Content: sample.Content}, nil, nil
		default:
			return nil, nil, fmt.Errorf("unknown state")
		}
	})
	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	t.Cleanup(upstream.Close)
	route := modernCallbackRoute()
	if auto {
		route = autoCallbackRoute()
	}
	_, h := modernCallbackGatewayForRoute(t, upstream.URL, &route)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Exercise the SDK's legacy fallback against a legacy-only frontend.
		if r.Header.Get(mcpMethodHeader) == "server/discover" {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(gateway.Close)
	runClient(gateway.URL)
	assert.EqualValues(t, 4, posts.Load())
	assert.EqualValues(t, 1, effects.Load())
}

const (
	callbackInit   = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"roots":{},"elicitation":{"form":{}}},"clientInfo":{"name":"old","version":"1"}}}`
	callbackPrompt = `{"jsonrpc":"2.0","id":9007199254740993,"method":"prompts/get","params":{"name":"b__review"}}`
	callbackRead   = `{"jsonrpc":"2.0","id":"read","method":"resources/read","params":{"uri":"b+file:///x"}}`
	askRoots       = `{"resultType":"input_required","inputRequests":{"where":{"method":"roots/list"}}}`
	emptyRoots     = `"result":{"roots":[]}`
)

type callbackFixture struct {
	t        *testing.T
	cfg      *ProxyConfig
	gateway  *httptest.Server
	id       string
	calls    atomic.Int32
	versions map[string]string
}

func newCallbackFixture(t *testing.T, reply func(int32, continuationEnvelope, http.Header) string) *callbackFixture {
	t.Helper()
	return callbackFixtureWithCatalog(t, reply, nil)
}

func callbackFixtureWithCatalog(t *testing.T, reply func(int32, continuationEnvelope, http.Header) string, list func(context.Context)) *callbackFixture {
	t.Helper()
	f := &callbackFixture{t: t, versions: make(map[string]string)}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg continuationEnvelope
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
			return
		}
		var result string
		switch msg.Method {
		case "server/discover":
			result = toolDiscovery
		case "tools/list":
			if list != nil {
				list(r.Context())
			}
			result = listedTools
		default:
			result = reply(f.calls.Add(1), msg, r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasPrefix(result, `"error":`) {
			result = `"result":` + result
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, msg.ID, result)
	}))
	t.Cleanup(upstream.Close)
	cfg, h := modernCallbackGateway(t, upstream.URL)
	f.cfg = cfg
	f.gateway = httptest.NewServer(h)
	t.Cleanup(f.gateway.Close)
	t.Cleanup(cfg.BeginSessionShutdown)
	f.id = f.initialize(callbackInit)
	return f
}

func (f *callbackFixture) initialize(body string) string {
	f.t.Helper()
	resp := f.request(f.t.Context(), "", body, nil)
	defer resp.Body.Close()
	require.Equal(f.t, http.StatusOK, resp.StatusCode)
	id := resp.Header.Get(sessionIDHeader)
	require.NotEmpty(f.t, id)
	var handshake struct {
		Result struct {
			Version string `json:"protocolVersion"`
		} `json:"result"`
	}
	require.NoError(f.t, json.NewDecoder(resp.Body).Decode(&handshake))
	require.NotEmpty(f.t, handshake.Result.Version)
	f.versions[id] = handshake.Result.Version
	return id
}

func (f *callbackFixture) request(ctx context.Context, id, body string, headers http.Header) *http.Response {
	f.t.Helper()
	method := http.MethodPost
	if body == "" {
		method = http.MethodDelete
	}
	req, err := http.NewRequestWithContext(ctx, method, f.gateway.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		f.t.Errorf("building callback request: %v", err)
		return nil
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Backend-Auth", "caller")
	if id != "" {
		req.Header.Set(sessionIDHeader, id)
		req.Header.Set(mcpProtocolVersionHeader, f.versions[id])
	}
	for k, v := range headers {
		req.Header[k] = v
	}
	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		f.t.Errorf("sending callback request: %v", err)
		return nil
	}
	return resp
}

func (f *callbackFixture) stream(ctx context.Context, body string) *bufio.Scanner {
	f.t.Helper()
	resp := f.request(ctx, f.id, body, nil)
	f.t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(f.t, http.StatusOK, resp.StatusCode)
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		b, _ := io.ReadAll(resp.Body)
		f.t.Fatalf("expected SSE, got %s", b)
	}
	require.Equal(f.t, "no-store", resp.Header.Get("Cache-Control"))
	require.Equal(f.t, f.id, resp.Header.Get(sessionIDHeader))
	return bufio.NewScanner(resp.Body)
}

func callbackEvent(t *testing.T, scanner *bufio.Scanner) string {
	t.Helper()
	require.True(t, scanner.Scan(), "%v", scanner.Err())
	require.Equal(t, "event: message", scanner.Text())
	require.True(t, scanner.Scan())
	msg, ok := strings.CutPrefix(scanner.Text(), "data: ")
	require.True(t, ok)
	require.True(t, scanner.Scan())
	require.Empty(t, scanner.Text())
	return msg
}

func callbackID(t *testing.T, msg, method string) string {
	t.Helper()
	var q struct {
		ID     string `json:"id"`
		Method string `json:"method"`
	}
	require.NoError(t, json.Unmarshal([]byte(msg), &q))
	require.Equal(t, method, q.Method)
	require.NotEmpty(t, q.ID)
	return q.ID
}

func (f *callbackFixture) post(id, token, fields string, headers http.Header) int {
	f.t.Helper()
	resp := f.request(f.t.Context(), id, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,%s}`, token, fields), headers)
	if resp == nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			f.t.Errorf("callback response: %v", err)
		}
		assert.Empty(f.t, b)
	}
	return resp.StatusCode
}

func (f *callbackFixture) drained() {
	f.t.Helper()
	p := f.cfg.sessions
	require.Eventually(f.t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.inputs) == 0 && len(p.operations) == 0 && len(p.legacyCalls) == 0
	}, time.Second, time.Millisecond)
}

func TestModernCallbackBatch(t *testing.T) {
	ids := make(map[string]bool)
	var mu sync.Mutex
	f := newCallbackFixture(t, func(n int32, msg continuationEnvelope, headers http.Header) string {
		mu.Lock()
		defer mu.Unlock()
		assert.False(t, ids[string(msg.ID)])
		ids[string(msg.ID)] = true
		assert.Equal(t, "tools/call", msg.Method)
		assert.Equal(t, "echo", headers.Get(mcpNameHeader))
		assert.Equal(t, "route@revision-a", headers.Get(internalapi.MCPRouteHeader))
		assert.Equal(t, "9007199254740991", headers.Get("Mcp-Param-Num"))
		assert.NotContains(t, headers, sessionIDHeader)
		p := msg.Params
		assert.Contains(t, string(p["arguments"]), "9007199254740993")
		var meta map[string]json.RawMessage
		if err := json.Unmarshal(p["_meta"], &meta); err != nil {
			t.Errorf("metadata: %v", err)
		}
		assert.JSONEq(t, `{"roots":{},"elicitation":{"form":{}}}`, string(meta[metaClientCapabilities]))
		switch n {
		case 1:
			assert.Nil(t, p["inputResponses"])
			assert.Nil(t, p["requestState"])
			return `{"resultType":"input_required","requestState":"opaque:☃/0","inputRequests":{"hiddenA":{"method":"roots/list","params":{"_meta":{"secret":1}}},"hiddenB":{"method":"elicitation/create","params":{"message":"Continue?","requestedSchema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}}}}}`
		case 2:
			assert.JSONEq(t, `"opaque:☃/0"`, string(p["requestState"]))
			assert.JSONEq(t, `{"hiddenA":{"roots":[]},"hiddenB":{"action":"accept","content":{"ok":true}}}`, string(p["inputResponses"]))
			return askRoots
		default:
			assert.EqualValues(t, 3, n)
			assert.Nil(t, p["requestState"])
			assert.JSONEq(t, `{"where":{"roots":[]}}`, string(p["inputResponses"]))
			return `{"resultType":"complete","content":[{"type":"text","text":"ok"}]}`
		}
	})
	other := f.initialize(callbackInit)
	stream := f.stream(t.Context(), strings.Replace(legacyCall, `"call"`, "9007199254740993", 1))
	a, b := callbackEvent(t, stream), callbackEvent(t, stream)
	for _, hidden := range []string{"hiddenA", "hiddenB", "opaque", "secret", "requestState", "inputRequests"} {
		require.NotContains(t, a+b, hidden)
	}
	roots, form := callbackID(t, a, "roots/list"), callbackID(t, b, "elicitation/create")
	require.NotEqual(t, roots, form)
	for _, h := range []http.Header{
		{"X-Backend-Auth": {"other"}},
		{http.CanonicalHeaderKey(internalapi.MCPJWTClaimsHeader): {strings.Replace(callbackClaims, "org", "other", 1)}},
		{http.CanonicalHeaderKey(internalapi.MCPJWTClaimsHeader): {`{}`}},
	} {
		require.Equal(t, 400, f.post(f.id, roots, emptyRoots, h))
	}
	require.Equal(t, 400, f.post(other, roots, emptyRoots, nil))
	for _, bad := range []string{emptyRoots, `"result":{"roots":[],"action":"decline"}`, `"result":{"action":"accept","content":{"ok":1}}`, `"error":{}`, `"error":{"code":1,"message":"bad"},"result":{"action":"cancel"}`} {
		require.Equal(t, 400, f.post(f.id, form, bad, nil))
	}
	ok := `"result":{"action":"accept","content":{"ok":true},"_meta":{"private":1}}`
	require.Equal(t, 202, f.post(f.id, form, ok, nil))
	require.Equal(t, 400, f.post(f.id, form, ok, nil))
	require.EqualValues(t, 1, f.calls.Load())
	require.Equal(t, 202, f.post(f.id, roots, emptyRoots, nil))
	next := callbackID(t, callbackEvent(t, stream), "roots/list")
	require.NotEqual(t, roots, next)
	require.Equal(t, 400, f.post(f.id, roots, emptyRoots, nil))
	require.Equal(t, 202, f.post(f.id, next, emptyRoots, nil))
	final := callbackEvent(t, stream)
	require.Contains(t, final, `"id":9007199254740993`)
	require.Contains(t, final, `"text":"ok"`)
	require.NotContains(t, final, "resultType")
	require.False(t, stream.Scan())
	require.NoError(t, stream.Err())
	f.drained()
}

func TestModernCallbackCatalog(t *testing.T) {
	for _, tc := range []struct{ body, method, result, want string }{
		{callbackRead, "resources/read", `{"contents":[{"uri":"file:///x","text":"ok"}]}`, "b+file:///x"},
		{callbackPrompt, "prompts/get", `{"messages":[{"role":"user","content":{"type":"text","text":"ok"}}]}`, `"id":9007199254740993`},
		{callbackPrompt, "prompts/get", `"error":{"code":-32602,"message":"rejected"}`, `"code":-32602`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			f := newCallbackFixture(t, func(n int32, msg continuationEnvelope, _ http.Header) string {
				assert.Equal(t, tc.method, msg.Method)
				if n == 1 {
					return askRoots
				}
				assert.JSONEq(t, `{"where":{"roots":[]}}`, string(msg.Params["inputResponses"]))
				return tc.result
			})
			stream := f.stream(t.Context(), tc.body)
			token := callbackID(t, callbackEvent(t, stream), "roots/list")
			require.Equal(t, 202, f.post(f.id, token, emptyRoots, nil))
			final := callbackEvent(t, stream)
			require.Contains(t, final, tc.want)
			if tc.body == callbackPrompt {
				require.Contains(t, final, `"id":9007199254740993`)
			}
			require.EqualValues(t, 2, f.calls.Load())
			f.drained()
		})
	}
}

func TestModernCallbackCancellation(t *testing.T) {
	for _, reason := range []string{"disconnect", "notification", "delete", "shutdown", "reload", "rpc-error"} {
		t.Run(reason, func(t *testing.T) {
			f := newCallbackFixture(t, func(_ int32, _ continuationEnvelope, _ http.Header) string { return askRoots })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stream := f.stream(ctx, callbackPrompt)
			token := callbackID(t, callbackEvent(t, stream), "roots/list")
			switch reason {
			case "disconnect":
				cancel()
			case "notification":
				body := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9007199254740993}}`
				resp := f.request(ctx, f.id, body, nil)
				require.Equal(t, 202, resp.StatusCode)
				require.NoError(t, resp.Body.Close())
			case "delete":
				resp := f.request(ctx, f.id, "", nil)
				require.Equal(t, 200, resp.StatusCode)
				require.NoError(t, resp.Body.Close())
			case "reload":
				f.cfg.publishConfig(f.cfg.mcpProxyConfig)
			case "shutdown":
				f.cfg.BeginSessionShutdown()
			case "rpc-error":
				require.Equal(t, 202, f.post(f.id, token, `"error":{"code":-32603,"message":"private"}`, nil))
			}
			if reason != "disconnect" {
				final := callbackEvent(t, stream)
				require.Contains(t, final, `"error"`)
				require.Contains(t, final, `"id":9007199254740993`)
				require.NotContains(t, final, "private")
			}
			f.drained()
			require.Equal(t, 400, f.post(f.id, token, emptyRoots, nil))
			require.EqualValues(t, 1, f.calls.Load())
		})
	}
}

func TestModernCallbackSingleUse(t *testing.T) {
	f := newCallbackFixture(t, func(n int32, _ continuationEnvelope, _ http.Header) string {
		if n == 1 {
			return askRoots
		}
		return `{"messages":[]}`
	})
	stream := f.stream(t.Context(), callbackPrompt)
	token := callbackID(t, callbackEvent(t, stream), "roots/list")
	// IDs outside the supported integer representation must not be
	// rounded into a single-round call.
	invalid := f.request(t.Context(), f.id, strings.Replace(callbackPrompt, "9007199254740993", "9007199254740993.0", 1), nil)
	require.Equal(t, http.StatusBadRequest, invalid.StatusCode)
	require.NoError(t, invalid.Body.Close())
	// Neither a concurrent call reusing the ID nor a notification with
	// the string form of that numeric ID can disturb the original call.
	for _, h := range []http.Header{nil, {"Accept": {"application/json, text/event-stream;q=0"}}, {http.CanonicalHeaderKey(internalapi.MCPJWTClaimsHeader): {`{}`}}} {
		duplicate := f.request(t.Context(), f.id, callbackPrompt, h)
		require.Equal(t, "application/json", duplicate.Header.Get("Content-Type"))
		b, err := io.ReadAll(duplicate.Body)
		require.NoError(t, err)
		require.NoError(t, duplicate.Body.Close())
		require.Contains(t, string(b), `"error"`)
		require.Contains(t, string(b), `"id":9007199254740993`)
		require.EqualValues(t, 1, f.calls.Load())
	}
	cancel := f.request(t.Context(), f.id, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"9007199254740993"}}`, nil)
	require.NoError(t, cancel.Body.Close())
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if f.post(f.id, token, emptyRoots, nil) == http.StatusAccepted {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, accepted.Load())
	require.Contains(t, callbackEvent(t, stream), `"messages":[]`)
	require.EqualValues(t, 2, f.calls.Load())
	f.drained()
}

func TestModernCallbackRejectedRound(t *testing.T) {
	for name, result := range map[string]string{
		"complete prompt":   `{"messages":[{"role":"user","content":{"type":"text","text":"done"}}],` + askRoots[1:],
		"complete resource": `{"contents":[{"uri":"file:///x","text":"done"}],` + askRoots[1:],
		"complete tool":     `{"content":[{"type":"text","text":"done"}],` + askRoots[1:],
		"structured tool":   `{"structuredContent":{},` + askRoots[1:],
		"failed tool":       `{"isError":true,` + askRoots[1:],
		"large metadata":    `{"_meta":{"key":"` + strings.Repeat("x", maxRoundBytes) + `"},` + askRoots[1:],
		"state-only":        `{"resultType":"input_required","requestState":"do not replay"}`,
		"null state":        `{"resultType":"input_required","requestState":null,"inputRequests":{"a":{"method":"roots/list"}}}`,
		"invalid key":       `{"resultType":"input_required","inputRequests":{"":{"method":"roots/list"}}}`,
		"invalid batch":     `{"resultType":"input_required","inputRequests":{"a":{"method":"roots/list"},"b":{"method":"sampling/createMessage","params":{"maxTokens":16,"messages":[{"role":"user","content":{"type":"text","text":"hi"}}]}}}}`,
		"url":               `{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","params":{"message":"open","mode":"url","url":"https://example.org"}}}}`,
		"large state":       `{"resultType":"input_required","requestState":"` + strings.Repeat("x", maxRoundBytes) + `","inputRequests":{"a":{"method":"roots/list"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newCallbackFixture(t, func(_ int32, _ continuationEnvelope, _ http.Header) string { return result })
			resp := f.request(t.Context(), f.id, callbackPrompt, nil)
			defer resp.Body.Close()
			require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
			b, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Contains(t, string(b), `"error"`)
			require.Contains(t, string(b), `"id":9007199254740993`)
			require.NotContains(t, string(b), "inputRequests")
			require.EqualValues(t, 1, f.calls.Load())
			f.drained()
		})
	}
}

func TestModernCallbackNegotiation(t *testing.T) {
	f := newCallbackFixture(t, func(_ int32, msg continuationEnvelope, _ http.Header) string {
		var meta map[string]json.RawMessage
		if err := json.Unmarshal(msg.Params["_meta"], &meta); err != nil {
			t.Errorf("metadata: %v", err)
		}
		assert.JSONEq(t, `{}`, string(meta[metaClientCapabilities]))
		return `{"messages":[]}`
	})
	for _, tc := range []struct {
		id      string
		headers http.Header
	}{
		{f.initialize(strings.Replace(callbackInit, `"roots":{},"elicitation":{"form":{}}`, `"elicitation":{"url":{}}`, 1)), nil},
		{f.id, http.Header{"Accept": {"application/json, text/event-stream;q=0"}}},
		{f.id, http.Header{http.CanonicalHeaderKey(internalapi.MCPJWTClaimsHeader): {`{}`}}},
	} {
		resp := f.request(t.Context(), tc.id, callbackPrompt, tc.headers)
		require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Contains(t, string(body), `"messages":[]`)
	}
	require.EqualValues(t, 3, f.calls.Load())
	f.drained()
}

func TestModernCallbackJune(t *testing.T) {
	f := newCallbackFixture(t, func(n int32, msg continuationEnvelope, _ http.Header) string {
		if n == 1 {
			return `{"resultType":"input_required","inputRequests":{"a":{"method":"elicitation/create","params":{"mode":"form","message":"confirm","requestedSchema":{"type":"object","properties":{}}}}}}`
		}
		assert.JSONEq(t, `{"a":{"action":"decline"}}`, string(msg.Params["inputResponses"]))
		return `{"messages":[]}`
	})
	f.id = f.initialize(strings.NewReplacer(protocolVersion20251125, protocolVersion20250618, `"form":{}`, "").Replace(callbackInit))
	require.Equal(t, protocolVersion20250618, f.versions[f.id])
	stream := f.stream(t.Context(), callbackPrompt)
	q := callbackEvent(t, stream)
	require.NotContains(t, q, `"mode"`)
	token := callbackID(t, q, "elicitation/create")
	require.Equal(t, 202, f.post(f.id, token, `"result":{"action":"decline"}`, nil))
	require.Contains(t, callbackEvent(t, stream), `"messages":[]`)
	f.drained()
}

func TestModernCallbackRoundLimit(t *testing.T) {
	f := newCallbackFixture(t, func(_ int32, _ continuationEnvelope, _ http.Header) string { return askRoots })
	stream := f.stream(t.Context(), callbackPrompt)
	for range maxContinuationRounds {
		token := callbackID(t, callbackEvent(t, stream), "roots/list")
		require.Equal(t, 202, f.post(f.id, token, emptyRoots, nil))
	}
	require.Contains(t, callbackEvent(t, stream), `"error"`)
	require.EqualValues(t, maxContinuationRounds+1, f.calls.Load())
	f.drained()
}

func TestModernCallbackCatalogCancellation(t *testing.T) {
	for _, method := range []string{"notify", "delete", "complete"} {
		t.Run(method, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			f := callbackFixtureWithCatalog(t, func(_ int32, _ continuationEnvelope, _ http.Header) string { return `{"content":[]}` }, func(ctx context.Context) {
				once.Do(func() { close(started) })
				select {
				case <-ctx.Done():
				case <-release:
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			done := make(chan []byte, 1)
			go func() {
				defer close(done)
				resp := f.request(ctx, f.id, legacyCall, nil)
				if resp == nil {
					return
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Errorf("reading call result: %v", err)
					return
				}
				done <- data
			}()
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-started:
			}
			duplicate := f.request(ctx, f.id, legacyCall, http.Header{"Accept": {"application/json"}})
			require.NotNil(t, duplicate)
			body, err := io.ReadAll(duplicate.Body)
			require.NoError(t, err)
			require.NoError(t, duplicate.Body.Close())
			require.Contains(t, string(body), `"error"`)
			if method != "complete" {
				notify, status := "", http.StatusOK
				if method == "notify" {
					notify, status = `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"call"}}`, http.StatusAccepted
				}
				resp := f.request(ctx, f.id, notify, nil)
				require.Equal(t, status, resp.StatusCode)
				require.NoError(t, resp.Body.Close())
			}
			close(release)
			body = <-done
			require.NotEmpty(t, body)
			if method == "complete" {
				require.Contains(t, string(body), `"result"`)
				require.EqualValues(t, 1, f.calls.Load())
			} else {
				require.Contains(t, string(body), `"error"`)
				require.Zero(t, f.calls.Load())
			}
			f.drained()
		})
	}
}

func TestModernCallbackReauthorization(t *testing.T) {
	f := newCallbackFixture(t, func(n int32, _ continuationEnvelope, _ http.Header) string {
		if n == 1 {
			return askRoots
		}
		return `{"content":[]}`
	})
	// The original tool selector, public name and CEL extension must all
	// survive until an answer arrives with its own request headers.
	policy := `request.mcp.method == "tools/call" && request.mcp.tool == "echo" && request.mcp.params.name == "b__echo" && request.mcp.params.extra && !("x-block" in request.headers)`
	auth, err := compileAuthorization(&filterapi.MCPRouteAuthorization{
		VerifiedJWT: true, DefaultAction: filterapi.AuthorizationActionDeny,
		Rules: []filterapi.MCPRouteAuthorizationRule{{Action: filterapi.AuthorizationActionAllow, CEL: &policy}},
	})
	require.NoError(t, err)
	cfg := *f.cfg.mcpProxyConfig
	route := *cfg.routes["route"]
	route.authorization = auth
	cfg.routes = map[string]*mcpProxyConfigRoute{"route": &route}
	f.cfg.publishConfig(&cfg)
	stream := f.stream(t.Context(), legacyCall)
	token := callbackID(t, callbackEvent(t, stream), "roots/list")
	require.Equal(t, 400, f.post(f.id, token, emptyRoots, http.Header{"X-Block": {"1"}}))
	require.Equal(t, 202, f.post(f.id, token, emptyRoots, nil))
	require.Contains(t, callbackEvent(t, stream), `"result"`)
	require.EqualValues(t, 2, f.calls.Load())
	f.drained()
}

func TestModernCallbackWithdrawOnRejectedUpdate(t *testing.T) {
	for _, change := range []string{"disable", "replace target"} {
		t.Run(change, func(t *testing.T) {
			f := newCallbackFixture(t, func(_ int32, _ continuationEnvelope, _ http.Header) string { return askRoots })
			stream := f.stream(t.Context(), callbackPrompt)
			token := callbackID(t, callbackEvent(t, stream), "roots/list")
			route := modernCallbackRoute()
			// Empty optional fields have the same wire representation as nil.
			route.Backends[0].ForwardHeaders = []filterapi.MCPHeaderForward{}
			config := &filterapi.Config{MCPConfig: &filterapi.MCPConfig{
				BackendListenerAddr: f.cfg.backendListenerAddr,
				Routes:              []filterapi.MCPRoute{route, {Name: "other", TranslationCallbacks: true}},
			}}
			require.Error(t, f.cfg.LoadConfig(t.Context(), config))
			require.True(t, f.cfg.routes["route"].modernCallbacks)
			require.Equal(t, http.StatusAccepted, f.post(f.id, token, emptyRoots, nil))
			next := callbackID(t, callbackEvent(t, stream), "roots/list")
			require.NotEqual(t, token, next)
			if change == "disable" {
				config.MCPConfig.Routes[0].TranslationCallbacks = false
			} else {
				config.MCPConfig.Routes[0].CallbackRoute = "route@revision-b"
			}
			require.Error(t, f.cfg.LoadConfig(t.Context(), config))
			require.False(t, f.cfg.routes["route"].modernCallbacks)
			require.Contains(t, callbackEvent(t, stream), `"error"`)
			require.Equal(t, http.StatusBadRequest, f.post(f.id, next, emptyRoots, nil))
			require.EqualValues(t, 2, f.calls.Load())
			f.drained()
			config.MCPConfig.Routes = []filterapi.MCPRoute{route}
			require.NoError(t, f.cfg.LoadConfig(t.Context(), config))
			require.True(t, f.cfg.routes["route"].modernCallbacks)
			require.Equal(t, http.StatusBadRequest, f.post(f.id, next, emptyRoots, nil))
		})
	}
}
