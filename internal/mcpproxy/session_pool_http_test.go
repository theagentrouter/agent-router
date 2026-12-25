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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func TestUpstreamSessionHTTP(t *testing.T) {
	for _, mode := range []string{"json", "pinned June", "pin mismatch", "open SSE", "multiline", "unfinished", "ping", "ping refused", "no ID", "wrong ID", "wrong protocol", "missing capabilities", "oversized", "event limit", "redirect", "missing ack", "invalid ID"} {
		t.Run(mode, func(t *testing.T) {
			var initCalls, ackCalls, deleteCalls, pongs atomic.Int32
			pong := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "r", r.Header.Get(internalapi.MCPRouteHeader))
				assert.Equal(t, "b", r.Header.Get(internalapi.MCPBackendHeader))
				for _, h := range []string{mcpNameHeader, mcpMethodHeader, lastEventIDHeader, "Idempotency-Key"} {
					assert.Empty(t, r.Header.Get(h))
				}
				// This server supports only the negotiated 2025-06-18 version.
				version := r.Header.Get(protocolVersionHeader)
				if version != "" && version != protocolVersion20250618 {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Method == http.MethodDelete {
					switch mode {
					case "ping", "missing ack":
						assert.Equal(t, protocolVersion20250618, version)
					case "ping refused", "unfinished":
						assert.NotContains(t, r.Header, http.CanonicalHeaderKey(protocolVersionHeader))
					}
					deleteCalls.Add(1)
					assert.Equal(t, "Bearer cleanup", r.Header.Get("Authorization"))
					assert.Equal(t, "issued", r.Header.Get(sessionIDHeader))
					w.WriteHeader(204)
					return
				}
				assert.Equal(t, "Bearer private", r.Header.Get("Authorization"))
				data, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				msg, err := jsonrpc.DecodeMessage(data)
				if !assert.NoError(t, err) {
					return
				}
				if reply, ok := msg.(*jsonrpc.Response); ok {
					pongs.Add(1)
					assert.Equal(t, "during-init", reply.ID.Raw())
					assert.NoError(t, reply.Error)
					assert.JSONEq(t, "{}", string(reply.Result))
					assert.Equal(t, "issued", r.Header.Get(sessionIDHeader))
					assert.NotContains(t, r.Header, http.CanonicalHeaderKey(protocolVersionHeader))
					if mode == "ping refused" {
						w.WriteHeader(http.StatusForbidden)
					} else {
						w.WriteHeader(http.StatusAccepted)
					}
					w.(http.Flusher).Flush()
					pong <- struct{}{}
					return
				}
				rpc := msg.(*jsonrpc.Request)
				if rpc.Method == "notifications/initialized" {
					ackCalls.Add(1)
					assert.False(t, rpc.ID.IsValid())
					assert.Equal(t, protocolVersion20250618, r.Header.Get(protocolVersionHeader))
					if mode == "no ID" {
						assert.Empty(t, r.Header.Get(sessionIDHeader))
					} else {
						assert.Equal(t, "issued", r.Header.Get(sessionIDHeader))
					}
					if mode == "missing ack" {
						http.Error(w, "secret", http.StatusForbidden)
						return
					}
					w.WriteHeader(202)
					return
				}
				initCalls.Add(1)
				assert.Equal(t, "initialize", rpc.Method)
				assert.True(t, rpc.ID.IsValid())
				assert.Empty(t, r.Header.Get(protocolVersionHeader))
				assert.Empty(t, r.Header.Get(sessionIDHeader))
				wantProfile := legacyClientProfile
				if mode == "pinned June" {
					wantProfile = strings.Replace(wantProfile, "2025-11-25", "2025-06-18", 1)
				}
				assert.JSONEq(t, wantProfile, string(rpc.Params))
				if mode != "no ID" {
					w.Header().Set(sessionIDHeader, "issued")
				}
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"protocolVersion":"2025-06-18","serverInfo":{"name":"peer","version":"1"},"capabilities":{"tools":{}}}}`, rpc.ID.Raw())
				switch mode {
				case "multiline", "unfinished":
					w.Header().Set("Content-Type", "text/event-stream")
					if mode == "unfinished" {
						fmt.Fprintf(w, "data: %s\n", body)
						return
					}
					fmt.Fprintf(w, "\ufeffevent: message\r\ndata: %s\r\n\r\n", strings.Replace(body, ",", ",\r\ndata: ", 1))
					return
				case "ping", "ping refused":
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"ping\",\"id\":\"during-init\"}\n\n")
					w.(http.Flusher).Flush()
					select {
					case <-pong:
						fmt.Fprintf(w, "data: %s\n\n", body)
					case <-r.Context().Done():
					}
					return
				case "open SSE", "event limit":
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					if mode == "event limit" {
						fmt.Fprint(w, strings.Repeat(": keep-alive\n\n", 65))
					}
					fmt.Fprintf(w, ": hi\n\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\ndata: %s\n\n", body)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				case "wrong ID":
					body = strings.Replace(body, rpc.ID.Raw().(string), "secret", 1)
				case "wrong protocol":
					body = strings.Replace(body, "2025-06-18", "2026-07-28", 1)
				case "missing capabilities":
					body = strings.Replace(body, "capabilities", "unknown", 1)
				case "oversized":
					body += strings.Repeat(" ", 256<<10)
				case "invalid ID":
					w.Header().Set(sessionIDHeader, "bad id")
				case "redirect":
					http.Redirect(w, r, "/new", http.StatusTemporaryRedirect)
					return
				}
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			limits := defaultSessionLimits()
			limits.handshake = 2 * time.Second
			p := newUpstreamSessionPool(limits, func(_ context.Context, _ sessionTarget, cleanup bool) (string, http.RoundTripper) {
				if cleanup {
					return server.URL, poolTransport(func(r *http.Request) (*http.Response, error) {
						assert.Empty(t, r.Header.Get("Authorization"))
						bound := r.Clone(r.Context())
						bound.Header.Set("Authorization", "Bearer cleanup")
						return server.Client().Transport.RoundTrip(bound)
					})
				}
				return server.URL, server.Client().Transport
			})
			p.publish(true, nil)
			a := sessionCaller()
			switch mode {
			case "pinned June":
				a.protocol = protocolVersion20250618
			case "pin mismatch":
				a.protocol = protocolVersion20251125
			}
			for _, k := range []string{sessionIDHeader, lastEventIDHeader, mcpNameHeader, mcpMethodHeader, protocolVersionHeader, internalapi.MCPBackendHeader, internalapi.MCPRouteHeader, "Idempotency-Key"} {
				a.headers.Set(k, "downstream")
			}
			l, err := p.acquire(t.Context(), 1, &a)
			var wantAck, wantDelete int32
			wantOpen := int32(1)
			switch mode {
			case "json", "pinned June", "open SSE", "multiline", "ping", "no ID":
				require.NoError(t, err)
				require.NotNil(t, l.capabilities().Tools)
				l.release()
				next := takeSession(t, p, &a)
				next.release()
				if mode == "no ID" {
					wantOpen = 2
				} else {
					wantDelete = 1
				}
				wantAck = wantOpen
			default:
				if mode == "missing ack" || mode == "ping refused" {
					require.ErrorIs(t, err, errSessionDenied)
				} else {
					require.ErrorIs(t, err, errSessionHandshake)
				}
				require.NotContains(t, err.Error(), "secret")
				if mode == "missing ack" {
					wantAck = 1
				}
				if mode != "redirect" && mode != "invalid ID" {
					wantDelete = 1
				}
			}
			require.NoError(t, (&ProxyConfig{sessions: p}).ShutdownSessions(t.Context()))
			require.Equal(t, wantOpen, initCalls.Load())
			require.Equal(t, wantAck, ackCalls.Load())
			if mode == "ping" || mode == "ping refused" {
				require.Equal(t, int32(1), pongs.Load())
			} else {
				require.Zero(t, pongs.Load())
			}
			require.Equal(t, wantDelete, deleteCalls.Load())
			if mode == "no ID" {
				require.Zero(t, p.snapshot().debt)
			}
		})
	}
}
