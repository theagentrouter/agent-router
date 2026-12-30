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
	switch method {
	case "":
		verb = http.MethodGet
	case "notifications/initialized":
		body = `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`
	default:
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

func (p livePeer) initialize(t *testing.T) livePeer {
	t.Helper()
	p.session = ""
	resp := p.send(t, "initialize", "1", `"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"wire","version":"1"}`)
	defer resp.Body.Close()
	msg := readReply(t, resp, http.StatusOK, "1")
	require.Nil(t, msg.Error)
	p.session = resp.Header.Get("Mcp-Session-Id")
	require.NotEmpty(t, p.session)
	ack := p.send(t, "notifications/initialized", "", "")
	defer ack.Body.Close()
	require.Equal(t, http.StatusAccepted, ack.StatusCode)
	return p
}

func TestLiveLegacyGET(t *testing.T) {
	endpoints := liveEndpoints(t)
	for i, ep := range endpoints {
		awaitStreams(t, 0, 0)
		owner := livePeer{addr: ep + "/live-modern", client: liveClient(t, "owner")}.initialize(t)
		const missing = "no matching notification stream"
		owner.change(t, "2", "subscribe", missing)
		get := owner.send(t, "", "", "")
		s := newStream(t, get, "")
		duplicate := owner.send(t, "", "", "")
		require.Equal(t, http.StatusConflict, duplicate.StatusCode)
		duplicate.Body.Close()
		awaitStreams(t, 0, 1)
		initial := control(t, "")
		otherSession := owner.initialize(t)
		require.NotEqual(t, owner.session, otherSession.session)
		otherSession.change(t, "2", "subscribe", missing)
		peer := owner
		peer.addr = endpoints[1-i] + "/live-modern"
		peer.change(t, "3", "subscribe", missing)
		peer = owner
		peer.client = liveClient(t, "other")
		peer.change(t, "4", "subscribe", missing)

		before := control(t, "downgrade")
		require.Equal(t, initial.Listens, before.Listens, "rejected changes opened an upstream listen")
		owner.change(t, "5", "subscribe", "subscription unavailable")
		after := control(t, "restore")
		require.Equal(t, 1, after.Probes-before.Probes)
		require.Equal(t, before.Listens, after.Listens, "unexpected URI disclosure on downgrade")
		owner.change(t, "6", "subscribe", "")
		control(t, "update")
		s.event(t, "notifications/resources/updated", "ui://modern/page")
		// The list stream stays open. Dropping only the URI stream must allow
		// a fresh upstream subscription on the same GET.
		awaitStreams(t, 0, 2)
		owner.change(t, "7", "unsubscribe", "")
		awaitStreams(t, 0, 1)
		owner.change(t, "8", "subscribe", "")
		require.Equal(t, 2, control(t, "update").Listens-after.Listens)
		s.event(t, "notifications/resources/updated", "ui://modern/page")
		owner.change(t, "9", "unsubscribe", "")
		awaitStreams(t, 0, 1)
		require.NoError(t, get.Body.Close())
		awaitStreams(t, 0, 0)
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
		awaitStreams(t, 0, 0)
		var active [4]*stream
		for i := range active {
			active[i] = p.listen(t, fmt.Sprint(9007199254740993+int64(i)), false)
		}
		require.Equal(t, len(active), control(t, "").Gets)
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
		awaitStreams(t, 0, 0)
	}
}

type pendingCalls struct {
	Started time.Time `json:"started"`
	States  []string  `json:"states"`
}

// Match the gateway continuation lifetime and the fixture's remote TTL.
// A rejection after this window cannot demonstrate retirement.
func (p pendingCalls) fresh(now time.Time) bool {
	age := now.Sub(p.Started)
	return age >= 0 && age < 2*time.Minute
}

// Publish the ready signal only after both replicas hold a real stream
// and an unanswered callback. The shell owns all cluster mutations.
func TestLivePending(t *testing.T) {
	ep := liveEndpoints(t)
	awaitStreams(t, 0, 0)
	require.Zero(t, control(t, "").Waiting)
	pending := pendingCalls{Started: time.Now()}
	var active []*stream
	for _, addr := range ep {
		p := livePeer{addr: addr + "/live-legacy", client: liveClient(t, "other")}
		pending.States = append(pending.States, p.call(t, "1", "", "", "roots/list"))
		active = append(active, p.listen(t, "2", false))
	}
	control(t, "update")
	for _, s := range active {
		s.event(t, "notifications/resources/updated", "ui://legacy/page")
	}
	c := control(t, "")
	require.Equal(t, len(ep), c.Gets)
	require.Equal(t, len(ep), c.Waiting, "callbacks must still be waiting for roots")
	data, err := json.Marshal(pending)
	require.NoError(t, err)
	dir := os.Getenv("MCP_TEST_LIVE")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pending"), data, 0o600))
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
	awaitStreams(t, 0, 0)
}

func TestLiveRetired(t *testing.T) {
	ep := liveEndpoints(t)
	data, err := os.ReadFile(filepath.Join(os.Getenv("MCP_TEST_LIVE"), "ready"))
	require.NoError(t, err)
	var pending pendingCalls
	require.NoError(t, json.Unmarshal(data, &pending))
	require.Len(t, pending.States, len(ep))
	before := control(t, "")
	for _, addr := range ep {
		p := livePeer{addr: addr + "/live-legacy", client: liveClient(t, "other")}
		for _, state := range pending.States {
			require.NotEmpty(t, state)
			p.call(t, "3", state, roots, "reject")
		}
	}
	after := control(t, "")
	require.True(t, pending.fresh(time.Now()), "callback lifetime elapsed before rejection could be verified")
	require.Equal(t, before.Calls, after.Calls)
	require.Equal(t, before.Effects, after.Effects)
}

func TestLiveCallbackLifetime(t *testing.T) {
	start := time.Now()
	p := pendingCalls{Started: start}
	require.False(t, p.fresh(start.Add(-time.Second)))
	require.True(t, p.fresh(start.Add(119*time.Second)))
	require.False(t, p.fresh(start.Add(120*time.Second)))
	require.False(t, pendingCalls{}.fresh(start))
}
