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
	"math"
	"net/http"
	"slices"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// The upstream ID slot normally contains base64 or the empty string. The
// marker cannot collide with either. Older replicas reject it on decode
// instead of sending a stateful request to the wrong backend.
const modernBackendMarker = "!" + protocolVersion20260728

var errSessionProtocolChanged = errors.New("MCP route protocol changed; initialize a new session")

func (m *mcpRequestContext) initializeModernBackend(ctx context.Context, route string, backend filterapi.MCPBackend) (*initializeResult, error) {
	result, err := m.discoverBackend(ctx, route, backend)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(result.SupportedVersions, protocolVersion20260728) || result.Capabilities == nil {
		return nil, errors.New("missing compatible version or capabilities in server/discover")
	}
	caps := singleRoundCapabilities(result.Capabilities)
	if m.routes[route].modernListen {
		a, accessErr := m.translationAccess(sessionTarget{route: route, backend: backend.Name}, backend)
		if accessErr == nil && a.reusable() {
			addSubscriptionCapabilities(caps, result.Capabilities)
		}
	}
	return &initializeResult{result: &mcp.InitializeResult{
		ProtocolVersion: protocolVersion20251125,
		Capabilities:    caps,
		Instructions:    result.Instructions,
	}}, nil
}

// Copy only the subscription bits into a fresh capability set. The
// upstream discovery result or session may be shared by other callers.
func addSubscriptionCapabilities(caps, reported *mcp.ServerCapabilities) {
	if caps.Tools != nil {
		caps.Tools.ListChanged = reported.Tools.ListChanged
	}
	if caps.Prompts != nil {
		caps.Prompts.ListChanged = reported.Prompts.ListChanged
	}
	if caps.Resources != nil {
		caps.Resources.ListChanged = reported.Resources.ListChanged
		caps.Resources.Subscribe = reported.Resources.Subscribe
	}
}

// A legacy GET combines every advertised list into one stream per backend.
// Leave capacity for a first URI when resources are subscribable. Drop list
// flags as a group so changes on one backend cannot silently go missing.
// Apply this before encoding the session so GET sees the same capabilities.
func limitLegacyNotifications(entries []compositeSessionEntry) {
	var lists, resources int
	for _, entry := range entries {
		c := entry.capabilities
		if (c.Tools != nil && c.Tools.ListChanged) || (c.Prompts != nil && c.Prompts.ListChanged) ||
			(c.Resources != nil && c.Resources.ListChanged) {
			lists++
		}
		if c.Resources != nil && c.Resources.Subscribe {
			resources++
		}
	}
	// Each resource backend may need a parked registration if its list
	// acknowledgement is empty. This allowance is separate from live I/O.
	subscribe := resources > 0 && resources <= maxPrincipalStreams
	dropLists := lists > maxPrincipalStreams || (subscribe && lists == maxPrincipalStreams)
	for _, entry := range entries {
		c := entry.capabilities
		if c.Tools != nil && dropLists {
			c.Tools.ListChanged = false
		}
		if c.Prompts != nil && dropLists {
			c.Prompts.ListChanged = false
		}
		if c.Resources != nil {
			c.Resources.ListChanged = c.Resources.ListChanged && !dropLists
			c.Resources.Subscribe = c.Resources.Subscribe && subscribe
		}
	}
}

// Both translation directions support the same single-round methods.
// Do not advertise subscriptions, change notifications or callbacks.
func singleRoundCapabilities(reported *mcp.ServerCapabilities) *mcp.ServerCapabilities {
	caps := &mcp.ServerCapabilities{}
	if reported.Tools != nil {
		caps.Tools = &mcp.ToolCapabilities{}
	}
	if reported.Resources != nil {
		caps.Resources = &mcp.ResourceCapabilities{}
	}
	if reported.Prompts != nil {
		caps.Prompts = &mcp.PromptCapabilities{}
	}
	if reported.Completions != nil {
		caps.Completions = &mcp.CompletionCapabilities{}
	}
	return caps
}

// The legacy side only consumes a single terminal result. Never wait for
// EOF or retain progress events after the backend has completed the call.
func readTranslatedSSE(req *jsonrpc.Request, body io.Reader, backend string) (json.RawMessage, error) {
	parser := newSSEEventParser(body, backend)
	for {
		event, err := parser.next()
		if event != nil {
			for _, msg := range event.messages {
				if resp, ok := msg.(*jsonrpc.Response); ok && resp.ID == req.ID {
					return modernResultFromResponse(req, resp)
				}
			}
		}
		if err != nil {
			if readErr := sseReadErr(err); readErr != nil {
				return nil, readErr
			}
			return nil, errors.New("SSE stream ended without a matching response")
		}
	}
}

// CEL must see the same identifiers as the backend. In particular, a
// float64 would collapse adjacent integer IDs in extension fields.
func translatedCELParams(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var params map[string]any
	if err := decoder.Decode(&params); err != nil {
		return nil, err
	}
	_, err := normalizeCELNumbers(params)
	return params, err
}

func normalizeCELNumbers(value any) (any, error) {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			normalized, err := normalizeCELNumbers(item)
			if err != nil {
				return nil, err
			}
			v[key] = normalized
		}
	case []any:
		for i, item := range v {
			normalized, err := normalizeCELNumbers(item)
			if err != nil {
				return nil, err
			}
			v[i] = normalized
		}
	case fmt.Stringer:
		raw := v.String()
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return n, nil
		}
		if n, err := strconv.ParseUint(raw, 10, 64); err == nil {
			return n, nil
		}
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.Abs(f) >= 1<<53 || !safeToolNumbers(v, f) {
			return nil, errors.New("number outside CEL precision range")
		}
		return f, nil
	}
	return value, nil
}

// Keep raw argument and extension fields. The SDK's CallToolParams.Arguments
// is an interface and a round trip through it can round large integer values.
func modernizeLegacyRequest(req *jsonrpc.Request, p mcp.Params, caps callbackCapabilities) (*jsonrpc.Request, error) {
	params := make(map[string]json.RawMessage)
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil || params == nil {
			return nil, errors.New("expected object params")
		}
	}
	if params["inputResponses"] != nil || params["requestState"] != nil || params["task"] != nil {
		return nil, errors.New("multi-round and task parameters are not supported")
	}
	// The adapter returns a complete list and never issues a client cursor.
	switch req.Method {
	case "tools/list", "prompts/list", "resources/list", "resources/templates/list":
		if cursor, ok := params["cursor"]; ok {
			var value string
			if json.Unmarshal(cursor, &value) != nil || value != "" {
				return nil, errors.New("unexpected client cursor")
			}
			delete(params, "cursor")
		}
	}
	if err := rewriteTranslatedTarget(params, p); err != nil {
		return nil, err
	}
	// The SDK decodes numeric metadata through float64. Read the original
	// tokens and overlay the string values injected by the trace propagator.
	meta := make(map[string]any)
	if rawMeta, ok := params["_meta"]; ok {
		decoder := json.NewDecoder(bytes.NewReader(rawMeta))
		decoder.UseNumber()
		if err := decoder.Decode(&meta); err != nil || meta == nil {
			return nil, errors.New("expected object metadata")
		}
	}
	for key, value := range p.GetMeta() {
		if s, ok := value.(string); ok {
			meta[key] = s
		}
	}
	meta[metaProtocolVersion] = protocolVersion20260728
	meta[metaClientInfo] = map[string]string{"name": "agent-router", "version": "1.0.0"}
	meta[metaClientCapabilities] = json.RawMessage(caps.fields(protocolVersion20260728))
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	params["_meta"] = raw
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return &jsonrpc.Request{Method: req.Method, ID: req.ID, Params: encoded}, nil
}

// Only the routing fields change. Both directions authorize the original
// client parameters before replacing the resolved name, URI or nested ref.
func rewriteTranslatedTarget(params map[string]json.RawMessage, p mcp.Params) error {
	switch target := p.(type) {
	case *mcp.CallToolParams:
		params["name"], _ = json.Marshal(target.Name)
	case *mcp.ReadResourceParams:
		params["uri"], _ = json.Marshal(target.URI)
	case *mcp.GetPromptParams:
		params["name"], _ = json.Marshal(target.Name)
	case *mcp.CompleteParams:
		var ref map[string]json.RawMessage
		if err := json.Unmarshal(params["ref"], &ref); err != nil || ref == nil || target.Ref == nil {
			return errors.New("missing completion reference")
		}
		switch target.Ref.Type {
		case "ref/prompt":
			ref["name"], _ = json.Marshal(target.Ref.Name)
		case "ref/resource":
			ref["uri"], _ = json.Marshal(target.Ref.URI)
		default:
			return errors.New("unsupported completion reference")
		}
		encoded, err := json.Marshal(ref)
		if err != nil {
			return err
		}
		params["ref"] = encoded
	}
	return nil
}

func supportsTranslatedMethod(caps *mcp.ServerCapabilities, method string) bool {
	if caps == nil {
		return false
	}
	switch method {
	case "tools/list", "tools/call":
		return caps.Tools != nil
	case "resources/list", "resources/templates/list", "resources/read":
		return caps.Resources != nil
	case "prompts/list", "prompts/get":
		return caps.Prompts != nil
	case "completion/complete":
		return caps.Completions != nil
	default:
		return false
	}
}

func translatedList[T, Item any](ctx context.Context, m *mcpRequestContext, w http.ResponseWriter, s *session,
	req *jsonrpc.Request, p mcp.Params, span tracingapi.MCPSpan, merge broadCastResponseMergeFn[T],
	field string, items func(*T) *[]*Item,
) error {
	modern, err := modernizeLegacyRequest(req, p, callbackCapabilities{})
	if err != nil {
		onRequestError(w, http.StatusOK, errCodeInvalidParams, "invalid "+req.Method+" parameters", req.ID)
		return err
	}
	// Only successfully discovered backends belong to the session. As in the
	// legacy path, tools are authorized individually by mergeToolsList.
	route := m.routes[s.route]
	authorized := func(string) bool { return true }
	if req.Method != "tools/list" {
		authorized = m.authorizedBackendFilter(route, req.Method, p)
	}
	selected := make(map[string]filterapi.MCPBackend)
	for name, entry := range s.perBackendSessions {
		if b, ok := route.backends[name]; ok && supportsTranslatedMethod(entry.capabilities, req.Method) && authorized(name) {
			selected[name] = b
		}
	}
	var replies []broadCastResponse[T]
	if len(selected) > 0 {
		m.perBackendMetricsRecorded = true
		replies, err = aggregateModernList(ctx, m, modern, s.route, selected, span, func(backend filterapi.MCPBackend) (T, error) {
			var list T
			dst := items(&list)
			pageErr := walkTranslatedItems(ctx, m, s.route, backend, req.Method, field, modern.Params, func(item *Item) bool {
				if tool, ok := any(item).(*mcp.Tool); ok {
					if _, schemaErr := toolHeaderBindings(tool.InputSchema); schemaErr != nil {
						m.l.Warn("excluding tool with invalid x-mcp-header", "backend", backend.Name, "tool", tool.Name, "error", schemaErr)
						return false
					}
				}
				*dst = append(*dst, item)
				return false
			})
			return list, pageErr
		})
		if err != nil {
			onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), req.Method+" failed", req.ID)
			return err
		}
	}
	result := merge(s, replies)
	if span != nil {
		span.RecordListResult(result)
	}
	return writeTranslatedResult(w, s, req.ID, map[string]any{field: *items(&result)})
}

// Each backend has its own opaque cursor. Do not expose partially read
// catalogs or send one backend's cursor to another.
func walkTranslatedItems[Item any](ctx context.Context, m *mcpRequestContext, route string, backend filterapi.MCPBackend,
	method, field string, params []byte, visit func(*Item) bool,
) error {
	const maxPages = 32
	seen := make(map[string]bool)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(params, &fields); err != nil {
		return err
	}
	for range maxPages {
		req := &jsonrpc.Request{ID: mustJSONRPCRequestID(), Method: method, Params: params}
		raw, err := m.sendModernRequest(ctx, req, route, backend)
		if err != nil {
			return err
		}
		page, err := translatedResultFields(raw)
		if err != nil {
			return err
		}
		var entries []*Item
		if err = json.Unmarshal(page[field], &entries); err != nil || entries == nil {
			return fmt.Errorf("invalid %s result", method)
		}
		for _, item := range entries {
			if item != nil && visit(item) {
				return nil
			}
		}
		next := page["nextCursor"]
		if next == nil {
			return nil
		}
		var cursor string
		if err = json.Unmarshal(next, &cursor); err != nil {
			return err
		}
		if cursor == "" {
			return nil
		}
		if seen[cursor] {
			return fmt.Errorf("repeated %s cursor", method)
		}
		seen[cursor] = true
		fields["cursor"] = next
		params, err = json.Marshal(fields)
		if err != nil {
			return err
		}
	}
	return fmt.Errorf("%s page limit reached", method)
}

func translatedResultFields(result json.RawMessage) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(result, &fields); err != nil || fields == nil {
		return nil, errors.New("invalid modern result")
	}
	if kind, found := fields["resultType"]; found {
		var value string
		if json.Unmarshal(kind, &value) != nil || value != "complete" {
			return nil, errors.New("unsupported multi-round result")
		}
	}
	if fields["inputRequests"] != nil || fields["requestState"] != nil {
		return nil, errors.New("unexpected multi-round fields")
	}
	delete(fields, "resultType")
	delete(fields, "ttlMs")
	delete(fields, "cacheScope")
	return fields, nil
}

// SEP-2164 uses InvalidParams for missing resources. Only map an
// unambiguous resource error, retaining other error data and extensions.
func legacyReadError(raw json.RawMessage, uri, backend string) json.RawMessage {
	const resourceNotFound = -32002
	var rpc, data map[string]json.RawMessage
	if json.Unmarshal(raw, &rpc) != nil || json.Unmarshal(rpc["data"], &data) != nil {
		return raw
	}
	var reported string
	if json.Unmarshal(data["uri"], &reported) != nil || reported != uri || uri == "" {
		return raw
	}
	switch jsonRPCErrorCode(raw) {
	case int64(jsonrpc.CodeInvalidParams):
		var message string
		if json.Unmarshal(rpc["message"], &message) != nil || message != "Resource not found" {
			return raw
		}
		rpc["code"], _ = json.Marshal(resourceNotFound)
	case resourceNotFound:
		// Some dual-era backends already use the legacy error code.
	default:
		return raw
	}
	rewriteRawURIField(data, "uri", backend)
	rpc["data"], _ = json.Marshal(data)
	out, err := json.Marshal(rpc)
	if err != nil {
		return raw
	}
	return out
}

// Check required fields before translating either direction.
// Keep the original JSON for forwarding so unknown fields survive validation.
func validTranslatedResult(method string, fields map[string]json.RawMessage) bool {
	switch method {
	case "resources/read":
		var contents []*struct {
			URI      string  `json:"uri"`
			MIMEType string  `json:"mimeType"`
			Text     *string `json:"text"`
			Blob     *[]byte `json:"blob"`
		}
		if json.Unmarshal(fields["contents"], &contents) != nil || contents == nil {
			return false
		}
		for _, item := range contents {
			if item == nil || item.URI == "" || (item.Text == nil) == (item.Blob == nil) {
				return false
			}
		}
	case "prompts/get":
		var messages []*mcp.PromptMessage
		if json.Unmarshal(fields["messages"], &messages) != nil || messages == nil {
			return false
		}
		for _, msg := range messages {
			if msg == nil || (msg.Role != "user" && msg.Role != "assistant") || msg.Content == nil {
				return false
			}
		}
	case "completion/complete":
		var completion struct {
			Values  []*string `json:"values"`
			HasMore bool      `json:"hasMore"`
			Total   int       `json:"total"`
		}
		return json.Unmarshal(fields["completion"], &completion) == nil &&
			completion.Values != nil && len(completion.Values) <= 100 && !slices.Contains(completion.Values, nil)
	}
	return true
}

func (m *mcpRequestContext) translatedCall(ctx context.Context, w http.ResponseWriter, s *session, backend filterapi.MCPBackend, req *jsonrpc.Request, p mcp.Params, span tracingapi.MCPSpan) error {
	entry := s.getCompositeSessionEntry(backend.Name)
	if entry == nil || !supportsTranslatedMethod(entry.capabilities, req.Method) {
		err := &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "backend does not support " + req.Method}
		onRequestError(w, http.StatusOK, errCodeMethodNotFound, err.Message, req.ID)
		return err
	}
	var profile callbackProfile
	var op *continuation
	cw, _ := w.(*callbackWriter)
	if cw != nil && entry.clientCallbacks != (callbackProfile{}) {
		release, err := m.sessions.reserveLegacyCall(s.id, cw.call)
		if err != nil {
			onRequestError(w, http.StatusOK, errCodeInvalidParams, "cannot reserve request ID", req.ID)
			return err
		}
		defer release()
		if caller, accessErr := m.callbackCaller(s, backend); accessErr == nil && acceptsCallbacks(m.requestHeaders) {
			caller.policy = &callbackPolicy{method: req.Method, params: m.translatedClientParams}
			if tool, ok := p.(*mcp.CallToolParams); ok {
				caller.policy.tool = tool.Name
			}
			// Even tools/list can block on the network. Register the operation
			// before that first hop so cancellation also fences tools/call.
			op, err = caller.beginExchange(cw.call, nil, ctx.Done())
			if err != nil {
				onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "cannot start translated call", req.ID)
				return err
			}
			defer op.finish(nil)
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(op.ctx, cancel)
			defer stop()
			profile = entry.clientCallbacks
			m.callbackRoute = m.routes[s.route].callbackRoute
		}
	}
	modern, err := modernizeLegacyRequest(req, p, profile.callbackCapabilities)
	if err != nil {
		onRequestError(w, http.StatusOK, errCodeInvalidParams, "invalid "+req.Method+" parameters", req.ID)
		return err
	}
	if tool, ok := p.(*mcp.CallToolParams); ok {
		headers, lookupErr := m.translatedParamHeaders(ctx, s.route, backend, modern, tool.Name)
		if lookupErr != nil {
			var invalid *jsonrpc.Error
			if errors.As(lookupErr, &invalid) && invalid.Code == jsonrpc.CodeInvalidParams {
				onRequestError(w, http.StatusOK, errCodeInvalidParams, invalid.Message, req.ID)
			} else {
				onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "could not resolve tool parameter headers", req.ID)
			}
			return lookupErr
		}
		m.translatedHeaders = headers
	}
	// Never replay a translated call on an ambiguous failure.
	var result json.RawMessage
	if op == nil {
		result, err = m.sendModernRequest(ctx, modern, s.route, backend)
	} else {
		result, err = m.runModernCallbacks(ctx, cw, s, backend, modern, op, profile)
	}
	if err != nil {
		var rpcErr *backendJSONRPCError
		if errors.As(err, &rpcErr) {
			raw := rpcErr.raw
			if read, ok := p.(*mcp.ReadResourceParams); ok {
				raw = legacyReadError(raw, read.URI, backend.Name)
			}
			writeBackendJSONRPCError(w, req.ID, raw)
		} else {
			onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), req.Method+" failed", req.ID)
		}
		return err
	}
	fields, err := translatedResultFields(result)
	if err != nil {
		onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), err.Error(), req.ID)
		return err
	}
	if !validTranslatedResult(req.Method, fields) {
		err = fmt.Errorf("invalid %s result", req.Method)
		onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), err.Error(), req.ID)
		return err
	}
	if req.Method == "resources/read" {
		rewriteResourcesReadContentsURIs(fields, backend.Name)
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "cannot encode result", req.ID)
		return err
	}
	switch req.Method {
	case "tools/call":
		if rewritten, ok := rewriteToolsCallResult(raw, backend.Name); ok {
			raw = rewritten
		}
	case "prompts/get":
		if rewritten, ok := rewritePromptsGetResult(raw, backend.Name); ok {
			raw = rewritten
		}
	}
	resp := &jsonrpc.Response{ID: req.ID, Result: raw}
	if span != nil && req.Method == "tools/call" {
		recordToolCallResult(span, req, resp)
	}
	if err = writeTranslatedResult(w, s, req.ID, json.RawMessage(raw)); err != nil {
		return err
	}
	if toolErr := checkToolCallError(req, resp, backend.Name); toolErr != nil {
		return toolErr
	}
	return nil
}

func writeTranslatedResult(w http.ResponseWriter, s *session, id jsonrpc.ID, result any) error {
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": responseID(w, id), "result": result})
	if err != nil {
		onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "cannot encode translated result", id)
		return err
	}
	w.Header().Set(sessionIDHeader, string(s.clientGatewaySessionID()))
	w.Header().Set("Content-Type", "application/json")
	_, err = w.Write(payload)
	return err
}
