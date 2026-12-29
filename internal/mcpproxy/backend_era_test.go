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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestDiscoverHTTPErrorIsNotLegacyEvidence(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusBadGateway} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if r.Header.Get(mcpMethodHeader) != "server/discover" {
					t.Errorf("unexpected method: %s", r.Header.Get(mcpMethodHeader))
				}
				if r.Header.Get(internalapi.MCPBackendHeader) == "backend1" {
					http.Error(w, "missing session", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"request rejected"}}`)
			}))
			defer server.Close()

			proxy := newTestMCPProxy()
			proxy.backendListenerAddr = server.URL
			rr := httptest.NewRecorder()
			_, err := proxy.handleServerDiscover(t.Context(), rr, modernReq(t, "server/discover", nil), "test-route", nil)
			require.Error(t, err)
			require.NotErrorIs(t, err, errBackendNotModern)
			require.Equal(t, http.StatusInternalServerError, rr.Code)
			require.NotContains(t, rr.Body.String(), "-32022")
			require.EqualValues(t, 2, attempts.Load())
		})
	}
}

func TestClassifyDiscoveryFailure(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want discoveryEvidence
	}{
		{name: "legacy 400 plain text", err: &backendStatusError{status: http.StatusBadRequest, body: []byte("Bad Request: missing session ID")}, want: discoveryLegacyRejection},
		{name: "legacy 404", err: &backendStatusError{status: http.StatusNotFound, body: []byte("session not found")}, want: discoveryLegacyRejection},
		{name: "legacy 405", err: &backendStatusError{status: http.StatusMethodNotAllowed}, want: discoveryLegacyRejection},
		{
			name: "legacy 400 JSON-RPC error with null id",
			err:  &backendStatusError{status: http.StatusBadRequest, body: []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"Bad Request: Server not initialized"}}`)},
			want: discoveryLegacyRejection,
		},
		{
			name: "modern 400 with modern-only error code", want: discoveryModernError,
			err: &backendStatusError{status: http.StatusBadRequest, body: []byte(`{"jsonrpc":"2.0","id":"1","error":{"code":-32020,"message":"Header mismatch"}}`)},
		},
		{name: "server error is not an era signal", err: &backendStatusError{status: http.StatusBadGateway, body: []byte("upstream boom")}},
		{name: "method not found means legacy", err: &backendJSONRPCError{raw: json.RawMessage(`{"code":-32601,"message":"nope"}`)}, want: discoveryLegacyRejection},
		{name: "modern-only JSON-RPC error proves modern", want: discoveryModernError, err: &backendJSONRPCError{raw: json.RawMessage(`{"code":-32021,"message":"nope"}`)}},
		{name: "transport error is not an era signal", err: errors.New("request failed: connection refused")},
		{name: "no error", err: nil},
		{name: "wrapped structured 404", err: fmt.Errorf("discover: %w", &backendJSONRPCError{status: http.StatusNotFound, raw: json.RawMessage(`{"code":-32601}`)}), want: discoveryLegacyRejection},
		{name: "structured 400 version error", err: &backendJSONRPCError{status: http.StatusBadRequest, raw: json.RawMessage(`{"code":-32022}`)}, want: discoveryModernError},
		{name: "rate limited even with modern code", err: &backendJSONRPCError{status: http.StatusTooManyRequests, raw: json.RawMessage(`{"code":-32022}`)}},
		{name: "timeout", err: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, classifyDiscoveryFailure(tt.err))
		})
	}
}
