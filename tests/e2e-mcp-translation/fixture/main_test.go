// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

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
