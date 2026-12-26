// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// One writer owns the legacy GET. Readers hand off one bounded event at a
// time. Serialize URI changes with delivery so an unsubscribe cannot be
// followed by a queued event from a previous subscription to the same URI.
type modernGET struct {
	ctx     context.Context
	changes chan *resourceChange
	events  chan modernEvent
	live    chan struct{}
	readers sync.WaitGroup
	active  map[*modernListener]*modernInterest
}

type modernInterest struct {
	uri     string // downstream URI, empty for a list listener
	reply   chan error
	stop    func() bool
	removed bool
}

type resourceChange struct {
	ctx       context.Context
	access    *sessionAccess
	full, uri string
	subscribe bool
	reply     chan error
}

type modernEvent struct {
	source *modernListener
	data   []byte
	end    bool
	err    error
}

var errListenConflict = errors.New("session already has a notification stream")

func (m *mcpRequestContext) serveModernGET(w http.ResponseWriter, r *http.Request, s *session) {
	if !acceptsCallbacks(r.Header) {
		http.Error(w, "expected text/event-stream", http.StatusNotAcceptable)
		return
	}
	if len(r.Header.Values(sessionIDHeader)) != 1 || len(r.Header.Values(lastEventIDHeader)) != 0 {
		http.Error(w, "invalid or resumable session stream", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	g := &modernGET{ctx: ctx, live: make(chan struct{}), changes: make(chan *resourceChange), events: make(chan modernEvent), active: make(map[*modernListener]*modernInterest)}
	defer func() {
		cancel()
		g.readers.Wait()
		for b, interest := range g.active {
			if interest.stop != nil {
				interest.stop()
			}
			b.stream.release()
		}
	}()
	m.callbackRoute = m.routes[s.route].subscriptionRoute
	if err := g.start(m, s); err != nil {
		switch {
		case errors.Is(err, errSessionDenied):
			http.Error(w, "access denied", http.StatusForbidden)
		case errors.Is(err, errListenConflict):
			http.Error(w, "notification stream already open", http.StatusConflict)
		case errors.Is(err, errSessionOverload):
			http.Error(w, "subscription limit reached", http.StatusTooManyRequests)
		default:
			http.Error(w, "upstream subscription unavailable", http.StatusBadGateway)
		}
		return
	}
	w.Header().Set(sessionIDHeader, string(s.id))
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	if writeListenEvent(ctx, w, nil) != nil {
		return
	}
	close(g.live)
	tick := time.NewTicker(listenKeepAliveInterval)
	defer tick.Stop()
	for len(g.active) > 0 {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if writeListenEvent(ctx, w, nil) != nil {
				return
			}
		case c := <-g.changes:
			g.change(m, s, c)
		case e := <-g.events:
			if err := g.deliver(w, e); err != nil {
				return
			}
		}
	}
}

// Only use backends from this encrypted session that pass today's selector
// and policy. GET has no request params, so additionally gate each list
// notification by the corresponding list method.
func (g *modernGET) start(m *mcpRequestContext, s *session) error {
	cfg := m.routes[s.route]
	for name, entry := range s.perBackendSessions {
		caps := entry.capabilities
		if caps == nil {
			continue
		}
		a, err := m.translatedBackendAccess(s, name)
		if err != nil {
			continue
		}
		allowed := func(method string, p mcp.Params) bool {
			ok, _ := m.authorizeMethod(cfg, method, name, p)
			return ok
		}
		filter := mcp.NotificationSubscriptions{
			ToolsListChanged:     caps.Tools != nil && caps.Tools.ListChanged && allowed("tools/list", &mcp.ListToolsParams{}),
			PromptsListChanged:   caps.Prompts != nil && caps.Prompts.ListChanged && allowed("prompts/list", &mcp.ListPromptsParams{}),
			ResourcesListChanged: caps.Resources != nil && caps.Resources.ListChanged && allowed("resources/list", &mcp.ListResourcesParams{}),
		}
		// A URI-specific policy can deny the list filter while allowing a
		// later subscription. Only reserve a local registration when the
		// HTTP GET itself is allowed. No URI is authorized at this stage.
		if !wantsLists(&filter) || !allowed("subscriptions/listen", &mcp.SubscriptionsListenParams{Notifications: &filter}) {
			if caps.Resources == nil || !caps.Resources.Subscribe || !allowed("", nil) {
				continue
			}
			filter = mcp.NotificationSubscriptions{}
		}
		stream, err := m.reserveSubscription(g.ctx, a, string(s.id), !wantsLists(&filter))
		if err != nil {
			return err
		}
		b := &modernListener{stream: stream, filter: filter}
		g.active[b] = &modernInterest{}
	}
	if len(g.active) == 0 {
		return errSessionDenied
	}
	if err := g.register(m.sessions); err != nil {
		return err
	}
	for b := range g.active {
		resources := s.perBackendSessions[b.stream.owner.key.backend].capabilities.Resources
		g.launch(m, b, resources != nil && resources.Subscribe)
	}
	// No data events or partial HTTP success until every backend has acked.
	for range len(g.active) {
		select {
		case <-g.ctx.Done():
			return g.ctx.Err()
		case e := <-g.events:
			if e.end {
				return e.err
			}
		}
	}
	for b := range g.active {
		if err := b.stream.check(); err != nil {
			return err
		}
	}
	return nil
}

func wantsLists(f *mcp.NotificationSubscriptions) bool {
	return f.ToolsListChanged || f.ResourcesListChanged || f.PromptsListChanged
}

func (g *modernGET) register(p *upstreamSessionPool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for b := range g.active {
		if err := b.stream.check(); err != nil {
			return err
		}
		for other := range p.subscriptions {
			if other.get != nil && other.owner.clientSession == b.stream.owner.clientSession {
				return errListenConflict
			}
		}
	}
	for b := range g.active {
		b.stream.get = g
	}
	return nil
}

func (g *modernGET) launch(m *mcpRequestContext, b *modernListener, resources bool) {
	g.readers.Go(func() {
		err := g.read(m, b, resources)
		select {
		case g.events <- modernEvent{source: b, end: true, err: err}:
		case <-g.ctx.Done():
		}
	})
}

func (g *modernGET) read(m *mcpRequestContext, b *modernListener, resources bool) error {
	s := b.stream
	if wantsLists(&b.filter) || len(b.filter.ResourceSubscriptions) > 0 {
		timer := time.AfterFunc(legacyCatalogTimeout, func() { s.cancel(context.DeadlineExceeded) })
		defer timer.Stop()
		resp, err := b.request(m)
		if err != nil {
			return errSessionUnavailable
		}
		if err = b.acknowledge(resp); err != nil || !timer.Stop() {
			resp.Body.Close()
			return errSubscriptionEvent
		}
		if wantsLists(&b.filter) || len(b.filter.ResourceSubscriptions) > 0 {
			defer resp.Body.Close()
		} else {
			resp.Body.Close()
			b.events = nil
			if resources {
				if err = s.park(); err != nil {
					return err
				}
			}
		}
	}
	select {
	case g.events <- modernEvent{source: b}:
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	}
	select {
	case <-g.live:
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	}
	if !wantsLists(&b.filter) && len(b.filter.ResourceSubscriptions) == 0 {
		// A resource-only backend can still accept a subsequent URI POST.
		if !resources {
			return io.EOF
		}
		<-s.ctx.Done()
		return context.Cause(s.ctx)
	}
	for {
		msg, err := b.next()
		if err != nil {
			return err
		}
		data, err := b.notification(msg, m.discovery)
		if err != nil {
			return err
		}
		if data == nil {
			continue
		}
		select {
		case g.events <- modernEvent{source: b, data: data}:
		case <-s.ctx.Done():
			return context.Cause(s.ctx)
		}
	}
}

func (g *modernGET) deliver(w http.ResponseWriter, e modernEvent) error {
	b := e.source
	interest := g.active[b]
	if e.end {
		delete(g.active, b)
		defer b.stream.release()
		if interest.reply != nil {
			interest.stop()
			interest.reply <- errSessionUnavailable
			return nil
		}
		// Legacy GET has no per-URI end marker. Let the client reconnect
		// if a backend ends a resource subscription it still expects.
		if interest.removed || (interest.uri == "" && errors.Is(e.err, io.EOF)) {
			return nil
		}
		return e.err
	}
	if interest.removed {
		return nil
	}
	if interest.reply != nil {
		if !interest.stop() || b.stream.check() != nil {
			b.stream.cancel(context.Canceled)
			interest.removed = true
			interest.reply <- errSessionUnavailable
		} else {
			interest.reply <- nil
		}
		interest.reply, interest.stop = nil, nil
		return nil
	}
	if err := b.stream.check(); err != nil {
		return err
	}
	return writeListenEvent(b.stream.ctx, w, e.data)
}

// Changes must arrive on the replica holding the GET. Match all forwarded
// credentials, the authenticated owner, session, backend and route revision.
func (m *mcpRequestContext) changeModernSubscription(ctx context.Context, w http.ResponseWriter, s *session, req *jsonrpc.Request, full, name, uri string, caps *mcp.ServerCapabilities) error {
	f := &mcp.NotificationSubscriptions{ResourceSubscriptions: []string{full}}
	// Preflight the escaped URI and the gateway UUID at their wire sizes.
	probe, _ := json.Marshal(mustJSONRPCRequestID().Raw())
	if len(m.requestHeaders.Values(sessionIDHeader)) != 1 || !validListenFilter(probe, f) {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid subscription", req.ID)
		return errSubscriptionEvent
	}
	// Check the generated listen operation as well as the original POST.
	// Use the namespaced URI for policy and the bare URI only on the wire.
	if req.Method == "resources/subscribe" {
		policy := m.newMethodAuthorizationRequest("subscriptions/listen", name, &mcp.SubscriptionsListenParams{Notifications: f})
		policy.clientParams = nil
		if ok, _ := m.authorizeRequest(m.routes[s.route].authorization, policy); !ok {
			onRequestError(w, http.StatusForbidden, errCodeInvalidRequest, "access denied", req.ID)
			return errAuthorizationDenied
		}
	}
	a, err := m.translatedBackendAccess(s, name)
	if err != nil || caps == nil || caps.Resources == nil || !caps.Resources.Subscribe {
		onRequestError(w, http.StatusForbidden, errCodeInvalidRequest, "access denied", req.ID)
		return errSessionDenied
	}
	owner, err := m.subscriptionOwner(a, string(s.id))
	if err != nil {
		onRequestError(w, http.StatusForbidden, errCodeInvalidRequest, "access denied", req.ID)
		return err
	}
	g := owner.activeGET()
	if g == nil {
		onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "no matching notification stream", req.ID)
		return errSessionUnavailable
	}
	changeCtx := ctx
	if req.Method == "resources/subscribe" {
		cw, ok := w.(*callbackWriter)
		if !ok {
			return errSubscriptionEvent
		}
		id, idErr := exactRPCID(cw.id)
		if idErr != nil {
			return idErr
		}
		var cancel context.CancelFunc
		changeCtx, cancel = context.WithCancel(ctx)
		defer cancel()
		key := legacyCallID{owner.clientSession, sha256.Sum256(id)}
		release, reserveErr := owner.pool.reserveLegacyID(key, &pendingListen{owner.key, cancel})
		if reserveErr != nil {
			onRequestError(w, http.StatusOK, errCodeInvalidParams, "cannot reserve subscription ID", req.ID)
			return reserveErr
		}
		defer release()
	}
	c := &resourceChange{ctx: changeCtx, access: a, full: full, uri: uri, subscribe: req.Method == "resources/subscribe", reply: make(chan error, 1)}
	select {
	case g.changes <- c:
		select {
		case err = <-c.reply:
		case <-ctx.Done():
			err = ctx.Err()
		case <-g.ctx.Done():
			err = errSessionUnavailable
		}
	case <-changeCtx.Done():
		err = changeCtx.Err()
	case <-g.ctx.Done():
		err = errSessionUnavailable
	}
	if err != nil {
		onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "subscription unavailable", req.ID)
		return err
	}
	return writeTranslatedResult(w, s, req.ID, struct{}{})
}

func (o *translationOwner) activeGET() *modernGET {
	p := o.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	for stream := range p.subscriptions {
		if stream.get != nil && stream.owner.clientSession == o.clientSession && stream.owner.key == o.key && stream.check() == nil {
			return stream.get
		}
	}
	return nil
}

func (g *modernGET) change(m *mcpRequestContext, s *session, c *resourceChange) {
	if c.ctx.Err() != nil {
		c.reply <- c.ctx.Err()
		return
	}
	var anchor *translatedSubscription
	for b, interest := range g.active {
		if interest.removed || b.stream.owner.key.backend != c.access.target.backend {
			continue
		}
		if interest.uri == "" && b.stream.check() == nil {
			anchor = b.stream
		}
		if interest.uri != c.full {
			continue
		}
		switch {
		case !c.subscribe:
			interest.removed = true
			b.stream.cancel(context.Canceled)
			c.reply <- nil
		case interest.reply != nil || b.stream.check() != nil:
			c.reply <- errSessionUnavailable
		default:
			c.reply <- nil
		}
		return
	}
	if anchor == nil {
		c.reply <- errSessionUnavailable
		return
	}
	if !c.subscribe {
		c.reply <- nil
		return
	}
	stream, err := m.openSubscription(g.ctx, c.access, string(s.id))
	if err != nil {
		c.reply <- err
		return
	}
	// An existing URI can outlive a graceful end of the list stream.
	// Keep it addressable for unsubscribe and duplicate-GET detection.
	m.sessions.mu.Lock()
	stream.get = g
	m.sessions.mu.Unlock()
	b := &modernListener{stream: stream, filter: mcp.NotificationSubscriptions{ResourceSubscriptions: []string{c.uri}}}
	stopCancel := context.AfterFunc(c.ctx, func() { stream.cancel(context.Canceled) })
	stop := func() bool { return stopCancel() && c.ctx.Err() == nil }
	g.active[b] = &modernInterest{uri: c.full, reply: c.reply, stop: stop}
	g.launch(m, b, false)
}

// Share the legacy request ID namespace with callbacks. Cancellation must
// recheck the caller and cannot target a replacement using the same ID.
type pendingListen struct {
	key    sessionKey
	cancel context.CancelFunc
}

func (m *mcpRequestContext) cancelPendingListen(s *session, id []byte) {
	key := legacyCallID{sha256.Sum256([]byte(s.id)), sha256.Sum256(id)}
	p := m.sessions
	p.mu.Lock()
	pending := p.legacyCalls[key]
	p.mu.Unlock()
	if pending == nil {
		return
	}
	a, err := m.translatedBackendAccess(s, pending.key.backend)
	if err != nil {
		return
	}
	owner, err := m.subscriptionOwner(a, string(s.id))
	if err == nil && owner.key == pending.key {
		pending.cancel()
	}
}
