// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"fmt"
	"io"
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

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func callbackGateway(t *testing.T, bind sessionBinding) (*ProxyConfig, http.Handler) {
	t.Helper()
	cfg := legacyToolConfig()
	cfg.MCPConfig.Routes[0].TranslationCallbacks = true
	return modernToolGateway(t, cfg, bind)
}

func TestLegacyCallbackSDK(t *testing.T) {
	runLegacyCallbackSDK(t, false)
}

func runLegacyCallbackSDK(t *testing.T, auto bool) {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: "legacy", Version: "1"}, nil)
	var calls atomic.Int32
	mcp.AddTool(s, &mcp.Tool{Name: "check"}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		roots, err := req.Session.ListRoots(ctx, &mcp.ListRootsParams{})
		if err != nil {
			return nil, nil, err
		}
		if len(roots.Roots) != 1 || roots.Roots[0].URI != "file:///fixture" {
			return nil, nil, fmt.Errorf("unexpected roots")
		}
		form, err := req.Session.Elicit(ctx, &mcp.ElicitParams{Message: "Continue?", RequestedSchema: map[string]any{
			"type": "object", "properties": map[string]any{"confirm": map[string]any{"type": "boolean"}}, "required": []string{"confirm"},
		}})
		if err != nil {
			return nil, nil, err
		}
		if form.Action != "accept" || form.Content["confirm"] != true {
			return nil, nil, fmt.Errorf("unexpected form")
		}
		sample, err := req.Session.CreateMessage(ctx, &mcp.CreateMessageParams{MaxTokens: 16, Messages: []*mcp.SamplingMessage{
			{Role: "user", Content: &mcp.TextContent{Text: "sample"}},
		}})
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{sample.Content}}, nil, nil
	})
	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil))
	t.Cleanup(upstream.Close)
	runCallbackClient(t, upstream.URL, auto)
	require.EqualValues(t, 1, calls.Load())
}

func runCallbackClient(t *testing.T, endpoint string, auto bool) {
	t.Helper()
	cfg := legacyToolConfig()
	cfg.MCPConfig.Routes[0].TranslationCallbacks = true
	if auto {
		cfg = autoCallbackConfig(endpoint)
	}
	_, h := modernToolGateway(t, cfg, func(_ context.Context, _ sessionTarget, _ bool) (string, http.RoundTripper) {
		return endpoint, http.DefaultTransport
	})
	var posts atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(internalapi.MCPRouteHeader, "r")
		r.Header.Set(internalapi.MCPJWTClaimsHeader, `{"iss":"issuer","tid":"org","sub":"test","exp":2100000000}`)
		if r.Header.Get(mcpMethodHeader) == "tools/call" {
			posts.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	defer gateway.Close()
	callSampleTool(t, gateway.URL, protocolVersion20260728)
	require.EqualValues(t, 4, posts.Load())
}

func callSampleTool(t *testing.T, endpoint, version string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "modern", Version: "1"}, &mcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			assert.Equal(t, "Continue?", req.Params.Message)
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		},
		CreateMessageHandler: func(_ context.Context, req *mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
			assert.EqualValues(t, 16, req.Params.MaxTokens)
			return &mcp.CreateMessageResult{Model: "fixture", Role: "assistant", Content: &mcp.TextContent{Text: "sampled"}}, nil
		},
	})
	client.AddRoots(&mcp.Root{URI: "file:///fixture"})
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint + "/mcp", DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	require.NoError(t, err)
	defer session.Close()
	require.Equal(t, version, session.InitializeResult().ProtocolVersion)
	got, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "b__check", Arguments: map[string]any{}})
	require.NoError(t, err)
	require.False(t, got.IsError, "%v", got.Content)
	require.Len(t, got.Content, 1)
	require.Equal(t, "sampled", got.Content[0].(*mcp.TextContent).Text)
}

const callbackRoots = `{"roots":{}}`

func callbackPOST(ctx context.Context, h http.Handler, id, subject, caps, retry string) *httptest.ResponseRecorder {
	return callbackMethodPOST(ctx, h, "tools/call", "b__check", id, subject, caps, retry)
}

func callbackMethodPOST(ctx context.Context, h http.Handler, method, name, id, subject, caps, retry string) *httptest.ResponseRecorder {
	meta := strings.Replace(string(discoverParams()), `"io.modelcontextprotocol/clientCapabilities":{}`, `"io.modelcontextprotocol/clientCapabilities":`+caps, 1)
	target := fmt.Sprintf(`"name":%q,"arguments":{}`, name)
	if method == "resources/read" {
		target = fmt.Sprintf(`"uri":%q`, name)
	}
	params := strings.TrimSuffix(meta, "}}") + `,"example.org/key":"app"},` + target + retry + "}"
	body := fmt.Sprintf(`{"jsonrpc":"2.0","method":%q,"id":%s,"params":%s}`, method, id, params)
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set(internalapi.MCPRouteHeader, "r")
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set(mcpProtocolVersionHeader, protocolVersion20260728)
	r.Header.Set(mcpMethodHeader, method)
	r.Header.Set(mcpNameHeader, name)
	if subject != "" {
		r.Header.Set(internalapi.MCPJWTClaimsHeader, fmt.Sprintf(`{"iss":"issuer","tid":"org","sub":%q,"exp":2100000000}`, subject))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func callbackState(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var rpc struct {
		Result struct {
			Type     string              `json:"resultType"`
			State    string              `json:"requestState"`
			Requests mcp.InputRequestMap `json:"inputRequests"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &rpc))
	require.Equal(t, "input_required", rpc.Result.Type)
	require.NotEmpty(t, rpc.Result.State)
	require.Len(t, rpc.Result.Requests, 1)
	require.IsType(t, &mcp.ListRootsParams{}, rpc.Result.Requests[callbackKey])
	return rpc.Result.State
}

func TestLegacyCallbackSingleUse(t *testing.T) {
	runLegacyCallbackSingleUse(t, false)
}

func runLegacyCallbackSingleUse(t *testing.T, auto bool) {
	t.Helper()
	const callbackID = "9007199254740995"
	var answers atomic.Int32
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		if msg.Method == "" {
			answers.Add(1)
			assert.Equal(t, callbackID, string(msg.ID))
			assert.JSONEq(t, `{"roots":[]}`, string(msg.Result))
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"method\":\"roots/list\"}\r\n\r\n", callbackID)
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"content\":[]}}\n\n", msg.ID)
	})
	var h http.Handler
	if auto {
		_, h = modernToolGateway(t, autoCallbackConfig("http://native.invalid/mcp"), autoLegacyBinding(bind, new(atomic.Bool)))
	} else {
		_, h = callbackGateway(t, bind)
	}
	ctx, cancel := context.WithCancel(t.Context())
	first := callbackPOST(ctx, h, "9007199254740993", "alice", callbackRoots, "")
	cancel() // The first HTTP request ends before any retries.
	state := callbackState(t, first)
	require.Contains(t, first.Body.String(), `"id":9007199254740993`)
	require.NotContains(t, first.Body.String(), callbackID)
	retry := fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":{"roots":[]}}`, state)
	for _, bad := range []struct{ id, subject, caps, params string }{
		{"9007199254740993", "alice", callbackRoots, retry},
		{"2", "alice", callbackRoots, strings.Replace(retry, "roots", "other", 1)},
		{"2", "alice", callbackRoots, retry + `,"extension":false`},
		{"2", "bob", callbackRoots, retry},
		{"2", "", callbackRoots, retry},
		{"2", "alice", "{}", retry},
		{"2", "alice", callbackRoots, `,"inputResponses":{}`},
		{"2", "alice", callbackRoots, `,"requestState":""`},
	} {
		w := callbackPOST(t.Context(), h, bad.id, bad.subject, bad.caps, bad.params)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), `"id":`+bad.id)
	}
	aborted, abort := context.WithCancel(t.Context())
	abort()
	w := callbackPOST(aborted, h, "2", "alice", callbackRoots, retry)
	require.Equal(t, http.StatusRequestTimeout, w.Code)
	require.Zero(t, answers.Load())
	var wg sync.WaitGroup
	var success atomic.Int32
	for i := range 16 {
		wg.Go(func() {
			id := fmt.Sprintf(`"retry-%d"`, i)
			w := callbackPOST(t.Context(), h, id, "alice", callbackRoots, retry)
			if w.Code == http.StatusOK {
				success.Add(1)
				assert.Contains(t, w.Body.String(), `"id":`+id)
				assert.Contains(t, w.Body.String(), `"resultType":"complete"`)
			} else {
				assert.Equal(t, http.StatusBadRequest, w.Code)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, success.Load())
	require.EqualValues(t, 1, answers.Load())
	require.EqualValues(t, 1, peer.calls.Load())
	require.EqualValues(t, 1, peer.initialize.Load())
}

func TestLegacyCallbackAbort(t *testing.T) {
	for _, action := range []string{"reload", "shutdown", "reject reply", "accept reply"} {
		t.Run(action, func(t *testing.T) {
			var posted atomic.Int32
			peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
				if msg.Method == "" {
					posted.Add(1)
					if action == "accept reply" {
						w.WriteHeader(http.StatusAccepted)
						return
					}
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"r\",\"method\":\"roots/list\"}\n\n")
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"content\":[]}}\n\n", msg.ID)
			})
			p, h := callbackGateway(t, bind)
			state := callbackState(t, callbackPOST(t.Context(), h, "1", "alice", callbackRoots, ""))
			retry := fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":{"roots":[]}}`, state)
			switch action {
			case "reload":
				require.NoError(t, p.LoadConfig(t.Context(), legacyToolConfig()))
			case "shutdown":
				p.BeginSessionShutdown()
			case "reject reply", "accept reply":
				w := callbackPOST(t.Context(), h, "2", "alice", callbackRoots, retry)
				if action == "accept reply" {
					require.Equal(t, http.StatusOK, w.Code)
					require.Contains(t, w.Body.String(), `"resultType":"complete"`)
				} else {
					require.Equal(t, http.StatusInternalServerError, w.Code)
				}
				require.EqualValues(t, 1, posted.Load())
			}
			w := callbackPOST(t.Context(), h, "3", "alice", callbackRoots, retry)
			require.NotEqual(t, http.StatusOK, w.Code)
			require.EqualValues(t, 1, peer.calls.Load())
			p.sessions.mu.Lock()
			defer p.sessions.mu.Unlock()
			require.Empty(t, p.sessions.operations)
			require.Empty(t, p.sessions.inputs)
		})
	}
}

func TestLegacyCallbackPendingPing(t *testing.T) {
	pong := make(chan struct{})
	_, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		if msg.Method == "" {
			if string(msg.ID) == `"ping"` {
				close(pong)
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"r\",\"method\":\"roots/list\"}\n\n")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"ping\",\"method\":\"ping\"}\n\n")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"content\":[]}}\n\n", msg.ID)
	})
	_, h := callbackGateway(t, bind)
	state := callbackState(t, callbackPOST(t.Context(), h, "1", "alice", callbackRoots, ""))
	select {
	case <-pong:
	case <-time.After(time.Second):
		t.Fatal("no pong while input pending")
	}
	retry := fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":{"roots":[]}}`, state)
	require.Equal(t, 200, callbackPOST(t.Context(), h, "2", "alice", callbackRoots, retry).Code)
}

func TestLegacyCallbackTerminalError(t *testing.T) {
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, n int32) {
		if n == 1 {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"bad input"}}`, msg.ID)
		} else {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`, msg.ID)
		}
	})
	_, h := callbackGateway(t, bind)
	w := callbackPOST(t.Context(), h, "9007199254740993", "alice", callbackRoots, "")
	assert.Contains(t, w.Body.String(), `"id":9007199254740993`)
	require.Contains(t, w.Body.String(), `"code":-32602`)
	require.Equal(t, 200, callbackPOST(t.Context(), h, "2", "alice", callbackRoots, "").Code)
	require.EqualValues(t, 1, peer.initialize.Load())
}

func TestLegacyCallbackValidation(t *testing.T) {
	const schema = `{"message":"Count","requestedSchema":{"type":"object","properties":{"n":{"type":"integer","maximum":1}},"required":["n"]}}`
	c := callbackCapabilities{roots: true, form: true, sampling: true}
	for _, bad := range []struct{ method, params string }{
		{"unknown", `{}`},
		{"roots/list", `{"uri":"file:///test"}`},
		{"elicitation/create", `{"mode":"url","message":"test","url":"https://example.org"}`},
		{"elicitation/create", strings.Replace(schema, `"maximum":1`, `"maximum":1.0000000000000001`, 1)},
		{"elicitation/create", strings.Replace(schema, `"maximum":1`, `"$ref":"https://example.org"`, 1)},
		{"sampling/createMessage", `{"maxTokens":1,"messages":[{"role":"user","content":{"type":"text","text":"ok"}}],"tools":[]}`},
		{"sampling/createMessage", `{"maxTokens":1,"messages":[{"role":"assistant","content":{"type":"tool_use","id":"u","name":"check","input":{}}}]}`},
		{"sampling/createMessage", `{"maxTokens":1,"messages":[{"role":"user","content":{"type":"tool_result","toolUseId":"u","content":[]}}]}`},
	} {
		_, _, err := c.question(bad.method, []byte(bad.params))
		require.Error(t, err, bad.params)
	}
	_, check, err := c.question("elicitation/create", []byte(schema))
	require.NoError(t, err)
	for _, bad := range []string{`{"action":"accept","content":{"n":1.0000000000000001}}`, `{"action":"accept","content":{"n":2}}`, `{"action":"accept","content":{"n":1,"extra":1}}`, `{"action":"accept"}`, `{"action":"decline","content":{}}`} {
		assert.False(t, check([]byte(bad)), bad)
	}
	require.True(t, check([]byte(`{"action":"accept","content":{"n":1}}`)))
	require.True(t, check([]byte(`{"action":"decline"}`)))
	require.False(t, validRootsAnswer([]byte(`{"roots":[null]}`)))
	require.False(t, validSamplingAnswer([]byte(`{"role":"assistant","model":"test","content":{"type":"tool_use","id":"u","name":"check","input":{}}}`)))
}

func TestLegacyCallbackCatalog(t *testing.T) {
	for _, tc := range []struct{ method, name, final string }{
		{"resources/read", "b+file:///doc", `{"contents":[{"uri":"file:///doc","text":"ok"}]}`},
		{"prompts/get", "b__review", `{"messages":[{"role":"user","content":{"type":"resource","resource":{"uri":"file:///doc","text":"ok"}}}]}`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var answers atomic.Int32
			peer, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
				if msg.Method == "" {
					n := answers.Add(1)
					assert.Equal(t, []string{`"1"`, "1"}[n-1], string(msg.ID))
					w.WriteHeader(http.StatusAccepted)
					return
				}
				assert.Nil(t, msg.Params["inputResponses"])
				assert.Nil(t, msg.Params["requestState"])
				w.Header().Set("Content-Type", "text/event-stream")
				for _, id := range []string{`"1"`, "1"} {
					fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"method\":\"roots/list\"}\n\n", id)
				}
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n\n", msg.ID, tc.final)
			})
			_, h := callbackGateway(t, bind)
			call := func(id, state string) *httptest.ResponseRecorder {
				retry := ""
				if state != "" {
					retry = fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":{"roots":[]}}`, state)
				}
				return callbackMethodPOST(t.Context(), h, tc.method, tc.name, id, "alice", callbackRoots, retry)
			}
			first := callbackState(t, call("1", ""))
			second := callbackState(t, call("2", first))
			require.NotEqual(t, first, second)
			require.Equal(t, http.StatusBadRequest, call("3", first).Code)
			final := call("4", second)
			require.Equal(t, 200, final.Code, final.Body.String())
			require.Contains(t, final.Body.String(), "b+file:///doc")
			require.EqualValues(t, 1, peer.calls.Load())
			require.EqualValues(t, 2, answers.Load())
		})
	}
}

func TestLegacyCallbackDisconnect(t *testing.T) {
	stream, send := io.Pipe()
	defer send.Close()
	peer, base := legacyToolPeer(t, `{"tools":{}}`, nil)
	var calls atomic.Int32
	bind := func(ctx context.Context, target sessionTarget, cleanup bool) (string, http.RoundTripper) {
		address, rt := base(ctx, target, cleanup)
		if cleanup {
			return address, rt
		}
		return address, poolTransport(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(strings.NewReader(string(body)))
			var msg legacyTestMessage
			if err = json.Unmarshal(body, &msg); err != nil {
				return nil, err
			}
			if msg.Method != "tools/call" {
				return rt.RoundTrip(req)
			}
			calls.Add(1)
			go func() {
				_, _ = io.WriteString(send, "data: {\"jsonrpc\":\"2.0\",\"id\":\"q\",\"method\":\"roots/list\"}\n\n")
			}()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: stream}, nil
		})
	}
	p, h := callbackGateway(t, bind)
	state := callbackState(t, callbackPOST(t.Context(), h, "1", "alice", callbackRoots, ""))
	require.NoError(t, send.CloseWithError(io.ErrUnexpectedEOF))
	require.Eventually(t, func() bool {
		p.sessions.mu.Lock()
		defer p.sessions.mu.Unlock()
		return len(p.sessions.inputs) == 0 && len(p.sessions.operations) == 0 && p.sessions.stats.leased == 0
	}, time.Second, time.Millisecond)
	retry := fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":{"roots":[]}}`, state)
	require.Equal(t, http.StatusBadRequest, callbackPOST(t.Context(), h, "2", "alice", callbackRoots, retry).Code)
	require.EqualValues(t, 1, calls.Load())
	require.EqualValues(t, 1, peer.initialize.Load())
}

func TestLegacyCallbackProfiles(t *testing.T) {
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`, msg.ID)
	})
	_, h := callbackGateway(t, bind)
	for _, caps := range []string{callbackRoots, `{"roots":{"listChanged":true}}`, `{"sampling":{"tools":{}}}`, `{}`, `{"elicitation":{"url":{}}}`} {
		require.Equal(t, 200, callbackPOST(t.Context(), h, "1", "alice", caps, "").Code)
	}
	require.EqualValues(t, 3, peer.initialize.Load())
	c := callbackCapabilities{roots: true, form: true, sampling: true}
	for version, form := range map[string]string{protocolVersion20250618: `{}`, protocolVersion20251125: `{"form":{}}`} {
		// Inspect the advertised wire profile. SDK RootsV2 is not a JSON field.
		expected := fmt.Sprintf(`{"protocolVersion":%q,"capabilities":{"roots":{},"elicitation":%s,"sampling":{}},"clientInfo":{"name":"agent-router","version":"1"}}`, version, form)
		require.JSONEq(t, expected, c.profile(version))
	}
}

func TestLegacyCallbackFormRetry(t *testing.T) {
	var answers atomic.Int32
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		if msg.Method == "" {
			answers.Add(1)
			assert.JSONEq(t, `{"action":"accept","content":{"n":1}}`, string(msg.Result))
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"jsonrpc":"2.0","id":"r","method":"elicitation/create","params":{"message":"Count","requestedSchema":{"type":"object","properties":{"n":{"type":"integer","maximum":1}},"required":["n"]}}}`+"\n\n")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"content\":[]}}\n\n", msg.ID)
	})
	const caps = `{"elicitation":{"form":{}}}`
	_, h := callbackGateway(t, bind)
	first := callbackPOST(t.Context(), h, "1", "alice", caps, "")
	var envelope struct {
		Result struct {
			State string `json:"requestState"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &envelope))
	require.NotEmpty(t, envelope.Result.State)
	submit := func(value string) *httptest.ResponseRecorder {
		retry := fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":{"action":"accept","content":{"n":%s}}}`, envelope.Result.State, value)
		return callbackPOST(t.Context(), h, "2", "alice", caps, retry)
	}
	require.Equal(t, http.StatusBadRequest, submit("1.0000000000000001").Code)
	require.Zero(t, answers.Load())
	require.Equal(t, http.StatusOK, submit("1").Code)
	require.EqualValues(t, 1, answers.Load())
	require.EqualValues(t, 1, peer.calls.Load())
}
