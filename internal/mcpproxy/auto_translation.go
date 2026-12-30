// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/errgroup"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

var errAutoDiscovery = errors.New("could not determine a single MCP backend protocol era")

// Bound the total retained discovery data independently of the per-probe
// body limit and the shared cache. Private responses count too.
const maxAutoDiscoveryBytes = 4 << 20

type autoSelection struct {
	modern         bool
	selected       map[string]filterapi.MCPBackend
	discoveries    map[string]autoDiscovery
	legacyVersions map[string]string
}

type autoDiscovery struct {
	data    []byte
	expires time.Time
}

// Keep only the fields used for aggregation. The serialized copy also
// releases references to large backing buffers held by decoded strings.
func compactDiscovery(result *mcp.DiscoverResult) (autoDiscovery, error) {
	var d autoDiscovery
	if result.TTLMs > 0 {
		d.expires = time.Now().Add(time.Duration(result.TTLMs) * time.Millisecond)
	}
	result.Meta = nil
	data, err := json.Marshal(result)
	d.data = data
	return d, err
}

func (d autoDiscovery) result() (*mcp.DiscoverResult, error) {
	var result mcp.DiscoverResult
	if json.Unmarshal(d.data, &result) != nil {
		return nil, errDiscoveryFailed
	}
	if !d.expires.IsZero() {
		result.TTLMs = max(0, int(time.Until(d.expires).Milliseconds()))
	}
	return &result, nil
}

// Preserve the discovery-only error contract. Auto additionally uses
// the version restriction when initializing and partitioning sessions.
type legacyDiscovery struct{ version string }

func (*legacyDiscovery) Error() string { return "only legacy versions advertised" }
func (*legacyDiscovery) Unwrap() error { return errDiscoveryModern }

// Stateful servers may implement discovery. A single compatible version
// constrains the handshake. With both versions, allow normal negotiation.
func legacyDiscoveryError(versions []string) error {
	var june, november bool
	for _, version := range versions {
		switch version {
		case protocolVersion20250618:
			june = true
		case protocolVersion20251125:
			november = true
		case protocolVersion20250326, "2024-11-05":
		default:
			return errDiscoveryModern
		}
	}
	switch {
	case june && november:
		return &legacyDiscovery{}
	case june:
		return &legacyDiscovery{protocolVersion20250618}
	case november:
		return &legacyDiscovery{protocolVersion20251125}
	default:
		return errDiscoveryModern
	}
}

// A reload may revoke a binding or change the caller's permissions
// while discovery is in flight. A rejected reload can also withdraw an
// individual route without advancing the generation.
func (m *mcpRequestContext) autoRouteCurrent(route string) bool {
	p := m.sessions
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.currentRoute(m.generation, route)
}

func autoBackendMethod(method string) bool {
	switch method {
	case "server/discover", "tools/list", "tools/call", "resources/list", "resources/templates/list",
		"resources/read", "prompts/list", "prompts/get", "completion/complete", "subscriptions/listen":
		return true
	}
	return false
}

// A complete set of bindings permits fallback. The permission alone must
// never switch a modern backend to the session listener.
func (m *mcpRequestContext) translatesToLegacy(cfg *mcpProxyConfigRoute) bool {
	// A gateway-issued retry belongs to the original adapter even after
	// an upgrade. Run its normal authorization checks before retiring it.
	retry := m.callback != nil && m.callback.state != ""
	return cfg != nil && cfg.legacyTargets != nil && (!cfg.autoTranslation || (m.auto != nil && (!m.auto.modern || retry)))
}

// detectBackends runs after backendSelector and header resolution. Probe
// only with server/discover. A legacy-shaped rejection permits the normal
// initialize handshake, never a retry of a business request.
func (m *mcpRequestContext) detectBackends(ctx context.Context, route string, selected map[string]filterapi.MCPBackend, method string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	group, probeCtx := errgroup.WithContext(ctx)
	group.SetLimit(8)
	var mu sync.Mutex
	selection := &autoSelection{selected: selected, legacyVersions: make(map[string]string)}
	remaining := maxAutoDiscoveryBytes
	// A direct operation only needs the decision. Avoid retaining a full
	// capability document per backend during a potentially long call.
	if method == "initialize" || method == "server/discover" {
		selection.discoveries = make(map[string]autoDiscovery, len(selected))
	}
	cfg := m.routes[route]
	bound := method != "initialize" && cfg.legacyTargets != nil
	m.freshDiscovery = method == "subscriptions/listen" && cfg.modernListen
	var modern int
	for name, backend := range selected {
		if probeCtx.Err() != nil {
			break
		}
		group.Go(func() error {
			if !m.autoRouteCurrent(route) {
				return errSessionStale
			}
			result, err := m.detectBackend(probeCtx, route, backend, bound)
			var legacy *legacyDiscovery
			if errors.As(err, &legacy) {
				mu.Lock()
				selection.legacyVersions[name] = legacy.version
				mu.Unlock()
				return nil
			}
			if errors.Is(err, errBackendNotModern) {
				return nil
			}
			if err != nil {
				return err
			}
			var discovery autoDiscovery
			if selection.discoveries != nil {
				discovery, err = compactDiscovery(result)
				if err != nil {
					return err
				}
			}
			mu.Lock()
			defer mu.Unlock()
			modern++
			if selection.discoveries != nil {
				remaining -= len(discovery.data)
				if remaining < 0 {
					return errAutoDiscovery
				}
				selection.discoveries[name] = discovery
			}
			return nil
		})
	}
	err := group.Wait()
	if !m.autoRouteCurrent(route) {
		return errSessionStale
	}
	if err != nil || ctx.Err() != nil || len(selected) == 0 || (modern != 0 && modern != len(selected)) {
		return errAutoDiscovery
	}
	selection.modern = modern > 0
	m.auto = selection
	return nil
}

// An approved legacy Service may require mutual TLS even for discovery.
// Use its revision-bound call transport without opening a session. A
// positive modern response must also be confirmed on the native path.
// Never use the bound listener to forward native business requests.
func (m *mcpRequestContext) detectBackend(ctx context.Context, route string, backend filterapi.MCPBackend, bound bool) (*mcp.DiscoverResult, error) {
	if !bound {
		return m.probeBackend(ctx, route, backend, discoveryAuto)
	}
	if m.sessions == nil {
		return nil, errSessionUnavailable
	}
	a, err := m.legacySessionAccess(route, backend)
	if err != nil {
		return nil, err
	}
	key, err := m.sessions.partition(m.generation, a)
	if err != nil {
		return nil, err
	}
	rpc := &jsonrpc.Request{ID: mustJSONRPCRequestID(), Method: "server/discover", Params: discoverParams()}
	body, err := jsonrpc.EncodeMessage(rpc)
	if err != nil {
		return nil, err
	}
	req, transport, err := m.sessions.request(ctx, &key, a, &legacySession{}, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(mcpProtocolVersionHeader, protocolVersion20260728)
	req.Header.Set(mcpMethodHeader, rpc.Method)
	cache := m.discovery
	_, err = cache.probe(ctx, cache.key(route, backend.Name, req), m.freshDiscovery, func() (*mcp.DiscoverResult, bool, error) {
		return fetchDiscovery(http.Client{Transport: transport}, req, rpc, discoveryAuto)
	})
	if err != nil {
		return nil, err
	}
	if !m.autoRouteCurrent(route) {
		return nil, errSessionStale
	}
	return m.probeBackend(ctx, route, backend, protocolVersion20260728)
}

func (m *mcpRequestContext) prepareAutoDispatch(ctx context.Context, w http.ResponseWriter, route string, req *jsonrpc.Request) error {
	id := req.ID
	out := w
	if !id.IsValid() {
		out = &discardResponseWriter{header: make(http.Header)}
	}
	cfg, selected, err := m.resolveModernRouteBackends(out, route, id)
	if err != nil {
		if !id.IsValid() {
			w.WriteHeader(http.StatusForbidden)
		}
		return err
	}
	status := http.StatusBadGateway
	err = m.detectBackends(ctx, route, selected, req.Method)
	if m.callbackWire != nil && ctx.Err() != nil {
		_, err = rejectLegacySession(w, id, ctx.Err())
		return err
	}
	if errors.Is(err, errSessionStale) {
		status = http.StatusServiceUnavailable
	}
	if err == nil {
		if m.auto.modern || m.translatesToLegacy(cfg) {
			return nil
		}
		status, err = http.StatusServiceUnavailable, errSessionUnavailable
	}
	if id.IsValid() {
		onRequestError(w, status, -32603, err.Error(), id)
	} else {
		w.WriteHeader(status)
	}
	return err
}

// A legacy client uses the ordinary backend listener. Mirror session.Close
// without following redirects, forwarding credentials or waiting on a body.
func (m *mcpRequestContext) discardAutoSession(ctx context.Context, route, backend, id string) {
	if !m.autoRouteCurrent(route) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, m.backendListenerAddr, nil)
	if err != nil {
		return
	}
	addMCPHeaders(req, nil, nil, route, backend)
	m.applyOriginalPathHeaders(req)
	req.Header.Set(sessionIDHeader, id)
	client := m.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}
