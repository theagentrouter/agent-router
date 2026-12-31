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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
)

func TestTranslatedCatalogAggregateLimit(t *testing.T) {
	const size = maxCatalogItems
	page := func(n int) string {
		return strings.TrimSuffix(strings.Repeat(`{"name":"item"},`, n), ",")
	}
	t.Run("legacy backends", func(t *testing.T) {
		for _, extra := range []int{0, 1} {
			peer := func(n int) sessionBinding {
				_, bind := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, seq int32) {
					var cursor string
					count := 1
					if seq == 1 {
						cursor = `,"nextCursor":"more"`
						count = n - 1
					}
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"prompts":[%s]%s}}`, msg.ID, page(count), cursor)
				})
				return bind
			}
			_, h := modernToolGateway(t, legacyCatalogConfig(2), catalogBindings(peer(size/2), peer(size/2+extra)))
			w := modernToolRequest(t, h, "r", "prompts/list", "", "", "alice")
			if extra == 0 {
				require.Equal(t, http.StatusOK, w.Code)
				require.Equal(t, size, strings.Count(w.Body.String(), "__item"))
				continue
			}
			require.Equal(t, http.StatusInternalServerError, w.Code)
			require.Contains(t, w.Body.String(), "-32603")
			require.NotContains(t, w.Body.String(), "__item")
		}
	})
	t.Run("modern backends", func(t *testing.T) {
		route := translationRoute()
		route.Backends = append(route.Backends, filterapi.MCPBackend{Name: "c"})
		post := translatedTestSession(t, route, stubMetrics{}, func(_ http.ResponseWriter, msg translatedTestRequest) string {
			n := size / 2
			if msg.backend == "c" {
				n++
			}
			return `{"tools":[` + page(n) + `]}`
		})
		body := post(legacyList)
		require.Contains(t, body, "-32603")
		require.NotContains(t, body, "__item")
	})
}

func TestTranslatedCatalogSharedBudget(t *testing.T) {
	ctx, b := newCatalogBudget(t.Context())
	defer b.cancel(nil)
	b.bytes.Store(4)
	read := func(data string) ([]byte, error) {
		return io.ReadAll(catalogBody{io.NopCloser(strings.NewReader(data)), b})
	}
	for _, part := range []string{"123", "4", ""} {
		raw, err := read(part)
		require.NoError(t, err)
		require.Equal(t, part, string(raw))
	}
	require.NoError(t, ctx.Err())
	raw, err := read("5")
	require.Empty(t, raw)
	require.ErrorIs(t, err, errCatalogLimit)
	require.ErrorIs(t, context.Cause(ctx), errCatalogLimit)

	ctx, b = newCatalogBudget(t.Context())
	defer b.cancel(nil)
	b.items.Store(2)
	_, err = b.count([]byte(`{"#":-50}`))
	require.Error(t, err)
	n, err := b.count([]byte(` [{"name":"x,]","values":[1,2]},{}]`))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.NoError(t, ctx.Err())
	_, err = b.count([]byte(`[{}]`))
	require.ErrorIs(t, err, errCatalogLimit)
	require.ErrorIs(t, context.Cause(ctx), errCatalogLimit)
}

func TestTranslatedCatalogCancelsSibling(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	_, slow := legacyToolPeer(t, legacyCatalogCaps, func(_ http.ResponseWriter, r *http.Request, _ legacyTestMessage, _ int32) {
		close(started)
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(5 * time.Second):
			t.Error("sibling request was not cancelled")
		}
	})
	_, large := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Error("sibling request never started")
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"prompts":[%s{"name":"last"}]}}`,
			msg.ID, strings.Repeat(`{"name":"item"},`, maxCatalogItems))
	})
	_, h := modernToolGateway(t, legacyCatalogConfig(2), catalogBindings(slow, large))
	w := modernToolRequest(t, h, "r", "prompts/list", "", "", "alice")
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Contains(t, w.Body.String(), "-32603")
	select {
	case <-cancelled:
	default:
		t.Fatal("returned before sibling cancellation")
	}
}

func TestTranslatedCatalogDiscardedPageBudget(t *testing.T) {
	for _, cursor := range []string{`"x"`, `{}`} {
		for _, count := range []int{1, maxCatalogItems - 2, maxCatalogItems - 1} {
			t.Run(fmt.Sprintf("%s_%d", cursor, count), func(t *testing.T) {
				_, bad := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, n int32) {
					next, size := `"x"`, 1
					if n > 1 {
						next, size = cursor, count
					}
					list := strings.TrimSuffix(strings.Repeat(`{"name":"dropped"},`, size), ",")
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"prompts":[%s],"nextCursor":%s}}`, msg.ID, list, next)
				})
				_, valid := legacyToolPeer(t, legacyCatalogCaps, func(w http.ResponseWriter, _ *http.Request, msg legacyTestMessage, _ int32) {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"prompts":[{"name":"sibling"}]}}`, msg.ID)
				})
				_, h := modernToolGateway(t, legacyCatalogConfig(2), catalogBindings(bad, valid))
				w := modernToolRequest(t, h, "r", "prompts/list", "", "", "alice")
				// The first page and the successful sibling each contribute one item.
				if count+2 <= maxCatalogItems {
					require.Equal(t, 200, w.Code)
					require.Contains(t, w.Body.String(), "sibling")
					return
				}
				require.Equal(t, 500, w.Code)
				require.Contains(t, w.Body.String(), "-32603")
				require.NotContains(t, w.Body.String(), "sibling")
			})
		}
	}
}
