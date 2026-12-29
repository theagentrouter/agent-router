// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

const bedrockToolSchemaMaxLength = 1_000_000

// normalizeBedrockToolSchemas returns nil when the request needs no changes.
func normalizeBedrockToolSchemas(body []byte, path string) []byte {
	path, _, _ = strings.Cut(path, "?")
	var parameterPath string
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		parameterPath = "function.parameters"
	case strings.HasSuffix(path, "/responses"):
		parameterPath = "parameters"
	default:
		return nil
	}
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return nil
	}

	var normalized []byte
	end := 0
	tools.ForEach(func(_, tool gjson.Result) bool {
		if tool.Get("type").String() != "function" {
			return true
		}
		parameters := tool.Get(parameterPath)
		// An escaped JSON key can also spell maxLength.
		if parameters.IsObject() && (strings.Contains(parameters.Raw, "maxLength") || strings.Contains(parameters.Raw, `\u`)) {
			visitOversizedBedrockBounds(&parameters, func(bound gjson.Result) {
				// Copy around the numeric token so key order, escaping and whitespace stay intact.
				normalized = append(normalized, body[end:bound.Index]...)
				normalized = strconv.AppendInt(normalized, bedrockToolSchemaMaxLength, 10)
				end = bound.Index + len(bound.Raw)
			})
		}
		return true
	})
	if normalized == nil {
		return nil
	}
	return append(normalized, body[end:]...)
}

func visitOversizedBedrockBounds(schema *gjson.Result, visit func(gjson.Result)) {
	if !schema.IsObject() && !schema.IsArray() {
		return
	}
	schema.ForEach(func(key, value gjson.Result) bool {
		if key.Type == gjson.Number {
			visitOversizedBedrockBounds(&value, visit)
			return true
		}
		switch key.Str {
		case "maxLength":
			if value.Type == gjson.Number && value.Num > bedrockToolSchemaMaxLength {
				visit(value)
			}
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
			if value.IsObject() {
				value.ForEach(func(_, child gjson.Result) bool {
					visitOversizedBedrockBounds(&child, visit)
					return true
				})
			}
		case "items", "prefixItems", "additionalItems", "additionalProperties", "unevaluatedItems", "unevaluatedProperties",
			"contains", "propertyNames", "contentSchema", "allOf", "anyOf", "oneOf", "not", "if", "then", "else":
			visitOversizedBedrockBounds(&value, visit)
		}
		return true
	})
}
