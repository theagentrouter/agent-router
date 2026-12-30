// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// errModernListNoBackends is returned when list fan-out is invoked with an empty
// backend set (e.g. nothing selected) or every selected backend failed.
var errModernListNoBackends = errors.New("list request failed for all backends")

// errBackendNotModern is returned when a backend answers server/discover the way
// a pre-2026-07-28 server does.
var errBackendNotModern = errors.New("backend does not support protocol version " + protocolVersion20260728)

const (
	defaultTTLMs      = 0
	defaultCacheScope = "public"
	// resources/read results are typically user-specific, so when a backend
	// omits cacheScope the gateway defaults to "private" per the caching SEP:
	// https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/caching#cache-scope-field
	defaultResourcesReadCacheScope = "private"
)

// subscriptionListenIntent captures the client's original subscriptions/listen
// opt-ins so outbound notifications can be filtered after backend fan-out.
type subscriptionListenIntent struct {
	resourceURIs         map[string]struct{} // gateway-namespaced URIs the client asked for
	toolsListChanged     bool
	promptsListChanged   bool
	resourcesListChanged bool
}

// backendJSONRPCError wraps a raw JSON-RPC error object returned by a backend.
// It preserves the structured error so it can be forwarded to the client as-is
// rather than being stringified into a text/plain 500 response.
type backendJSONRPCError struct {
	raw json.RawMessage
	// status is the backend's HTTP status when it was not 200 (e.g. a
	// 2026-07-28 server rejecting a request with 400). Zero means 200.
	status int
}

// backendStatusError is a non-200 HTTP reply from a backend.
type backendStatusError struct {
	status int
	body   []byte
}

func (e *backendStatusError) Error() string {
	return fmt.Sprintf("backend returned status %d: %s", e.status, e.body)
}

// discardResponseWriter drops a handler's writes. Id-less JSON-RPC requests
// are notifications: the call still runs, and the client gets an empty 202.
type discardResponseWriter struct {
	header http.Header
}

func (d *discardResponseWriter) Header() http.Header         { return d.header }
func (d *discardResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardResponseWriter) WriteHeader(int)             {}

// serveModernPOST handles modern (2026-07-28) stateless POST requests.
// This is the Phase 1 entry point for modern clients talking to modern backends.
// The JSON-RPC request has already been parsed by servePOST.
//
// startAt is the time when the overall HTTP request started, used for recording
// request duration metrics.
func (m *mcpRequestContext) serveModernPOST(w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, startAt time.Time) {
	var (
		ctx     = r.Context()
		err     error
		errType metrics.MCPErrorType
		result  handlerResult
		span    tracingapi.MCPSpan
		params  mcp.Params
	)
	// Arguments are captured in the closure so they are read after the handler
	// returns, not at defer registration. session is nil on the stateless
	// modern path; params may also be nil there.
	defer func() {
		m.recordPOSTCompletion(&postCompletion{
			ctx:     ctx,
			method:  req.Method,
			errType: errType,
			err:     err,
			startAt: startAt,
			span:    span,
			result:  result,
			params:  params,
		})
	}()

	// The Envoy frontend listener's HTTPRouteFilter adds the route name header.
	// The modern path is stateless, so every request needs it to locate the
	// route's backends (legacy recovers the route from the session ID after
	// initialize). A missing header is a gateway wiring bug, not a client error.
	route := r.Header.Get(internalapi.MCPRouteHeader)
	if route == "" {
		m.l.Error("missing route header on modern request")
		errType = metrics.MCPErrorInternal
		err = errors.New("missing route header")
		onRequestError(w, http.StatusInternalServerError, -32603, "missing route header", req.ID)
		return
	}

	// A withdrawn translation must never fall through to modern forwarding.
	// Reject notifications before installing the normal 202 response writer.
	cfg := m.routes[route]
	if cfg != nil && cfg.modernToLegacyUnavailable {
		errType = metrics.MCPErrorInternal
		err = errors.New("MCP protocol translation unavailable")
		if req.ID.IsValid() {
			onRequestError(w, http.StatusServiceUnavailable, -32603, err.Error(), req.ID)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return
	}

	// The incoming request is the source of truth for backendSelector,
	// forwardHeaders, and per-tool authorization. Tests that invoke handlers
	// directly still set m.requestHeaders themselves.
	m.requestHeaders = r.Header
	if cfg != nil && cfg.autoTranslation && autoBackendMethod(req.Method) {
		if err = m.prepareAutoDispatch(ctx, w, route, req); err != nil {
			errType = metrics.MCPErrorInternal
			return
		}
	}

	wire := m.callbackWire
	m.callbackWire = nil
	reserved := hasTranslationState(req.Params)
	switch {
	case wire != nil && cfg != nil && cfg.legacyCallbacks && (m.translatesToLegacy(cfg) || reserved):
		m.callback, err = wire.callbackRequest(req)
		if reserved && (m.callback == nil || m.callback.state == "") {
			err = errContinuation
		}
	case reserved:
		err = errContinuation
	case wire != nil || (req.Method == "subscriptions/listen" && !m.translatesToLegacy(cfg)):
		// Restore the original writer (including streaming support).
		if cw, ok := w.(*callbackWriter); ok {
			w = cw.ResponseWriter
		}
	}
	if err != nil {
		errType = metrics.MCPErrorInvalidParam
		if req.IsCall() {
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid interactive request", req.ID)
		} else {
			w.WriteHeader(http.StatusBadRequest)
		}
		return
	}

	// A JSON-RPC notification is defined by the absent id, not by a
	// notifications/* method name. validateModernRequest lets these through
	// (they need no clientCapabilities). The method still has to run — an
	// id-less tools/call is fire-and-forget and its side effects must happen —
	// but the handler must not write a response body. Handlers below write to
	// w, so swap in a sink and acknowledge with 202 once dispatch returns.
	if !req.ID.IsValid() {
		clientW := w
		w = &discardResponseWriter{header: make(http.Header)}
		defer func() {
			clientW.WriteHeader(http.StatusAccepted)
		}()
	}

	if m.translatesToLegacy(cfg) {
		if cfg.legacyListen && req.Method == "subscriptions/listen" && req.IsCall() {
			m.perBackendMetricsRecorded = true
			p := &mcp.SubscriptionsListenParams{}
			params = p
			// Keep the original filter and extension fields for authorization.
			traced := *req
			span, err = parseParamsAndMaybeStartSpan(ctx, m, &traced, p, r.Header)
			if err == nil && cfg.authorization.hasCEL() {
				m.translatedClientParams, err = translatedCELParams(req.Params)
			}
			if err != nil || !validLegacyParams(req.Params) || p.Notifications == nil {
				errType = metrics.MCPErrorInvalidParam
				err = errors.New("invalid subscription parameters")
				onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, err.Error(), req.ID)
				return
			}
			err = m.listenLegacy(ctx, w, r, req, route, p)
			errType = errorType(err)
			return
		}
		switch req.Method {
		case "server/discover", "tools/list", "tools/call":
		case "resources/list", "resources/templates/list", "prompts/list",
			"resources/read", "prompts/get", "completion/complete":
			m.legacyCatalogParams = req.Params
			if cfg.authorization.hasCEL() {
				m.translatedClientParams, err = translatedCELParams(req.Params)
			}
		default:
			errType = metrics.MCPErrorUnsupportedMethod
			err = errors.New("unsupported method on legacy route")
			onRequestError(w, http.StatusNotFound, errCodeMethodNotFound, err.Error(), req.ID)
			return
		}
		if err != nil || !validLegacyParams(req.Params) {
			errType = metrics.MCPErrorInvalidParam
			err = errors.New("unsupported legacy request parameters")
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, err.Error(), req.ID)
			return
		}
		if req.Method == "server/discover" || legacyListMethod(req.Method) {
			// All batches share a deadline, including local admission.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeoutCause(ctx, legacyCatalogTimeout, errSessionBudget)
			defer cancel()
		}
	}

	// Dispatch based on method. Tracing spans are started only for supported
	// methods, matching serveLegacyPOST: parseParamsAndMaybeStartSpan is called
	// inside each case so unknown/removed methods never open a span.
	// Fan-out handlers additionally record per-backend routing via RecordRouteToBackend.
	switch req.Method {
	case "server/discover":
		p := &mcp.DiscoverParams{}
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		params = p
		result, err = m.handleServerDiscover(ctx, w, req, route, span)
	case "tools/list":
		p := &mcp.ListToolsParams{}
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		params = p
		result, err = m.handleModernToolsList(ctx, w, r, req, route, span)
	case "resources/list":
		p := &mcp.ListResourcesParams{}
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		params = p
		result, err = m.handleModernResourcesList(ctx, w, r, req, route, span)
	case "resources/templates/list":
		p := &mcp.ListResourceTemplatesParams{}
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		params = p
		result, err = m.handleModernResourceTemplatesList(ctx, w, r, req, route, span)
	case "prompts/list":
		p := &mcp.ListPromptsParams{}
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		params = p
		result, err = m.handleModernPromptsList(ctx, w, r, req, route, span)
	case "tools/call":
		p := &mcp.CallToolParams{}
		// The tracing helper re-encodes params. Keep the original argument
		// bytes alongside its injected metadata for the legacy adapter.
		original := req.Params
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		if m.translatesToLegacy(cfg) {
			var raw mcp.CallToolParamsRaw
			if err = json.Unmarshal(original, &raw); err != nil {
				errType = metrics.MCPErrorInvalidParam
				onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid tool arguments", req.ID)
				return
			}
			if !legacyArgumentsSafeForCEL(cfg.authorization, raw.Arguments, p.Arguments) {
				errType = metrics.MCPErrorInvalidParam
				err = errors.New("tool arguments exceed CEL numeric precision")
				onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, err.Error(), req.ID)
				return
			}
			raw.Meta = p.Meta
			req.Params, _ = json.Marshal(&raw)
		}
		params = p
		result, err = m.handleModernToolsCall(ctx, w, r, req, route, span)
	case "resources/read":
		p := &mcp.ReadResourceParams{}
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		params = p
		result, err = m.handleModernResourcesRead(ctx, w, r, req, route, span)
	case "prompts/get":
		p := &mcp.GetPromptParams{}
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		params = p
		result, err = m.handleModernPromptsGet(ctx, w, r, req, route, span)
	case "subscriptions/listen":
		p := &mcp.SubscriptionsListenParams{}
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		params = p
		result, err = m.handleSubscriptionsListen(ctx, w, r, req, route, span)
	case "completion/complete":
		p := &mcp.CompleteParams{}
		span, err = parseParamsAndMaybeStartSpan(ctx, m, req, p, r.Header)
		if err != nil {
			errType = metrics.MCPErrorInvalidParam
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid params", req.ID)
			return
		}
		params = p
		result, err = m.handleModernComplete(ctx, w, r, req, route, span)
	default:
		// An id-less unknown method (notifications/progress and the like) is
		// still a notification: accept it and do not invent an error response.
		if !req.ID.IsValid() {
			return
		}
		errType = metrics.MCPErrorUnsupportedMethod
		err = fmt.Errorf("unknown method: %s", req.Method)
		onRequestError(w, http.StatusNotFound, errCodeMethodNotFound, fmt.Sprintf("unknown method: %s", req.Method), req.ID)
		return
	}
	if errType == "" {
		errType = errorType(err)
	}
}

// resolveModernRouteBackends looks up the route and evaluates backendSelector
// against this request. The returned map is the only backend set discovery and
// list fan-out may talk to. Writes 404 (unknown route) or 403 (no matching
// backends) on failure.
//
// Header extraction matches newSession: route-level forwardHeaders are read
// before backendSelector, then per-backend ForwardHeaders are read for the
// selected set only.
func (m *mcpRequestContext) resolveModernRouteBackends(w http.ResponseWriter, route filterapi.MCPRouteName, id jsonrpc.ID) (*mcpProxyConfigRoute, map[filterapi.MCPBackendName]filterapi.MCPBackend, error) {
	routeConfig, ok := m.routes[route]
	if !ok {
		onRequestError(w, http.StatusNotFound, errCodeInvalidParams, "route not found", id)
		return nil, nil, fmt.Errorf("%w: %s", errBackendNotFound, route)
	}

	if m.auto != nil {
		return routeConfig, m.auto.selected, nil
	}

	// 1. extract route level forward headers
	m.extraHeaders = extractForwardHeaders(m.requestHeaders, routeConfig.forwardHeaders)

	// 2. select authorized backends
	selected, err := m.selectAuthorizedBackends(route, routeConfig)
	if err != nil {
		onRequestError(w, http.StatusForbidden, errCodeInvalidRequest, "access denied", id)
		return nil, nil, err
	}

	// 3. extract per-backend forward headers
	m.perBackendExtraHeaders = m.extractPerBackendHeaders(selected)
	m.forwardHeadersResolved = true
	return routeConfig, selected, nil
}

// lookupSelectedBackend returns the named backend from the already-selected
// set produced by resolveModernRouteBackends. Writes 403 if the backend is on
// the route but excluded by backendSelector, or 404 if it is unknown.
func lookupSelectedBackend(w http.ResponseWriter, routeConfig *mcpProxyConfigRoute, selected map[filterapi.MCPBackendName]filterapi.MCPBackend, backendName string, id jsonrpc.ID) (filterapi.MCPBackend, error) {
	if backend, ok := selected[backendName]; ok {
		return backend, nil
	}
	if _, onRoute := routeConfig.backends[backendName]; onRoute {
		onRequestError(w, http.StatusForbidden, errCodeInvalidRequest, "access denied", id)
		return filterapi.MCPBackend{}, errors.New("authorization failed")
	}
	onRequestError(w, http.StatusNotFound, errCodeInvalidParams, fmt.Sprintf("unknown backend %s", backendName), id)
	return filterapi.MCPBackend{}, fmt.Errorf("%w: %s", errBackendNotFound, backendName)
}

// handleServerDiscover fans out server/discover to selected backends, merges results.
//
// This is a fan-out handler: it records per-backend metrics itself and sets
// perBackendMetricsRecorded so the generic recording in serveModernPOST is
// skipped.
func (m *mcpRequestContext) handleServerDiscover(ctx context.Context, w http.ResponseWriter, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.perBackendMetricsRecorded = true
	_, selectedBackends, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}

	var (
		mu           sync.Mutex
		results      []*mcp.DiscoverResult
		instructions []backendInstructions
		wg           sync.WaitGroup
	)
	var earliestExpiry time.Time
	attempted, legacy := 0, 0
	configured := false
	launch := m.catalogLauncher(route, &wg)
	var overloaded bool
	for _, backend := range selectedBackends {
		configured = configured || m.discovery.protocol(route, backend.Name) != ""
		attempted++
		launch(func() {
			backendStartAt := time.Now()
			result, err := m.discoverBackend(ctx, route, backend)
			backendMetrics := m.metrics.WithBackend(backend.Name)
			if err != nil {
				if errors.Is(err, errSessionOverload) {
					mu.Lock()
					overloaded = true
					mu.Unlock()
				}
				m.l.Warn("server/discover failed for backend",
					slog.String("backend", backend.Name),
					slog.String("error", err.Error()))
				backendMetrics.RecordMethodErrorCount(ctx, req.Method, nil, metrics.MCPStatusError)
				backendMetrics.RecordRequestErrorDuration(ctx, backendStartAt, errorType(err), nil)
				// Only a legacy-shaped rejection counts. A transport error, 5xx,
				// or modern-only protocol error has not shown that this backend
				// is pre-2026-07-28, and must not flip the whole route to -32022.
				if errors.Is(err, errBackendNotModern) {
					mu.Lock()
					legacy++
					mu.Unlock()
				}
				return
			}
			backendMetrics.RecordMethodCount(ctx, req.Method, nil)
			backendMetrics.RecordRequestDuration(ctx, backendStartAt, nil)
			mu.Lock()
			if span != nil {
				span.RecordRouteToBackend(backend.Name, "", true)
			}
			if m.discovery.protocol(route, backend.Name) != "" && result.TTLMs > 0 {
				expires := time.Now().Add(time.Duration(result.TTLMs) * time.Millisecond)
				if earliestExpiry.IsZero() || expires.Before(earliestExpiry) {
					earliestExpiry = expires
				}
			}
			results = append(results, result)
			instructions = append(instructions, backendInstructions{backendName: backend.Name, instructions: result.Instructions})
			mu.Unlock()
		})
	}
	wg.Wait()
	if err := m.legacyCatalogError(ctx, route, overloaded); err != nil {
		return rejectLegacySession(w, req.ID, err)
	}
	// -32022 tells the client to fall back to legacy initialize. That claim is
	// only true when every backend we contacted answered as a legacy server.
	// One legacy rejection plus a crash, a 5xx, or a modern-only error leaves
	// the route unclassified, so the client gets a server error instead.
	if len(results) == 0 && attempted > 0 && legacy == attempted {
		writeBackendNotModernError(w, req.ID)
		return handlerResult{}, fmt.Errorf("%w: route %s", errBackendNotModern, route)
	}
	if len(results) == 0 {
		m.l.Error("server/discover failed for all backends", slog.String("route", route))
		onRequestError(w, http.StatusInternalServerError, -32603, "failed to discover any backend", req.ID)
		return handlerResult{}, errors.New("failed to discover any backend")
	}
	merged := mergeDiscoverResults(m.l, results)
	// Other backends may take longer than the remaining lifetime of a hit.
	if !earliestExpiry.IsZero() {
		merged.TTLMs = min(merged.TTLMs, max(0, int(time.Until(earliestExpiry).Milliseconds())))
	}
	// A failed probe must not cause clients to cache an incomplete
	// catalog. Retain successful per-backend entries for the next attempt.
	if configured && len(results) < attempted {
		merged.TTLMs = 0
		merged.CacheScope = "private"
	}
	merged.Instructions = mergeBackendInstructions(aggregatingInstructionsPreamble(len(results)), instructions)
	if m.translatesToLegacy(m.routes[route]) {
		merged.ResultType = "complete"
		return m.writeLegacyCatalog(ctx, w, route, req.ID, merged)
	}
	writeJSONRPCResult(w, req.ID, merged)
	return handlerResult{}, nil
}

// discoverBackend runs only after backend selection. Keep the live path
// unchanged unless the backend explicitly selects a discovery policy.
func (m *mcpRequestContext) discoverBackend(ctx context.Context, route filterapi.MCPRouteName, backend filterapi.MCPBackend) (*mcp.DiscoverResult, error) {
	if m.auto != nil {
		if m.auto.modern {
			return m.auto.discoveries[backend.Name].result()
		}
		return m.discoverLegacy(ctx, route, backend)
	}
	switch protocol := m.discovery.protocol(route, backend.Name); protocol {
	case protocolVersion20250618, protocolVersion20251125:
		if cfg := m.routes[route]; m.translatesToLegacy(cfg) {
			return m.discoverLegacy(ctx, route, backend)
		}
		return nil, errBackendNotModern
	case discoveryAuto, protocolVersion20260728:
		return m.probeBackend(ctx, route, backend, protocol)
	case "":
	default:
		return nil, errDiscoveryFailed
	}
	id, _ := jsonrpc.MakeID(fmt.Sprintf("gw-discover-%s-%d", backend.Name, time.Now().UnixNano()))
	req := &jsonrpc.Request{
		ID:     id,
		Method: "server/discover",
		Params: discoverParams(),
	}

	resultRaw, err := m.sendModernRequest(ctx, req, route, backend)
	if classifyDiscoveryFailure(err) == discoveryLegacyRejection {
		return nil, fmt.Errorf("%w: server/discover rejected: %w", errBackendNotModern, err)
	}
	if err != nil {
		return nil, fmt.Errorf("server/discover request failed: %w", err)
	}

	var result mcp.DiscoverResult
	if err := json.Unmarshal(resultRaw, &result); err != nil {
		return nil, fmt.Errorf("unmarshal DiscoverResult: %w", err)
	}

	return &result, nil
}

// jsonRPCErrorCode returns the code of a raw JSON-RPC error object, or 0.
func jsonRPCErrorCode(raw json.RawMessage) int64 {
	var obj struct {
		Code int64 `json:"code"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.Code
}

// writeBackendNotModernError rejects server/discover when no backend on the
// route speaks 2026-07-28. data.supported lists only legacy versions so clients
// fall back to the initialize handshake.
func writeBackendNotModernError(w http.ResponseWriter, id jsonrpc.ID) {
	writeProtocolError(w, &protocolError{
		Code:    errCodeUnsupportedProtocolVersion,
		Message: fmt.Sprintf("Unsupported protocol version: %q is not supported by any backend on this route", protocolVersion20260728),
		Data: &mcp.UnsupportedProtocolVersionData{
			Supported: legacyProtocolVersions,
			Requested: protocolVersion20260728,
		},
		HTTPStatus: http.StatusBadRequest,
	}, &id)
}

func discoverParams() []byte {
	return []byte(`{"_meta":{` +
		`"` + metaProtocolVersion + `":"` + protocolVersion20260728 + `",` +
		`"` + metaClientInfo + `":{"name":"agent-router","version":"1.0.0"},` +
		`"` + metaClientCapabilities + `":{}` +
		`}}`)
}

// mergeDiscoverResults merges multiple DiscoverResult from route backends into
// a single DiscoverResult representing the gateway's aggregated capabilities.
//
// Capabilities are aggregated using the same union/OR semantics as the stateful
// initialize path
func mergeDiscoverResults(l *slog.Logger, results []*mcp.DiscoverResult) *mcp.DiscoverResult {
	caps := make([]*mcp.ServerCapabilities, 0, len(results))
	cacheables := make([]mcp.Cacheable, 0, len(results))
	backends := make([]backendReportedVersions, 0, len(results))
	for i, r := range results {
		if r == nil {
			continue
		}
		caps = append(caps, r.Capabilities)
		cacheables = append(cacheables, r.Cacheable)
		backends = append(backends, backendReportedVersions{
			name:     fmt.Sprintf("backend[%d]", i),
			versions: r.SupportedVersions,
		})
	}
	ttlMs, cacheScope := mergeCachingHintsFromBackends(cacheables)

	// Negotiate a single protocol version across backends using the same
	// shared logic as the legacy initialize path. The modern flow always
	// speaks 2026-07-28 with clients, so cap the negotiation at that version.
	versions := []string{mergedProtocolVersion(l, protocolVersion20260728, backends)}
	return &mcp.DiscoverResult{
		SupportedVersions: versions,
		Capabilities:      unionServerCapabilities(caps),
		Cacheable: mcp.Cacheable{
			TTLMs:      ttlMs,
			CacheScope: cacheScope,
		},
	}
}

// handleModernToolsList handles tools/list on the modern stateless path (P1.7).
//
// Fan-out handler: records per-backend metrics itself and sets
// perBackendMetricsRecorded.
func (m *mcpRequestContext) handleModernToolsList(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.perBackendMetricsRecorded = true

	// mergeToolsList reads per-caller headers from m.requestHeaders for authorization.
	// In production this is set at construction (== r.Header); ensure it is populated
	// even when this handler is invoked directly (e.g. in tests) so auth stays enforced.
	m.requestHeaders = r.Header

	_, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}

	if m.translatesToLegacy(m.routes[route]) {
		return aggregateLegacyList(ctx, m, w, req, route, selected, span, m.mergeToolsList, "tools",
			func(r *mcp.ListToolsResult) *[]*mcp.Tool { return &r.Tools })
	}
	responses, err := sendToAllModernBackendsAndAggregateResponses[mcp.ListToolsResult](ctx, m, req, route, selected, span)
	if err != nil {
		onRequestError(w, http.StatusInternalServerError, -32603, "failed to list tools for all backends", req.ID)
		return handlerResult{}, err
	}
	result := m.mergeToolsList(&session{route: route}, responses)
	if span != nil {
		span.RecordListResult(result)
		span.AddEvent(req.Method + " aggregation end")
	}
	writeJSONRPCResult(w, req.ID, &result)
	return handlerResult{}, nil
}

// handleModernResourcesList handles resources/list (P1.7 fan-out).
//
// Fan-out handler: records per-backend metrics itself and sets
// perBackendMetricsRecorded.
func (m *mcpRequestContext) handleModernResourcesList(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.perBackendMetricsRecorded = true
	m.requestHeaders = r.Header

	routeConfig, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}

	authorized := m.authorizedModernBackends(routeConfig, req, selected, &mcp.ListResourcesParams{})
	if m.translatesToLegacy(routeConfig) {
		return aggregateLegacyList(ctx, m, w, req, route, authorized, span, m.mergeResourceList, "resources",
			func(r *mcp.ListResourcesResult) *[]*mcp.Resource { return &r.Resources })
	}
	if len(authorized) == 0 {
		// The authorization policy denies this method on every selected backend: answer with
		// an empty list without contacting any backend, as the legacy fan-out does.
		writeJSONRPCResult(w, req.ID, m.mergeResourceList(&session{route: route}, nil))
		return handlerResult{}, nil
	}
	responses, err := sendToAllModernBackendsAndAggregateResponses[mcp.ListResourcesResult](ctx, m, req, route, authorized, span)
	if err != nil {
		onRequestError(w, http.StatusInternalServerError, -32603, "failed to list resources for all backends", req.ID)
		return handlerResult{}, err
	}
	result := m.mergeResourceList(&session{route: route}, responses)
	if span != nil {
		span.RecordListResult(result)
		span.AddEvent(req.Method + " aggregation end")
	}
	writeJSONRPCResult(w, req.ID, &result)
	return handlerResult{}, nil
}

// handleModernResourceTemplatesList handles resources/templates/list (P1.7 fan-out).
// Fans out to all backends and namespaces each template's uriTemplate with the
// backend prefix, mirroring resources/list.
func (m *mcpRequestContext) handleModernResourceTemplatesList(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.perBackendMetricsRecorded = true
	m.requestHeaders = r.Header

	routeConfig, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}
	authorized := m.authorizedModernBackends(routeConfig, req, selected, &mcp.ListResourceTemplatesParams{})
	if m.translatesToLegacy(routeConfig) {
		return aggregateLegacyList(ctx, m, w, req, route, authorized, span, m.mergeResourcesTemplateList, "resourceTemplates",
			func(r *mcp.ListResourceTemplatesResult) *[]*mcp.ResourceTemplate { return &r.ResourceTemplates })
	}
	if len(authorized) == 0 {
		// The authorization policy denies this method on every selected backend: answer with
		// an empty list without contacting any backend, as the legacy fan-out does.
		writeJSONRPCResult(w, req.ID, m.mergeResourcesTemplateList(&session{route: route}, nil))
		return handlerResult{}, nil
	}
	responses, err := sendToAllModernBackendsAndAggregateResponses[mcp.ListResourceTemplatesResult](ctx, m, req, route, authorized, span)
	if err != nil {
		onRequestError(w, http.StatusInternalServerError, -32603, "failed to list resource templates for all backends", req.ID)
		return handlerResult{}, err
	}
	result := m.mergeResourcesTemplateList(&session{route: route}, responses)
	if span != nil {
		span.RecordListResult(result)
		span.AddEvent(req.Method + " aggregation end")
	}
	writeJSONRPCResult(w, req.ID, &result)
	return handlerResult{}, nil
}

// handleModernPromptsList handles prompts/list (P1.7 fan-out).
//
// Fan-out handler: records per-backend metrics itself and sets
// perBackendMetricsRecorded.
func (m *mcpRequestContext) handleModernPromptsList(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.perBackendMetricsRecorded = true
	m.requestHeaders = r.Header

	routeConfig, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}

	authorized := m.authorizedModernBackends(routeConfig, req, selected, &mcp.ListPromptsParams{})
	if m.translatesToLegacy(routeConfig) {
		return aggregateLegacyList(ctx, m, w, req, route, authorized, span, m.mergePromptsList, "prompts",
			func(r *mcp.ListPromptsResult) *[]*mcp.Prompt { return &r.Prompts })
	}
	if len(authorized) == 0 {
		// The authorization policy denies this method on every selected backend: answer with
		// an empty list without contacting any backend, as the legacy fan-out does.
		writeJSONRPCResult(w, req.ID, m.mergePromptsList(&session{route: route}, nil))
		return handlerResult{}, nil
	}
	responses, err := sendToAllModernBackendsAndAggregateResponses[mcp.ListPromptsResult](ctx, m, req, route, authorized, span)
	if err != nil {
		onRequestError(w, http.StatusInternalServerError, -32603, "failed to list prompts for all backends", req.ID)
		return handlerResult{}, err
	}
	result := m.mergePromptsList(&session{route: route}, responses)
	if span != nil {
		span.RecordListResult(result)
		span.AddEvent(req.Method + " aggregation end")
	}
	writeJSONRPCResult(w, req.ID, &result)
	return handlerResult{}, nil
}

// handleModernToolsCall handles tools/call on the modern stateless path (P1.5).
// Routes to the single backend identified by the backend__toolName prefix.
func (m *mcpRequestContext) handleModernToolsCall(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.requestHeaders = r.Header

	routeConfig, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}

	// Extract tool name from params.
	var params mcp.CallToolParams
	if err = json.Unmarshal(req.Params, &params); err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid tools/call params", req.ID)
		return handlerResult{}, fmt.Errorf("invalid tools/call params: %w", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()})
	}

	// Resolve the backend: Never-mode backends expose bare tool names (resolved
	// via the static, per-route neverModeToolIndex computed at config load), so
	// try that first and fall back to parsing the "<backend>__<tool>" prefix.
	// This mirrors legacy handleToolCallRequest so both eras route identically.
	var (
		backendName, upstreamName string
		resolvedFromIndex         bool
	)
	if indexedBackend, inIndex := routeConfig.neverModeToolIndex[params.Name]; inIndex {
		backendName, upstreamName, resolvedFromIndex = indexedBackend, params.Name, true
	}
	if !resolvedFromIndex {
		backendName, upstreamName, err = upstreamResourceName(params.Name)
		if err != nil {
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid tool name: %v", err), req.ID)
			return handlerResult{}, fmt.Errorf("%w: %s", errInvalidToolName, params.Name)
		}
	}
	result := handlerResult{backendName: backendName}

	backend, err := lookupSelectedBackend(w, routeConfig, selected, backendName, req.ID)
	if err != nil {
		return result, err
	}

	// Enforce per-route tool selector filters.
	if selector := routeConfig.toolSelectors[backendName]; selector != nil && !selector.allows(upstreamName) {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid tool name: %s", upstreamName), req.ID)
		return result, fmt.Errorf("%w: %s", errInvalidToolName, upstreamName)
	}

	// Enforce per-route authorization (same semantics as legacy path).
	if routeConfig.authorization != nil {
		httpPath := ""
		if r.URL != nil {
			httpPath = r.URL.Path
		}
		allowed, requiredScopes := m.authorizeRequest(routeConfig.authorization, &authorizationRequest{
			Headers:    r.Header,
			HTTPMethod: r.Method,
			Host:       r.Host,
			HTTPPath:   httpPath,
			MCPMethod:  req.Method,
			Backend:    backendName,
			Tool:       upstreamName,
			Params:     &params,
		})
		if !allowed {
			// Include a scope challenge when available. The resource_metadata URL is
			// derived from this request so it names the host the client reached.
			if len(requiredScopes) > 0 {
				var metadataURL string
				if routeConfig.prm != nil {
					metadataURL = resourceMetadataURL(r, routeConfig.prm, externalPath(r))
				}
				if challenge := buildInsufficientScopeHeader(requiredScopes, metadataURL); challenge != "" {
					w.Header().Set("WWW-Authenticate", challenge)
				}
			}
			onRequestError(w, http.StatusForbidden, errCodeInvalidRequest, "access denied", req.ID)
			return result, errors.New("authorization failed")
		}
	}

	params.Name = upstreamName
	if m.translatesToLegacy(routeConfig) {
		return m.callLegacy(ctx, w, route, backend, req, &params, result, span)
	}
	rewrittenParams, err := json.Marshal(params)
	if err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid tools/call params: %v", err), req.ID)
		return result, fmt.Errorf("invalid tools/call params: %w", err)
	}
	req.Params = rewrittenParams

	// Send and proxy (P1.9: MRTR passthrough). Re-prefix any resource URIs the
	// backend returned (ResourceLink / EmbeddedResource entries and _meta) back
	// into the gateway's downstream namespace, matching legacy maybeResponseModify.
	// Interim MRTR results (resultType: "input_required") are passed through verbatim.
	return m.sendModernRequestAndProxy(ctx, w, req, route, backend, result, span,
		func(resp json.RawMessage) (json.RawMessage, bool) {
			return rewriteToolsCallResult(resp, backendName)
		})
}

// handleModernResourcesRead handles resources/read (P1.5 single-target).
func (m *mcpRequestContext) handleModernResourcesRead(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.requestHeaders = r.Header

	routeConfig, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}

	var params mcp.ReadResourceParams
	if err = json.Unmarshal(req.Params, &params); err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid resources/read params", req.ID)
		return handlerResult{}, fmt.Errorf("invalid resources/read params: %w", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()})
	}

	backendName, upstreamURI, err := upstreamResourceURI(params.URI)
	if err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid resource URI: %v", err), req.ID)
		return handlerResult{}, fmt.Errorf("%w: %s", errInvalidResourceURI, params.URI)
	}
	result := handlerResult{backendName: backendName}

	backend, err := lookupSelectedBackend(w, routeConfig, selected, backendName, req.ID)
	if err != nil {
		return result, err
	}
	if !m.authorizeModernMethod(w, r, req, routeConfig, backendName, &params) {
		return result, errAuthorizationDenied
	}

	params.URI = upstreamURI
	if m.translatesToLegacy(routeConfig) {
		return m.callLegacy(ctx, w, route, backend, req, &params, result, span)
	}
	rewrittenParams, err := json.Marshal(params)
	if err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid resources/read params: %v", err), req.ID)
		return result, fmt.Errorf("invalid resources/read params: %w", err)
	}
	req.Params = rewrittenParams

	// Send and proxy. Re-prefix content URIs back to downstream form so clients
	// see consistent namespaced URIs, and ensure caching hints are present.
	// Interim MRTR results (resultType: "input_required") are not cacheable and
	// pass through verbatim, so only complete results are rewritten.
	return m.sendModernRequestAndProxy(ctx, w, req, route, backend, result, span,
		func(resp json.RawMessage) (json.RawMessage, bool) {
			return rewriteResourcesReadResult(resp, backendName, routeHasAuthorization(routeConfig))
		})
}

// rewriteResourcesReadResult re-prefixes content URIs and injects caching hints
// on a complete resources/read result. Per the MCP caching SEP, servers MUST
// include ttlMs/cacheScope on resultType:"complete" resources/read responses;
// interim MRTR results (resultType:"input_required") are not cacheable and are
// left untouched. URI rewriting is shared with legacy via
// rewriteResourcesReadContentsURIs so unknown fields are preserved.
// Returns (rewritten, true) for a complete result, or (nil, false) when the
// caller should pass the result through verbatim.
//
// https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/caching#cacheable-results
//
// forcePrivate marks the result as private regardless of the backend's cacheScope. It is set when
// the route has an authorization policy: the content was only returned because this caller was
// authorized, so a shared cache must not serve it to other callers.
func rewriteResourcesReadResult(result json.RawMessage, backendName string, forcePrivate bool) (json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(result, &m) != nil {
		return nil, false
	}
	// Non-complete (input_required) results are not cacheable; leave untouched.
	if rt, ok := m["resultType"]; ok {
		var s string
		if json.Unmarshal(rt, &s) == nil && s != "" && s != "complete" {
			return nil, false
		}
	}
	if _, ok := m["inputRequests"]; ok {
		return nil, false
	}

	_ = rewriteResourcesReadContentsURIs(m, backendName)

	// Inject caching hints when the backend omits them (or sends an empty
	// cacheScope from a zero-value Cacheable). ttlMs defaults to 0 (immediately
	// stale); cacheScope defaults to "private" because resources/read content
	// is typically caller-specific.
	// https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/caching#cacheable-results
	if raw, ok := m["ttlMs"]; !ok || string(raw) == "null" {
		m["ttlMs"] = json.RawMessage(strconv.Itoa(defaultTTLMs))
	}
	if raw, ok := m["cacheScope"]; forcePrivate || !ok || string(raw) == "null" || string(raw) == `""` {
		scope, _ := json.Marshal(defaultResourcesReadCacheScope)
		m["cacheScope"] = scope
	}

	out, err := json.Marshal(m)
	if err != nil {
		return nil, false
	}
	return out, true
}

// handleModernPromptsGet handles prompts/get (P1.5 single-target).
func (m *mcpRequestContext) handleModernPromptsGet(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.requestHeaders = r.Header

	routeConfig, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}

	var params mcp.GetPromptParams
	if err = json.Unmarshal(req.Params, &params); err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid prompts/get params", req.ID)
		return handlerResult{}, fmt.Errorf("invalid prompts/get params: %w", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()})
	}

	// Never-mode backends may expose bare prompt names (via neverModePromptIndex),
	// otherwise the "<backend>__<prompt>" prefix is parsed. Shared with legacy via
	// resolvePromptBackend so both eras resolve names identically.
	backendName, upstreamName, err := m.resolvePromptBackend(route, params.Name)
	if err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid prompt name: %v", err), req.ID)
		return handlerResult{}, fmt.Errorf("%w: %s", errInvalidPromptName, params.Name)
	}
	result := handlerResult{backendName: backendName}

	backend, err := lookupSelectedBackend(w, routeConfig, selected, backendName, req.ID)
	if err != nil {
		return result, err
	}

	// Enforce per-route prompt selector filters (parity with the tools/call path).
	if selector := routeConfig.promptSelectors[backendName]; selector != nil && !selector.allows(upstreamName) {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid prompt name: %s", upstreamName), req.ID)
		return result, fmt.Errorf("%w: %s", errInvalidPromptName, upstreamName)
	}
	if !m.authorizeModernMethod(w, r, req, routeConfig, backendName, &params) {
		return result, errAuthorizationDenied
	}

	params.Name = upstreamName
	if m.translatesToLegacy(routeConfig) {
		return m.callLegacy(ctx, w, route, backend, req, &params, result, span)
	}
	rewrittenParams, err := json.Marshal(params)
	if err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid prompts/get params: %v", err), req.ID)
		return result, fmt.Errorf("invalid prompts/get params: %w", err)
	}
	req.Params = rewrittenParams

	// Re-prefix resource URIs in message content and _meta into the gateway's
	// downstream namespace, matching tools/call. A bare URI cannot be routed by
	// a later resources/read. Interim MRTR results pass through verbatim.
	return m.sendModernRequestAndProxy(ctx, w, req, route, backend, result, span,
		func(resp json.RawMessage) (json.RawMessage, bool) {
			return rewritePromptsGetResult(resp, backendName)
		})
}

// handleModernComplete handles completion/complete (P1.5 single-target).
func (m *mcpRequestContext) handleModernComplete(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.requestHeaders = r.Header

	routeConfig, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}

	var params mcp.CompleteParams
	if err = json.Unmarshal(req.Params, &params); err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid completion/complete params", req.ID)
		return handlerResult{}, fmt.Errorf("invalid completion/complete params: %w", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()})
	}
	if params.Ref == nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "completion/complete requires a ref", req.ID)
		return handlerResult{}, errors.New("completion/complete requires a ref")
	}
	// Authorization sees the params as sent by the client, before the ref is unprefixed below.
	authzParams := params
	authzRef := *params.Ref
	authzParams.Ref = &authzRef

	// completion/complete targets a specific prompt or resource by ref. Resolve
	// the owning backend from the ref and unprefix it, matching legacy
	// handleCompletionComplete. Either Name (ref/prompt) or URI (ref/resource)
	// carries the namespaced identifier depending on Ref.Type.
	// https://modelcontextprotocol.io/specification/2026-07-28
	var backendName string
	switch params.Ref.Type {
	case "ref/prompt":
		backendName, params.Ref.Name, err = m.resolvePromptBackend(route, params.Ref.Name)
		if err != nil {
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid ref %s: %v", params.Ref.Name, err), req.ID)
			return handlerResult{}, fmt.Errorf("%w: %s", errInvalidPromptName, params.Ref.Name)
		}
	case "ref/resource":
		backendName, params.Ref.URI, err = upstreamResourceURI(params.Ref.URI)
		if err != nil {
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid ref %s: %v", params.Ref.URI, err), req.ID)
			return handlerResult{}, fmt.Errorf("%w: %s", errInvalidResourceURI, params.Ref.URI)
		}
	default:
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("unsupported ref type: %s", params.Ref.Type), req.ID)
		return handlerResult{}, fmt.Errorf("unsupported completion ref type: %s", params.Ref.Type)
	}
	result := handlerResult{backendName: backendName}

	backend, err := lookupSelectedBackend(w, routeConfig, selected, backendName, req.ID)
	if err != nil {
		return result, err
	}

	// Enforce per-route prompt selector filters (parity with prompts/get).
	// params.Ref.Name is already the upstream name from resolvePromptBackend.
	if params.Ref.Type == "ref/prompt" {
		if selector := routeConfig.promptSelectors[backendName]; selector != nil && !selector.allows(params.Ref.Name) {
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid prompt name: %s", params.Ref.Name), req.ID)
			return result, fmt.Errorf("%w: %s", errInvalidPromptName, params.Ref.Name)
		}
	}
	if !m.authorizeModernMethod(w, r, req, routeConfig, backendName, &authzParams) {
		return result, errAuthorizationDenied
	}

	if m.translatesToLegacy(routeConfig) {
		return m.callLegacy(ctx, w, route, backend, req, &params, result, span)
	}
	rewrittenParams, err := json.Marshal(&params)
	if err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid completion/complete params: %v", err), req.ID)
		return result, fmt.Errorf("invalid completion/complete params: %w", err)
	}
	req.Params = rewrittenParams

	return m.sendModernRequestAndProxy(ctx, w, req, route, backend, result, span, nil)
}

// listenKeepAliveInterval bounds how long subscriptions/listen holds the HTTP
// status line while waiting for every backend to acknowledge. On the first
// tick with a stream already open, headers are written and the merged
// acknowledgement is emitted from whatever has arrived. Tests shorten it.
var listenKeepAliveInterval = 15 * time.Second

// handleSubscriptionsListen handles subscriptions/listen (P1.8).
// Opens SSE streams to backends and merges notification events.
//
// This is a long-lived streaming handler, not a request/response call, so it
// does not fit the request-duration metric shape. It sets
// perBackendMetricsRecorded to skip the generic recording in serveModernPOST,
// mirroring how the legacy path treats streaming/notification methods.
//
// Resource subscription URIs are gateway-namespaced (backend+scheme://…). Before
// fan-out they are partitioned by owning backend and sent upstream unprefixed,
// matching every other single-target handler. Notifications are filtered against
// the client's original opt-ins before forwarding.
func (m *mcpRequestContext) handleSubscriptionsListen(ctx context.Context, w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route filterapi.MCPRouteName, span tracingapi.MCPSpan) (handlerResult, error) {
	m.perBackendMetricsRecorded = true
	m.requestHeaders = r.Header

	routeConfig, selected, err := m.resolveModernRouteBackends(w, route, req.ID)
	if err != nil {
		return handlerResult{}, err
	}

	var params mcp.SubscriptionsListenParams
	if err = json.Unmarshal(req.Params, &params); err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid subscriptions/listen params", req.ID)
		return handlerResult{}, fmt.Errorf("invalid subscriptions/listen params: %w", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()})
	}

	intent, perBackendURIs, err := partitionResourceSubscriptions(params.Notifications)
	if err != nil {
		onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, fmt.Sprintf("invalid resource subscription URI: %v", err), req.ID)
		return handlerResult{}, err
	}
	for backendName := range perBackendURIs {
		if _, err := lookupSelectedBackend(w, routeConfig, selected, backendName, req.ID); err != nil {
			return handlerResult{}, err
		}
	}
	// Only backends the route's authorization policy allows for subscriptions/listen are
	// contacted. Subscribing to a resource on a denied backend is rejected outright, like
	// resources/read (including the insufficient_scope challenge); list_changed opt-ins
	// silently skip denied backends, like list fan-out.
	for backendName := range perBackendURIs {
		if !m.authorizeModernMethod(w, r, req, routeConfig, backendName, &params) {
			return handlerResult{}, errAuthorizationDenied
		}
	}
	authorized := m.authorizedModernBackends(routeConfig, req, selected, &mcp.SubscriptionsListenParams{})

	wantListChanged := intent.toolsListChanged || intent.promptsListChanged || intent.resourcesListChanged

	// Fan out a per-backend listen request: only backends that own a subscribed
	// URI (or that must receive list_changed opt-ins) are contacted, and each
	// sees bare upstream URIs rather than gateway-namespaced ones.
	// Opens run concurrently — m.client has no timeout, so a serial Do would let
	// one stalled backend block contacting the rest and delay the merge loop /
	// keep-alive ticker indefinitely. Forward headers are resolved once first
	// (same pattern as list/discover fan-out).
	m.ensureForwardHeadersResolved(route)
	events := make(chan *sseEvent)
	type listenOpenResult struct {
		backend   filterapi.MCPBackend
		resp      *http.Response
		rejection *backendJSONRPCError
	}
	var openTargets []struct {
		backend filterapi.MCPBackend
		uris    []string
	}
	for _, backend := range authorized {
		uris := perBackendURIs[backend.Name]
		if len(uris) == 0 && !wantListChanged {
			continue
		}
		openTargets = append(openTargets, struct {
			backend filterapi.MCPBackend
			uris    []string
		}{backend: backend, uris: uris})
	}
	attempted := len(openTargets)
	opens := make(chan listenOpenResult, attempted)
	for _, target := range openTargets {
		backend, uris := target.backend, target.uris
		go func() {
			backendParams := buildBackendListenParams(&params, uris)
			paramsBytes, marshalErr := json.Marshal(backendParams)
			if marshalErr != nil {
				opens <- listenOpenResult{backend: backend}
				return
			}
			backendReq := &jsonrpc.Request{
				Method: req.Method,
				ID:     req.ID,
				Params: paramsBytes,
			}
			body, encErr := jsonrpc.EncodeMessage(backendReq)
			if encErr != nil {
				opens <- listenOpenResult{backend: backend}
				return
			}
			httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, m.backendListenerAddr, bytes.NewReader(body))
			if reqErr != nil {
				opens <- listenOpenResult{backend: backend}
				return
			}
			addMCPHeaders(httpReq, backendReq, modernParamsForHeaderMetadata(backendReq), route, backend.Name)
			m.applyLogHeaderMappings(httpReq, backendReq)
			m.applyOriginalPathHeaders(httpReq)
			m.applyForwardHeaders(httpReq, route, backend)
			httpReq.Header.Set("Content-Type", "application/json")
			httpReq.Header.Set("Accept", "text/event-stream")
			httpReq.Header.Set(mcpProtocolVersionHeader, protocolVersion20260728)
			httpReq.Header.Set(mcpMethodHeader, "subscriptions/listen")
			httpReq.Header.Set(internalapi.MCPBackendHeader, backend.Name)
			httpReq.Header.Set(internalapi.MCPRouteHeader, route)

			resp, doErr := m.client.Do(httpReq)
			if doErr != nil {
				m.l.Warn("subscriptions/listen failed", slog.String("backend", backend.Name), slog.String("error", doErr.Error()))
				opens <- listenOpenResult{backend: backend}
				return
			}
			if resp.StatusCode != http.StatusOK {
				statusErr := backendHTTPStatusError(resp)
				_ = resp.Body.Close()
				m.l.Warn("subscriptions/listen rejected by backend",
					slog.String("backend", backend.Name),
					slog.Int("status", resp.StatusCode),
					slog.String("error", statusErr.Error()))
				var structured *backendJSONRPCError
				if errors.As(statusErr, &structured) {
					opens <- listenOpenResult{backend: backend, rejection: structured}
					return
				}
				opens <- listenOpenResult{backend: backend}
				return
			}
			opens <- listenOpenResult{backend: backend, resp: resp}
		}()
	}

	// Tracks per-backend accept/reject/ack so the merge loop can emit one
	// gateway-level acknowledgement after every established stream responds.
	fanout := newSubscriptionFanout()
	var (
		readerWG    sync.WaitGroup
		established int
		opensLeft   = attempted
		// First structured non-200 rejection. Forwarded when no stream opens, so a
		// 400/-32602 from the backend is not replaced by a generic 502/-32603.
		rejection *backendJSONRPCError
		// closeEventsOnce ensures events is closed after every open attempt has
		// finished and every accepted stream's reader has exited.
		closeEventsOnce sync.Once
	)
	closeEventsWhenReady := func() {
		if opensLeft != 0 {
			return
		}
		closeEventsOnce.Do(func() {
			go func() {
				readerWG.Wait()
				close(events)
			}()
		})
	}
	if attempted == 0 {
		close(events)
	}

	startListenReader := func(backend filterapi.MCPBackend, resp *http.Response) {
		established++
		fanout.track(backend.Name)
		if span != nil {
			span.RecordRouteToBackend(backend.Name, "", true)
		}
		backendName := backend.Name
		readerWG.Go(func() {
			defer resp.Body.Close()
			parser := newSSEEventParser(resp.Body, backendName)
			for {
				event, err := parser.next()
				if event != nil {
					select {
					case events <- event:
					case <-ctx.Done():
						return
					}
				}
				if err != nil {
					return
				}
			}
		})
	}
	handleListenOpen := func(open listenOpenResult) {
		opensLeft--
		if open.resp != nil {
			startListenReader(open.backend, open.resp)
			closeEventsWhenReady()
			return
		}
		if open.rejection != nil && rejection == nil {
			rejection = open.rejection
		}
		closeEventsWhenReady()
	}

	// SSE headers stay unwritten until the merged acknowledgement (or, if none
	// ever arrives, the first queued event / completion) is sent. The first
	// keep-alive also releases them when a stream is already open, so one
	// silent backend cannot hold the status line past the deadline.
	// A backend can return HTTP 200 and then reject the listen with a JSON-RPC
	// error; if every established stream does that, the client still gets a
	// JSON-RPC error instead of a synthesized resultType:"complete".
	headersSent := false
	// Once set, stop waiting for every backend and emit the one gateway ack from
	// whatever has arrived. The subscriptions spec requires that acknowledgement
	// to be the first (and only) ack for this subscriptionId, so backends that
	// ack after this point are dropped by design — see recordAck.
	ackWaitExpired := false
	flusher, _ := w.(http.Flusher)
	writeListenHeaders := func() {
		if headersSent {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		headersSent = true
		if flusher != nil {
			flusher.Flush()
		}
	}
	flushPending := func() {
		pending := fanout.pending
		fanout.pending = nil
		for _, event := range pending {
			event.writeAndMaybeFlush(w)
		}
	}
	writeAck := func(params map[string]any) {
		// The ack is the first message on the stream. Queued notifications
		// follow it.
		writeListenHeaders()
		writeSSENotification(w, "notifications/subscriptions/acknowledged", params)
		flushPending()
		if flusher != nil {
			flusher.Flush()
		}
	}
	maybeWriteMergedAck := func() {
		// Wait until every open attempt has settled so a fast backend's ack
		// cannot be treated as "all established" while another Do is still in
		// flight and has not yet been tracked.
		if opensLeft > 0 {
			return
		}
		params, ok := fanout.takeMergedAckIfReady()
		if !ok {
			return
		}
		writeAck(params)
	}
	// writeArrivedAck emits the single gateway acknowledgement from acks
	// received so far, without waiting for backends that are still silent.
	// Used on the header deadline and when every stream has ended. Callers
	// must not expect a second ack for late arrivals afterward.
	writeArrivedAck := func() {
		params, ok := fanout.takeMergedAckFromArrivals()
		if !ok {
			return
		}
		writeAck(params)
	}

	// Merge loop: accept concurrent open results, forward rewritten events, and
	// send keep-alives while idle. Non-ack events are queued until the merged
	// acknowledgement is written so it stays the first message. When all
	// backends close (gracefully or otherwise), the gateway writes a completion
	// result per the subscriptions spec before returning, unless every stream
	// rejected the subscription or every open failed.
	keepAlive := time.NewTicker(listenKeepAliveInterval)
	defer keepAlive.Stop()
	done := ctx.Done()
	opensCh := opens
	if attempted == 0 {
		opensCh = nil
	}
	writeAllOpensFailed := func() (handlerResult, error) {
		if rejection != nil {
			status := rejection.status
			if status == 0 {
				status = http.StatusBadGateway
			}
			writeBackendJSONRPCErrorWithStatus(w, req.ID, rejection.raw, status)
			return handlerResult{}, rejection
		}
		err := fmt.Errorf("subscriptions/listen: all %d backend(s) failed", attempted)
		onRequestError(w, http.StatusBadGateway, int(jsonrpc.CodeInternalError), err.Error(), req.ID)
		return handlerResult{}, err
	}
	for {
		select {
		case <-done:
			// Client disconnected — on Streamable HTTP this IS the
			// cancellation signal per the spec. Reader goroutines close their
			// response bodies on exit, tearing down backend streams.
			return handlerResult{}, nil
		case open := <-opensCh:
			handleListenOpen(open)
			if opensLeft == 0 {
				opensCh = nil
				if attempted > 0 && established == 0 {
					return writeAllOpensFailed()
				}
			}
		case event, ok := <-events:
			if !ok {
				if attempted > 0 && established == 0 {
					return writeAllOpensFailed()
				}
				if fanout.allEstablishedRejected(established) {
					// Deliver anything already queued, then the terminal error.
					if len(fanout.pending) > 0 {
						writeListenHeaders()
						flushPending()
					}
					err := fmt.Errorf("subscriptions/listen: all %d backend(s) failed", established)
					if headersSent {
						writeModernSSEError(w, req.ID, &backendJSONRPCError{raw: fanout.firstErr})
						return handlerResult{}, err
					}
					writeBackendJSONRPCError(w, req.ID, fanout.firstErr)
					return handlerResult{}, err
				}
				// Every stream has finished. Emit the ack (complete, or from
				// whoever responded) before queued notifications, then a
				// graceful completion so nothing buffered is dropped when no
				// ack ever arrives.
				// https://modelcontextprotocol.io/specification/2026-07-28/basic/patterns/subscriptions#graceful-closure
				maybeWriteMergedAck()
				writeArrivedAck()
				if len(fanout.pending) > 0 {
					writeListenHeaders()
					flushPending()
				}
				writeListenHeaders()
				writeSSECompletionResult(w, req.ID)
				if flusher != nil {
					flusher.Flush()
				}
				return handlerResult{}, nil
			}
			if m.forwardSubscriptionEvent(route, event, intent, fanout) {
				if fanout.mergedAckEmitted {
					writeListenHeaders()
					event.writeAndMaybeFlush(w)
				} else {
					fanout.pending = append(fanout.pending, event)
				}
			}
			if ackWaitExpired {
				writeArrivedAck()
			} else {
				maybeWriteMergedAck()
			}
		case <-keepAlive.C:
			if !headersSent {
				// First tick with an open stream: release the status line and
				// the one gateway ack from whatever has arrived. Late backend
				// acks after this are dropped (spec: one ack, first message).
				if established > 0 {
					ackWaitExpired = true
					writeListenHeaders()
					writeArrivedAck()
				}
				continue
			}
			_, _ = w.Write([]byte(": keep-alive\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// partitionResourceSubscriptions splits gateway-namespaced resource subscription
// URIs by owning backend, returning the client's intent (namespaced URIs + list
// flags) and a per-backend list of bare upstream URIs. URIs that do not parse
// fail the request; callers must still verify each backend is selected.
func partitionResourceSubscriptions(notifs *mcp.NotificationSubscriptions) (subscriptionListenIntent, map[filterapi.MCPBackendName][]string, error) {
	intent := subscriptionListenIntent{resourceURIs: make(map[string]struct{})}
	perBackend := make(map[filterapi.MCPBackendName][]string)
	if notifs == nil {
		return intent, perBackend, nil
	}
	intent.toolsListChanged = notifs.ToolsListChanged
	intent.promptsListChanged = notifs.PromptsListChanged
	intent.resourcesListChanged = notifs.ResourcesListChanged

	for _, uri := range notifs.ResourceSubscriptions {
		backendName, upstreamURI, err := upstreamResourceURI(uri)
		if err != nil {
			return subscriptionListenIntent{}, nil, fmt.Errorf("%w: %s", err, uri)
		}
		intent.resourceURIs[uri] = struct{}{}
		perBackend[backendName] = append(perBackend[backendName], upstreamURI)
	}
	return intent, perBackend, nil
}

// buildBackendListenParams copies the client listen params with resource
// subscriptions replaced by the bare upstream URIs for one backend.
func buildBackendListenParams(client *mcp.SubscriptionsListenParams, upstreamURIs []string) *mcp.SubscriptionsListenParams {
	out := &mcp.SubscriptionsListenParams{Meta: client.Meta}
	if client.Notifications == nil {
		return out
	}
	n := *client.Notifications
	n.ResourceSubscriptions = append([]string(nil), upstreamURIs...)
	out.Notifications = &n
	return out
}

// forwardSubscriptionEvent rewrites one SSE event and reports whether the
// caller should write it. resources/updated URIs are re-prefixed into the
// gateway namespace; notifications the client did not opt into are dropped.
// A successful JSON-RPC response is the backend's own graceful completion
// and is swallowed so the gateway can emit one resultType:"complete" after
// every stream ends. A JSON-RPC error is logged and recorded on fanout; it
// is not forwarded. notifications/cancelled from a backend (server-initiated
// teardown) is forwarded to the client.
// Returns true when event.messages now holds something to write.
func (m *mcpRequestContext) forwardSubscriptionEvent(route filterapi.MCPRouteName, event *sseEvent, intent subscriptionListenIntent, fanout *subscriptionFanout) bool {
	kept := event.messages[:0]
	for _, msg := range event.messages {
		switch v := msg.(type) {
		case *jsonrpc.Response:
			if v != nil && v.Error != nil {
				// HTTP 200 only means the stream opened. An error object is
				// the backend rejecting the subscription.
				m.l.Warn("subscriptions/listen rejected by backend",
					slog.String("backend", event.backend),
					slog.String("error", v.Error.Error()))
				fanout.reject(event.backend, jsonRPCErrorRaw(v.Error))
				continue
			}
			// Successful completion. Swallow it; the gateway emits its own
			// once all backend streams end.
			fanout.accept(event.backend)
			continue
		case *jsonrpc.Request:
			if v == nil {
				continue
			}
			// Any notification means this backend accepted the listen, even
			// when the client did not opt into that notification.
			fanout.accept(event.backend)
			if m.discovery != nil && !v.IsCall() {
				switch v.Method {
				case "notifications/tools/list_changed", "notifications/prompts/list_changed", "notifications/resources/list_changed":
					m.discovery.invalidate(route, event.backend)
				}
			}
			switch v.Method {
			case "notifications/resources/updated":
				rewritten, ok := rewriteUpdatedURI(json.RawMessage(v.Params), event.backend)
				if !ok {
					continue
				}
				v.Params = []byte(rewritten)
				var envelope struct {
					URI string `json:"uri"`
				}
				if json.Unmarshal(rewritten, &envelope) != nil {
					continue
				}
				if _, subscribed := intent.resourceURIs[envelope.URI]; !subscribed {
					continue
				}
			case "notifications/tools/list_changed":
				if !intent.toolsListChanged {
					continue
				}
			case "notifications/resources/list_changed":
				if !intent.resourcesListChanged {
					continue
				}
			case "notifications/prompts/list_changed":
				if !intent.promptsListChanged {
					continue
				}
			case "notifications/subscriptions/acknowledged":
				// Buffer per-backend acks and emit one merged acknowledgement
				// once every established stream has acked or rejected. From
				// the client's perspective the gateway is a single server.
				// Any acknowledged notification counts, including a
				// list_changed-only ack that omits resourceSubscriptions
				// (go-sdk tags that field omitempty).
				if rewritten, ok := rewriteAcknowledgedSubscriptions(json.RawMessage(v.Params), event.backend, intent.resourceURIsForBackend(event.backend)); ok {
					fanout.recordAck(event.backend, rewritten)
				} else {
					fanout.recordAck(event.backend, json.RawMessage(v.Params))
				}
				continue
			case "notifications/cancelled":
				// Server-initiated subscription teardown (spec: server MUST
				// send this when it tears down the stream). Forward as-is.
			default:
				// Unknown notification type — forward for extensibility.
			}
		default:
			continue
		}
		kept = append(kept, msg)
	}
	if len(kept) == 0 {
		return false
	}
	event.messages = kept
	return true
}

// subscriptionFanout records which established subscriptions/listen streams
// accepted the subscription and which rejected it with a JSON-RPC error.
// The latest signal from a backend wins: a terminal JSON-RPC error overrides
// an earlier notification, and a later notification overrides an earlier error.
//
// Per-backend notifications/subscriptions/acknowledged are buffered until
// every tracked stream has acknowledged or rejected, then emitted once as a
// merged gateway-level acknowledgement.
type subscriptionFanout struct {
	established      map[filterapi.MCPBackendName]struct{}
	accepted         map[filterapi.MCPBackendName]struct{}
	rejected         map[filterapi.MCPBackendName]struct{}
	acked            map[filterapi.MCPBackendName]struct{}
	ackURIs          map[string]struct{}
	ackTools         bool
	ackPrompts       bool
	ackResources     bool
	mergedAckEmitted bool
	// pending holds non-ack events until the merged acknowledgement is
	// written, so the ack stays the first message on the listen stream.
	pending  []*sseEvent
	firstErr json.RawMessage
}

func newSubscriptionFanout() *subscriptionFanout {
	return &subscriptionFanout{
		established: map[filterapi.MCPBackendName]struct{}{},
		accepted:    map[filterapi.MCPBackendName]struct{}{},
		rejected:    map[filterapi.MCPBackendName]struct{}{},
		acked:       map[filterapi.MCPBackendName]struct{}{},
		ackURIs:     map[string]struct{}{},
	}
}

func (f *subscriptionFanout) track(backend filterapi.MCPBackendName) {
	f.established[backend] = struct{}{}
}

func (f *subscriptionFanout) accept(backend filterapi.MCPBackendName) {
	f.accepted[backend] = struct{}{}
	delete(f.rejected, backend)
}

// reject records a terminal JSON-RPC error. It overrides an earlier
// notification or acknowledgement from the same backend, so a stream that
// delivered an event and then failed is not reported as a clean close.
func (f *subscriptionFanout) reject(backend filterapi.MCPBackendName, raw json.RawMessage) {
	delete(f.accepted, backend)
	delete(f.acked, backend)
	f.rejected[backend] = struct{}{}
	if f.firstErr == nil && len(raw) > 0 {
		f.firstErr = raw
	}
}

// recordAck buffers a rewritten notifications/subscriptions/acknowledged
// payload from one backend. Individual acks are not forwarded; the merge loop
// emits a single union once every established stream has acked or rejected,
// or earlier from whatever has arrived when the header deadline fires.
//
// The 2026-07-28 subscriptions spec requires notifications/subscriptions/acknowledged
// to be the first message on a subscription and does not define a second ack for
// the same subscriptionId. Once the gateway has emitted that one ack (full or
// deadline-partial), later backend acks are dropped by design.
func (f *subscriptionFanout) recordAck(backend filterapi.MCPBackendName, rewrittenParams json.RawMessage) {
	f.accept(backend)
	if f.mergedAckEmitted {
		return
	}
	if _, already := f.acked[backend]; already {
		return
	}
	f.acked[backend] = struct{}{}
	uris, tools, prompts, resources := parseAcknowledgedSubscriptionParams(rewrittenParams)
	for _, uri := range uris {
		f.ackURIs[uri] = struct{}{}
	}
	f.ackTools = f.ackTools || tools
	f.ackPrompts = f.ackPrompts || prompts
	f.ackResources = f.ackResources || resources
}

func (f *subscriptionFanout) readyForMergedAck() bool {
	if f.mergedAckEmitted || len(f.established) == 0 || len(f.acked) == 0 {
		return false
	}
	for backend := range f.established {
		_, acked := f.acked[backend]
		_, rejected := f.rejected[backend]
		if !acked && !rejected {
			return false
		}
	}
	return true
}

// takeMergedAckIfReady returns the merged acknowledgement params once every
// established stream has acknowledged or rejected, and at least one ack was
// received. Subsequent calls return false.
func (f *subscriptionFanout) takeMergedAckIfReady() (map[string]any, bool) {
	if !f.readyForMergedAck() {
		return nil, false
	}
	f.mergedAckEmitted = true
	return f.mergedAckParams(), true
}

// takeMergedAckFromArrivals returns one acknowledgement built from acks
// received so far, without waiting for established streams that have not
// responded. Used when the header deadline fires or every stream has ended.
// Subsequent calls return false.
func (f *subscriptionFanout) takeMergedAckFromArrivals() (map[string]any, bool) {
	if f.mergedAckEmitted || len(f.acked) == 0 {
		return nil, false
	}
	f.mergedAckEmitted = true
	return f.mergedAckParams(), true
}

func (f *subscriptionFanout) mergedAckParams() map[string]any {
	uris := make([]string, 0, len(f.ackURIs))
	for uri := range f.ackURIs {
		uris = append(uris, uri)
	}
	sort.Strings(uris)
	notifs := map[string]any{
		"resourceSubscriptions": uris,
	}
	if f.ackTools {
		notifs["toolsListChanged"] = true
	}
	if f.ackPrompts {
		notifs["promptsListChanged"] = true
	}
	if f.ackResources {
		notifs["resourcesListChanged"] = true
	}
	return map[string]any{"notifications": notifs}
}

// allEstablishedRejected reports that every HTTP 200 stream rejected the
// listen and none of them accepted it. Streams that sent nothing stay
// uncounted, so a silent close is still a graceful completion.
func (f *subscriptionFanout) allEstablishedRejected(established int) bool {
	return established > 0 && len(f.accepted) == 0 && len(f.rejected) == established
}

// parseAcknowledgedSubscriptionParams extracts the namespaced URI list and
// list_changed flags from an acknowledgements params object. A missing
// resourceSubscriptions field is valid: go-sdk omits it when the client only
// subscribed to list_changed notifications.
func parseAcknowledgedSubscriptionParams(params json.RawMessage) (uris []string, tools, prompts, resources bool) {
	var envelope struct {
		Notifications struct {
			ResourceSubscriptions []string `json:"resourceSubscriptions"`
			ToolsListChanged      bool     `json:"toolsListChanged"`
			PromptsListChanged    bool     `json:"promptsListChanged"`
			ResourcesListChanged  bool     `json:"resourcesListChanged"`
		} `json:"notifications"`
	}
	if json.Unmarshal(params, &envelope) != nil {
		return nil, false, false, false
	}
	return envelope.Notifications.ResourceSubscriptions,
		envelope.Notifications.ToolsListChanged,
		envelope.Notifications.PromptsListChanged,
		envelope.Notifications.ResourcesListChanged
}

// jsonRPCErrorRaw is the JSON object for a decoded JSON-RPC error, suitable
// for writeBackendJSONRPCError.
func jsonRPCErrorRaw(err error) json.RawMessage {
	var wire *jsonrpc.Error
	if errors.As(err, &wire) && wire != nil {
		if raw, mErr := json.Marshal(wire); mErr == nil {
			return raw
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"code":    jsonrpc.CodeInternalError,
		"message": err.Error(),
	})
	return raw
}

// writeSSECompletionResult writes a graceful subscriptions/listen completion
// result as an SSE event. Per the spec, the server SHOULD respond with
// resultType:"complete" before closing the stream so the client knows the
// subscription ended cleanly.
// https://modelcontextprotocol.io/specification/2026-07-28/basic/patterns/subscriptions#graceful-closure
func writeSSECompletionResult(w io.Writer, listenID jsonrpc.ID) {
	result := map[string]any{
		"resultType": "complete",
	}
	encoded, _ := json.Marshal(result)
	resp := &jsonrpc.Response{ID: listenID, Result: encoded}
	data, _ := jsonrpc.EncodeMessage(resp)
	_, _ = w.Write([]byte("event: message\n"))
	_, _ = w.Write([]byte("data: "))
	_, _ = w.Write(data)
	_, _ = w.Write([]byte("\n\n"))
}

// writeSSENotification writes a JSON-RPC notification as one SSE message event.
func writeSSENotification(w io.Writer, method string, params any) {
	paramsRaw, err := json.Marshal(params)
	if err != nil {
		return
	}
	msg := &jsonrpc.Request{Method: method, Params: paramsRaw}
	data, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return
	}
	_, _ = w.Write([]byte("event: message\n"))
	_, _ = w.Write([]byte("data: "))
	_, _ = w.Write(data)
	_, _ = w.Write([]byte("\n\n"))
}

// rewriteAcknowledgedSubscriptions normalizes resourceSubscriptions in a
// notifications/subscriptions/acknowledged params payload so the client sees
// the gateway-namespaced URI array it subscribed with.
//
// Per the subscriptions SEP the field is a string[]. Some backends (notably
// go-sdk) currently emit a boolean true instead; when that happens we
// substitute clientURIs — the gateway-namespaced URIs this backend was asked
// to honor — so the client can confirm what was acknowledged.
func rewriteAcknowledgedSubscriptions(params json.RawMessage, backendName string, clientURIs []string) (json.RawMessage, bool) {
	if len(params) == 0 {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(params, &m) != nil {
		return nil, false
	}
	notifsRaw, ok := m["notifications"]
	if !ok {
		return nil, false
	}
	var notifs map[string]json.RawMessage
	if json.Unmarshal(notifsRaw, &notifs) != nil {
		return nil, false
	}
	urisRaw, ok := notifs["resourceSubscriptions"]
	if !ok {
		return nil, false
	}

	// A successfully decoded string[] (including []) is authoritative: an
	// empty array means the backend accepted none of the resource URIs.
	// Only non-array shapes (go-sdk's boolean true, null, etc.) fall back to
	// substituting the client's gateway-namespaced URIs for this backend.
	var uris []string
	trimmed := bytes.TrimSpace(urisRaw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if json.Unmarshal(trimmed, &uris) != nil {
			return nil, false
		}
		for i, uri := range uris {
			uris[i] = downstreamResourceURI(uri, backendName)
		}
	} else {
		uris = append([]string(nil), clientURIs...)
	}
	prefixed, err := json.Marshal(uris)
	if err != nil {
		return nil, false
	}
	notifs["resourceSubscriptions"] = prefixed
	notifsOut, err := json.Marshal(notifs)
	if err != nil {
		return nil, false
	}
	m["notifications"] = notifsOut
	out, err := json.Marshal(m)
	if err != nil {
		return nil, false
	}
	return out, true
}

// resourceURIsForBackend returns the gateway-namespaced resource subscription
// URIs from intent that belong to backendName, in stable order.
func (intent subscriptionListenIntent) resourceURIsForBackend(backendName string) []string {
	var uris []string
	for uri := range intent.resourceURIs {
		owner, _, err := upstreamResourceURI(uri)
		if err == nil && owner == backendName {
			uris = append(uris, uri)
		}
	}
	sort.Strings(uris)
	return uris
}

// rewriteUpdatedURI re-prefixes the "uri" field in a notifications/resources/updated
// params payload with the backend name, returning (rewritten, true) on success.
func rewriteUpdatedURI(params json.RawMessage, backendName string) (json.RawMessage, bool) {
	if len(params) == 0 {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(params, &m) != nil {
		return nil, false
	}
	uriRaw, ok := m["uri"]
	if !ok {
		return nil, false
	}
	var uri string
	if json.Unmarshal(uriRaw, &uri) != nil || uri == "" {
		return nil, false
	}
	prefixed, _ := json.Marshal(downstreamResourceURI(uri, backendName))
	m["uri"] = prefixed
	out, err := json.Marshal(m)
	if err != nil {
		return nil, false
	}
	return out, true
}

// authorizeModernMethod evaluates the route's authorization policy for a non-tool modern method
// addressed to a single backend (resources/read, prompts/get, completion/complete). params are the
// params as sent by the client. On denial it writes a 403 JSON-RPC error, with the
// insufficient_scope challenge when scopes are missing, and returns false.
func (m *mcpRequestContext) authorizeModernMethod(w http.ResponseWriter, r *http.Request, req *jsonrpc.Request, route *mcpProxyConfigRoute, backend filterapi.MCPBackendName, params mcp.Params) bool {
	// Modern handlers receive the request directly; make sure authorization sees it even when the
	// handler is invoked without servePOST (e.g. in tests).
	m.httpRequest = r
	allowed, requiredScopes := m.authorizeMethod(route, req.Method, backend, params)
	if !allowed {
		m.setInsufficientScopeChallenge(w, r, route, requiredScopes)
		onRequestError(w, http.StatusForbidden, errCodeInvalidRequest, "access denied", req.ID)
	}
	return allowed
}

// authorizedModernBackends returns the subset of selected backends that the route's
// authorization policy allows for req.Method, mirroring the per-backend filtering the legacy
// fan-out applies in sendToAllBackendsAndAggregateResponses. Authorization sees the params as
// sent by the client.
//
// params is a zero value of the method's params type; it is populated from req.Params.
func (m *mcpRequestContext) authorizedModernBackends(route *mcpProxyConfigRoute, req *jsonrpc.Request, selected map[filterapi.MCPBackendName]filterapi.MCPBackend, params mcp.Params) map[filterapi.MCPBackendName]filterapi.MCPBackend {
	if route == nil || route.authorization == nil {
		return selected
	}
	if len(req.Params) > 0 {
		// The params were already validated by serveModernPOST; ignore errors here.
		_ = json.Unmarshal(req.Params, params)
	}
	authorized := m.authorizedBackendFilter(route, req.Method, params)
	allowed := make(map[filterapi.MCPBackendName]filterapi.MCPBackend, len(selected))
	for name, backend := range selected {
		if authorized(name) {
			allowed[name] = backend
		}
	}
	return allowed
}

// sendToAllModernBackendsAndAggregateResponses fans out a modern (stateless) list request
// to the already-selected backend set and collects each backend's result unmarshaled into T.
// Backends that fail the request or whose result cannot be unmarshaled are logged and skipped,
// mirroring the "partial failure is non-fatal" behavior of the legacy aggregation
// path (sendToAllBackendsAndAggregateResponses).
//
// Returns errModernListNoBackends when backends is empty or every backend fails — callers
// should surface that as a hard error rather than an empty successful list.
//
// Callers must pass the set from resolveModernRouteBackends / selectBackends; this
// function does not re-evaluate backendSelector.
//
// The returned []broadCastResponse[T] is intentionally shaped like the legacy
// aggregation input so the modern handlers can reuse the same merge* functions
// (mergeToolsList, mergeResourceList, ...) and avoid drifting from the legacy
// prefixing/filtering/authorization/caching-hint logic.
func sendToAllModernBackendsAndAggregateResponses[T any](ctx context.Context, m *mcpRequestContext, req *jsonrpc.Request, route filterapi.MCPRouteName, backends map[filterapi.MCPBackendName]filterapi.MCPBackend, span tracingapi.MCPSpan) ([]broadCastResponse[T], error) {
	return aggregateModernList(ctx, m, req, route, backends, span, func(backend filterapi.MCPBackend) (T, error) {
		var result T
		resp, err := m.sendModernRequest(ctx, req, route, backend)
		if err != nil {
			return result, err
		}
		err = json.Unmarshal(resp, &result)
		return result, err
	})
}

// Keep fan-out, partial failure and metrics per backend even when the adapter
// needs several pages to produce one complete list.
func aggregateModernList[T any](ctx context.Context, m *mcpRequestContext, req *jsonrpc.Request, route filterapi.MCPRouteName, backends map[filterapi.MCPBackendName]filterapi.MCPBackend, span tracingapi.MCPSpan, fetch func(filterapi.MCPBackend) (T, error)) ([]broadCastResponse[T], error) {
	if span != nil {
		span.AddEvent(req.Method + " aggregation begin")
	}
	if len(backends) == 0 {
		m.l.Error(fmt.Sprintf("%s has no backends selected", req.Method), slog.String("route", route))
		return nil, fmt.Errorf("%w: %s has no backends selected for route %s", errModernListNoBackends, req.Method, route)
	}
	// Resolve shared forward-header state before concurrent sendModernRequest
	// calls; applyForwardHeaders mutates mcpRequestContext when unresolved.
	m.ensureForwardHeadersResolved(route)
	var (
		mu        sync.Mutex
		responses = make([]broadCastResponse[T], 0, len(backends))
		wg        sync.WaitGroup
	)
	launch := m.catalogLauncher(route, &wg)
	var overloaded bool
	var unsupported int
	for backendName, backend := range backends {
		launch(func() {
			backendStartAt := time.Now()
			backendMetrics := m.metrics.WithBackend(backendName)
			result, err := fetch(backend)
			if errors.Is(err, errLegacyUnsupported) {
				mu.Lock()
				unsupported++
				mu.Unlock()
				return
			}
			if err != nil {
				if errors.Is(err, errSessionOverload) {
					mu.Lock()
					overloaded = true
					mu.Unlock()
				}
				m.l.Warn("modern list request failed for backend",
					slog.String("method", req.Method),
					slog.String("backend", backendName),
					slog.String("error", err.Error()))
				backendMetrics.RecordMethodErrorCount(ctx, req.Method, nil, metrics.MCPStatusError)
				backendMetrics.RecordRequestErrorDuration(ctx, backendStartAt, errorType(err), nil)
				return
			}
			backendMetrics.RecordMethodCount(ctx, req.Method, nil)
			backendMetrics.RecordRequestDuration(ctx, backendStartAt, nil)
			mu.Lock()
			if span != nil {
				span.RecordRouteToBackend(backendName, "", true)
			}
			responses = append(responses, broadCastResponse[T]{backendName: backendName, res: result})
			mu.Unlock()
		})
	}
	wg.Wait()
	if unsupported == len(backends) {
		return nil, errLegacyUnsupported
	}
	if overloaded {
		return nil, errSessionOverload
	}
	if len(responses) == 0 {
		m.l.Error(fmt.Sprintf("%s failed for all backends", req.Method), slog.String("route", route))
		return nil, fmt.Errorf("%w: %s failed for all backends on route %s", errModernListNoBackends, req.Method, route)
	}
	return responses, nil
}

// modernResultRewriter optionally transforms a backend's raw JSON-RPC result
// before it is written back to the client (e.g. re-prefixing namespaced URIs or
// injecting caching hints). It returns (rewritten, true) to send the rewritten
// payload, or (nil, false) to pass the original result through verbatim — which
// is how interim MRTR (resultType: "input_required") results are preserved.
type modernResultRewriter func(result json.RawMessage) (json.RawMessage, bool)

// sendModernRequestAndProxy sends req to a single modern backend and proxies the
// response back to the client, centralizing the send / error-handling / write
// sequence shared by every single-target modern handler (tools/call,
// resources/read, prompts/get, completion/complete).
// It records the per-backend routing span (when span is non-nil), sends the
// request, writes a 500 error response on failure, applies the optional rewrite,
// and finally writes the JSON-RPC result. rewrite may be nil to pass the backend
// result through unchanged.
//
// An SSE body that carries progress notifications or other JSON-RPC messages
// around the terminal response is proxied as text/event-stream as each event
// arrives. The client sees progress before the backend closes, and a terminal
// message is written even when the backend keeps the stream open afterwards.
// The rewrite applies only to that terminal result. A single JSON body, or an
// SSE body whose only message is the terminal response, is still one
// application/json result.
func (m *mcpRequestContext) sendModernRequestAndProxy(
	ctx context.Context,
	w http.ResponseWriter,
	req *jsonrpc.Request,
	route filterapi.MCPRouteName,
	backend filterapi.MCPBackend,
	result handlerResult,
	span tracingapi.MCPSpan,
	rewrite modernResultRewriter,
) (out handlerResult, callErr error) {
	defer func() { m.invalidateProtocolRejection(route, backend.Name, callErr) }()
	if span != nil {
		span.RecordRouteToBackend(backend.Name, "", false)
	}

	resp, err := m.doModernBackendRequest(ctx, req, route, backend)
	if err != nil {
		return m.writeModernCallError(w, req, backend, result, err)
	}
	defer resp.Body.Close()
	// JSON-RPC notifications (no id) are acknowledged by backends with 202 and
	// no response body. Treat that as success so fire-and-forget tools/call is
	// not logged/counted as a failed request.
	if resp.StatusCode == http.StatusAccepted && !req.ID.IsValid() {
		return result, nil
	}
	if resp.StatusCode != http.StatusOK {
		return m.writeModernCallError(w, req, backend, result, backendHTTPStatusError(resp))
	}

	body := bufio.NewReader(resp.Body)
	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "text/event-stream") || bodyLooksLikeSSE(body) {
		return m.streamModernSSE(w, req, backend, result, body, rewrite)
	}

	respBody, err := io.ReadAll(body)
	if err != nil {
		return m.writeModernCallError(w, req, backend, result, fmt.Errorf("read response: %w", err))
	}
	var rpcResp map[string]json.RawMessage
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return m.writeModernCallError(w, req, backend, result, fmt.Errorf("parse response: %w (body: %.200s)", err, string(respBody)))
	}
	if err := validateModernJSONRPCResponse(req, rpcResp); err != nil {
		return m.writeModernCallError(w, req, backend, result, err)
	}
	respResult := rpcResp["result"]
	if rewrite != nil {
		if rewritten, ok := rewrite(respResult); ok {
			respResult = rewritten
		}
	}
	writeRawJSONRPCResult(w, req.ID, respResult)
	return m.finishModernCallResult(req, backend, result, respResult)
}

// writeModernCallError forwards a structured backend JSON-RPC error, or writes
// a generic 500 when the failure has no JSON-RPC error object.
func (m *mcpRequestContext) writeModernCallError(w http.ResponseWriter, req *jsonrpc.Request, backend filterapi.MCPBackend, result handlerResult, err error) (handlerResult, error) {
	// Forward the backend's structured JSON-RPC error, including ordinary
	// 4xx codes such as -32601 (method not found) and -32602 (invalid
	// params). Whether a 4xx means the backend is legacy is decided only
	// on the server/discover probe (classifyDiscoveryFailure); rewriting
	// a target-call error into -32022 hides the failure the backend reported.
	var bjErr *backendJSONRPCError
	if errors.As(err, &bjErr) {
		status := bjErr.status
		if status == 0 {
			status = http.StatusOK
		}
		writeBackendJSONRPCErrorWithStatus(w, req.ID, bjErr.raw, status)
		return result, err
	}
	m.l.Error("modern backend request failed", slog.String("backend", backend.Name), slog.String("method", req.Method), slog.String("error", err.Error()))
	onRequestError(w, http.StatusInternalServerError, -32603, fmt.Sprintf("call to %s failed", backend.Name), req.ID)
	return result, err
}

// streamModernSSE parses the backend SSE body incrementally and writes each
// event to the client as soon as it is complete. Progress is not held until
// EOF. Once the terminal JSON-RPC response is in hand and nothing further is
// already buffered, a lone terminal message is written as application/json
// without waiting for the backend to close the stream.
func (m *mcpRequestContext) streamModernSSE(
	w http.ResponseWriter,
	req *jsonrpc.Request,
	backend filterapi.MCPBackend,
	result handlerResult,
	body io.Reader,
	rewrite modernResultRewriter,
) (handlerResult, error) {
	parser := newSSEEventParser(body, backend.Name)
	sseStarted := false
	sawTerminal := false
	var terminalResult json.RawMessage
	var terminalErr error

	startSSE := func() {
		if sseStarted {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		sseStarted = true
	}
	writeMessages := func(eventName, id string, msgs []jsonrpc.Message) {
		if len(msgs) == 0 {
			return
		}
		startSSE()
		(&sseEvent{event: eventName, id: id, messages: msgs}).writeAndMaybeFlush(w)
	}
	writeTerminal := func() {
		if terminalErr != nil {
			startSSE()
			writeModernSSEError(w, req.ID, terminalErr)
			return
		}
		resp := terminalResult
		if rewrite != nil {
			if rewritten, ok := rewrite(resp); ok {
				resp = rewritten
			}
		}
		terminalResult = resp
		startSSE()
		writeModernTerminalEvent(w, req.ID, resp)
	}

	for {
		ev, err := parser.next()
		if ev != nil && len(ev.messages) > 0 {
			before, terminal, after := splitSSEMessages(ev.messages)
			if !sawTerminal {
				writeMessages(ev.event, ev.id, before)
				if terminal != nil {
					terminalResult, terminalErr = modernResultFromResponse(req, terminal)
					sawTerminal = true
					// More messages are already buffered, or this event itself
					// continues past the response: commit to SSE and write the
					// terminal now. A lone response with an idle stream falls
					// through and is emitted as JSON without another read.
					if sseStarted || len(after) > 0 || parser.hasPendingMessage() {
						writeTerminal()
						writeMessages(ev.event, ev.id, after)
					}
				}
			} else {
				if !sseStarted {
					writeTerminal()
				}
				writeMessages(ev.event, ev.id, ev.messages)
			}
		}
		if err != nil {
			if readErr := sseReadErr(err); readErr != nil && !sawTerminal {
				if sseStarted {
					writeModernSSEError(w, req.ID, readErr)
					return result, readErr
				}
				return m.writeModernCallError(w, req, backend, result, readErr)
			}
			break
		}
		// Exit once the terminal response is in hand and the parser has nothing
		// further buffered, even if progress already committed us to SSE. Waiting
		// for backend EOF would leave the client response, span, and metrics open
		// for as long as the backend keeps the stream alive after its result.
		if sawTerminal && !parser.hasPendingMessage() {
			break
		}
	}

	if !sawTerminal {
		err := fmt.Errorf("no JSON-RPC response found in SSE stream")
		if sseStarted {
			writeModernSSEError(w, req.ID, err)
			return result, err
		}
		return m.writeModernCallError(w, req, backend, result, err)
	}
	if !sseStarted {
		if terminalErr != nil {
			return m.writeModernCallError(w, req, backend, result, terminalErr)
		}
		resp := terminalResult
		if rewrite != nil {
			if rewritten, ok := rewrite(resp); ok {
				resp = rewritten
			}
		}
		writeRawJSONRPCResult(w, req.ID, resp)
		return m.finishModernCallResult(req, backend, result, resp)
	}
	if terminalErr != nil {
		return result, terminalErr
	}
	return m.finishModernCallResult(req, backend, result, terminalResult)
}

// splitSSEMessages divides one SSE event's JSON-RPC messages around the last
// response. Messages before that response are prelude; messages after it are
// the suffix. An event with no response is entirely prelude.
func splitSSEMessages(messages []jsonrpc.Message) (before []jsonrpc.Message, terminal *jsonrpc.Response, after []jsonrpc.Message) {
	term := -1
	for i, msg := range messages {
		if _, ok := msg.(*jsonrpc.Response); ok {
			term = i
		}
	}
	if term < 0 {
		return messages, nil, nil
	}
	if term > 0 {
		before = messages[:term]
	}
	terminal = messages[term].(*jsonrpc.Response)
	if term+1 < len(messages) {
		after = messages[term+1:]
	}
	return before, terminal, after
}

// bodyLooksLikeSSE reports whether the next buffered bytes of r are an SSE
// frame. It is used when the backend omits a text/event-stream content type.
// Peek does not consume bytes, so a JSON body is still intact for ReadAll.
func bodyLooksLikeSSE(r *bufio.Reader) bool {
	peek, err := r.Peek(len("event:"))
	if err != nil && len(peek) == 0 {
		return false
	}
	return bytes.HasPrefix(peek, []byte("event:")) || bytes.HasPrefix(peek, []byte("data:"))
}

// finishModernCallResult classifies a tools/call result that completed at the
// JSON-RPC layer but set isError. The body is already written.
func (m *mcpRequestContext) finishModernCallResult(req *jsonrpc.Request, backend filterapi.MCPBackend, result handlerResult, resp json.RawMessage) (handlerResult, error) {
	// JSON-RPC success with tools/call isError:true is an application failure.
	// Returning errToolCall makes recordPOSTCompletion count MCPStatusFailed
	// and end the span on error, matching the legacy path.
	if toolErr := checkToolCallError(req, &jsonrpc.Response{Result: []byte(resp)}, backend.Name); toolErr != nil {
		return result, toolErr
	}
	return result, nil
}

// writeModernTerminalEvent emits the terminal JSON-RPC response as one SSE event.
// resultType is injected the same way as the plain JSON writer.
func writeModernTerminalEvent(w io.Writer, id jsonrpc.ID, result json.RawMessage) {
	result = ensureResultType(result)
	msg := &jsonrpc.Response{ID: id, Result: []byte(result)}
	(&sseEvent{event: "message", messages: []jsonrpc.Message{msg}}).writeAndMaybeFlush(w)
}

// writeModernSSEError emits a JSON-RPC error as an SSE event. The HTTP status
// is already 200 because prelude events were flushed; the error rides the stream.
func writeModernSSEError(w io.Writer, id jsonrpc.ID, err error) {
	var payload any
	var bjErr *backendJSONRPCError
	if errors.As(err, &bjErr) {
		payload = map[string]any{
			"jsonrpc": "2.0",
			"id":      id.Raw(),
			"error":   bjErr.raw,
		}
	} else {
		payload = map[string]any{
			"jsonrpc": "2.0",
			"id":      id.Raw(),
			"error": map[string]any{
				"code":    -32603,
				"message": err.Error(),
			},
		}
	}
	encoded, encErr := json.Marshal(payload)
	if encErr != nil {
		return
	}
	_, _ = w.Write(sseDataPrefixSpace)
	_, _ = w.Write(encoded)
	_, _ = w.Write(sseLFLF)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// modernBackendReply is one backend response to a modern JSON-RPC call.
// before and after are SSE events that are not the terminal response.
// They are empty for application/json and for an SSE body whose only
// JSON-RPC message is the terminal response.
type modernBackendReply struct {
	before []*sseEvent
	after  []*sseEvent
	result json.RawMessage
}

// sendModernRequest sends a JSON-RPC request to a modern backend with proper headers (P1.6).
// Returns the raw result JSON. SSE progress and other non-terminal messages are
// discarded here; single-target callers stream those events as they arrive.
func (m *mcpRequestContext) sendModernRequest(ctx context.Context, req *jsonrpc.Request, route filterapi.MCPRouteName, backend filterapi.MCPBackend) (json.RawMessage, error) {
	reply, err := m.exchangeModernRequest(ctx, req, route, backend)
	return reply.result, err
}

// HTTP 200 may carry a protocol-version error in JSON or a terminal
// SSE event. Re-probe on the next request without replaying this one.
func (m *mcpRequestContext) invalidateProtocolRejection(route, backend string, err error) {
	if err == nil || m.discovery.protocol(route, backend) == "" {
		return
	}
	var rpcErr *backendJSONRPCError
	if errors.As(err, &rpcErr) && rpcErr.status == 0 && jsonRPCErrorCode(rpcErr.raw) == errCodeUnsupportedProtocolVersion {
		m.discovery.invalidate(route, backend)
	}
}

// Build the common envelope once. Discovery partitions results using
// the same forwarded headers that will actually reach the listener.
func (m *mcpRequestContext) newModernBackendRequest(ctx context.Context, req *jsonrpc.Request, route filterapi.MCPRouteName, backend filterapi.MCPBackend) (*http.Request, error) {
	body, err := jsonrpc.EncodeMessage(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, m.backendListenerAddr, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	// Keep modern forwarding behavior aligned with the legacy proxy path:
	// backend/route metadata headers, optional log/header mappings, original path,
	// and the forwardHeaders extracted in resolveModernRouteBackends / newSession.
	addMCPHeaders(httpReq, req, modernParamsForHeaderMetadata(req), route, backend.Name)
	m.applyLogHeaderMappings(httpReq, req)
	m.applyOriginalPathHeaders(httpReq)
	m.applyForwardHeaders(httpReq, route, backend)

	// P1.6: Set modern headers. No Mcp-Session-Id, no Last-Event-Id.
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream, application/json")
	httpReq.Header.Set(mcpProtocolVersionHeader, protocolVersion20260728)
	httpReq.Header.Set(mcpMethodHeader, req.Method)
	httpReq.Header.Set(internalapi.MCPBackendHeader, backend.Name)
	if m.callbackRoute != "" {
		route = m.callbackRoute
	}
	httpReq.Header.Set(internalapi.MCPRouteHeader, route)
	return httpReq, nil
}

// doModernBackendRequest posts one JSON-RPC call to a modern backend and
// returns the HTTP response. The caller closes the body.
func (m *mcpRequestContext) doModernBackendRequest(ctx context.Context, req *jsonrpc.Request, route filterapi.MCPRouteName, backend filterapi.MCPBackend) (*http.Response, error) {
	resp, err := m.sendModernHTTP(ctx, req, route, backend)
	if (err != nil || resp.StatusCode >= http.StatusBadRequest) && m.discovery.protocol(route, backend.Name) != "" {
		// Invalidate observations for the next discovery. Never retry a
		// business method under another protocol.
		m.discovery.invalidate(route, backend.Name)
	}
	return resp, err
}

func (m *mcpRequestContext) sendModernHTTP(ctx context.Context, req *jsonrpc.Request, route filterapi.MCPRouteName, backend filterapi.MCPBackend) (*http.Response, error) {
	httpReq, err := m.newModernBackendRequest(ctx, req, route, backend)
	if err != nil {
		return nil, err
	}

	// Set Mcp-Name if applicable.
	if name := extractNameForMethod(req.Method, json.RawMessage(req.Params)); name != "" {
		httpReq.Header.Set(mcpNameHeader, encodeTranslatedHeader(name))
	} else if req.Method == "tools/call" {
		return nil, fmt.Errorf("invalid tools/call params: missing required name")
	}
	// Backends validate Mcp-Param-* against x-mcp-header tool arguments
	// (SEP-2243). The gateway rewrites only the tool name, never arguments, so
	// the client's values still match the forwarded body.
	if m.translatedHeaders != nil {
		applyTranslatedHeaders(httpReq.Header, m.translatedHeaders)
	} else if req.Method == "tools/call" {
		for key, values := range m.requestHeaders {
			if strings.HasPrefix(http.CanonicalHeaderKey(key), mcpParamHeaderPrefix) {
				httpReq.Header[http.CanonicalHeaderKey(key)] = slices.Clone(values)
			}
		}
	}

	client := &m.client
	if m.translatedHeaders != nil {
		// A 307/308 would replay a POST with its body. Keep the shared client
		// unmodified and do not let the transport recreate a translated call.
		local := m.client
		local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &local
		httpReq.GetBody = nil
	}
	if m.auto != nil && !m.autoRouteCurrent(route) {
		return nil, errSessionStale
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	return resp, nil
}

// backendHTTPStatusError classifies a non-200 backend response. A 4xx body
// that carries a JSON-RPC error object keeps that object and the HTTP status;
// anything else is a plain status error.
func backendHTTPStatusError(resp *http.Response) error {
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		var errBody struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(respBody, &errBody) == nil && jsonRPCErrorCode(errBody.Error) != 0 {
			return &backendJSONRPCError{raw: errBody.Error, status: resp.StatusCode}
		}
	}
	return &backendStatusError{status: resp.StatusCode, body: respBody}
}

// exchangeModernRequest performs one modern backend call and separates any SSE
// messages that surround the terminal JSON-RPC response from that response's result.
// The body is buffered: list and discover callers only need the terminal result.
// Single-target calls use streamModernSSE so progress is not held until EOF.
func (m *mcpRequestContext) exchangeModernRequest(ctx context.Context, req *jsonrpc.Request, route filterapi.MCPRouteName, backend filterapi.MCPBackend) (modernBackendReply, error) {
	resp, err := m.doModernBackendRequest(ctx, req, route, backend)
	if err != nil {
		return modernBackendReply{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return modernBackendReply{}, backendHTTPStatusError(resp)
	}

	contentType := resp.Header.Get("Content-Type")
	var body io.Reader = resp.Body
	if m.translatedHeaders != nil {
		reader := bufio.NewReader(body)
		if strings.Contains(contentType, "text/event-stream") || bodyLooksLikeSSE(reader) {
			result, readErr := readTranslatedSSE(req, reader, backend.Name)
			return modernBackendReply{result: result}, readErr
		}
		body = reader
	}
	respBody, err := io.ReadAll(body)
	if err != nil {
		return modernBackendReply{}, fmt.Errorf("read response: %w", err)
	}

	// Determine response format: SSE or plain JSON.
	if strings.Contains(contentType, "text/event-stream") || strings.HasPrefix(string(respBody), "event:") || strings.HasPrefix(string(respBody), "data:") {
		reply, parseErr := parseModernSSEReply(req, respBody, backend.Name)
		m.invalidateProtocolRejection(route, backend.Name, parseErr)
		return reply, parseErr
	}

	// Parse JSON-RPC response. Use map to avoid jsonrpc.ID unmarshal issues with sonic.
	var rpcResp map[string]json.RawMessage
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return modernBackendReply{}, fmt.Errorf("parse response: %w (body: %.200s)", err, string(respBody))
	}
	if err := validateModernJSONRPCResponse(req, rpcResp); err != nil {
		m.invalidateProtocolRejection(route, backend.Name, err)
		return modernBackendReply{}, err
	}
	return modernBackendReply{result: rpcResp["result"]}, nil
}

// parseModernSSEReply splits an SSE body into messages before the terminal
// JSON-RPC response, that response's result, and messages after it.
// data: [DONE] lines are ignored. A stream whose only JSON-RPC message is the
// terminal response has empty before and after, so the caller can still emit
// one application/json body.
func parseModernSSEReply(req *jsonrpc.Request, body []byte, backend filterapi.MCPBackendName) (modernBackendReply, error) {
	parser := newSSEEventParser(bytes.NewReader(dropSSEDoneLines(body)), backend)
	var events []*sseEvent
	for {
		ev, err := parser.next()
		if ev != nil && len(ev.messages) > 0 {
			events = append(events, ev)
		}
		if err != nil {
			if readErr := sseReadErr(err); readErr != nil {
				return modernBackendReply{}, readErr
			}
			break
		}
	}

	termEvent, termMsg := -1, -1
	var terminal *jsonrpc.Response
	for i, ev := range events {
		for j, msg := range ev.messages {
			resp, ok := msg.(*jsonrpc.Response)
			if !ok {
				continue
			}
			termEvent, termMsg = i, j
			terminal = resp
		}
	}
	if terminal == nil {
		return modernBackendReply{}, fmt.Errorf("no JSON-RPC response found in SSE stream")
	}

	reply := splitSSEAroundTerminal(events, termEvent, termMsg)
	result, err := modernResultFromResponse(req, terminal)
	reply.result = result
	return reply, err
}

// splitSSEAroundTerminal returns the events that precede and follow the
// terminal response at events[eventIdx].messages[msgIdx]. An event that mixes
// the response with other messages is divided so those messages keep their
// event name and id.
func splitSSEAroundTerminal(events []*sseEvent, eventIdx, msgIdx int) modernBackendReply {
	var reply modernBackendReply
	reply.before = append(reply.before, events[:eventIdx]...)
	ev := events[eventIdx]
	if msgIdx > 0 {
		reply.before = append(reply.before, &sseEvent{
			event:    ev.event,
			id:       ev.id,
			backend:  ev.backend,
			messages: ev.messages[:msgIdx],
		})
	}
	if msgIdx+1 < len(ev.messages) {
		reply.after = append(reply.after, &sseEvent{
			event:    ev.event,
			id:       ev.id,
			backend:  ev.backend,
			messages: ev.messages[msgIdx+1:],
		})
	}
	reply.after = append(reply.after, events[eventIdx+1:]...)
	return reply
}

// modernResultFromResponse re-encodes a decoded terminal response and runs the
// same id / result / error checks as a plain JSON body.
func modernResultFromResponse(req *jsonrpc.Request, msg *jsonrpc.Response) (json.RawMessage, error) {
	encoded, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return nil, fmt.Errorf("encode response: %w", err)
	}
	var rpcResp map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &rpcResp); err != nil {
		return nil, fmt.Errorf("parse response: %w (body: %.200s)", err, string(encoded))
	}
	if err := validateModernJSONRPCResponse(req, rpcResp); err != nil {
		return nil, err
	}
	return rpcResp["result"], nil
}

// dropSSEDoneLines removes data lines whose payload is [DONE]. The shared SSE
// parser rejects any data line that is not JSON-RPC, and [DONE] is not.
func dropSSEDoneLines(body []byte) []byte {
	body = bytes.TrimPrefix(bytes.TrimSpace(body), utf8BOM)
	body = normalizeNewlines(body)
	var b bytes.Buffer
	for line := range bytes.SplitSeq(body, sseLF) {
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, sseDataPrefix) && bytes.Equal(bytes.TrimSpace(trimmed[len(sseDataPrefix):]), []byte("[DONE]")) {
			continue
		}
		b.Write(line)
		b.Write(sseLF)
	}
	return b.Bytes()
}

// sseReadErr drops a terminal EOF and keeps any decode error joined with it.
func sseReadErr(err error) error {
	if err == nil {
		return nil
	}
	type unwrapper interface{ Unwrap() []error }
	if joined, ok := err.(unwrapper); ok {
		var leftover error
		for _, e := range joined.Unwrap() {
			if e != nil && !errors.Is(e, io.EOF) {
				leftover = errors.Join(leftover, e)
			}
		}
		return leftover
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// validateModernJSONRPCResponse checks the minimum response shape needed for
// safe aggregation: the response id matches the request, and exactly one of
// result or error is present (non-null). It does not require modern result
// fields such as resultType; the gateway injects those on the client-facing
// response when needed.
func validateModernJSONRPCResponse(req *jsonrpc.Request, rpcResp map[string]json.RawMessage) error {
	wantID, err := json.Marshal(req.ID.Raw())
	if err != nil {
		return fmt.Errorf("marshal request id: %w", err)
	}
	gotID, ok := rpcResp["id"]
	if !ok || string(gotID) == "null" {
		return fmt.Errorf("backend response missing id")
	}
	if string(gotID) != string(wantID) {
		return fmt.Errorf("response id mismatch: got %s, want %s", gotID, wantID)
	}

	result, hasResult := rpcResp["result"]
	resultPresent := hasResult && string(result) != "null"
	errField, hasError := rpcResp["error"]
	errorPresent := hasError && string(errField) != "null"

	switch {
	case resultPresent && errorPresent:
		return fmt.Errorf("backend response has both result and error")
	case errorPresent:
		return &backendJSONRPCError{raw: errField}
	case !resultPresent:
		return fmt.Errorf("backend returned no result")
	}
	return nil
}

// extractJSONFromSSE parses an SSE response body and extracts the last JSON-RPC
// message from "data:" lines. MCP backends return the final result as the last event.
func extractJSONFromSSE(body []byte) []byte {
	var lastData []byte
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data != "" && data != "[DONE]" {
				lastData = []byte(data)
			}
		}
	}
	return lastData
}

// extractNameForMethod returns the name/uri field for methods that require Mcp-Name header.
func extractNameForMethod(method string, params json.RawMessage) string {
	if params == nil {
		return ""
	}
	switch method {
	case "tools/call":
		var p struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(params, &p) == nil {
			return p.Name
		}
	case "prompts/get":
		var p struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(params, &p) == nil {
			return p.Name
		}
	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		if json.Unmarshal(params, &p) == nil {
			return p.URI
		}
	}
	return ""
}

// modernParamsForHeaderMetadata best-effort parses params for methods where
// addMCPHeaders can enrich upstream metadata (tool name/resource URI).
func modernParamsForHeaderMetadata(req *jsonrpc.Request) mcp.Params {
	if req == nil || req.Params == nil {
		return nil
	}
	switch req.Method {
	case "tools/call":
		var p mcp.CallToolParams
		if json.Unmarshal(req.Params, &p) == nil {
			return &p
		}
	case "resources/read":
		var p mcp.ReadResourceParams
		if json.Unmarshal(req.Params, &p) == nil {
			return &p
		}
	case "resources/subscribe":
		var p mcp.SubscribeParams
		if json.Unmarshal(req.Params, &p) == nil {
			return &p
		}
	case "resources/unsubscribe":
		var p mcp.UnsubscribeParams
		if json.Unmarshal(req.Params, &p) == nil {
			return &p
		}
	}
	return nil
}

func writeJSONRPCResult(w http.ResponseWriter, id jsonrpc.ID, result any) {
	encoded, _ := json.Marshal(result)
	writeRawJSONRPCResult(w, id, encoded)
}

func writeRawJSONRPCResult(w http.ResponseWriter, id jsonrpc.ID, result json.RawMessage) {
	encoded, _ := encodeJSONRPCResultWithID(responseID(w, id), ensureResultType(result))
	writeEncodedJSONRPCResult(w, encoded)
}

func encodeJSONRPCResult(id jsonrpc.ID, result any) ([]byte, error) {
	return encodeJSONRPCResultWithID(id.Raw(), result)
}

func encodeJSONRPCResultWithID(id, result any) ([]byte, error) {
	return json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func writeEncodedJSONRPCResult(w http.ResponseWriter, encoded []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

// ensureResultType injects "resultType":"complete" if the field is absent (P1.12).
func ensureResultType(result json.RawMessage) json.RawMessage {
	if result == nil {
		return []byte(`{"resultType":"complete"}`)
	}
	var check map[string]json.RawMessage
	if json.Unmarshal(result, &check) != nil {
		return result
	}
	if _, ok := check["resultType"]; ok {
		return result // Already has resultType (could be "input_required" from MRTR).
	}
	check["resultType"] = json.RawMessage(`"complete"`)
	out, _ := json.Marshal(check)
	return out
}

// applyMergedCachingHints copies the most-restrictive ttlMs/cacheScope from
// backend responses onto a gateway-aggregated list result. SEP-2549 is
// backward compatible: servers MAY omit the fields (clients treat missing
// ttlMs as 0), and clients that do not understand them ignore extra result
// properties. Shared merge* functions therefore apply hints on both the
// legacy and modern list paths.
//
// https://modelcontextprotocol.io/seps/2549-TTL-for-list-results#backward-compatibility
func applyMergedCachingHints[T interface {
	GetTTLMs() int
	GetCacheScope() string
}](dst *mcp.Cacheable, responses []broadCastResponse[T]) {
	cacheables := make([]mcp.Cacheable, 0, len(responses))
	for _, r := range responses {
		cacheables = append(cacheables, mcp.Cacheable{
			TTLMs:      r.res.GetTTLMs(),
			CacheScope: r.res.GetCacheScope(),
		})
	}
	ttlMs, cacheScope := mergeCachingHintsFromBackends(cacheables)
	dst.TTLMs = ttlMs
	dst.CacheScope = cacheScope
}

// mergeCachingHintsFromBackends merges caching hints from multiple backends.
//
// Caching hints (SEP-2549) apply to complete results for server/discover,
// tools/list, prompts/list, resources/list, resources/templates/list, and
// resources/read. Modern servers MUST send them; older servers MAY omit them,
// in which case missing ttlMs is treated as 0 (immediately stale).
//
// TODO: come up with a proper multiplexing-aware caching strategy. Ideal way
// would be to coalesce and shield the backends using an internal cache slice
// so that fan-out requests don't crush downstream servers every time the shortest TTL expires.
func mergeCachingHintsFromBackends(results []mcp.Cacheable) (int, string) {
	ttlMs := defaultTTLMs
	cacheScope := defaultCacheScope
	hasTTL := false
	for _, result := range results {
		backendTTL := result.TTLMs
		if backendTTL < 0 {
			backendTTL = 0
		}
		if !hasTTL || backendTTL < ttlMs {
			ttlMs = backendTTL
			hasTTL = true
		}

		// Use the strictest scope across backends. Any non-public scope falls back
		// to private to prevent proxy responses from being cached too broadly.
		if result.CacheScope != "" && result.CacheScope != defaultCacheScope {
			cacheScope = "private"
		}
	}
	if len(results) == 0 {
		return defaultTTLMs, defaultCacheScope
	}
	return ttlMs, cacheScope
}

// ensureForwardHeadersResolved extracts route/per-backend forward headers once.
// Call before concurrent fan-out so applyForwardHeaders only reads shared state.
func (m *mcpRequestContext) ensureForwardHeadersResolved(route filterapi.MCPRouteName) {
	if m.forwardHeadersResolved {
		return
	}
	if routeConfig := m.routes[route]; routeConfig != nil {
		m.extraHeaders = extractForwardHeaders(m.requestHeaders, routeConfig.forwardHeaders)
		m.perBackendExtraHeaders = m.extractPerBackendHeaders(routeConfig.backends)
		m.forwardHeadersResolved = true
	}
}

// applyForwardHeaders attaches the headers extracted for this request onto the
// outbound backend call. resolveModernRouteBackends extracts them first; this
// falls back to extracting from the current request when sendModernRequest is
// invoked directly (tests). Must not race with concurrent callers unless
// ensureForwardHeadersResolved (or resolveModernRouteBackends) ran first.
func (m *mcpRequestContext) applyForwardHeaders(httpReq *http.Request, route filterapi.MCPRouteName, backend filterapi.MCPBackend) {
	m.ensureForwardHeadersResolved(route)
	var perBackend map[string]string
	if m.perBackendExtraHeaders != nil {
		perBackend = m.perBackendExtraHeaders[backend.Name]
	}
	applyExtractedForwardHeaders(httpReq, m.extraHeaders, perBackend)
}

func (e *backendJSONRPCError) Error() string {
	return fmt.Sprintf("backend JSON-RPC error: %s", string(e.raw))
}

// writeBackendJSONRPCError writes a backend's JSON-RPC error as a proper
// JSON-RPC error response to the client, preserving the original error code,
// message, and data. The HTTP status is 200 so the JSON-RPC layer can parse it.
func writeBackendJSONRPCError(w http.ResponseWriter, id jsonrpc.ID, raw json.RawMessage) {
	writeBackendJSONRPCErrorWithStatus(w, id, raw, http.StatusOK)
}

// writeBackendJSONRPCErrorWithStatus is writeBackendJSONRPCError with an
// explicit HTTP status, used to preserve a backend's 4xx protocol rejection.
func writeBackendJSONRPCErrorWithStatus(w http.ResponseWriter, id jsonrpc.ID, raw json.RawMessage, status int) {
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      responseID(w, id),
		"error":   raw,
	}
	encoded, _ := json.Marshal(resp)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}
