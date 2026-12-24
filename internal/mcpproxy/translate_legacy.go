// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"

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
	// Only advertise what this adapter implements, including sub-capabilities.
	caps := &mcp.ServerCapabilities{}
	if result.Capabilities.Tools != nil {
		caps.Tools = &mcp.ToolCapabilities{}
	}
	return &initializeResult{result: &mcp.InitializeResult{
		ProtocolVersion: protocolVersion20251125,
		Capabilities:    caps,
		Instructions:    result.Instructions,
	}}, nil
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

// Keep raw argument and extension fields. The SDK's CallToolParams.Arguments
// is an interface and a round trip through it can round large integer values.
func modernizeToolRequest(req *jsonrpc.Request, p mcp.Params, toolName string) (*jsonrpc.Request, error) {
	params := make(map[string]json.RawMessage)
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil || params == nil {
			return nil, errors.New("expected object params")
		}
	}
	if params["inputResponses"] != nil || params["requestState"] != nil || params["task"] != nil {
		return nil, errors.New("multi-round and task parameters are not supported")
	}
	if toolName != "" {
		value, err := json.Marshal(toolName)
		if err != nil {
			return nil, err
		}
		params["name"] = value
	}
	meta := make(map[string]any)
	maps.Copy(meta, p.GetMeta())
	meta[metaProtocolVersion] = protocolVersion20260728
	meta[metaClientInfo] = map[string]string{"name": "agent-router", "version": "1.0.0"}
	meta[metaClientCapabilities] = struct{}{}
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

func (m *mcpRequestContext) translatedToolsList(ctx context.Context, w http.ResponseWriter, s *session, req *jsonrpc.Request, p *mcp.ListToolsParams, span tracingapi.MCPSpan) error {
	modern, err := modernizeToolRequest(req, p, "")
	// The adapter returns one complete catalog and never issues a client
	// cursor. A cursor from one backend cannot be sent to the others.
	if p.Cursor != "" {
		err = errors.New("unexpected cursor on translated tools/list")
	}
	if err != nil {
		onRequestError(w, http.StatusOK, errCodeInvalidParams, "invalid tools/list parameters", req.ID)
		return err
	}
	// Use the authorized, successfully discovered session subset. A backend
	// added after initialize must not appear in an existing session.
	selected := make(map[string]filterapi.MCPBackend)
	for name, entry := range s.perBackendSessions {
		if b, ok := m.routes[s.route].backends[name]; ok && entry.capabilities != nil && entry.capabilities.Tools != nil {
			selected[name] = b
		}
	}
	var replies []broadCastResponse[mcp.ListToolsResult]
	if len(selected) > 0 {
		m.perBackendMetricsRecorded = true
		replies, err = aggregateModernList(ctx, m, modern, s.route, selected, span, func(backend filterapi.MCPBackend) (mcp.ListToolsResult, error) {
			var list mcp.ListToolsResult
			pageErr := m.walkTranslatedTools(ctx, s.route, backend, modern.Params, func(tool *mcp.Tool) bool {
				if _, schemaErr := toolHeaderBindings(tool.InputSchema); schemaErr != nil {
					m.l.Warn("excluding tool with invalid x-mcp-header", "backend", backend.Name, "tool", tool.Name, "error", schemaErr)
					return false
				}
				list.Tools = append(list.Tools, tool)
				return false
			})
			return list, pageErr
		})
		if err != nil {
			onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "tools/list failed", req.ID)
			return err
		}
	}
	result := m.mergeToolsList(s, replies)
	if span != nil {
		span.RecordListResult(result)
	}
	return writeTranslatedResult(w, s, req.ID, map[string]any{"tools": result.Tools})
}

// Pagination state and request IDs belong to one backend. Both catalog
// aggregation and direct calls use the same bounds; a lookup stops at a match.
func (m *mcpRequestContext) walkTranslatedTools(ctx context.Context, route string, backend filterapi.MCPBackend, params []byte, visit func(*mcp.Tool) bool) error {
	const maxPages = 32
	seen := make(map[string]bool)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(params, &fields); err != nil {
		return err
	}
	for range maxPages {
		req := &jsonrpc.Request{ID: mustJSONRPCRequestID(), Method: "tools/list", Params: params}
		raw, err := m.sendModernRequest(ctx, req, route, backend)
		if err != nil {
			return err
		}
		var page mcp.ListToolsResult
		if err = json.Unmarshal(raw, &page); err != nil {
			return err
		}
		for _, tool := range page.Tools {
			if tool != nil && visit(tool) {
				return nil
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		if seen[page.NextCursor] {
			return errors.New("repeated tools/list cursor")
		}
		seen[page.NextCursor] = true
		fields["cursor"], err = json.Marshal(page.NextCursor)
		if err != nil {
			return err
		}
		params, err = json.Marshal(fields)
		if err != nil {
			return err
		}
	}
	return errors.New("tools/list page limit reached")
}

func (m *mcpRequestContext) translatedToolCall(ctx context.Context, w http.ResponseWriter, s *session, backend filterapi.MCPBackend, req *jsonrpc.Request, p *mcp.CallToolParams, span tracingapi.MCPSpan) error {
	entry := s.getCompositeSessionEntry(backend.Name)
	if entry.capabilities == nil || entry.capabilities.Tools == nil {
		onRequestError(w, http.StatusOK, errCodeMethodNotFound, "backend does not support tools", req.ID)
		return errInvalidToolName
	}
	modern, err := modernizeToolRequest(req, p, p.Name)
	if err != nil {
		onRequestError(w, http.StatusOK, errCodeInvalidParams, "invalid tools/call parameters", req.ID)
		return err
	}

	headers, err := m.translatedParamHeaders(ctx, s.route, backend, modern, p.Name)
	if err != nil {
		var invalid *jsonrpc.Error
		if errors.As(err, &invalid) && invalid.Code == jsonrpc.CodeInvalidParams {
			onRequestError(w, http.StatusOK, errCodeInvalidParams, invalid.Message, req.ID)
		} else {
			onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "could not resolve tool parameter headers", req.ID)
		}
		return err
	}
	m.translatedHeaders = headers
	// Only this request can have side effects. Never replay a tool on an
	// ambiguous failure, even if the backend appears to have changed era.
	result, err := m.sendModernRequest(ctx, modern, s.route, backend)
	if err != nil {
		var rpcErr *backendJSONRPCError
		if errors.As(err, &rpcErr) {
			writeBackendJSONRPCError(w, req.ID, rpcErr.raw)
		} else {
			onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "modern tool call failed", req.ID)
		}
		return err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(result, &fields); err != nil || fields == nil {
		onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "invalid tool result", req.ID)
		return errors.New("invalid modern tool result")
	}
	if kind, found := fields["resultType"]; found {
		var value string
		if json.Unmarshal(kind, &value) != nil || value != "complete" {
			onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "unsupported multi-round tool result", req.ID)
			return fmt.Errorf("unsupported tool result type %q", value)
		}
	}
	delete(fields, "resultType")
	delete(fields, "ttlMs")
	delete(fields, "cacheScope")
	raw, err := json.Marshal(fields)
	if err != nil {
		onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "cannot encode tool result", req.ID)
		return err
	}
	if rewritten, ok := rewriteToolsCallResult(raw, backend.Name); ok {
		raw = rewritten
	}
	resp := &jsonrpc.Response{ID: req.ID, Result: raw}
	if span != nil {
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
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id.Raw(), "result": result})
	if err != nil {
		onRequestError(w, http.StatusOK, int(jsonrpc.CodeInternalError), "cannot encode translated result", id)
		return err
	}
	w.Header().Set(sessionIDHeader, string(s.clientGatewaySessionID()))
	w.Header().Set("Content-Type", "application/json")
	_, err = w.Write(payload)
	return err
}
