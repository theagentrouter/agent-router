// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func autoConfig(url string) *filterapi.Config {
	cfg := legacyToolConfig()
	cfg.MCPConfig.BackendListenerAddr = url
	route := &cfg.MCPConfig.Routes[0]
	route.AutoTranslation, route.ModernToLegacy = true, false
	route.DiscoveryProtocols["b"] = discoveryAuto
	return cfg
}

func TestAutoLegacyClient(t *testing.T) {
	for _, modern := range []bool{true, false} {
		t.Run(fmt.Sprintf("modern=%t", modern), func(t *testing.T) {
			var probes, init, calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var msg legacyTestMessage
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
					return
				}
				var result string
				switch msg.Method {
				case "server/discover":
					probes.Add(1)
					assert.Equal(t, "caller", r.Header.Get("X-Backend-Auth"))
					assert.Empty(t, r.Header.Get("Mcp-Param-Spoof"))
					if !modern {
						http.Error(w, "not initialized", http.StatusBadRequest)
						return
					}
					result = toolDiscovery
				case "initialize":
					init.Add(1)
					assert.False(t, modern)
					w.Header().Set(sessionIDHeader, "upstream")
					result = `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"legacy","version":"1"}}`
				case "notifications/initialized":
					assert.False(t, modern)
					w.WriteHeader(202)
					return
				case "tools/list":
					calls.Add(1)
					if modern {
						assert.Equal(t, protocolVersion20260728, r.Header.Get(mcpProtocolVersionHeader))
						assert.Empty(t, r.Header.Get(sessionIDHeader))
					} else {
						assert.Equal(t, "upstream", r.Header.Get(sessionIDHeader))
					}
					result = listedTools
				default:
					t.Errorf("unexpected operation %s", msg.Method)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, result)
			}))
			defer server.Close()
			route := translationRoute()
			route.LegacyToModern, route.AutoTranslation = false, true
			route.DiscoveryProtocols = map[string]string{"b": discoveryAuto}
			a, b := testTranslationGateway(t, server.URL, route), testTranslationGateway(t, server.URL, route)
			w := testTranslationRequest(t, a, http.MethodPost, "", legacyInit)
			require.Equal(t, 200, w.Code, w.Body.String())
			token := w.Header().Get(sessionIDHeader)
			require.NotEmpty(t, token)
			w = testTranslationRequest(t, b, http.MethodPost, token, legacyList)
			require.Equal(t, 200, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "b__echo")
			require.EqualValues(t, 1, probes.Load())
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, modern, init.Load() == 0)
		})
	}
}

func TestAutoModernClient(t *testing.T) {
	var probes, native atomic.Int32
	var modern atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg legacyTestMessage
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch msg.Method {
		case "server/discover":
			probes.Add(1)
			assert.Empty(t, r.Header.Get(mcpNameHeader))
			assert.Empty(t, r.Header.Get("Mcp-Param-Forged"))
			assert.Equal(t, "Bearer private", r.Header.Get("Authorization"))
			if !modern.Load() {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, toolDiscovery)
		case "tools/list":
			native.Add(1)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, listedTools)
		default:
			t.Errorf("unexpected native request %s", msg.Method)
		}
	}))
	defer server.Close()
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, n int32) {
		assert.Equal(t, "tools/call", msg.Method)
		assert.EqualValues(t, 1, n)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"legacy"}]}}`, msg.ID)
	})
	cfg := autoConfig(server.URL)
	p, h := modernToolGateway(t, cfg, func(ctx context.Context, target sessionTarget, cleanup bool) (string, http.RoundTripper) {
		endpoint, next := bind(ctx, target, cleanup)
		return endpoint, poolTransport(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get(mcpMethodHeader) == "server/discover" {
				w := httptest.NewRecorder()
				server.Config.Handler.ServeHTTP(w, req)
				return w.Result(), nil
			}
			return next.RoundTrip(req)
		})
	})
	// A direct call must detect the era without a prior downstream discovery.
	w := modernToolRequest(t, h, "r", "tools/call", "b__run", `,"arguments":{}`, "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "legacy")
	w = modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), protocolVersion20260728)
	require.EqualValues(t, 1, peer.initialize.Load())
	require.EqualValues(t, 2, probes.Load())

	// A private result can be used again within the same request only.
	modern.Store(true)
	w = modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "example")
	require.EqualValues(t, 4, probes.Load())
	w = modernToolRequest(t, h, "r", "tools/list", "", "", "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "b__echo")
	require.EqualValues(t, 1, native.Load())

	cfg.MCPConfig.Routes[0].SessionBindings = nil
	require.NoError(t, p.LoadConfig(t.Context(), cfg))
	w = modernToolRequest(t, h, "r", "tools/list", "", "", "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	modern.Store(false)
	for _, sub := range []string{"alice", "notification"} {
		w = modernToolRequest(t, h, "r", "tools/call", "b__run", `,"arguments":{}`, sub)
		require.Equal(t, 503, w.Code, w.Body.String())
		if sub == "notification" {
			require.Empty(t, w.Body.String())
		}
	}
	require.EqualValues(t, 2, native.Load())
	require.EqualValues(t, 1, peer.initialize.Load())
	require.EqualValues(t, 1, peer.calls.Load())
}

func TestAutoNoSpeculativeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"auth", 401, "denied"},
		{"overload", 503, "unavailable"},
		{"invalid", 200, "{}"},
		{"modern error", 400, `{"error":{"code":-32022}}`},
		{"mixed", 404, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "server/discover", r.Header.Get(mcpMethodHeader))
				if r.Header.Get(internalapi.MCPBackendHeader) == "b" {
					var msg legacyTestMessage
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, toolDiscovery)
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			cfg := autoConfig(server.URL)
			route := &cfg.MCPConfig.Routes[0]
			route.SessionBindings = nil
			route.Backends = append(route.Backends, filterapi.MCPBackend{Name: "c"})
			route.DiscoveryProtocols["c"] = discoveryAuto
			peer, bind := legacyToolPeer(t, `{}`, nil)
			_, h := modernToolGateway(t, cfg, bind)
			w := modernToolRequest(t, h, "r", "tools/call", "b__run", `,"arguments":{}`, "alice")
			require.Equal(t, 502, w.Code, w.Body.String())
			require.Zero(t, peer.initialize.Load())
			route.Name = "route"
			w = testTranslationRequest(t, testTranslationGateway(t, server.URL, route), http.MethodPost, "", legacyInit)
			require.Equal(t, 502, w.Code, w.Body.String())
		})
	}
}

func TestAutoConfigRejectsAmbiguity(t *testing.T) {
	cfg := autoConfig("http://localhost")
	p := discoveryProxy(t, cfg)
	for _, change := range []func(*filterapi.MCPRoute){
		func(r *filterapi.MCPRoute) { r.ModernToLegacy = true },
		func(r *filterapi.MCPRoute) { r.LegacyToModern = true },
		func(r *filterapi.MCPRoute) { r.ModernToLegacyUnavailable = true },
		func(r *filterapi.MCPRoute) { r.TranslationCallbacks = true },
		func(r *filterapi.MCPRoute) { r.TranslationSubscriptions = true },
		func(r *filterapi.MCPRoute) { r.DiscoveryProtocols = nil },
		func(r *filterapi.MCPRoute) { r.DiscoveryProtocols["b"] = protocolVersion20251125 },
		func(r *filterapi.MCPRoute) {
			r.DiscoveryProtocols["c"] = discoveryAuto
			r.Backends = append(r.Backends, filterapi.MCPBackend{Name: "c"})
		},
	} {
		c := autoConfig("http://localhost")
		change(&c.MCPConfig.Routes[0])
		require.Error(t, p.LoadConfig(t.Context(), c))
	}
}

func TestAutoSelectionAndInvalidation(t *testing.T) {
	var probes, calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "b", r.Header.Get(internalapi.MCPBackendHeader))
		var msg legacyTestMessage
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch msg.Method {
		case "server/discover":
			probes.Add(1)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"capabilities":{"tools":{}},"supportedVersions":["2026-07-28"],"cacheScope":"public","ttlMs":60000}}`, msg.ID)
		case "tools/list":
			calls.Add(1)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected replay %s", msg.Method)
		}
	}))
	defer server.Close()
	cfg := autoConfig(server.URL)
	route := &cfg.MCPConfig.Routes[0]
	route.SessionBindings = nil
	route.Backends = append(route.Backends, filterapi.MCPBackend{Name: "denied"})
	route.DiscoveryProtocols["denied"] = discoveryAuto
	p, h := modernToolGateway(t, cfg, nil)
	p.routes["r"].backendSelector = jwtBackendSelectorAllowing(t)
	denied := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
	require.Equal(t, 403, denied.Code)
	require.Zero(t, probes.Load())
	allowed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(jwtClaimsHeaderKey, verifiedJWTClaims(map[string]any{"mcp_backends": []string{"b"}}))
		h.ServeHTTP(w, r)
	})
	for range 2 {
		w := modernToolRequest(t, allowed, "r", "server/discover", "", "", "alice")
		require.Equal(t, 200, w.Code, w.Body.String())
	}
	require.EqualValues(t, 1, probes.Load())
	w := modernToolRequest(t, allowed, "r", "tools/list", "", "", "alice")
	require.GreaterOrEqual(t, w.Code, 400)
	require.EqualValues(t, 1, calls.Load())
	require.EqualValues(t, 1, probes.Load())
	w = modernToolRequest(t, allowed, "r", "server/discover", "", "", "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.EqualValues(t, 2, probes.Load())
}

func TestAutoRejectsInconsistentListeners(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "server/discover", r.Header.Get(mcpMethodHeader))
		http.Error(w, "not initialized", http.StatusBadRequest)
	}))
	defer server.Close()
	cfg := autoConfig(server.URL)
	_, h := modernToolGateway(t, cfg, func(context.Context, sessionTarget, bool) (string, http.RoundTripper) {
		return "http://bound/", poolTransport(func(r *http.Request) (*http.Response, error) {
			var msg legacyTestMessage
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				return nil, err
			}
			assert.Equal(t, "server/discover", msg.Method)
			w := httptest.NewRecorder()
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, toolDiscovery)
			return w.Result(), nil
		})
	})
	w := modernToolRequest(t, h, "r", "tools/list", "", "", "alice")
	require.Equal(t, 502, w.Code, w.Body.String())
}

func TestAutoAdvertisedVersions(t *testing.T) {
	for _, tc := range []struct {
		name, versions string
		want           int
	}{
		{"stateful", `["2025-11-25","2025-06-18","2025-03-26","2024-11-05"]`, http.StatusServiceUnavailable},
		{"June", `["2025-06-18"]`, http.StatusServiceUnavailable},
		{"unsupported", `["2025-03-26"]`, http.StatusBadGateway},
		{"unknown", `["2025-11-25","future"]`, http.StatusBadGateway},
		{"dual", `["2026-07-28","2025-11-25"]`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var msg legacyTestMessage
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
					return
				}
				assert.Equal(t, "server/discover", msg.Method)
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"complete","capabilities":{},"supportedVersions":%s}}`, msg.ID, tc.versions)
			}))
			defer server.Close()
			cfg := autoConfig(server.URL)
			cfg.MCPConfig.Routes[0].SessionBindings = nil
			_, h := modernToolGateway(t, cfg, nil)
			w := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
			require.Equal(t, tc.want, w.Code, w.Body.String())
		})
	}
}
