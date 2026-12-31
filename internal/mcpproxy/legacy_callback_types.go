// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// A round accepts only the response type negotiated for its question.
// Never pass a backend's session metadata or progress token to the client.
func (c callbackCapabilities) question(method string, raw json.RawMessage) (json.RawMessage, func(json.RawMessage) bool, error) {
	if method == "roots/list" && len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	var fields map[string]json.RawMessage
	if len(raw) > maxRoundBytes || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, nil, errLegacyOperation
	}
	delete(fields, "_meta")
	var check func(json.RawMessage) bool
	switch method {
	case "roots/list":
		if c.roots && len(fields) == 0 {
			check = validRootsAnswer
		}
	case "elicitation/create":
		if c.form {
			check = formAnswerCheck(fields)
			fields["mode"] = json.RawMessage(`"form"`)
		}
	case "sampling/createMessage":
		if c.sampling && validSamplingQuestion(raw, fields) {
			check = validSamplingAnswer
		}
	}
	if check == nil {
		return nil, nil, errLegacyOperation
	}
	data, err := json.Marshal(fields)
	return data, check, err
}

func validRootsAnswer(raw json.RawMessage) bool {
	var answer mcp.ListRootsResult
	if json.Unmarshal(raw, &answer) != nil || answer.Roots == nil {
		return false
	}
	for _, root := range answer.Roots {
		if root == nil || !strings.HasPrefix(root.URI, "file://") {
			return false
		}
	}
	return true
}

func basicSample(content mcp.Content) bool {
	switch content.(type) {
	case *mcp.TextContent, *mcp.ImageContent, *mcp.AudioContent:
		return true
	default:
		return false
	}
}

func validSamplingQuestion(raw json.RawMessage, fields map[string]json.RawMessage) bool {
	var p mcp.CreateMessageParams
	if fields["tools"] != nil || fields["toolChoice"] != nil || json.Unmarshal(raw, &p) != nil ||
		p.MaxTokens <= 0 || len(p.Messages) == 0 || (p.IncludeContext != "" && p.IncludeContext != "none") {
		return false
	}
	for _, msg := range p.Messages {
		if msg == nil || !basicSample(msg.Content) || (msg.Role != "user" && msg.Role != "assistant") {
			return false
		}
	}
	return true
}

func validSamplingAnswer(raw json.RawMessage) bool {
	var result mcp.CreateMessageResult
	return json.Unmarshal(raw, &result) == nil && result.Model != "" && basicSample(result.Content) && (result.Role == "assistant" || result.Role == "user")
}

// Form constraints and answers are validated as float64 but forwarded
// as raw JSON. Require both representations to denote the same numbers.
func exactFormNumbers(raw json.RawMessage) bool {
	var decoded any
	return json.Unmarshal(raw, &decoded) == nil && exactLegacyNumbers(raw, decoded)
}

// Admit flat form schemas only. Limit the schema vocabulary before Resolve
// so the gateway never walks recursive references or loads external schemas.
func formAnswerCheck(fields map[string]json.RawMessage) func(json.RawMessage) bool {
	var message string
	if fields["mode"] != nil && string(fields["mode"]) != `"form"` || fields["url"] != nil || fields["elicitationId"] != nil ||
		json.Unmarshal(fields["message"], &message) != nil || message == "" {
		return nil
	}
	raw := fields["requestedSchema"]
	var schema map[string]json.RawMessage
	if json.Unmarshal(raw, &schema) != nil || string(schema["type"]) != `"object"` {
		return nil
	}
	for name := range schema {
		switch name {
		case "type", "properties", "required", "title", "description", "$schema":
		case "additionalProperties":
			if string(schema[name]) != "false" {
				return nil
			}
		default:
			return nil
		}
	}
	var props map[string]map[string]json.RawMessage
	if json.Unmarshal(schema["properties"], &props) != nil || props == nil {
		return nil
	}
	for _, prop := range props {
		switch string(prop["type"]) {
		case `"string"`, `"number"`, `"integer"`, `"boolean"`:
		default:
			return nil
		}
		for name := range prop {
			switch name {
			case "type", "title", "description", "default", "enum", "enumNames", "minLength", "maxLength", "format", "minimum", "maximum":
			default:
				return nil
			}
		}
	}
	var spec jsonschema.Schema
	if !exactFormNumbers(raw) || json.Unmarshal(raw, &spec) != nil {
		return nil
	}
	resolved, err := spec.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		return nil
	}
	return func(raw json.RawMessage) bool {
		var result mcp.ElicitResult
		if !exactFormNumbers(raw) || json.Unmarshal(raw, &result) != nil {
			return false
		}
		switch result.Action {
		case "cancel", "decline":
			return result.Content == nil
		case "accept":
			for k := range result.Content {
				if props[k] == nil {
					return false
				}
			}
			if result.Content == nil {
				result.Content = map[string]any{}
			}
			return resolved.Validate(result.Content) == nil
		default:
			return false
		}
	}
}
