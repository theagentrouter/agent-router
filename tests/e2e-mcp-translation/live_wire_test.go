// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translation_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Use the wire for negative cases where a real SDK would hide the
// continuation, retry automatically or round a large JSON number.
type livePeer struct {
	addr    string
	client  *http.Client
	session string
}

type liveReply struct {
	ID     json.RawMessage `json:"id"`
	Result struct {
		ResultType    string `json:"resultType"`
		RequestState  string `json:"requestState"`
		InputRequests map[string]struct {
			Method string `json:"method"`
		} `json:"inputRequests"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (p livePeer) send(t *testing.T, method, id, fields string) *http.Response {
	t.Helper()
	verb, version, body := http.MethodPost, modern, ""
	if p.session != "" || method == "initialize" {
		version = legacy
	}
	if method == "" {
		verb = http.MethodGet
	} else {
		if version == modern {
			fields += `,"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"wire","version":"1"},"io.modelcontextprotocol/clientCapabilities":{"roots":{},"elicitation":{"form":{}},"sampling":{}}}`
		}
		body = fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":%q,"params":{%s}}`, id, method, fields)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, verb, p.addr, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if method != "initialize" {
		req.Header.Set("Mcp-Protocol-Version", version)
	}
	if p.session != "" {
		req.Header.Set("Mcp-Session-Id", p.session)
	}
	if version == modern {
		req.Header.Set("Mcp-Method", method)
		if method == "tools/call" {
			req.Header.Set("Mcp-Name", "legacy__check")
		}
	}
	resp, err := p.client.Do(req)
	require.NoError(t, err)
	return resp
}

func readReply(t *testing.T, resp *http.Response, status int, id string) liveReply {
	t.Helper()
	require.Equal(t, status, resp.StatusCode)
	var msg liveReply
	require.NoError(t, json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&msg))
	require.Equal(t, id, string(msg.ID))
	return msg
}

const roots = `{"roots":[{"uri":"file:///fixture"}]}`

func (p livePeer) call(t *testing.T, id, state, answer, next string) string {
	t.Helper()
	fields := `"name":"legacy__check","arguments":{}`
	if state != "" {
		fields += fmt.Sprintf(`,"requestState":%q,"inputResponses":{"input":%s}`, state, answer)
	}
	resp := p.send(t, "tools/call", id, fields)
	defer resp.Body.Close()
	if next == "reject" {
		msg := readReply(t, resp, http.StatusBadRequest, id)
		require.NotNil(t, msg.Error)
		require.Equal(t, -32602, msg.Error.Code)
		require.Equal(t, "invalid or expired MCP continuation", msg.Error.Message)
		return ""
	}
	require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	msg := readReply(t, resp, http.StatusOK, id)
	require.Nil(t, msg.Error)
	if next == "" {
		require.Equal(t, "complete", msg.Result.ResultType)
		return ""
	}
	require.Equal(t, "input_required", msg.Result.ResultType)
	require.Equal(t, next, msg.Result.InputRequests["input"].Method)
	require.NotEmpty(t, msg.Result.RequestState)
	return msg.Result.RequestState
}

func TestLiveCallbackOwner(t *testing.T) {
	endpoints := liveEndpoints(t)
	for i, ep := range endpoints {
		before := control(t, "")
		owner := livePeer{addr: ep + "/live-legacy", client: liveClient(t, "owner")}
		other := livePeer{addr: owner.addr, client: liveClient(t, "other")}
		peer := livePeer{addr: endpoints[1-i] + "/live-legacy", client: owner.client}
		state := owner.call(t, "1", "", "", "roots/list")
		peer.call(t, "2", state, roots, "reject")
		other.call(t, "3", state, roots, "reject")
		form := owner.call(t, "4", state, roots, "elicitation/create")
		owner.call(t, "5", state, roots, "reject")
		sample := owner.call(t, "6", form, `{"action":"accept","content":{"confirm":true}}`, "sampling/createMessage")
		owner.call(t, "7", sample, `{"model":"fixture","role":"assistant","content":{"type":"text","text":"sampled"}}`, "")
		after := control(t, "")
		require.Equal(t, 1, after.Calls-before.Calls)
		require.Equal(t, 1, after.Effects-before.Effects)
	}
}

type stream struct {
	body  io.ReadCloser
	lines *bufio.Scanner
	id    string
}

func newStream(t *testing.T, r *http.Response, id string) *stream {
	t.Helper()
	t.Cleanup(func() { r.Body.Close() })
	require.Equal(t, http.StatusOK, r.StatusCode)
	require.Contains(t, r.Header.Get("Content-Type"), "text/event-stream")
	return &stream{r.Body, bufio.NewScanner(r.Body), id}
}

func (s *stream) event(t *testing.T, want, uri string) {
	t.Helper()
	for s.lines.Scan() {
		data, ok := strings.CutPrefix(s.lines.Text(), "data:")
		if !ok {
			continue
		}
		var msg struct {
			Method string `json:"method"`
			Params struct {
				URI           string `json:"uri"`
				Notifications struct {
					ResourceSubscriptions []string `json:"resourceSubscriptions"`
				} `json:"notifications"`
				Meta map[string]json.RawMessage `json:"_meta"`
			} `json:"params"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &msg))
		require.Equal(t, want, msg.Method)
		require.Equal(t, s.id, string(msg.Params.Meta["io.modelcontextprotocol/subscriptionId"]))
		if want == "notifications/subscriptions/acknowledged" {
			require.Equal(t, []string{uri}, msg.Params.Notifications.ResourceSubscriptions)
		} else {
			require.Equal(t, uri, msg.Params.URI)
		}
		return
	}
	require.NoError(t, s.lines.Err())
	t.Fatalf("stream ended before %s", want)
}

func (p livePeer) change(t *testing.T, id, operation, failure string) {
	t.Helper()
	resp := p.send(t, "resources/"+operation, id, `"uri":"ui://modern/page"`)
	defer resp.Body.Close()
	msg := readReply(t, resp, http.StatusOK, id)
	if failure == "" {
		require.Nil(t, msg.Error)
		return
	}
	require.NotNil(t, msg.Error)
	require.Equal(t, -32603, msg.Error.Code)
	require.Equal(t, failure, msg.Error.Message)
}

func TestLiveLegacyGET(t *testing.T) {
	endpoints := liveEndpoints(t)
	for i, ep := range endpoints {
		owner := livePeer{addr: ep + "/live-modern", client: liveClient(t, "owner")}
		resp := owner.send(t, "initialize", "1", `"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"wire","version":"1"}`)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		owner.session = resp.Header.Get("Mcp-Session-Id")
		resp.Body.Close()
		require.NotEmpty(t, owner.session)
		const missing = "no matching notification stream"
		owner.change(t, "2", "subscribe", missing)
		get := owner.send(t, "", "", "")
		s := newStream(t, get, "")
		duplicate := owner.send(t, "", "", "")
		require.Equal(t, http.StatusConflict, duplicate.StatusCode)
		duplicate.Body.Close()
		peer := owner
		peer.addr = endpoints[1-i] + "/live-modern"
		peer.change(t, "3", "subscribe", missing)
		peer = owner
		peer.client = liveClient(t, "other")
		peer.change(t, "4", "subscribe", missing)

		before := control(t, "downgrade")
		owner.change(t, "5", "subscribe", "subscription unavailable")
		after := control(t, "restore")
		require.Equal(t, 1, after.Probes-before.Probes)
		require.Equal(t, before.Listens, after.Listens, "unexpected URI disclosure on downgrade")
		owner.change(t, "6", "subscribe", "")
		control(t, "update")
		s.event(t, "notifications/resources/updated", "ui://modern/page")
		owner.change(t, "7", "unsubscribe", "")
		require.NoError(t, get.Body.Close())
	}
}

func (p livePeer) listen(t *testing.T, id string, allowFull bool) *stream {
	t.Helper()
	resp := p.send(t, "subscriptions/listen", id, `"notifications":{"resourceSubscriptions":["ui://legacy/page"]}`)
	if allowFull && resp.StatusCode == http.StatusServiceUnavailable {
		defer resp.Body.Close()
		msg := readReply(t, resp, http.StatusServiceUnavailable, id)
		require.NotNil(t, msg.Error)
		require.Equal(t, "upstream session capacity temporarily unavailable", msg.Error.Message)
		return nil
	}
	s := newStream(t, resp, id)
	s.event(t, "notifications/subscriptions/acknowledged", "ui://legacy/page")
	return s
}

func TestLiveCapacity(t *testing.T) {
	for _, ep := range liveEndpoints(t) {
		p := livePeer{addr: ep + "/live-legacy", client: liveClient(t, "owner")}
		var active [4]*stream
		for i := range active {
			active[i] = p.listen(t, fmt.Sprint(9007199254740993+int64(i)), false)
		}
		require.Nil(t, p.listen(t, "9007199254740999", true))
		require.NoError(t, active[1].body.Close())
		deadline := time.Now().Add(5 * time.Second)
		for {
			active[1] = p.listen(t, "6", true)
			if active[1] != nil {
				break
			}
			require.True(t, time.Now().Before(deadline), "stream capacity not released")
			time.Sleep(100 * time.Millisecond)
		}
		control(t, "update")
		for _, s := range active {
			s.event(t, "notifications/resources/updated", "ui://legacy/page")
			require.NoError(t, s.body.Close())
		}
	}
}

// Publish the ready signal only after both replicas hold a real stream
// and an unanswered callback. The shell owns all cluster mutations.
func TestLivePending(t *testing.T) {
	ep := liveEndpoints(t)
	var states []string
	var active []*stream
	for _, addr := range ep {
		p := livePeer{addr: addr + "/live-legacy", client: liveClient(t, "owner")}
		states = append(states, p.call(t, "1", "", "", "roots/list"))
		active = append(active, p.listen(t, "2", false))
	}
	control(t, "update")
	for _, s := range active {
		s.event(t, "notifications/resources/updated", "ui://legacy/page")
	}
	require.Equal(t, len(active), control(t, "").Gets)
	dir := os.Getenv("MCP_TEST_LIVE")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pending"), []byte(strings.Join(states, "\n")), 0o600))
	require.NoError(t, os.Rename(filepath.Join(dir, "pending"), filepath.Join(dir, "ready")))
	if os.Getenv("MCP_TEST_RESTART") == "1" {
		return
	}
	for _, s := range active {
		for s.lines.Scan() {
			require.False(t, strings.HasPrefix(s.lines.Text(), "data:"), "late event")
		}
		require.NoError(t, s.lines.Err())
	}
	// The proxy may finish the HTTP response just before its upstream GET exits.
	deadline := time.Now().Add(5 * time.Second)
	for control(t, "").Gets != 0 {
		require.True(t, time.Now().Before(deadline), "upstream GET still running")
		time.Sleep(100 * time.Millisecond)
	}
}

func TestLiveRetired(t *testing.T) {
	ep := liveEndpoints(t)
	data, err := os.ReadFile(filepath.Join(os.Getenv("MCP_TEST_LIVE"), "ready"))
	require.NoError(t, err)
	states := strings.Split(string(data), "\n")
	require.Len(t, states, len(ep))
	before := control(t, "")
	for _, addr := range ep {
		p := livePeer{addr: addr + "/live-legacy", client: liveClient(t, "owner")}
		for _, state := range states {
			p.call(t, "3", state, roots, "reject")
		}
	}
	after := control(t, "")
	require.Equal(t, before.Calls, after.Calls)
	require.Equal(t, before.Effects, after.Effects)
}
