// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

const (
	// https://github.com/modelcontextprotocol/go-sdk/blob/392f719bd1956e7601cf85f7a9b24c7010cffb4c/mcp/streamable.go#L31-L32

	sessionIDHeader         = "mcp-session-id"
	protocolVersionHeader   = "mcp-protocol-version"
	protocolVersion20250618 = "2025-06-18"

	lastEventIDHeader = "Last-Event-Id"
)

// backendEvent wraps an sseEvent with request timing context for metrics.
type backendEvent struct {
	*sseEvent
	startAt time.Time
}

// session implements [Session].
type session struct {
	id                 secureClientToGatewaySessionID
	route              string
	reqCtx             *mcpRequestContext
	mu                 sync.RWMutex
	perBackendSessions map[filterapi.MCPBackendName]*compositeSessionEntry
	// extraHeaders contains header values extracted from the current HTTP request to be forwarded to ALL backends.
	// These are derived from the route's configured forward headers (e.g., OAuth claimToHeaders) and the current request's headers.
	// Note: extraHeaders is NOT encoded in the session ID. It is re-extracted from each incoming request.
	extraHeaders map[string]string
	// perBackendExtraHeaders contains per-backend header values extracted from the current HTTP request.
	// Key is the backend name; value is a map of destination header name -> value.
	// These are derived from each MCPRouteBackendRef's forwardHeaders config.
	// Note: perBackendExtraHeaders is NOT encoded in the session ID. It is re-extracted from each incoming request.
	perBackendExtraHeaders map[filterapi.MCPBackendName]map[string]string
}

// Close implements [io.Closer.Close].
func (s *session) Close() error {
	for backendName, sess := range s.perBackendSessions {
		sessionID := sess.sessionID
		if sessionID == "" {
			// Stateless backend, nothing to do.
			continue
		}
		req, err := http.NewRequest(http.MethodDelete, s.reqCtx.backendListenerAddr, nil)
		if err != nil {
			s.reqCtx.l.Error("failed to create DELETE request to MCP server to close session",
				slog.String("backend", backendName),
				slog.String("session_id", string(sessionID)),
				slog.String("error", err.Error()),
			)
			continue
		}
		addMCPHeaders(req, nil, nil, s.route, backendName)
		s.reqCtx.applyOriginalPathHeaders(req)
		req.Header.Set(sessionIDHeader, sessionID.String())
		resp, err := s.reqCtx.client.Do(req)
		if err != nil {
			s.reqCtx.l.Error("failed to send DELETE request to MCP server to close session",
				slog.String("backend", backendName),
				slog.String("session_id", string(sessionID)),
				slog.String("error", err.Error()),
			)
			continue
		}
		ensureHTTPConnectionReused(resp)
		if status := resp.StatusCode; (status < 200 || status >= 300) &&
			// E.g., learn-microsoft returns 405 Method Not Allowed for DELETE requests even though the session ID exists.
			status != http.StatusMethodNotAllowed &&
			// Some stateless backends may return 404 Not Found if they don't track sessions.
			status != http.StatusNotFound {
			s.reqCtx.l.Error("failed to close MCP session",
				slog.String("backend", backendName),
				slog.String("session_id", string(sessionID)),
				slog.Int("status_code", resp.StatusCode),
			)
		}
	}
	return nil
}

// clientGatewaySessionID returns the ID of this session in MCP in the client<>Gateway direction.
func (s *session) clientGatewaySessionID() secureClientToGatewaySessionID {
	return s.id
}

func (s *session) getCompositeSessionEntry(backend filterapi.MCPBackendName) *compositeSessionEntry {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.perBackendSessions[backend]
	if !ok {
		s.reqCtx.l.Warn("attempt to get session for unknown backend in session",
			slog.String("backend", backend))
		return nil
	}
	return entry
}

func (s *session) setLastEventID(backend filterapi.MCPBackendName, lastEventID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.perBackendSessions[backend]
	if !ok {
		s.reqCtx.l.Warn("attempt to set last event ID for unknown backend in session",
			slog.String("backend", backend))
		return
	}
	entry.lastEventID = lastEventID
}

func (s *session) lastEventID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var b strings.Builder
	for _, entry := range s.perBackendSessions {
		_, _ = b.WriteString(entry.backendName)
		_, _ = b.WriteString(":")
		_, _ = b.WriteString(base64.StdEncoding.EncodeToString([]byte(entry.lastEventID)))
		_, _ = b.WriteString(",")
	}
	lastEventID := b.String()[:b.Len()-1] // string the trailing ','.
	if s.reqCtx == nil {
		return lastEventID
	}
	if sessionCrypto := s.reqCtx.currentSessionCrypto(); sessionCrypto != nil {
		encrypted, err := sessionCrypto.Encrypt(lastEventID)
		if err != nil {
			s.reqCtx.l.Error("failed to encrypt last event ID", slog.String("error", err.Error()))
			return ""
		}
		return encrypted
	}

	return lastEventID
}

var (
	envoyAIGatewayServerToClientPingRequestIDPrefix         = "aigw-server-to-client-ping"
	envoyAIGatewayServerToClientToolsChangedRequestIDPrefix = "aigw-server-to-client-tools-changed"
	pingParam, _                                            = json.Marshal(&mcpsdk.PingParams{})
	toolsChangedParam, _                                    = json.Marshal(&mcpsdk.ToolListChangedParams{})
)

func newHeartBeatPingMessage() *jsonrpc.Request {
	// Assign a unique ID to each ping request so that the client can respond to each ping.
	id, _ := jsonrpc.MakeID(envoyAIGatewayServerToClientPingRequestIDPrefix + uuid.NewString())
	return &jsonrpc.Request{
		ID:     id,
		Method: "ping",
		Params: pingParam,
	}
}

func newToolListChangedMessage() *jsonrpc.Request {
	id, _ := jsonrpc.MakeID(envoyAIGatewayServerToClientToolsChangedRequestIDPrefix + uuid.NewString())
	return &jsonrpc.Request{
		ID:     id,
		Method: "notifications/tools/list_changed",
		Params: toolsChangedParam,
	}
}

// streamNotifications streams notifications from all backends in this session to the given writer.
func (s *session) streamNotifications(ctx context.Context, w http.ResponseWriter, toolChangeSignaler changeSignaler) error {
	backendMsgs := s.sendToAllBackends(ctx, http.MethodGet, nil, nil, nil)

	// Create a ticker for periodic heartbeat events to avoid HTTP timeouts.
	// This also helps unblock Goose at startup - it looks like Goose is waiting for the first SSE event before proceeding.
	//
	// TODO: no idea exactly why this is necessary. Goose shouldn't block on the first event.

	var (
		heartbeats      <-chan time.Time
		heartbeatTicker *time.Ticker
	)
	if heartbeatInterval > 0 {
		heartbeatTicker = time.NewTicker(heartbeatInterval)
		defer heartbeatTicker.Stop()
		heartbeats = heartbeatTicker.C
	} else {
		heartbeats = make(chan time.Time) // never ticks
	}

	// Eagerly send an initial heartbeat event to unblock Goose
	heartBeatEvent := &sseEvent{event: "message", messages: []jsonrpc.Message{newHeartBeatPingMessage()}}
	heartBeatEvent.writeAndMaybeFlush(w)

	for {
		select {
		// events received from the upstream MCP backends
		case event, ok := <-backendMsgs:
			if !ok {
				// All backend notification streams have ended (e.g. backends returned 405
				// or closed their SSE connections). Nil out the channel to disable this
				// select case, but keep the SSE connection alive for heartbeats and
				// gateway-level tool change notifications.
				backendMsgs = nil
				continue
			}

			prev := event.id
			s.setLastEventID(event.backend, event.id)
			event.id = s.lastEventID()
			if s.reqCtx.l.Enabled(ctx, slog.LevelDebug) {
				s.reqCtx.l.Debug("Changed event ID", slog.String("backend", event.backend),
					slog.String("prev_event_id", prev),
					slog.String("event_id", event.id))
			}
			for _, _msg := range event.messages {
				// Maybe the server->client request made during the notification handling needs to be modified.
				if msg, ok := _msg.(*jsonrpc.Request); ok {
					if err := s.reqCtx.maybeServerToClientRequestModify(ctx, msg, event.backend); err != nil {
						s.reqCtx.l.Error("failed to modify server->client request", slog.String("error", err.Error()))
						continue
					}
				}
				s.reqCtx.recordResponse(ctx, _msg)
			}
			event.writeAndMaybeFlush(w)
			// Reset the heartbeat ticker so that the next heartbeat will be sent after the full interval.
			// This avoids sending heartbeats too frequently when there are events.
			if heartbeatTicker != nil {
				heartbeatTicker.Reset(heartbeatInterval)
			}
		// toolChangeSignaler will trigger when the tools configured in the MCP routes change.
		// This is not related to upstream MCP server changes, but to the tools configured in the gateway.
		case <-toolChangeSignaler.Watch():
			toolChangeEvent := &sseEvent{event: "message", messages: []jsonrpc.Message{newToolListChangedMessage()}}
			toolChangeEvent.writeAndMaybeFlush(w)
			// Reset the heartbeat ticker so that the next heartbeat will be sent after the full interval.
			// This avoids sending heartbeats too frequently when there are events.
			if heartbeatTicker != nil {
				heartbeatTicker.Reset(heartbeatInterval)
			}
		case <-heartbeats:
			heartBeatEvent := &sseEvent{event: "message", messages: []jsonrpc.Message{newHeartBeatPingMessage()}}
			heartBeatEvent.writeAndMaybeFlush(w)
		case <-ctx.Done():
			// Context cancelled, stop streaming.
			return ctx.Err()
		}
	}
}

// heartbeatInterval is computed at startup to avoid the locks in os.Getenv() to be called on the request path.
var heartbeatInterval = getHeartbeatInterval(1 * time.Minute)

// getHeartbeatInterval returns the heartbeat interval configured via the MCP_HEARTBEAT_INTERVAL environment variable.
// If the environment variable is not set or invalid, it returns the default value of 1 minute.
// This value is intentionally hidden under an environment variable as it is unclear if it is generally useful.
func getHeartbeatInterval(def time.Duration) time.Duration {
	hbi, err := time.ParseDuration(os.Getenv("MCP_PROXY_HEARTBEAT_INTERVAL"))
	if err != nil {
		return def
	}
	return hbi
}

// sendToAllBackends sends an HTTP request to all backends in this session and returns a channel that streams
// the response events from all backends.
func (s *session) sendToAllBackends(ctx context.Context, httpMethod string, request *jsonrpc.Request, params mcpsdk.Params, span tracingapi.MCPSpan) <-chan *backendEvent {
	return s.sendToBackendsFiltered(ctx, httpMethod, request, params, span, nil)
}

// sendToBackendsFiltered sends an HTTP request to backends in this session that pass the given filter,
// and returns a channel that streams the response events from those backends.
// If filter is nil, all backends are included.
func (s *session) sendToBackendsFiltered(ctx context.Context, httpMethod string, request *jsonrpc.Request, params mcpsdk.Params, span tracingapi.MCPSpan, filter func(filterapi.MCPBackendName, *compositeSessionEntry) bool) <-chan *backendEvent {
	var (
		logger      = s.reqCtx.l
		backendMsgs = make(chan *backendEvent, 200)
		wg          sync.WaitGroup
	)

	for backendName, cse := range s.perBackendSessions {
		if filter != nil && !filter(backendName, cse) {
			continue
		}
		wg.Add(1)
		sessionID := cse.sessionID
		go func() {
			defer wg.Done()
			backend, err := s.reqCtx.getBackendForRoute(s.route, backendName)
			if err != nil {
				logger.Error("failed to get backend for route",
					slog.String("backend", backendName),
					slog.String("session_id", string(sessionID)),
					slog.String("error", err.Error()),
				)
				return
			}
			err = s.sendRequestPerBackend(ctx, backendMsgs, s.route, backend, cse, httpMethod, request, params)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				logger.Error("failed to collect messages from MCP backend",
					slog.String("backend", backendName),
					slog.String("session_id", string(sessionID)),
					slog.String("error", err.Error()),
				)
			}
			if span != nil {
				span.RecordRouteToBackend(backendName, string(sessionID), false)
			}
		}()
	}
	go func() {
		wg.Wait()
		close(backendMsgs)
	}()

	return backendMsgs
}

// sendRequestPerBackend sends an HTTP request to the given backend and streams the response events to eventChan.
func (s *session) sendRequestPerBackend(ctx context.Context, eventChan chan<- *backendEvent, routeName filterapi.MCPRouteName, backend filterapi.MCPBackend, cse *compositeSessionEntry,
	httpMethod string, request *jsonrpc.Request, params mcpsdk.Params,
) error {
	var body io.Reader
	if request != nil {
		encodedReq, err := jsonrpc.EncodeMessage(request)
		if err != nil {
			return fmt.Errorf("failed to encode request: %w", err)
		}
		body = bytes.NewReader(encodedReq)
	}

	req, err := http.NewRequestWithContext(ctx, httpMethod, s.reqCtx.backendListenerAddr, body)
	if err != nil {
		return fmt.Errorf("failed to create GET request: %w", err)
	}
	sessionID := cse.sessionID.String()
	addMCPHeaders(req, request, params, routeName, backend.Name)
	s.reqCtx.applyLogHeaderMappings(req, request)
	s.reqCtx.applyOriginalPathHeaders(req)
	req.Header.Set(protocolVersionHeader, protocolVersion20250618)
	req.Header.Set(sessionIDHeader, cse.sessionID.String())
	if httpMethod != http.MethodGet {
		req.Header.Set("Content-type", "application/json")
	}
	req.Header.Set("Accept", "text/event-stream, application/json")
	req.Header.Set("Accept-Encoding", "gzip, br")

	// Forward route-level headers (e.g., OAuth claimToHeaders) and per-backend
	// headers (from MCPRouteBackendRef.forwardHeaders, with optional renaming).
	var perBackend map[string]string
	if s.perBackendExtraHeaders != nil {
		perBackend = s.perBackendExtraHeaders[backend.Name]
	}
	applyExtractedForwardHeaders(req, s.extraHeaders, perBackend)

	if lastEventID := cse.lastEventID; lastEventID != "" {
		req.Header.Set(lastEventIDHeader, lastEventID)
	}
	if s.reqCtx.l.Enabled(ctx, slog.LevelDebug) {
		args := []any{
			slog.String("backend", backend.Name),
			slog.String("session_id", sessionID),
			slog.String("http_method", httpMethod),
			slog.String("url", req.URL.String()),
		}
		if request != nil {
			args = append(args,
				slog.String("mcp_request_method", request.Method),
				slog.Any("mcp_request_id", request.ID),
				slog.Any("mcp_request_params", request.Params),
			)
		}

		if lastEventID := cse.lastEventID; lastEventID != "" {
			args = append(args, slog.String("last_event_id", lastEventID))
		}
		s.reqCtx.l.Debug("sending MCP request", args...)
	}
	// Only the legacy GET notification stream records stream metrics; other methods leave this nil.
	var streamRec *notificationStreamRecorder
	if httpMethod == http.MethodGet {
		streamRec = &notificationStreamRecorder{metrics: s.reqCtx.metrics.WithBackend(backend.Name)}
		streamRec.attempt(ctx)
	}
	startAt := time.Now()
	httpResp, err := s.reqCtx.client.Do(req)
	if err != nil {
		streamRec.failedToOpen(ctx, err)
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return fmt.Errorf("failed to send GET request: %w", err)
	}

	defer func() {
		_ = httpResp.Body.Close()
	}()

	// Decompress the response body based on Content-Encoding.
	// We explicitly set Accept-Encoding: gzip, br so Go's http.Transport will not
	// auto-decompress, and we handle it here for both gzip and Brotli.
	var bodyReader io.Reader = httpResp.Body
	switch httpResp.Header.Get("Content-Encoding") {
	case "gzip":
		gr, gzErr := gzip.NewReader(httpResp.Body)
		if gzErr != nil {
			// A known non-200 status (e.g. 204 with an empty gzip body) keeps its status outcome.
			if outcome, ok := notificationStreamStatusOutcome(httpResp.StatusCode); ok {
				streamRec.outcome(ctx, outcome)
			} else {
				streamRec.failedToOpen(ctx, gzErr)
			}
			return fmt.Errorf("failed to create gzip decompressor: %w", gzErr)
		}
		defer gr.Close()
		bodyReader = gr
	case "br":
		bodyReader = brotli.NewReader(httpResp.Body)
	}

	switch httpResp.StatusCode {
	case http.StatusNoContent, http.StatusMethodNotAllowed, http.StatusAccepted:
		// No notifications.
		streamRec.outcome(ctx, metrics.MCPNotificationStreamOutcomeUnsupported)
		return nil
	case http.StatusOK:
	default:
		outcome, _ := notificationStreamStatusOutcome(httpResp.StatusCode)
		streamRec.outcome(ctx, outcome)
		body, _ := io.ReadAll(bodyReader)
		return fmt.Errorf("MCP GET request failed with status code %d, body=%s", httpResp.StatusCode, string(body))
	}

	if isJSONContentType(httpResp.Header.Get("Content-Type")) {
		// Try to decode as a single JSON-RPC message first.
		var respBody []byte
		respBody, err = io.ReadAll(bodyReader)
		if err != nil {
			streamRec.failedToOpen(ctx, err)
			return fmt.Errorf("failed to read MCP response body: %w", err)
		}
		msg, ok := tryDecodeJSONRPCMessage(respBody)
		if ok {
			// A single JSON-RPC message answers the GET without opening a stream.
			streamRec.outcome(ctx, metrics.MCPNotificationStreamOutcomeUnsupported)
			eventChan <- &backendEvent{
				sseEvent: &sseEvent{
					backend:  backend.Name,
					event:    "message",
					id:       "", // No event ID in this case.
					messages: []jsonrpc.Message{msg},
				},
				startAt: startAt,
			}
			return nil
		}
		// Body claimed application/json but isn't valid JSON-RPC (e.g. some backends
		// send SSE data despite the content type). Fall through to the SSE parser
		// using the already-read body bytes.
		bodyReader = bytes.NewReader(respBody)
	}

	// io.Copy won't flush until the end, which doesn't happen for streaming responses.
	// So we need to read the body in chunks and flush after each chunk.
	parser := newSSEEventParser(bodyReader, backend.Name)
	streamRec.opened(ctx)
	for {
		var event *sseEvent
		event, err = parser.next()
		// TODO: handle reconnect. We need to re-arrange the event ID so that it will also contain the backend name and the original session ID.
		// 	Since event ID can be arbitrary string, we can shove each backend's last even ID into the event ID just like the session ID.
		//
		// If it happens on the upstream, we can simply just reconnect here using the last-even-id by parsing the
		// events we have seen so far. This is because the downstream is still connected.
		//
		// In any case, the reconnect support here must be in line with proxyResponseBody's reconnect logic when that happens.
		if event != nil {
			// A reader that has gone away leaves a full queue, so give up when the request is
			// cancelled instead of blocking and leaving the stream counted as active.
			select {
			case eventChan <- &backendEvent{sseEvent: event, startAt: startAt}:
			case <-ctx.Done():
				streamRec.ended(ctx, ctx.Err())
				return nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) ||
				// Unexpected EOF can happen when the server closes the connection, e.g. Envoy receives signal
				// or the upstream closes the connection. Either way, the error is not recoverable or not worth
				// the logging.
				errors.Is(err, io.ErrUnexpectedEOF) {
				streamRec.ended(ctx, err)
				break
			}
			streamRec.ended(ctx, err)
			_ = httpResp.Body.Close()
			return fmt.Errorf("failed to read MCP GET response body: %w", err)
		}
	}
	return nil
}

// notificationStreamRecorder records the lifecycle of a legacy GET notification stream to a single backend.
// All methods are no-ops on a nil receiver so that non-GET requests record nothing.
type notificationStreamRecorder struct {
	metrics  metrics.MCPMetrics
	openedAt time.Time
}

func (r *notificationStreamRecorder) attempt(ctx context.Context) {
	if r == nil {
		return
	}
	r.metrics.RecordNotificationStreamOpenAttempt(ctx)
}

func (r *notificationStreamRecorder) outcome(ctx context.Context, outcome metrics.MCPNotificationStreamOutcome) {
	if r == nil {
		return
	}
	r.metrics.RecordNotificationStreamOpenOutcome(ctx, outcome)
}

// failedToOpen records the outcome of an error that happened before the stream opened.
func (r *notificationStreamRecorder) failedToOpen(ctx context.Context, err error) {
	if errors.Is(err, context.Canceled) || ctx.Err() != nil {
		r.outcome(ctx, metrics.MCPNotificationStreamOutcomeCancelled)
		return
	}
	r.outcome(ctx, metrics.MCPNotificationStreamOutcomeTransportError)
}

func (r *notificationStreamRecorder) opened(ctx context.Context) {
	if r == nil {
		return
	}
	r.openedAt = time.Now()
	r.metrics.RecordNotificationStreamOpenOutcome(ctx, metrics.MCPNotificationStreamOutcomeOpened)
}

// ended records the end of an opened stream given the error that terminated the read loop.
func (r *notificationStreamRecorder) ended(ctx context.Context, err error) {
	if r == nil {
		return
	}
	reason := metrics.MCPNotificationStreamEndReasonError
	switch {
	case errors.Is(err, context.Canceled) || ctx.Err() != nil:
		reason = metrics.MCPNotificationStreamEndReasonCancelled
	case isCleanEOF(err):
		reason = metrics.MCPNotificationStreamEndReasonEOF
	}
	r.metrics.RecordNotificationStreamEnd(ctx, r.openedAt, reason)
}

// isCleanEOF reports whether err is io.EOF, possibly wrapped, without any other error joined to it.
// The SSE parser joins io.EOF with the parse error of a malformed trailing event, which is not a normal close.
func isCleanEOF(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			if !isCleanEOF(e) {
				return false
			}
		}
		return true
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return isCleanEOF(wrapped)
	}
	return err == io.EOF //nolint:errorlint // wrappers are unwrapped above.
}

// notificationStreamStatusOutcome maps the HTTP status code of a notification stream request to its outcome.
// It returns false for 200 OK, whose outcome depends on the response body.
func notificationStreamStatusOutcome(statusCode int) (metrics.MCPNotificationStreamOutcome, bool) {
	switch {
	case statusCode == http.StatusOK:
		return "", false
	case statusCode == http.StatusNoContent, statusCode == http.StatusMethodNotAllowed, statusCode == http.StatusAccepted:
		return metrics.MCPNotificationStreamOutcomeUnsupported, true
	case statusCode >= 400 && statusCode < 500:
		return metrics.MCPNotificationStreamOutcomeHTTP4xx, true
	case statusCode >= 500 && statusCode < 600:
		return metrics.MCPNotificationStreamOutcomeHTTP5xx, true
	default:
		return metrics.MCPNotificationStreamOutcomeHTTPOther, true
	}
}

type (
	// clientToGatewaySessionID is the ID of a session in MCP in the client<>Gateway direction.
	//
	// SessionID can be any ascii string.
	// https://modelcontextprotocol.io/specification/2025-06-18/basic/transports#session-management
	//
	// We use the following format to encapsulate multiple MCP sessions:
	//
	//	{route name}@{subject}@{mcp-backend-name1}:{base64(mcp-session-id1)},...,{mcp-backend-nameN}:{base64(mcp-session-idN)}
	//
	// For example:
	//
	//	"some-awesome-route@mcp-user@backend1:MTIzNDU2,backend2:NjU0MzIx"
	//
	// The reason on using base64 is that MCP session IDs can be arbitrary binary data, so without it, the separator characters
	// (comma and colon) may conflict with the session ID content.
	//
	// The '{subject}@' prefix is optional and is only included if there is an authenticated token with a subject.
	// Using the subject in the session ID helps with preventing session hijacking attacks:
	// https://modelcontextprotocol.io/specification/2025-06-18/basic/security_best_practices#session-hijacking
	clientToGatewaySessionID string

	// secureClientToGatewaySessionID is an encrypted clientToGatewaySessionID.
	secureClientToGatewaySessionID string

	// clientToGatewaySessionID is the last event ID of a session in MCP in the client<>Gateway direction.
	// We use the following format to encapsulate multiple MCP sessions:
	//
	//	{mcp-backend-name1}:{base64(last-event-id1)},...,{mcp-backend-nameN}:{base64(last-event-idN)}
	//
	// For example:
	//
	//	backend1:MTIzNDU2,backend2:NjU0MzIx"
	clientToGatewayEventID string

	// secureClientToGatewayEventID is an encrypted clientToGatewayEventID.
	secureClientToGatewayEventID string

	// gatewayToMCPServerSessionID is the ID of a session in MCP in the Gateway<>MCPServer direction.
	gatewayToMCPServerSessionID string

	// compositeSessionEntry is used to track the session and last event ID for each backend in a composite session.
	compositeSessionEntry struct {
		backendName  string
		sessionID    gatewayToMCPServerSessionID
		lastEventID  string
		capabilities *mcpsdk.ServerCapabilities
		// protocolVersion is the protocolVersion this backend reported in its
		// initialize response. It is only populated on freshly created sessions
		// (newSession) and is NOT encoded in the session ID, so it is empty on
		// entries reconstructed from a session ID via backendSessionIDs. That is
		// fine because it is only consumed during initialize (handleInitializeRequest).
		protocolVersion string
		// instructions is the server instructions this backend reported in its
		// initialize response. Like protocolVersion, it is only populated on freshly
		// created sessions and is NOT encoded in the session ID; it is only consumed
		// during initialize (handleInitializeRequest).
		instructions string
	}
)

// Capability bitmask constants for encoding server capabilities in the session ID.
// Each bit represents a capability or sub-capability field.
const (
	capBitTools                = 1 << iota // bit 0: Tools non-nil
	capBitToolsListChanged                 // bit 1: Tools.ListChanged
	capBitPrompts                          // bit 2: Prompts non-nil
	capBitPromptsListChanged               // bit 3: Prompts.ListChanged
	capBitLogging                          // bit 4: Logging non-nil
	capBitResources                        // bit 5: Resources non-nil
	capBitResourcesListChanged             // bit 6: Resources.ListChanged
	capBitResourcesSubscribe               // bit 7: Resources.Subscribe
	capBitCompletions                      // bit 8: Completions non-nil

	// capBitAll is the bitmask with all capabilities set (used for backward compatibility).
	capBitAll = capBitTools | capBitToolsListChanged |
		capBitPrompts | capBitPromptsListChanged |
		capBitLogging |
		capBitResources | capBitResourcesListChanged | capBitResourcesSubscribe |
		capBitCompletions
)

// encodeCapabilityFlags encodes server capabilities as a zero-padded 3-char hex string.
func encodeCapabilityFlags(caps *mcpsdk.ServerCapabilities) string {
	if caps == nil {
		return "000"
	}
	var bits uint
	if caps.Tools != nil {
		bits |= capBitTools
		if caps.Tools.ListChanged {
			bits |= capBitToolsListChanged
		}
	}
	if caps.Prompts != nil {
		bits |= capBitPrompts
		if caps.Prompts.ListChanged {
			bits |= capBitPromptsListChanged
		}
	}
	if caps.Logging != nil {
		bits |= capBitLogging
	}
	if caps.Resources != nil {
		bits |= capBitResources
		if caps.Resources.ListChanged {
			bits |= capBitResourcesListChanged
		}
		if caps.Resources.Subscribe {
			bits |= capBitResourcesSubscribe
		}
	}
	if caps.Completions != nil {
		bits |= capBitCompletions
	}
	return fmt.Sprintf("%03x", bits)
}

// decodeCapabilityFlags decodes a hex string into server capabilities.
func decodeCapabilityFlags(hex string) *mcpsdk.ServerCapabilities {
	bits, err := strconv.ParseUint(hex, 16, 16)
	if err != nil {
		// Fallback: assume all capabilities for backward compatibility.
		bits = capBitAll
	}
	caps := &mcpsdk.ServerCapabilities{}
	if bits&capBitTools != 0 {
		caps.Tools = &mcpsdk.ToolCapabilities{
			ListChanged: bits&capBitToolsListChanged != 0,
		}
	}
	if bits&capBitPrompts != 0 {
		caps.Prompts = &mcpsdk.PromptCapabilities{
			ListChanged: bits&capBitPromptsListChanged != 0,
		}
	}
	if bits&capBitLogging != 0 {
		caps.Logging = &mcpsdk.LoggingCapabilities{}
	}
	if bits&capBitResources != 0 {
		caps.Resources = &mcpsdk.ResourceCapabilities{
			ListChanged: bits&capBitResourcesListChanged != 0,
			Subscribe:   bits&capBitResourcesSubscribe != 0,
		}
	}
	if bits&capBitCompletions != 0 {
		caps.Completions = &mcpsdk.CompletionCapabilities{}
	}
	return caps
}

// mergedInstructions returns the instructions reported by the backends of this session, merged into a
// single string with one labeled section per backend. It returns an empty string when no backend
// reported instructions, preserving the behavior of not advertising any instructions in that case.
func (s *session) mergedInstructions() string {
	backends := make([]backendInstructions, 0, len(s.perBackendSessions))
	for name, entry := range s.perBackendSessions {
		backends = append(backends, backendInstructions{backendName: name, instructions: entry.instructions})
	}
	if !hasBackendInstructions(backends) {
		return ""
	}
	return mergeBackendInstructions(aggregatingInstructionsPreamble(len(s.perBackendSessions)), backends)
}

// mergedCapabilities computes the union of all backend capabilities in this session.
// If ANY backend supports a capability, the merged result includes it.
// Sub-fields like ListChanged and Subscribe are OR'd across all backends.
func (s *session) mergedCapabilities() *mcpsdk.ServerCapabilities {
	caps := make([]*mcpsdk.ServerCapabilities, 0, len(s.perBackendSessions))
	for _, entry := range s.perBackendSessions {
		caps = append(caps, entry.capabilities)
	}
	return unionServerCapabilities(caps)
}

// mergedProtocolVersion negotiates the protocol version to advertise to the
// client for this stateful (legacy) session, capped at the client's requested
// version. It reuses the shared mergedProtocolVersion negotiation so the legacy
// initialize path and the modern server/discover path stay in lockstep.
func (s *session) mergedProtocolVersion(clientVersion string) string {
	backends := make([]backendReportedVersions, 0, len(s.perBackendSessions))
	for name, entry := range s.perBackendSessions {
		backends = append(backends, backendReportedVersions{
			name:     name,
			versions: []string{entry.protocolVersion},
		})
	}
	// Stable order so warning log fields are deterministic across runs.
	slices.SortFunc(backends, func(a, b backendReportedVersions) int {
		return strings.Compare(a.name, b.name)
	})
	var l *slog.Logger
	if s.reqCtx != nil {
		l = s.reqCtx.l
	}
	return mergedProtocolVersion(l, clientVersion, backends)
}

// unionServerCapabilities computes the union of the given backend capabilities.
// If ANY backend advertises a capability, the merged result includes it, and
// sub-fields like ListChanged and Subscribe are OR'd across all backends. Nil
// entries are ignored. This is the single source of truth for capability
// aggregation shared by the stateful (initialize) and stateless (server/discover)
// paths.
func unionServerCapabilities(all []*mcpsdk.ServerCapabilities) *mcpsdk.ServerCapabilities {
	merged := &mcpsdk.ServerCapabilities{}
	for _, caps := range all {
		if caps == nil {
			continue
		}
		if caps.Tools != nil {
			if merged.Tools == nil {
				merged.Tools = &mcpsdk.ToolCapabilities{}
			}
			merged.Tools.ListChanged = merged.Tools.ListChanged || caps.Tools.ListChanged
		}
		if caps.Prompts != nil {
			if merged.Prompts == nil {
				merged.Prompts = &mcpsdk.PromptCapabilities{}
			}
			merged.Prompts.ListChanged = merged.Prompts.ListChanged || caps.Prompts.ListChanged
		}
		if caps.Logging != nil {
			if merged.Logging == nil {
				merged.Logging = &mcpsdk.LoggingCapabilities{}
			}
		}
		if caps.Resources != nil {
			if merged.Resources == nil {
				merged.Resources = &mcpsdk.ResourceCapabilities{}
			}
			merged.Resources.ListChanged = merged.Resources.ListChanged || caps.Resources.ListChanged
			merged.Resources.Subscribe = merged.Resources.Subscribe || caps.Resources.Subscribe
		}
		if caps.Completions != nil {
			if merged.Completions == nil {
				merged.Completions = &mcpsdk.CompletionCapabilities{}
			}
		}
		for id, ext := range caps.Extensions {
			if merged.Extensions == nil {
				merged.Extensions = make(map[string]any, len(caps.Extensions))
			}
			// First backend to declare an extension wins, so the merge is stable regardless of
			// map iteration order.
			if _, ok := merged.Extensions[id]; !ok {
				merged.Extensions[id] = ext
			}
		}
	}
	return merged
}

// String implements fmt.Stringer.
func (g gatewayToMCPServerSessionID) String() string { return string(g) }

// String implements fmt.Stringer.
func (c clientToGatewaySessionID) String() string { return string(c) }

// backendSessionIDs parses the SessionID and returns a map of MCP backend name to MCP session ID,
// the route name, and the anti-hijacking subject discriminator embedded in the session ID.
//
// The returned subject MUST be compared against the current request's authenticated subject
// (see extractSubject) by the caller before the session is allowed to be resumed. This function
// only parses the value — it does not itself enforce the anti-hijacking check because it has no
// access to the current request.
func (c clientToGatewaySessionID) backendSessionIDs() (perBackendSessionIDs map[filterapi.MCPBackendName]*compositeSessionEntry, route, subject string, err error) {
	perBackendSessionIDs = make(map[filterapi.MCPBackendName]*compositeSessionEntry)
	id := string(c)
	// The format is: {routeName}@{subject}@{backends}
	// We use LastIndex to find the backends boundary because the subject may contain '@'
	// (e.g. email addresses). The backends segment uses base64-encoded session IDs which
	// cannot contain '@', so LastIndex reliably finds the correct separator.
	lastAt := strings.LastIndex(id, "@")
	if lastAt < 0 {
		return nil, "", "", fmt.Errorf("invalid session ID: missing '@' separator")
	}
	backendSessions := id[lastAt+1:]
	prefix := id[:lastAt] // "{routeName}@{subject}" — subject may itself contain '@'
	// The subject is retained inside the encrypted session ID for anti-hijacking purposes.
	// It is returned to the caller so it can be compared against the current request's
	// authenticated subject; see the doc comment above.
	var found bool
	route, subject, found = strings.Cut(prefix, "@")
	if !found {
		return nil, "", "", fmt.Errorf("invalid session ID: missing '@' separator")
	}

	// Each backend segment format: {backendName}:{base64(sessionID)}:{capHex}
	// The capHex field is optional for backward compatibility with old session IDs.
	for part := range strings.SplitSeq(backendSessions, ",") {
		// Split into at most 3 fields: backendName, base64SessionID, capHex.
		fields := strings.SplitN(part, ":", 3)
		if len(fields) < 2 {
			return nil, "", "", fmt.Errorf("invalid session ID: missing ':' separator in backend session ID part %q", part)
		}
		backendName := fields[0]
		if backendName == "" {
			return nil, "", "", fmt.Errorf("invalid session ID: empty backend name in part %q", part)
		}
		var sessionID gatewayToMCPServerSessionID
		sessionIDBase64 := fields[1]
		if sessionIDBase64 != "" { // Some servers are stateless hence no (==empty) session ID.
			decoded, decodeErr := base64.StdEncoding.DecodeString(sessionIDBase64)
			if decodeErr != nil {
				return nil, "", "", fmt.Errorf("invalid session ID: failed to base64 decode session ID in part %q: %w", part, decodeErr)
			}
			sessionID = gatewayToMCPServerSessionID(decoded)
		}
		// Parse capability flags from the third field, defaulting to all capabilities
		// for backward compatibility with session IDs that don't include them.
		var caps *mcpsdk.ServerCapabilities
		if len(fields) == 3 {
			caps = decodeCapabilityFlags(fields[2])
		} else {
			caps = decodeCapabilityFlags("") // defaults to all capabilities
		}
		perBackendSessionIDs[backendName] = &compositeSessionEntry{
			backendName:  backendName,
			sessionID:    sessionID,
			capabilities: caps,
		}
	}
	return perBackendSessionIDs, route, subject, nil
}

// String implements fmt.Stringer.
func (s secureClientToGatewaySessionID) String() string { return string(s) }

// clientToGatewaySessionIDFromEntries returns the ID of this session in MCP in the client<>Gateway direction.
func clientToGatewaySessionIDFromEntries(subject string, entries []compositeSessionEntry, routeName string) clientToGatewaySessionID {
	var b strings.Builder
	_, _ = b.WriteString(subject)
	_, _ = b.WriteString("@")
	for _, entry := range entries {
		_, _ = b.WriteString(entry.backendName)
		_, _ = b.WriteString(":")
		_, _ = b.WriteString(base64.StdEncoding.EncodeToString([]byte(entry.sessionID)))
		_, _ = b.WriteString(":")
		_, _ = b.WriteString(encodeCapabilityFlags(entry.capabilities))
		_, _ = b.WriteString(",")
	}
	sessionID := b.String()[:b.Len()-1] // string the trailing ','.
	sessionID = routeName + "@" + sessionID
	return clientToGatewaySessionID(sessionID)
}

func (e clientToGatewayEventID) backendEventIDs() map[filterapi.MCPBackendName]string {
	result := map[filterapi.MCPBackendName]string{}
	parts := strings.Split(string(e), ",")
	for _, part := range parts {
		colon := strings.Index(part, ":")
		if colon < 0 {
			continue
		}
		backendName := part[:colon]
		if backendName == "" {
			continue
		}
		eventID := part[colon+1:]
		if eventID != "" {
			decoded, err := base64.StdEncoding.DecodeString(eventID)
			if err != nil {
				continue
			}
			eventID = string(decoded)
		}
		result[backendName] = eventID
	}
	return result
}
