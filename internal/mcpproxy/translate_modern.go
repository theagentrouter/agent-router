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
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

var errLegacyOperation = errors.New("legacy operation failed")

// Continuations and cursors belong to one upstream lease. Never accept
// caller-supplied state or silently turn a continuation into a fresh call.
func validLegacyParams(raw []byte) bool {
	var fields map[string]json.RawMessage
	return json.Unmarshal(raw, &fields) == nil && fields != nil &&
		fields["inputResponses"] == nil && fields["requestState"] == nil && fields["task"] == nil && fields["cursor"] == nil
}

// CEL sees normalized float64 arguments. Before sending the raw JSON,
// compare each original number with the decimal representation seen by
// the policy. Equivalent spellings (0.1, 0.10, 1e-1) must compare equal.
func legacyArgumentsSafeForCEL(policy *compiledAuthorization, raw []byte, args any) bool {
	if len(raw) == 0 || !policy.hasCEL() {
		return true
	}
	return exactLegacyNumbers(raw, args)
}

func exactLegacyNumbers(raw []byte, args any) bool {
	var exact any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(&exact) == nil && safeToolNumbers(exact, args)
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

// Rebuild each backend request from client JSON. Keep extension fields
// and integer arguments intact, overlay trace metadata, and strip modern
// protocol state. No caller-supplied cursor or progress token crosses eras.
func (m *mcpRequestContext) legacyParams(req *jsonrpc.Request, target mcp.Params) (map[string]json.RawMessage, error) {
	fields := make(map[string]json.RawMessage)
	if m.legacyCatalogParams != nil {
		if json.Unmarshal(m.legacyCatalogParams, &fields) != nil || fields == nil {
			return nil, errLegacyOperation
		}
	} else {
		// The original tools adapter forwards only arguments and metadata.
		var raw map[string]json.RawMessage
		if json.Unmarshal(req.Params, &raw) != nil {
			return nil, errLegacyOperation
		}
		if arg := raw["arguments"]; req.Method == "tools/call" && arg != nil {
			fields["arguments"] = arg
		}
		if meta := raw["_meta"]; meta != nil {
			fields["_meta"] = meta
		}
	}
	if err := rewriteTranslatedTarget(fields, target); err != nil {
		return nil, err
	}
	meta := make(map[string]json.RawMessage)
	if raw := fields["_meta"]; raw != nil && (json.Unmarshal(raw, &meta) != nil || meta == nil) {
		return nil, errLegacyOperation
	}
	if m.legacyCatalogParams != nil {
		var traced struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		}
		if json.Unmarshal(req.Params, &traced) != nil {
			return nil, errLegacyOperation
		}
		for k, v := range traced.Meta {
			if len(v) > 0 && v[0] == '"' {
				meta[k] = v
			}
		}
	}
	for k := range meta {
		if strings.HasPrefix(k, "io.modelcontextprotocol/") || k == "progressToken" {
			delete(meta, k)
		}
	}
	delete(fields, "_meta")
	if len(meta) > 0 {
		fields["_meta"], _ = json.Marshal(meta)
	}
	return fields, nil
}

// Backend selection and method authorization precede session acquisition.
// Only verified claims with a complete identity and expiry can enable
// reuse. Authorization itself is opaque.
func (m *mcpRequestContext) legacySessionAccess(route string, backend filterapi.MCPBackend) (*sessionAccess, error) {
	cfg := m.routes[route]
	target, ok := cfg.legacyTargets[backend.Name]
	if !ok {
		return nil, errSessionUnavailable
	}
	a, err := m.translationAccess(target, backend)
	if err != nil {
		return nil, err
	}
	if cfg.autoTranslation {
		if m.auto != nil {
			a.protocol = m.auto.legacyVersions[backend.Name]
		}
	} else {
		a.protocol = m.discovery.protocol(route, backend.Name)
	}
	return a, err
}

func (m *mcpRequestContext) translationAccess(target sessionTarget, backend filterapi.MCPBackend) (*sessionAccess, error) {
	route := target.route
	cfg := m.routes[route]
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
	if cfg := m.routes[route]; !m.translatesToLegacy(cfg) || m.sessions == nil {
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

// Bound admission separately so a single-target call keeps its original context
// after acquiring the lease. The catalog's shared deadline still wins.
func (m *mcpRequestContext) acquireLegacySession(ctx context.Context, a *sessionAccess) (*upstreamLease, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, legacyCatalogTimeout, errSessionBudget)
	defer cancel()
	return m.acquireUpstream(ctx, a)
}

// Individual backends can fail independently. An expired request or a
// retired configuration invalidates the entire translated catalog, even if
// a transport masked cancellation or returned a successful last page.
func (m *mcpRequestContext) legacyCatalogError(ctx context.Context, route string, overloaded bool) error {
	if cfg := m.routes[route]; !m.translatesToLegacy(cfg) {
		return nil
	}
	p := m.sessions
	if p == nil {
		return errSessionStale
	}
	p.mu.Lock()
	current := p.currentRoute(m.generation, route)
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

func (m *mcpRequestContext) discoverLegacy(ctx context.Context, route string, backend filterapi.MCPBackend) (*mcp.DiscoverResult, error) {
	a, err := m.legacySessionAccess(route, backend)
	if err != nil {
		return nil, err
	}
	l, err := m.acquireLegacySession(ctx, a)
	if err != nil {
		return nil, err
	}
	defer l.release()
	reported := l.capabilities()
	caps := singleRoundCapabilities(reported)
	if m.routes[route].legacyListen && a.reusable() && l.entry.session.id != "" {
		addSubscriptionCapabilities(caps, reported)
	}
	return &mcp.DiscoverResult{
		SupportedVersions: []string{protocolVersion20260728},
		Capabilities:      caps, Cacheable: mcp.Cacheable{CacheScope: "private"},
	}, nil
}

func (m *mcpRequestContext) callLegacy(ctx context.Context, w http.ResponseWriter, route string, backend filterapi.MCPBackend, req *jsonrpc.Request,
	target mcp.Params, result handlerResult, span tracingapi.MCPSpan,
) (handlerResult, error) {
	if span != nil {
		span.RecordRouteToBackend(backend.Name, "", false)
	}
	params, err := m.legacyParams(req, target)
	if err != nil || !validLegacyTarget(target, params) {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid legacy request parameters", req.ID)
		return result, errLegacyOperation
	}
	a, err := m.legacySessionAccess(route, backend)
	if err != nil {
		return m.writeModernCallError(w, req, backend, result, err)
	}
	// An anonymous caller can still make a single-round request, but
	// must never resume state or advertise interactive capabilities.
	if m.callback != nil && (m.callback.state != "" || a.reusable()) {
		return m.handleCallbackCall(ctx, w, req, backend, target, result, a, params)
	}
	l, err := m.acquireLegacySession(ctx, a)
	if errors.Is(err, errSessionOverload) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return rejectLegacySession(w, req.ID, err)
	}
	if err != nil {
		return m.writeModernCallError(w, req, backend, result, err)
	}
	reply, err := l.callLegacyOnce(ctx, a, req, params)
	if errors.Is(err, errLegacyUnsupported) {
		onRequestError(w, http.StatusNotFound, errCodeMethodNotFound, "method unavailable", req.ID)
		return result, err
	}
	if err != nil {
		var rpcErr *backendJSONRPCError
		if read, ok := target.(*mcp.ReadResourceParams); ok && errors.As(err, &rpcErr) {
			rpcErr.raw = modernReadError(rpcErr.raw, read.URI, backend.Name)
		}
		return m.writeModernCallError(w, req, backend, result, err)
	}
	if !req.IsCall() {
		return result, nil
	}
	writeRawJSONRPCResult(w, req.ID, reply)
	return m.finishModernCallResult(req, backend, result, reply)
}

// Consume the exclusive lease through validation. A slow downstream write
// must not hold up another caller waiting for this session.
func (l *upstreamLease) callLegacyOnce(ctx context.Context, a *sessionAccess, req *jsonrpc.Request, params map[string]json.RawMessage) (json.RawMessage, error) {
	defer l.release()
	if !supportsTranslatedMethod(l.capabilities(), req.Method) {
		return nil, errLegacyUnsupported
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, errLegacyOperation
	}
	msg := &jsonrpc.Request{Method: req.Method, Params: raw}
	if req.IsCall() {
		msg.ID = mustJSONRPCRequestID()
	}
	budget := int64(maxLegacyResponse)
	reply, err := l.legacyExchange(ctx, a, msg, &budget, false)
	if err != nil || !req.IsCall() {
		return reply, err
	}
	reply, err = modernizeLegacyResult(req.Method, reply, a.target.backend)
	if err != nil {
		l.invalidate()
	}
	return reply, err
}

const maxLegacyResponse = 4 << 20

// One terminal response per POST. Only list operations may advance a cursor.
// On ambiguous failure the session is retired and the RPC is never replayed.
func (l *upstreamLease) legacyExchange(ctx context.Context, a *sessionAccess, msg *jsonrpc.Request, budget *int64, next bool) (json.RawMessage, error) {
	body, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return nil, errLegacyOperation
	}
	if next && !legacyListMethod(msg.Method) {
		return nil, errLegacyOperation
	}
	r, rt, err := l.prepareOperation(ctx, a, body, next)
	if err != nil {
		return nil, err
	}
	reply, err := l.runLegacyExchange(r, rt, a, msg, budget, nil)
	if retireAfterExchange(err) {
		l.invalidate()
	}
	return reply, err
}

// A complete business error leaves the exchange synchronized. Authentication
// failures and ambiguous transport outcomes must still retire the session.
func retireAfterExchange(err error) bool {
	var rpcErr *backendJSONRPCError
	return err != nil && (!errors.As(err, &rpcErr) || rpcErr.status == http.StatusUnauthorized || rpcErr.status == http.StatusForbidden)
}

// Dispatch exactly once. The owner decides when to retire the lease so
// invalidation cannot race the delivery of a terminal JSON-RPC error.
func (l *upstreamLease) runLegacyExchange(r *http.Request, rt http.RoundTripper, a *sessionAccess, msg *jsonrpc.Request, budget *int64, callback func(*jsonrpc.Request, []byte) error) (json.RawMessage, error) {
	resp, err := rt.RoundTrip(r)
	if err != nil {
		return nil, errLegacyOperation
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
		return nil, errLegacyOperation
	}
	reader := &io.LimitedReader{R: resp.Body, N: *budget + 1}
	reply, err := readLegacyResponse(msg, content, reader, func(request *jsonrpc.Request, event []byte) error {
		if clientError {
			return errLegacyOperation
		}
		if callback != nil {
			return callback(request, event)
		}
		if request.Method != "ping" {
			return errLegacyOperation
		}
		// Use the same binding, credentials and remaining operation deadline.
		// postAccepted updates its local handshake accounting. The lease
		// accounts for the entire business operation once, at release.
		session := l.entry.session
		return l.pool.postAccepted(r.Context(), &l.entry.key, a, &session, &jsonrpc.Response{ID: request.ID, Result: emptyJSONRPCMessage})
	})
	*budget = reader.N - 1
	var rpcErr *backendJSONRPCError
	if *budget < 0 || (err != nil && !errors.As(err, &rpcErr)) || (clientError && rpcErr == nil) {
		return nil, errLegacyOperation
	}
	if rpcErr != nil {
		var detail struct {
			Code    *int64  `json:"code"`
			Message *string `json:"message"`
		}
		if json.Unmarshal(rpcErr.raw, &detail) != nil || detail.Code == nil || detail.Message == nil {
			return nil, errLegacyOperation
		}
		if clientError {
			rpcErr.status = status
		}
		return nil, rpcErr
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(reply, &fields) != nil || fields == nil || fields["inputRequests"] != nil ||
		fields["requestState"] != nil || (fields["resultType"] != nil && string(fields["resultType"]) != `"complete"`) {
		return nil, errLegacyOperation
	}
	return reply, nil
}

func readLegacyResponse(req *jsonrpc.Request, content string, body io.Reader, handle func(*jsonrpc.Request, []byte) error) (json.RawMessage, error) {
	media, _, _ := mime.ParseMediaType(content)
	switch media {
	case "application/json":
		raw, err := io.ReadAll(body)
		if err != nil {
			return nil, errLegacyOperation
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || string(fields["jsonrpc"]) != `"2.0"` ||
			fields["method"] != nil || (fields["error"] != nil && fields["result"] != nil) {
			return nil, errLegacyOperation
		}
		if err = validateModernJSONRPCResponse(req, fields); err != nil {
			return nil, err
		}
		return fields["result"], nil
	case "text/event-stream":
		msg, err := readSessionSSE(body, req.Method == "resources/subscribe", handle)
		resp, ok := msg.(*jsonrpc.Response)
		if err == nil && ok {
			return modernResultFromResponse(req, resp)
		}
	}
	return nil, errLegacyOperation
}
