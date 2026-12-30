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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

const listenID = "9007199254740993"

func legacyListenRequest(ctx context.Context, id, filter string) *http.Request {
	p := strings.TrimSuffix(string(discoverParams()), "}") + `,"notifications":` + filter + "}"
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"subscriptions/listen","params":%s}`, id, p)
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set(internalapi.MCPRouteHeader, "r")
	r.Header.Set(mcpProtocolVersionHeader, protocolVersion20260728)
	r.Header.Set(mcpMethodHeader, "subscriptions/listen")
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set("Last-Event-ID", "foreign")
	r.Header.Set(internalapi.MCPJWTClaimsHeader, `{"iss":"issuer","tid":"org","sub":"alice","exp":2100000000}`)
	return r
}

func listenTestGateway(t *testing.T, config *filterapi.Config, bind sessionBinding) (*ProxyConfig, http.Handler) {
	t.Helper()
	config.MCPConfig.Routes[0].TranslationSubscriptions = true
	cfg, mux := modernToolGateway(t, config, bind)
	require.True(t, cfg.routes["r"].legacyListen)
	return cfg, mux
}

func listenTestConfig() *filterapi.Config {
	cfg := legacyToolConfig()
	r := &cfg.MCPConfig.Routes[0]
	r.Backends = append(r.Backends, filterapi.MCPBackend{Name: "c"})
	r.DiscoveryProtocols["c"] = protocolVersion20250618
	binding := r.SessionBindings["b"]
	binding.Revision = uuid.NewString()
	r.SessionBindings["c"] = binding
	return cfg
}

func TestTranslatedListenSDK(t *testing.T) {
	runTranslatedListenSDK(t, legacyToolConfig())
}

func runTranslatedListenSDK(t *testing.T, config *filterapi.Config) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var calls atomic.Int32
	s := mcp.NewServer(&mcp.Implementation{Name: "legacy", Version: "1"}, &mcp.ServerOptions{
		SubscribeHandler: func(_ context.Context, req *mcp.SubscribeRequest) error {
			assert.Equal(t, "file:///a", req.Params.URI)
			calls.Add(1)
			return nil
		},
		UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
	})
	s.AddResource(&mcp.Resource{URI: "file:///a", Name: "a"}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return nil, fmt.Errorf("unexpected read")
	})
	callbacks := config.MCPConfig.Routes[0].TranslationCallbacks
	var answered atomic.Bool
	if callbacks {
		mcp.AddTool(s, &mcp.Tool{Name: "check"}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			_, err := req.Session.ListRoots(ctx, &mcp.ListRootsParams{})
			answered.Store(err == nil)
			return &mcp.CallToolResult{}, nil, err
		})
	}
	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil))
	defer upstream.Close()
	config.MCPConfig.BackendListenerAddr = upstream.URL
	cfg, h := listenTestGateway(t, config, func(context.Context, sessionTarget, bool) (string, http.RoundTripper) {
		return upstream.URL, http.DefaultTransport
	})
	gateway := httptest.NewServer(h)
	defer gateway.Close()
	req := legacyListenRequest(ctx, listenID, `{"resourceSubscriptions":["b+file:///a"]}`)
	req.URL.Scheme = "http"
	req.URL.Host = gateway.Listener.Addr().String()
	req.RequestURI = ""
	resp, err := gateway.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("listen returned %d: %s", resp.StatusCode, body)
	}
	require.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	require.Empty(t, resp.Header.Get(sessionIDHeader))
	events := newSessionEvents(resp.Body)
	ack, err := events.next(maxStreamEventBytes)
	require.NoError(t, err)
	require.Contains(t, string(ack), `"io.modelcontextprotocol/subscriptionId":`+listenID)
	require.Contains(t, string(ack), `"resourceSubscriptions":["b+file:///a"]`)
	require.EqualValues(t, 1, calls.Load())
	if callbacks {
		// Complete a separate interaction while the subscription remains live.
		post := func(id, retry string) *httptest.ResponseRecorder {
			return callbackMethodPOST(ctx, h, "tools/call", "b__check", id, "alice", callbackRoots, retry)
		}
		state := callbackState(t, post("1", ""))
		reply := post("2", fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":{"roots":[]}}`, state))
		require.Contains(t, reply.Body.String(), `"resultType":"complete"`)
		require.True(t, answered.Load())
	}
	require.NoError(t, s.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: "file:///a"}))
	event, err := events.next(maxStreamEventBytes)
	require.NoError(t, err)
	require.Contains(t, string(event), `"io.modelcontextprotocol/subscriptionId":`+listenID)
	require.Contains(t, string(event), `"uri":"b+file:///a"`)
	require.NoError(t, resp.Body.Close())
	checkStreamCount(t, cfg, 0)
	if callbacks {
		// The completed interaction may return its own session to the pool.
		require.NoError(t, cfg.ShutdownSessions(ctx))
	}
	require.Eventually(t, func() bool { return cfg.sessions.snapshot().live == 0 }, time.Second, time.Millisecond)
}

func TestTranslatedListenFanout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var gets, posts, pongs, deletes atomic.Int32
	// Both legacy versions send early events. Each may only see its own URI.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.Header.Get(internalapi.MCPBackendHeader)
		ver := protocolVersion20251125
		if name == "c" {
			ver = protocolVersion20250618
		}
		assert.Empty(t, r.Header.Get(mcpMethodHeader))
		assert.Empty(t, r.Header.Get("Last-Event-ID"))
		if r.Method == http.MethodDelete {
			assert.Empty(t, r.Header.Get("Authorization"))
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		assert.Equal(t, "Bearer private", r.Header.Get("Authorization"))
		if r.Header.Get(sessionIDHeader) != "" {
			assert.Equal(t, "session-"+name, r.Header.Get(sessionIDHeader))
			assert.Equal(t, ver, r.Header.Get(protocolVersionHeader))
		}
		if r.Method == http.MethodGet {
			gets.Add(1)
			assert.Equal(t, "session-"+name, r.Header.Get(sessionIDHeader))
			assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
			assert.Empty(t, r.Header.Get("Content-Type"))
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprint(w, "\ufeff: comment\r\n\r\nid: private\rdata: {\"jsonrpc\":\"2.0\",\rdata: \"method\":\"notifications/tools/list_changed\",\"params\":{\"_meta\":{\"secret\":true}}}\r\r")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/prompts/list_changed\"}\n\n")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":\"file:///private\"}}\n\n")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"ping\",\"id\":"+listenID+"}\n\n")
			uri := "file:///a"
			if name == "c" {
				uri = "ui://b"
			}
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":%q}}\n\n", uri)
			return
		}
		var msg legacyTestMessage
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&msg)) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch msg.Method {
		case "initialize":
			assert.Equal(t, `"`+ver+`"`, string(msg.Params["protocolVersion"]))
			w.Header().Set(sessionIDHeader, "session-"+name)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"serverInfo":{"name":"fake","version":"1"},"protocolVersion":%q,"capabilities":{"tools":{"listChanged":%t},"resources":{"subscribe":true}}}}`, msg.ID, ver, name == "b")
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "resources/subscribe":
			posts.Add(1)
			assert.NotEqual(t, listenID, string(msg.ID))
			want := `"file:///a"`
			if name == "c" {
				want = `"ui://b"`
			}
			assert.Len(t, msg.Params, 1)
			assert.Equal(t, want, string(msg.Params["uri"]))
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, msg.ID)
		case "":
			pongs.Add(1)
			assert.Equal(t, listenID, string(msg.ID))
			assert.JSONEq(t, "{}", string(msg.Result))
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected POST %q", msg.Method)
		}
	}))
	defer upstream.Close()
	cfg, h := listenTestGateway(t, listenTestConfig(), func(context.Context, sessionTarget, bool) (string, http.RoundTripper) {
		return upstream.URL, http.DefaultTransport
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, legacyListenRequest(ctx, `"client"`, `{"toolsListChanged":true,"resourcesListChanged":true,"resourceSubscriptions":["ui://c/b","b+file:///a"]}`))
	require.Equal(t, 200, w.Code, w.Body.String())
	require.NoError(t, cfg.ShutdownSessions(ctx))
	for _, n := range []*atomic.Int32{&gets, &posts, &pongs, &deletes} {
		require.EqualValues(t, 2, n.Load())
	}
	body := w.Body.String()
	require.NotContains(t, body, "private")
	require.NotContains(t, body, "secret")
	require.NotContains(t, body, "prompts")
	require.NotContains(t, body, "resourcesListChanged")
	require.Equal(t, 1, strings.Count(body, "notifications/tools/list_changed"))
	require.Equal(t, 2, strings.Count(body, "notifications/resources/updated"))
	require.Equal(t, 5, strings.Count(body, `"io.modelcontextprotocol/subscriptionId":"client"`))
	require.Contains(t, body, `"uri":"b+file:///a"`)
	require.Contains(t, body, `"uri":"ui://c/b"`)
	frames := strings.Split(strings.TrimSpace(body), "\n\n")
	require.Len(t, frames, 5)
	require.Contains(t, frames[0], "notifications/subscriptions/acknowledged")
	require.Contains(t, frames[0], `"resourceSubscriptions":["b+file:///a","ui://c/b"]`)
	require.Contains(t, frames[4], `"id":"client"`)
	require.Contains(t, frames[4], `"io.modelcontextprotocol/subscriptionId":"client"`)
	require.Contains(t, frames[4], `"resultType":"complete"`)
}

func resourceListenFilter(t *testing.T, n int) string {
	t.Helper()
	var f mcp.NotificationSubscriptions
	for i := range n {
		f.ResourceSubscriptions = append(f.ResourceSubscriptions, fmt.Sprintf("b+file:///%d", i))
	}
	raw, err := json.Marshal(f)
	require.NoError(t, err)
	return string(raw)
}

func TestTranslatedListenAdmission(t *testing.T) {
	const valid = `{"resourceSubscriptions":["b+file:///a"]}`
	for _, tc := range []struct {
		name   string
		filter string
		status int
	}{
		{"disabled", valid, 404},
		{"no-identity", valid, 403},
		{"denied", valid, 403},
		{"excluded", valid, 403},
		{"json-only", valid, 406},
		{"no-id", valid, 400},
		{"null", "null", 400},
		{"wrong-owner", `{"resourceSubscriptions":["else+file:///a"]}`, 404},
		{"noncanonical", `{"resourceSubscriptions":["b+ui://a"]}`, 400},
		{"empty", `{"resourceSubscriptions":["b+"]}`, 400},
		{"duplicate", `{"resourceSubscriptions":["b+file:///a","b+file:///a"]}`, 400},
		{"over-limit", resourceListenFilter(t, maxListenResources+1), 400},
		{"large-uri", `{"resourceSubscriptions":["b+file:///` + strings.Repeat("u", maxStreamEventBytes-32) + `"]}`, 400},
		{"large-id", valid, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := &sessionPeer{}
			config := legacyToolConfig()
			r := &config.MCPConfig.Routes[0]
			r.TranslationSubscriptions = tc.name != "disabled"
			if tc.name == "denied" {
				r.Authorization.DefaultAction = filterapi.AuthorizationActionDeny
			}
			if tc.name == "excluded" {
				r.BackendSelector = &filterapi.MCPRouteAuthorization{VerifiedJWT: true, DefaultAction: filterapi.AuthorizationActionDeny}
			}
			cfg, h := modernToolGateway(t, config, peer.bind)
			require.Equal(t, tc.name != "disabled", cfg.routes["r"].legacyListen)
			id := listenID
			if tc.name == "large-id" {
				id = `"` + strings.Repeat("x", maxStreamEventBytes) + `"`
			}
			req := legacyListenRequest(t.Context(), id, tc.filter)
			switch tc.name {
			case "no-identity":
				req.Header.Del(internalapi.MCPJWTClaimsHeader)
			case "json-only":
				req.Header.Set("Accept", "application/json, text/event-stream;q=0")
			case "no-id":
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				req.Body = io.NopCloser(strings.NewReader(strings.Replace(string(body), `"id":`+listenID+",", "", 1)))
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code)
			if tc.name == "no-id" {
				require.Contains(t, w.Body.String(), `"id":null`)
			} else if tc.name != "disabled" {
				require.Contains(t, w.Body.String(), `"id":`+id)
			}
			require.Zero(t, peer.initialize.Load())
		})
	}
}

func TestTranslatedListenNoCapabilities(t *testing.T) {
	peer := &sessionPeer{}
	cfg, h := listenTestGateway(t, legacyToolConfig(), peer.bind)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, legacyListenRequest(t.Context(), listenID, `{"toolsListChanged":true,"resourceSubscriptions":["b+file:///a"]}`))
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), `"notifications":{}`)
	require.Contains(t, w.Body.String(), `"id":`+listenID)
	require.NotContains(t, w.Body.String(), "file:///a")
	require.NoError(t, cfg.ShutdownSessions(t.Context()))
	require.EqualValues(t, 1, peer.closed.Load())
	require.Zero(t, peer.calls.Load())
}

func TestTranslatedListenOpenFailure(t *testing.T) {
	for _, mode := range []string{"no-session", "redirect", "get-rejected", "wrong-type", "wrong-session", "duplicate-session", "subscribe-rejected", "mismatched-response"} {
		t.Run(mode, func(t *testing.T) {
			peer, base := legacyToolPeer(t, `{"resources":{"subscribe":true}}`, nil)
			var gets, posts atomic.Int32
			cfg, h := listenTestGateway(t, legacyToolConfig(), func(ctx context.Context, key sessionTarget, cleanup bool) (string, http.RoundTripper) {
				endpoint, next := base(ctx, key, cleanup)
				return endpoint, poolTransport(func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet:
						gets.Add(1)
						w := httptest.NewRecorder()
						w.Header().Set("Content-Type", "text/event-stream")
						switch mode {
						case "redirect":
							w.Header().Set("Location", "http://foreign.invalid/")
							w.WriteHeader(http.StatusTemporaryRedirect)
						case "get-rejected":
							w.WriteHeader(http.StatusMethodNotAllowed)
						case "wrong-type":
							w.Header().Set("Content-Type", "application/json")
						case "duplicate-session":
							w.Header().Add(sessionIDHeader, r.Header.Get(sessionIDHeader))
							w.Header().Add(sessionIDHeader, r.Header.Get(sessionIDHeader))
						case "wrong-session":
							w.Header().Set(sessionIDHeader, "foreign")
						}
						fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":\"file:///a\"}}\n\n")
						return w.Result(), nil
					case !cleanup && peer.notify.Load() != 0:
						posts.Add(1)
						var msg legacyTestMessage
						if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
							return nil, err
						}
						w := httptest.NewRecorder()
						w.Header().Set("Content-Type", "application/json")
						if mode == "subscribe-rejected" {
							fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"secret"}}`, msg.ID)
						} else {
							fmt.Fprint(w, `{"jsonrpc":"2.0","id":false,"result":{}}`)
						}
						return w.Result(), nil
					default:
						if mode == "no-session" && peer.initialize.Load() != 0 {
							return &http.Response{StatusCode: 202, Body: http.NoBody}, nil
						}
						resp, err := next.RoundTrip(r)
						if mode == "no-session" && resp != nil {
							resp.Header.Del(sessionIDHeader)
						}
						return resp, err
					}
				})
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, legacyListenRequest(t.Context(), listenID, `{"resourceSubscriptions":["b+file:///a"]}`))
			require.Equal(t, 502, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"id":`+listenID)
			require.NotContains(t, w.Body.String(), "acknowledged")
			require.NotContains(t, w.Body.String(), "secret")
			require.NoError(t, cfg.ShutdownSessions(t.Context()))
			require.Zero(t, cfg.sessions.snapshot().live)
			if mode == "no-session" {
				require.Zero(t, gets.Load())
				return
			}
			require.EqualValues(t, 1, gets.Load())
			require.EqualValues(t, 1, peer.closed.Load())
			if mode == "subscribe-rejected" || mode == "mismatched-response" {
				require.EqualValues(t, 1, posts.Load())
			} else {
				require.Zero(t, posts.Load())
			}
		})
	}
}

func TestTranslatedListenFrames(t *testing.T) {
	r := newSessionEvents(strings.NewReader("\ufeff: ignore\r\n\r\ndata: one\r\ndata:two\r\rdata: partial"))
	data, err := r.next(64)
	require.NoError(t, err)
	require.Empty(t, data)
	data, err = r.next(64)
	require.NoError(t, err)
	require.Equal(t, "one\ntwo", string(data))
	_, err = r.next(64)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	for _, s := range []string{strings.Repeat("x", 65), strings.Repeat("data: v\n", 9) + "\n", strings.Repeat(": keepalive\r", 7) + "\r"} {
		_, err = newSessionEvents(strings.NewReader(s)).next(64)
		require.ErrorIs(t, err, errSubscriptionEvent)
	}
}

func TestTranslatedListenInvalidation(t *testing.T) {
	cache := newDiscoveryCache()
	k := discoveryKey{route: "r", backend: "b"}
	k2 := discoveryKey{route: "r", backend: "c"}
	cache.entries[k] = &discoveryEntry{}
	cache.entries[k2] = &discoveryEntry{}
	b := legacyListener{access: &sessionAccess{target: sessionTarget{route: "r", backend: "b"}}}
	require.NoError(t, b.event(nil, []byte(`{"jsonrpc":"2.0","method":"notifications/resources/list_changed"}`), cache))
	require.NotContains(t, cache.entries, k)
	require.Contains(t, cache.entries, k2)
	for _, event := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{}}`,
		`{"jsonrpc":"2.0","id":1,"method":"notifications/resources/list_changed"}`,
		`{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage"}`,
		`{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/resources/list_changed","result":{}}`,
	} {
		require.ErrorIs(t, b.event(nil, []byte(event), cache), errSubscriptionEvent)
	}
}

func TestTranslatedListenBoundGET(t *testing.T) {
	cfg, h := listenTestGateway(t, legacyToolConfig(), nil)
	p := cfg.sessions
	a := sessionCaller()
	a.target = cfg.routes["r"].legacyTargets["b"]
	key, err := p.partition(cfg.generation, &a)
	require.NoError(t, err)
	req, rt, err := p.request(t.Context(), &key, &a, &legacySession{id: "session", version: protocolVersion20251125}, nil)
	require.NoError(t, err)
	req.Method = http.MethodGet
	req.Header.Set(internalapi.MCPSessionPurposeHeader, "cleanup")
	b := rt.(*boundTransport)
	var calls int
	b.next = poolTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "GET", r.Method)
		require.Equal(t, "Bearer private", r.Header.Get("Authorization"))
		require.Equal(t, internalapi.MCPSessionListen, r.Header.Get(internalapi.MCPSessionPurposeHeader))
		require.Equal(t, a.target.revision, r.Header.Get(internalapi.MCPSessionRevisionHeader))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: http.NoBody}, nil
	})
	require.ErrorIs(t, failedSessionTrip(t, rt, req), errSessionUnavailable)
	peer := &sessionPeer{}
	p.bind = func(ctx context.Context, target sessionTarget, cleanup bool) (string, http.RoundTripper) {
		if !cleanup && peer.notify.Load() > 0 {
			return sessionEndpoint, b
		}
		return peer.bind(ctx, target, cleanup)
	}
	a.protocol = protocolVersion20251125
	a.expires = time.Now().Add(time.Minute)
	a.policy = "r"
	s := openTestSubscription(t, cfg.forRequest(), &a, "")
	listener := legacyListener{access: &a, stream: s}
	body, err := listener.get()
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.False(t, b.listen)
	s.release()
	require.NoError(t, cfg.LoadConfig(t.Context(), legacyToolConfig()))
	require.ErrorIs(t, failedSessionTrip(t, rt, req), errSessionUnavailable)
	require.Equal(t, 1, calls)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, legacyListenRequest(t.Context(), listenID, `{"toolsListChanged":true}`))
	require.Equal(t, 404, w.Code)
}

func TestTranslatedListenRevocation(t *testing.T) {
	runTranslatedListenRevocation(t, legacyToolConfig())
}

func runTranslatedListenRevocation(t *testing.T, config *filterapi.Config) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	peer, base := legacyToolPeer(t, `{"tools":{"listChanged":true}}`, nil)
	streamGone := make(chan struct{})
	bind := func(ctx context.Context, key sessionTarget, cleanup bool) (string, http.RoundTripper) {
		endpoint, next := base(ctx, key, cleanup)
		return endpoint, poolTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet {
				return next.RoundTrip(r)
			}
			reader, writer := io.Pipe()
			go func() {
				<-r.Context().Done()
				writer.CloseWithError(r.Context().Err())
				close(streamGone)
			}()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
		})
	}
	auto := config.MCPConfig.Routes[0].AutoTranslation
	if auto {
		bind = autoLegacyBindingForVersion(bind, &atomic.Bool{}, protocolVersion20251125)
	}
	cfg, h := listenTestGateway(t, config, bind)
	gateway := httptest.NewServer(h)
	defer gateway.Close()
	req := legacyListenRequest(ctx, listenID, `{"toolsListChanged":true}`)
	req.URL.Scheme = "http"
	req.URL.Host = gateway.Listener.Addr().String()
	req.RequestURI = ""
	resp, err := gateway.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	events := newSessionEvents(resp.Body)
	ack, err := events.next(maxStreamEventBytes)
	require.NoError(t, err)
	require.Contains(t, string(ack), "acknowledged")
	if auto {
		config.MCPConfig.Routes[0].SessionBindings = nil
		require.NoError(t, cfg.LoadConfig(ctx, config))
		require.False(t, cfg.routes["r"].legacyListen)
		require.True(t, cfg.routes["r"].modernListen)
	} else {
		require.NoError(t, cfg.LoadConfig(ctx, legacyToolConfig()))
	}
	select {
	case <-streamGone:
	case <-ctx.Done():
		t.Fatal("GET did not stop on route revocation")
	}
	_, err = events.next(maxStreamEventBytes)
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, cfg.ShutdownSessions(ctx))
	require.Zero(t, cfg.sessions.snapshot().live)
	require.EqualValues(t, 1, peer.initialize.Load())
}

func TestTranslatedListenSetupFailureCancelsPeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	config := listenTestConfig()
	config.MCPConfig.Routes[0].DiscoveryProtocols["c"] = protocolVersion20251125
	peer, base := legacyToolPeer(t, `{"tools":{"listChanged":true}}`, nil)
	entered := make(chan struct{})
	interrupted := make(chan struct{})
	cfg, h := listenTestGateway(t, config, func(ctx context.Context, key sessionTarget, cleanup bool) (string, http.RoundTripper) {
		endpoint, next := base(ctx, key, cleanup)
		return endpoint, poolTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet {
				return next.RoundTrip(r)
			}
			if key.backend == "b" {
				close(entered)
				<-r.Context().Done()
				close(interrupted)
				return nil, r.Context().Err()
			}
			select {
			case <-entered:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: 405, Body: http.NoBody}, nil
		})
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, legacyListenRequest(ctx, listenID, `{"toolsListChanged":true}`))
	require.Equal(t, 502, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), "acknowledged")
	select {
	case <-interrupted:
	default:
		t.Fatal("other GET is still running")
	}
	require.NoError(t, cfg.ShutdownSessions(ctx))
	require.EqualValues(t, 2, peer.closed.Load())
	require.Empty(t, cfg.sessions.subscriptions)
}

func TestTranslatedListenEarlyEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		config := listenTestConfig()
		r := &config.MCPConfig.Routes[0]
		r.DiscoveryProtocols["c"] = protocolVersion20251125
		first := r.SessionBindings["b"]
		first.RemoteTTLMillis = 700
		r.SessionBindings["b"] = first
		peer, base := legacyToolPeer(t, `{"tools":{"listChanged":true}}`, nil)
		_, h := listenTestGateway(t, config, func(ctx context.Context, key sessionTarget, cleanup bool) (string, http.RoundTripper) {
			endpoint, next := base(ctx, key, cleanup)
			return endpoint, poolTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					return next.RoundTrip(r)
				}
				response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: http.NoBody}
				if key.backend == "c" {
					reader, writer := io.Pipe()
					response.Body = reader
					go func() {
						defer writer.Close()
						select {
						case <-r.Context().Done():
							return
						case <-time.After(1100 * time.Millisecond):
							assert.EqualValues(t, 1, peer.closed.Load())
							fmt.Fprint(writer, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
						}
					}()
				}
				return response, nil
			})
		})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, legacyListenRequest(ctx, listenID, `{"toolsListChanged":true}`))
		require.Contains(t, w.Body.String(), "complete")
		require.Contains(t, w.Body.String(), "notifications/tools/list_changed")
	})
}

func TestTranslatedListenInitialUpdates(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusAccepted} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			reader, writer := io.Pipe()
			defer writer.Close()
			peer, base := legacyToolPeer(t, `{"resources":{"subscribe":true}}`, nil)
			var posts int
			cfg, h := listenTestGateway(t, legacyToolConfig(), func(ctx context.Context, key sessionTarget, cleanup bool) (string, http.RoundTripper) {
				endpoint, next := base(ctx, key, cleanup)
				return endpoint, poolTransport(func(r *http.Request) (*http.Response, error) {
					resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}}
					if r.Method == http.MethodGet {
						resp.StatusCode = status
						resp.Header.Set(sessionIDHeader, r.Header.Get(sessionIDHeader))
						context.AfterFunc(r.Context(), func() { writer.CloseWithError(r.Context().Err()) })
						resp.Body = reader
						return resp, nil
					}
					if cleanup || peer.notify.Load() == 0 {
						return next.RoundTrip(r)
					}
					var msg legacyTestMessage
					if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
						return nil, err
					}
					if msg.Method != "resources/subscribe" {
						return nil, fmt.Errorf("unexpected %s", msg.Method)
					}
					posts++
					if posts == maxListenResources {
						writer.Close()
					}
					// The POST is the only source of the initial update.
					data := fmt.Sprintf("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":%s}}\n\n", msg.Params["uri"])
					data += fmt.Sprintf("data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{}}\n\n", msg.ID)
					resp.Body = io.NopCloser(strings.NewReader(data))
					return resp, nil
				})
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, legacyListenRequest(ctx, listenID, resourceListenFilter(t, maxListenResources)))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, maxListenResources, posts)
			frames := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
			require.Len(t, frames, maxListenResources+2)
			require.Contains(t, frames[0], "notifications/subscriptions/acknowledged")
			for i := range maxListenResources {
				require.Contains(t, frames[i+1], fmt.Sprintf(`"uri":"b+file:///%d"`, i))
			}
			require.Contains(t, frames[len(frames)-1], `"resultType":"complete"`)
			require.NoError(t, cfg.ShutdownSessions(ctx))
			require.EqualValues(t, 1, peer.closed.Load())
		})
	}
}

type listenDeadlineWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *listenDeadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func TestTranslatedListenWriteDeadline(t *testing.T) {
	// Inspect the deadline while the writer is idle immediately after
	// flushing the acknowledgement. No following event should be needed.
	synctest.Test(t, func(t *testing.T) {
		c, stop := context.WithCancel(t.Context())
		defer stop()
		g := legacyListenGroup{ctx: c, id: json.RawMessage("1")}
		w := &listenDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		done := make(chan error, 1)
		go func() { done <- g.write(w, &mcp.NotificationSubscriptions{}, nil, 1) }()
		synctest.Wait()
		require.True(t, w.Flushed)
		require.True(t, w.deadline.IsZero())
		stop()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestTranslatedListenQueueTransition(t *testing.T) {
	cfg, _, a, _ := subscriptionFixture(t, &sessionPeer{})
	s := openTestSubscription(t, cfg.forRequest(), &a, "")
	g := &legacyListenGroup{ready: make(chan *legacyListener, maxStreamEvents+1)}
	b := &legacyListener{stream: s}
	for range maxStreamEvents {
		require.NoError(t, b.queue(g, make([]byte, maxStreamEventBytes)))
	}
	require.ErrorIs(t, b.queue(g, []byte("overflow")), errSessionOverload)
	require.Empty(t, g.ready)
	var initial int
	require.NoError(t, b.activate(func(event []byte) error {
		if initial == 0 {
			require.NoError(t, b.queue(g, []byte("live")))
		}
		initial++
		require.Len(t, event, maxStreamEventBytes)
		return nil
	}))
	require.Equal(t, maxStreamEvents, initial)
	require.Empty(t, b.early)
	require.Len(t, g.ready, 1)
	data, err := (<-g.ready).stream.next()
	require.NoError(t, err)
	require.Equal(t, "live", string(data))
	for range maxStreamEvents {
		require.NoError(t, b.queue(g, []byte("item")))
	}
	require.ErrorIs(t, b.queue(g, []byte("another")), errSessionOverload)
}

func TestTranslatedSubscriptionCapabilities(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, identity := range []string{"", "alice"} {
			config := legacyToolConfig()
			config.MCPConfig.Routes[0].TranslationCallbacks = !enabled
			config.MCPConfig.Routes[0].TranslationSubscriptions = enabled
			_, bind := legacyToolPeer(t, `{"resources":{"subscribe":true,"listChanged":true},"tools":{"listChanged":true},"prompts":{}}`, nil)
			_, h := modernToolGateway(t, config, bind)
			w := modernToolRequest(t, h, "r", "server/discover", "", "", identity)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var response struct {
				Result mcp.DiscoverResult `json:"result"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			caps := response.Result.Capabilities
			require.NotNil(t, caps)
			require.NotNil(t, caps.Resources)
			require.Equal(t, enabled && identity != "", caps.Resources.Subscribe)
			require.Equal(t, enabled && identity != "", caps.Resources.ListChanged)
			require.Equal(t, enabled && identity != "", caps.Tools.ListChanged)
			require.False(t, caps.Prompts.ListChanged)
		}
	}
}

func TestTranslatedListenEffectiveTargets(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		count, capable, wantGET, status int
		noSession                       bool
	}{
		{"sessionless peer", 2, 2, 1, http.StatusOK, true},
		{"one eligible", 5, 1, 1, http.StatusOK, false},
		{"at capacity", 5, maxPrincipalStreams, maxPrincipalStreams, http.StatusOK, false},
		{"too many eligible", 5, 5, 0, http.StatusServiceUnavailable, false},
		{"none eligible", 5, 0, 0, http.StatusOK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := legacyToolConfig()
			r := &config.MCPConfig.Routes[0]
			for i := 1; i < tc.count; i++ {
				name := fmt.Sprintf("peer%d", i)
				r.Backends = append(r.Backends, filterapi.MCPBackend{Name: name})
				r.DiscoveryProtocols[name] = protocolVersion20251125
				binding := r.SessionBindings["b"]
				binding.Revision = uuid.NewString()
				r.SessionBindings[name] = binding
			}
			var gets atomic.Int32
			_, h := listenTestGateway(t, config, func(_ context.Context, key sessionTarget, _ bool) (string, http.RoundTripper) {
				eligible := slices.ContainsFunc(r.Backends[:tc.capable], func(b filterapi.MCPBackend) bool { return key.backend == b.Name })
				sessionless := tc.noSession && key.backend != "b"
				return "http://local/", poolTransport(func(req *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					switch req.Method {
					case http.MethodDelete:
						w.WriteHeader(http.StatusNoContent)
					case http.MethodGet:
						gets.Add(1)
						assert.True(t, eligible && !sessionless)
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
					default:
						var msg legacyTestMessage
						if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
							return nil, err
						}
						if msg.Method == "initialize" {
							if !sessionless {
								w.Header().Set(sessionIDHeader, "opaque-"+key.backend)
							}
							w.Header().Set("Content-Type", "application/json")
							fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","serverInfo":{"name":"peer","version":"1"},"capabilities":{"tools":{"listChanged":%t}}}}`, msg.ID, eligible)
						} else {
							assert.Equal(t, "notifications/initialized", msg.Method)
							w.WriteHeader(http.StatusAccepted)
						}
					}
					return w.Result(), nil
				})
			})
			discover := modernToolRequest(t, h, "r", "server/discover", "", "", "alice")
			require.Equal(t, http.StatusOK, discover.Code, discover.Body.String())
			if tc.wantGET > 0 {
				require.Contains(t, discover.Body.String(), `"listChanged":true`)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, legacyListenRequest(t.Context(), listenID, `{"toolsListChanged":true}`))
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.EqualValues(t, tc.wantGET, gets.Load())
			require.Equal(t, tc.wantGET, strings.Count(w.Body.String(), "notifications/tools/list_changed"))
		})
	}
}
