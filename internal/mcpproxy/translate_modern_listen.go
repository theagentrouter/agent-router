// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Each URI costs a separate legacy POST. Bound the work before opening
// any sessions, even for callers with a large HTTP request budget.
const maxListenResources = 64

// Do not retain a reader or the dedicated session indefinitely on blocked I/O.
const listenIOTimeout = 5 * time.Second

type legacyListener struct {
	access *sessionAccess
	filter mcp.NotificationSubscriptions // bare URIs for this backend only
	stream *translatedSubscription
	stop   func() bool

	// Both the GET and a subscribe POST may carry initial notifications.
	mu         sync.Mutex
	live       bool
	early      [][]byte
	earlyBytes int
}

// Validate the namespaced URIs before authorization. Reject other spellings
// of the same target so that policy, acknowledgement and delivery agree.
func validListenFilter(id json.RawMessage, f *mcp.NotificationSubscriptions) bool {
	if len(id) > maxStreamEventBytes || len(f.ResourceSubscriptions) > maxListenResources {
		return false
	}
	seen := make(map[string]bool)
	for _, full := range f.ResourceSubscriptions {
		name, uri, err := upstreamResourceURI(full)
		if err != nil || len(full) > maxStreamEventBytes || name == "" || seen[full] || downstreamResourceURI(uri, name) != full {
			return false
		}
		parsed, err := url.Parse(uri)
		if err != nil || !parsed.IsAbs() {
			return false
		}
		seen[full] = true
	}
	// The full acknowledgement contains the exact ID and every URI.
	// It bounds each possible rewritten update, including JSON escaping.
	probe := legacyListenGroup{id: id}
	ack, err := probe.notification("notifications/subscriptions/acknowledged", "", f)
	return err == nil && len(ack) <= maxStreamEventBytes
}

func (m *mcpRequestContext) listenLegacy(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route string, params *mcp.SubscriptionsListenParams) error {
	cw, ok := w.(*callbackWriter)
	if !ok || !validListenFilter(cw.id, params.Notifications) {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid subscription", req.ID)
		return errSubscriptionEvent
	}
	if !acceptsCallbacks(r.Header) {
		onRequestError(w, http.StatusNotAcceptable, errCodeInvalidRequest, "subscription requires text/event-stream", req.ID)
		return errSubscriptionEvent
	}
	cfg, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return err
	}
	intent, uris, err := partitionResourceSubscriptions(params.Notifications)
	if err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid subscription URI", req.ID)
		return err
	}
	for name := range uris {
		if _, err = lookupSelectedBackend(w, cfg, selected, name, req.ID); err != nil {
			return err
		}
		if !m.authorizeModernMethod(w, r, req, cfg, name, params) {
			return errAuthorizationDenied
		}
	}
	allowed := m.authorizedBackendFilter(cfg, req.Method, params)
	wantLists := intent.toolsListChanged || intent.promptsListChanged || intent.resourcesListChanged
	var targets []*legacyListener
	for name, backend := range selected {
		if len(uris[name]) == 0 && (!wantLists || !allowed(name)) {
			continue
		}
		access, accessErr := m.legacySessionAccess(route, backend)
		if accessErr != nil || !access.reusable() || access.expires.IsZero() {
			onRequestError(w, http.StatusForbidden, errCodeInvalidRequest, "access denied", req.ID)
			return errSessionDenied
		}
		f := *params.Notifications
		f.ResourceSubscriptions = uris[name]
		targets = append(targets, &legacyListener{access: access, filter: f})
	}
	return m.serveLegacyListeners(ctx, cw, req.ID, targets)
}

// On wide routes, a list filter can select far more backends than can
// actually emit those notifications. Probe only authorized list targets
// using the caller's bounded catalog pool. Explicit URIs remain mandatory.
// Never treat a failed probe as proof of an unsupported capability.
func (m *mcpRequestContext) selectLegacyListeners(ctx context.Context, targets []*legacyListener) ([]*legacyListener, error) {
	if len(targets) <= maxPrincipalStreams {
		return targets, nil
	}
	var selected []*legacyListener
	for _, b := range targets {
		if len(b.filter.ResourceSubscriptions) != 0 {
			selected = append(selected, b)
		}
	}
	if len(selected) > maxPrincipalStreams {
		return nil, errSessionOverload
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var mu sync.Mutex
	var wg sync.WaitGroup
	launch := m.catalogLauncher(targets[0].access.target.route, &wg)
	for _, b := range targets {
		if ctx.Err() != nil {
			break
		}
		if len(b.filter.ResourceSubscriptions) != 0 {
			continue
		}
		launch(func() {
			lease, err := m.acquireLegacySession(ctx, b.access)
			if err != nil {
				cancel(err)
				return
			}
			defer lease.release()
			if lease.entry.session.id == "" {
				return
			}
			narrowLegacyNotifications(&b.filter, lease.capabilities())
			if wantsLists(&b.filter) {
				mu.Lock()
				selected = append(selected, b)
				if len(selected) > maxPrincipalStreams {
					cancel(errSessionOverload)
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return selected, nil
}

// A marker corresponds to one buffered event or the final EOF. The events
// stay in their bounded per-backend queues until the HTTP writer takes them.
type legacyListenGroup struct {
	ctx     context.Context
	cancel  context.CancelCauseFunc
	id      json.RawMessage
	ready   chan *legacyListener
	readers sync.WaitGroup
}

func (m *mcpRequestContext) serveLegacyListeners(ctx context.Context, w *callbackWriter, id jsonrpc.ID, targets []*legacyListener) error {
	ctx, cancel := context.WithCancelCause(ctx)
	g := &legacyListenGroup{ctx: ctx, cancel: cancel, id: w.id, ready: make(chan *legacyListener, min(len(targets), maxPrincipalStreams)*(maxStreamEvents+1))}
	defer func() {
		cancel(context.Canceled)
		g.readers.Wait()
		for _, b := range targets {
			if b.stream != nil {
				b.stream.release()
			}
		}
	}()

	// Bound the entire setup without imposing the setup timeout on an
	// established GET. Fail the group before committing a partial ack.
	timer := time.AfterFunc(legacyCatalogTimeout, func() { cancel(context.DeadlineExceeded) })
	targets, selectErr := m.selectLegacyListeners(ctx, targets)
	if selectErr != nil {
		cancel(selectErr)
	}
	var opening sync.WaitGroup
	for _, b := range targets {
		opening.Go(func() {
			if err := b.open(m, g); err != nil {
				cancel(err)
			}
		})
	}
	opening.Wait()
	if !timer.Stop() {
		cancel(context.DeadlineExceeded)
	}
	ack := mcp.NotificationSubscriptions{}
	active := 0
	for _, b := range targets {
		if b.stream == nil {
			continue
		}
		if err := b.stream.check(); err != nil {
			cancel(err)
		}
		active++
		ack.ToolsListChanged = ack.ToolsListChanged || b.filter.ToolsListChanged
		ack.PromptsListChanged = ack.PromptsListChanged || b.filter.PromptsListChanged
		ack.ResourcesListChanged = ack.ResourcesListChanged || b.filter.ResourcesListChanged
		for _, uri := range b.filter.ResourceSubscriptions {
			ack.ResourceSubscriptions = append(ack.ResourceSubscriptions, downstreamResourceURI(uri, b.access.target.backend))
		}
	}
	if err := context.Cause(ctx); err != nil {
		switch {
		case errors.Is(err, errSessionDenied):
			onRequestError(w, http.StatusForbidden, errCodeInvalidRequest, "access denied", id)
		case errors.Is(err, errSessionOverload), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			_, _ = rejectLegacySession(w, id, err)
		default:
			onRequestError(w, http.StatusBadGateway, -32603, "upstream subscription unavailable", id)
		}
		return err
	}
	slices.Sort(ack.ResourceSubscriptions)
	return g.write(w.ResponseWriter, &ack, targets, active)
}

func (g *legacyListenGroup) notification(method, uri string, ack *mcp.NotificationSubscriptions) ([]byte, error) {
	params := map[string]any{"_meta": mcp.Meta{mcp.MetaKeySubscriptionID: g.id}}
	if uri != "" {
		params["uri"] = uri
	}
	if ack != nil {
		params["notifications"] = ack
	}
	return json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (g *legacyListenGroup) write(w http.ResponseWriter, ack *mcp.NotificationSubscriptions, targets []*legacyListener, active int) error {
	data, err := g.notification("notifications/subscriptions/acknowledged", "", ack)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	send := func(event []byte) error { return writeListenEvent(g.ctx, w, event) }
	if err = send(data); err != nil {
		return err
	}
	for _, b := range targets {
		if b.stream == nil {
			continue
		}
		if err = b.activate(send); err != nil {
			return err
		}
	}
	tick := time.NewTicker(listenKeepAliveInterval)
	defer tick.Stop()
	for active > 0 {
		select {
		case <-g.ctx.Done():
			return context.Cause(g.ctx)
		case <-tick.C:
			err = send(nil)
		case b := <-g.ready:
			data, err = b.stream.next()
			if errors.Is(err, io.EOF) {
				// A clean EOF is local to this backend. Detach its cancellation
				// before release so its TTL cannot end a sibling stream.
				if !b.stop() {
					return context.Cause(b.stream.ctx)
				}
				b.stream.release()
				active--
				continue
			}
			if err == nil {
				err = send(data)
			}
		}
		if err != nil {
			return err
		}
	}
	data, err = encodeJSONRPCResultWithID(g.id, map[string]any{
		"resultType": "complete",
		"_meta":      mcp.Meta{mcp.MetaKeySubscriptionID: g.id},
	})
	if err != nil {
		return err
	}
	return send(data)
}
