// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
	"github.com/envoyproxy/ai-gateway/internal/version"
)

var (
	errSessionNotFound      = errors.New("session not found")
	errBackendNotFound      = errors.New("backend not found")
	errInvalidToolName      = errors.New("invalid tool name")
	errInvalidPromptName    = errors.New("invalid prompt name")
	errInvalidResourceURI   = errors.New("invalid resource URI")
	errBackendResponseError = errors.New("one or more backends returned an error response")
)

// errToolCall represents a tool execution error with structured information
// about the failed tool call. This allows callers to have better context
// about tool execution failures.
type errToolCall struct {
	toolName        string
	backend         string
	validationError bool
	err             error
}

func (e *errToolCall) Error() string {
	return fmt.Sprintf("tool call failed: tool=%s, backend=%s: %v", e.toolName, e.backend, e.err)
}

func (e *errToolCall) Unwrap() error {
	return e.err
}

// checkToolCallError examines a tools/call response and creates a structured error if isError is true.
// It extracts the tool name from the request params and the error content from the tool result.
// Returns nil if the response is not a tools/call error.
func checkToolCallError(req *jsonrpc.Request, msg *jsonrpc.Response, backendName string) *errToolCall {
	if req == nil || req.Method != "tools/call" || msg.Result == nil {
		return nil
	}

	var toolResult mcp.CallToolResult
	if err := json.Unmarshal(msg.Result, &toolResult); err != nil || !toolResult.IsError {
		return nil
	}

	// Extract tool name from request params
	toolName := ""
	if req.Params != nil {
		var params mcp.CallToolParams
		if err := json.Unmarshal(req.Params, &params); err == nil {
			toolName = params.Name
		}
	}

	// Build error message from tool result content
	var errMsg strings.Builder
	var validationError bool
	errMsg.WriteString("tool returned isError=true")
	if len(toolResult.Content) > 0 {
		errMsg.WriteString(": ")
		for i, content := range toolResult.Content {
			if i > 0 {
				errMsg.WriteString("; ")
			}
			switch c := content.(type) { // extract text
			case *mcp.TextContent:
				errMsg.WriteString(c.Text)

				// In this PR: https://github.com/modelcontextprotocol/go-sdk/pull/863
				// The MCP Go SDK changed from returning a JSON-RPC error and error code indicating a validation error,
				// to returning a successful JSON-RPC message and a tool result with IsError=true.
				// The error details are just a string now and there is no indication of whether it's a validation error or not,
				// so we do a best effort to guess, and fallback to an internal error.
				if strings.Contains(c.Text, "validating") {
					validationError = true
				}
			case *mcp.ImageContent:
				fmt.Fprintf(&errMsg, "[image: %s]", c.MIMEType)
			default:
				// For any other content type, try to marshal to JSON
				if data, err := json.Marshal(content); err == nil {
					errMsg.WriteString(string(data))
				}
			}
		}
	}

	return &errToolCall{
		toolName:        toolName,
		backend:         backendName,
		validationError: validationError,
		err:             errors.New(errMsg.String()),
	}
}

func (m *mcpRequestContext) serveGET(w http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get(sessionIDHeader)
	lastEventID := r.Header.Get(lastEventIDHeader)
	if sessionID == "" {
		m.l.Error("missing session ID in GET request")
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	s, err := m.sessionFromID(secureClientToGatewaySessionID(sessionID), secureClientToGatewayEventID(lastEventID), extractRoute(r), extractSubject(r))
	if err != nil {
		m.l.Error("invalid session ID in GET request", slog.String("session_id", sessionID), slog.String("error", err.Error()))
		http.Error(w, fmt.Sprintf("invalid session ID: %v", err), sessionErrorStatus(err))
		return
	}
	if s.legacyToModern {
		if m.routes[s.route].modernListen {
			m.httpRequest = r
			m.serveModernGET(w, r, s)
			return
		}
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "subscriptions not supported for translated sessions", http.StatusMethodNotAllowed)
		return
	}
	if m.l.Enabled(r.Context(), slog.LevelDebug) {
		m.l.Debug("Received MCP GET request",
			slog.String("mcp_session_id", sessionID),
			slog.String("last_event_id", lastEventID),
			slog.Any("backend_session", s.perBackendSessions))
	}

	w.Header().Set(sessionIDHeader, sessionID)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("transfer-encoding", "chunked")
	w.WriteHeader(http.StatusAccepted)
	if err := s.streamNotifications(r.Context(), w, m.toolChangeSignaler); err != nil && !errors.Is(err, context.Canceled) {
		m.l.Error("failed to collect notifications", slog.String("session_id", sessionID), slog.String("error", err.Error()))
		http.Error(w, "failed to collect notifications", http.StatusInternalServerError)
		return
	}
}

func (m *mcpRequestContext) serverDELETE(w http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get(sessionIDHeader)
	if sessionID == "" {
		m.l.Error("missing session ID in DELETE request")
		http.Error(w, "missing session ID", http.StatusBadRequest)
		return
	}
	// we didn't care about last event id in DELETE.
	s, err := m.sessionFromID(secureClientToGatewaySessionID(sessionID), "", extractRoute(r), extractSubject(r))
	if err != nil {
		m.l.Error("invalid session ID in DELETE request", slog.String("session_id", sessionID), slog.String("error", err.Error()))
		http.Error(w, fmt.Sprintf("invalid session ID: %v", err), sessionErrorStatus(err))
		return
	}
	if s.legacyToModern && m.routes[s.route].modernListen {
		if len(r.Header.Values(sessionIDHeader)) != 1 {
			http.Error(w, "ambiguous session", http.StatusBadRequest)
			return
		}
		m.httpRequest = r
		for name := range s.perBackendSessions {
			if a, accessErr := m.translatedBackendAccess(s, name); accessErr == nil {
				m.cancelSessionSubscriptions(a, string(s.id))
			}
		}
	}
	if s.legacyToModern && m.routes[s.route].modernCallbacks {
		m.cancelCallbacks(s, nil)
	}
	_ = s.Close() // Ignore error as it's not recoverable here. Errors per backend are logged in Close().
	w.WriteHeader(http.StatusOK)
}

// doNotForwardResponseToBackends checks whether the given response doesn't need to be forwarded to the backends.
// This is mostly because those are replies to Ping or ToolChange notifications initiated by hte gateway itself
// (not the backends).
func doNotForwardResponseToBackends(msg *jsonrpc.Response) bool {
	str, ok := msg.ID.Raw().(string)
	return ok && (strings.HasPrefix(str, envoyAIGatewayServerToClientPingRequestIDPrefix) ||
		strings.HasPrefix(str, envoyAIGatewayServerToClientToolsChangedRequestIDPrefix))
}

// serveLegacyPOST handles legacy (pre-2026-07-28) POST requests. The raw JSON-RPC
// message has already been decoded by servePOST. Session resolution stays here so
// the era-neutral dispatcher does not need to know about Mcp-Session-Id.
func (m *mcpRequestContext) serveLegacyPOST(w http.ResponseWriter, r *http.Request, rawMsg jsonrpc.Message, body []byte, startAt time.Time) {
	var s *session
	var (
		ctx           = r.Context()
		err           error
		errType       metrics.MCPErrorType
		requestMethod string
		span          tracingapi.MCPSpan
		params        mcp.Params
		result        handlerResult
	)
	// Arguments are captured in the closure so they are read after the handler
	// returns, not at defer registration.
	defer func() {
		m.recordPOSTCompletion(&postCompletion{
			ctx:     ctx,
			method:  requestMethod,
			errType: errType,
			err:     err,
			startAt: startAt,
			span:    span,
			result:  result,
			params:  params,
			session: s,
		})
	}()
	if sessionID := r.Header.Get(sessionIDHeader); sessionID != "" {
		s, err = m.sessionFromID(secureClientToGatewaySessionID(sessionID), secureClientToGatewayEventID(r.Header.Get(lastEventIDHeader)), extractRoute(r), extractSubject(r))
		if err != nil {
			errType = metrics.MCPErrorInvalidSessionID
			m.l.Error("invalid session ID in POST request", slog.String("session_id", sessionID), slog.String("error", err.Error()))
			http.Error(w, fmt.Sprintf("invalid session ID: %v", err), sessionErrorStatus(err))
			return
		}
	}

	switch msg := rawMsg.(type) {
	case *jsonrpc.Response:
		if s != nil && s.legacyToModern {
			if m.routes[s.route].modernCallbacks && m.acceptCallback(ctx, s, msg, body) {
				m.perBackendMetricsRecorded = true
				w.Header().Set(sessionIDHeader, string(s.id))
				w.WriteHeader(http.StatusAccepted)
				return
			}
			errType = metrics.MCPErrorUnsupportedResponse
			err = errors.New("unexpected client response")
			onLegacyErrorResponse(w, http.StatusBadRequest, err.Error())
			return
		}
		// For legacy path, we do require a Session ID. If it is not present, a 400 Bad Request response should be returned:
		// https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#session-management
		if s == nil {
			errType = metrics.MCPErrorInvalidSessionID
			err = errors.New("missing session ID")
			onLegacyErrorResponse(w, http.StatusBadRequest, "missing session ID")
			return
		}
		if doNotForwardResponseToBackends(msg) {
			w.Header().Set(sessionIDHeader, string(s.clientGatewaySessionID()))
			w.WriteHeader(http.StatusAccepted)
		} else {
			m.l.Debug("Decoded MCP response", slog.Any("response", msg))
			result, err = m.handleClientToServerResponse(ctx, s, w, msg)
		}
	case *jsonrpc.Request:
		requestMethod = msg.Method
		if s != nil && s.legacyToModern {
			if !msg.ID.IsValid() {
				cfg := m.routes[s.route]
				if msg.Method == "notifications/cancelled" && (cfg.modernCallbacks || cfg.modernListen) {
					var cancel struct {
						ID json.RawMessage `json:"requestId"`
					}
					if json.Unmarshal(msg.Params, &cancel) == nil {
						if id, idErr := exactRPCID(cancel.ID); idErr == nil {
							if cfg.modernListen && len(r.Header.Values(sessionIDHeader)) == 1 {
								m.cancelPendingListen(s, id)
							}
							if cfg.modernCallbacks {
								m.cancelCallbacks(s, id)
							}
						}
					}
				}
				// Translated sessions have no upstream notification channel.
				m.perBackendMetricsRecorded = true
				w.WriteHeader(http.StatusAccepted)
				return
			}
			switch msg.Method {
			case "ping":
			case "resources/subscribe", "resources/unsubscribe":
				if !m.routes[s.route].modernListen {
					errType = metrics.MCPErrorUnsupportedMethod
					err = errors.New("method unavailable on translated session")
					onRequestError(w, http.StatusOK, errCodeMethodNotFound, err.Error(), msg.ID)
					return
				}
				var wire continuationEnvelope
				if json.Unmarshal(body, &wire) != nil || wire.Method != msg.Method || wire.Params == nil {
					errType = metrics.MCPErrorInvalidParam
					err = errSubscriptionEvent
					onErrorResponse(w, http.StatusBadRequest, "invalid subscription")
					return
				}
				if _, idErr := exactRPCID(wire.ID); idErr != nil {
					errType = metrics.MCPErrorInvalidJSONRPC
					err = idErr
					onErrorResponse(w, http.StatusBadRequest, "invalid subscription ID")
					return
				}
				w = &callbackWriter{ResponseWriter: w, id: wire.ID}
				fallthrough
			case "tools/list", "tools/call", "resources/list", "resources/templates/list",
				"resources/read", "prompts/list", "prompts/get", "completion/complete":
				if m.routes[s.route].modernCallbacks {
					w, err = prepareCallbackWriter(w, msg, body)
					if err != nil {
						errType = metrics.MCPErrorInvalidJSONRPC
						onErrorResponse(w, http.StatusBadRequest, "invalid translated request")
						return
					}
				}
				// Capture the CEL view before tracing or routing modifies any
				// fields. The same input bytes are used to build the backend call.
				if route := m.routes[s.route]; route != nil && route.authorization.hasCEL() && len(msg.Params) > 0 {
					m.translatedClientParams, err = translatedCELParams(msg.Params)
					if err != nil {
						errType = metrics.MCPErrorInvalidParam
						onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
						return
					}
				}
			default:
				errType = metrics.MCPErrorUnsupportedMethod
				err = errors.New("method unavailable on translated session")
				onRequestError(w, http.StatusOK, errCodeMethodNotFound, err.Error(), msg.ID)
				return
			}
		}
		if m.l.Enabled(ctx, slog.LevelDebug) {
			m.l.Debug("Decoded MCP request",
				slog.Any("id", msg.ID), slog.String("method", msg.Method), slog.String("params", string(msg.Params)))
		}

		// We do require a Session ID. If it is not present for requests other than initialize,
		// a 400 Bad Request response should be returned:
		// https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#session-management
		if s == nil && msg.Method != "initialize" {
			errType = metrics.MCPErrorInvalidSessionID
			err = errors.New("missing session ID")
			onLegacyErrorResponse(w, http.StatusBadRequest, "missing session ID")
			return
		}

		switch msg.Method {
		case "notifications/roots/list_changed":
			params = &mcp.RootsListChangedParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			err = m.handleNotificationsRootsListChanged(ctx, s, w, msg, params, span)
		case "completion/complete":
			params = &mcp.CompleteParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			result, err = m.handleCompletionComplete(ctx, s, w, msg, params.(*mcp.CompleteParams), span)
		case "notifications/progress":
			params = &mcp.ProgressNotificationParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			m.metrics.RecordProgress(ctx, params)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			result, err = m.handleClientToServerNotificationsProgress(ctx, s, w, msg, params.(*mcp.ProgressNotificationParams), span)
		case "initialize":
			// Take capabilities from the wire before tracing re-encodes the
			// SDK params (which may add a default roots capability).
			if cfg := m.routes[extractRoute(r)]; cfg != nil && cfg.legacyToModern && cfg.modernCallbacks {
				m.clientCallbacks = clientCallbackProfile(msg.Params)
			}
			params = &mcp.InitializeParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				m.l.Error("Failed to unmarshal initialize params", slog.String("error", err.Error()))
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid initialize params")
				return
			}
			// The Envoy frontend listener’s HTTPRouteFilter adds the route name header.
			// The MCP proxy uses it to locate the route’s backends and initialize sessions with them.
			route := r.Header.Get(internalapi.MCPRouteHeader)
			if route == "" {
				errType = metrics.MCPErrorInternal
				m.l.Error("cannot find route header in the downstream request")
				onLegacyErrorResponse(w, http.StatusInternalServerError, "missing route header")
				return
			}
			err = m.handleInitializeRequest(ctx, w, msg, params.(*mcp.InitializeParams), route, extractSubject(r), span, startAt)
		case "notifications/initialized":
			// According to the MCP spec, when the server receives a JSON-RPC response or notification from the client
			// and accepts it, the server MUST return HTTP 202 Accepted with an empty body.
			// https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#sending-messages-to-the-server

			// notifications/initialized is a client acknowledgement that doesn't get forwarded to any
			// backend, so there are no per-backend metrics to record. Setting perBackendMetricsRecorded
			// tells the deferred metrics block to skip the generic per-backend metric recording.
			m.perBackendMetricsRecorded = true
			w.WriteHeader(http.StatusAccepted)
			return
		case "logging/setLevel":
			params = &mcp.SetLoggingLevelParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				m.l.Error("Failed to unmarshal set logging level params", slog.String("error", err.Error()))
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid set logging level params")
				return
			}
			err = m.handleSetLoggingLevel(ctx, s, w, msg, params.(*mcp.SetLoggingLevelParams), span)
		case "ping":
			// Ping is intentionally not traced as it's a lightweight health check.
			err = m.handlePing(ctx, w, msg)
		case "prompts/list":
			params = &mcp.ListPromptsParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			err = m.handlePromptListRequest(ctx, s, w, msg, params.(*mcp.ListPromptsParams), span)
		case "prompts/get":
			params = &mcp.GetPromptParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			result, err = m.handlePromptGetRequest(ctx, s, w, msg, params.(*mcp.GetPromptParams))
		case "tools/call":
			params = &mcp.CallToolParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				m.l.Error("Failed to unmarshal params", slog.String("method", msg.Method), slog.String("error", err.Error()))
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			result, err = m.handleToolCallRequest(ctx, s, w, msg, params.(*mcp.CallToolParams), span, r)
		case "tools/list":
			params = &mcp.ListToolsParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			err = m.handleToolsListRequest(ctx, s, w, msg, params.(*mcp.ListToolsParams), span)
		case "resources/list":
			params = &mcp.ListResourcesParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			err = m.handleResourceListRequest(ctx, s, w, msg, params.(*mcp.ListResourcesParams), span)
		case "resources/read":
			params = &mcp.ReadResourceParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			result, err = m.handleResourceReadRequest(ctx, s, w, msg, params.(*mcp.ReadResourceParams))
		case "resources/templates/list":
			params = &mcp.ListResourceTemplatesParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			err = m.handleResourcesTemplatesListRequest(ctx, s, w, msg, params.(*mcp.ListResourceTemplatesParams), span)
		case "resources/subscribe":
			params = &mcp.SubscribeParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			result, err = m.handleResourcesSubscribeRequest(ctx, s, w, msg, params.(*mcp.SubscribeParams), span)
		case "resources/unsubscribe":
			params = &mcp.UnsubscribeParams{}
			span, err = parseParamsAndMaybeStartSpan(ctx, m, msg, params, r.Header)
			if err != nil {
				errType = metrics.MCPErrorInvalidParam
				onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params")
				return
			}
			result, err = m.handleResourcesUnsubscribeRequest(ctx, s, w, msg, params.(*mcp.UnsubscribeParams), span)
		case "notifications/cancelled":
			// The responsibility of cancelling the operation on server side is optional, so we just ignore it for now.
			// https://modelcontextprotocol.io/specification/2025-06-18/basic/utilities/cancellation#behavior-requirements
			//
			// TODO: If we want to do it properly, we need to maintain the request ID to backend mapping in a remote cache.
			// According to the MCP spec, when the server receives a JSON-RPC response or notification from the client
			// and accepts it, the server MUST return HTTP 202 Accepted with an empty body.
			// https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#sending-messages-to-the-server
			w.WriteHeader(http.StatusAccepted)
		default:
			errType = metrics.MCPErrorUnsupportedMethod
			err = fmt.Errorf("unsupported method: %s", msg.Method)
			onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("unsupported method: %s", msg.Method))
			return
		}
		errType = errorType(err)
	default:
		errType = metrics.MCPErrorUnsupportedResponse
		err = errors.New("unsupported JSON-RPC message type")
		onLegacyErrorResponse(w, http.StatusBadRequest, "unsupported JSON-RPC message type")
	}
}

func errorType(err error) metrics.MCPErrorType {
	if err == nil {
		return ""
	}

	// Check if error is a jsonrpc.Error and map the code to appropriate MCPErrorType
	var jsonrpcErr *jsonrpc.Error
	if errors.As(err, &jsonrpcErr) {
		switch jsonrpcErr.Code {
		case jsonrpc.CodeInvalidParams:
			return metrics.MCPErrorInvalidParam
		case jsonrpc.CodeMethodNotFound:
			return metrics.MCPErrorUnsupportedMethod
		case jsonrpc.CodeInvalidRequest, jsonrpc.CodeParseError:
			return metrics.MCPErrorInvalidJSONRPC
		case jsonrpc.CodeInternalError:
			return metrics.MCPErrorInternal
		default:
			return metrics.MCPErrorInternal
		}
	}

	// Check for specific error types
	if errors.Is(err, errLegacyUnsupported) {
		return metrics.MCPErrorUnsupportedMethod
	}
	if errors.Is(err, errBackendNotFound) || errors.Is(err, errSessionNotFound) ||
		errors.Is(err, errInvalidToolName) || errors.Is(err, errInvalidPromptName) ||
		errors.Is(err, errInvalidResourceURI) {
		return metrics.MCPErrorInvalidParam
	}
	var toolCallValidaitonError *errToolCall
	if errors.As(err, &toolCallValidaitonError) && toolCallValidaitonError.validationError {
		return metrics.MCPErrorInvalidParam
	}

	// Check for joined errors last, as it's more expensive (recursive)
	var joinedErrs interface{ Unwrap() []error }
	if errors.As(err, &joinedErrs) {
		errs := joinedErrs.Unwrap()
		for _, e := range errs {
			if errType := errorType(e); errType != "" && errType != metrics.MCPErrorInternal {
				return errType
			}
		}
		return metrics.MCPErrorInternal
	}

	return metrics.MCPErrorInternal
}

// handleInitializeRequest handles the "initialize" JSON-RPC method.
func (m *mcpRequestContext) handleInitializeRequest(ctx context.Context, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.InitializeParams, route, subject string, span tracingapi.MCPSpan, startAt time.Time) error {
	// Mark that per-backend metrics will be recorded to avoid duplicate recording in defer.
	// This must be set early to handle any early returns that might occur.
	// Both the native and translated handshake record their own backend metrics.
	m.perBackendMetricsRecorded = true

	m.metrics.RecordClientCapabilities(ctx, p.Capabilities, p)
	s, err := m.newSession(ctx, p, route, subject, span, startAt)
	if err != nil {
		m.l.Error("failed to create new session", slog.String("error", err.Error()))
		switch {
		case errors.Is(err, errSessionStale):
			m.perBackendMetricsRecorded = false
			onLegacyErrorResponse(w, http.StatusServiceUnavailable, "MCP route changed during discovery")
		case errors.Is(err, errAutoDiscovery):
			m.perBackendMetricsRecorded = false
			onLegacyErrorResponse(w, http.StatusBadGateway, err.Error())
		case errors.Is(err, errNoMatchingBackendSelector):
			// This is an authorization decision, not a system failure.
			onLegacyErrorResponse(w, http.StatusForbidden, "access denied")
		default:
			onLegacyErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("failed to create new session: %v", err))
		}
		return err
	}
	// initialize is the one method that creates the client-facing session rather
	// than being handed one, so it records it here; every other method is covered
	// by the deferred block in servePOST.
	if span != nil {
		span.RecordClientSession(string(s.clientGatewaySessionID()))
	}

	result := mcp.InitializeResult{ProtocolVersion: s.mergedProtocolVersion(p.ProtocolVersion), ServerInfo: &mcp.Implementation{}}
	result.ServerInfo.Name = "envoy-ai-gateway"
	result.ServerInfo.Version = version.Parse()
	result.Capabilities = s.mergedCapabilities()
	result.Instructions = s.mergedInstructions()

	marshal, err := json.Marshal(result)
	if err != nil {
		m.l.Error("failed to create new session", slog.String("error", err.Error()))
		onLegacyErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("failed to create new session: %v", err))
		return err
	}

	// Convert it to raw JSON message.
	data, err := jsonrpc.EncodeMessage(&jsonrpc.Response{
		ID:     req.ID,
		Result: marshal,
	})
	if err != nil {
		m.l.Error("failed to create new session", slog.String("error", err.Error()))
		onLegacyErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("failed to create new session: %v", err))
		return err
	}
	if m.l.Enabled(ctx, slog.LevelDebug) {
		m.l.Debug("MCP session initialized", slog.String("mcp_session_id", string(s.clientGatewaySessionID())))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(sessionIDHeader, string(s.clientGatewaySessionID()))
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(data)
	return err
}

// handleClientToServerResponse handles the response from client to server.
//
// The idea is that the request ID is constructed in maybeServerToClientRequestModify to include the original request ID, type, backend name and path prefix.
// So here we need to parse the ID and restore the original ID before sending it to the backend.
func (m *mcpRequestContext) handleClientToServerResponse(ctx context.Context, s *session, w http.ResponseWriter, res *jsonrpc.Response) (handlerResult, error) {
	clientToServer, ok := res.ID.Raw().(string)
	// We should've modified the server->client request ID to include the backend name.
	if !ok {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid response ID type: %v", res.ID.Raw()))
		return handlerResult{}, errors.New("invalid response ID type")
	}
	// TODO: we might want to encrypt/sign the ID to prevent tampering just like session in maybeServerToClientRequestModify.
	//		If we do that, we need to decrypt/verify it here.
	parts := strings.Split(clientToServer, nameSeparator)
	if len(parts) != 3 {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid response ID format: %s", clientToServer))
		return handlerResult{}, errors.New("invalid response ID format")
	}
	originalIDRaw := parts[0]
	typeIdentifier := parts[1]
	backendName := parts[2]
	result := handlerResult{backendName: backendName}
	var id jsonrpc.ID
	switch typeIdentifier {
	case "i": // ID is an int64 encoded as bytes.
		i64, err := strconv.ParseInt(originalIDRaw, 10, 64)
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, "invalid response ID format")
			return result, fmt.Errorf("invalid response ID format: %w", err)
		}
		id, err = jsonrpc.MakeID(float64(i64))
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, "invalid response ID format")
			return result, fmt.Errorf("invalid response ID format: %w", err)
		}
		if m.l.Enabled(ctx, slog.LevelDebug) {
			m.l.Debug("Parsed int64 ID", slog.Int64("id", i64), slog.Any("jsonrpc_id", id))
		}
	case "f": // ID is a float64 encoded as bytes.
		b, err := hex.DecodeString(originalIDRaw)
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, "invalid response ID format")
			return result, fmt.Errorf("invalid response ID format: %w: %s", err, originalIDRaw)
		}
		if len(b) != 8 {
			onLegacyErrorResponse(w, http.StatusBadRequest, "invalid response ID format")
			return result, fmt.Errorf("invalid response ID format: float64 ID requires 8 bytes, got %d", len(b))
		}
		id, err = jsonrpc.MakeID(math.Float64frombits(binary.LittleEndian.Uint64(b)))
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, "invalid response ID format")
			return result, fmt.Errorf("invalid response ID format: %w", err)
		}
		if m.l.Enabled(ctx, slog.LevelDebug) {
			m.l.Debug("Parsed float64 ID", slog.Float64("id", math.Float64frombits(binary.LittleEndian.Uint64(b))), slog.Any("jsonrpc_id", id))
		}
	case "s": // ID is a string encoded as base64.
		decoded, err := base64.StdEncoding.DecodeString(originalIDRaw)
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, "invalid response ID format")
			return result, fmt.Errorf("invalid response ID format: %w: %s", err, originalIDRaw)
		}
		id, err = jsonrpc.MakeID(string(decoded))
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, "invalid response ID format")
			return result, fmt.Errorf("invalid response ID format: %w", err)
		}
		if m.l.Enabled(ctx, slog.LevelDebug) {
			m.l.Debug("Parsed string ID", slog.String("id", originalIDRaw), slog.Any("jsonrpc_id", id))
		}
	default:
		onLegacyErrorResponse(w, http.StatusBadRequest, "invalid response ID type identifier")
		return result, fmt.Errorf("invalid response ID type identifier: %s", typeIdentifier)
	}
	res.ID = id

	backend, err := m.getBackendForRoute(s.route, backendName)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusNotFound, fmt.Sprintf("unknown backend %s", backendName))
		return result, fmt.Errorf("%w: unknown backend %s", errBackendNotFound, backendName)
	}

	cse := s.getCompositeSessionEntry(backendName)
	if cse == nil {
		// No session for this backend usually means backendSelector excluded it for this
		// session; treat it as an authorization decision rather than a malformed request.
		onLegacyErrorResponse(w, http.StatusForbidden, fmt.Sprintf("no MCP session found for backend %s", backendName))
		return result, fmt.Errorf("%w: no MCP session found for backend %s", errSessionNotFound, backendName)
	}
	resp, err := m.invokeJSONRPCRequest(ctx, s.route, backend, cse, res, nil)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("failed to send: %v", err))
		return result, err
	}
	defer func() {
		ensureHTTPConnectionReused(resp)
	}()
	copyProxyHeaders(resp, w)
	w.Header().Set(sessionIDHeader, string(s.clientGatewaySessionID()))
	return result, m.proxyResponseBody(ctx, s, w, resp, nil, backend, nil)
}

func (m *mcpRequestContext) handleToolCallRequest(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.CallToolParams, span tracingapi.MCPSpan, r *http.Request) (handlerResult, error) {
	var (
		backendName, toolName string
		resolvedFromIndex     bool
	)
	// route.neverModeToolIndex is static, per-route config (see LoadConfig), so this lookup is
	// consistent regardless of how many separate HTTP requests this client session is made of.
	if route := m.routes[s.route]; route != nil {
		if indexedBackend, inIndex := route.neverModeToolIndex[p.Name]; inIndex {
			backendName, toolName, resolvedFromIndex = indexedBackend, p.Name, true
		}
	}
	if !resolvedFromIndex {
		var err error
		backendName, toolName, err = upstreamResourceName(p.Name)
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid tool name %s: %v", p.Name, err))
			return handlerResult{}, err
		}
	}

	result := handlerResult{backendName: backendName}

	backend, err := m.getBackendForRoute(s.route, backendName)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusNotFound, fmt.Sprintf("unknown backend %s", backendName))
		return result, fmt.Errorf("%w: unknown backend %s", errBackendNotFound, backendName)
	}

	// Validate that the tool is whitelisted for this route.
	route := m.routes[s.route]
	if route == nil {
		// This should never happen as the route must have been validated when the session is created.
		onLegacyErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("route not found: %s", s.route))
		return result, fmt.Errorf("route not found: %s", s.route)
	}

	selector := route.toolSelectors[backendName]
	if selector != nil && !selector.allows(toolName) {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid tool name: %s", toolName))
		return result, fmt.Errorf("%w: %s", errInvalidToolName, toolName)
	}

	// Enforce authentication if required by the route.
	if route.authorization != nil {
		httpPath := ""
		if r.URL != nil {
			httpPath = r.URL.Path
		}
		allowed, requiredScopes := m.authorizeRequest(route.authorization, &authorizationRequest{
			Headers:      r.Header,
			HTTPMethod:   r.Method,
			Host:         r.Host,
			HTTPPath:     httpPath,
			MCPMethod:    req.Method,
			Backend:      backendName,
			Tool:         toolName,
			Params:       p,
			clientParams: m.translatedClientParams,
		})
		if !allowed {
			m.setInsufficientScopeChallenge(w, r, route, requiredScopes)
			onLegacyErrorResponse(w, http.StatusForbidden, "access denied")
			return result, errAuthorizationDenied
		}
	}

	cse := s.getCompositeSessionEntry(backendName)
	if cse == nil {
		// No session for this backend usually means backendSelector excluded it for this
		// session; treat it as an authorization decision rather than a malformed request.
		onLegacyErrorResponse(w, http.StatusForbidden, fmt.Sprintf("no MCP session found for backend %s", backendName))
		return result, fmt.Errorf("%w: no MCP session found for backend %s", errSessionNotFound, backendName)
	}

	// Send the request to the MCP backend listener.
	p.Name = toolName
	if cse.modern {
		if span != nil {
			span.RecordRouteToBackend(backend.Name, "", false)
		}
		return result, m.translatedCall(ctx, w, s, backend, req, p, span)
	}
	param, _ := json.Marshal(p)
	if m.l.Enabled(ctx, slog.LevelDebug) {
		logger := m.l.With(slog.String("tool", p.Name), slog.Any("session", cse))
		logger.Debug("Routing to backend")
	}
	if span != nil {
		span.RecordRouteToBackend(backend.Name, string(cse.sessionID), false)
	}
	req.Params = param
	return result, m.invokeAndProxyResponse(ctx, s, w, backend, cse, req, p, span)
}

func (m *mcpRequestContext) proxyResponseBody(ctx context.Context, s *session, w http.ResponseWriter, resp *http.Response,
	req *jsonrpc.Request, backend filterapi.MCPBackend, span tracingapi.MCPSpan,
) error {
	// Some backends (e.g. Slack MCP) send SSE data despite Content-Type: application/json.
	// Try to decode as a single JSON-RPC message first; if that fails, fall through to the
	// SSE parser using the already-read bytes.
	var sseReader io.Reader = resp.Body
	if isJSONContentType(resp.Header.Get("Content-Type")) {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			m.l.Error("failed to read response body", slog.String("error", err.Error()))
			return err
		}
		_msg, ok := tryDecodeJSONRPCMessage(body)
		if ok {
			var responseError error
			switch msg := _msg.(type) {
			case *jsonrpc.Request:
				if err = m.maybeServerToClientRequestModify(ctx, msg, backend.Name); err != nil {
					m.l.Error("failed to modify server->client request", slog.String("error", err.Error()))
					return err
				}
				body, _ = jsonrpc.EncodeMessage(msg)
			case *jsonrpc.Response:
				if req != nil {
					if err = m.maybeResponseModify(ctx, s, req, msg, backend.Name); err != nil {
						m.l.Error("failed to modify response", slog.String("error", err.Error()))
						return err
					}
					msg.ID = req.ID

					// Check if this is a JSON-RPC error response
					if msg.Error != nil {
						responseError = msg.Error
					} else if toolErr := checkToolCallError(req, msg, backend.Name); toolErr != nil {
						// Check if this is a tools/call response with isError=true
						responseError = toolErr
					}

					body, _ = jsonrpc.EncodeMessage(msg)
				}
				recordToolCallResult(span, req, msg)
				m.recordResponse(ctx, msg)
			}

			// We need to update the content length since we might have modified the ID.
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(body)

			return responseError
		}
		// Body claimed application/json but isn't valid JSON-RPC (e.g. some backends
		// send SSE data despite the content type). Fall through to the SSE parser
		// using the already-read body bytes since resp.Body is now drained.
		m.l.Info("response Content-Type is application/json but body is not valid JSON-RPC, falling back to SSE parsing",
			slog.String("backend", backend.Name))
		sseReader = bytes.NewReader(body)
	}

	// io.Copy won't flush until the end, which doesn't happen for streaming responses.
	// So we need to read the body in chunks and flush after each chunk.
	if m.l.Enabled(ctx, slog.LevelDebug) {
		m.l.Debug("Starting to stream MCP response body", slog.String("content_type", resp.Header.Get("Content-Type")), slog.String("mcp_session_id", resp.Header.Get(sessionIDHeader)))
	}
	w.WriteHeader(resp.StatusCode)
	// For single-backend operations, metrics are recorded in the defer of servePOST,
	// so we don't need to track startAt in events here.
	parser := newSSEEventParser(sseReader, backend.Name)

	// Collect errors from multiple events to return them all to the caller
	var responseErrors []error
	for {
		event, err := parser.next()
		// TODO: handle reconnect. We need to re-arrange the event ID so that it will also contain the backend name and the original session ID.
		// 	Since event ID can be arbitrary string, we can shove each backend's last even ID into the event ID just like the session ID.
		if event != nil {
			// update per backend last event id then regenerate event id.
			prev := event.id
			s.setLastEventID(event.backend, event.id)
			event.id = s.lastEventID()
			if m.l.Enabled(ctx, slog.LevelDebug) {
				m.l.Debug("Changed event ID", slog.String("backend", event.backend),
					slog.String("prev_event_id", prev),
					slog.String("event_id", event.id))
			}

			for _, _msg := range event.messages {
				switch msg := _msg.(type) {
				case *jsonrpc.Request:
					if err = m.maybeServerToClientRequestModify(ctx, msg, backend.Name); err != nil {
						m.l.Error("failed to modify server->client request", slog.String("error", err.Error()))
						continue
					}
				case *jsonrpc.Response:
					// Correct the ID to match the original request if possible.
					if req != nil {
						if err = m.maybeResponseModify(ctx, s, req, msg, backend.Name); err != nil {
							m.l.Error("failed to modify response", slog.String("error", err.Error()))
							continue
						}
						msg.ID = req.ID

						// Check if this is a JSON-RPC error response
						if msg.Error != nil {
							// Collect error to return to caller
							responseErrors = append(responseErrors, msg.Error)
						} else if toolErr := checkToolCallError(req, msg, backend.Name); toolErr != nil {
							// Check if this is a tools/call response with isError=true
							responseErrors = append(responseErrors, toolErr)
						}
						recordToolCallResult(span, req, msg)
					}
					m.recordResponse(ctx, msg)
				}
			}
			event.writeAndMaybeFlush(w)
		}
		if err != nil {
			if errors.Is(err, io.EOF) || strings.Contains(err.Error(), "context deadline exceeded") {
				break
			}
			m.l.Error("failed to read MCP GET response body", slog.String("error", err.Error()))
			break
		}
	}
	return errors.Join(responseErrors...)
}

// https://modelcontextprotocol.io/specification/2025-06-18/basic/utilities/progress#progress
const progressTokenMetadataKey = "progressToken"

func (m *mcpRequestContext) maybeUpdateProgressTokenMetadata(ctx context.Context, meta mcp.Meta, backendName filterapi.MCPBackendName) bool {
	// TODO: maybe enctrypt/sign the progress token to prevent tampering just like session/event ID.
	originalPt, ok := meta[progressTokenMetadataKey]
	if !ok {
		return false
	}
	var newPt string
	switch v := originalPt.(type) {
	case string:
		base64Encoded := base64.StdEncoding.EncodeToString([]byte(v))
		newPt = fmt.Sprintf("%s%ss%s%s", base64Encoded, nameSeparator, nameSeparator, backendName)
	case int64:
		newPt = fmt.Sprintf("%d%si%s%s", v, nameSeparator, nameSeparator, backendName)
	case float64:
		// Bytes encoded as number will be decoded as float64.
		buf := [8]byte{}
		b := buf[:]
		binary.LittleEndian.PutUint64(b, math.Float64bits(v))
		newPt = fmt.Sprintf("%x%sf%s%s", b, nameSeparator, nameSeparator, backendName)
	case nil:
		return false // Valid per spec.
	default:
		m.l.Warn("TODO/BUG: unsupported progressToken type in metadata", slog.String("type", fmt.Sprintf("%T", v)))
		return false
	}

	meta["progressToken"] = newPt
	if m.l.Enabled(ctx, slog.LevelDebug) {
		m.l.Debug("Modified progressToken in metadata", slog.Any("old_progress_token", originalPt), slog.String("new_progress_token", newPt), slog.String("backend", backendName))
	}
	return true
}

// maybeResponseModify modifies the client->server response to include the backend name where needed.
// URI rewriting uses the same raw-JSON helpers as the modern path so unknown
// fields on tools/call, prompts/get, and resources/read results are preserved.
//
// s is the client session the request belongs to; it may be nil, in which case no route-specific
// rewriting (such as forcing private caching on authorized routes) is applied.
func (m *mcpRequestContext) maybeResponseModify(_ context.Context, s *session, req *jsonrpc.Request, msg *jsonrpc.Response, backend filterapi.MCPBackendName) error {
	if msg.Result == nil {
		return nil
	}
	switch req.Method {
	case "resources/read":
		var route *mcpProxyConfigRoute
		if s != nil {
			route = m.routes[s.route]
		}
		if rewritten, ok := rewriteResourcesReadResult(json.RawMessage(msg.Result), backend, routeHasAuthorization(route)); ok {
			msg.Result = []byte(rewritten)
		}
	case "tools/call":
		if rewritten, ok := rewriteToolsCallResult(json.RawMessage(msg.Result), backend); ok {
			msg.Result = []byte(rewritten)
		}
	case "prompts/get":
		if rewritten, ok := rewritePromptsGetResult(json.RawMessage(msg.Result), backend); ok {
			msg.Result = []byte(rewritten)
		}
	}
	return nil
}

// maybeServerToClientRequestModify modifies the server->client request ID to include the backend name and path prefix
// so that we can route the client->server response back to the correct backend.
//
// This essentially prepares the request for the future invocation of handleClientToServerResponse.
func (m *mcpRequestContext) maybeServerToClientRequestModify(ctx context.Context, msg *jsonrpc.Request, backend filterapi.MCPBackendName) error {
	switch msg.Method {
	case "roots/list":
		if msg.Params != nil {
			params := &mcp.ListRootsParams{}
			if err := json.Unmarshal(msg.Params, params); err != nil {
				return fmt.Errorf("failed to unmarshal roots/list params: %w", err)
			}
			if m.maybeUpdateProgressTokenMetadata(ctx, params.Meta, backend) {
				msg.Params, _ = json.Marshal(params) // Already decoded params, so ignore error.
			}
		}
	case "sampling/createMessage":
		if msg.Params != nil {
			params := &mcp.CreateMessageParams{}
			if err := json.Unmarshal(msg.Params, params); err != nil {
				return fmt.Errorf("failed to unmarshal sampling/createMessage params: %w", err)
			}
			if m.maybeUpdateProgressTokenMetadata(ctx, params.Meta, backend) {
				msg.Params, _ = json.Marshal(params) // Already decoded params, so ignore error.
			}
		}
	case "elicitation/create":
		if msg.Params != nil {
			params := &mcp.ElicitParams{}
			if err := json.Unmarshal(msg.Params, params); err != nil {
				return fmt.Errorf("failed to unmarshal elicitation/create params: %w", err)
			}
			if m.maybeUpdateProgressTokenMetadata(ctx, params.Meta, backend) {
				msg.Params, _ = json.Marshal(params) // Already decoded params, so ignore error.
			}
		}
	case "notifications/resources/updated":
		if msg.Params != nil {
			params := &mcp.ResourceUpdatedNotificationParams{}
			if err := json.Unmarshal(msg.Params, params); err != nil {
				return fmt.Errorf("failed to unmarshal elicitation/create params: %w", err)
			}
			params.URI = downstreamResourceURI(params.URI, backend)
			msg.Params, _ = json.Marshal(params) // Already decoded params, so ignore error.
		}
	default:
		// Others are not server->client requests that we care about.
		return nil
	}

	var prefixedID string
	switch v := msg.ID.Raw().(type) {
	case nil:
		return errors.New("missing id in the server->client request")
	case int64:
		prefixedID = fmt.Sprintf("%d%si%s%s", v, nameSeparator, nameSeparator, backend)
	case float64:
		// Bytes encoded as number will be decoded as float64.
		buf := [8]byte{}
		b := buf[:]
		binary.LittleEndian.PutUint64(b, math.Float64bits(v))
		prefixedID = fmt.Sprintf("%x%sf%s%s", b, nameSeparator, nameSeparator, backend)
	case string:
		encoded := base64.StdEncoding.EncodeToString([]byte(v))
		prefixedID = fmt.Sprintf("%s%ss%s%s", encoded, nameSeparator, nameSeparator, backend)
	default:
		return fmt.Errorf("BUG/TODO: unsupported id type %T in the server->client request", v)
	}
	// TODO: we might want to encrypt/sign the ID to prevent tampering just like session/event ID.
	newID, err := jsonrpc.MakeID(prefixedID)
	if err != nil {
		return fmt.Errorf("failed to make new ID %q: %w", prefixedID, err)
	}
	if m.l.Enabled(ctx, slog.LevelDebug) {
		m.l.Debug("Modified server->client request ID", slog.Any("old_id", msg.ID), slog.Any("new_id", newID), slog.String("backend", backend))
	}
	msg.ID = newID
	return nil
}

// recordToolCallResult records the tools/call result payload on the span. The
// span decides whether the content is actually recorded based on the
// message-content capture opt-in, so this is a no-op for other methods, a nil
// span, or an error response.
func recordToolCallResult(span tracingapi.MCPSpan, req *jsonrpc.Request, msg *jsonrpc.Response) {
	if span == nil || req == nil || req.Method != "tools/call" || msg.Result == nil {
		return
	}
	span.RecordToolCallResult(msg.Result)
}

func (m *mcpRequestContext) recordResponse(ctx context.Context, rawMsg jsonrpc.Message) {
	switch msg := rawMsg.(type) {
	case *jsonrpc.Response:
		if m.l.Enabled(ctx, slog.LevelDebug) {
			m.l.Debug("Decoded MCP response from server",
				slog.Any("id", msg.ID),
				slog.String("result", string(msg.Result)),
				slog.Any("error", msg.Error))
		}
	case *jsonrpc.Request:
		if m.l.Enabled(ctx, slog.LevelDebug) {
			m.l.Debug("Decoded MCP request from server", slog.Any("method", msg.Method))
		}
		knownMethod := true
		switch msg.Method {
		case "notifications/prompts/list_changed":
		case "notifications/resources/list_changed":
		case "notifications/resources/updated":
		case "notifications/progress":
			params := &mcp.ProgressNotificationParams{}
			if err := json.Unmarshal(msg.Params, &params); err != nil {
				m.l.Error("Failed to unmarshal params", slog.String("method", msg.Method), slog.String("error", err.Error()))
			}
			m.metrics.RecordProgress(ctx, params)
		case "notifications/message":
		case "notifications/tools/list_changed":
		case "roots/list":
		case "sampling/createMessage":
		case "elicitation/create":
		default:
			knownMethod = false
			m.metrics.RecordMethodErrorCount(ctx, msg.Method, nil, metrics.MCPStatusError)
			m.l.Warn("Unsupported MCP request method from server", slog.String("method", msg.Method))
		}
		if knownMethod {
			m.metrics.RecordMethodCount(ctx, msg.Method, nil)
		}
	default:
		m.l.Warn("unexpected message type in MCP response", slog.Any("message", msg))
	}
}

func (m *mcpRequestContext) handleResourceReadRequest(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.ReadResourceParams) (handlerResult, error) {
	backendName, resourceName, err := upstreamResourceURI(p.URI)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid resource name %s: %v", p.URI, err))
		return handlerResult{}, err
	}
	result := handlerResult{backendName: backendName}
	backend, err := m.getBackendForRoute(s.route, backendName)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusNotFound, fmt.Sprintf("unknown backend %s", backendName))
		return result, fmt.Errorf("%w: unknown backend %s in resource name %s", errBackendNotFound, backendName, p.URI)
	}
	if !m.authorizeBackendMethod(w, s, req.Method, backendName, p) {
		return result, errAuthorizationDenied
	}
	sess := s.getCompositeSessionEntry(backendName)
	if sess == nil {
		// No session for this backend usually means backendSelector excluded it for this
		// session; treat it as an authorization decision rather than a malformed request.
		onLegacyErrorResponse(w, http.StatusForbidden, fmt.Sprintf("no MCP session found for backend %s", backendName))
		return result, fmt.Errorf("%w: no MCP session found for backend %s", errSessionNotFound, backendName)
	}
	// Send the request to the MCP backend listener.
	p.URI = resourceName
	if sess.modern {
		return result, m.translatedCall(ctx, w, s, backend, req, p, nil)
	}
	param, _ := json.Marshal(p)
	if m.l.Enabled(ctx, slog.LevelDebug) {
		logger := m.l.With(slog.String("method", req.Method), slog.Any("session_", sess),
			slog.String("resource", p.URI))
		logger.Debug("Routing to backend")
	}
	req.Params = param
	return result, m.invokeAndProxyResponse(ctx, s, w, backend, sess, req, p, nil)
}

// handleResourcesSubscribeRequest handles the "resources/subscribe" JSON-RPC method.
func (m *mcpRequestContext) handleResourcesSubscribeRequest(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.SubscribeParams, span tracingapi.MCPSpan) (handlerResult, error) {
	return m.handleResourcesSubscriptionRequest(ctx, s, w, req, p, span)
}

// handleResourcesUnsubscribeRequest handles the "resources/unsubscribe" JSON-RPC method.
func (m *mcpRequestContext) handleResourcesUnsubscribeRequest(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.UnsubscribeParams, span tracingapi.MCPSpan) (handlerResult, error) {
	return m.handleResourcesSubscriptionRequest(ctx, s, w, req, p, span)
}

func (m *mcpRequestContext) handleResourcesSubscriptionRequest(ctx context.Context, s *session, w http.ResponseWriter,
	req *jsonrpc.Request, p mcp.Params, // *mcp.SubscribeParams or *mcp.UnsubscribeParams.
	span tracingapi.MCPSpan,
) (handlerResult, error) {
	var uri string
	switch v := p.(type) {
	case *mcp.SubscribeParams:
		uri = v.URI
	case *mcp.UnsubscribeParams:
		uri = v.URI
	default:
		return handlerResult{}, fmt.Errorf("invalid params type")
	}
	backendName, resourceName, err := upstreamResourceURI(uri)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid resource name %s: %v", uri, err))
		return handlerResult{}, err
	}
	result := handlerResult{backendName: backendName}
	backend, err := m.getBackendForRoute(s.route, backendName)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusNotFound, fmt.Sprintf("unknown backend %s", backendName))
		return result, fmt.Errorf("%w: unknown backend %s in resource name %s", errBackendNotFound, backendName, uri)
	}
	if !m.authorizeBackendMethod(w, s, req.Method, backendName, p) {
		return result, errAuthorizationDenied
	}
	cse := s.getCompositeSessionEntry(backendName)
	if cse == nil {
		// No session for this backend usually means backendSelector excluded it for this
		// session; treat it as an authorization decision rather than a malformed request.
		onLegacyErrorResponse(w, http.StatusForbidden, fmt.Sprintf("no MCP session found for backend %s", backendName))
		return result, fmt.Errorf("%w: no MCP session found for backend %s", errSessionNotFound, backendName)
	}

	if s.legacyToModern {
		return result, m.changeModernSubscription(ctx, w, s, req, uri, backendName, resourceName, cse.capabilities)
	}

	// update the resource name in params to the downstream name.
	switch v := p.(type) {
	case *mcp.SubscribeParams:
		v.URI = resourceName
	case *mcp.UnsubscribeParams:
		v.URI = resourceName
	}

	param, _ := json.Marshal(p)
	if m.l.Enabled(ctx, slog.LevelDebug) {
		logger := m.l.With(
			slog.String("method", req.Method),
			slog.String("resource", resourceName),
			slog.String("backend", backend.Name),
			slog.Any("session", cse),
		)
		logger.Debug("Routing to backend")
	}
	if span != nil {
		span.RecordRouteToBackend(backend.Name, string(cse.sessionID), false)
	}
	req.Params = param
	return result, m.invokeAndProxyResponse(ctx, s, w, backend, cse, req, p, nil)
}

// authorizeBackendMethod evaluates the session route's authorization policy for a non-tool MCP
// method addressed to a single backend (resources/read, resources/subscribe, prompts/get,
// completion/complete, ...). On denial it writes the 403 response and returns false.
func (m *mcpRequestContext) authorizeBackendMethod(w http.ResponseWriter, s *session, method string, backendName filterapi.MCPBackendName, params mcp.Params) bool {
	route := m.routes[s.route]
	allowed, requiredScopes := m.authorizeMethod(route, method, backendName, params)
	if !allowed {
		m.setInsufficientScopeChallenge(w, m.httpRequest, route, requiredScopes)
		onLegacyErrorResponse(w, http.StatusForbidden, "access denied")
	}
	return allowed
}

var emptyJSONRPCMessage = []byte(`{}`)

func (m *mcpRequestContext) handlePing(_ context.Context, w http.ResponseWriter, req *jsonrpc.Request) (err error) {
	encodedResp, _ := jsonrpc.EncodeMessage(&jsonrpc.Response{ID: req.ID, Result: emptyJSONRPCMessage})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err = w.Write(encodedResp); err != nil {
		m.l.Error("failed to write response", slog.String("error", err.Error()))
	}
	return
}

// resolvePromptBackend resolves the backend and upstream prompt name for a client-supplied
// prompt name on the given route. If a Never-mode backend on this route declared this exact
// name via promptSelector.include (recorded statically in route.neverModePromptIndex at config
// load — see MCPPromptFilter and LoadConfig), that backend is used and the name is left bare.
// Otherwise it falls back to parsing the "<backendName>__<prompt>" prefix.
//
// Shared by handlePromptGetRequest and handleCompletionComplete's "ref/prompt" case so both
// resolve names identically.
func (m *mcpRequestContext) resolvePromptBackend(routeName filterapi.MCPRouteName, name string) (backendName, promptName string, err error) {
	if route := m.routes[routeName]; route != nil {
		if indexedBackend, inIndex := route.neverModePromptIndex[name]; inIndex {
			return indexedBackend, name, nil
		}
	}
	return upstreamResourceName(name)
}

// promptAllowed reports whether the backend's promptSelector on the given route allows the
// upstream prompt name. Prompts filtered out of prompts/list must not be reachable by name
// either, mirroring the toolSelector check in handleToolCallRequest.
func (m *mcpRequestContext) promptAllowed(routeName filterapi.MCPRouteName, backendName, promptName string) bool {
	route := m.routes[routeName]
	if route == nil {
		return false
	}
	selector := route.promptSelectors[backendName]
	return selector == nil || selector.allows(promptName)
}

// handlePromptGetRequest handles the "prompts/get" JSON-RPC method.
func (m *mcpRequestContext) handlePromptGetRequest(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.GetPromptParams) (handlerResult, error) {
	backendName, promptName, err := m.resolvePromptBackend(s.route, p.Name)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid prompt name %s: %v", p.Name, err))
		return handlerResult{}, err
	}
	result := handlerResult{backendName: backendName}
	backend, err := m.getBackendForRoute(s.route, backendName)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusNotFound, fmt.Sprintf("unknown backend %s", backendName))
		return result, fmt.Errorf("%w: unknown backend %s in prompt name %s", errBackendNotFound, backendName, p.Name)
	}
	if !m.promptAllowed(s.route, backendName, promptName) {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid prompt name: %s", p.Name))
		return result, fmt.Errorf("%w: %s", errInvalidPromptName, p.Name)
	}
	if !m.authorizeBackendMethod(w, s, req.Method, backendName, p) {
		return result, errAuthorizationDenied
	}
	cse := s.getCompositeSessionEntry(backendName)
	if cse == nil {
		// No session for this backend usually means backendSelector excluded it for this
		// session; treat it as an authorization decision rather than a malformed request.
		onLegacyErrorResponse(w, http.StatusForbidden, fmt.Sprintf("no MCP session found for backend %s", backendName))
		return result, fmt.Errorf("%w: no MCP session found for backend %s", errSessionNotFound, backendName)
	}
	// Send the request to the MCP backend listener.
	p.Name = promptName
	if cse.modern {
		return result, m.translatedCall(ctx, w, s, backend, req, p, nil)
	}
	param, _ := json.Marshal(p)
	if m.l.Enabled(ctx, slog.LevelDebug) {
		logger := m.l.With(slog.String("method", req.Method), slog.String("backend", backend.Name), slog.Any("session", cse),
			slog.String("prompt", p.Name))
		logger.Debug("Routing to backend")
	}
	req.Params = param
	return result, m.invokeAndProxyResponse(ctx, s, w, backend, cse, req, p, nil)
}

func (m *mcpRequestContext) handleCompletionComplete(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, param *mcp.CompleteParams, span tracingapi.MCPSpan) (handlerResult, error) {
	// Either one of Name or URI is non-empty, depending on the Ref.Type.
	// https://modelcontextprotocol.io/specification/2025-06-18/server/utilities/completion#reference-types
	var (
		err         error
		backendName string
		// promptName is the client-facing prompt name, kept for error messages.
		promptName string
	)
	if param.Ref == nil {
		onLegacyErrorResponse(w, http.StatusBadRequest, "invalid params: missing ref")
		return handlerResult{}, errors.New("invalid params: missing completion ref")
	}
	// Authorization sees the params as sent by the client, before the backend prefix is
	// stripped below, consistent with tools/call, resources/read and prompts/get.
	authzParams := *param
	authzRef := *param.Ref
	authzParams.Ref = &authzRef
	switch param.Ref.Type {
	case "ref/prompt":
		promptName = param.Ref.Name
		backendName, param.Ref.Name, err = m.resolvePromptBackend(s.route, param.Ref.Name)
	case "ref/resource":
		backendName, param.Ref.URI, err = upstreamResourceURI(param.Ref.URI)
	}
	if err != nil {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid resource name %s: %v", cmp.Or(param.Ref.Name, param.Ref.URI), err))
		return handlerResult{}, err
	}
	result := handlerResult{backendName: backendName}

	backend, err := m.getBackendForRoute(s.route, backendName)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusNotFound, fmt.Sprintf("unknown backend %s", backendName))
		return result, fmt.Errorf("%w: unknown backend %s in resource name %s", errBackendNotFound, backendName, cmp.Or(param.Ref.Name, param.Ref.URI))
	}
	if param.Ref.Type == "ref/prompt" && !m.promptAllowed(s.route, backendName, param.Ref.Name) {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid prompt name: %s", promptName))
		return result, fmt.Errorf("%w: %s", errInvalidPromptName, promptName)
	}
	if !m.authorizeBackendMethod(w, s, req.Method, backendName, &authzParams) {
		return result, errAuthorizationDenied
	}

	cse := s.getCompositeSessionEntry(backend.Name)
	if cse == nil {
		// No session for this backend usually means backendSelector excluded it for this
		// session; treat it as an authorization decision rather than a malformed request.
		onLegacyErrorResponse(w, http.StatusForbidden, fmt.Sprintf("no MCP session found for backend %s", backendName))
		return result, fmt.Errorf("%w: no MCP session found for backend %s", errSessionNotFound, backendName)
	}

	// Send the request to the MCP backend listener.
	if span != nil {
		span.RecordRouteToBackend(backend.Name, string(cse.sessionID), false)
	}
	if cse.modern {
		return result, m.translatedCall(ctx, w, s, backend, req, param, span)
	}
	req.Params, _ = json.Marshal(param)
	return result, m.invokeAndProxyResponse(ctx, s, w, backend, cse, req, param, nil)
}

// handleClientToServerNotificationsProgress handles client-to-server progress notifications that require routing to a specific backend.
//
// The progressToken contains the backend name and path prefix, so we can use that to route the notification to the correct backend.
func (m *mcpRequestContext) handleClientToServerNotificationsProgress(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.ProgressNotificationParams, span tracingapi.MCPSpan) (handlerResult, error) {
	pt, ok := p.ProgressToken.(string)
	if !ok {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid progressToken type %T", p.ProgressToken))
		return handlerResult{}, fmt.Errorf("invalid progressToken type %T", p.ProgressToken)
	}

	parts := strings.Split(pt, nameSeparator)
	if len(parts) != 3 {
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid progressToken %s", pt))
		return handlerResult{}, fmt.Errorf("invalid progressToken %s", pt)
	}

	// Extract backend name early so errors can be attributed to the correct backend.
	backendName := parts[2]
	result := handlerResult{backendName: backendName}

	// The following does inverse of maybeUpdateProgressTokenMetadata.
	originalPt := parts[0]
	originalPtType := parts[1]
	switch originalPtType {
	case "s":
		decoded, err := base64.StdEncoding.DecodeString(originalPt)
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid progressToken %s: %v", pt, err))
			return result, fmt.Errorf("invalid progressToken %s: %w", pt, err)
		}
		p.ProgressToken = string(decoded)
	case "i":
		v, err := strconv.ParseInt(originalPt, 10, 64)
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid progressToken %s: %v", pt, err))
			return result, fmt.Errorf("invalid progressToken %s: %w", pt, err)
		}
		p.ProgressToken = v
	case "f":
		// Bytes encoded as hex string.
		b, err := hex.DecodeString(originalPt)
		if err != nil {
			onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid progressToken %s: %v", pt, err))
			return result, fmt.Errorf("invalid progressToken %s: %w", pt, err)
		}
		if len(b) != 8 {
			onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid progressToken %s: invalid length", pt))
			return result, fmt.Errorf("invalid progressToken %s: invalid length", pt)
		}
		v := math.Float64frombits(binary.LittleEndian.Uint64(b))
		p.ProgressToken = v
	default:
		onLegacyErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("invalid progressToken %s: unknown type %s", pt, originalPtType))
		return result, fmt.Errorf("invalid progressToken %s: unknown type %s", pt, originalPtType)
	}
	backend, err := m.getBackendForRoute(s.route, backendName)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusNotFound, fmt.Sprintf("unknown backend %s", backendName))
		return result, fmt.Errorf("%w: unknown backend %s in progressToken %s", errBackendNotFound, backendName, pt)
	}
	cse := s.getCompositeSessionEntry(backend.Name)
	if cse == nil {
		// No session for this backend usually means backendSelector excluded it for this
		// session; treat it as an authorization decision rather than a malformed request.
		onLegacyErrorResponse(w, http.StatusForbidden, fmt.Sprintf("no MCP session found for backend %s", backendName))
		return result, fmt.Errorf("%w: no MCP session found for backend %s", errSessionNotFound, backendName)
	}

	// Send the request to the MCP backend listener.
	param, _ := json.Marshal(p)
	req.Params = param
	if m.l.Enabled(ctx, slog.LevelDebug) {
		logger := m.l.With(slog.String("method", req.Method), slog.Any("session", cse),
			slog.String("original_progress_token", originalPt), slog.String("progress_token_type", originalPtType))
		logger.Debug("Routing to backend")
	}
	if span != nil {
		span.RecordRouteToBackend(backendName, string(cse.sessionID), false)
	}
	return result, m.invokeAndProxyResponse(ctx, s, w, backend, cse, req, p, nil)
}

func copyProxyHeaders(resp *http.Response, w http.ResponseWriter) {
	isJSONResponse := isJSONContentType(resp.Header.Get("Content-Type"))
	for k, v := range resp.Header {
		// Skip content-length header for non JSON response since we might modify the response.
		if !isJSONResponse && strings.EqualFold(k, "content-length") {
			continue
		}

		for _, vv := range v {
			w.Header().Add(k, vv)
		}
	}
	if !isJSONResponse {
		w.Header().Set("Transfer-Encoding", "chunked")
	}
}

// invokeAndProxyResponse invokes the given JSON-RPC request to the given backend and proxies the response back to the client
// via w ResponseWriter.
func (m *mcpRequestContext) invokeAndProxyResponse(ctx context.Context, s *session, w http.ResponseWriter, backend filterapi.MCPBackend, sess *compositeSessionEntry, req *jsonrpc.Request, params mcp.Params, span tracingapi.MCPSpan) error {
	resp, err := m.invokeJSONRPCRequest(ctx, s.route, backend, sess, req, params)
	if err != nil {
		onLegacyErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("call to %s failed: %v", backend.Name, err))
		return err
	}
	defer func() {
		ensureHTTPConnectionReused(resp)
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			onLegacyErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("call to %s failed and failed to read body: %v", backend.Name, err))
			return err
		}
		onLegacyErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("call to %s failed with status code %d, body=%s", backend.Name, resp.StatusCode, string(body)))
		return errors.New("tool call failed with non-200 status code")
	}
	copyProxyHeaders(resp, w)
	w.Header().Set(sessionIDHeader, string(s.clientGatewaySessionID()))
	return m.proxyResponseBody(ctx, s, w, resp, req, backend, span)
}

// sendToAllBackendsAndAggregateResponses is a generic function that can be used for handling all "list" variant
// JSON-RPC methods that require sending the request to all backends and aggregating the responses.
//
// The mergeFn is used to merge the responses from all backends into a single response that will be sent back to the client.
func sendToAllBackendsAndAggregateResponses[responseType any, paramsType mcp.Params](ctx context.Context, m *mcpRequestContext, w http.ResponseWriter, s *session, request *jsonrpc.Request, p paramsType, mergeFn broadCastResponseMergeFn[responseType], span tracingapi.MCPSpan, filter func(*compositeSessionEntry) bool) error {
	// Mark that per-backend metrics will be recorded to avoid duplicate recording in defer.
	// This must be set early to handle any early returns that might occur.
	m.perBackendMetricsRecorded = true

	// Only backends the route's authorization policy allows for this method are contacted.
	// Authorization sees the params as sent by the client. tools/list is excluded: it is
	// authorized per tool in mergeToolsList, and a backend-level check (with no tool name)
	// would never match tool-targeted rules and hide every allowed tool.
	authorized := func(filterapi.MCPBackendName) bool { return true }
	if request.Method != "tools/list" {
		authorized = m.authorizedBackendFilter(m.routes[s.route], request.Method, p)
	}
	encoded, _ := json.Marshal(p)
	request.Params = encoded
	backendMsgs := s.sendToBackendsFiltered(ctx, http.MethodPost, request, p, span, func(backendName filterapi.MCPBackendName, cse *compositeSessionEntry) bool {
		return authorized(backendName) && (filter == nil || filter(cse))
	})
	return sendToAllBackendsAndAggregateResponsesImpl(ctx, backendMsgs, m, w, s, request, p, mergeFn, span)
}

// sendToAllBackendsAndAggregateResponsesImpl is the implementation of sendToAllBackendsAndAggregateResponses for better testability.
func sendToAllBackendsAndAggregateResponsesImpl[responseType any, paramsType mcp.Params](ctx context.Context, events <-chan *backendEvent, m *mcpRequestContext, w http.ResponseWriter, s *session, request *jsonrpc.Request, params paramsType, mergeFn broadCastResponseMergeFn[responseType], span tracingapi.MCPSpan) error {
	logger := m.l.With(slog.String("method", request.Method), slog.String("client_gateway_session_id", string(s.clientGatewaySessionID())))

	// Bracket the backend fan-out with events so the span carries a begin/end
	// timeline for the aggregation, and record the aggregated size below.
	if span != nil {
		span.AddEvent(request.Method + " aggregation begin")
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set(sessionIDHeader, string(s.clientGatewaySessionID()))
	w.WriteHeader(http.StatusOK)

	var hasBackendError bool
	var responses []broadCastResponse[responseType]
	for event := range events {
		// Update backend last event id and regenerate event ID.
		s.setLastEventID(event.backend, event.id)
		event.id = s.lastEventID()
		if l := len(event.messages); l != 0 {
			// Since the "response" is always the last message in the SSE stream per backend,
			// we can just check the last message to see if it's a response to the original request.
			if respMsg, ok := event.messages[l-1].(*jsonrpc.Response); ok && respMsg.ID == request.ID {
				backendMetrics := m.metrics.WithBackend(event.backend)
				switch {
				case respMsg.Error != nil:
					hasBackendError = true
					logger.Error("error response from backend", slog.String("backend", event.backend), slog.Any("error", respMsg.Error))
					// Record per-backend error metrics.
					backendMetrics.RecordMethodErrorCount(ctx, request.Method, params, metrics.MCPStatusError)
					backendMetrics.RecordRequestErrorDuration(ctx, event.startAt, metrics.MCPErrorInternal, params)
				case respMsg.Result != nil: // Empty result is valid, for example set/loggingLevel returns empty result from some backends.
					var result responseType
					if err := json.Unmarshal(respMsg.Result, &result); err != nil {
						// Partial failure, log and ignore this backend's response so that it won't affect the overall response.
						logger.Error("failed to unmarshal response from backend. Ignoring this backend's response",
							slog.String("backend", event.backend), slog.String("error", err.Error()), slog.String("result", string(respMsg.Result)))
						// Record per-backend error metrics for unmarshal failure.
						backendMetrics.RecordMethodErrorCount(ctx, request.Method, params, metrics.MCPStatusError)
						backendMetrics.RecordRequestErrorDuration(ctx, event.startAt, metrics.MCPErrorInternal, params)
					} else {
						responses = append(responses, broadCastResponse[responseType]{backendName: event.backend, res: result})
						// Record per-backend success metrics.
						backendMetrics.RecordMethodCount(ctx, request.Method, params)
						backendMetrics.RecordRequestDuration(ctx, event.startAt, params)
					}
				}
				// Regardless of whether it's error or success response, we need to remove it from the event messages so that
				// we can send back to the client only one merged response below.
				event.messages = event.messages[:l-1]
			}
			// We need to write any remaining events to the client.
			for _, msg := range event.messages {
				if reqMsg, ok := msg.(*jsonrpc.Request); ok {
					if err := m.maybeServerToClientRequestModify(ctx, reqMsg, event.backend); err != nil {
						logger.Error("failed to modify server->client request", slog.String("error", err.Error()))
						onLegacyErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("failed to modify server->client request: %v", err))
						return fmt.Errorf("failed to modify server->client request: %w", err)
					}
				}
			}
			if len(event.messages) > 0 {
				event.writeAndMaybeFlush(w)
			}
		}
	}

	mergedResp := mergeFn(s, responses)
	if span != nil {
		span.RecordListResult(mergedResp)
		span.AddEvent(request.Method + " aggregation end")
	}
	encodedResp, err := json.Marshal(mergedResp)
	if err != nil {
		return fmt.Errorf("failed to marshal response: %w", err)
	}
	event := sseEvent{
		event: "message",
		// TODO: *Maybe* this should be a last event ID that includes all backends' last event IDs.
		// 	However, directly using s.lastEventID() is not correct at the moment since the last event ID
		// 	should have been already used in the previous events sent to the client. So we need to update
		//	the last-event-id construction logic to be able to, for example, send the last even id with additional uuid suffix.
		// 	On the other hand, this is the "end" of the SSE stream for this request, so the client probably won't
		// 	really care about the last event ID here.
		id:       uuid.NewString(),
		messages: []jsonrpc.Message{&jsonrpc.Response{ID: request.ID, Result: encodedResp}},
	}
	event.writeAndMaybeFlush(w)

	// Return error to record error metrics.
	if hasBackendError {
		return errBackendResponseError
	}
	return nil
}

// handleToolsListRequest handles the "tools/list" JSON-RPC method.
//
// This aggregates and returns the list of tools from all backends.
func (m *mcpRequestContext) handleToolsListRequest(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.ListToolsParams, span tracingapi.MCPSpan) error {
	if s.legacyToModern {
		return translatedList(ctx, m, w, s, req, p, span, m.mergeToolsList, "tools",
			func(r *mcp.ListToolsResult) *[]*mcp.Tool { return &r.Tools })
	}
	// TODO: use cursor for pagination, but in spec it's "SHOULD" not "MUST".
	return sendToAllBackendsAndAggregateResponses(ctx, m, w, s, req, p, m.mergeToolsList, span,
		func(cse *compositeSessionEntry) bool { return cse.capabilities != nil && cse.capabilities.Tools != nil })
}

// handleResourceListRequest handles the "resources/list" JSON-RPC method.
// This aggregates and returns the list of resources from all backends.
func (m *mcpRequestContext) handleResourceListRequest(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.ListResourcesParams, span tracingapi.MCPSpan) error {
	if s.legacyToModern {
		return translatedList(ctx, m, w, s, req, p, span, m.mergeResourceList, "resources",
			func(r *mcp.ListResourcesResult) *[]*mcp.Resource { return &r.Resources })
	}
	// TODO: use cursor for pagination, but in spec it's "SHOULD" not "MUST".
	return sendToAllBackendsAndAggregateResponses(ctx, m, w, s, req, p, m.mergeResourceList, span,
		func(cse *compositeSessionEntry) bool {
			return cse.capabilities != nil && cse.capabilities.Resources != nil
		})
}

// handleResourcesTemplatesListRequest handles the "resources/templates/list" JSON-RPC method.
func (m *mcpRequestContext) handleResourcesTemplatesListRequest(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.ListResourceTemplatesParams, span tracingapi.MCPSpan) error {
	if s.legacyToModern {
		return translatedList(ctx, m, w, s, req, p, span, m.mergeResourcesTemplateList, "resourceTemplates",
			func(r *mcp.ListResourceTemplatesResult) *[]*mcp.ResourceTemplate { return &r.ResourceTemplates })
	}
	// TODO: use cursor for pagination, but in spec it's "SHOULD" not "MUST".
	return sendToAllBackendsAndAggregateResponses(ctx, m, w, s, req, p, m.mergeResourcesTemplateList, span,
		func(cse *compositeSessionEntry) bool {
			return cse.capabilities != nil && cse.capabilities.Resources != nil
		})
}

// handlePromptListRequest handles the "prompts/list" JSON-RPC method.
// This aggregates and returns the list of prompts from all backends.
func (m *mcpRequestContext) handlePromptListRequest(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, p *mcp.ListPromptsParams, span tracingapi.MCPSpan) error {
	if s.legacyToModern {
		return translatedList(ctx, m, w, s, req, p, span, m.mergePromptsList, "prompts",
			func(r *mcp.ListPromptsResult) *[]*mcp.Prompt { return &r.Prompts })
	}
	// TODO: use cursor for pagination, but in spec it's "SHOULD" not "MUST".
	return sendToAllBackendsAndAggregateResponses(ctx, m, w, s, req, p, m.mergePromptsList, span,
		func(cse *compositeSessionEntry) bool {
			return cse.capabilities != nil && cse.capabilities.Prompts != nil
		})
}

// handleSetLoggingLevel handles the "logging/setLevel" JSON-RPC method.
func (m *mcpRequestContext) handleSetLoggingLevel(ctx context.Context, s *session, w http.ResponseWriter, originalRequest *jsonrpc.Request, p *mcp.SetLoggingLevelParams, span tracingapi.MCPSpan) error {
	return sendToAllBackendsAndAggregateResponses(ctx, m, w, s, originalRequest, p, func(*session, []broadCastResponse[any]) any {
		return struct{}{}
	}, span, func(cse *compositeSessionEntry) bool {
		return cse.capabilities != nil && cse.capabilities.Logging != nil
	})
}

// extractRoute returns the MCPRoute the request was routed through.
//
// The route is read from internalapi.MCPRouteHeader, which the Gateway's frontend HTTPRoute
// unconditionally sets (overwriting any client-supplied value) for every MCPRoute, so it reliably
// identifies the route, and therefore the Envoy-side security policy, the request went through.
func extractRoute(r *http.Request) filterapi.MCPRouteName {
	return r.Header.Get(internalapi.MCPRouteHeader)
}

// extractSubject returns the authenticated subject (the JWT "sub" claim).
//
// The subject is read from the trusted internalapi.MCPSubjectHeader, which Envoy's JWT filter
// populates from the verified token via a claimToHeaders mapping (see the MCPRoute SecurityPolicy).
// We deliberately do NOT parse the client-controlled Authorization bearer token here: that token is
// user-controlled and parsing it unverified would trust attacker-supplied claims. Any client-supplied
// copy of this header is overwritten by Envoy from the verified token, so its value can only
// originate from a verified JWT.
//
// When OAuth is not configured on the route the header is absent and this returns "", which is fine:
// the subject is only used as an anti-hijacking discriminator in the session ID, not for authorization.
func extractSubject(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get(internalapi.MCPSubjectHeader))
}

// sessionErrorStatus maps an error from sessionFromID to the HTTP status code that should be
// returned to the client. A subject mismatch is an authorization failure (the caller is
// authenticated but is not the subject the session was created for), so it is reported as 401
// rather than the generic 400 used for malformed/undecryptable session IDs.
func sessionErrorStatus(err error) int {
	if errors.Is(err, errSessionProtocolChanged) {
		return http.StatusNotFound
	}
	if errors.Is(err, errSessionSubjectMismatch) {
		return http.StatusUnauthorized
	}
	return http.StatusBadRequest
}

// parseParamsAndMaybeStartSpan parses the params from the JSON-RPC request and starts a tracing span if params is non-nil.
func parseParamsAndMaybeStartSpan[paramType mcp.Params](ctx context.Context, m *mcpRequestContext, req *jsonrpc.Request, p paramType, headers http.Header) (tracingapi.MCPSpan, error) {
	if req.Params == nil {
		return nil, nil
	}
	err := json.Unmarshal(req.Params, &p)
	if err != nil {
		m.l.Error("Failed to unmarshal params", slog.String("method", req.Method), slog.String("error", err.Error()))
		return nil, err
	}

	span := m.tracer.StartSpanAndInjectMeta(ctx, req, p, headers)
	if m.translatedHeaders != nil {
		// Translation overlays the traced metadata and resolved target on the
		// original JSON, preserving extension fields and large integers.
		return span, nil
	}
	// StartSpanAndInjectMeta mutates p's _meta in place. Write it back onto the
	// request so outbound forwarding (especially the modern path, which used to
	// re-parse the original req.Params bytes) carries the gateway's traceparent
	// instead of the client's original parent or an empty _meta.
	if encoded, encErr := json.Marshal(p); encErr == nil {
		req.Params = encoded
	}
	return span, nil
}

// handleNotificationsRootsListChanged handles the "notifications/roots/list_changed" JSON-RPC method.
func (m *mcpRequestContext) handleNotificationsRootsListChanged(ctx context.Context, s *session, w http.ResponseWriter, req *jsonrpc.Request, params mcp.Params, span tracingapi.MCPSpan) error {
	// Since notifications request doesn't expect a response, we can just send the request to all backends and return 202 Accepted per the spec.
	// Only backends the route's authorization policy allows for this method are notified.
	authorized := m.authorizedBackendFilter(m.routes[s.route], req.Method, params)
	eventChan := s.sendToBackendsFiltered(ctx, http.MethodPost, req, params, span, func(backendName filterapi.MCPBackendName, _ *compositeSessionEntry) bool {
		return authorized(backendName)
	})
	w.Header().Set(sessionIDHeader, string(s.clientGatewaySessionID()))
	w.WriteHeader(http.StatusAccepted)
	// Just wait for all requests to complete and return 202 Accepted. There should be events sent from the backends per the spec.
	<-eventChan
	return nil
}
