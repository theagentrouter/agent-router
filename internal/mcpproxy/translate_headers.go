// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/http/httpguts"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func applyTranslatedHeaders(h, generated http.Header) {
	h.Del(sessionIDHeader)
	h.Del(lastEventIDHeader)
	for key := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(key), mcpParamHeaderPrefix) {
			delete(h, key)
		}
	}
	if _, needsName := methodsRequiringMcpName[h.Get(mcpMethodHeader)]; !needsName {
		h.Del(mcpNameHeader)
	}
	for key, values := range generated {
		h.Set(key, values[0])
	}
}

func encodeTranslatedHeader(value string) string {
	if strings.TrimSpace(value) != value || !httpguts.ValidHeaderFieldValue(value) ||
		strings.IndexFunc(value, func(r rune) bool { return r > 127 }) >= 0 || (strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?=")) {
		return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
	}
	return value
}

type translatedBinding struct {
	path      []string
	key, kind string
}

// Validate definitions independently of which optional arguments a caller
// supplied. Only chains of properties may carry parameter annotations.
func toolHeaderBindings(schema any) ([]translatedBinding, error) {
	var bindings []translatedBinding
	seen := make(map[string]bool)
	var walk func(any, []string, int) error
	walk = func(node any, path []string, depth int) error {
		obj, ok := node.(map[string]any)
		if !ok {
			// Boolean subschemas have no annotations.
			return nil
		}
		if depth > 32 {
			return errors.New("tool schema nesting limit exceeded")
		}
		if value, annotated := obj["x-mcp-header"]; annotated {
			name, _ := value.(string)
			kind, _ := obj["type"].(string)
			key := http.CanonicalHeaderKey(mcpParamHeaderPrefix + name)
			if len(path) == 0 || !httpguts.ValidHeaderFieldName(name) || seen[key] {
				return errors.New("invalid location, name or duplicate x-mcp-header")
			}
			switch kind {
			case "string", "integer", "boolean":
			default:
				return errors.New("invalid x-mcp-header type")
			}
			seen[key] = true
			bindings = append(bindings, translatedBinding{path: path, key: key, kind: kind})
		}

		// Traverse schema-valued keywords only. Values of const, default,
		// examples, etc. are instance data, even if they look like schemas.
		for keyword, child := range obj {
			switch keyword {
			case "properties", "patternProperties", "dependentSchemas", "$defs", "definitions", "dependencies":
				props, _ := child.(map[string]any)
				for name, prop := range props {
					var next []string
					if keyword == "properties" && path != nil {
						next = slices.Concat(path, []string{name})
					}
					if err := walk(prop, next, depth+1); err != nil {
						return err
					}
				}
			case "items", "prefixItems", "additionalItems", "contains", "unevaluatedItems",
				"allOf", "oneOf", "anyOf", "not", "if", "then", "else", "propertyNames",
				"additionalProperties", "unevaluatedProperties", "contentSchema":
				children, ok := child.([]any)
				if !ok {
					children = []any{child}
				}
				for _, sub := range children {
					if err := walk(sub, nil, depth+1); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	// A nil path marks a subtree outside the properties chain.
	if err := walk(schema, []string{}, 0); err != nil {
		return nil, err
	}
	return bindings, nil
}

// Resolve the current tool definition even for argument-less calls. Otherwise
// direct calls could use definitions excluded from the catalog. Never cache
// a caller's schema on the route or in the session token.
func (m *mcpRequestContext) translatedParamHeaders(ctx context.Context, route string, backend filterapi.MCPBackend, call *jsonrpc.Request, name string) (http.Header, error) {
	var tool *mcp.Tool
	listCtx, catalog := newCatalogBudget(ctx)
	defer catalog.cancel(nil)
	err := walkTranslatedItems(listCtx, catalog, m, route, backend, "tools/list", "tools", discoverParams(), func(item *mcp.Tool) bool {
		if item.Name != name {
			return false
		}
		tool = item
		return true
	})
	if err != nil {
		return nil, err
	}
	if tool == nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "unknown tool"}
	}
	bindings, err := toolHeaderBindings(tool.InputSchema)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid tool definition"}
	}
	var params struct {
		Arguments json.RawMessage `json:"arguments"`
	}
	if err = json.Unmarshal(call.Params, &params); err != nil {
		return nil, err
	}
	headers, err := mirrorTranslatedArguments(bindings, params.Arguments)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
	}
	return headers, nil
}

func mirrorTranslatedArguments(bindings []translatedBinding, args json.RawMessage) (http.Header, error) {
	h := make(http.Header)
	if len(bindings) == 0 || len(args) == 0 {
		return h, nil
	}
	// Decode once even if many fields are annotated. Keep the exact numeric
	// token so the range check does not round to the nearest float64.
	var root map[string]any
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return nil, err
	}
	for _, binding := range bindings {
		var arg any = root
		var found bool
		for _, name := range binding.path {
			obj, _ := arg.(map[string]any)
			arg, found = obj[name]
			if !found {
				break
			}
		}
		if !found {
			continue
		}
		var value string
		var valid bool
		switch binding.kind {
		case "string":
			value, valid = arg.(string)
		case "integer":
			if number, ok := arg.(fmt.Stringer); ok {
				value, valid = translatedInteger(number.String())
			}
		case "boolean":
			var b bool
			b, valid = arg.(bool)
			value = strconv.FormatBool(b)
		}
		if !valid {
			return nil, fmt.Errorf("invalid %s argument for %s", binding.kind, binding.key)
		}
		h.Set(binding.key, encodeTranslatedHeader(value))
	}
	return h, nil
}

// Compare or check a JSON decimal without ever expanding its exponent.
// The input must already be a syntactically valid JSON number.
type toolDecimal struct {
	digits   string
	zeros    int64
	negative bool
}

func splitToolDecimal(raw string) (toolDecimal, bool) {
	mantissa, neg := strings.CutPrefix(raw, "-")
	var exp int64
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		var err error
		exp, err = strconv.ParseInt(mantissa[i+1:], 10, 32)
		if err != nil {
			return toolDecimal{}, false
		}
		mantissa = mantissa[:i]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return toolDecimal{digits: "0"}, true
	}
	significant := strings.TrimRight(digits, "0")
	zeros := exp - int64(len(fraction)) + int64(len(digits)-len(significant))
	return toolDecimal{digits: significant, zeros: zeros, negative: neg}, true
}

func translatedInteger(raw string) (string, bool) {
	number, ok := splitToolDecimal(raw)
	if !ok {
		return "", false
	}
	significant, zeros, neg := number.digits, number.zeros, number.negative
	if zeros < 0 || int64(len(significant))+zeros > 16 {
		return "", false
	}
	n, err := strconv.ParseUint(significant+strings.Repeat("0", int(zeros)), 10, 53)
	if err != nil {
		return "", false
	}
	value := strconv.FormatUint(n, 10)
	if neg {
		value = "-" + value
	}
	return value, true
}
