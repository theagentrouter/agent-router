// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func discoveryConfig(url, mode string) *filterapi.Config {
	var protocols map[string]string
	if mode != "" {
		protocols = map[string]string{"backend1": mode}
	}
	return &filterapi.Config{MCPConfig: &filterapi.MCPConfig{BackendListenerAddr: url, Routes: []filterapi.MCPRoute{{
		Name: "test-route", ForwardHeaders: []string{"Authorization"}, DiscoveryProtocols: protocols,
		Backends: []filterapi.MCPBackend{{Name: "backend1", ForwardHeaders: []filterapi.MCPHeaderForward{{Name: "X-From", BackendHeader: "X-To"}}}},
	}}}}
}

func discoveryProxy(t *testing.T, config *filterapi.Config) *ProxyConfig {
	t.Helper()
	p, _, err := NewMCPProxy(slog.Default(), stubMetrics{}, noopTracer, nil, nil)
	require.NoError(t, err)
	require.NoError(t, p.LoadConfig(t.Context(), config))
	return p
}

func discoveryClient(p *ProxyConfig) *mcpRequestContext {
	return &mcpRequestContext{ProxyConfig: p.forRequest(), requestHeaders: make(http.Header), metrics: stubMetrics{}, originalPath: "/a"}
}

func discoverOne(ctx context.Context, m *mcpRequestContext) (*mcp.DiscoverResult, error) {
	return m.discoverBackend(ctx, "test-route", m.routes["test-route"].backends["backend1"])
}

func discoveryResult(ttl int, scope string) *mcp.DiscoverResult {
	return &mcp.DiscoverResult{
		SupportedVersions: []string{protocolVersion20260728},
		Capabilities:      &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		Cacheable:         mcp.Cacheable{TTLMs: ttl, CacheScope: scope},
	}
}

func TestBackendDiscoveryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, mode, scope string
		ttl, want         int
	}{
		{"unset stays live", "", "public", 30000, 2},
		{"automatic", discoveryAuto, "public", 30000, 1},
		{"pinned modern", protocolVersion20260728, "public", 30000, 1},
		{"pinned legacy", protocolVersion20251125, "public", 30000, 0},
		{"pinned June", protocolVersion20250618, "public", 30000, 0},
		{"private", discoveryAuto, "private", 30000, 2},
		{"unknown scope", discoveryAuto, "other", 30000, 2},
		{"missing scope", discoveryAuto, "", 30000, 2},
		{"stale", discoveryAuto, "public", 0, 2},
		{"negative", discoveryAuto, "public", -1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counts := &perBackendCallCount{}
			server := httptest.NewServer(modernBackendHandler(t, counts, nil, func(_, method string) any {
				assert.Equal(t, "server/discover", method)
				return discoveryResult(tc.ttl, tc.scope)
			}))
			defer server.Close()
			p := discoveryProxy(t, discoveryConfig(server.URL, tc.mode))
			for range 2 {
				rec := httptest.NewRecorder()
				_, err := discoveryClient(p).handleServerDiscover(t.Context(), rec, modernReq(t, "server/discover", nil), "test-route", nil)
				if tc.want == 0 {
					require.ErrorIs(t, err, errBackendNotModern)
					require.Contains(t, rec.Body.String(), "-32022")
				} else {
					require.NoError(t, err)
					require.Equal(t, http.StatusOK, rec.Code)
				}
			}
			require.Equal(t, tc.want, counts.get("backend1"))
		})
	}
}

func TestBackendDiscoveryIsolation(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(modernBackendHandler(t, nil, nil, func(_, _ string) any {
		r := discoveryResult(30000, "public")
		r.Instructions = fmt.Sprint(calls.Add(1))
		return r
	}))
	defer server.Close()
	cfg := discoveryConfig(server.URL, discoveryAuto)
	p := discoveryProxy(t, cfg)
	p.logRequestHeaderAttributes = map[string]string{"X-Log": "test"}
	get := func(token, extra, path, logHeader string) *mcp.DiscoverResult {
		m := discoveryClient(p)
		m.requestHeaders.Set("Authorization", token)
		m.requestHeaders.Set("X-From", extra)
		m.requestHeaders.Set("X-Log", logHeader)
		m.originalPath = path
		r, err := discoverOne(t.Context(), m)
		require.NoError(t, err)
		return r
	}
	a := get("Bearer secret", "blue", "/a", "h")
	a.Capabilities.Tools = nil
	a.SupportedVersions[0] = "modified"
	b := get("Bearer secret", "blue", "/a", "h")
	require.NotNil(t, b.Capabilities.Tools)
	require.Equal(t, "1", b.Instructions)
	require.Equal(t, protocolVersion20260728, b.SupportedVersions[0])
	require.Equal(t, "2", get("Bearer other", "blue", "/a", "h").Instructions)
	require.Equal(t, "3", get("Bearer secret", "red", "/a", "h").Instructions)
	require.Equal(t, "4", get("Bearer secret", "blue", "/b", "h").Instructions)
	require.Equal(t, "5", get("Bearer secret", "blue", "/a", "other").Instructions)
	require.NotContains(t, fmt.Sprint(p.discovery.entries), "secret")
	require.Error(t, p.LoadConfig(t.Context(), discoveryConfig(server.URL, "invalid")))
	require.Equal(t, "1", get("Bearer secret", "blue", "/a", "h").Instructions)
	require.NoError(t, p.LoadConfig(t.Context(), cfg))
	require.Equal(t, "6", get("Bearer secret", "blue", "/a", "h").Instructions)
	require.NoError(t, p.LoadConfig(t.Context(), &filterapi.Config{}))
	require.Nil(t, p.forRequest().mcpProxyConfig)
}

func TestBackendDiscoverySelector(t *testing.T) {
	counts := &perBackendCallCount{}
	server := httptest.NewServer(modernBackendHandler(t, counts, nil, func(_, _ string) any { return discoveryResult(10000, "public") }))
	defer server.Close()
	cfg := discoveryConfig(server.URL, discoveryAuto)
	cfg.MCPConfig.Routes[0].Backends = append(cfg.MCPConfig.Routes[0].Backends, filterapi.MCPBackend{Name: "excluded"})
	cfg.MCPConfig.Routes[0].DiscoveryProtocols["excluded"] = discoveryAuto
	p := discoveryProxy(t, cfg)
	p.routes["test-route"].backendSelector = jwtBackendSelectorAllowing(t)
	for _, want := range []string{"backend1", "backend1", "excluded"} {
		m := discoveryClient(p)
		m.requestHeaders.Set(jwtClaimsHeaderKey, verifiedJWTClaims(map[string]any{"mcp_backends": []string{want}}))
		_, err := m.handleServerDiscover(t.Context(), httptest.NewRecorder(), modernReq(t, "server/discover", nil), "test-route", nil)
		require.NoError(t, err)
		if want == "backend1" {
			require.Zero(t, counts.get("excluded"))
		}
	}
	require.Equal(t, 1, counts.get("backend1"))
	require.Equal(t, 1, counts.get("excluded"))
}

func TestBackendDiscoveryErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		legacy bool
	}{
		{"missing session", 400, "not initialized", true},
		{"legacy rejection", 400, `{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"Server not initialized"}}`, true},
		{"missing error ID", 400, `{"jsonrpc":"2.0","error":{"code":-32601,"message":"unknown"}}`, false},
		{"wrong error ID", 400, `{"jsonrpc":"2.0","id":123,"error":{"code":-32601,"message":"unknown"}}`, false},
		{"matching error ID", 400, `{"jsonrpc":"2.0","id":ID,"error":{"code":-32601,"message":"unknown"}}`, true},
		{"internal error", 200, `{"jsonrpc":"2.0","id":ID,"error":{"code":-32603,"message":"failed"}}`, false},
		{"application error", 400, `{"error":{"code":-32603}}`, false},
		{"partial", 200, `{"jsonrpc":"2.0","id":ID,"result":{"resultType":"input_required","capabilities":{},"supportedVersions":["2026-07-28"]}}`, false},
		{"ambiguous", 200, `{"jsonrpc":"2.0","id":ID,"result":{"capabilities":{},"supportedVersions":["2026-07-28"]},"error":{"code":-32601,"message":"unknown"}}`, false},
		{"unknown endpoint", 404, "missing", true},
		{"method", 405, "method not allowed", true},
		{"auth", 401, "denied", false},
		{"forbidden", 403, `{"error":{"code":-32601}}`, false},
		{"timeout", 408, "timeout", false},
		{"throttled", 429, "throttled", false},
		{"transient", 503, "unavailable", false},
		{"version", 400, `{"error":{"code":-32022}}`, false},
		{"modern headers", 400, `{"error":{"code":-32020}}`, false},
		{"missing capability", 400, `{"error":{"code":-32021}}`, false},
		{"redirect", 307, "", false},
		{"invalid", 200, "bad JSON", false},
		{"wrong ID", 200, `{"jsonrpc":"2.0","id":"bad","result":{}}`, false},
		{"missing capabilities", 200, `{"jsonrpc":"2.0","id":ID,"result":{"supportedVersions":["2026-07-28"]}}`, false},
		{"legacy only", 200, `{"jsonrpc":"2.0","id":ID,"result":{"resultType":"complete","capabilities":{},"supportedVersions":["2025-11-25"]}}`, false},
		{"wrong version", 200, `{"jsonrpc":"2.0","id":ID,"result":{"capabilities":{},"supportedVersions":["2025-11-25"]}}`, false},
		{"unknown method", 200, `{"jsonrpc":"2.0","id":ID,"error":{"code":-32601,"message":"unknown"}}`, true},
		{"modern error", 200, `{"jsonrpc":"2.0","id":ID,"error":{"code":-32022,"message":"unknown"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				assert.Equal(t, "server/discover", r.Header.Get(mcpMethodHeader))
				assert.Empty(t, r.Header.Get(sessionIDHeader))
				w.Header().Set("Location", "/never")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, strings.ReplaceAll(tc.body, "ID", fmt.Sprintf("%q", r.Header.Get(internalapi.MCPMetadataHeaderRequestID))))
			}))
			defer server.Close()
			for _, mode := range []string{discoveryAuto, protocolVersion20260728} {
				p := discoveryProxy(t, discoveryConfig(server.URL, mode))
				for range 2 {
					_, err := discoverOne(t.Context(), discoveryClient(p))
					require.Error(t, err)
					switch tc.name {
					case "modern error", "version", "wrong version", "legacy only", "modern headers", "missing capability":
						require.ErrorIs(t, err, errDiscoveryModern)
					}
					require.Equal(t, tc.legacy && mode == discoveryAuto, errors.Is(err, errBackendNotModern))
				}
			}
			require.EqualValues(t, 4, count.Load())
		})
	}
}

func TestBackendDiscoveryCoalescing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newDiscoveryCache()
		k := discoveryKey{route: "r", backend: "b"}
		pending := make(chan struct{})
		var calls atomic.Int32
		load := func() (*mcp.DiscoverResult, bool, error) {
			calls.Add(1)
			<-pending
			return discoveryResult(10000, "public"), true, nil
		}
		done := make(chan error, 32)
		for range cap(done) {
			go func() {
				_, err := c.lookup(t.Context(), k, load)
				done <- err
			}()
		}
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load())
		waiting, cancel := context.WithCancel(t.Context())
		cancelled := make(chan error, 1)
		go func() { _, err := c.lookup(waiting, k, load); cancelled <- err }()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-cancelled, context.Canceled)
		close(pending)
		for range cap(done) {
			require.NoError(t, <-done)
		}
		require.EqualValues(t, 1, calls.Load())
		time.Sleep(3 * time.Second)
		hit, err := c.lookup(t.Context(), k, load)
		require.NoError(t, err)
		require.Equal(t, 7000, hit.TTLMs)
		time.Sleep(7 * time.Second)
		_, err = c.lookup(t.Context(), k, load)
		require.NoError(t, err)
		require.EqualValues(t, 2, calls.Load())
	})
}

func TestBackendDiscoveryInvalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newDiscoveryCache()
		k := discoveryKey{route: "r", backend: "b"}
		old := make(chan struct{})
		go func() {
			_, _ = c.lookup(t.Context(), k, func() (*mcp.DiscoverResult, bool, error) {
				<-old
				return discoveryResult(5000, "public"), true, nil
			})
		}()
		synctest.Wait()
		c.invalidate("r", "b")
		calls := 0
		load := func() (*mcp.DiscoverResult, bool, error) {
			calls++
			return discoveryResult(90000, "public"), true, nil
		}
		_, err := c.lookup(t.Context(), k, load)
		require.NoError(t, err)
		close(old)
		synctest.Wait()
		hit, err := c.lookup(t.Context(), k, load)
		require.NoError(t, err)
		require.Equal(t, 60000, hit.TTLMs)
		require.Equal(t, 1, calls)
		for i := range maxDiscoveryEntries {
			_, err = c.lookup(t.Context(), discoveryKey{route: fmt.Sprint(i)}, load)
			require.NoError(t, err)
		}
		require.Len(t, c.entries, maxDiscoveryEntries)
	})
}

func TestBackendDiscoveryNoReplay(t *testing.T) {
	var discover, business atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(mcpMethodHeader) != "server/discover" {
			business.Add(1)
			http.Error(w, "failed", http.StatusBadGateway)
			return
		}
		discover.Add(1)
		var req struct {
			ID string `json:"id"`
		}
		b, _ := io.ReadAll(r.Body)
		if json.Unmarshal(b, &req) != nil {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		fmt.Fprintf(w, `data: {"jsonrpc":"2.0","id":%q,"result":{"capabilities":{},"supportedVersions":["2026-07-28"],"ttlMs":30000,"cacheScope":"public"}}`+"\n\n", req.ID)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	p := discoveryProxy(t, discoveryConfig(server.URL, discoveryAuto))
	for range 2 {
		_, err := discoverOne(t.Context(), discoveryClient(p))
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, discover.Load())
	m := discoveryClient(p)
	_, err := m.sendModernRequest(t.Context(), modernReq(t, "tools/call", []byte(`{"name":"echo"}`)), "test-route", m.routes["test-route"].backends["backend1"])
	require.Error(t, err)
	require.EqualValues(t, 1, business.Load())
	require.EqualValues(t, 1, discover.Load())
	_, err = discoverOne(t.Context(), discoveryClient(p))
	require.NoError(t, err)
	require.EqualValues(t, 2, discover.Load())
}

func TestBackendDiscoveryPrivateWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newDiscoveryCache()
		k := discoveryKey{route: "r", backend: "b"}
		leader, others := make(chan struct{}), make(chan struct{})
		defer func() {
			select {
			case <-others:
			default:
				close(others)
			}
		}()
		var calls atomic.Int32
		done := make(chan string, 5)
		start := func(id string) {
			go func() {
				r, err := c.lookup(t.Context(), k, func() (*mcp.DiscoverResult, bool, error) {
					calls.Add(1)
					if id == "leader" {
						<-leader
					} else {
						<-others
					}
					r := discoveryResult(1000, "private")
					r.Instructions = id
					return r, false, nil
				})
				if err != nil {
					done <- err.Error()
					return
				}
				done <- r.Instructions
			}()
		}
		start("leader")
		synctest.Wait()
		for i := range 4 {
			start(fmt.Sprint(i))
		}
		synctest.Wait()
		close(leader)
		synctest.Wait()
		require.EqualValues(t, 5, calls.Load())
		close(others)
		var received []string
		for range cap(done) {
			received = append(received, <-done)
		}
		require.ElementsMatch(t, []string{"leader", "0", "1", "2", "3"}, received)
		require.Empty(t, c.entries)
		require.Empty(t, c.active)
		require.Empty(t, c.admitted)
	})
}

func TestBackendDiscoveryBoundsAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newDiscoveryCache()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, maxDiscoveryEntries+maxDiscoveryWaiters)
		load := func() (*mcp.DiscoverResult, bool, error) {
			<-ctx.Done()
			return nil, false, ctx.Err()
		}
		run := func(i int) {
			_, err := c.lookup(ctx, discoveryKey{route: fmt.Sprint(i)}, load)
			done <- err
		}
		for i := range maxDiscoveryEntries {
			go run(i)
		}
		synctest.Wait()
		for range maxDiscoveryWaiters {
			go run(0)
		}
		synctest.Wait()
		require.Len(t, c.active, maxDiscoveryProbes)
		require.Len(t, c.admitted, maxDiscoveryEntries)
		for _, i := range []int{0, maxDiscoveryEntries} {
			_, err := c.lookup(ctx, discoveryKey{route: fmt.Sprint(i)}, func() (*mcp.DiscoverResult, bool, error) {
				t.Fatal("unexpected probe at capacity")
				return nil, false, nil
			})
			require.ErrorIs(t, err, errDiscoveryFailed)
		}
		cancel()
		for range cap(done) {
			require.ErrorIs(t, <-done, context.Canceled)
		}
		require.Empty(t, c.entries)
		require.Empty(t, c.active)
		require.Empty(t, c.admitted)
	})
}

func TestBackendDiscoveryResponseControls(t *testing.T) {
	for _, tc := range []struct {
		name, header, value string
		size                int
	}{
		{"no-store", "Cache-Control", "no-store", 0},
		{"cookie", "Set-Cookie", "auth=secret", 0},
		{"vary", "Vary", "Authorization", 0},
		{"session", sessionIDHeader, "legacy", 0},
		{"large", "", "", maxCachedDiscovery},
		{"oversized", "", "", maxDiscoveryBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.header != "" {
					w.Header().Set(tc.header, tc.value)
				}
				for _, name := range []string{sessionIDHeader, lastEventIDHeader, mcpNameHeader, "Mcp-Param-Test"} {
					assert.Empty(t, r.Header.Get(name))
				}
				id := r.Header.Get(internalapi.MCPMetadataHeaderRequestID)
				assert.NotEqual(t, "spoofed", id)
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"capabilities":{},"instructions":%q,"supportedVersions":["2026-07-28"],"ttlMs":30000,"cacheScope":"public"}}`, id, strings.Repeat("a", tc.size))
			}))
			defer server.Close()
			p := discoveryProxy(t, discoveryConfig(server.URL, discoveryAuto))
			for range 2 {
				m := discoveryClient(p)
				m.forwardHeadersResolved = true
				m.extraHeaders = map[string]string{sessionIDHeader: "bad", lastEventIDHeader: "bad", mcpNameHeader: "bad", "Mcp-Param-Test": "bad", internalapi.MCPMetadataHeaderRequestID: "spoofed"}
				r, err := discoverOne(t.Context(), m)
				if tc.size == maxDiscoveryBody {
					require.ErrorIs(t, err, errDiscoveryFailed)
					continue
				}
				require.NoError(t, err)
				if tc.header != "" {
					require.Zero(t, r.TTLMs)
					require.Equal(t, "private", r.CacheScope)
				}
			}
			require.EqualValues(t, 2, calls.Load())
			require.Empty(t, p.discovery.entries)
		})
	}
}

func TestBackendDiscoveryReloadDuringProbe(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	srv := httptest.NewServer(modernBackendHandler(t, nil, nil, func(_, _ string) any {
		id := calls.Add(1)
		if id == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		r := discoveryResult(10000, "public")
		r.Instructions = fmt.Sprint(id)
		return r
	}))
	defer srv.Close()
	defer cancel()
	cfg := discoveryConfig(srv.URL, discoveryAuto)
	p := discoveryProxy(t, cfg)
	old := discoveryClient(p)
	done := make(chan error, 1)
	go func() {
		_, err := discoverOne(ctx, old)
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("probe finished before reload: %v", err)
	}
	require.NoError(t, p.LoadConfig(ctx, cfg))
	cfg.MCPConfig.Routes[0].DiscoveryProtocols["backend1"] = protocolVersion20251125
	cfg.MCPConfig.Routes[0].DiscoveryProtocols["unknown"] = discoveryAuto
	require.Error(t, p.LoadConfig(ctx, cfg))
	r, err := discoverOne(ctx, discoveryClient(p))
	require.NoError(t, err)
	require.Equal(t, "2", r.Instructions)
	close(release)
	require.NoError(t, <-done)
	r, err = discoverOne(ctx, discoveryClient(p))
	require.NoError(t, err)
	require.Equal(t, "2", r.Instructions)
	require.EqualValues(t, 2, calls.Load())
	srv.Close()
	p.discovery.invalidate("test-route", "backend1")
	_, err = discoverOne(ctx, discoveryClient(p))
	require.ErrorIs(t, err, errDiscoveryFailed)
}

func TestBackendDiscoveryListChanged(t *testing.T) {
	counts := &perBackendCallCount{}
	srv := httptest.NewServer(modernBackendHandler(t, counts, nil, func(_, _ string) any {
		return discoveryResult(10000, "public")
	}))
	defer srv.Close()
	p := discoveryProxy(t, discoveryConfig(srv.URL, discoveryAuto))
	m := discoveryClient(p)
	for i, kind := range []string{"tools", "resources", "prompts"} {
		_, err := discoverOne(t.Context(), m)
		require.NoError(t, err)
		notify := func(route string) {
			event := &sseEvent{backend: "backend1", messages: []jsonrpc.Message{
				&jsonrpc.Request{Method: "notifications/" + kind + "/list_changed"},
			}}
			require.False(t, m.forwardSubscriptionEvent(route, event, subscriptionListenIntent{}, newSubscriptionFanout()))
		}
		notify("another-route")
		_, err = discoverOne(t.Context(), m)
		require.NoError(t, err)
		require.Equal(t, i+1, counts.get("backend1"))
		notify("test-route")
		_, err = discoverOne(t.Context(), m)
		require.NoError(t, err)
		require.Equal(t, i+2, counts.get("backend1"))
	}
}

func TestBackendDiscoveryFanout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		fail  bool
	}{
		{"wide_route", 40, false},
		{"partial_failure", 2, true},
		{"unset", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, active, peak atomic.Int32
			var failing atomic.Bool
			failing.Store(tc.fail)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				n := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); old < n; old = peak.Load() {
					if peak.CompareAndSwap(old, n) {
						break
					}
				}
				if failing.Load() && r.Header.Get(internalapi.MCPBackendHeader) == "backend1" {
					http.Error(w, "temporary", http.StatusServiceUnavailable)
					return
				}
				time.Sleep(100 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"capabilities":{"tools":{}},"supportedVersions":["2026-07-28"],"ttlMs":30000,"cacheScope":"public"}}`, r.Header.Get(internalapi.MCPMetadataHeaderRequestID))
			}))
			defer srv.Close()
			cfg := discoveryConfig(srv.URL, discoveryAuto)
			route := &cfg.MCPConfig.Routes[0]
			for i := 2; i <= tc.count; i++ {
				name := fmt.Sprintf("backend%d", i)
				route.Backends = append(route.Backends, filterapi.MCPBackend{Name: name})
				route.DiscoveryProtocols[name] = discoveryAuto
			}
			if tc.name == "unset" {
				route.DiscoveryProtocols = nil
			}
			p := discoveryProxy(t, cfg)
			w := httptest.NewRecorder()
			_, err := discoveryClient(p).handleServerDiscover(t.Context(), w, modernReq(t, "server/discover", nil), "test-route", nil)
			require.NoError(t, err)
			var out struct {
				Result struct {
					TTL   int    `json:"ttlMs"`
					Scope string `json:"cacheScope"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
			t.Logf("selected=%d contacted=%d ttl=%d scope=%s", tc.count, calls.Load(), out.Result.TTL, out.Result.Scope)
			require.EqualValues(t, tc.count, calls.Load())
			require.LessOrEqual(t, int(peak.Load()), maxDiscoveryProbes)
			if tc.fail && tc.name != "unset" {
				require.Zero(t, out.Result.TTL)
				require.Equal(t, "private", out.Result.Scope)
				failing.Store(false)
				w = httptest.NewRecorder()
				_, err = discoveryClient(p).handleServerDiscover(t.Context(), w, modernReq(t, "server/discover", nil), "test-route", nil)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
				require.EqualValues(t, 3, calls.Load())
			}
			require.Positive(t, out.Result.TTL)
			require.Equal(t, "public", out.Result.Scope)
		})
	}
}
