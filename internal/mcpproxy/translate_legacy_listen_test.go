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
)

const (
	legacySubscribe   = `{"jsonrpc":"2.0","id":9007199254740993,"method":"resources/subscribe","params":{"uri":"ui://b/page"}}`
	legacyUnsubscribe = `{"jsonrpc":"2.0","id":4,"method":"resources/unsubscribe","params":{"uri":"ui://b/page"}}`
)

func modernSubscriptionRoute() filterapi.MCPRoute {
	route := modernCallbackRoute()
	route.TranslationCallbacks = false
	route.CallbackRoute = ""
	route.TranslationSubscriptions = true
	route.SubscriptionRoute = "route@listen-revision-a"
	return route
}

func legacyListenGateway(t *testing.T, upstream http.Handler, route *filterapi.MCPRoute) (*ProxyConfig, http.Handler) {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg, h := modernCallbackGateway(t, srv.URL)
	route.TranslationSubscriptions = true
	route.SubscriptionRoute = "route@listen-revision-a"
	require.NoError(t, cfg.LoadConfig(t.Context(), &filterapi.Config{MCPConfig: &filterapi.MCPConfig{BackendListenerAddr: srv.URL, Routes: []filterapi.MCPRoute{*route}}}))
	require.True(t, cfg.routes["route"].modernListen)
	return cfg, h
}

type legacyListenClient struct {
	h   http.Handler
	srv *httptest.Server
	sid string
}

func newLegacyListenClient(t *testing.T, h http.Handler, version string) *legacyListenClient {
	t.Helper()
	init := testTranslationRequest(t, h, http.MethodPost, "", strings.Replace(legacyInit, protocolVersion20251125, version, 1))
	require.Equal(t, http.StatusOK, init.Code, init.Body.String())
	require.NotEmpty(t, init.Header().Get(sessionIDHeader))
	var response struct {
		Result mcp.InitializeResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(init.Body.Bytes(), &response))
	require.Equal(t, version, response.Result.ProtocolVersion)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(mcpProtocolVersionHeader, version)
		h.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &legacyListenClient{h: handler, srv: srv, sid: init.Header().Get(sessionIDHeader)}
}

func (c *legacyListenClient) do(t *testing.T, method, body string, mutate ...func(*http.Request)) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, c.srv.URL+"/mcp", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set(sessionIDHeader, c.sid)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Backend-Auth", "caller")
	req.Header.Set("Mcp-Param-Injected", "forged")
	req.Header.Set("Mcp-Name", "forged")
	for _, f := range mutate {
		f(req)
	}
	res, err := c.srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func (c *legacyListenClient) status(t *testing.T, method, body string, mutate ...func(*http.Request)) int {
	t.Helper()
	resp := c.do(t, method, body, mutate...)
	defer resp.Body.Close()
	return resp.StatusCode
}

func (c *legacyListenClient) get(t *testing.T) (io.ReadCloser, *sessionEvents) {
	t.Helper()
	r := c.do(t, http.MethodGet, "")
	require.Equal(t, http.StatusOK, r.StatusCode)
	require.Equal(t, c.sid, r.Header.Get(sessionIDHeader))
	require.Equal(t, "text/event-stream", r.Header.Get("Content-Type"))
	events := newSessionEvents(r.Body)
	comment, err := events.next(128)
	require.NoError(t, err)
	require.Empty(t, comment)
	return r.Body, events
}

func (c *legacyListenClient) post(t *testing.T, body string) string {
	t.Helper()
	w := testTranslationRequest(t, c.h, http.MethodPost, c.sid, body)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	return w.Body.String()
}

func checkLegacyEvent(t *testing.T, events *sessionEvents, want string) {
	t.Helper()
	data, err := events.next(maxStreamEventBytes)
	require.NoError(t, err)
	require.JSONEq(t, want, string(data))
}

func checkStreamCount(t *testing.T, cfg *ProxyConfig, count int) {
	t.Helper()
	require.Eventually(t, func() bool {
		cfg.sessions.mu.Lock()
		defer cfg.sessions.mu.Unlock()
		return len(cfg.sessions.subscriptions) == count
	}, 2*time.Second, time.Millisecond)
}

func modernListenSDKServer(t *testing.T) (*mcp.Server, http.Handler) {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: "modern", Version: "1"}, &mcp.ServerOptions{
		SubscribeHandler: func(_ context.Context, req *mcp.SubscribeRequest) error {
			if req.Params.URI != "ui://page" {
				return fmt.Errorf("unexpected URI %q", req.Params.URI)
			}
			return nil
		},
		UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
	})
	s.AddResource(&mcp.Resource{Name: "page", URI: "ui://page"}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) { return nil, nil })
	return s, mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true})
}

func TestLegacyListenSDK(t *testing.T) {
	route := modernSubscriptionRoute()
	runLegacyListenSDK(t, &route, protocolVersion20251125)
}

func runLegacyListenSDK(t *testing.T, route *filterapi.MCPRoute, version string) {
	t.Helper()
	s, handler := modernListenSDKServer(t)
	cfg, h := legacyListenGateway(t, handler, route)
	c := newLegacyListenClient(t, h, version)
	res, events := c.get(t)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`, c.post(t, legacySubscribe))
	require.NoError(t, s.ResourceUpdated(t.Context(), &mcp.ResourceUpdatedNotificationParams{URI: "ui://page"}))
	checkLegacyEvent(t, events, `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"ui://b/page"}}`)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":4,"result":{}}`, c.post(t, legacyUnsubscribe))
	checkStreamCount(t, cfg, 1)
	s.RemoveResources("ui://page")
	checkLegacyEvent(t, events, `{"jsonrpc":"2.0","method":"notifications/resources/list_changed","params":{}}`)
	require.NoError(t, res.Close())
	checkStreamCount(t, cfg, 0)
}

type modernListenWire struct {
	ID     string             `json:"id"`
	Method string             `json:"method"`
	Params modernListenParams `json:"params"`
}

func modernListenBackend(t *testing.T, serve func(w http.ResponseWriter, r *http.Request, b string, wire modernListenWire)) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire modernListenWire
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&wire)) {
			return
		}
		if wire.Method == "server/discover" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":%s}`, wire.ID, `{"supportedVersions":["2026-07-28"],"capabilities":{"tools":{"listChanged":true},"prompts":{"listChanged":true},"resources":{"subscribe":true,"listChanged":true}}}`)
			return
		}
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "subscriptions/listen", wire.Method)
		assert.Equal(t, wire.Method, r.Header.Get(mcpMethodHeader))
		assert.Equal(t, protocolVersion20260728, r.Header.Get(mcpProtocolVersionHeader))
		assert.Equal(t, "route@listen-revision-a", r.Header.Get(internalapi.MCPRouteHeader))
		assert.Equal(t, "caller", r.Header.Get("X-Backend-Auth"))
		assert.JSONEq(t, `"2026-07-28"`, string(wire.Params.Meta[metaProtocolVersion]))
		assert.JSONEq(t, `{}`, string(wire.Params.Meta[metaClientCapabilities]))
		assert.NotEmpty(t, wire.Params.Meta[metaClientInfo])
		for _, h := range []string{sessionIDHeader, lastEventIDHeader, mcpNameHeader, "Mcp-Param-Injected"} {
			assert.Empty(t, r.Header.Values(h))
		}
		if !assert.NotEmpty(t, wire.ID) || !assert.NotNil(t, wire.Params.Notifications) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		serve(w, r, r.Header.Get(internalapi.MCPBackendHeader), wire)
	})
}

func (wire modernListenWire) send(w http.ResponseWriter, method, fields string) {
	fmt.Fprintf(w, "id: private\r\nevent: message\r\ndata: "+`{"jsonrpc":"2.0","method":"notifications/%s","params":{"_meta":{"io.modelcontextprotocol/subscriptionId":%q,"private":"secret"}%s}}`+"\r\n\r\n", method, wire.ID, fields)
	w.(http.Flusher).Flush()
}

func (wire modernListenWire) ack(w http.ResponseWriter, filter string) {
	wire.send(w, "subscriptions/acknowledged", `,"notifications":`+filter)
}

func (wire modernListenWire) complete(w http.ResponseWriter) {
	fmt.Fprintf(w, "data: "+`{"jsonrpc":"2.0","id":%q,"result":{"resultType":"complete","_meta":{"io.modelcontextprotocol/subscriptionId":%q}}}`+"\n\n", wire.ID, wire.ID)
	w.(http.Flusher).Flush()
}

func twoModernBackends() *filterapi.MCPRoute {
	route := modernSubscriptionRoute()
	route.Backends = append(route.Backends, filterapi.MCPBackend{Name: "c"})
	route.DiscoveryProtocols["c"] = protocolVersion20260728
	return &route
}

func TestLegacyListenFanout(t *testing.T) {
	var posts atomic.Int32
	release := make(chan struct{})
	backend := modernListenBackend(t, func(w http.ResponseWriter, r *http.Request, name string, wire modernListenWire) {
		posts.Add(1)
		if uris := wire.Params.Notifications.ResourceSubscriptions; len(uris) > 0 {
			assert.Equal(t, "b", name)
			assert.Equal(t, []string{"ui://page"}, uris)
			wire.ack(w, `{"resourceSubscriptions":["ui://page"]}`)
			wire.send(w, "resources/updated", `,"uri":"ui://other"`)
			wire.send(w, "resources/updated", `,"uri":"ui://page","internal":true`)
			<-r.Context().Done()
			return
		}
		assert.True(t, wire.Params.Notifications.ToolsListChanged)
		assert.True(t, wire.Params.Notifications.PromptsListChanged)
		if name == "c" {
			wire.ack(w, `{"toolsListChanged":true}`)
			wire.send(w, "prompts/list_changed", "")
			wire.send(w, "tools/list_changed", `,"opaque":true`)
			wire.complete(w)
			return
		}
		wire.ack(w, `{"resourcesListChanged":true}`)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		wire.send(w, "resources/list_changed", "")
		<-r.Context().Done()
	})
	cfg, h := legacyListenGateway(t, backend, twoModernBackends())
	c := newLegacyListenClient(t, h, protocolVersion20250618)
	_, events := c.get(t)
	checkLegacyEvent(t, events, `{"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{}}`)
	checkStreamCount(t, cfg, 1)
	require.Equal(t, http.StatusConflict, c.status(t, http.MethodGet, ""))
	require.Contains(t, c.post(t, legacySubscribe), `"result":{}`)
	require.Contains(t, c.post(t, legacySubscribe), `"result":{}`)
	checkLegacyEvent(t, events, `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"ui://b/page"}}`)
	require.Contains(t, c.post(t, legacyUnsubscribe), `"result":{}`)
	checkStreamCount(t, cfg, 1)
	close(release)
	checkLegacyEvent(t, events, `{"jsonrpc":"2.0","method":"notifications/resources/list_changed","params":{}}`)
	require.Equal(t, http.StatusOK, c.status(t, http.MethodDelete, ""))
	_, err := events.next(1024)
	require.ErrorIs(t, err, io.EOF)
	checkStreamCount(t, cfg, 0)
	require.Equal(t, int32(3), posts.Load())
}

func TestLegacyListenAccess(t *testing.T) {
	route := modernSubscriptionRoute()
	runLegacyListenAccess(t, &route)
}

func runLegacyListenAccess(t *testing.T, route *filterapi.MCPRoute) {
	t.Helper()
	expr := `request.mcp.method == "tools/list" || (request.mcp.method == "resources/subscribe" && request.mcp.params.uri == "b+file:///hidden") || (request.method == "GET" && "x-block" in request.headers)`
	route.Authorization.Rules = []filterapi.MCPRouteAuthorizationRule{{Action: filterapi.AuthorizationActionDeny, CEL: &expr}}
	selector := `"x-deny" in request.headers`
	route.BackendSelector = &filterapi.MCPRouteAuthorization{VerifiedJWT: true, DefaultAction: filterapi.AuthorizationActionAllow, Rules: []filterapi.MCPRouteAuthorizationRule{{Action: filterapi.AuthorizationActionDeny, CEL: &selector}}}
	var posts atomic.Int32
	backend := modernListenBackend(t, func(w http.ResponseWriter, r *http.Request, _ string, wire modernListenWire) {
		posts.Add(1)
		assert.False(t, wire.Params.Notifications.ToolsListChanged)
		wire.ack(w, `{}`)
		<-r.Context().Done()
	})
	cfg, h := legacyListenGateway(t, backend, route)
	c := newLegacyListenClient(t, h, protocolVersion20251125)
	require.Contains(t, c.post(t, legacySubscribe), "no matching notification stream")
	require.Equal(t, http.StatusNotAcceptable, c.status(t, http.MethodGet, "", func(r *http.Request) { r.Header.Set("Accept", "text/event-stream;q=0") }))
	for _, key := range []string{"X-Deny", "X-Block", internalapi.MCPJWTClaimsHeader} {
		require.Equal(t, http.StatusForbidden, c.status(t, http.MethodGet, "", func(r *http.Request) { r.Header.Set(key, "{}") }))
	}
	require.Zero(t, posts.Load())
	_, events := c.get(t)
	require.Equal(t, http.StatusForbidden, c.status(t, http.MethodPost, strings.Replace(legacySubscribe, "ui://b/page", "b+file:///hidden", 1)))
	require.Equal(t, http.StatusForbidden, c.status(t, http.MethodPost, legacySubscribe, func(r *http.Request) { r.Header.Set("X-Deny", "1") }))
	require.Equal(t, http.StatusBadRequest, c.status(t, http.MethodPost, strings.Replace(legacySubscribe, "ui://b/page", "b+ui://page", 1)))
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Header.Set("X-Backend-Auth", "another") },
		func(r *http.Request) {
			r.Header.Set(internalapi.MCPJWTClaimsHeader, strings.Replace(callbackClaims, "org", "other", 1))
		},
	} {
		resp := c.do(t, http.MethodPost, legacySubscribe, mutate)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		require.Contains(t, string(body), "no matching notification stream")
		require.Equal(t, http.StatusOK, c.status(t, http.MethodDelete, "", mutate))
	}
	require.Equal(t, int32(1), posts.Load())
	checkStreamCount(t, cfg, 1)
	require.NoError(t, cfg.ShutdownSessions(t.Context()))
	_, err := events.next(1024)
	require.ErrorIs(t, err, io.EOF)
}

func TestLegacyListenInvalidHandshake(t *testing.T) {
	var redirects atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirects.Add(1) }))
	defer target.Close()
	for _, mode := range []string{"redirect", "session", "json", "wrong-id", "before-ack", "extra-uri", "truncated", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			backend := modernListenBackend(t, func(w http.ResponseWriter, _ *http.Request, _ string, wire modernListenWire) {
				switch mode {
				case "redirect":
					w.Header().Set("Location", target.URL)
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				case "session":
					w.Header().Set(sessionIDHeader, "bad")
				case "json":
					w.Header().Set("Content-Type", "application/json")
				case "wrong-id":
					wire.ID = "bad"
				case "before-ack":
					wire.send(w, "tools/list_changed", "")
				case "extra-uri":
					wire.ack(w, `{"resourceSubscriptions":["file:///private"]}`)
					return
				case "truncated":
					_, _ = io.WriteString(w, "data: {}")
					return
				case "oversize":
					_, _ = io.WriteString(w, ":"+strings.Repeat("x", maxStreamEventBytes)+"\n\n")
				}
				wire.ack(w, `{"toolsListChanged":true}`)
			})
			route := modernSubscriptionRoute()
			cfg, h := legacyListenGateway(t, backend, &route)
			c := newLegacyListenClient(t, h, protocolVersion20251125)
			require.Equal(t, http.StatusBadGateway, c.status(t, http.MethodGet, ""))
			checkStreamCount(t, cfg, 0)
		})
	}
	require.Zero(t, redirects.Load())
}

func TestLegacyListenPendingResource(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	var calls atomic.Int32
	backend := modernListenBackend(t, func(w http.ResponseWriter, r *http.Request, _ string, wire modernListenWire) {
		if len(wire.Params.Notifications.ResourceSubscriptions) == 0 {
			wire.ack(w, `{"toolsListChanged":true}`)
			<-r.Context().Done()
			return
		}
		if calls.Add(1) == 1 {
			wire.ack(w, `{}`)
			return
		}
		close(started)
		<-r.Context().Done()
		close(stopped)
	})
	route := modernSubscriptionRoute()
	cfg, h := legacyListenGateway(t, backend, &route)
	c := newLegacyListenClient(t, h, protocolVersion20251125)
	_, events := c.get(t)
	require.Contains(t, c.post(t, legacySubscribe), `"error"`)
	checkStreamCount(t, cfg, 1)
	result := make(chan string, 1)
	go func() {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(legacySubscribe))
		req.Header.Set(sessionIDHeader, c.sid)
		req.Header.Set("X-Backend-Auth", "caller")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		result <- rr.Body.String()
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("subscribe never started")
	}
	require.Contains(t, c.post(t, legacySubscribe), `"error"`)
	require.Contains(t, c.post(t, legacyUnsubscribe), `"result":{}`)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("pending upstream request leaked")
	}
	select {
	case body := <-result:
		require.Contains(t, body, `"error"`)
	case <-time.After(2 * time.Second):
		t.Fatal("pending POST did not return")
	}
	checkStreamCount(t, cfg, 1)
	cfg.sessions.withdraw(nil, "route")
	_, err := events.next(1024)
	require.ErrorIs(t, err, io.EOF)
	checkStreamCount(t, cfg, 0)
}

func TestLegacyListenInvalidEvent(t *testing.T) {
	for _, mode := range []string{"id", "ack", "terminal", "error", "request", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			backend := modernListenBackend(t, func(w http.ResponseWriter, _ *http.Request, _ string, wire modernListenWire) {
				wire.ack(w, `{"toolsListChanged":true}`)
				switch mode {
				case "id":
					wire.ID = "foreign"
					wire.send(w, "tools/list_changed", "")
				case "ack":
					wire.ack(w, `{"resourcesListChanged":true}`)
				case "terminal":
					wire.ID = "foreign"
					wire.complete(w)
				case "error":
					fmt.Fprintf(w, "data: "+`{"jsonrpc":"2.0","id":%q,"error":{"code":-32603,"message":"secret"}}`+"\n\n", wire.ID)
				case "request":
					fmt.Fprintf(w, "data: "+`{"jsonrpc":"2.0","id":1,"method":"notifications/tools/list_changed","params":{"_meta":{"io.modelcontextprotocol/subscriptionId":%q}}}`+"\n\n", wire.ID)
				case "incomplete":
					return
				}
				wire.send(w, "tools/list_changed", "")
			})
			route := modernSubscriptionRoute()
			cfg, h := legacyListenGateway(t, backend, &route)
			c := newLegacyListenClient(t, h, protocolVersion20251125)
			_, events := c.get(t)
			_, err := events.next(1024)
			require.ErrorIs(t, err, io.EOF)
			checkStreamCount(t, cfg, 0)
		})
	}
}

func TestLegacyListenUnexpectedURIEnd(t *testing.T) {
	ended := make(chan struct{})
	backend := modernListenBackend(t, func(w http.ResponseWriter, r *http.Request, _ string, wire modernListenWire) {
		if len(wire.Params.Notifications.ResourceSubscriptions) == 0 {
			wire.ack(w, `{"toolsListChanged":true}`)
			<-r.Context().Done()
			return
		}
		wire.ack(w, `{"resourceSubscriptions":["ui://page"]}`)
		select {
		case <-ended:
		case <-r.Context().Done():
			return
		}
		wire.complete(w)
	})
	route := modernSubscriptionRoute()
	cfg, h := legacyListenGateway(t, backend, &route)
	c := newLegacyListenClient(t, h, protocolVersion20251125)
	_, events := c.get(t)
	require.Contains(t, c.post(t, legacySubscribe), `"result":{}`)
	close(ended)
	checkStreamCount(t, cfg, 0)
	_, err := events.next(1024)
	require.ErrorIs(t, err, io.EOF)
}

func TestLegacyListenPendingCancel(t *testing.T) {
	started := make(chan struct{})
	backend := modernListenBackend(t, func(w http.ResponseWriter, r *http.Request, _ string, wire modernListenWire) {
		if len(wire.Params.Notifications.ResourceSubscriptions) == 0 {
			wire.ack(w, `{"toolsListChanged":true}`)
		} else {
			close(started)
		}
		<-r.Context().Done()
	})
	route := modernSubscriptionRoute()
	cfg, h := legacyListenGateway(t, backend, &route)
	c := newLegacyListenClient(t, h, protocolVersion20251125)
	_, _ = c.get(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(legacySubscribe))
	req.Header.Set(sessionIDHeader, c.sid)
	req.Header.Set("X-Backend-Auth", "caller")
	req.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(httptest.NewRecorder(), req) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("did not start")
	}
	const notification = `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9007199254740993}}`
	// Neither a string ID, a rounded neighbour nor other credentials can
	// cancel the pending request.
	for _, requestID := range []string{`"9007199254740993"`, "9007199254740992"} {
		require.Equal(t, http.StatusAccepted, c.status(t, http.MethodPost, strings.Replace(notification, "9007199254740993", requestID, 1)))
	}
	require.Equal(t, http.StatusAccepted, c.status(t, http.MethodPost, notification, func(r *http.Request) { r.Header.Set("X-Backend-Auth", "other") }))
	cfg.sessions.mu.Lock()
	for _, pending := range cfg.sessions.legacyCalls {
		assert.NotNil(t, pending)
	}
	assert.Len(t, cfg.sessions.legacyCalls, 1)
	cfg.sessions.mu.Unlock()
	require.Equal(t, http.StatusAccepted, c.status(t, http.MethodPost, notification))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("pending subscription still active after cancel")
	}
	checkStreamCount(t, cfg, 1)
}

func TestLegacyListenBadParamsMetric(t *testing.T) {
	route := modernSubscriptionRoute()
	_, backend := modernListenSDKServer(t)
	srv := httptest.NewServer(backend)
	defer srv.Close()
	rec := &translatedTestMetrics{}
	cfg, mux, err := NewMCPProxy(slog.Default(), rec, noopTracer, NewPBKDF2AesGcmSessionCrypto("shared", 100), nil)
	require.NoError(t, err)
	defer cfg.BeginSessionShutdown()
	require.NoError(t, cfg.LoadConfig(t.Context(), &filterapi.Config{MCPConfig: &filterapi.MCPConfig{BackendListenerAddr: srv.URL, Routes: []filterapi.MCPRoute{route}}}))
	c := newLegacyListenClient(t, mux, protocolVersion20251125)
	assert.Equal(t, http.StatusBadRequest, testTranslationRequest(t, mux, http.MethodPost, c.sid, `{"jsonrpc":"2.0","id":22,"method":"resources/subscribe"}`).Code)
	require.Equal(t, int32(1), rec.rejected.Load())
}

func TestLegacyListenChainedCompletion(t *testing.T) {
	g := legacyListenGroup{ctx: t.Context(), id: []byte(`"bound"`)}
	w := httptest.NewRecorder()
	require.NoError(t, g.write(w, &mcp.NotificationSubscriptions{}, nil, 0))
	b := modernListener{id: "bound", stream: &translatedSubscription{ctx: t.Context(), deadline: time.Now().Add(time.Minute)}, events: newSessionEvents(w.Body)}
	_, err := b.next()
	require.NoError(t, err)
	_, err = b.next()
	require.ErrorIs(t, err, io.EOF)
}

func TestLegacyListenResourceOnly(t *testing.T) {
	runLegacyListenResourceOnly(t, modernSubscriptionRoute)
}

func runLegacyListenResourceOnly(t *testing.T, makeRoute func() filterapi.MCPRoute) {
	t.Helper()
	for _, n := range []int{1, 2, maxPrincipalStreams - 1, maxPrincipalStreams} {
		route := makeRoute()
		if n == 1 {
			expr := `request.mcp.method=="subscriptions/listen" && (!("resourceSubscriptions" in request.mcp.params.notifications) || request.mcp.params.notifications.resourceSubscriptions[0] != "ui://b/page")`
			route.Authorization.Rules = []filterapi.MCPRouteAuthorizationRule{{Action: filterapi.AuthorizationActionDeny, CEL: &expr}}
		} else {
			for i := 1; i < n; i++ {
				name := fmt.Sprintf("peer%d", i)
				route.Backends = append(route.Backends, filterapi.MCPBackend{Name: name})
				route.DiscoveryProtocols[name] = route.DiscoveryProtocols["b"]
			}
		}
		t.Run(route.Backends[n-1].Name, func(t *testing.T) {
			var lists atomic.Int32
			backend := modernListenBackend(t, func(w http.ResponseWriter, r *http.Request, _ string, wire modernListenWire) {
				if len(wire.Params.Notifications.ResourceSubscriptions) == 0 {
					lists.Add(1)
					if n == 2 {
						wire.ack(w, `{}`)
					} else {
						wire.ack(w, `{"toolsListChanged":true}`)
					}
				} else {
					wire.ack(w, `{"resourceSubscriptions":["ui://page"]}`)
				}
				<-r.Context().Done()
			})
			_, h := legacyListenGateway(t, backend, &route)
			init := testTranslationRequest(t, h, http.MethodPost, "", legacyInit)
			require.Equal(t, http.StatusOK, init.Code)
			require.Contains(t, init.Body.String(), `"subscribe":true`)
			require.Equal(t, n < maxPrincipalStreams, strings.Contains(init.Body.String(), `"listChanged":true`))
			c := newLegacyListenClient(t, h, protocolVersion20251125)
			_, _ = c.get(t)
			if n > 1 && n < maxPrincipalStreams {
				require.EqualValues(t, n, lists.Load())
			} else {
				require.Zero(t, lists.Load())
			}
			if n == 1 {
				require.Equal(t, http.StatusForbidden, c.status(t, http.MethodPost, strings.Replace(legacySubscribe, "ui://b/page", "ui://b/private", 1)))
			}
			require.Contains(t, c.post(t, legacySubscribe), `"result":{}`)
		})
	}
}

func TestLegacyListenConfiguration(t *testing.T) {
	_, server := modernListenSDKServer(t)
	srv := httptest.NewServer(server)
	defer srv.Close()
	cfg, h := modernCallbackGateway(t, srv.URL)
	r := modernSubscriptionRoute()
	load := func() error {
		return cfg.LoadConfig(t.Context(), &filterapi.Config{MCPConfig: &filterapi.MCPConfig{BackendListenerAddr: srv.URL, Routes: []filterapi.MCPRoute{r}}})
	}
	init := func(claims string) bool {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(legacyInit))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(internalapi.MCPJWTClaimsHeader, claims)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var res struct {
			Result mcp.InitializeResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
		return res.Result.Capabilities.Resources.Subscribe
	}
	require.False(t, init(callbackClaims))
	client := newLegacyListenClient(t, h, protocolVersion20251125)
	require.Equal(t, http.StatusMethodNotAllowed, client.status(t, http.MethodGet, ""))
	require.Contains(t, client.post(t, legacySubscribe), "-32601")
	require.NoError(t, load())
	require.True(t, cfg.routes["route"].modernListen)
	require.False(t, cfg.routes["route"].modernCallbacks)
	require.True(t, init(callbackClaims))
	require.False(t, init(`{"iss":"issuer","sub":"test","exp":2100000000}`))
	r.TranslationCallbacks = true
	r.CallbackRoute = "route@callback"
	require.NoError(t, load())
	require.True(t, cfg.routes["route"].modernCallbacks)
	require.True(t, cfg.routes["route"].modernListen)
	r.SubscriptionRoute = r.CallbackRoute
	require.ErrorContains(t, load(), "revision-specific")
	require.False(t, cfg.routes["route"].modernListen)
	r.SubscriptionRoute = "route@listen-b"
	r.Authorization.VerifiedJWT = false
	require.ErrorContains(t, load(), "verified JWT")
}
