// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func bindingConfig(revision string) *filterapi.Config {
	return &filterapi.Config{MCPConfig: &filterapi.MCPConfig{Routes: []filterapi.MCPRoute{{
		Name: "r", Backends: []filterapi.MCPBackend{{Name: "b"}},
		SessionBindings: map[string]filterapi.MCPSessionBinding{"b": {Version: 1, Revision: revision, Domain: "stable", RemoteTTLMillis: 60000}},
	}}}}
}

func TestBoundSessionSnapshot(t *testing.T) {
	proxy, _, err := NewMCPProxy(slog.Default(), stubMetrics{}, noopTracer, nil, nil)
	require.NoError(t, err)
	id := uuid.NewString()
	cfg := bindingConfig(id)
	require.NoError(t, proxy.LoadConfig(t.Context(), cfg))
	old := proxy.forRequest()
	a := sessionCaller()
	a.target.revision = id
	for _, mutate := range []func(*filterapi.MCPSessionBinding){
		func(b *filterapi.MCPSessionBinding) { b.Version++ },
		func(b *filterapi.MCPSessionBinding) { b.Revision = "other" },
		func(b *filterapi.MCPSessionBinding) { b.Domain = " " },
		func(b *filterapi.MCPSessionBinding) { b.RemoteTTLMillis = 0 },
		func(b *filterapi.MCPSessionBinding) { b.RemoteTTLMillis = 1 << 62 },
	} {
		bad := bindingConfig(id)
		b := bad.MCPConfig.Routes[0].SessionBindings["b"]
		mutate(&b)
		bad.MCPConfig.Routes[0].SessionBindings["b"] = b
		require.Error(t, proxy.LoadConfig(t.Context(), bad))
	}
	for _, mutate := range []func(*filterapi.MCPConfig){
		func(c *filterapi.MCPConfig) { c.Routes[0].Backends = nil },
		func(c *filterapi.MCPConfig) { c.Routes = append(c.Routes, c.Routes[0]) },
		func(c *filterapi.MCPConfig) {
			c.Routes[0].Backends = append(c.Routes[0].Backends, c.Routes[0].Backends[0])
		},
		func(c *filterapi.MCPConfig) { r := c.Routes[0]; r.Name = "other"; c.Routes = append(c.Routes, r) },
	} {
		bad := bindingConfig(id)
		mutate(bad.MCPConfig)
		require.Error(t, proxy.LoadConfig(t.Context(), bad))
	}
	delete(cfg.MCPConfig.Routes[0].SessionBindings, "b")
	require.Equal(t, old.generation, proxy.forRequest().generation)
	require.Contains(t, old.sessionTargets, a.target)
	wrong := a
	wrong.target.domain = "other"
	_, err = old.acquireUpstream(t.Context(), &wrong)
	require.ErrorIs(t, err, errSessionUnavailable)
	require.False(t, proxy.sessions.sweeping)
	require.NoError(t, proxy.LoadConfig(t.Context(), &filterapi.Config{}))
	require.Empty(t, proxy.sessions.targets)
}

func TestBoundSessionDispatch(t *testing.T) {
	ctx := t.Context()
	proxy, _, err := NewMCPProxy(slog.Default(), stubMetrics{}, noopTracer, nil, nil)
	require.NoError(t, err)
	id := uuid.NewString()
	require.NoError(t, proxy.LoadConfig(ctx, bindingConfig(id)))
	p := proxy.sessions
	a := sessionCaller()
	a.target.revision = id
	a.headers.Set("X-Envoy-Retry-On", "5xx")
	a.headers.Set("X-Forwarded-Host", "foreign")
	a.headers.Set(internalapi.MCPSessionRevisionHeader, "forged")
	a.headers.Set("Cookie", "private")
	key, err := p.partition(proxy.generation, &a)
	require.NoError(t, err)
	s := &legacySession{id: "opaque", version: protocolVersion20251125, remoteUntil: time.Now().Add(time.Minute)}
	for _, cleanup := range []bool{false, true} {
		var access *sessionAccess
		if !cleanup {
			access = &a
		}
		req, rt, err := p.request(ctx, &key, access, s, nil)
		require.NoError(t, err)
		calls := 0
		rt.(*boundTransport).next = poolTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			require.Equal(t, "http://127.0.0.1:10089/", r.URL.String())
			require.Equal(t, id, r.Header.Get(internalapi.MCPSessionRevisionHeader))
			require.Equal(t, "opaque", r.Header.Get(sessionIDHeader))
			require.Empty(t, r.Header.Get("X-Envoy-Retry-On"))
			require.Empty(t, r.Header.Get("X-Forwarded-Host"))
			require.Nil(t, r.GetBody)
			if cleanup {
				require.Equal(t, internalapi.MCPSessionCleanup, r.Header.Get(internalapi.MCPSessionPurposeHeader))
				require.Empty(t, r.Header.Get("Authorization"))
				require.Empty(t, r.Header.Get("Cookie"))
			} else {
				require.Equal(t, internalapi.MCPSessionCall, r.Header.Get(internalapi.MCPSessionPurposeHeader))
				require.Equal(t, "Bearer private", r.Header.Get("Authorization"))
			}
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		req.Header.Set(internalapi.MCPSessionRevisionHeader, "spoofed")
		if cleanup {
			req.Header.Set("Authorization", "drop-me")
		}
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
		if cleanup {
			require.NoError(t, proxy.LoadConfig(ctx, bindingConfig(uuid.NewString())))
		} else {
			require.NoError(t, proxy.LoadConfig(ctx, bindingConfig(id)))
		}
		err = failedSessionTrip(t, rt, req)
		require.ErrorIs(t, err, errSessionUnavailable)
		require.Equal(t, 1, calls)
	}
}

func TestBoundSessionTransportFailure(t *testing.T) {
	p := newUpstreamSessionPool(defaultSessionLimits(), nil)
	a := sessionCaller()
	p.publish(true, map[sessionTarget]struct{}{a.target: {}})
	key, err := p.partition(p.generation, &a)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, rt, err := p.request(ctx, &key, &a, &legacySession{}, nil)
	require.NoError(t, err)
	rt.(*boundTransport).next = poolTransport(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })
	err = failedSessionTrip(t, rt, req)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NotErrorIs(t, err, errSessionUnavailable)
	cancel()
	err = failedSessionTrip(t, rt, req)
	require.ErrorIs(t, err, errSessionUnavailable)
}

func failedSessionTrip(t *testing.T, rt http.RoundTripper, r *http.Request) error {
	t.Helper()
	resp, err := rt.RoundTrip(r)
	if resp != nil {
		_ = resp.Body.Close()
		t.Fatal("unexpected response")
	}
	return err
}
