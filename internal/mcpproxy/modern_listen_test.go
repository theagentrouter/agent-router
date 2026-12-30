// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

const (
	listenAck    = `data: {"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{"toolsListChanged":true}}}` + "\n\n"
	listenChange = `data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{}}` + "\n\n"
	listenParams = `{"notifications":{"toolsListChanged":true}}`
)

func TestHandleSubscriptionsListen_PendingBudget(t *testing.T) {
	// The SSE writer emits a trailing newline after each data line in
	// addition to the event separator. Include id and event fields too.
	const prefix = "event: message\nid: "
	frame := func(n int) string {
		return prefix + strings.Repeat("x", n-len(prefix)-len(listenChange)-2) + "\n" + listenChange
	}
	const half = 256 << 10
	for _, tt := range []struct {
		name, input string
		wantEvents  int
	}{
		{"at count limit", strings.Repeat(listenChange, 8) + listenAck, 8},
		{"filtered events", strings.Repeat(strings.Replace(listenChange, "tools", "prompts", 1), 9) + listenChange + listenAck, 1},
		{"over count limit", strings.Repeat(listenChange, 9) + listenAck, 0},
		{"at byte limit", frame(half) + frame(half) + listenAck, 2},
		{"over byte limit", frame(half) + frame(half+1) + listenAck, 0},
		{"after acknowledgement", listenAck + strings.Repeat(listenChange, 9) + frame(2*half+20), 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tt.input)
			}))
			defer server.Close()
			m := newTestMCPProxy()
			m.backendListenerAddr = server.URL
			rr := httptest.NewRecorder()
			req := modernReq(t, "subscriptions/listen", []byte(listenParams))
			_, err := m.handleSubscriptionsListen(t.Context(), rr, newModernRequest(req.Method), req, "test-route-another", nil)
			body := rr.Body.String()
			if tt.wantEvents == 0 {
				require.Error(t, err)
				require.Equal(t, http.StatusBadGateway, rr.Code)
				require.Contains(t, body, `"code":-32603`)
				require.Contains(t, body, `"id":"1"`)
				require.NotContains(t, body, "notifications/")
				require.NotContains(t, body, "complete")
				return
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rr.Code)
			require.Equal(t, 1, strings.Count(body, "notifications/subscriptions/acknowledged"))
			require.Equal(t, tt.wantEvents, strings.Count(body, "notifications/tools/list_changed"))
			require.Less(t, strings.Index(body, "notifications/subscriptions/acknowledged"), strings.Index(body, "notifications/tools/list_changed"))
		})
	}
}

type listenTransport func(*http.Request) (*http.Response, error)

func (tr listenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	_ = r.Body.Close()
	return tr(r)
}

// Send a prefix and then block until cancellation. An empty prefix stalls the open.
func stalledListen(r *http.Request, prefix string) (*http.Response, error) {
	if prefix == "" {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	reader, writer := io.Pipe()
	go func() {
		defer writer.Close()
		_, _ = io.WriteString(writer, prefix)
		<-r.Context().Done()
	}()
	return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: http.Header{"Content-Type": {"text/event-stream"}}}, nil
}

func TestHandleSubscriptionsListen_AckDeadline(t *testing.T) {
	for _, tt := range []struct {
		name, first, second string
		status              int
	}{
		{"stalled opens", "", "", http.StatusGatewayTimeout},
		{"silent stream", ": keep-alive\n\n", "", http.StatusGatewayTimeout},
		{"no acknowledgement", listenChange, "", http.StatusGatewayTimeout},
		{"full queue", strings.Repeat(listenChange, 9), "", http.StatusBadGateway},
		{"shared queue", strings.Repeat(listenChange, 5), strings.Repeat(listenChange, 4), http.StatusBadGateway},
		{"unterminated event", "data: " + strings.Repeat("x", 512<<10), "", http.StatusBadGateway},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 3*listenKeepAliveInterval)
				defer cancel()
				m := newTestMCPProxy()
				requests := make(chan context.Context, 2)
				m.client.Transport = listenTransport(func(r *http.Request) (*http.Response, error) {
					requests <- r.Context()
					if r.Header.Get(internalapi.MCPBackendHeader) == "backend1" {
						return stalledListen(r, tt.first)
					}
					return stalledListen(r, tt.second)
				})
				rr := httptest.NewRecorder()
				req := modernReq(t, "subscriptions/listen", []byte(listenParams))
				start := time.Now()
				_, err := m.handleSubscriptionsListen(ctx, rr, newModernRequest(req.Method).WithContext(ctx), req, "test-route", nil)
				require.Error(t, err)
				// Wait for both opens, including any late transport handoff.
				// The caller's deferred cancellation must not release them for us.
				synctest.Wait()
				require.NoError(t, ctx.Err())
				require.Len(t, requests, 2)
				for range 2 {
					require.ErrorIs(t, (<-requests).Err(), context.Canceled)
				}
				if tt.status == http.StatusGatewayTimeout {
					require.Equal(t, listenKeepAliveInterval, time.Since(start))
				} else {
					require.Zero(t, time.Since(start))
				}
				require.Equal(t, tt.status, rr.Code)
				require.Contains(t, rr.Body.String(), `"id":"1"`)
				require.NotContains(t, rr.Body.String(), "notifications/")
				require.NotContains(t, rr.Body.String(), "complete")
			})
		})
	}
}

func TestHandleSubscriptionsListen_CancelBeforeAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m := newTestMCPProxy()
		lateBody, writer := io.Pipe()
		defer writer.Close()
		m.client.Transport = listenTransport(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get(internalapi.MCPBackendHeader) == "backend1" {
				return stalledListen(r, listenChange)
			}
			// The transport returns a successful response after the loop has stopped.
			<-r.Context().Done()
			time.Sleep(time.Second)
			return &http.Response{StatusCode: http.StatusOK, Body: lateBody}, nil
		})
		req := modernReq(t, "subscriptions/listen", []byte(listenParams))
		rr := httptest.NewRecorder()
		time.AfterFunc(time.Second, cancel)
		_, err := m.handleSubscriptionsListen(ctx, rr, newModernRequest(req.Method).WithContext(ctx), req, "test-route", nil)
		require.NoError(t, err)
		require.Empty(t, rr.Body.String())
		_, err = writer.Write([]byte("late"))
		require.ErrorIs(t, err, io.ErrClosedPipe)
	})
}

func TestHandleSubscriptionsListen_PartialAckKeepsStreamOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*listenKeepAliveInterval)
		defer cancel()
		m := newTestMCPProxy()
		m.client.Transport = listenTransport(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get(internalapi.MCPBackendHeader) == "backend1" {
				return stalledListen(r, listenAck+listenChange)
			}
			time.Sleep(listenKeepAliveInterval + time.Second)
			return stalledListen(r, listenAck+strings.Repeat(listenChange, 9))
		})
		rr := httptest.NewRecorder()
		req := modernReq(t, "subscriptions/listen", []byte(listenParams))
		_, err := m.handleSubscriptionsListen(ctx, rr, newModernRequest(req.Method).WithContext(ctx), req, "test-route", nil)
		require.NoError(t, err)
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		body := rr.Body.String()
		require.Equal(t, 1, strings.Count(body, "notifications/subscriptions/acknowledged"))
		require.Equal(t, 10, strings.Count(body, "notifications/tools/list_changed"))
		require.Contains(t, body, ": keep-alive")
		require.NotContains(t, body, "complete")
	})
}

func TestHandleSubscriptionsListen_LargeRejection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestMCPProxy()
		m.client.Transport = listenTransport(func(r *http.Request) (*http.Response, error) {
			resp, err := stalledListen(r, strings.Repeat("x", (512<<10)+1))
			resp.StatusCode = http.StatusBadRequest
			return resp, err
		})
		rr := httptest.NewRecorder()
		ctx, cancel := context.WithTimeout(t.Context(), 2*listenKeepAliveInterval)
		defer cancel()
		req := modernReq(t, "subscriptions/listen", []byte(listenParams))
		start := time.Now()
		_, err := m.handleSubscriptionsListen(ctx, rr, newModernRequest(req.Method).WithContext(ctx), req, "test-route-another", nil)
		require.Error(t, err)
		require.Equal(t, http.StatusBadGateway, rr.Code)
		require.Zero(t, time.Since(start))
	})
}

func TestHandleSubscriptionsListen_RejectionBeforeEOF(t *testing.T) {
	const rejected = `data: {"jsonrpc":"2.0","id":"1","error":{"code":-32602,"message":"denied","data":{"scope":"events"}}}` + "\n\n"
	for _, tt := range []struct {
		name, second string
		status       int
	}{
		{"all rejected", rejected, http.StatusOK},
		{"open still pending", "", http.StatusGatewayTimeout},
		{"one stream still silent", ": keep-alive\n\n", http.StatusGatewayTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newTestMCPProxy()
				m.client.Transport = listenTransport(func(r *http.Request) (*http.Response, error) {
					if r.Header.Get(internalapi.MCPBackendHeader) == "backend1" {
						return stalledListen(r, rejected)
					}
					return stalledListen(r, tt.second)
				})
				ctx, cancel := context.WithTimeout(t.Context(), 3*listenKeepAliveInterval)
				defer cancel()
				req := modernReq(t, "subscriptions/listen", []byte(listenParams))
				rr := httptest.NewRecorder()
				_, err := m.handleSubscriptionsListen(ctx, rr, newModernRequest(req.Method).WithContext(ctx), req, "test-route", nil)
				require.Error(t, err)
				require.NoError(t, ctx.Err())
				require.Equal(t, tt.status, rr.Code)
				if tt.status == http.StatusOK {
					require.JSONEq(t, `{"jsonrpc":"2.0","id":"1","error":{"code":-32602,"message":"denied","data":{"scope":"events"}}}`, rr.Body.String())
				} else {
					require.Contains(t, rr.Body.String(), `"code":-32603`)
				}
			})
		})
	}
}
