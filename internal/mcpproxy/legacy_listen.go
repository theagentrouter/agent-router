// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Use the capabilities of this dedicated session. Cached discovery and
// ordinary RPC leases may belong to different callers or generations.
func (b *legacyListener) open(m *mcpRequestContext, g *legacyListenGroup) error {
	s, err := m.openSubscription(g.ctx, b.access, "")
	if err != nil {
		return err
	}
	// A sessionless backend cannot correlate a GET. Ignore it for list
	// fan-out, but fail setup if the client explicitly targeted its URI.
	if s.lease.entry.session.id == "" {
		defer s.release()
		if len(b.filter.ResourceSubscriptions) != 0 {
			return errSessionUnavailable
		}
		return s.check()
	}
	f := &b.filter
	narrowLegacyNotifications(f, s.lease.capabilities())
	if !wantsLists(f) && len(f.ResourceSubscriptions) == 0 {
		defer s.release()
		return s.check()
	}
	b.stream = s
	b.stop = context.AfterFunc(s.ctx, func() { g.cancel(context.Cause(s.ctx)) })
	body, err := b.get()
	if err != nil {
		return err
	}

	// Drain the GET before sending subscribe so that a ping can be served
	// while a POST is pending. Nothing reaches the client before the ack.
	g.readers.Go(func() {
		readErr := b.read(g, body, m.discovery)
		body.Close()
		if readErr != nil {
			s.cancel(readErr)
			g.cancel(readErr)
			return
		}
		s.finish()
		g.ready <- b
	})
	budget := int64(maxLegacyResponse)
	for _, uri := range f.ResourceSubscriptions {
		if err = b.subscribe(uri, &budget, g, m.discovery); err != nil {
			return err
		}
	}
	return s.check()
}

func narrowLegacyNotifications(f *mcp.NotificationSubscriptions, caps *mcp.ServerCapabilities) {
	f.ToolsListChanged = f.ToolsListChanged && caps.Tools != nil && caps.Tools.ListChanged
	f.PromptsListChanged = f.PromptsListChanged && caps.Prompts != nil && caps.Prompts.ListChanged
	f.ResourcesListChanged = f.ResourcesListChanged && caps.Resources != nil && caps.Resources.ListChanged
	if caps.Resources == nil || !caps.Resources.Subscribe {
		f.ResourceSubscriptions = nil
	}
}

func (b *legacyListener) get() (io.ReadCloser, error) {
	s := b.stream
	r, rt, err := s.lease.prepare(s.ctx, b.access, nil)
	if err != nil {
		return nil, err
	}
	r.Method = http.MethodGet
	r.Body = nil
	r.Header.Del("Content-Type")
	r.Header.Set("Accept", "text/event-stream")
	if bound, ok := rt.(*boundTransport); ok {
		get := *bound
		get.listen = true
		rt = &get
	}
	resp, err := rt.RoundTrip(r)
	if err != nil {
		return nil, errLegacyOperation
	}
	media, _, parseErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	// A legacy gateway may echo this session on its 202 GET stream.
	// Never accept a replacement ID or an ambiguous binding.
	ids := resp.Header.Values(sessionIDHeader)
	if (resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted) || parseErr != nil || media != "text/event-stream" ||
		len(resp.Header.Values("Content-Type")) != 1 || len(ids) > 1 || (len(ids) == 1 && ids[0] != s.lease.entry.session.id) {
		resp.Body.Close()
		return nil, errLegacyOperation
	}
	return resp.Body, nil
}

func (b *legacyListener) subscribe(uri string, budget *int64, g *legacyListenGroup, discovery *discoveryCache) error {
	s := b.stream
	l := s.lease
	params, err := json.Marshal(map[string]string{"uri": uri})
	if err != nil {
		return err
	}
	msg := &jsonrpc.Request{ID: mustJSONRPCRequestID(), Method: "resources/subscribe", Params: params}
	body, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return err
	}
	// The GET owns the lease's long-lived exchange. A second prepare
	// would cancel that exchange. These serial POSTs use the same binding.
	r, rt, err := l.pool.request(s.ctx, &l.entry.key, b.access, &l.entry.session, body)
	if err != nil {
		return err
	}
	if err = s.check(); err != nil {
		return err
	}
	_, err = l.runLegacyExchange(r, rt, b.access, msg, budget, func(_ *jsonrpc.Request, raw []byte) error {
		return b.event(g, raw, discovery)
	})
	return err
}

func (b *legacyListener) pong(id json.RawMessage) error {
	if _, err := exactRPCID(id); err != nil {
		return errLegacyOperation
	}
	raw, err := encodeJSONRPCResultWithID(id, json.RawMessage(emptyJSONRPCMessage))
	if err != nil {
		return err
	}
	s := b.stream
	l := s.lease
	ctx, cancel := context.WithTimeout(s.ctx, listenIOTimeout)
	defer cancel()
	session := l.entry.session
	resp, err := l.pool.sessionPost(ctx, &l.entry.key, b.access, &session, raw)
	if err != nil {
		return err
	}
	return checkSessionAck(resp)
}

func (b *legacyListener) read(g *legacyListenGroup, body io.Reader, discovery *discoveryCache) error {
	events := newSessionEvents(body)
	for {
		if err := b.stream.check(); err != nil {
			return err
		}
		data, err := events.next(maxStreamEventBytes)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(data) == 0 {
			continue
		}
		if err = b.event(g, data, discovery); err != nil {
			return err
		}
	}
}

// Construct fresh notifications: never copy an upstream SSE ID, extension,
// client metadata, request ID or unrequested resource into the response.
func (b *legacyListener) event(g *legacyListenGroup, data []byte, discovery *discoveryCache) error {
	if len(data) > maxStreamEventBytes {
		return errSubscriptionEvent
	}
	var msg struct {
		Version string          `json:"jsonrpc"`
		Method  string          `json:"method"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
		Params  json.RawMessage `json:"params"`
	}
	if json.Unmarshal(data, &msg) != nil || msg.Version != "2.0" || msg.Method == "" || msg.Result != nil || msg.Error != nil {
		return errSubscriptionEvent
	}
	if msg.ID != nil {
		if msg.Method != "ping" {
			return errSubscriptionEvent
		}
		return b.pong(msg.ID)
	}
	target := b.access.target
	var uri string
	var allowed bool
	switch msg.Method {
	case "notifications/tools/list_changed":
		allowed = b.filter.ToolsListChanged
	case "notifications/prompts/list_changed":
		allowed = b.filter.PromptsListChanged
	case "notifications/resources/list_changed":
		allowed = b.filter.ResourcesListChanged
	case "notifications/resources/updated":
		var params struct {
			URI string `json:"uri"`
		}
		if json.Unmarshal(msg.Params, &params) != nil || params.URI == "" {
			return errSubscriptionEvent
		}
		allowed = slices.Contains(b.filter.ResourceSubscriptions, params.URI)
		uri = downstreamResourceURI(params.URI, target.backend)
	default:
		return nil
	}
	if uri == "" && discovery != nil {
		discovery.invalidate(target.route, target.backend)
	}
	if !allowed {
		return nil
	}
	event, err := g.notification(msg.Method, uri, nil)
	if err != nil {
		return err
	}
	return b.queue(g, event)
}

// A backend can report a current value for every subscribe before the
// client sees its acknowledgement. Keep the byte budget of one normal
// queue but allow up to one initial update per URI plus the normal burst.
func (b *legacyListener) queue(g *legacyListenGroup, event []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.live {
		if err := b.stream.check(); err != nil {
			return err
		}
		if len(b.early) >= maxListenResources+maxStreamEvents || b.earlyBytes+len(event) > maxStreamEvents*maxStreamEventBytes {
			return errSessionOverload
		}
		b.early = append(b.early, event)
		b.earlyBytes += len(event)
		return nil
	}
	if err := b.stream.enqueue(event); err != nil {
		return err
	}
	g.ready <- b
	return nil
}

// Switch producers atomically. A single writer drains the initial batch
// before consuming any of the live queues. Never hold mu over HTTP I/O.
func (b *legacyListener) activate(send func([]byte) error) error {
	b.mu.Lock()
	pending := b.early
	b.early = nil
	b.live = true
	b.mu.Unlock()
	for _, event := range pending {
		if err := b.stream.check(); err != nil {
			return err
		}
		if err := send(event); err != nil {
			return err
		}
	}
	return nil
}
