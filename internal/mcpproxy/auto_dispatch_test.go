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
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func autoBackendReply(req *http.Request, data string) (*http.Response, error) {
	var msg legacyTestMessage
	if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
		return nil, err
	}
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, msg.ID, data)
	return w.Result(), nil
}

const autoPublicResult = `"result":{"resultType":"complete","ttlMs":1000,"cacheScope":"public","capabilities":{"tools":{}},"supportedVersions":["2026-07-28"]}`

func unboundAutoConfig() *filterapi.Config {
	cfg := autoConfig("http://native.invalid/mcp")
	cfg.MCPConfig.Routes[0].SessionBindings = nil
	return cfg
}

func TestAutoDiscoveryRemainingTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, h := modernToolGateway(t, unboundAutoConfig(), nil)
		var probes atomic.Int32
		p.client.Transport = poolTransport(func(r *http.Request) (*http.Response, error) {
			probes.Add(1)
			time.Sleep(600 * time.Millisecond)
			return autoBackendReply(r, autoPublicResult)
		})
		var observed []int
		for range 2 {
			w := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
			require.Equal(t, 200, w.Code, w.Body.String())
			var res struct {
				Result struct {
					TTLMs int `json:"ttlMs"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
			observed = append(observed, res.Result.TTLMs)
		}
		require.EqualValues(t, 1, probes.Load())
		require.Equal(t, []int{400, 400}, observed)
	})
}

func TestAutoDiscoveryBudget(t *testing.T) {
	cfg := unboundAutoConfig()
	route := &cfg.MCPConfig.Routes[0]
	for i := 1; i < 12; i++ {
		name := fmt.Sprintf("b%d", i)
		route.Backends = append(route.Backends, filterapi.MCPBackend{Name: name})
		route.DiscoveryProtocols[name] = discoveryAuto
	}
	p, h := modernToolGateway(t, cfg, nil)
	p.client.Transport = poolTransport(func(r *http.Request) (*http.Response, error) {
		return autoBackendReply(r, `"result":{"resultType":"complete","cacheScope":"private","_meta":{"org.example/padding":"`+strings.Repeat("a", 512<<10)+`"},"capabilities":{"tools":{}},"supportedVersions":["2026-07-28"]}`)
	})
	m := discoveryClient(p)
	m.forwardHeadersResolved = true
	require.NoError(t, m.detectBackends(t.Context(), "r", m.routes["r"].backends, "initialize"))
	require.Len(t, m.auto.discoveries, len(route.Backends))
	for _, stored := range m.auto.discoveries {
		require.Less(t, len(stored.data), 1024)
		resp, err := stored.result()
		require.NoError(t, err)
		require.Empty(t, resp.Meta)
	}
	// Instructions must be kept for aggregation. Even with every response
	// below the individual limit, the whole group must fit in its budget.
	p.client.Transport = poolTransport(func(r *http.Request) (*http.Response, error) {
		return autoBackendReply(r, `"result":{"resultType":"complete","instructions":"`+strings.Repeat("b", 512<<10)+`","capabilities":{"tools":{}},"supportedVersions":["2026-07-28"]}`)
	})
	w := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
	require.Equal(t, http.StatusBadGateway, w.Code)
}

func TestAutoWithdrawalDuringProbe(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejectedConfig=%v", invalid), func(t *testing.T) {
			cfg := autoConfig("http://native.invalid/mcp")
			ready, proceed := make(chan struct{}), make(chan struct{})
			p, h := modernToolGateway(t, cfg, func(context.Context, sessionTarget, bool) (string, http.RoundTripper) {
				return "http://bound.invalid/", poolTransport(func(r *http.Request) (*http.Response, error) {
					close(ready)
					select {
					case <-proceed:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return autoBackendReply(r, `"result":`+toolDiscovery)
				})
			})
			var probes, calls atomic.Int32
			p.client.Transport = poolTransport(func(r *http.Request) (*http.Response, error) {
				switch r.Header.Get(mcpMethodHeader) {
				case "server/discover":
					probes.Add(1)
					return autoBackendReply(r, `"result":`+toolDiscovery)
				case "tools/call":
					calls.Add(1)
					return autoBackendReply(r, `"result":{"resultType":"complete","content":[]}`)
				default:
					return nil, fmt.Errorf("unexpected %s", r.Header.Get(mcpMethodHeader))
				}
			})
			next := unboundAutoConfig()
			next.MCPConfig.Routes[0].Authorization = &filterapi.MCPRouteAuthorization{DefaultAction: filterapi.AuthorizationActionDeny}
			if invalid {
				next.MCPConfig.Routes = append(next.MCPConfig.Routes, filterapi.MCPRoute{Name: "broken", AutoTranslation: true})
			}
			done := make(chan error, 1)
			go func() {
				defer close(proceed)
				select {
				case <-ready:
					done <- p.LoadConfig(t.Context(), next)
				case <-t.Context().Done():
					done <- t.Context().Err()
				case <-time.After(4 * time.Second):
					done <- fmt.Errorf("no bound probe")
				}
			}()
			w := modernToolRequest(t, h, "r", "tools/call", "b__run", `,"arguments":{}`, "alice")
			err := <-done
			if invalid {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "no bound probe")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			require.Zero(t, probes.Load())
			require.Zero(t, calls.Load())
		})
	}
}

func TestAutoProtocolErrorInvalidation(t *testing.T) {
	for _, tc := range []struct {
		method string
		sse    bool
		code   int
		want   int32
	}{
		{"tools/call", false, -32022, 2},
		{"tools/call", true, -32022, 2},
		{"tools/list", false, -32022, 2},
		{"tools/call", false, -32602, 1},
	} {
		t.Run(fmt.Sprintf("%s/sse=%v/%d", tc.method, tc.sse, tc.code), func(t *testing.T) {
			p, h := modernToolGateway(t, unboundAutoConfig(), nil)
			var probes, calls atomic.Int32
			p.client.Transport = poolTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get(mcpMethodHeader) == "server/discover" {
					probes.Add(1)
					return autoBackendReply(r, strings.Replace(autoPublicResult, "1000", "60000", 1))
				}
				calls.Add(1)
				var msg legacyTestMessage
				if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
					return nil, err
				}
				data := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"rejected"}}`, msg.ID, tc.code)
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/json")
				if tc.sse {
					w.Header().Set("Content-Type", "text/event-stream")
					data = "data: " + data + "\n\n"
				}
				fmt.Fprint(w, data)
				return w.Result(), nil
			})
			name := ""
			if tc.method == "tools/call" {
				name = "b__run"
			}
			modernToolRequest(t, h, "r", tc.method, name, "", "alice")
			w := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
			require.Equal(t, http.StatusOK, w.Code)
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, tc.want, probes.Load())
		})
	}
}

func TestAutoWrongDiscoveryID(t *testing.T) {
	var handshakes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg legacyTestMessage
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch msg.Method {
		case "server/discover":
			w.WriteHeader(400)
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":"not-the-probe","error":{"code":-32601,"message":"unsupported"}}`)
		case "initialize":
			handshakes.Add(1)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"b","version":"1"}}}`, msg.ID)
		case "notifications/initialized":
			w.WriteHeader(202)
		default:
			t.Error(msg.Method)
		}
	}))
	defer server.Close()
	cfg := unboundAutoConfig()
	r := &cfg.MCPConfig.Routes[0]
	r.Name = "route"
	w := testTranslationRequest(t, testTranslationGateway(t, server.URL, r), http.MethodPost, "", legacyInit)
	require.Equal(t, http.StatusBadGateway, w.Code)
	require.Zero(t, handshakes.Load())
}

func TestAutoRejectedSessionCleanup(t *testing.T) {
	var allocations, freed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			if r.Header.Get(sessionIDHeader) != fmt.Sprintf("session-%d", freed.Add(1)) || r.Header.Get("Authorization") != "" {
				t.Error("unexpected cleanup headers")
			}
			w.WriteHeader(204)
			return
		}
		var msg legacyTestMessage
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch msg.Method {
		case "server/discover":
			http.Error(w, "not initialized", http.StatusBadRequest)
		case "initialize":
			w.Header().Set(sessionIDHeader, fmt.Sprintf("session-%d", allocations.Add(1)))
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"b","version":"1"}}}`, msg.ID)
		default:
			t.Error(msg.Method)
		}
	}))
	defer server.Close()
	cfg := unboundAutoConfig()
	r := &cfg.MCPConfig.Routes[0]
	r.Name = "route"
	h := testTranslationGateway(t, server.URL, r)
	for range 3 {
		w := testTranslationRequest(t, h, http.MethodPost, "", legacyInit)
		require.GreaterOrEqual(t, w.Code, 400)
		require.Empty(t, w.Header().Get(sessionIDHeader))
	}
	require.EqualValues(t, 3, allocations.Load())
	require.Equal(t, allocations.Load(), freed.Load())
}

func TestAutoHandshakePartition(t *testing.T) {
	p := testPool(t, &sessionPeer{}, defaultSessionLimits())
	caller := sessionCaller()
	pinned := caller
	pinned.protocol = protocolVersion20251125
	require.Equal(t, caller.clientProfile(), pinned.clientProfile())
	unrestricted, err := p.partition(p.generation, &caller)
	require.NoError(t, err)
	constrained, err := p.partition(p.generation, &pinned)
	require.NoError(t, err)
	require.NotEqual(t, unrestricted, constrained)
}

func TestAutoAdvertisedHandshakeMismatch(t *testing.T) {
	cfg := autoConfig("http://native.invalid/mcp")
	var requested atomic.Value
	var calls atomic.Int32
	_, h := modernToolGateway(t, cfg, func(_ context.Context, _ sessionTarget, cleanup bool) (string, http.RoundTripper) {
		return "http://bound.invalid/", poolTransport(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			if cleanup {
				w.WriteHeader(204)
				return w.Result(), nil
			}
			var msg legacyTestMessage
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				return nil, err
			}
			switch msg.Method {
			case "server/discover":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"complete","capabilities":{"tools":{}},"supportedVersions":["2025-06-18"]}}`, msg.ID)
			case "initialize":
				requested.Store(string(msg.Params["protocolVersion"]))
				w.Header().Set(sessionIDHeader, "assigned")
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"b","version":"1"}}}`, msg.ID)
			case "notifications/initialized":
				w.WriteHeader(202)
			case "tools/call":
				calls.Add(1)
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`, msg.ID)
			default:
				t.Error(msg.Method)
			}
			return w.Result(), nil
		})
	})
	w := modernToolRequest(t, h, "r", "tools/call", "b__run", `,"arguments":{}`, "alice")
	require.Equal(t, `"2025-06-18"`, requested.Load())
	require.GreaterOrEqual(t, w.Code, 400)
	require.Zero(t, calls.Load())
}

func TestAutoFailedDiscoveryMetrics(t *testing.T) {
	counts := &catalogMetrics{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) }))
	defer s.Close()
	r := translationRoute()
	r.LegacyToModern, r.AutoTranslation = false, true
	r.DiscoveryProtocols = map[string]string{"b": discoveryAuto}
	h := testTranslationGatewayMetrics(t, s.URL, r, counts)
	w := testTranslationRequest(t, h, http.MethodPost, "", legacyInit)
	require.Equal(t, 502, w.Code)
	require.EqualValues(t, 1, counts.failures.Load())
	require.EqualValues(t, 1, counts.durations.Load())
}

func TestAutoLocalMethods(t *testing.T) {
	for _, tc := range []struct {
		method, subject string
		want            int
	}{
		{"tools/frobnicate", "alice", 404}, {"notifications/progress", "notification", 202},
	} {
		t.Run(tc.method, func(t *testing.T) {
			for _, auto := range []bool{false, true} {
				cfg := unboundAutoConfig()
				if !auto {
					cfg.MCPConfig.Routes[0].AutoTranslation = false
					cfg.MCPConfig.Routes[0].DiscoveryProtocols = nil
				}
				p, h := modernToolGateway(t, cfg, nil)
				var hits atomic.Int32
				p.client.Transport = poolTransport(func(_ *http.Request) (*http.Response, error) {
					hits.Add(1)
					w := httptest.NewRecorder()
					http.Error(w, "down", http.StatusServiceUnavailable)
					return w.Result(), nil
				})
				w := modernToolRequest(t, h, "r", tc.method, "", "", tc.subject)
				require.Equal(t, tc.want, w.Code)
				require.Zero(t, hits.Load())
			}
		})
	}
}
