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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func autoListenConfig(endpoint string, callbacks bool) *filterapi.Config {
	cfg := autoConfig(endpoint)
	r := &cfg.MCPConfig.Routes[0]
	r.TranslationSubscriptions = true
	r.SubscriptionRoute = r.Name + "@listen-revision-a"
	if callbacks {
		r.TranslationCallbacks = true
		r.CallbackRoute = r.Name + "@revision-a"
	}
	return cfg
}

func autoListenRoute(callbacks bool) filterapi.MCPRoute {
	r := modernSubscriptionRoute()
	r.LegacyToModern, r.AutoTranslation = false, true
	r.DiscoveryProtocols["b"] = discoveryAuto
	if callbacks {
		r.TranslationCallbacks = true
		r.CallbackRoute = r.Name + "@revision-a"
	}
	return r
}

func TestAutoListenSDK(t *testing.T) {
	for _, tc := range []struct {
		name      string
		callbacks bool
		version   string
	}{
		{"subscriptions only", false, protocolVersion20250618},
		{"with callbacks", true, protocolVersion20251125},
	} {
		t.Run(tc.name+"/legacy backend", func(t *testing.T) {
			runTranslatedListenSDK(t, autoListenConfig("", tc.callbacks))
		})
		t.Run(tc.name+"/modern backend", func(t *testing.T) {
			route := autoListenRoute(tc.callbacks)
			runLegacyListenSDK(t, &route, tc.version)
		})
	}
}

func TestAutoListenOwnership(t *testing.T) {
	t.Run("authorization and forwarded identity", func(t *testing.T) {
		route := autoListenRoute(true)
		runLegacyListenAccess(t, &route)
	})
	t.Run("reserve capacity for URI", func(t *testing.T) {
		runLegacyListenResourceOnly(t, func() filterapi.MCPRoute { return autoListenRoute(false) })
	})
	t.Run("withdraw approved GET", func(t *testing.T) {
		runTranslatedListenRevocation(t, autoListenConfig("http://localhost", true))
	})
}

// Keep the original GET open while the backend changes. A cached public
// result must never let a new URI reach an incompatible target.
func TestAutoListenResourceChange(t *testing.T) {
	for _, change := range []string{"downgrade", "remove subscribe", "still supported"} {
		t.Run(change, func(t *testing.T) {
			var probes, lists, resources atomic.Int32
			backend := modernListenBackend(t, func(w http.ResponseWriter, r *http.Request, _ string, wire modernListenWire) {
				if len(wire.Params.Notifications.ResourceSubscriptions) == 0 {
					lists.Add(1)
					wire.ack(w, `{"toolsListChanged":true}`)
				} else {
					resources.Add(1)
					wire.ack(w, `{"resourceSubscriptions":["ui://page"]}`)
				}
				<-r.Context().Done()
			})
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(mcpMethodHeader) != "server/discover" {
					backend.ServeHTTP(w, r)
					return
				}
				var msg legacyTestMessage
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
					return
				}
				assert.Equal(t, "server/discover", msg.Method)
				assert.Nil(t, msg.Params["notifications"])
				assert.Empty(t, r.Header.Get(sessionIDHeader))
				assert.Empty(t, r.Header.Get("Mcp-Param-Injected"))
				result := strings.Replace(autoPublicResult, `"tools":{}`, `"tools":{"listChanged":true},"resources":{"subscribe":true}`, 1)
				result = strings.Replace(result, "1000", "60000", 1)
				if probes.Add(1) > 1 {
					assert.Equal(t, "route@listen-revision-a", r.Header.Get(internalapi.MCPRouteHeader))
					if lists.Load() > 0 {
						switch change {
						case "downgrade":
							http.Error(w, "not initialized", http.StatusBadRequest)
							return
						case "remove subscribe":
							result = strings.Replace(result, `"subscribe":true`, `"subscribe":false`, 1)
						}
					}
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, msg.ID, result)
			})
			route := autoListenRoute(true)
			cfg, h := legacyListenGateway(t, upstream, &route)
			c := newLegacyListenClient(t, h, protocolVersion20251125)
			res, _ := c.get(t)
			defer res.Close()
			reply := c.post(t, legacySubscribe)
			if change == "still supported" {
				require.Contains(t, reply, `"result":{}`)
				require.EqualValues(t, 1, resources.Load())
			} else {
				require.Contains(t, reply, "subscription unavailable")
				require.Zero(t, resources.Load())
				checkStreamCount(t, cfg, 1)
			}
			require.EqualValues(t, 3, probes.Load())
			require.EqualValues(t, 1, lists.Load())
			require.NoError(t, res.Close())
			checkStreamCount(t, cfg, 0)
		})
	}
}

func TestAutoListenNativeModern(t *testing.T) {
	var native, probes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "r", r.Header.Get(internalapi.MCPRouteHeader))
		if r.Header.Get(mcpMethodHeader) == "server/discover" {
			probes.Add(1)
			var msg legacyTestMessage
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, msg.ID, strings.Replace(autoPublicResult, "1000", "60000", 1))
			return
		}
		native.Add(1)
		assert.Equal(t, "subscriptions/listen", r.Header.Get(mcpMethodHeader))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{"toolsListChanged":true}}}`+"\n\n")
	}))
	defer upstream.Close()
	peer, bind := legacyToolPeer(t, `{"tools":{}}`, nil)
	var modern atomic.Bool
	modern.Store(true)
	cfg, h := listenTestGateway(t, autoListenConfig(upstream.URL, true), autoLegacyBinding(bind, &modern))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	listen := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, legacyListenRequest(ctx, "23", `{"toolsListChanged":true}`))
		return w
	}
	for range 2 {
		w := listen()
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.True(t, w.Flushed)
		require.Contains(t, w.Body.String(), "notifications/subscriptions/acknowledged")
	}
	require.EqualValues(t, 2, probes.Load())
	require.Zero(t, peer.initialize.Load())
	// Prime both public caches on the normal route, then detect a
	// downgrade through the new stream before the entries expire.
	discover := func() {
		w := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	discover()
	require.EqualValues(t, 3, probes.Load())
	modern.Store(false)
	w := listen()
	require.Contains(t, w.Body.String(), "notifications/subscriptions/acknowledged")
	require.EqualValues(t, 1, peer.initialize.Load())
	require.EqualValues(t, 2, native.Load())
	discover()
	require.EqualValues(t, 2, peer.initialize.Load(), "ordinary discovery must use a legacy session after downgrade")
	checkStreamCount(t, cfg, 0)
}

// A native legacy session must retain all its original capabilities,
// even when the translated stream budget would be too small.
func TestAutoListenNativeLegacy(t *testing.T) {
	var gets atomic.Int32
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.Header.Get(internalapi.MCPBackendHeader)
		if r.Method == http.MethodGet {
			assert.Equal(t, "legacy-"+name, r.Header.Get(sessionIDHeader))
			gets.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var msg legacyTestMessage
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
			return
		}
		switch msg.Method {
		case "server/discover":
			http.Error(w, "not initialized", http.StatusBadRequest)
		case "initialize":
			w.Header().Set(sessionIDHeader, "legacy-"+name)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","serverInfo":{"name":"legacy","version":"1"},"capabilities":{"tools":{"listChanged":true},"resources":{"subscribe":true}}}}`, msg.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected legacy operation %s", msg.Method)
		}
	})
	route := autoListenRoute(true)
	for i := range maxPrincipalStreams {
		name := fmt.Sprintf("peer%d", i)
		route.Backends = append(route.Backends, filterapi.MCPBackend{Name: name})
		route.DiscoveryProtocols[name] = discoveryAuto
	}
	cfg, h := legacyListenGateway(t, backend, &route)
	init := testTranslationRequest(t, h, http.MethodPost, "", legacyInit)
	require.Equal(t, http.StatusOK, init.Code, init.Body.String())
	require.Contains(t, init.Body.String(), `"subscribe":true`)
	c := &legacyListenClient{srv: httptest.NewServer(h), sid: init.Header().Get(sessionIDHeader)}
	defer c.srv.Close()
	res := c.do(t, http.MethodGet, "")
	defer res.Body.Close()
	require.Equal(t, http.StatusAccepted, res.StatusCode)
	require.Eventually(t, func() bool { return int(gets.Load()) == len(route.Backends) }, time.Second, time.Millisecond)
	checkStreamCount(t, cfg, 0)
}

func TestAutoListenRejectedID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not initialized", http.StatusBadRequest)
	}))
	defer srv.Close()
	for _, change := range []string{"withdraw approval", "reject update"} {
		t.Run(change, func(t *testing.T) {
			cfg := autoListenConfig(srv.URL, true)
			p, h := listenTestGateway(t, cfg, nil)
			cfg.MCPConfig.Routes[0].SessionBindings = nil
			if change == "reject update" {
				cfg.MCPConfig.Routes[0].SubscriptionRoute = ""
				require.Error(t, p.LoadConfig(t.Context(), cfg))
			} else {
				require.NoError(t, p.LoadConfig(t.Context(), cfg))
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, legacyListenRequest(t.Context(), listenID, `{"toolsListChanged":true}`))
			require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"id":`+listenID)
			checkStreamCount(t, p, 0)
		})
	}
}
