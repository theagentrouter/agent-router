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
	"log/slog"
	"maps"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/lang"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// mcpRequestContext serves /mcp endpoint.
type mcpRequestContext struct {
	// Set once, before dispatch. Private discoveries never outlive this request.
	auto           *autoSelection
	freshDiscovery bool
	// Non-nil only when the gateway originates modern requests for a legacy
	// client. Never use the caller's Mcp-Param-* as translation input.
	translatedHeaders http.Header
	// Pin interactive catalog lookups, initial calls and retries to the
	// exact backend listener revision selected by this request.
	callbackRoute string
	// Original, client-facing parameters for CEL on translated requests. The
	// SDK structs used for routing can drop extensions, including nested ones.
	translatedClientParams map[string]any
	// Keep extension fields that would be lost when tracing re-encodes the
	// SDK params. Each legacy backend receives a separate, unprefixed copy.
	legacyCatalogParams []byte
	callbackWire        *continuationEnvelope
	callback            *callbackRequest
	clientCallbacks     callbackProfile
	*ProxyConfig
	metrics                   metrics.MCPMetrics
	requestHeaders            http.Header
	originalPath              string
	perBackendMetricsRecorded bool
	// extraHeaders and perBackendExtraHeaders are request-derived headers to
	// forward upstream. The modern path fills them in resolveModernRouteBackends
	// (same order as newSession). The legacy path stores the same maps on the
	// session instead.
	extraHeaders           map[string]string
	perBackendExtraHeaders map[filterapi.MCPBackendName]map[string]string
	forwardHeadersResolved bool
	// httpRequest is the incoming client request. It is used to populate the HTTP-level
	// attributes (method, host, path) of authorization requests for MCP methods whose
	// handlers do not otherwise receive the *http.Request. It is set by servePOST and may
	// be nil in tests that invoke handlers directly; authorization then falls back to
	// requestHeaders.
	httpRequest *http.Request
}

// defaultMaxRequestBodySize is the default maximum allowed POST body size in bytes (4 MiB).
const defaultMaxRequestBodySize = 4 * 1024 * 1024

var errNoMatchingBackendSelector = errors.New("backendSelector matches no route backends")

// getMaxRequestBodySize returns the configured POST body limit from the environment variable,
// falling back to 4 MiB if the variable is unset or invalid.
func getMaxRequestBodySize() int64 {
	if v, ok := os.LookupEnv("MCP_PROXY_MAX_REQUEST_BODY_SIZE"); ok {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return defaultMaxRequestBodySize
}

// NewMCPProxy creates a new MCPProxy instance.
func NewMCPProxy(l *slog.Logger, mcpMetrics metrics.MCPMetrics, tracer tracingapi.MCPTracer, sessionCrypto SessionCrypto, logRequestHeaderAttributes map[string]string) (*ProxyConfig, *http.ServeMux, error) {
	toolChangeSignaler := newMultiWatcherSignaler() // used to signal changes to all active sessions.
	cfg := &ProxyConfig{
		sessions:                   newUpstreamSessionPool(defaultSessionLimits(), nil),
		toolChangeSignaler:         toolChangeSignaler,
		tracer:                     tracer,
		sessionCrypto:              sessionCrypto,
		l:                          l,
		client:                     http.Client{}, // No timeout as it's enforced at Envoy level.
		logRequestHeaderAttributes: maps.Clone(logRequestHeaderAttributes),
		maxRequestBodySize:         getMaxRequestBodySize(),
	}
	mux := http.NewServeMux()
	mux.HandleFunc(
		// Must match all paths since the route selection happens at Envoy level and the "route" header is already
		// set when it reaches here. We use that to select the appropriate backends, so we don't need to have different paths here.
		//
		// For example, if we mistakenly set /mcp here, only the route with prefix /mcp will be matched, and other routes
		// with different prefixes will not be matched, which is not desired.
		"/", func(w http.ResponseWriter, r *http.Request) {
			proxy := &mcpRequestContext{
				metrics:        mcpMetrics.WithRequestAttributes(r),
				ProxyConfig:    cfg.forRequest(),
				requestHeaders: r.Header,
				originalPath:   originalPathForRequest(r),
			}
			var serve http.HandlerFunc
			switch {
			// The OAuth Protected Resource Metadata document is served from here rather than
			// as a static direct response so that the resource identifier it advertises can be
			// derived from the scheme, authority and path the client actually used.
			case isProtectedResourceMetadataRequest(externalPath(r)):
				serve = proxy.serveOAuthProtectedResourceMetadata
			case r.Method == http.MethodGet:
				// Modern Streamable HTTP removed the GET session stream. Reject
				// before the legacy handler so a 2026-07-28 client does not get
				// a confusing "missing session ID" 400.
				if isModernProtocolVersion(r.Header.Get(mcpProtocolVersionHeader)) {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				serve = proxy.serveGET
			case r.Method == http.MethodPost:
				serve = proxy.servePOST
			case r.Method == http.MethodDelete:
				// Modern Streamable HTTP removed DELETE session teardown.
				if isModernProtocolVersion(r.Header.Get(mcpProtocolVersionHeader)) {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				serve = proxy.serverDELETE
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			// The config bundle watcher tolerates an incomplete bundle on the initial load and retries on the next tick,
			// so requests can arrive before any config is loaded, when there are no routes to serve them.
			if proxy.mcpProxyConfig == nil {
				http.Error(w, "MCP proxy config is not loaded yet", http.StatusServiceUnavailable)
				return
			}
			// A loaded bundle can have zero routes during deletion. Never
			// restore a stale session against the remaining backend listener.
			if len(proxy.routes) == 0 && r.Header.Get(sessionIDHeader) != "" {
				http.Error(w, "MCP route no longer available", http.StatusNotFound)
				return
			}
			serve(w, r)
		})
	return cfg, mux, nil
}

func originalPathForRequest(r *http.Request) string {
	if r.RequestURI != "" {
		return r.RequestURI
	}
	if r.URL == nil {
		return ""
	}
	return r.URL.RequestURI()
}

func setHeaderIfMissing(h http.Header, key, value string) {
	if h.Get(key) != "" {
		return
	}
	h.Set(key, value)
}

func (m *mcpRequestContext) applyOriginalPathHeaders(req *http.Request) {
	setHeaderIfMissing(req.Header, internalapi.OriginalPathHeader, m.originalPath)
	setHeaderIfMissing(req.Header, internalapi.EnvoyOriginalPathHeader, m.originalPath)
}

func (m *mcpRequestContext) applyLogHeaderMappings(req *http.Request, msg jsonrpc.Message) {
	if req == nil || len(m.logRequestHeaderAttributes) == 0 {
		return
	}
	meta := extractMetaFromJSONRPCMessage(msg)
	for header := range m.logRequestHeaderAttributes {
		if value := lang.CaseInsensitiveValue(meta, header); value != "" {
			req.Header.Set(header, value)
			continue
		}
		if m.requestHeaders == nil {
			continue
		}
		if value := m.requestHeaders.Get(header); value != "" {
			req.Header.Set(header, value)
		}
	}
}

func extractMetaFromJSONRPCMessage(msg jsonrpc.Message) map[string]any {
	req, ok := msg.(*jsonrpc.Request)
	if !ok || req == nil || len(req.Params) == 0 {
		return nil
	}
	var params struct {
		Meta map[string]any `json:"_meta"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return nil
	}
	return params.Meta
}

// selectAuthorizedBackends returns the subset of route backends this request may fan out to.
// spec.backendSelector is evaluated once per candidate backend using the caller's
// headers. JWT/CEL inputs are parsed once and reused across candidates. With no
// selector configured, all route backends are returned.
func (m *mcpRequestContext) selectAuthorizedBackends(routeName filterapi.MCPRouteName, route *mcpProxyConfigRoute) (map[filterapi.MCPBackendName]filterapi.MCPBackend, error) {
	if route.backendSelector == nil {
		return route.backends, nil
	}
	headers := m.requestHeaders
	if headers == nil {
		headers = http.Header{}
	}
	filtered := make(map[filterapi.MCPBackendName]filterapi.MCPBackend, len(route.backends))
	authzCtx := m.newAuthzContext(&authorizationRequest{Headers: headers}, route.backendSelector.VerifiedJWT)
	for name, backend := range route.backends {
		allowed, _ := m.authorizeRequestWith(route.backendSelector, &authorizationRequest{
			Headers: headers,
			Backend: name,
		}, authzCtx)
		if allowed {
			filtered[name] = backend
		}
	}
	if len(filtered) == 0 {
		return nil, fmt.Errorf("%w for route %s", errNoMatchingBackendSelector, routeName)
	}
	return filtered, nil
}

// newSession creates a new session for a downstream client.
// It multiplexes the initialize request to all backends defined in the MCPRoute associated with the downstream request.
// startAt is the time when the overall HTTP request started, used for recording request duration metrics.
func (m *mcpRequestContext) newSession(ctx context.Context, p *mcp.InitializeParams, routeName filterapi.MCPRouteName, subject string, span tracingapi.MCPSpan, startAt time.Time) (*session, error) {
	m.l.Debug("creating new MCP session")

	backends := m.routes[routeName]
	if backends == nil {
		return nil, fmt.Errorf("no backends found for route %s", routeName)
	}

	// Route-level headers are extracted before backendSelector so the same
	// request-derived header set is available for authorization and later
	// backend calls. Per-backend headers are extracted after selection so
	// denied backends never receive forwarded credentials.
	forwardHeaders := extractForwardHeaders(m.requestHeaders, backends.forwardHeaders)

	// spec.backendSelector, if configured, is evaluated once per candidate backend here,
	// at session-initialize time, rather than on every subsequent call in the session.
	// With no selector configured, all backends are considered (unchanged behavior).
	selectedBackends, err := m.selectAuthorizedBackends(routeName, backends)
	if err != nil {
		return nil, err
	}

	perBackendHeaders := m.extractPerBackendHeaders(selectedBackends)
	translate := backends.legacyToModern
	if translate || backends.autoTranslation {
		// Resolve once before the discovery fan-out uses this request concurrently.
		m.extraHeaders, m.perBackendExtraHeaders = forwardHeaders, perBackendHeaders
		m.forwardHeadersResolved = true
		m.translatedHeaders = make(http.Header)
		if backends.autoTranslation {
			if err = m.detectBackends(ctx, routeName, selectedBackends, "initialize"); err != nil {
				return nil, err
			}
			translate = m.auto.modern
			if !translate {
				m.translatedHeaders = nil
				m.clientCallbacks = callbackProfile{}
			}
		}
	}

	var (
		wg      sync.WaitGroup
		entries []compositeSessionEntry
		counter int
	)
	entries = make([]compositeSessionEntry, len(selectedBackends))

	if m.l.Enabled(ctx, slog.LevelDebug) {
		m.l.Debug("initializing MCP sessions to backends", slog.String("route", routeName), slog.Any("backends", backends))
	}
	for _, backend := range selectedBackends {
		entryIndex := counter
		counter++
		// Initialize sessions to all backends in parallel to reduce the overall latency of session creation.
		wg.Go(func() {
			if m.l.Enabled(ctx, slog.LevelDebug) {
				m.l.Debug("creating MCP session", slog.String("backend", backend.Name))
			}
			backendStartAt := time.Now()
			var initResult *initializeResult
			var initErr error
			if translate {
				initResult, initErr = m.initializeModernBackend(ctx, routeName, backend)
				backendMetrics := m.metrics.WithBackend(backend.Name)
				if initErr != nil {
					backendMetrics.RecordMethodErrorCount(ctx, "initialize", p, metrics.MCPStatusError)
					backendMetrics.RecordRequestErrorDuration(ctx, startAt, errorType(initErr), p)
				} else {
					backendMetrics.RecordServerCapabilities(ctx, initResult.result.Capabilities, p)
					backendMetrics.RecordMethodCount(ctx, "initialize", p)
					backendMetrics.RecordRequestDuration(ctx, startAt, p)
				}
			} else {
				initResult, initErr = m.initializeSession(ctx, routeName, backend, p, startAt)
			}
			if initErr != nil {
				m.l.Error("failed to create MCP session", slog.String("backend", backend.Name), slog.String("error", initErr.Error()))
				// If one backend fails, don't fail the overall connection. Create a session to the rest of the backends, as they
				// may provide the needed methods.
				// TODO: should we record a metric for this?
				return
			}
			m.metrics.WithBackend(backend.Name).RecordInitializationDuration(ctx, backendStartAt, p)
			if m.l.Enabled(ctx, slog.LevelDebug) {
				m.l.Debug("created MCP session", slog.String("backend", backend.Name))
			}
			if span != nil {
				span.RecordRouteToBackend(backend.Name, string(initResult.sessionID), true)
			}
			entries[entryIndex] = compositeSessionEntry{
				modern:          translate,
				clientCallbacks: m.clientCallbacks,
				sessionID:       initResult.sessionID,
				backendName:     backend.Name,
				capabilities:    initResult.result.Capabilities,
				protocolVersion: initResult.result.ProtocolVersion,
				instructions:    initResult.result.Instructions,
			}
		})
	}
	wg.Wait()
	// Remove empty entries (failed initializations).
	finalEntries := make([]compositeSessionEntry, 0, len(entries))
	for _, e := range entries {
		// When backendName is empty, it means the initialization failed.
		// As per the comment above, we just skip the failed backends.
		if len(e.backendName) > 0 {
			finalEntries = append(finalEntries, e)
		}
	}
	if len(finalEntries) == 0 {
		// All initializations failed, which means we cannot provide any meaningful operation so we fail the session creation.
		return nil, errors.New("failed to create MCP session to any backend")
	}

	if translate && backends.modernListen {
		limitLegacyNotifications(finalEntries)
	}
	encrypted, err := m.currentSessionCrypto().Encrypt(string(clientToGatewaySessionIDFromEntries(subject, finalEntries, routeName)))
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt session ID: %w", err)
	}

	// Build perBackendSessions map from finalEntries
	perBackendSessions := make(map[filterapi.MCPBackendName]*compositeSessionEntry, len(finalEntries))
	for i := range finalEntries {
		entry := &finalEntries[i]
		perBackendSessions[entry.backendName] = entry
	}

	return &session{
		reqCtx:                 m,
		id:                     secureClientToGatewaySessionID(encrypted),
		route:                  routeName,
		legacyToModern:         translate,
		perBackendSessions:     perBackendSessions,
		extraHeaders:           forwardHeaders,
		perBackendExtraHeaders: perBackendHeaders,
	}, nil
}

// errSessionSubjectMismatch is returned by sessionFromID when the subject embedded in the
// decrypted session ID (set at session creation from the authenticated caller's JWT "sub" claim)
// does not match the current request's authenticated subject. This is the anti-hijacking check
// documented at https://modelcontextprotocol.io/specification/2025-06-18/basic/security_best_practices#session-hijacking:
// without it, any client in possession of a Mcp-Session-Id value (its own or another user's) could
// resume another user's session and act with its already-initialized backend session(s).
var errSessionSubjectMismatch = errors.New("session ID was issued for a different authenticated subject")

// errSessionRouteMismatch is returned by sessionFromID when the route embedded in the decrypted
// session ID does not match the MCPRoute the current request was routed through. Sessions are
// bound to the route they were created on: the resumed session carries that route's backends,
// tool selectors and authorization config, and those must only be applied to requests that went
// through that route's Envoy-side security (e.g. JWT verification). Otherwise a session created
// on an OAuth-protected route could be resumed through a route without OAuth, where the bearer
// token and the subject header are not verified, and the protected route's authorization rules
// would be evaluated against unverified, caller-supplied claims.
var errSessionRouteMismatch = errors.New("session ID was issued for a different route")

// sessionFromID returns the session with the given ID, or error if not found or invalid.
//
// currentRoute is the MCPRoute the current request was routed through (the
// internalapi.MCPRouteHeader set by the Gateway) and MUST match the route embedded in the session
// ID, so that a session can only be resumed through the route it was created on.
//
// currentSubject is the authenticated subject of the current request (see extractSubject) and
// MUST be compared against the subject embedded in the session ID to prevent session hijacking:
// resuming a session must only be allowed for the same authenticated caller that created it.
func (m *mcpRequestContext) sessionFromID(id secureClientToGatewaySessionID, lastEvent secureClientToGatewayEventID, currentRoute filterapi.MCPRouteName, currentSubject string) (*session, error) {
	sessionCrypto := m.currentSessionCrypto()
	decrypted, err := sessionCrypto.Decrypt(string(id))
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt session ID: %w", err)
	}

	perBackendSessionIDs, route, subject, err := clientToGatewaySessionID(decrypted).backendSessionIDs()
	if err != nil {
		return nil, err
	}
	if route != currentRoute {
		return nil, errSessionRouteMismatch
	}
	if subject != currentSubject {
		return nil, errSessionSubjectMismatch
	}
	if len(lastEvent) != 0 {
		decryptedEventID, err := sessionCrypto.Decrypt(string(lastEvent))
		if err != nil {
			return nil, fmt.Errorf("failed to decrypt last event ID: %w", err)
		}
		eventIDs := clientToGatewayEventID(decryptedEventID).backendEventIDs()
		for backend, eventID := range eventIDs {
			entity, ok := perBackendSessionIDs[backend]
			if ok {
				entity.lastEventID = eventID
			}
		}
	}

	// Extract forward headers from the current request based on the route's forwardHeaders config.
	var extraHeaders map[string]string
	var perBackendHeaders map[filterapi.MCPBackendName]map[string]string
	routeConfig := m.routes[route]
	translate := routeConfig != nil && routeConfig.legacyToModern
	first := true
	for name, entry := range perBackendSessionIDs {
		if routeConfig != nil && routeConfig.autoTranslation {
			if _, ok := routeConfig.backends[name]; !ok {
				return nil, errSessionProtocolChanged
			}
			// Keep the handshake decision for the entire session. Every
			// entry in the encrypted ID must agree with the first one.
			if first {
				translate, first = entry.modern, false
			}
		}
		if entry.modern != translate {
			return nil, errSessionProtocolChanged
		}
	}
	if translate {
		m.translatedHeaders = make(http.Header)
	}
	if routeConfig != nil {
		extraHeaders = extractForwardHeaders(m.requestHeaders, routeConfig.forwardHeaders)
		perBackendHeaders = m.extractPerBackendHeaders(routeConfig.backends)
	}

	return &session{id: id, route: route, reqCtx: m, legacyToModern: translate, perBackendSessions: perBackendSessionIDs, extraHeaders: extraHeaders, perBackendExtraHeaders: perBackendHeaders}, nil
}

// backendReportedVersions is one backend's advertised protocol version(s).
// Legacy initialize contributes a single version; modern server/discover may
// contribute a SupportedVersions list. Name is used only in warning logs.
type backendReportedVersions struct {
	name     string
	versions []string
}

// mergedProtocolVersion negotiates the single MCP protocol version the gateway
// advertises to a client, given what each backend supports and (optionally) the
// version the client asked for. It is shared by the stateful legacy initialize
// path (handleInitializeRequest) and the stateless modern server/discover path
// (mergeDiscoverResults) so both negotiate identically.
//
// The negotiated version is:
//
//	max(protocolVersion20250618, min(clientVersion, min(perBackendMax)))
//
// where perBackendMax is the highest version each backend advertises, and the
// min against clientVersion is skipped when clientVersion is empty.
// The floor is applied last so a client (or backend) below 2025-06-18 is
// lifted to the gateway-tested minimum rather than pulling the result down.
//
// Rationale for each clamp:
//   - min across backends: the gateway aggregates several backends behind one
//     endpoint, so it can only honestly guarantee features every backend
//     supports. Advertising a newer version than the weakest backend would let a
//     client rely on capabilities that backend cannot deliver.
//   - min with client: prefer not to advertise newer than the client asked for;
//     the client keys its own behavior off the negotiated version.
//   - max(floor): 2025-06-18 is the version the gateway itself was built and
//     tested against. Applied last so pre-floor clients/backends are lifted
//     rather than dragging the advertised version below what the gateway has
//     ever spoken. A pre-floor client SHOULD disconnect per the MCP spec if it
//     cannot support the returned version; a pre-floor backend may receive
//     requests it cannot parse — both cases are logged as warnings.
//
// NOTE: MCP protocol versions are NOT guaranteed to be backward compatible
// across the transport boundary (e.g. 2024-11-05 used HTTP+SSE while 2025-03-26+
// use Streamable HTTP). Versions are ISO date strings (YYYY-MM-DD), so
// lexicographic comparison yields chronological ordering. Negotiating the
// minimum is a best-effort "honest floor" rather than a correctness guarantee;
// mismatches across a breaking boundary are surfaced via the warnings below.
func mergedProtocolVersion(l *slog.Logger, clientVersion string, backends []backendReportedVersions) string {
	// floor is the oldest version this gateway will advertise. Keep it aligned
	// with legacyProtocolVersions in era.go.
	const floor = protocolVersion20250618

	// Compute the minimum, across backends, of each backend's best (highest)
	// supported version. Backends that reported nothing are ignored: every
	// spec-compliant server MUST return a protocolVersion in its initialize
	// response, so an empty entry means we failed to learn it, not that the
	// backend supports "no version".
	var backendMin string
	var downgradedBackends []string // backends advertising newer than the merged min.
	var flooredBackends []string    // backends whose best version is below the floor.
	type namedMax struct {
		name string
		max  string
	}
	backendMaxes := make([]namedMax, 0, len(backends))
	for _, b := range backends {
		var backendMax string
		for _, v := range b.versions {
			if v == "" {
				continue
			}
			if v > backendMax {
				backendMax = v
			}
		}
		if backendMax == "" {
			continue
		}
		name := b.name
		if name == "" {
			name = fmt.Sprintf("backend[%d]", len(backendMaxes))
		}
		backendMaxes = append(backendMaxes, namedMax{name: name, max: backendMax})
		if backendMin == "" || backendMax < backendMin {
			backendMin = backendMax
		}
	}

	// If we learned nothing from any backend, fall back to the floor.
	if backendMin == "" {
		return floor
	}

	// candidate = min(clientVersion, backendMin). Empty clientVersion means no constraint.
	merged := backendMin
	if clientVersion != "" && clientVersion < merged {
		merged = clientVersion
	}

	// Apply the tested-version floor last so pre-floor clients/backends cannot
	// pull the advertised version below what the gateway has been tested on.
	if merged < floor {
		merged = floor
	}

	// Classify backends for warnings.
	for _, bm := range backendMaxes {
		if bm.max > merged {
			downgradedBackends = append(downgradedBackends, fmt.Sprintf("%s(%s)", bm.name, bm.max))
		}
		if bm.max < floor {
			flooredBackends = append(flooredBackends, fmt.Sprintf("%s(%s)", bm.name, bm.max))
		}
	}

	if l != nil && len(downgradedBackends) > 0 {
		l.Warn("MCP protocol version downgraded below some backends: clients may attempt unsupported features",
			slog.String("merged_version", merged),
			slog.String("downgraded_backends", strings.Join(downgradedBackends, ", ")),
			slog.String("note", "MCP versions are not backward compatible across the 2024-11-05 vs 2025-03-26+ transport boundary"),
		)
	}
	if l != nil && (len(flooredBackends) > 0 || (clientVersion != "" && clientVersion < floor)) {
		attrs := []any{
			slog.String("merged_version", merged),
			slog.String("floor", floor),
		}
		if clientVersion != "" && clientVersion < floor {
			attrs = append(attrs, slog.String("client_requested", clientVersion))
		}
		if len(flooredBackends) > 0 {
			attrs = append(attrs, slog.String("floored_backends", strings.Join(flooredBackends, ", ")))
		}
		l.Warn("MCP protocol version below floor: lifting to gateway-tested minimum; affected backends may receive unparsable requests", attrs...)
	}

	return merged
}

type initializeResult struct {
	sessionID gatewayToMCPServerSessionID
	result    *mcp.InitializeResult
}

func (m *mcpRequestContext) initializeSession(ctx context.Context, routeName filterapi.MCPRouteName, backend filterapi.MCPBackend, p *mcp.InitializeParams, startAt time.Time) (*initializeResult, error) {
	var version string
	if m.auto != nil {
		version = m.auto.legacyVersions[backend.Name]
		if version != "" {
			// Each backend may have advertised a different legacy version.
			params := *p
			params.ProtocolVersion = version
			p = &params
		}
	}
	// Send the initialize request to the MCP backend listener.
	reqID := mustJSONRPCRequestID()
	var (
		sessionID  string
		initResult *mcp.InitializeResult
	)
	{
		// Scoping per each request to avoid leaking Close.
		initializeReq, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal MCP initialize params: %w", err)
		}
		mcpReq := &jsonrpc.Request{Method: "initialize", Params: initializeReq, ID: reqID}
		resp, err := m.invokeJSONRPCRequest(ctx, routeName, backend, nil, mcpReq, p)
		if err != nil {
			return nil, fmt.Errorf("failed to send MCP initialize request: %w", err)
		}
		defer func() {
			ensureHTTPConnectionReused(resp)
		}()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("MCP initialize request failed with status code %d and body=%s", resp.StatusCode, string(body))
		}
		if m.l.Enabled(ctx, slog.LevelDebug) {
			m.l.Debug("MCP initialize request succeeded",
				slog.String("backend", backend.Name),
				slog.String("content type", resp.Header.Get("Content-Type")),
			)
		}

		// Note: some servers are stateless hence no (==empty) session ID.
		sessionID = resp.Header.Get(sessionIDHeader)
		if m.l.Enabled(ctx, slog.LevelDebug) {
			m.l.Debug("initialized MCP session", slog.String("backend", backend.Name))
		}

		var rawMsg jsonrpc.Message
		var sseReader io.Reader = resp.Body
		if resp.Header.Get("Content-Type") != "text/event-stream" {
			body, _ := io.ReadAll(resp.Body)
			msg, ok := tryDecodeJSONRPCMessage(body)
			if ok {
				rawMsg = msg
			} else {
				// Not valid JSON-RPC; fall through to SSE parser with the already-read bytes.
				sseReader = bytes.NewReader(body)
			}
		}
		if rawMsg == nil {
			parser := newSSEEventParser(sseReader, backend.Name)
			var readErr error
			for rawMsg == nil {
				event, parseErr := parser.next()
				// TODO: handle reconnect. We need to re-arrange the event ID so that it will also contain the backend name and the original session ID.
				// 	Since event ID can be arbitrary string, we can shove each backend's last even ID into the event ID just like the session ID.
				if event != nil {
					// Some backends emit non-response events (keep-alives with an
					// empty data line, notifications) before the initialize result.
					// Skip those and keep reading until we find the JSON-RPC response.
					for _, msg := range event.messages {
						if _, ok := msg.(*jsonrpc.Response); ok {
							rawMsg = msg
						}
					}
				}
				if rawMsg != nil {
					// Found the response; a trailing EOF on this same event is not a failure.
					break
				}
				if parseErr != nil {
					readErr = parseErr
					if !errors.Is(parseErr, io.EOF) && !strings.Contains(parseErr.Error(), "context deadline exceeded") {
						m.l.Error("failed to read MCP GET response body", slog.String("error", parseErr.Error()))
					}
					break
				}
			}
			if rawMsg == nil {
				// The SSE stream ended (EOF/deadline) or errored before any JSON-RPC
				// response arrived. Surface a clear error instead of falling through to
				// the misleading "MCP message is not a response: <nil>".
				if readErr != nil && !errors.Is(readErr, io.EOF) && !strings.Contains(readErr.Error(), "context deadline exceeded") {
					return nil, fmt.Errorf("failed to read MCP initialize response from backend %q: %w", backend.Name, readErr)
				}
				return nil, fmt.Errorf("MCP initialize stream from backend %q ended before a JSON-RPC response was received", backend.Name)
			}
		}

		msg, ok := rawMsg.(*jsonrpc.Response)
		if !ok {
			m.l.Warn("MCP message is not a response", slog.String("type", fmt.Sprintf("%T", rawMsg)))
			return nil, fmt.Errorf("MCP message is not a response: %T", rawMsg)
		}
		// TODO: do we need to merge and return the result back?

		// Clean up only an ID returned for this exact handshake. A rejected
		// entry never reaches the composite session or its normal DELETE.
		if m.auto != nil {
			if msg.ID != reqID || msg.Error != nil {
				return nil, errors.New("invalid legacy initialize response")
			}
			if ids := resp.Header.Values(sessionIDHeader); len(ids) != 0 {
				if len(ids) != 1 || !validLegacySessionID(sessionID) {
					return nil, errSessionHandshake
				}
				defer func() {
					if sessionID != "" {
						m.discardAutoSession(ctx, routeName, backend.Name, sessionID)
					}
				}()
			}
		}
		err = json.Unmarshal(msg.Result, &initResult)
		if err != nil {
			m.l.Warn("Failed to decode MCP initialize result", slog.String("error", err.Error()))
			return nil, fmt.Errorf("failed to decode MCP initialize result: %w", err)
		}
		if initResult == nil || (m.auto != nil && (initResult.Capabilities == nil || (version != "" && version != initResult.ProtocolVersion) ||
			(initResult.ProtocolVersion != protocolVersion20251125 && initResult.ProtocolVersion != protocolVersion20250618))) {
			return nil, errors.New("invalid legacy initialize result")
		}
		if m.l.Enabled(ctx, slog.LevelDebug) {
			m.l.Debug("MCP session initialized", slog.Any("capabilities", initResult.Capabilities))
		}
		backendMetrics := m.metrics.WithBackend(backend.Name)
		backendMetrics.RecordServerCapabilities(ctx, initResult.Capabilities, p)
		backendMetrics.RecordMethodCount(ctx, "initialize", p)
		backendMetrics.RecordRequestDuration(ctx, startAt, p)
	}

	// Need to invoke "notifications/initialized" to complete the initialization.
	{
		// Send the notifications/initialized request to the MCP backend listener.
		mcpReq := &jsonrpc.Request{Method: "notifications/initialized", Params: emptyJSONRPCMessage}
		resp, err := m.invokeJSONRPCRequest(ctx, routeName, backend, &compositeSessionEntry{
			sessionID: gatewayToMCPServerSessionID(sessionID),
		}, mcpReq, p)
		if err != nil {
			return nil, fmt.Errorf("failed to send MCP notifications/initialized request: %w", err)
		}
		defer func() {
			ensureHTTPConnectionReused(resp)
		}()
		if resp.StatusCode != http.StatusAccepted {
			body, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("MCP notifications/initialized request failed with status code %d, body=%s", resp.StatusCode, string(body))
		}
		m.metrics.WithBackend(backend.Name).RecordMethodCount(ctx, "notifications/initialized", p)
	}
	if m.l.Enabled(ctx, slog.LevelDebug) {
		m.l.Debug("sent MCP notifications/initialized", slog.String("backend", backend.Name))
	}
	result := &initializeResult{sessionID: gatewayToMCPServerSessionID(sessionID), result: initResult}
	sessionID = "" // Ownership passes to the composite session.
	return result, nil
}

func (m *mcpRequestContext) invokeJSONRPCRequest(ctx context.Context, routeName filterapi.MCPRouteName, backend filterapi.MCPBackend, cse *compositeSessionEntry, msg jsonrpc.Message, params mcp.Params) (*http.Response, error) {
	encoded, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return nil, fmt.Errorf("failed to encode MCP message: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.backendListenerAddr, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("failed to create MCP notifications/initialized request: %w", err)
	}
	addMCPHeaders(req, msg, params, routeName, backend.Name)
	m.applyLogHeaderMappings(req, msg)
	m.applyOriginalPathHeaders(req)
	if cse != nil {
		if len(cse.sessionID) > 0 {
			req.Header.Set(sessionIDHeader, string(cse.sessionID))
		}
		if len(cse.lastEventID) > 0 {
			req.Header.Set(lastEventIDHeader, cse.lastEventID)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	// Forward configured headers to backend.
	if routeConfig := m.routes[routeName]; routeConfig != nil {
		// Route-level headers (e.g., OAuth claimToHeaders).
		for _, header := range routeConfig.forwardHeaders {
			if value := m.requestHeaders.Get(header); value != "" {
				req.Header.Set(header, value)
			}
		}
		// Per-backend headers (from MCPRouteBackendRef.forwardHeaders) with optional renaming.
		if b, ok := routeConfig.backends[backend.Name]; ok {
			for _, fh := range b.ForwardHeaders {
				if value := m.requestHeaders.Get(fh.Name); value != "" {
					req.Header.Set(fh.ForwardName(), value)
				}
			}
		}
	}

	client := m.client
	if m.auto != nil {
		if !m.autoRouteCurrent(routeName) {
			return nil, errSessionStale
		}
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		req.GetBody = nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send MCP notifications/initialized request: %w", err)
	}
	return resp, nil
}

func (m *mcpRequestContext) getBackendForRoute(route, backend filterapi.MCPBackendName) (filterapi.MCPBackend, error) {
	r := m.routes[route]
	if r == nil {
		return filterapi.MCPBackend{}, fmt.Errorf("no route found for %q", route)
	}
	b, ok := r.backends[backend]
	if !ok {
		return filterapi.MCPBackend{}, fmt.Errorf("no backend found for %q in route %q", backend, route)
	}
	return b, nil
}

func mustJSONRPCRequestID() jsonrpc.ID {
	id, err := jsonrpc.MakeID(uuid.NewString())
	if err != nil {
		panic(err)
	}
	return id
}

// ensureHTTPConnectionReused reads and closes the response body to allow connection reuse.
// The following comment is on [http.Response.Body]:
//
//	The default HTTP client's Transport may not
//	reuse HTTP/1.x "keep-alive" TCP connections if the Body is
//	not read to completion and closed.
func ensureHTTPConnectionReused(resp *http.Response) {
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}
