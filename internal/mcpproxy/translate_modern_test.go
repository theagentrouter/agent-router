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
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func enableLegacyTools(r *filterapi.MCPRoute) {
	r.ModernToLegacy = true
	r.DiscoveryProtocols = map[string]string{"b": protocolVersion20251125}
	r.Authorization = &filterapi.MCPRouteAuthorization{VerifiedJWT: true, DefaultAction: filterapi.AuthorizationActionAllow}
	r.ForwardHeaders = []string{"Authorization", mcpMethodHeader, mcpNameHeader, "Mcp-Param-Forged", "Last-Event-ID"}
}

func modernToolGateway(t *testing.T, cfg *filterapi.Config, bind sessionBinding) (*ProxyConfig, http.Handler) {
	t.Helper()
	p, mux, err := NewMCPProxy(slog.Default(), stubMetrics{}, noopTracer, nil, nil)
	require.NoError(t, err)
	p.sessions.bind = bind
	require.NoError(t, p.LoadConfig(t.Context(), cfg))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		assert.NoError(t, p.ShutdownSessions(ctx))
	})
	return p, mux
}

func modernToolRequest(t *testing.T, h http.Handler, route, method, name, extra, subject string) *httptest.ResponseRecorder {
	t.Helper()
	fields := strings.TrimSuffix(string(discoverParams()), "}}") + `,"progressToken":"local","example.org/key":"app"}}`
	fields = strings.TrimSuffix(fields, "}") + extra
	if method == "resources/read" {
		fields += fmt.Sprintf(`,"uri":%q`, name)
	} else if name != "" {
		fields += fmt.Sprintf(`,"name":%q`, name)
	}
	id := `"id":42,`
	if subject == "notification" {
		id = ""
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0",%s"method":%q,"params":%s}}`, id, method, fields)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set(internalapi.MCPRouteHeader, route)
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set(mcpProtocolVersionHeader, protocolVersion20260728)
	r.Header.Set(mcpMethodHeader, method)
	if name != "" {
		r.Header.Set(mcpNameHeader, name)
	}
	r.Header.Set("Mcp-Param-Forged", "ignored")
	if subject != "" {
		exp := int64(2100000000)
		if subject == "expired" {
			exp = 1
		}
		r.Header.Set(internalapi.MCPJWTClaimsHeader, fmt.Sprintf(`{"iss":"issuer","tid":"org","sub":%q,"exp":%d}`, subject, exp))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	require.Empty(t, w.Header().Get(sessionIDHeader))
	require.NotContains(t, w.Body.String(), "opaque-")
	return w
}

type legacyTestMessage struct {
	ID     json.RawMessage            `json:"id"`
	Method string                     `json:"method"`
	Params map[string]json.RawMessage `json:"params"`
	Result json.RawMessage            `json:"result"`
}

type legacyTestHandler func(http.ResponseWriter, *http.Request, legacyTestMessage, int32)

func legacyToolPeer(t *testing.T, caps string, handle legacyTestHandler) (*sessionPeer, sessionBinding) {
	peer := &sessionPeer{}
	bind := func(_ context.Context, _ sessionTarget, cleanup bool) (string, http.RoundTripper) {
		return "http://local/", poolTransport(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			if cleanup {
				peer.closed.Add(1)
				assert.Empty(t, r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusNoContent)
				return w.Result(), nil
			}
			assert.Nil(t, r.GetBody)
			assert.Equal(t, "Bearer private", r.Header.Get("Authorization"))
			for _, key := range []string{mcpMethodHeader, mcpNameHeader, "Mcp-Param-Forged", "Last-Event-ID", internalapi.MCPJWTClaimsHeader} {
				assert.Empty(t, r.Header.Get(key))
			}
			var msg legacyTestMessage
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				return nil, err
			}
			w.Header().Set("Content-Type", "application/json")
			if msg.Method != "initialize" {
				assert.Equal(t, protocolVersion20251125, r.Header.Get(protocolVersionHeader))
				assert.Contains(t, r.Header.Get(sessionIDHeader), "opaque-")
			}
			switch msg.Method {
			case "initialize":
				assert.Empty(t, r.Header.Get(sessionIDHeader))
				w.Header().Set(sessionIDHeader, fmt.Sprintf("opaque-%d", peer.initialize.Add(1)))
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","serverInfo":{"name":"peer","version":"1"},"capabilities":%s}}`, msg.ID, caps)
			case "notifications/initialized":
				peer.notify.Add(1)
				w.WriteHeader(http.StatusAccepted)
			case "":
				if handle == nil || len(msg.Result) == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				handle(w, r, msg, 0)
			default:
				assert.NotEqual(t, "42", string(msg.ID))
				assert.JSONEq(t, `{"example.org/key":"app"}`, string(msg.Params["_meta"]))
				n := peer.calls.Add(1)
				if handle == nil {
					t.Errorf("unexpected %s", msg.Method)
					return nil, io.ErrUnexpectedEOF
				}
				handle(w, r, msg, n)
			}
			return w.Result(), nil
		})
	}
	return peer, bind
}

func legacyToolConfig() *filterapi.Config {
	cfg := bindingConfig(uuid.NewString())
	enableLegacyTools(&cfg.MCPConfig.Routes[0])
	return cfg
}

func TestModernToLegacyTools(t *testing.T) {
	cfg := legacyToolConfig()
	cfg.MCPConfig.Routes[0].Backends[0].ToolSelector = &filterapi.MCPToolSelector{Exclude: []string{"hidden"}}
	peer, bind := legacyToolPeer(t, `{"tools":{"listChanged":true},"resources":{},"prompts":{}}`, func(w http.ResponseWriter, r *http.Request, msg legacyTestMessage, n int32) {
		assert.Equal(t, "opaque-1", r.Header.Get(sessionIDHeader))
		switch n {
		case 1:
			assert.Equal(t, "tools/list", msg.Method)
			assert.Empty(t, msg.Params["cursor"])
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"hidden","inputSchema":{"type":"object"}}],"nextCursor":"secret-page"}}`, msg.ID)
		case 2:
			assert.Equal(t, `"secret-page"`, string(msg.Params["cursor"]))
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, `data: {"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"run","inputSchema":{"type":"object"},"_meta":{"example.org/id":9007199254740993}}]}}`+"\r\n\r\n", msg.ID)
		case 3:
			assert.Equal(t, "tools/call", msg.Method)
			assert.Equal(t, `"run"`, string(msg.Params["name"]))
			assert.Equal(t, `{"n":9007199254740993}`, string(msg.Params["arguments"]))
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"ok"}],"structuredContent":{"n":9007199254740993},"isError":true}}`, msg.ID)
		default:
			t.Errorf("unexpected request %d", n)
		}
	})
	_, h := modernToolGateway(t, cfg, bind)
	w := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), protocolVersion20260728)
	require.Contains(t, w.Body.String(), `"tools":{}`)
	require.NotContains(t, w.Body.String(), "listChanged")
	require.Contains(t, w.Body.String(), `"resources":{}`)
	require.Contains(t, w.Body.String(), `"cacheScope":"private"`)
	w = modernToolRequest(t, h, "r", "tools/list", "", "", "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "b__run")
	require.Contains(t, w.Body.String(), `"example.org/id":9007199254740993`)
	require.Contains(t, w.Body.String(), `"cacheScope":"private"`)
	require.NotContains(t, w.Body.String(), "hidden")
	require.NotContains(t, w.Body.String(), "secret-page")
	w = modernToolRequest(t, h, "r", "tools/call", "b__run", `,"arguments":{"n":9007199254740993}`, "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"id":42`)
	require.Contains(t, w.Body.String(), `"isError":true`)
	require.Contains(t, w.Body.String(), `"resultType":"complete"`)
	require.Contains(t, w.Body.String(), `"n":9007199254740993`)
	require.EqualValues(t, 3, peer.calls.Load())
	require.EqualValues(t, 1, peer.initialize.Load())
	require.EqualValues(t, 1, peer.notify.Load())
}

func TestModernToLegacyGuards(t *testing.T) {
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, nil)
	cfg := legacyToolConfig()
	p, h := modernToolGateway(t, cfg, bind)
	for _, change := range []func(*filterapi.MCPRoute){
		func(r *filterapi.MCPRoute) { r.LegacyToModern = true },
		func(r *filterapi.MCPRoute) { r.ModernToLegacyUnavailable = true },
		func(r *filterapi.MCPRoute) { r.ModernToLegacy = false; r.ModernToLegacyUnavailable = true },
		func(r *filterapi.MCPRoute) { r.SessionBindings = nil },
		func(r *filterapi.MCPRoute) { r.DiscoveryProtocols = nil },
		func(r *filterapi.MCPRoute) { r.DiscoveryProtocols["b"] = discoveryAuto },
		func(r *filterapi.MCPRoute) { r.DiscoveryProtocols["b"] = protocolVersion20260728 },
		func(r *filterapi.MCPRoute) { r.Backends = append(r.Backends, filterapi.MCPBackend{Name: "second"}) },
	} {
		bad := legacyToolConfig()
		change(&bad.MCPConfig.Routes[0])
		require.Error(t, p.LoadConfig(t.Context(), bad))
		require.Equal(t, http.StatusServiceUnavailable, modernToolRequest(t, h, "r", "server/discover", "", "", "alice").Code)
		require.NoError(t, p.LoadConfig(t.Context(), cfg))
	}
	for _, extra := range []string{`,"inputResponses":{}`, `,"requestState":"s"`, `,"task":{}`} {
		require.Equal(t, 400, modernToolRequest(t, h, "r", "tools/call", "b__run", extra, "alice").Code)
	}
	require.Equal(t, 400, modernToolRequest(t, h, "r", "tools/list", "", `,"cursor":"foreign"`, "alice").Code)
	require.Equal(t, 404, modernToolRequest(t, h, "r", "subscriptions/listen", "", "", "alice").Code)
	require.GreaterOrEqual(t, modernToolRequest(t, h, "r", "tools/call", "b__run", "", "expired").Code, 400)
	r := &cfg.MCPConfig.Routes[0]
	r.Backends[0].ToolSelector = &filterapi.MCPToolSelector{Exclude: []string{"hidden"}}
	require.NoError(t, p.LoadConfig(t.Context(), cfg))
	require.Equal(t, 400, modernToolRequest(t, h, "r", "tools/call", "b__hidden", "", "alice").Code)
	expr := "true"
	r.Authorization.Rules = []filterapi.MCPRouteAuthorizationRule{{Action: filterapi.AuthorizationActionAllow, CEL: &expr}}
	require.NoError(t, p.LoadConfig(t.Context(), cfg))
	require.Equal(t, 400, modernToolRequest(t, h, "r", "tools/call", "b__run", `,"arguments":{"ids":[9007199254740993]}`, "alice").Code)
	r.Authorization.Rules = nil
	r.Authorization.DefaultAction = filterapi.AuthorizationActionDeny
	require.NoError(t, p.LoadConfig(t.Context(), cfg))
	require.Equal(t, 403, modernToolRequest(t, h, "r", "tools/call", "b__run", "", "alice").Code)
	r.BackendSelector = r.Authorization
	require.NoError(t, p.LoadConfig(t.Context(), cfg))
	for _, method := range []string{"tools/list", "server/discover"} {
		require.Equal(t, 403, modernToolRequest(t, h, "r", method, "", "", "alice").Code)
	}
	require.Zero(t, peer.initialize.Load())
}

func TestModernToLegacyIdentity(t *testing.T) {
	for _, verified := range []bool{true, false} {
		cfg := legacyToolConfig()
		cfg.MCPConfig.Routes[0].Authorization.VerifiedJWT = verified
		peer, bind := legacyToolPeer(t, `{}`, nil)
		_, h := modernToolGateway(t, cfg, bind)
		for _, subject := range []string{"alice", "alice", "bob", "", ""} {
			w := modernToolRequest(t, h, "r", "server/discover", "", "", subject)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.NotContains(t, w.Body.String(), `"tools"`)
		}
		if verified {
			require.EqualValues(t, 4, peer.initialize.Load())
		} else {
			require.EqualValues(t, 5, peer.initialize.Load())
		}
		require.Equal(t, 404, modernToolRequest(t, h, "r", "tools/call", "b__run", "", "alice").Code)
		require.Zero(t, peer.calls.Load())
	}
}

func TestModernToLegacyNoReplay(t *testing.T) {
	for _, tc := range []struct {
		label, body string
		status      int
	}{
		{"session loss", "private upstream response", 404},
		{"stale session", `{"jsonrpc":"2.0","id":ID,"error":{"code":-32602,"message":"private upstream response"}}`, 404},
		{"4xx wrong id", `{"jsonrpc":"2.0","id":"other","error":{"code":-32602,"message":"private upstream response"}}`, 400},
		{"4xx wrong version", `{"jsonrpc":"1.0","id":ID,"error":{"code":-32602,"message":"private upstream response"}}`, 400},
		{"4xx invalid error", `{"jsonrpc":"2.0","id":ID,"error":{"message":"private upstream response"}}`, 400},
		{"4xx ambiguous", `{"jsonrpc":"2.0","id":ID,"result":{},"error":{"code":-32602,"message":"private upstream response"}}`, 400},
		{"4xx result", `{"jsonrpc":"2.0","id":ID,"result":{"content":[]}}`, 400},
		{"4xx oversize", strings.Repeat(" ", maxLegacyResponse) + `{"jsonrpc":"2.0","id":ID,"error":{"code":-32602,"message":"private upstream response"}}`, 400},
		{"error page", "<html>private upstream response</html>", 400},
		{"server failure", "private upstream response", 502},
		{"redirect", "", 307},
		{"bad id", `{"jsonrpc":"2.0","id":"wrong","result":{"content":[]}}`, 200},
		{"malformed error", `{"jsonrpc":"2.0","id":ID,"error":{"message":"bad"}}`, 200},
		{"missing result", `{"jsonrpc":"2.0","id":ID}`, 200},
		{"wrong shape", `{"jsonrpc":"2.0","id":ID,"result":{}}`, 200},
		{"multi round", `{"jsonrpc":"2.0","id":ID,"result":{"resultType":"input_required","content":[]}}`, 200},
		{"oversize", strings.Repeat(" ", maxLegacyResponse) + `{"jsonrpc":"2.0","id":ID,"result":{"content":[]}}`, 200},
	} {
		t.Run(tc.label, func(t *testing.T) {
			peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, strings.ReplaceAll(tc.body, "ID", string(msg.ID)))
			})
			_, h := modernToolGateway(t, legacyToolConfig(), bind)
			w := modernToolRequest(t, h, "r", "tools/call", "b__run", "", "alice")
			require.Equal(t, 500, w.Code)
			require.NotContains(t, w.Body.String(), "private upstream response")
			require.EqualValues(t, 1, peer.calls.Load())
			require.EqualValues(t, 1, peer.initialize.Load())
			if tc.status == 404 {
				require.Equal(t, 200, modernToolRequest(t, h, "r", "server/discover", "", "", "alice").Code)
				require.EqualValues(t, 2, peer.initialize.Load())
				require.EqualValues(t, 1, peer.calls.Load())
			}
		})
	}
}

func TestModernToLegacyErrorAndNotification(t *testing.T) {
	cfg := legacyToolConfig()
	r := &cfg.MCPConfig.Routes[0]
	r.PrefixMode = filterapi.PrefixModeNever
	r.Backends[0].ToolSelector = &filterapi.MCPToolSelector{Include: []string{"run"}}
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, n int32) {
		assert.Equal(t, `"run"`, string(msg.Params["name"]))
		if n == 1 {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"invalid input","data":{"field":"sku"}}}`, msg.ID)
			return
		}
		assert.Empty(t, msg.ID)
		w.WriteHeader(http.StatusAccepted)
	})
	_, h := modernToolGateway(t, cfg, bind)
	w := modernToolRequest(t, h, "r", "tools/call", "run", "", "alice")
	require.Equal(t, 200, w.Code)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":42,"error":{"code":-32602,"message":"invalid input","data":{"field":"sku"}}}`, w.Body.String())
	w = modernToolRequest(t, h, "r", "tools/call", "run", "", "notification")
	require.Equal(t, 202, w.Code)
	require.Empty(t, w.Body.String())
	require.EqualValues(t, 2, peer.calls.Load())
}

func TestModernToLegacyPageBounds(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want int
	}{{"cycle", 2}, {"infinite", 32}, {"malformed", 1}} {
		t.Run(tc.mode, func(t *testing.T) {
			peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, n int32) {
				if tc.mode == "malformed" {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[null]}}`, msg.ID)
					return
				}
				if tc.mode == "cycle" {
					n = 1
				}
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"partial","inputSchema":{}}],"nextCursor":"%d"}}`, msg.ID, n)
			})
			_, h := modernToolGateway(t, legacyToolConfig(), bind)
			w := modernToolRequest(t, h, "r", "tools/list", "", "", "alice")
			require.Equal(t, 500, w.Code)
			require.NotContains(t, w.Body.String(), "partial")
			require.EqualValues(t, tc.want, peer.calls.Load())
			require.EqualValues(t, 1, peer.initialize.Load())
		})
	}
}

func TestModernToLegacyDisable(t *testing.T) {
	cfg := legacyToolConfig()
	cfg.MCPConfig.Routes[0].ModernToLegacy = false
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, nil)
	_, h := modernToolGateway(t, cfg, bind)
	w := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
	require.Contains(t, w.Body.String(), "-32022")
	require.Zero(t, peer.initialize.Load())
}

func TestModernToLegacyCELNumbers(t *testing.T) {
	cfg := legacyToolConfig()
	expr := `request.mcp.params.arguments.items[0].amount == 1.0`
	auth := cfg.MCPConfig.Routes[0].Authorization
	auth.DefaultAction = filterapi.AuthorizationActionDeny
	auth.Rules = []filterapi.MCPRouteAuthorizationRule{{Action: filterapi.AuthorizationActionAllow, CEL: &expr}}
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`, msg.ID)
	})
	_, h := modernToolGateway(t, cfg, bind)
	for _, n := range []string{"1.0000000000000001", "0.99999999999999999", "10000000000000001e-16"} {
		extra := fmt.Sprintf(`,"arguments":{"items":[{"amount":%s}]}`, n)
		w := modernToolRequest(t, h, "r", "tools/call", "b__run", extra, "alice")
		require.Equal(t, http.StatusBadRequest, w.Code, n)
	}
	require.Zero(t, peer.initialize.Load())
	for _, n := range []string{"1", "1.00", "10e-1", "0.001e3"} {
		extra := fmt.Sprintf(`,"arguments":{"items":[{"amount":%s,"other":[0.10,-0.0100,1e-8,-0]}]}`, n)
		w := modernToolRequest(t, h, "r", "tools/call", "b__run", extra, "alice")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	require.EqualValues(t, 4, peer.calls.Load())
}

func legacyCatalogConfig(count int) *filterapi.Config {
	cfg := legacyToolConfig()
	r := &cfg.MCPConfig.Routes[0]
	for i := 1; i < count; i++ {
		name := fmt.Sprintf("node%d", i)
		r.Backends = append(r.Backends, filterapi.MCPBackend{Name: name})
		binding := r.SessionBindings["b"]
		binding.Revision = uuid.NewString()
		r.SessionBindings[name] = binding
		r.DiscoveryProtocols[name] = protocolVersion20251125
	}
	return cfg
}

func TestModernToLegacyLargeCatalog(t *testing.T) {
	count := defaultSessionLimits().perPrincipal + 1
	cfg := legacyCatalogConfig(count)
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		if msg.Method == "tools/list" {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"run","inputSchema":{"type":"object"}}]}}`, msg.ID)
		} else {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`, msg.ID)
		}
	})
	p, h := modernToolGateway(t, cfg, bind)
	w := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
	require.Equal(t, 200, w.Code)
	require.EqualValues(t, count, peer.initialize.Load())
	w = modernToolRequest(t, h, "r", "tools/list", "", "", "alice")
	require.Equal(t, 200, w.Code)
	require.EqualValues(t, count, peer.calls.Load())
	for _, b := range cfg.MCPConfig.Routes[0].Backends {
		require.Contains(t, w.Body.String(), b.Name+"__run")
	}
	require.LessOrEqual(t, p.sessions.snapshot().live, defaultSessionLimits().perPrincipal)
	// Exercise a tool whose session was evicted during aggregation.
	p.sessions.mu.Lock()
	active := map[string]bool{}
	for key := range p.sessions.shared {
		active[key.backend] = true
	}
	p.sessions.mu.Unlock()
	for _, b := range cfg.MCPConfig.Routes[0].Backends {
		if !active[b.Name] {
			w = modernToolRequest(t, h, "r", "tools/call", b.Name+"__run", "", "alice")
			require.Equal(t, 200, w.Code)
			break
		}
	}
	require.EqualValues(t, count+1, peer.calls.Load())
}

func TestModernToLegacyWaiterLimits(t *testing.T) {
	for _, mode := range []string{"leased", "waiting for capacity"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, _ := modernToolGateway(t, legacyToolConfig(), (&sessionPeer{}).bind)
				p.sessions.limits.perKey, p.sessions.limits.waiters = 1, 2
				m := &mcpRequestContext{ProxyConfig: p.forRequest()}
				a, other := sessionCaller(), sessionCaller()
				other.subject = "other"
				if mode == "leased" {
					defer takeSession(t, p.sessions, &a).release()
					defer takeSession(t, p.sessions, &other).release()
				} else {
					p.sessions.limits.perDomain = 0
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				wait := func(access sessionAccess) <-chan error {
					done := make(chan error, 1)
					go func() {
						l, err := m.acquireLegacySession(ctx, &access)
						if l != nil {
							l.release()
						}
						done <- err
					}()
					synctest.Wait()
					return done
				}
				first := wait(a)
				excess := wait(a)
				require.Len(t, excess, 1)
				require.ErrorIs(t, <-excess, errSessionOverload)
				require.Equal(t, 1, p.sessions.snapshot().waiting)
				second := wait(other)
				require.Equal(t, 2, p.sessions.snapshot().waiting)
				cancel()
				require.ErrorIs(t, <-first, context.Canceled)
				require.ErrorIs(t, <-second, context.Canceled)
				require.Zero(t, p.sessions.snapshot().waiting)
				require.Empty(t, p.sessions.waitingByKey)
			})
		})
	}
}

func TestModernToLegacyCatalogOverload(t *testing.T) {
	for _, method := range []string{"server/discover", "tools/list"} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"partial","inputSchema":{"type":"object"}}]}}`, msg.ID)
				})
				p, h := modernToolGateway(t, legacyCatalogConfig(2), bind)
				// Only one backend can acquire a session. Its result cannot
				// stand in for the whole catalog when local admission fails.
				p.sessions.limits.perDomain = 1
				w := modernToolRequest(t, h, "r", method, "", "", "alice")
				require.Equal(t, http.StatusServiceUnavailable, w.Code)
				require.Equal(t, "1", w.Header().Get("Retry-After"))
				require.NotContains(t, w.Body.String(), "partial")
				require.Zero(t, p.sessions.snapshot().waiting)

				// The same contention with a shorter client deadline should
				// preserve the caller's timeout, without a capacity retry hint.
				short := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
					defer cancel()
					h.ServeHTTP(w, r.WithContext(ctx))
				})
				w = modernToolRequest(t, short, "r", method, "", "", "alice")
				require.Equal(t, http.StatusGatewayTimeout, w.Code)
				require.Empty(t, w.Header().Get("Retry-After"))

				// Retire the request snapshot while one backend is waiting.
				reload := legacyToolConfig()
				time.AfterFunc(time.Millisecond, func() {
					assert.Equal(t, 1, p.sessions.snapshot().waiting)
					assert.NoError(t, p.LoadConfig(t.Context(), reload))
				})
				w = modernToolRequest(t, h, "r", method, "", "", "alice")
				require.Equal(t, http.StatusInternalServerError, w.Code)
				require.Empty(t, w.Header().Get("Retry-After"))
				require.NotContains(t, w.Body.String(), "partial")
				require.EqualValues(t, 1, peer.initialize.Load())
				require.Zero(t, p.sessions.snapshot().waiting)
			})
		})
	}
}

func TestModernToLegacyCatalogDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Each backend can finish within the budget on its own. The last
		// batch runs out of time after its request has already been sent.
		n := defaultSessionLimits().perPrincipal + 1
		peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, r *http.Request, msg legacyTestMessage, _ int32) {
			select {
			case <-time.After(6 * time.Second):
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"partial","inputSchema":{}}]}}`, msg.ID)
			case <-r.Context().Done():
				w.WriteHeader(http.StatusGatewayTimeout)
			}
		})
		p, h := modernToolGateway(t, legacyCatalogConfig(n), bind)
		start := time.Now()
		w := modernToolRequest(t, h, "r", "tools/list", "", "", "alice")
		require.Equal(t, legacyCatalogTimeout, time.Since(start))
		require.EqualValues(t, n, peer.calls.Load())
		require.Equal(t, http.StatusGatewayTimeout, w.Code)
		require.Empty(t, w.Header().Get("Retry-After"))
		require.NotContains(t, w.Body.String(), "partial")
		require.Zero(t, p.sessions.snapshot().waiting)
	})
}

func TestModernToLegacyBackendTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// An individual handshake can time out while the shared catalog
		// deadline is still valid. Retain the healthy backend's tools.
		_, healthy := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"run","inputSchema":{}}]}}`, msg.ID)
		})
		slow := &sessionPeer{before: func(r *http.Request, _ string, _ int32) error {
			<-r.Context().Done()
			return r.Context().Err()
		}}
		_, h := modernToolGateway(t, legacyCatalogConfig(2), func(ctx context.Context, target sessionTarget, cleanup bool) (string, http.RoundTripper) {
			if target.backend == "b" {
				return healthy(ctx, target, cleanup)
			}
			return slow.bind(ctx, target, cleanup)
		})
		w := modernToolRequest(t, h, "r", "tools/list", "", "", "alice")
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), "b__run")
		require.EqualValues(t, 1, slow.initialize.Load())
	})
}

func TestModernToLegacyCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := &sessionPeer{before: func(r *http.Request, method string, _ int32) error {
			if method == "initialize" {
				<-r.Context().Done()
				return r.Context().Err()
			}
			return nil
		}}
		p, h := modernToolGateway(t, legacyToolConfig(), peer.bind)
		short := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), time.Second)
			defer cancel()
			h.ServeHTTP(w, r.WithContext(ctx))
		})
		w := modernToolRequest(t, short, "r", "tools/call", "b__run", "", "alice")
		require.Equal(t, http.StatusGatewayTimeout, w.Code)
		require.Empty(t, w.Header().Get("Retry-After"))
		require.Zero(t, p.sessions.snapshot().overloaded)
		require.EqualValues(t, 1, peer.initialize.Load())
		require.Zero(t, peer.calls.Load())
	})
}

func TestModernToLegacyBusinessPing(t *testing.T) {
	for _, ack := range []int{http.StatusAccepted, http.StatusForbidden} {
		t.Run(http.StatusText(ack), func(t *testing.T) {
			pongs := 0
			var deadline time.Time
			peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, r *http.Request, msg legacyTestMessage, _ int32) {
				assert.Equal(t, "opaque-1", r.Header.Get(sessionIDHeader))
				if msg.Method == "" {
					pongs++
					assert.Equal(t, `"check"`, string(msg.ID))
					assert.JSONEq(t, "{}", string(msg.Result))
					got, ok := r.Context().Deadline()
					assert.True(t, ok && got.Equal(deadline))
					w.WriteHeader(ack)
					return
				}
				deadline, _ = r.Context().Deadline()
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"jsonrpc":"2.0","method":"ping","id":"check"}

`)
				fmt.Fprintf(w, `data: {"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"done"}]}}

`, msg.ID)
			})
			_, h := modernToolGateway(t, legacyToolConfig(), bind)
			w := modernToolRequest(t, h, "r", "tools/call", "b__run", "", "alice")
			require.Equal(t, 1, pongs)
			require.EqualValues(t, 1, peer.calls.Load())
			require.NotContains(t, w.Body.String(), "check")
			if ack == http.StatusAccepted {
				require.Equal(t, 200, w.Code)
				require.Contains(t, w.Body.String(), "done")
			} else {
				require.Equal(t, 500, w.Code)
				require.NotContains(t, w.Body.String(), "done")
				require.Equal(t, 200, modernToolRequest(t, h, "r", "server/discover", "", "", "alice").Code)
				require.EqualValues(t, 2, peer.initialize.Load())
			}
		})
	}
}

func TestModernToLegacyClientError(t *testing.T) {
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		w.Header().Set(sessionIDHeader, "opaque-should-not-escape")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"invalid input","data":{"field":"sku"}}}`, msg.ID)
	})
	_, h := modernToolGateway(t, legacyToolConfig(), bind)
	w := modernToolRequest(t, h, "r", "tools/call", "b__run", "", "alice")
	require.Equal(t, 400, w.Code)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":42,"error":{"code":-32602,"message":"invalid input","data":{"field":"sku"}}}`, w.Body.String())
	require.EqualValues(t, 1, peer.calls.Load())
}

func TestModernToLegacyProtocolMismatch(t *testing.T) {
	// The test peer always selects November. A June pin must fail before
	// notifications/initialized or any application request is sent.
	cfg := legacyToolConfig()
	cfg.MCPConfig.Routes[0].DiscoveryProtocols["b"] = protocolVersion20250618
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, nil)
	_, h := modernToolGateway(t, cfg, bind)
	w := modernToolRequest(t, h, "r", "tools/call", "b__run", "", "alice")
	require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	require.Equal(t, int32(1), peer.initialize.Load())
	require.Zero(t, peer.notify.Load())
	require.Zero(t, peer.calls.Load())
}

func TestModernToLegacyWithdrawal(t *testing.T) {
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, nil)
	// A live native route also detects accidental direct forwarding.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "native", r.Header.Get(internalapi.MCPRouteHeader))
		var msg legacyTestMessage
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"native","inputSchema":{"type":"object"}}]}}`, msg.ID)
	}))
	defer server.Close()
	config := func(ready bool) *filterapi.Config {
		cfg := legacyToolConfig()
		cfg.MCPConfig.BackendListenerAddr = server.URL
		r := &cfg.MCPConfig.Routes[0]
		if !ready {
			r.ModernToLegacy = false
			r.ModernToLegacyUnavailable = true
			r.SessionBindings = nil
		}
		cfg.MCPConfig.Routes = append(cfg.MCPConfig.Routes, filterapi.MCPRoute{Name: "native", Backends: r.Backends})
		return cfg
	}
	p, h := modernToolGateway(t, config(false), bind)
	unavailable := func() {
		t.Helper()
		require.Empty(t, p.forRequest().sessionTargets)
		for _, method := range []string{"server/discover", "tools/list", "resources/list", "prompts/list"} {
			w := modernToolRequest(t, h, "r", method, "", "", "alice")
			require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"code":-32603`)
		}
		w := modernToolRequest(t, h, "r", "tools/call", "b__run", "", "notification")
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		require.Empty(t, w.Body.String())
		w = modernToolRequest(t, h, "native", "tools/list", "", "", "alice")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "b__native")
	}
	unavailable()
	require.Zero(t, peer.initialize.Load())
	require.NoError(t, p.LoadConfig(t.Context(), config(true)))
	w := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	old := p.forRequest()
	target := old.routes["r"].legacyTargets["b"]
	require.Equal(t, protocolVersion20251125, old.discovery.protocol("r", "b"))
	require.NoError(t, p.LoadConfig(t.Context(), config(false)))
	unavailable()
	a := sessionCaller()
	a.target = target
	_, err := old.acquireUpstream(t.Context(), &a)
	require.ErrorIs(t, err, errSessionStale)
	require.Equal(t, int32(1), peer.initialize.Load())
	require.NoError(t, p.LoadConfig(t.Context(), config(true)))
	require.NotEqual(t, target.revision, p.forRequest().routes["r"].legacyTargets["b"].revision)
	w = modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, int32(2), peer.initialize.Load())
}

func TestModernToLegacyRejectedReload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*filterapi.MCPConfig)
	}{
		{"withdraw", func(c *filterapi.MCPConfig) {
			r := &c.Routes[0]
			r.ModernToLegacy = false
			r.ModernToLegacyUnavailable = true
			r.SessionBindings = nil
		}},
		{"remove", func(c *filterapi.MCPConfig) { c.Routes = c.Routes[1:] }},
		{"rotate", func(c *filterapi.MCPConfig) {
			b := c.Routes[0].SessionBindings["node1"]
			b.Revision = uuid.NewString()
			c.Routes[0].SessionBindings["node1"] = b
		}},
		{"version", func(c *filterapi.MCPConfig) { c.Routes[0].DiscoveryProtocols["node1"] = protocolVersion20250618 }},
		{"partial", func(c *filterapi.MCPConfig) { delete(c.Routes[0].SessionBindings, "node1") }},
		{"duplicate", func(c *filterapi.MCPConfig) { c.Routes = append(c.Routes, c.Routes[0]) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, bind := legacyToolPeer(t, `{"tools":{}}`, nil)
			healthy := legacyToolConfig().MCPConfig.Routes[0]
			healthy.Name = "healthy"
			config := func() *filterapi.Config {
				cfg := legacyCatalogConfig(2)
				cfg.MCPConfig.Routes = append(cfg.MCPConfig.Routes, healthy)
				return cfg
			}
			cfg := config()
			p, h := modernToolGateway(t, cfg, bind)
			discover := func(route string) int {
				return modernToolRequest(t, h, route, "server/discover", "", "", "alice").Code
			}
			require.Equal(t, 200, discover("r"))
			require.Equal(t, 200, discover("healthy"))
			opened := peer.initialize.Load()
			old := p.forRequest()
			target := old.routes["r"].legacyTargets["b"]
			bad := filterapi.MCPRoute{Name: "broken", Backends: []filterapi.MCPBackend{{Name: "bad", ToolSelector: &filterapi.MCPToolSelector{IncludeRegex: []string{"["}}}}}
			cfg.MCPConfig.Routes = append(cfg.MCPConfig.Routes, bad)
			require.ErrorContains(t, p.LoadConfig(t.Context(), cfg), "compile include regex")
			require.Equal(t, old.generation, p.forRequest().generation)
			tc.change(cfg.MCPConfig)
			require.Error(t, p.LoadConfig(t.Context(), cfg))
			blocked := p.forRequest()
			require.NotSame(t, old.mcpProxyConfig, blocked.mcpProxyConfig)
			require.Equal(t, old.generation, blocked.generation)
			require.Len(t, blocked.sessionTargets, 1)
			require.NotContains(t, blocked.routes, "broken")
			require.True(t, blocked.routes["r"].modernToLegacyUnavailable)
			require.Equal(t, 503, discover("r"))
			require.Equal(t, 200, discover("healthy"))
			require.Equal(t, opened, peer.initialize.Load(), "healthy session should be reused")
			inFlight := &mcpRequestContext{ProxyConfig: old}
			require.ErrorIs(t, inFlight.legacyCatalogError(t.Context(), "r", false), errSessionStale)
			require.NoError(t, inFlight.legacyCatalogError(t.Context(), "healthy", false))
			require.Len(t, old.sessionTargets, 3)
			require.Equal(t, target, old.routes["r"].legacyTargets["b"])
			a := sessionCaller()
			a.target = target
			_, err := old.acquireUpstream(t.Context(), &a)
			require.ErrorIs(t, err, errSessionStale)

			// Neither retrying the bad update nor supplying fresh bindings
			// alongside a bad selector may reactivate the route.
			require.Error(t, p.LoadConfig(t.Context(), cfg))
			recovery := config()
			recovery.MCPConfig.Routes = append(recovery.MCPConfig.Routes, bad)
			require.Error(t, p.LoadConfig(t.Context(), recovery))
			require.Same(t, blocked.mcpProxyConfig, p.forRequest().mcpProxyConfig)
			require.Equal(t, 503, discover("r"))
			require.NoError(t, p.LoadConfig(t.Context(), config()))
			require.Equal(t, 200, discover("r"))
		})
	}
}
