// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"

	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// responsesChatTools records tools whose Chat Completions representation differs from Responses.
type responsesChatTools map[string]responsesChatTool

type responsesChatTool struct {
	name, namespace string
	custom          bool
}

var invalidChatToolNameChar = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func namespacedChatToolName(namespace, name string) string {
	const maxLength = 64
	qualified := strings.TrimSuffix(namespace, "__") + "__" + name
	if len(qualified) <= maxLength && !invalidChatToolNameChar.MatchString(qualified) {
		return qualified
	}
	// Keep aliases stable when replaying a call without its original tool definition.
	prefix := invalidChatToolNameChar.ReplaceAllString(qualified, "_")
	hash := sha256.Sum256([]byte(namespace + "\x00" + name))
	suffix := fmt.Sprintf("_%x", hash[:8])
	return prefix[:min(len(prefix), maxLength-len(suffix))] + suffix
}

func (translated responsesChatTools) convert(tools []openai.ResponseToolUnion) ([]openai.Tool, error) {
	var result []openai.Tool
	seen := make(map[string]bool, len(tools))
	add := func(fn *openai.FunctionDefinition, original responsesChatTool) error {
		if seen[fn.Name] {
			return fmt.Errorf("%w: duplicate translated tool name %q", internalapi.ErrInvalidRequestBody, fn.Name)
		}
		seen[fn.Name] = true
		if original != (responsesChatTool{}) {
			translated[fn.Name] = original
		}
		result = append(result, openai.Tool{Type: openai.ToolTypeFunction, Function: fn})
		return nil
	}
	for i := range tools {
		tool := &tools[i]
		switch {
		case tool.OfFunction != nil:
			fn, err := responsesChatFunction(tool.OfFunction)
			if err != nil {
				return nil, err
			}
			if err := add(fn, responsesChatTool{}); err != nil {
				return nil, err
			}
		case tool.OfCustom != nil:
			custom := tool.OfCustom
			if custom.Name == "" {
				return nil, fmt.Errorf("%w: a custom tool must have a name", internalapi.ErrInvalidRequestBody)
			}
			description := custom.Description
			if grammar := custom.Format.OfGrammar; grammar != nil {
				description += fmt.Sprintf("\nThe input must match this %s grammar:\n%s", grammar.Syntax, grammar.Definition)
			}
			fn := &openai.FunctionDefinition{
				Name: custom.Name, Description: description, Strict: true,
				Parameters: map[string]any{
					"type":                 "object",
					"properties":           map[string]any{"input": map[string]any{"type": "string"}},
					"required":             []any{"input"},
					"additionalProperties": false,
				},
			}
			if err := add(fn, responsesChatTool{name: custom.Name, custom: true}); err != nil {
				return nil, err
			}
		case tool.OfNamespace != nil:
			ns := tool.OfNamespace
			if ns.Name == "" {
				return nil, fmt.Errorf("%w: a namespace must have a name", internalapi.ErrInvalidRequestBody)
			}
			for _, member := range ns.Tools {
				fn := member.OfFunction
				if fn == nil || (fn.Type != "" && fn.Type != "function") || fn.Name == "" || ptr.Deref(fn.DeferLoading, false) {
					return nil, fmt.Errorf("%w: namespace %q must contain eager function tools", internalapi.ErrInvalidRequestBody, ns.Name)
				}
				if fn.Type == "" {
					fn.Type = "function"
				}
				name := namespacedChatToolName(ns.Name, fn.Name)
				parameters, ok := fn.Parameters.(map[string]any)
				if fn.Parameters != nil && !ok {
					return nil, fmt.Errorf("%w: parameters for tool %q must be an object", internalapi.ErrInvalidRequestBody, name)
				}
				description := fn.Description
				if ns.Description != "" {
					description = ns.Description + "\n" + description
				}
				converted, err := responsesChatFunction(&openai.FunctionToolParam{
					Name: name, Description: description, Parameters: parameters, Strict: fn.Strict,
				})
				if err != nil {
					return nil, err
				}
				if err := add(converted, responsesChatTool{name: fn.Name, namespace: ns.Name}); err != nil {
					return nil, err
				}
			}
		default:
			return nil, fmt.Errorf("%w: hosted tools and tool search are not supported by Chat Completion backends", internalapi.ErrInvalidRequestBody)
		}
	}
	return result, nil
}

func responsesChatFunction(tool *openai.FunctionToolParam) (*openai.FunctionDefinition, error) {
	parameters, strict, err := responsesFunctionParameters(tool)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid function parameters: %w", internalapi.ErrInvalidRequestBody, err)
	}
	return &openai.FunctionDefinition{
		Name: tool.Name, Description: tool.Description, Parameters: parameters, Strict: strict,
	}, nil
}

type customChatToolArguments struct {
	Input *string `json:"input"`
}

func withoutOmittedResponsesItems(items []openai.ResponseOutputItemUnion) []openai.ResponseOutputItemUnion {
	output := items[:0]
	for i := range items {
		if items[i] != (openai.ResponseOutputItemUnion{}) {
			output = append(output, items[i])
		}
	}
	return output
}

func (translated responsesChatTools) restore(call *openai.ResponseFunctionToolCall) (openai.ResponseOutputItemUnion, error) {
	tool := translated[call.Name]
	if !tool.custom {
		if tool.namespace != "" {
			call.Name, call.Namespace = tool.name, tool.namespace
		}
		return openai.ResponseOutputItemUnion{OfFunctionCall: call}, nil
	}
	custom := &openai.ResponseCustomToolCall{ID: call.ID, CallID: call.CallID, Name: tool.name, Type: "custom_tool_call"}
	if call.Status == "in_progress" {
		return openai.ResponseOutputItemUnion{OfCustomToolCall: custom}, nil
	}
	if call.Status != "completed" {
		// Custom calls have no incomplete status. Omit partial input so clients can't execute it.
		return openai.ResponseOutputItemUnion{}, nil
	}
	var args customChatToolArguments
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || args.Input == nil {
		return openai.ResponseOutputItemUnion{}, fmt.Errorf("custom tool %q arguments must contain a string input", tool.name)
	}
	custom.Input = *args.Input
	return openai.ResponseOutputItemUnion{OfCustomToolCall: custom}, nil
}

func failResponsesCustomToolCall(resp *openai.Response, err error) {
	resp.Status = "failed"
	resp.Error = openai.ResponseError{Code: "server_error", Message: err.Error()}
	resp.Output = []openai.ResponseOutputItemUnion{}
}
