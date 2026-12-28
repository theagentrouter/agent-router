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

func autoCallbackConfig(endpoint string) *filterapi.Config {
	cfg := autoConfig(endpoint)
	r := &cfg.MCPConfig.Routes[0]
	r.TranslationCallbacks = true
	r.CallbackRoute = r.Name + "@revision-a"
	return cfg
}

func autoCallbackRoute() filterapi.MCPRoute {
	r := modernCallbackRoute()
	r.LegacyToModern, r.AutoTranslation = false, true
	r.DiscoveryProtocols["b"] = discoveryAuto
	return r
}

func TestAutoCallbackSDK(t *testing.T) {
	t.Run("legacy backend", func(t *testing.T) { runLegacyCallbackSDK(t, true) })
	t.Run("modern backend", func(t *testing.T) {
		runModernCallbackServer(t, true, func(endpoint string) { callSampleTool(t, endpoint, protocolVersion20251125) })
	})
}

func autoLegacyBinding(bind sessionBinding, modern *atomic.Bool) sessionBinding {
	return autoLegacyBindingForVersion(bind, modern, "")
}

func autoLegacyBindingForVersion(bind sessionBinding, modern *atomic.Bool, version string) sessionBinding {
	return func(ctx context.Context, target sessionTarget, cleanup bool) (string, http.RoundTripper) {
		endpoint, next := bind(ctx, target, cleanup)
		return endpoint, poolTransport(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get(mcpMethodHeader) != "server/discover" {
				return next.RoundTrip(r)
			}
			if modern.Load() {
				return autoBackendReply(r, autoPublicResult)
			}
			if version != "" {
				return autoBackendReply(r, strings.Replace(autoPublicResult, protocolVersion20260728, version, 1))
			}
			w := httptest.NewRecorder()
			http.Error(w, "not initialized", http.StatusBadRequest)
			return w.Result(), nil
		})
	}
}

func autoCallbackPeer(t *testing.T, answers *atomic.Int32) (*sessionPeer, sessionBinding) {
	t.Helper()
	return legacyToolPeer(t, `{"tools":{}}`, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		if msg.Method == "" {
			answers.Add(1)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":7,\"method\":\"roots/list\"}\n\n")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"content\":[]}}\n\n", msg.ID)
	})
}

// Modern clients retry on a new HTTP request. Discovery can select a
// different era even when the filter configuration has not changed.
func TestAutoCallbackModernRetry(t *testing.T) {
	for _, change := range []string{"upgrade", "withdraw approval", "disable callbacks", "reject update"} {
		t.Run(change, func(t *testing.T) {
			var answers, native atomic.Int32
			var modern atomic.Bool
			peer, bind := autoCallbackPeer(t, &answers)
			cfg := autoCallbackConfig("http://native.invalid/mcp")
			p, h := modernToolGateway(t, cfg, autoLegacyBinding(bind, &modern))
			p.client.Transport = poolTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get(mcpMethodHeader) == "server/discover" {
					return autoBackendReply(r, autoPublicResult)
				}
				native.Add(1)
				var msg legacyTestMessage
				if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
					return nil, err
				}
				assert.JSONEq(t, `"upstream"`, string(msg.Params["requestState"]))
				assert.JSONEq(t, `{"where":{"roots":[]}}`, string(msg.Params["inputResponses"]))
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`, msg.ID)
				return w.Result(), nil
			})
			post := func(id, retry string) *httptest.ResponseRecorder {
				return callbackPOST(t.Context(), h, id, "alice", callbackRoots, retry)
			}
			state := callbackState(t, post("1", ""))
			retry := fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":{"roots":[]}}`, state)
			want := http.StatusBadRequest
			switch change {
			case "upgrade":
				modern.Store(true)
				// A stale or misdirected retry cannot cancel the owner's round.
				for _, bad := range []struct{ id, subject, body string }{
					{"2", "bob", retry},
					{"2", "alice", retry + `,"extra":true`},
					{"1", "alice", retry},
					{"2", "alice", strings.Replace(retry, "roots", "other", 1)},
				} {
					w := callbackPOST(t.Context(), h, bad.id, bad.subject, callbackRoots, bad.body)
					require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
					p.sessions.mu.Lock()
					_, pending := p.sessions.inputs[state]
					p.sessions.mu.Unlock()
					require.True(t, pending)
				}
			case "withdraw approval":
				cfg.MCPConfig.Routes[0].SessionBindings = nil
				require.NoError(t, p.LoadConfig(t.Context(), cfg))
			case "disable callbacks":
				require.NoError(t, p.LoadConfig(t.Context(), unboundAutoConfig()))
			case "reject update":
				cfg.MCPConfig.Routes[0].CallbackRoute = ""
				require.Error(t, p.LoadConfig(t.Context(), cfg))
				want = http.StatusServiceUnavailable
			}
			for _, body := range []string{retry, strings.Replace(retry, "agent-router", `\u0061gent-router`, 1)} {
				w := post("9007199254740993", body)
				require.Equal(t, want, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), `"id":9007199254740993`)
			}
			quoted := post(`"9007199254740993"`, retry)
			require.Equal(t, want, quoted.Code)
			require.Contains(t, quoted.Body.String(), `"id":"9007199254740993"`)
			require.Zero(t, answers.Load())
			require.Zero(t, native.Load())
			require.EqualValues(t, 1, peer.calls.Load())
			if change == "upgrade" {
				w := post("3", `,"requestState":"upstream","inputResponses":{"where":{"roots":[]}}`)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.EqualValues(t, 1, native.Load())
				require.Eventually(t, func() bool {
					p.sessions.mu.Lock()
					defer p.sessions.mu.Unlock()
					return len(p.sessions.inputs) == 0 && len(p.sessions.operations) == 0 &&
						len(p.sessions.live) == 0 && peer.closed.Load() == 1
				}, time.Second, time.Millisecond)
				modern.Store(false)
				p.discovery.invalidate("r", "b")
				w = post("4", retry)
				require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
				require.Zero(t, answers.Load())
				require.EqualValues(t, 1, peer.calls.Load())
				require.EqualValues(t, 1, peer.initialize.Load())
			}
		})
	}
}

// A discovery response can constrain the original handshake to a
// single legacy version. Modern discovery no longer carries that value.
func TestAutoCallbackUpgradeIsolation(t *testing.T) {
	var answers atomic.Int32
	var modern atomic.Bool
	peer, bind := autoCallbackPeer(t, &answers)
	cfg := autoCallbackConfig("http://native.invalid/mcp")
	p, h := modernToolGateway(t, cfg, autoLegacyBindingForVersion(bind, &modern, protocolVersion20251125))
	p.client.Transport = poolTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "server/discover", r.Header.Get(mcpMethodHeader))
		return autoBackendReply(r, autoPublicResult)
	})
	start := func(subject string) string {
		state := callbackState(t, callbackPOST(t.Context(), h, "1", subject, callbackRoots, ""))
		return fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":{"roots":[]}}`, state)
	}
	alice, bob := start("alice"), start("bob")
	modern.Store(true)
	w := callbackPOST(t.Context(), h, "2", "alice", callbackRoots, alice)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Eventually(t, func() bool {
		p.sessions.mu.Lock()
		defer p.sessions.mu.Unlock()
		return len(p.sessions.operations) == 1 && len(p.sessions.inputs) == 1 &&
			len(p.sessions.live) == 1 && peer.closed.Load() == 1
	}, time.Second, time.Millisecond)
	require.Zero(t, answers.Load())

	modern.Store(false)
	p.discovery.invalidate("r", "b")
	w = callbackPOST(t.Context(), h, "3", "alice", callbackRoots, alice)
	require.Equal(t, http.StatusBadRequest, w.Code)
	w = callbackPOST(t.Context(), h, "2", "bob", callbackRoots, bob)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"resultType":"complete"`)
	require.EqualValues(t, 1, answers.Load())
	require.EqualValues(t, 2, peer.calls.Load())
	require.EqualValues(t, 2, peer.initialize.Load())
}

func TestAutoCallbackSingleUse(t *testing.T) {
	runLegacyCallbackSingleUse(t, true)
}

// An initialized legacy session pins its direction. Each answer still
// needs a fresh, revision-specific probe without the user's input.
func TestAutoCallbackLegacyAnswer(t *testing.T) {
	for _, change := range []string{"unchanged", "downgrade", "remove capability", "change revision"} {
		t.Run(change, func(t *testing.T) {
			f := &callbackFixture{t: t, versions: make(map[string]string)}
			var probes atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var msg continuationEnvelope
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
					return
				}
				route := r.Header.Get(internalapi.MCPRouteHeader)
				var result string
				switch msg.Method {
				case "server/discover":
					assert.Nil(t, msg.Params["inputResponses"])
					assert.Nil(t, msg.Params["requestState"])
					assert.Empty(t, r.Header.Get(mcpNameHeader))
					assert.Empty(t, r.Header.Get(sessionIDHeader))
					result = strings.Replace(autoPublicResult, "1000", "60000", 1)
					if f.calls.Load() > 0 {
						assert.Equal(t, "route@revision-a", route)
						// Prime the revision-specific path with a cacheable success.
						if probes.Add(1) == 1 {
							break
						}
						switch change {
						case "downgrade":
							http.Error(w, "not initialized", http.StatusBadRequest)
							return
						case "remove capability":
							result = strings.Replace(result, `"tools":{}`, `"prompts":{}`, 1)
						}
					}
				case "tools/list":
					result = `"result":` + listedTools
				case "tools/call":
					assert.Equal(t, "route@revision-a", route)
					n := f.calls.Add(1)
					if n > 1 {
						assert.JSONEq(t, `{"where":{"roots":[]}}`, string(msg.Params["inputResponses"]))
					}
					if n <= 2 {
						result = `"result":` + askRoots
					} else {
						result = `"result":{"content":[]}`
					}
				default:
					t.Errorf("unexpected method %q", msg.Method)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, msg.ID, result)
			}))
			t.Cleanup(upstream.Close)
			route := autoCallbackRoute()
			cfg, h := modernCallbackGatewayForRoute(t, upstream.URL, &route)
			f.cfg, f.gateway = cfg, httptest.NewServer(h)
			t.Cleanup(f.gateway.Close)
			t.Cleanup(cfg.BeginSessionShutdown)
			f.id = f.initialize(callbackInit)
			stream := f.stream(t.Context(), legacyCall)
			token := callbackID(t, callbackEvent(t, stream), "roots/list")
			require.Equal(t, http.StatusAccepted, f.post(f.id, token, emptyRoots, nil))
			token = callbackID(t, callbackEvent(t, stream), "roots/list")
			require.EqualValues(t, 1, probes.Load())
			if change == "change revision" {
				route.CallbackRoute = "route@revision-b"
				require.NoError(t, cfg.LoadConfig(t.Context(), &filterapi.Config{MCPConfig: &filterapi.MCPConfig{
					BackendListenerAddr: upstream.URL, Routes: []filterapi.MCPRoute{route},
				}}))
				require.NotEqual(t, http.StatusAccepted, f.post(f.id, token, emptyRoots, nil))
				require.EqualValues(t, 1, probes.Load())
			} else {
				require.Equal(t, http.StatusAccepted, f.post(f.id, token, emptyRoots, nil))
				final := callbackEvent(t, stream)
				require.EqualValues(t, 2, probes.Load())
				if change == "unchanged" {
					require.Contains(t, final, `"result"`)
					require.EqualValues(t, 3, f.calls.Load())
				} else {
					require.Contains(t, final, `"error"`)
				}
			}
			f.drained()
			if change != "unchanged" {
				require.EqualValues(t, 2, f.calls.Load())
			}
		})
	}
}

func TestAutoCallbackConfig(t *testing.T) {
	p := discoveryProxy(t, autoCallbackConfig("http://localhost"))
	t.Cleanup(p.BeginSessionShutdown)
	for _, change := range []func(*filterapi.MCPRoute){
		func(r *filterapi.MCPRoute) { r.Authorization.VerifiedJWT = false },
		func(r *filterapi.MCPRoute) { r.CallbackRoute = "other@revision-a" },
		func(r *filterapi.MCPRoute) { r.CallbackRoute = r.Name + "@listen-revision-a" },
		func(r *filterapi.MCPRoute) {
			r.TranslationSubscriptions = true
			r.SubscriptionRoute = r.Name + "@listen-revision-a"
		},
	} {
		cfg := autoCallbackConfig("http://localhost")
		change(&cfg.MCPConfig.Routes[0])
		require.Error(t, p.LoadConfig(t.Context(), cfg))
	}
}
