// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/http/httpguts"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// The config can select only an exact destination already installed by the
// controller. It cannot select a proxy, a listener address or a fallback URL.
func compileSessionTargets(routes []filterapi.MCPRoute) (map[sessionTarget]struct{}, error) {
	var targets map[sessionTarget]struct{}
	revisions := make(map[string]bool)
	for i := range routes {
		r := &routes[i]
		if len(r.SessionBindings) == 0 {
			continue
		}
		if r.Name == "" || !httpguts.ValidHeaderFieldValue(r.Name) || strings.TrimSpace(r.Name) != r.Name {
			return nil, errors.New("invalid MCP session route")
		}
		for j := range routes {
			if i != j && routes[j].Name == r.Name {
				return nil, errors.New("duplicate MCP session route")
			}
		}
		for name, b := range r.SessionBindings {
			matches := 0
			for _, backend := range r.Backends {
				if backend.Name == name {
					matches++
				}
			}
			id, err := uuid.Parse(b.Revision)
			if matches != 1 || name == "" || strings.TrimSpace(name) != name || !httpguts.ValidHeaderFieldValue(name) ||
				b.Version != 1 || err != nil || id.Version() != 4 || id.String() != b.Revision || revisions[b.Revision] ||
				b.Domain == "" || strings.TrimSpace(b.Domain) != b.Domain || len(b.Domain)+len(b.Revision)+len(r.Name)+len(name) > 2048 ||
				b.RemoteTTLMillis <= 0 || b.RemoteTTLMillis > int64((1<<63-1)/time.Millisecond) {
				return nil, fmt.Errorf("invalid MCP session binding on route %s", r.Name)
			}
			revisions[b.Revision] = true
			if targets == nil {
				targets = make(map[sessionTarget]struct{})
			}
			targets[sessionTarget{
				route: r.Name, backend: name, domain: b.Domain, revision: b.Revision,
				remoteTTL: time.Duration(b.RemoteTTLMillis) * time.Millisecond,
			}] = struct{}{}
		}
	}
	return targets, nil
}

var sessionEndpoint = fmt.Sprintf("http://127.0.0.1:%d/", internalapi.MCPSessionListenerPort)

var sessionHTTP = &http.Transport{
	// Use fresh loopback connections. The transport cannot replay a DELETE
	// on a reused connection, use an environment proxy or follow redirects.
	DisableKeepAlives: true,
}

type boundTransport struct {
	pool    *upstreamSessionPool
	key     sessionKey
	cleanup bool
	listen  bool
	next    http.RoundTripper
}

func (p *upstreamSessionPool) boundSessionTransport(key *sessionKey, cleanup bool) (string, http.RoundTripper) {
	return sessionEndpoint,
		&boundTransport{pool: p, key: *key, cleanup: cleanup, next: sessionHTTP}
}

// Check again at dispatch. The original revision is also matched by Envoy
// so a route change between this check and delivery cannot retarget a call.
func (b *boundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p := b.pool
	method, purpose := http.MethodPost, internalapi.MCPSessionCall
	if b.cleanup {
		method, purpose = http.MethodDelete, internalapi.MCPSessionCleanup
	} else if b.listen {
		method, purpose = http.MethodGet, internalapi.MCPSessionListen
	}
	if req.Method != method || req.URL.String() != sessionEndpoint ||
		req.Host != req.URL.Host || req.Context().Err() != nil {
		return nil, errSessionUnavailable
	}
	if deadline, ok := req.Context().Deadline(); ok && !time.Now().Before(deadline) {
		return nil, errSessionUnavailable
	}
	out := req.Clone(req.Context())
	out.GetBody = nil
	out.Trailer = nil
	out.TransferEncoding = nil
	for k := range out.Header {
		lower := strings.ToLower(k)
		if strings.HasPrefix(lower, internalapi.EnvoyAIGatewayHeaderPrefix) || strings.HasPrefix(lower, "x-envoy-") ||
			strings.HasPrefix(lower, "x-forwarded-") || strings.HasPrefix(lower, "x-original-") || lower == "forwarded" ||
			(b.cleanup && lower != "accept" && lower != "mcp-session-id" && lower != "mcp-protocol-version") {
			delete(out.Header, k)
		}
	}
	out.Header.Set(internalapi.MCPRouteHeader, b.key.route)
	out.Header.Set(internalapi.MCPBackendHeader, b.key.backend)
	out.Header.Set(internalapi.MCPSessionRevisionHeader, b.key.revision)
	out.Header.Set(internalapi.MCPSessionPurposeHeader, purpose)
	p.mu.Lock()
	_, authorized := p.targets[b.key.sessionTarget]
	allowed := authorized && (b.cleanup || p.current(&b.key))
	p.mu.Unlock()
	if !allowed {
		return nil, errSessionUnavailable
	}
	// Once dispatched, even a local Envoy 503 may be indistinguishable
	// from an upstream response. Keep the pool's conservative accounting.
	return b.next.RoundTrip(out)
}
