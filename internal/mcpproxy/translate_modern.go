// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

var errLegacyTool = errors.New("legacy tool operation failed")

// Continuations and cursors belong to one upstream lease. Never accept
// caller-supplied state or silently turn a continuation into a fresh call.
func validLegacyToolParams(raw []byte) bool {
	var fields map[string]json.RawMessage
	return json.Unmarshal(raw, &fields) == nil && fields != nil &&
		fields["inputResponses"] == nil && fields["requestState"] == nil && fields["task"] == nil && fields["cursor"] == nil
}

// CEL sees normalized float64 arguments. Before sending the raw JSON,
// compare each original number with the decimal representation seen by
// the policy. Equivalent spellings (0.1, 0.10, 1e-1) must compare equal.
func legacyArgumentsSafeForCEL(policy *compiledAuthorization, raw []byte, args any) bool {
	if policy == nil || len(raw) == 0 {
		return true
	}
	for i := range policy.Rules {
		if policy.Rules[i].celProgram != nil {
			var exact any
			d := json.NewDecoder(bytes.NewReader(raw))
			d.UseNumber()
			return d.Decode(&exact) == nil && safeToolNumbers(exact, args)
		}
	}
	return true
}

func safeToolNumbers(exact, normalized any) bool {
	switch v := exact.(type) {
	case fmt.Stringer: // UseNumber preserves the original numeric token.
		n, ok := normalized.(float64)
		if !ok || n <= -(1<<53) || n >= (1<<53) {
			return false
		}
		original, ok := splitToolDecimal(v.String())
		seen, valid := splitToolDecimal(strconv.FormatFloat(n, 'g', -1, 64))
		return ok && valid && original == seen
	case []any:
		items, ok := normalized.([]any)
		if !ok || len(items) != len(v) {
			return false
		}
		for i, item := range v {
			if !safeToolNumbers(item, items[i]) {
				return false
			}
		}
	case map[string]any:
		fields, ok := normalized.(map[string]any)
		if !ok || len(v) != len(fields) {
			return false
		}
		for name, item := range v {
			if !safeToolNumbers(item, fields[name]) {
				return false
			}
		}
	}
	return true
}

// Keep raw arguments (including integers beyond float64 precision) and
// application metadata. This gateway does not relay progress or callbacks.
func legacyToolParams(raw []byte, name string) (map[string]json.RawMessage, error) {
	var in map[string]json.RawMessage
	if !validLegacyToolParams(raw) || json.Unmarshal(raw, &in) != nil {
		return nil, errLegacyTool
	}
	out := make(map[string]json.RawMessage)
	if name != "" {
		out["name"], _ = json.Marshal(name)
		if args := in["arguments"]; args != nil {
			out["arguments"] = args
		}
	}
	if in["_meta"] != nil {
		var meta map[string]json.RawMessage
		if json.Unmarshal(in["_meta"], &meta) != nil {
			return nil, errLegacyTool
		}
		for k := range meta {
			if strings.HasPrefix(k, "io.modelcontextprotocol/") || k == "progressToken" {
				delete(meta, k)
			}
		}
		if len(meta) > 0 {
			out["_meta"], _ = json.Marshal(meta)
		}
	}
	return out, nil
}

// The caller has already selected the backend and, for tools/call,
// authorized the unprefixed name. Only verified claims with a complete
// identity and expiry can enable reuse. Authorization itself is opaque.
func (m *mcpRequestContext) legacyToolAccess(route string, backend filterapi.MCPBackend) (*sessionAccess, error) {
	cfg := m.routes[route]
	target, ok := cfg.legacyToolTargets[backend.Name]
	if !ok {
		return nil, errSessionUnavailable
	}
	h := &http.Request{Header: make(http.Header)}
	m.applyForwardHeaders(h, route, backend)
	// Discard protocol headers before deriving the reuse partition, just
	// as the pool removes them from the upstream HTTP request.
	for key := range h.Header {
		if strings.HasPrefix(strings.ToLower(key), "mcp-") || strings.EqualFold(key, "Last-Event-ID") {
			delete(h.Header, key)
		}
	}
	a := &sessionAccess{target: target, headers: h.Header, authorized: true}
	if (cfg.authorization != nil && cfg.authorization.VerifiedJWT) || (cfg.backendSelector != nil && cfg.backendSelector.VerifiedJWT) {
		claims := m.newAuthzContext(&authorizationRequest{Headers: m.requestHeaders}, true).claims
		exp, err := claims.GetExpirationTime()
		if err != nil || (exp != nil && !time.Now().Before(exp.Time)) {
			return nil, errSessionDenied
		}
		if exp != nil {
			a.verified, a.expires = true, exp.Time
			a.issuer, _ = claims["iss"].(string)
			a.subject, _ = claims["sub"].(string)
			a.tenant, _ = claims["tid"].(string)
			a.policy = route
			a.claims = m.requestHeaders.Get(internalapi.MCPJWTClaimsHeader)
		}
	}
	return a, nil
}

// The pool allows 32 opens per second by default. Give even a full
// 256-backend route time to pass through its rate and concurrency limits.
const legacyCatalogTimeout = 10 * time.Second

// Queue work before starting goroutines. A single catalog cannot occupy
// more workers than the pool could admit for one principal.
func (m *mcpRequestContext) catalogLauncher(route string, wg *sync.WaitGroup) func(func()) {
	if cfg := m.routes[route]; cfg == nil || cfg.legacyToolTargets == nil || m.sessions == nil {
		return wg.Go
	}
	limits := &m.sessions.limits
	slots := make(chan struct{}, max(1, min(limits.opening, limits.perRoute, limits.perPrincipal)))
	return func(fn func()) {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			fn()
		})
	}
}

// Bound admission separately so a tools/call keeps its original context
// after acquiring the lease. The catalog's shared deadline still wins.
func (m *mcpRequestContext) acquireLegacyToolSession(ctx context.Context, a *sessionAccess) (*upstreamLease, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, legacyCatalogTimeout, errSessionBudget)
	defer cancel()
	return m.acquireUpstream(ctx, a)
}

// Individual backends can fail independently. An expired request or a
// retired configuration invalidates the entire translated catalog, even if
// a transport masked cancellation or returned a successful last page.
func (m *mcpRequestContext) legacyCatalogError(ctx context.Context, route string, overloaded bool) error {
	if cfg := m.routes[route]; cfg == nil || cfg.legacyToolTargets == nil {
		return nil
	}
	p := m.sessions
	if p == nil {
		return errSessionStale
	}
	p.mu.Lock()
	current := p.currentGeneration(m.generation)
	p.mu.Unlock()
	if !current {
		return errSessionStale
	}
	if overloaded && (ctx.Err() == nil || errors.Is(context.Cause(ctx), errSessionBudget)) {
		return errSessionOverload
	}
	return ctx.Err()
}

func rejectLegacySession(w http.ResponseWriter, id jsonrpc.ID, err error) (handlerResult, error) {
	switch {
	case errors.Is(err, errSessionOverload):
		w.Header().Set("Retry-After", "1")
		onRequestError(w, http.StatusServiceUnavailable, -32603, "upstream session capacity temporarily unavailable", id)
	case errors.Is(err, context.DeadlineExceeded):
		onRequestError(w, http.StatusGatewayTimeout, -32603, "upstream request timed out", id)
	case errors.Is(err, context.Canceled):
		onRequestError(w, http.StatusRequestTimeout, -32603, "request canceled", id)
	default:
		onRequestError(w, http.StatusInternalServerError, -32603, "upstream session configuration changed", id)
	}
	return handlerResult{}, err
}

func (m *mcpRequestContext) discoverLegacyTools(ctx context.Context, route string, backend filterapi.MCPBackend) (*mcp.DiscoverResult, error) {
	a, err := m.legacyToolAccess(route, backend)
	if err != nil {
		return nil, err
	}
	l, err := m.acquireLegacyToolSession(ctx, a)
	if err != nil {
		return nil, err
	}
	defer l.release()
	caps := &mcp.ServerCapabilities{}
	if l.capabilities().Tools != nil {
		caps.Tools = &mcp.ToolCapabilities{}
	}
	return &mcp.DiscoverResult{
		SupportedVersions: []string{protocolVersion20260728},
		Capabilities:      caps, Cacheable: mcp.Cacheable{CacheScope: "private"},
	}, nil
}

func (m *mcpRequestContext) listLegacyTools(ctx context.Context, route string, backend filterapi.MCPBackend, req *jsonrpc.Request) (mcp.ListToolsResult, error) {
	var empty mcp.ListToolsResult
	params, err := legacyToolParams(req.Params, "")
	if err != nil {
		return empty, err
	}
	a, err := m.legacyToolAccess(route, backend)
	if err != nil {
		return empty, err
	}
	l, err := m.acquireLegacyToolSession(ctx, a)
	if err != nil {
		return empty, err
	}
	defer l.release()
	if l.capabilities().Tools == nil {
		return empty, errLegacyTool
	}

	catalog := mcp.ListToolsResult{Cacheable: mcp.Cacheable{CacheScope: "private"}}
	seen := map[string]bool{}
	budget := int64(maxLegacyToolResponse)
	// Keep the entire walk on the same exclusive lease and deadline.
	for range 32 {
		raw, _ := json.Marshal(params)
		msg := &jsonrpc.Request{ID: mustJSONRPCRequestID(), Method: "tools/list", Params: raw}
		response, err := l.legacyToolExchange(ctx, a, msg, &budget, len(seen) > 0)
		if err != nil {
			return empty, errLegacyTool
		}
		var page mcp.ListToolsResult
		if json.Unmarshal(response, &page) != nil || page.Tools == nil || seen[page.NextCursor] {
			l.invalidate()
			return empty, errLegacyTool
		}
		for _, tool := range page.Tools {
			if tool == nil || tool.Name == "" {
				return empty, errLegacyTool
			}
		}
		catalog.Tools = append(catalog.Tools, page.Tools...)
		if page.NextCursor == "" {
			return catalog, nil
		}
		seen[page.NextCursor] = true
		params["cursor"], _ = json.Marshal(page.NextCursor)
	}
	return empty, errLegacyTool
}

func (m *mcpRequestContext) callLegacyTool(ctx context.Context, w http.ResponseWriter, route string, backend filterapi.MCPBackend, req *jsonrpc.Request, name string, result handlerResult) (handlerResult, error) {
	params, err := legacyToolParams(req.Params, name)
	if err != nil || name == "" {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid legacy tool parameters", req.ID)
		return result, errLegacyTool
	}
	a, err := m.legacyToolAccess(route, backend)
	if err != nil {
		return m.writeModernCallError(w, req, backend, result, err)
	}
	l, err := m.acquireLegacyToolSession(ctx, a)
	if errors.Is(err, errSessionOverload) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return rejectLegacySession(w, req.ID, err)
	}
	if err != nil {
		return m.writeModernCallError(w, req, backend, result, err)
	}
	defer l.release()
	if l.capabilities().Tools == nil {
		onRequestError(w, http.StatusNotFound, errCodeMethodNotFound, "tools unavailable", req.ID)
		return result, errLegacyTool
	}
	raw, _ := json.Marshal(params)
	msg := &jsonrpc.Request{Method: "tools/call", Params: raw}
	if req.IsCall() {
		msg.ID = mustJSONRPCRequestID()
	}
	budget := int64(maxLegacyToolResponse)
	reply, err := l.legacyToolExchange(ctx, a, msg, &budget, false)
	if err != nil {
		return m.writeModernCallError(w, req, backend, result, err)
	}
	if !req.IsCall() {
		return result, nil
	}
	var call struct {
		Content []json.RawMessage `json:"content"`
	}
	if json.Unmarshal(reply, &call) != nil || call.Content == nil {
		l.invalidate()
		return m.writeModernCallError(w, req, backend, result, errLegacyTool)
	}
	if rewritten, ok := rewriteToolsCallResult(reply, backend.Name); ok {
		reply = rewritten
	}
	writeRawJSONRPCResult(w, req.ID, reply)
	return m.finishModernCallResult(req, backend, result, reply)
}

const maxLegacyToolResponse = 4 << 20

// One terminal response per POST. Only tools/list may advance a cursor.
// On ambiguous failure the session is retired and the RPC is never replayed.
func (l *upstreamLease) legacyToolExchange(ctx context.Context, a *sessionAccess, msg *jsonrpc.Request, budget *int64, next bool) (json.RawMessage, error) {
	body, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return nil, errLegacyTool
	}
	if next && msg.Method != "tools/list" {
		return nil, errLegacyTool
	}
	r, rt, err := l.prepareOperation(ctx, a, body, next)
	if err != nil {
		return nil, err
	}
	resp, err := rt.RoundTrip(r)
	if err != nil {
		l.invalidate()
		return nil, errLegacyTool
	}
	defer resp.Body.Close()
	if !msg.IsCall() && resp.StatusCode == http.StatusAccepted {
		return nil, nil
	}
	// A stale session, redirect or non-JSON error page cannot be mapped to
	// a caller error. Never follow a redirect or stream an error response.
	status := resp.StatusCode
	content := resp.Header.Get("Content-Type")
	clientError := status >= 400 && status < 500 && status != http.StatusNotFound &&
		status != http.StatusGone && isJSONContentType(content)
	if !msg.IsCall() || (status != http.StatusOK && !clientError) {
		l.invalidate()
		return nil, errLegacyTool
	}
	reader := &io.LimitedReader{R: resp.Body, N: *budget + 1}
	reply, err := readLegacyToolResponse(msg, content, reader, func(id jsonrpc.ID) error {
		// Use the same binding, credentials and remaining operation deadline.
		// postAccepted updates its local handshake accounting. The lease
		// accounts for the entire business operation once, at release.
		session := l.entry.session
		return l.pool.postAccepted(r.Context(), &l.entry.key, a, &session, &jsonrpc.Response{ID: id, Result: emptyJSONRPCMessage})
	})
	*budget = reader.N - 1
	var rpcErr *backendJSONRPCError
	if *budget < 0 || (err != nil && !errors.As(err, &rpcErr)) || (clientError && rpcErr == nil) {
		l.invalidate()
		return nil, errLegacyTool
	}
	if rpcErr != nil {
		var detail struct {
			Code    *int64  `json:"code"`
			Message *string `json:"message"`
		}
		if json.Unmarshal(rpcErr.raw, &detail) != nil || detail.Code == nil || detail.Message == nil {
			l.invalidate()
			return nil, errLegacyTool
		}
		if clientError {
			rpcErr.status = status
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				l.invalidate()
			}
		}
		return nil, rpcErr
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(reply, &fields) != nil || fields == nil || fields["inputRequests"] != nil ||
		fields["requestState"] != nil || (fields["resultType"] != nil && string(fields["resultType"]) != `"complete"`) {
		l.invalidate()
		return nil, errLegacyTool
	}
	return reply, nil
}

func readLegacyToolResponse(req *jsonrpc.Request, content string, body io.Reader, pong func(jsonrpc.ID) error) (json.RawMessage, error) {
	media, _, _ := mime.ParseMediaType(content)
	switch media {
	case "application/json":
		raw, err := io.ReadAll(body)
		if err != nil {
			return nil, errLegacyTool
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || string(fields["jsonrpc"]) != `"2.0"` ||
			fields["method"] != nil || (fields["error"] != nil && fields["result"] != nil) {
			return nil, errLegacyTool
		}
		if err = validateModernJSONRPCResponse(req, fields); err != nil {
			return nil, err
		}
		return fields["result"], nil
	case "text/event-stream":
		msg, err := readHandshakeSSE(body, pong)
		resp, ok := msg.(*jsonrpc.Response)
		if err == nil && ok {
			return modernResultFromResponse(req, resp)
		}
	}
	return nil, errLegacyTool
}
