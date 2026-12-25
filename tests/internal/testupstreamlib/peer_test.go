// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package testupstreamlib

import (
	"encoding/base64"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPeerIPHeader(t *testing.T) {
	const socket = "10.2.3.4:4321"
	for _, tc := range []struct {
		name        string
		enabled     bool
		addr, optIn string
		synthetic   bool
		want        string
	}{
		{"default", false, socket, "", false, ""},
		{"request alone", false, socket, "true", false, ""},
		{"fixture alone", true, socket, "", false, ""},
		{"explicit opt-out", true, socket, "false", false, ""},
		{"IPv4", true, socket, "true", false, "10.2.3.4"},
		{"IPv6", true, "[fd00::1]:4321", "true", false, "fd00::1"},
		{"missing port", true, "missing-port", "true", false, ""},
		{"generic mock preserves synthetic headers", false, socket, "", true, "192.0.2.7"},
		{"ignore synthetic peer without opt-in", true, socket, "", true, ""},
		{"use only socket peer", true, socket, "true", true, "10.2.3.4"},
		{"no synthetic fallback", true, "missing-port", "true", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Server{ID: "whatever", Logger: log.New(io.Discard, "", 0), ReportPeerIP: tc.enabled}
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.RemoteAddr = tc.addr
			r.Header.Set("X-Forwarded-For", "192.0.2.6")
			r.Header.Set(ResponseBodyHeaderKey, "e30=")
			if tc.optIn != "" {
				r.Header.Set(PeerIPHeader, tc.optIn)
			}
			if tc.synthetic {
				r.Header.Set(ResponseHeadersKey, base64.StdEncoding.EncodeToString([]byte("x-testupstream-peer-ip:192.0.2.7,X-Other:ok")))
			}
			w := httptest.NewRecorder()
			s.handler(w, r)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, tc.want, w.Header().Get(PeerIPHeader))
			if tc.synthetic {
				require.Equal(t, "ok", w.Header().Get("X-Other"))
			}
		})
	}
}
