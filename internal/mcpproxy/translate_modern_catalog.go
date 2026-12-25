// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

var errLegacyUnsupported = errors.New("method unavailable on legacy backend")

func legacyListMethod(method string) bool {
	switch method {
	case "tools/list", "resources/list", "resources/templates/list", "prompts/list":
		return true
	}
	return false
}

// Backends have already passed selection and method authorization. Reuse the
// native merge functions for prefixing, prompt filtering and tool policies.
func aggregateLegacyList[T, Item any](ctx context.Context, m *mcpRequestContext, w http.ResponseWriter, req *jsonrpc.Request,
	route string, selected map[string]filterapi.MCPBackend, span tracingapi.MCPSpan, merge broadCastResponseMergeFn[T],
	field string, items func(*T) *[]*Item,
) (handlerResult, error) {
	var responses []broadCastResponse[T]
	if len(selected) > 0 {
		params, err := m.legacyParams(req, nil)
		if err != nil {
			onRequestError(w, http.StatusBadRequest, errCodeInvalidParams, "invalid list parameters", req.ID)
			return handlerResult{}, err
		}
		listCtx, catalog := newCatalogBudget(ctx)
		defer catalog.cancel(nil)
		responses, err = aggregateModernList(listCtx, m, req, route, selected, span, func(backend filterapi.MCPBackend) (T, error) {
			var list T
			pageErr := readLegacyList(listCtx, catalog, m, req.Method, route, backend, field, maps.Clone(params), items(&list))
			return list, pageErr
		})
		if catalogErr := m.legacyCatalogError(ctx, route, errors.Is(err, errSessionOverload)); catalogErr != nil {
			return rejectLegacySession(w, req.ID, catalogErr)
		}
		if errors.Is(err, errCatalogLimit) {
			m.perBackendMetricsRecorded = false
			onRequestError(w, http.StatusInternalServerError, -32603, "translated catalog limit exceeded", req.ID)
			return handlerResult{}, err
		}
		if errors.Is(err, errLegacyUnsupported) {
			// Unsupported backends are skipped during fan-out. If none can
			// serve the method, record a single request-level failure.
			m.perBackendMetricsRecorded = false
			onRequestError(w, http.StatusNotFound, errCodeMethodNotFound, "method unavailable", req.ID)
			return handlerResult{}, err
		}
		if err != nil {
			onRequestError(w, http.StatusInternalServerError, -32603, "failed to list items for all backends", req.ID)
			return handlerResult{}, err
		}
	}
	result := merge(&session{route: route}, responses)
	if span != nil {
		span.RecordListResult(result)
		span.AddEvent(req.Method + " aggregation end")
	}
	// Legacy responses carry no trustworthy shared cache lifetime. This
	// also covers an empty catalog when all backends were filtered out.
	return m.writeLegacyCatalog(ctx, w, route, req.ID, map[string]any{
		field: *items(&result), "resultType": "complete", "cacheScope": "private", "ttlMs": 0,
	})
}

// Merging, tracing and encoding can outlive the configuration or deadline.
// Recheck immediately before committing headers, including for empty lists.
func (m *mcpRequestContext) writeLegacyCatalog(ctx context.Context, w http.ResponseWriter, route string, id jsonrpc.ID, result any) (handlerResult, error) {
	encoded, err := encodeJSONRPCResult(id, result)
	if err != nil {
		onRequestError(w, http.StatusInternalServerError, -32603, "failed to encode catalog", id)
		return handlerResult{}, err
	}
	if err := m.legacyCatalogError(ctx, route, false); err != nil {
		return rejectLegacySession(w, id, err)
	}
	writeEncodedJSONRPCResult(w, encoded)
	return handlerResult{}, nil
}

func readLegacyList[Item any](ctx context.Context, catalog *catalogBudget, m *mcpRequestContext, method, route string,
	backend filterapi.MCPBackend, field string, params map[string]json.RawMessage, dst *[]*Item,
) error {
	a, err := m.legacySessionAccess(route, backend)
	if err != nil {
		return err
	}
	l, err := m.acquireLegacySession(ctx, a)
	if err != nil {
		return err
	}
	defer l.release()
	if !supportsTranslatedMethod(l.capabilities(), method) {
		return errLegacyUnsupported
	}

	// Each walk owns one lease, cursor set and byte budget. An error
	// discards this backend's entire result, including earlier pages.
	seen := map[string]bool{}
	budget := int64(maxLegacyResponse)
	for page := range 32 {
		raw, _ := json.Marshal(params)
		msg := &jsonrpc.Request{ID: mustJSONRPCRequestID(), Method: method, Params: raw}
		response, err := l.legacyExchange(ctx, a, msg, &budget, page > 0, catalog)
		if err != nil {
			// A backend can advertise resources but omit templates. After
			// the first page, any error means the catalog is incomplete.
			var rpcErr *backendJSONRPCError
			if page == 0 && errors.As(err, &rpcErr) && (rpcErr.status == 0 || rpcErr.status == http.StatusBadRequest) &&
				jsonRPCErrorCode(rpcErr.raw) == errCodeMethodNotFound {
				return errLegacyUnsupported
			}
			return errLegacyOperation
		}
		var fields map[string]json.RawMessage
		var batch []*Item
		var cursor string
		if json.Unmarshal(response, &fields) != nil {
			l.invalidate()
			return errLegacyOperation
		}
		// Charge even a discarded page. A broken cursor invalidates this
		// session, while a shared limit rejects the whole request.
		count, countErr := catalog.count(fields[field])
		invalidCursor := (fields["nextCursor"] != nil && json.Unmarshal(fields["nextCursor"], &cursor) != nil) || seen[cursor]
		if invalidCursor || (countErr != nil && !errors.Is(countErr, errCatalogLimit)) {
			l.invalidate()
			return errLegacyOperation
		}
		if countErr != nil {
			return countErr
		}
		// SDK metadata and schemas contain untyped JSON. Retain numeric
		// tokens so distinct identifiers survive the merge.
		decoder := json.NewDecoder(bytes.NewReader(fields[field]))
		decoder.UseNumber()
		if decoder.Decode(&batch) != nil || batch == nil || len(batch) != count {
			l.invalidate()
			return errLegacyOperation
		}
		for _, item := range batch {
			if item == nil || !validLegacyItem(item) {
				l.invalidate()
				return errLegacyOperation
			}
		}
		*dst = append(*dst, batch...)
		if cursor == "" {
			return nil
		}
		seen[cursor] = true
		params["cursor"] = fields["nextCursor"]
	}
	return errLegacyOperation
}

func validLegacyItem(item any) bool {
	switch v := item.(type) {
	case *mcp.Tool:
		return v.Name != ""
	case *mcp.Resource:
		return v.Name != "" && v.URI != ""
	case *mcp.ResourceTemplate:
		return v.Name != "" && v.URITemplate != ""
	case *mcp.Prompt:
		for _, arg := range v.Arguments {
			if arg == nil || arg.Name == "" {
				return false
			}
		}
		return v.Name != ""
	}
	return false
}

func validLegacyTarget(target mcp.Params, params map[string]json.RawMessage) bool {
	switch p := target.(type) {
	case *mcp.CallToolParams:
		return p.Name != ""
	case *mcp.GetPromptParams:
		return p.Name != ""
	case *mcp.ReadResourceParams:
		return p.URI != ""
	case *mcp.CompleteParams:
		// A completion prefix can be empty, but the value must be present.
		var arg struct {
			Value *string `json:"value"`
		}
		return p.Ref != nil && (p.Ref.Name != "" || p.Ref.URI != "") && p.Argument.Name != "" &&
			json.Unmarshal(params["argument"], &arg) == nil && arg.Value != nil
	}
	return false
}

func modernizeLegacyResult(method string, raw json.RawMessage, backend string) (json.RawMessage, error) {
	fields, err := translatedResultFields(raw)
	if err != nil || !validTranslatedResult(method, fields) {
		return nil, errLegacyOperation
	}
	switch method {
	case "tools/call":
		var content []json.RawMessage
		if json.Unmarshal(fields["content"], &content) != nil || content == nil {
			return nil, errLegacyOperation
		}
		if out, ok := rewriteToolsCallResult(raw, backend); ok {
			return out, nil
		}
	case "resources/read":
		rewriteResourcesReadContentsURIs(fields, backend)
		fields["cacheScope"] = json.RawMessage(`"private"`)
		fields["ttlMs"] = json.RawMessage("0")
		return json.Marshal(fields)
	case "prompts/get":
		if out, ok := rewritePromptsGetResult(raw, backend); ok {
			return out, nil
		}
	}
	return raw, nil
}

// The legacy resource-not-found code became InvalidParams in 2026-07-28.
// Namespace the matching URI without replacing other structured error data.
func modernReadError(raw json.RawMessage, uri, backend string) json.RawMessage {
	const resourceNotFound = -32002
	var rpc, data map[string]json.RawMessage
	if json.Unmarshal(raw, &rpc) != nil {
		return raw
	}
	var reported string
	matches := json.Unmarshal(rpc["data"], &data) == nil && json.Unmarshal(data["uri"], &reported) == nil && reported == uri
	switch jsonRPCErrorCode(raw) {
	case resourceNotFound:
		rpc["code"], _ = json.Marshal(errCodeInvalidParams)
	case errCodeInvalidParams:
		// Some SDKs already use InvalidParams in legacy sessions.
		var message string
		if !matches || json.Unmarshal(rpc["message"], &message) != nil || message != "Resource not found" {
			return raw
		}
	default:
		return raw
	}
	if matches {
		rewriteRawURIField(data, "uri", backend)
		rpc["data"], _ = json.Marshal(data)
	}
	out, _ := json.Marshal(rpc)
	return out
}
