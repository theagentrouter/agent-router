// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2eupgrade

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCRDPreUpgradeConnection(t *testing.T) {
	var mu sync.Mutex
	var closeRequested []bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		closeRequested = append(closeRequested, r.Close)
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()
	addr := strings.TrimPrefix(server.URL, "http://")

	require.NoError(t, makeCRDPreUpgradeRequest(t, addr))
	require.NoError(t, makeRequest(t, addr, "after upgrade"))
	require.NoError(t, makeRequest(t, addr, "before upgrade"))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []bool{true, false, false}, closeRequested,
		"only the pre-upgrade CRD request should ask to close the connection")
}

func TestCRDPreUpgradeErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"bad status", http.StatusServiceUnavailable, "unexpected status code 503"},
		{"incomplete response", http.StatusOK, "failed to read response body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == http.StatusOK {
					w.Header().Set("Content-Length", "10")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "short")
			}))
			defer server.Close()

			err := makeCRDPreUpgradeRequest(t, strings.TrimPrefix(server.URL, "http://"))
			require.ErrorContains(t, err, tc.want)
		})
	}
}
