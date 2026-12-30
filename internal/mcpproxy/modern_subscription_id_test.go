// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Exercise the actual POST decoder twice. A reader must be able to correlate
// both gateways' synthesized frames with the request that opened the stream.
func TestNativeSubscriptionIDAcrossGateways(t *testing.T) {
	for _, id := range []string{`"watch-1"`, `"17"`, `17`, `0`, `-17`, `9007199254740993`, `9223372036854775807`, `9223372036854775808`, `-9223372036854775809`} {
		t.Run(id, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					ID json.RawMessage `json:"id"`
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || json.Unmarshal(body, &request) != nil || string(request.ID) != id {
					t.Errorf("backend received id %s, want %s", request.ID, id)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, `data: {"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"_meta":{"io.modelcontextprotocol/subscriptionId":%s},"notifications":{"toolsListChanged":true}}}

data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"_meta":{"vendor/sequence":9007199254740993,"io.modelcontextprotocol/subscriptionId":%s}}}

data: {"jsonrpc":"2.0","id":%s,"result":{"resultType":"complete","_meta":{"io.modelcontextprotocol/subscriptionId":%s}}}

`, id, id, id, id)
			}))
			defer backend.Close()
			inner := make(chan *httptest.ResponseRecorder, 2)
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				m := newTestMCPProxy()
				m.backendListenerAddr = backend.URL
				// Each of the two outer targets serves a single-backend route.
				r.Header.Set(internalapi.MCPRouteHeader, "test-route-another")
				rec := httptest.NewRecorder()
				m.servePOST(rec, r)
				inner <- rec
				w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
			}))
			defer gateway.Close()
			proxy := newTestMCPProxy()
			proxy.backendListenerAddr = gateway.URL
			req := nativeListenRequest(id)
			rr := httptest.NewRecorder()
			proxy.servePOST(rr, req)
			// The outer gateway rebuilds the ack and completion, so inspecting
			// its response alone could hide a broken inner gateway.
			require.Len(t, inner, 2)
			for range 2 {
				checkNativeListenFrames(t, <-inner, id, 1)
			}
			checkNativeListenFrames(t, rr, id, 2)
		})
	}
}

func nativeListenRequest(id string) *http.Request {
	req := newModernRequest("subscriptions/listen")
	req.Header.Set(internalapi.MCPRouteHeader, "test-route")
	req.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","method":"subscriptions/listen","id":%s,"params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"notifications":{"toolsListChanged":true}}}`, id)))
	return req
}

func checkNativeListenFrames(t *testing.T, rr *httptest.ResponseRecorder, id string, changes int) {
	t.Helper()
	require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body.String())
	var frames [][]byte
	for line := range bytes.Lines(rr.Body.Bytes()) {
		if data, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
			frames = append(frames, data)
		}
	}
	require.Len(t, frames, changes+2, "%s", rr.Body.String())
	for i, data := range frames {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta          map[string]json.RawMessage `json:"_meta"`
				Notifications struct {
					Tools bool `json:"toolsListChanged"`
				} `json:"notifications"`
			} `json:"params"`
			Result struct {
				Meta map[string]json.RawMessage `json:"_meta"`
				Type string                     `json:"resultType"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(data, &msg))
		meta := msg.Params.Meta
		switch {
		case i == 0:
			require.Equal(t, "notifications/subscriptions/acknowledged", msg.Method)
			require.True(t, msg.Params.Notifications.Tools)
		case i <= changes:
			require.Equal(t, "notifications/tools/list_changed", msg.Method)
			require.Equal(t, "9007199254740993", string(meta["vendor/sequence"]))
		default:
			require.Equal(t, "complete", msg.Result.Type)
			require.Equal(t, id, string(msg.ID))
			meta = msg.Result.Meta
		}
		require.Equal(t, id, string(meta[metaSubscriptionID]), "frame %d", i)
	}
}

func TestNativeSubscriptionErrorID(t *testing.T) {
	const id = "9007199254740993"
	const rejection = `{"jsonrpc":"2.0","id":9007199254740993,"error":{"code":-32602,"message":"denied"}}`
	const ack = `data: {"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{"toolsListChanged":true}}}` + "\n\n"
	for _, tc := range []struct {
		name     string
		upstream int
		want     int
		prefix   string
	}{
		{"missing route", 0, http.StatusNotFound, ""},
		{"HTTP rejection", http.StatusBadRequest, http.StatusBadRequest, ""},
		{"failed open", http.StatusServiceUnavailable, http.StatusBadGateway, ""},
		{"early SSE error", http.StatusOK, http.StatusOK, ""},
		{"error after ack", http.StatusOK, http.StatusOK, ack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.upstream == http.StatusOK {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, tc.prefix+"data: "+rejection+"\n\n")
					return
				}
				w.WriteHeader(tc.upstream)
				_, _ = io.WriteString(w, rejection)
			}))
			defer server.Close()
			m := newTestMCPProxy()
			m.backendListenerAddr = server.URL
			req := nativeListenRequest(id)
			if tc.upstream == 0 {
				req.Header.Set(internalapi.MCPRouteHeader, "missing")
			} else {
				req.Header.Set(internalapi.MCPRouteHeader, "test-route-another")
			}
			rr := httptest.NewRecorder()
			m.servePOST(rr, req)
			require.Equal(t, tc.want, rr.Code)
			data := rr.Body.Bytes()
			if tc.prefix != "" {
				require.Contains(t, string(data), `"io.modelcontextprotocol/subscriptionId":`+id)
				pos := bytes.LastIndex(data, []byte("data: "))
				require.GreaterOrEqual(t, pos, 0)
				data = data[pos+len("data: "):]
			}
			var resp struct {
				ID    json.RawMessage `json:"id"`
				Error json.RawMessage `json:"error"`
			}
			require.NoError(t, json.Unmarshal(data, &resp))
			require.Equal(t, id, string(resp.ID))
			require.NotEmpty(t, resp.Error)
		})
	}
}

func TestNativeSubscriptionRejectsFractionalID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("invalid ID reached the backend")
	}))
	defer server.Close()
	for _, id := range []string{"1.5", "-0.1", "12e-1"} {
		m := newTestMCPProxy()
		m.backendListenerAddr = server.URL
		rr := httptest.NewRecorder()
		m.servePOST(rr, nativeListenRequest(id))
		require.Equal(t, http.StatusBadRequest, rr.Code)
		require.Contains(t, rr.Body.String(), `"code":-32600`)
		require.Contains(t, rr.Body.String(), `"id":null`)
	}
}
