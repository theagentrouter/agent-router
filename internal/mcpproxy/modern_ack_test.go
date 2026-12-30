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
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestSubscriptionFanout_RejectedFilters(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "all settled"
		if partial {
			name = "partial at deadline"
		}
		t.Run(name, func(t *testing.T) {
			f := newSubscriptionFanout()
			f.track("a")
			f.track("b")
			f.track("c")
			if partial {
				f.track("silent")
			}
			f.recordAck("a", json.RawMessage(`{"notifications":{"toolsListChanged":true,"resourcesListChanged":true,"promptsListChanged":true,"resourceSubscriptions":["ui://a/old"]}}`))
			f.recordAck("b", json.RawMessage(`{"notifications":{"promptsListChanged":true,"resourceSubscriptions":["ui://b/z","ui://b/a","ui://b/z"]}}`))
			f.reject("a", json.RawMessage(`{"code":-32602,"message":"withdrawn"}`), false)
			_, ready := f.takeMergedAckIfReady()
			require.False(t, ready)
			f.recordAck("c", json.RawMessage(`{"notifications":{"resourceSubscriptions":["ui://c/x"]}}`))
			got, ok := f.takeMergedAckIfReady()
			if partial {
				require.False(t, ok)
				got, ok = f.takeMergedAckFromArrivals()
			}
			require.True(t, ok)
			data, err := json.Marshal(got)
			require.NoError(t, err)
			require.JSONEq(t, `{"notifications":{"promptsListChanged":true,"resourceSubscriptions":["ui://b/a","ui://b/z","ui://c/x"]}}`, string(data))
			f.recordAck("a", json.RawMessage(`{"notifications":{"toolsListChanged":true}}`))
			_, ok = f.takeMergedAckFromArrivals()
			require.False(t, ok)
		})
	}
}

func TestSubscriptionFanout_ReacknowledgementStartsFresh(t *testing.T) {
	f := newSubscriptionFanout()
	f.track("a")
	f.recordAck("a", json.RawMessage(`{"notifications":{"resourcesListChanged":true,"resourceSubscriptions":["ui://a/old"]}}`))
	f.reject("a", json.RawMessage(`{"code":-32602,"message":"withdrawn"}`), false)
	_, ok := f.takeMergedAckFromArrivals()
	require.False(t, ok)
	require.True(t, f.allEstablishedRejected(1))
	f.recordAck("a", json.RawMessage(`{"notifications":{"toolsListChanged":true}}`))
	// The first acknowledgement after rejection wins over duplicates.
	f.recordAck("a", json.RawMessage(`{"notifications":{"promptsListChanged":true}}`))
	got, ok := f.takeMergedAckIfReady()
	require.True(t, ok)
	data, err := json.Marshal(got)
	require.NoError(t, err)
	require.JSONEq(t, `{"notifications":{"toolsListChanged":true,"resourceSubscriptions":[]}}`, string(data))
}

type ackTransport func(*http.Request) (*http.Response, error)

func (tr ackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	_ = req.Body.Close()
	return tr(req)
}

func TestHandleSubscriptionsListen_QueuedWithdrawal(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("reack=%t", retry), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newTestMCPProxy()
				m.client.Transport = ackTransport(func(r *http.Request) (*http.Response, error) {
					var data string
					if r.Header.Get(internalapi.MCPBackendHeader) == "backend1" {
						data = `data: {"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{"toolsListChanged":true,"promptsListChanged":true,"resourcesListChanged":true,"resourceSubscriptions":["file:///watch"]}}}

data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"source":"withdrawn"}}

data: {"jsonrpc":"2.0","method":"notifications/prompts/list_changed","params":{"source":"withdrawn"}}

data: {"jsonrpc":"2.0","method":"notifications/resources/list_changed","params":{"source":"withdrawn"}}

data: {"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"file:///watch"}}

data: {"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"1","reason":"stopped"}}
data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"source":"withdrawn"}}
data: {"jsonrpc":"2.0","id":"1","error":{"code":-32602,"message":"denied"}}

`
						if retry {
							data += `data: {"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{"toolsListChanged":true}}}

data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{"source":"renewed"}}

`
						}
					} else {
						// Allow the first stream to queue changes and reject before
						// the second stream completes the gateway acknowledgement.
						time.Sleep(time.Second)
						data = `data: {"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{"promptsListChanged":true}}}

data: {"jsonrpc":"2.0","method":"notifications/prompts/list_changed","params":{"source":"active"}}

`
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data)), Request: r}, nil
				})
				uri := downstreamResourceURI("file:///watch", "backend1")
				params := fmt.Sprintf(`{"notifications":{"toolsListChanged":true,"promptsListChanged":true,"resourcesListChanged":true,"resourceSubscriptions":[%q]}}`, uri)
				req := modernReq(t, "subscriptions/listen", []byte(params))
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				rr := httptest.NewRecorder()
				_, err := m.handleSubscriptionsListen(ctx, rr, newModernRequest(req.Method).WithContext(ctx), req, "test-route", nil)
				require.NoError(t, err)
				require.NoError(t, ctx.Err())
				require.Equal(t, http.StatusOK, rr.Code)
				body := rr.Body.String()
				const ack = "notifications/subscriptions/acknowledged"
				require.Equal(t, 1, strings.Count(body, ack))
				require.NotContains(t, body, "withdrawn")
				require.NotContains(t, body, uri)
				require.NotContains(t, body, "notifications/resources/updated")
				require.NotContains(t, body, "resourcesListChanged")
				require.Contains(t, body, `"promptsListChanged":true`)
				require.Contains(t, body, `"source":"active"`)
				require.Equal(t, retry, strings.Contains(body, `"toolsListChanged":true`))
				require.Equal(t, retry, strings.Contains(body, `"source":"renewed"`))
				require.Greater(t, strings.Index(body, "notifications/cancelled"), strings.Index(body, ack))
				require.Contains(t, body, `"resultType":"complete"`)
			})
		})
	}
}
