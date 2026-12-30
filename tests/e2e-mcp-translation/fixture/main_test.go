// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestTrackSessions(t *testing.T) {
	const id = "opaque-test-value"
	for _, tc := range []struct {
		name, identity, session string
		status                  int
		ok                      bool
	}{
		{"success", "cleanup-second-b", id, http.StatusNoContent, true},
		{"wrong revision", "cleanup-second-a", id, http.StatusForbidden, false},
		{"wrong service", "cleanup-legacy-b", id, http.StatusForbidden, false},
		{"call key", "call-second-b", id, http.StatusForbidden, false},
		{"unknown session", "cleanup-second-b", "unknown", http.StatusForbidden, false},
		{"SDK rejected DELETE", "cleanup-second-b", id, http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events bytes.Buffer
			sdk := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodDelete:
					if tc.status == http.StatusForbidden {
						t.Fatal("unexpected DELETE reached SDK")
					}
					w.WriteHeader(tc.status)
				case r.Header.Get("Mcp-Session-Id") == "":
					w.Header().Set("Mcp-Session-Id", id)
				default:
					_, _ = io.WriteString(w, `{"result":{"content":[{"text":"probe-17"}]}}`)
				}
			})
			h := trackSessions(sdk, log.New(&events, "", 0))
			send := func(method, identity, session string) int {
				req := httptest.NewRequest(method, "https://second.default.svc/mcp", nil)
				req.TLS = &tls.ConnectionState{ServerName: "second.default.svc", PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: identity}}}}
				req.Header.Set("Mcp-Session-Id", session)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec.Code
			}
			require.Equal(t, http.StatusOK, send(http.MethodPost, "call-second-b", ""))
			require.Equal(t, http.StatusOK, send(http.MethodPost, "call-second-b", id))
			require.Contains(t, events.String(), "echo=probe-17 credential=call-second-b")
			require.Equal(t, tc.status, send(http.MethodDelete, tc.identity, tc.session))
			require.NotContains(t, events.String(), id)
			if tc.ok {
				require.Contains(t, events.String(), "session-cleaned credential=cleanup-second-b status=204")
				require.NotContains(t, events.String(), "session-error")
			} else {
				require.Contains(t, events.String(), "session-error")
				require.NotContains(t, events.String(), "session-cleaned")
			}
		})
	}
}

func TestAutoDiscoveryCredential(t *testing.T) {
	for _, tc := range []struct {
		name, credential, method, version, session string
		status                                     int
	}{
		{"approved discovery", "call-legacy-auto", "server/discover", "2026-07-28", "", 200},
		{"explicit control", "call-legacy-d", "server/discover", "2026-07-28", "", 403},
		{"wrong service", "call-second-auto", "server/discover", "2026-07-28", "", 403},
		{"cleanup certificate", "cleanup-legacy-auto", "server/discover", "2026-07-28", "", 403},
		{"unexpected session", "call-legacy-auto", "server/discover", "2026-07-28", "opaque", 403},
		{"wrong protocol", "call-legacy-auto", "server/discover", "2025-11-25", "", 403},
		{"modern business request", "call-legacy-auto", "tools/call", "2026-07-28", "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events bytes.Buffer
			called := false
			handler := trackSessions(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			}), log.New(&events, "", 0))
			r := httptest.NewRequest(http.MethodPost, "https://legacy.default.svc/mcp", nil)
			r.TLS = &tls.ConnectionState{ServerName: "legacy.default.svc", PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: tc.credential}}}}
			r.Header.Set("Mcp-Method", tc.method)
			r.Header.Set("Mcp-Protocol-Version", tc.version)
			if tc.session != "" {
				r.Header.Set("Mcp-Session-Id", tc.session)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, tc.status == 200, called)
			require.NotContains(t, events.String(), "session-opened")
			if called {
				require.Contains(t, events.String(), "discovery credential=call-legacy-auto")
				require.NotContains(t, events.String(), "session-error")
			}
		})
	}
}

func TestRejectMarkedDiscovery(t *testing.T) {
	handler := rejectMarkedDiscovery(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		method, marker string
		status         int
	}{
		{"server/discover", "1", http.StatusForbidden},
		{"server/discover", "", http.StatusNoContent},
		{"tools/list", "1", http.StatusNoContent},
	} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Header.Set("Mcp-Method", tc.method)
		if tc.marker != "" {
			req.Header.Set("X-Test-Deny-Discovery", tc.marker)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, tc.status, rec.Code, "method %s marker %q", tc.method, tc.marker)
	}
}

func TestInteractiveFixture(t *testing.T) {
	f := newInteractive(&atomic.Int32{})
	serve := func(h http.Handler, verb, path, method, identity string) int {
		req := httptest.NewRequest(verb, path, nil)
		if identity != "" {
			req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: identity}}}}
		}
		req.Header.Set("Mcp-Method", method)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, identity := range []string{"", "call-legacy-auto", "cleanup-legacy-live"} {
		require.Equal(t, http.StatusForbidden, serve(f.legacy, http.MethodGet, "/live", "", identity))
	}
	require.Equal(t, http.StatusForbidden, serve(f.legacy, http.MethodDelete, "/live", "", "call-legacy-live"))
	require.Zero(t, f.gets.Load())

	control := withInteractive(http.NotFoundHandler(), http.HandlerFunc(f.control))
	require.Equal(t, http.StatusNotFound, serve(control, http.MethodPost, "/?action=downgrade", "", ""))
	require.Equal(t, http.StatusOK, serve(control, http.MethodGet, "/live?action=downgrade", "", ""))
	require.False(t, f.downgrade.Load())
	require.Equal(t, http.StatusBadRequest, serve(control, http.MethodPost, "/live?action=unknown", "", ""))
	require.Equal(t, http.StatusOK, serve(control, http.MethodPost, "/live?action=downgrade", "", ""))
	require.True(t, f.downgrade.Load())
	require.Equal(t, http.StatusBadRequest, serve(f.modern, http.MethodPost, "/live", "server/discover", ""))
	require.Equal(t, int32(1), f.probes.Load())
	require.Zero(t, f.listens.Load())
	require.Equal(t, http.StatusOK, serve(control, http.MethodPost, "/live?action=restore", "", ""))
	require.False(t, f.downgrade.Load())
}

func TestInteractiveCleanup(t *testing.T) {
	f := newInteractive(&atomic.Int32{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.pending.Store("pending", cancel)
	remove := func(session, identity string) {
		r := httptest.NewRequest(http.MethodDelete, "/live", nil)
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: identity}}}}
		r.Header.Set("Mcp-Session-Id", session)
		f.legacy.ServeHTTP(httptest.NewRecorder(), r)
	}
	remove("pending", "call-legacy-live")
	remove("another", "cleanup-legacy-live")
	require.NoError(t, ctx.Err())
	remove("pending", "cleanup-legacy-live")
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

func TestSharedAdmissionBudget(t *testing.T) {
	var admissions atomic.Int32
	admissions.Store(maxAdmissions - 2)
	live := newInteractive(&admissions)
	regular := statefulHandler(mcp.NewServer(&mcp.Implementation{Name: "regular", Version: "1"}, nil), &admissions, true)
	handler := withInteractive(regular, live.legacy)
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/", http.StatusOK},
		{"/live", http.StatusOK},
		{"/", http.StatusBadRequest},
		{"/live", http.StatusBadRequest},
	} {
		const init = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
		r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(init))
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "call-legacy-live"}}}}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		require.Equal(t, tc.status, w.Code, tc.path)
		if tc.status == http.StatusOK {
			require.NotEmpty(t, w.Header().Get("Mcp-Session-Id"))
		} else {
			require.Contains(t, w.Body.String(), "no server available")
		}
	}
}
