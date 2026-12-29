// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"bytes"
	"encoding/csv"
	"encoding/json" //nolint: depguard // the fixtures compare re-marshaled JSON, which needs sorted keys.
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go"
	openaisdk "github.com/openai/openai-go/v3"

	"github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	openaischema "github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

// These paths select each JSON union arm, not merely each Go field.
var inventoryArms = map[string]map[string]string{
	"anthropic_messages": {
		"system": `"system prompt"`, "system[]": `[{"type":"text","text":"system prompt"}]`,
		"system[].cache_control":                                        `[{"type":"text","text":"system prompt","cache_control":{"type":"ephemeral"}}]`,
		"messages[].content[].type=text":                                `[{"role":"user","content":[{"type":"text","text":"x"}]}]`,
		"messages[].content[].type=image":                               `[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]`,
		"messages[].content[].type=document":                            `[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"}}]}]`,
		"messages[].content[].type=document.source.type=base64":         `[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"AA=="}}]}]`,
		"messages[].content[].type=document.source.type=url":            `[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"https://example.invalid/a.pdf"}}]}]`,
		"messages[].content[].type=document.source.type=text":           `[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"}}]}]`,
		"messages[].content[].type=tool_use":                            `[{"role":"assistant","content":[{"type":"tool_use","id":"i","name":"f","input":{}}]}]`,
		"messages[].content[].type=tool_result":                         `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":"x"}]}]`,
		"messages[].content[].type=tool_result.content[].type=text":     `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":[{"type":"text","text":"x"}]}]}]`,
		"messages[].content[].type=tool_result.content[].type=image":    `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]}]`,
		"messages[].content[].type=tool_result.content[].type=document": `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"}}]}]}]`,
		"messages[].content[].type=thinking":                            `[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"x"}]}]`,
		"messages[].content[].type=redacted_thinking":                   `[{"role":"assistant","content":[{"type":"redacted_thinking","data":"x"}]}]`,
		"messages[].content[].type=server_tool_use":                     `[{"role":"assistant","content":[{"type":"server_tool_use","id":"i","name":"web_search","input":{}}]}]`,
		"messages[].content[].type=web_search_tool_result":              `[{"role":"user","content":[{"type":"web_search_tool_result","tool_use_id":"i","content":[]}]}]`,
		"messages[].content[].type=search_result":                       `[{"role":"user","content":[{"type":"search_result","source":"x","title":"x","content":[]}]}]`,
		"tools[].type=custom":                                           `[{"type":"custom","name":"f","input_schema":{"type":"object"}}]`,
		"tools[].type=function":                                         `[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`,
		"tools[].type=web_search_20250305":                              `[{"type":"web_search_20250305","name":"web_search"}]`,
		"tools[].type=web_search_20260209":                              `[{"type":"web_search_20260209","name":"web_search"}]`,
		"tools[].type=web_search_20260318":                              `[{"type":"web_search_20260318","name":"web_search"}]`,
		"tools[].type=code_execution_20250522":                          `[{"type":"code_execution_20250522","name":"code_execution"}]`,
		"tools[].type=code_execution_20250825":                          `[{"type":"code_execution_20250825","name":"code_execution"}]`,
		"tools[].type=code_execution_20260120":                          `[{"type":"code_execution_20260120","name":"code_execution"}]`,
		"tools[].type=code_execution_20260521":                          `[{"type":"code_execution_20260521","name":"code_execution"}]`,
		"tools[].type=bash_20250124":                                    `[{"type":"bash_20250124","name":"bash"}]`,
		"tools[].type=text_editor_20250124":                             `[{"type":"text_editor_20250124","name":"text_editor"}]`,
		"tools[].type=text_editor_20250429":                             `[{"type":"text_editor_20250429","name":"text_editor"}]`,
		"tools[].type=text_editor_20250728":                             `[{"type":"text_editor_20250728","name":"text_editor"}]`,
		"tools[].type=computer_20250124":                                `[{"type":"computer_20250124","name":"computer","display_width_px":1,"display_height_px":1}]`,
		"tools[].type=web_fetch_20250910":                               `[{"type":"web_fetch_20250910","name":"web_fetch"}]`,
		"tools[].type=web_fetch_20260209":                               `[{"type":"web_fetch_20260209","name":"web_fetch"}]`,
		"tools[].type=web_fetch_20260309":                               `[{"type":"web_fetch_20260309","name":"web_fetch"}]`,
		"tools[].type=web_fetch_20260318":                               `[{"type":"web_fetch_20260318","name":"web_fetch"}]`,
		"tools[].strict":                                                `[{"name":"f","input_schema":{"type":"object"},"strict":true}]`,
		"tools[].cache_control":                                         `[{"name":"f","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}]`,
		"tool_choice.type=auto":                                         `{"type":"auto"}`, "tool_choice.type=any": `{"type":"any"}`,
		"tool_choice.type=tool": `{"type":"tool","name":"f"}`, "tool_choice.type=none": `{"type":"none"}`,
		"thinking.type=enabled": `{"type":"enabled","budget_tokens":1}`, "thinking.type=disabled": `{"type":"disabled"}`,
		"thinking.type=adaptive": `{"type":"adaptive"}`, "thinking.type=between_tools": `{"type":"between_tools"}`,
		"output_config.format.type=json_schema": `{"format":{"type":"json_schema","schema":{"type":"object"}}}`,
		"metadata.user_id":                      `{"user_id":"u"}`, "cache_control": `{"type":"ephemeral"}`,
		"messages[].content[].cache_control": `[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]`,

		// The SDK sampler builds these arms without their own fields, so no coverage row would match the dropped arm.
		"messages[].content[].type=text_editor_code_execution_tool_result":    `[{"role":"user","content":[{"type":"text_editor_code_execution_tool_result","tool_use_id":"i","content":{"type":"text_editor_code_execution_view_result","content":"x","file_type":"text"}}]}]`,
		"messages[].content[].type=tool_result.content[].type=browser_state":  `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":[{"type":"browser_state","tabs":[{"url":"https://example.invalid"}],"state_changes":[{"type":"x"}]}]}]}]`,
		"messages[].content[].type=tool_result.content[].type=tool_reference": `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":[{"type":"tool_reference","tool_name":"f"}]}]}]`,
		"tools[].type=browser_toolset_20260801":                               `[{"type":"browser_toolset_20260801","name":"browser"}]`,
		"tools[].type=computer_toolset_20260801":                              `[{"type":"computer_toolset_20260801","name":"computer"}]`,
	},
	"openai_chat": {
		"messages[].role=user": `[{"role":"user","content":"x"}]`, "messages[].role=assistant": `[{"role":"assistant","content":"x"}]`,
		"messages[].role=system": `[{"role":"system","content":"x"}]`, "messages[].role=developer": `[{"role":"developer","content":"x"}]`,
		"messages[].role=tool":                                                       `[{"role":"tool","tool_call_id":"i","content":"x"}]`,
		"messages[].content[].type=text":                                             `[{"role":"user","content":[{"type":"text","text":"x"}]}]`,
		"messages[].content[].type=image_url":                                        `[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]`,
		"messages[].content[].type=image_url.image_url.url":                          `[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/a.png"}}]}]`,
		"messages[].content[].type=input_audio":                                      `[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}]}]`,
		"messages[].content[].type=file":                                             `[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,JVBERi0xLjQ=","filename":"x"}}]}]`,
		"messages[].role=assistant.content[].type=image_url":                         `[{"role":"assistant","content":[{"type":"text","text":"x"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]`,
		"messages[].role=assistant.content[].type=redacted_thinking":                 `[{"role":"assistant","content":[{"type":"redacted_thinking","redactedContent":"YWJj"}]}]`,
		"messages[].role=assistant.content[].type=redacted_thinking.redactedContent": `[{"role":"assistant","content":[{"type":"redacted_thinking","redactedContent":"opaque!"}]}]`,
		"messages[].role=assistant.thinking_blocks[].type=redacted_thinking.data":    `[{"role":"assistant","content":"ok","thinking_blocks":[{"type":"redacted_thinking","data":"opaque!"}]}]`,
		"messages[].content[].type=file.file.file_id":                                `[{"role":"user","content":[{"type":"file","file":{"file_id":"file-abc123"}}]}]`,
		"tools[].type=image_generation":                                              `[{"type":"image_generation"}]`,
		"tools[].type=google_search":                                                 `[{"type":"google_search"}]`,
		"tools[].type=enterprise_search":                                             `[{"type":"enterprise_search"}]`,
		"tools[].type=web_search_20260209":                                           `[{"type":"web_search_20260209","name":"web_search"}]`,
		"tools[].type=function":                                                      `[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`,
		"tools[].function.strict":                                                    `[{"type":"function","function":{"name":"f","parameters":{"type":"object"},"strict":true}}]`,
		"tool_choice=auto":                                                           `"auto"`, "tool_choice=none": `"none"`, "tool_choice=required": `"required"`,
		"tool_choice=function": `{"type":"function","function":{"name":"f"}}`,
		"response_format=text": `{"type":"text"}`, "response_format=json_object": `{"type":"json_object"}`,
		"response_format=json_schema": `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object"}}}`,
		"stream_options":              `{"include_usage":true}`, "modalities": `["text","audio"]`,
		"audio": `{"voice":"alloy","format":"wav"}`, "prediction": `{"type":"content","content":"x"}`,
		"user": `"u"`, "metadata": `{"k":"v"}`, "store": `true`, "service_tier": `"default"`,
		"parallel_tool_calls": `false`, "logit_bias": `{"1":1}`, "logprobs": `true`, "top_logprobs": `1`,
		"n": `1`, "seed": `1`, "stop": `["x"]`, "reasoning_effort": `"low"`, "web_search_options": `{"search_context_size":"low"}`,
	},
}

// sdkLeafPaths walks JSON-tagged SDK request fields, including every union arm.
func sdkLeafPaths(root reflect.Type) []string {
	paths := make(map[string]struct{})
	collectSDKLeaves(root, "", make(map[reflect.Type]bool), paths)
	normalizedPaths := make(map[string]struct{}, len(paths))
	for path := range paths {
		if root == reflect.TypeOf(openaisdk.ChatCompletionNewParams{}) && strings.HasPrefix(path, "tool_choice.type=") {
			selector := strings.TrimPrefix(path, "tool_choice.type=")
			switch {
			case selector == "auto" || selector == "none" || selector == "required":
				path = "tool_choice=" + selector
			case selector == "function":
				path = "tool_choice=function"
			case strings.HasPrefix(selector, "function."):
				path = "tool_choice" + strings.TrimPrefix(selector, "function")
			}
		}
		// The SDK names the plain tool arm "tool"; on the wire it is the optional type "custom".
		if rest, ok := strings.CutPrefix(path, "tools[].type=tool"); ok && (rest == "" || strings.HasPrefix(rest, ".")) {
			path = "tools[].type=custom" + rest
		}
		if strings.HasPrefix(path, "audio.voice.type=") {
			if strings.Contains(path, ".id") {
				path = "audio.voice.id"
			} else {
				path = "audio.voice"
			}
		}
		normalizedPaths[path] = struct{}{}
	}
	result := make([]string, 0, len(normalizedPaths))
	for path := range normalizedPaths {
		result = append(result, path)
	}
	sort.Strings(result)
	return result
}

func collectSDKLeaves(t reflect.Type, prefix string, stack map[reflect.Type]bool, paths map[string]struct{}) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
			prefix += "[]"
		}
		t = t.Elem()
	}
	if isSDKScalar(t.Kind()) || t.Kind() == reflect.Map || t.Kind() == reflect.Interface {
		if prefix != "" {
			paths[prefix] = struct{}{}
		}
		return
	}
	if t.Kind() != reflect.Struct || stack[t] {
		return
	}
	stack[t] = true
	defer delete(stack, t)
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if strings.Contains(options, "inline") {
			armType := field.Type
			for armType.Kind() == reflect.Pointer {
				armType = armType.Elem()
			}
			selectorName, arm := sdkDefaultSelector(armType)
			if arm == "" {
				arm = sdkInlineArm(field.Name)
				selectorName = "type"
			}
			armPrefix := prefix
			if arm != "" {
				armPrefix += "." + selectorName + "=" + arm
				paths[armPrefix] = struct{}{}
			}
			collectSDKLeavesExcept(armType, armPrefix, stack, paths, strings.ToUpper(selectorName[:1])+selectorName[1:])
			continue
		}
		if name == "" {
			if field.Name == "Value" {
				collectSDKLeaves(field.Type, prefix, stack, paths)
			}
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		collectSDKLeaves(field.Type, path, stack, paths)
	}
}

func collectSDKLeavesExcept(t reflect.Type, prefix string, stack map[reflect.Type]bool, paths map[string]struct{}, skip string) {
	if t.Kind() != reflect.Struct || stack[t] {
		return
	}
	stack[t] = true
	defer delete(stack, t)
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() || field.Name == skip {
			continue
		}
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if strings.Contains(options, "inline") {
			collectSDKLeaves(field.Type, prefix, stack, paths)
			continue
		}
		if name == "" {
			continue
		}
		path := prefix + "." + name
		collectSDKLeaves(field.Type, path, stack, paths)
	}
}

func sdkDefaultSelector(t reflect.Type) (string, string) {
	if t.Kind() != reflect.Struct {
		return "", ""
	}
	for _, name := range []string{"Type", "Role"} {
		if field, ok := t.FieldByName(name); ok {
			if value := field.Tag.Get("default"); value != "" {
				jsonName := strings.Split(field.Tag.Get("json"), ",")[0]
				return jsonName, value
			}
		}
	}
	return "", ""
}

func sdkInlineArm(name string) string {
	name = strings.TrimPrefix(name, "Of")
	var result strings.Builder
	for i, r := range name {
		if i > 0 && r >= 'A' && r <= 'Z' {
			result.WriteByte('_')
		}
		result.WriteRune(r)
	}
	return strings.ToLower(result.String())
}

func isSDKScalar(kind reflect.Kind) bool {
	switch kind {
	case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}

type (
	requestFixture struct{ leaf, raw, decodeError string }
	summaryKey     struct{ translator, outcome string }
)

func inventoryFixtures() map[string][]requestFixture {
	sets := map[string][]requestFixture{"anthropic_messages": {}, "openai_chat": {}}
	for _, item := range []struct {
		name string
		typ  reflect.Type
	}{
		{"anthropic_messages", reflect.TypeOf(anthropicsdk.MessageNewParams{})},
		{"openai_chat", reflect.TypeOf(openaisdk.ChatCompletionNewParams{})},
	} {
		seen := make(map[string]bool)
		leaves := append(sdkLeafPaths(item.typ), inventoryArmPaths(item.name)...)
		sort.Strings(leaves)
		for _, leaf := range leaves {
			if seen[leaf] {
				continue
			}
			seen[leaf] = true
			raw, err := buildSDKFixture(item.typ, leaf)
			if arm, ok := inventoryArms[item.name][leaf]; ok {
				raw, err = buildArmFixture(item.name, leaf, arm)
			} else if inner, ok := strings.CutPrefix(leaf, nestedToolResultPrefix); ok && item.name == "anthropic_messages" {
				raw, err = buildNestedToolResultFixture(item.typ, inner)
			}
			if err != nil {
				sets[item.name] = append(sets[item.name], requestFixture{leaf: leaf, decodeError: "fixture construction: " + err.Error()})
				continue
			}
			sets[item.name] = append(sets[item.name], requestFixture{leaf: leaf, raw: raw})
		}
	}
	return sets
}

const nestedToolResultPrefix = "messages[].content[].type=tool_result.content[]."

// The SDK sampler places nested tool_result union fields on the outer block.
func buildNestedToolResultFixture(requestType reflect.Type, inner string) (string, error) {
	topLeaf := "messages[].content[]." + inner
	var raw string
	var err error
	if arm, ok := inventoryArms["anthropic_messages"][topLeaf]; ok {
		raw, err = buildArmFixture("anthropic_messages", topLeaf, arm)
	} else {
		raw, err = buildSDKFixture(requestType, topLeaf)
	}
	if err != nil {
		return "", err
	}
	var root map[string]any
	if err = json.Unmarshal([]byte(raw), &root); err != nil {
		return "", err
	}
	messages, _ := root["messages"].([]any)
	var blocks []any
	for _, message := range messages {
		if m, ok := message.(map[string]any); ok && m["role"] == "user" {
			if content, ok := m["content"].([]any); ok {
				blocks = append(blocks, content...)
			}
		}
	}
	if len(blocks) == 0 {
		return "", fmt.Errorf("no user content block for %s", topLeaf)
	}
	root["messages"] = []any{
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "i", "name": "f", "input": map[string]any{}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "i", "content": blocks}}},
	}
	encoded, err := json.Marshal(root)
	return string(encoded), err
}

func inventoryArmPaths(schema string) []string {
	paths := make([]string, 0, len(inventoryArms[schema]))
	for leaf := range inventoryArms[schema] {
		paths = append(paths, leaf)
	}
	return paths
}

func buildArmFixture(schema, leaf, arm string) (string, error) {
	root := map[string]any{"model": "model", "max_tokens": 1, "messages": []any{map[string]any{"role": "user", "content": "x"}}}
	var value any
	if err := json.Unmarshal([]byte(arm), &value); err != nil {
		return "", err
	}
	field := strings.TrimSuffix(strings.Split(strings.Split(leaf, "=")[0], ".")[0], "[]")
	root[field] = value
	if strings.HasPrefix(leaf, "tool_choice") || leaf == "parallel_tool_calls" {
		if schema == "anthropic_messages" {
			root["tools"] = []any{map[string]any{"name": "f", "input_schema": map[string]any{"type": "object"}}}
		} else {
			root["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "f", "parameters": map[string]any{"type": "object"}}}}
		}
	}
	if strings.Contains(leaf, "tool_result") {
		messages, ok := root["messages"].([]any)
		if ok {
			root["messages"] = append([]any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "i", "name": "f", "input": map[string]any{}}}}}, messages...)
		}
	}
	encoded, err := json.Marshal(root)
	return string(encoded), err
}

func buildSDKFixture(requestType reflect.Type, leaf string) (string, error) {
	value, err := sampleSDKJSON(requestType, leaf, "", 0, reflect.StructTag(""))
	if err != nil {
		return "", err
	}
	root, ok := value.(map[string]any)
	if !ok {
		return "", fmt.Errorf("request root is %T, not an object", value)
	}
	if requestType == reflect.TypeOf(anthropicsdk.MessageNewParams{}) {
		normalizeAnthropicFixture(root, leaf)
	}
	if strings.Contains(leaf, "response_format") && strings.Contains(leaf, "json_schema") {
		if format, ok := root["response_format"].(map[string]any); ok {
			if schema, ok := format["json_schema"].(map[string]any); ok {
				schema["schema"] = map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}}, "required": []any{"answer"}, "additionalProperties": false}
			}
		}
	}
	switch {
	case strings.HasPrefix(leaf, "tool_choice.function"):
		name := "f"
		if leaf == "tool_choice.function.name" {
			name = "g"
		}
		root["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": name}}
		root["tools"] = []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "f", "parameters": map[string]any{"type": "object"}}},
			map[string]any{"type": "function", "function": map[string]any{"name": "g", "parameters": map[string]any{"type": "object"}}},
		}
	case strings.HasPrefix(leaf, "function_call"):
		root["functions"] = []any{map[string]any{"name": "f", "parameters": map[string]any{"type": "object"}}}
	case strings.HasPrefix(leaf, "tool_choice"):
		if requestType == reflect.TypeOf(anthropicsdk.MessageNewParams{}) {
			root["tools"] = []any{map[string]any{"name": "f", "input_schema": map[string]any{"type": "object"}}}
		} else {
			root["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "f", "parameters": map[string]any{"type": "object"}}}}
		}
	}
	populateFixtureLeaf(root, strings.Split(leaf, "."))
	if requestType == reflect.TypeOf(anthropicsdk.MessageNewParams{}) {
		normalizeAnthropicFixture(root, leaf)
	} else if strings.HasPrefix(leaf, "messages[].role=") {
		normalizeOpenAIRoleFixture(root, leaf)
	}
	// Added after population so the preceding tool call isn't rewritten into the arm under test.
	if strings.Contains(leaf, "tool_result") {
		messages, _ := root["messages"].([]any)
		root["messages"] = append([]any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "i", "name": "f", "input": map[string]any{}}}}}, messages...)
	}
	encoded, err := json.Marshal(root)
	return string(encoded), err
}

func normalizeOpenAIRoleFixture(root map[string]any, leaf string) {
	messages, _ := root["messages"].([]any)
	if len(messages) == 0 {
		return
	}
	role, _, _ := strings.Cut(strings.TrimPrefix(leaf, "messages[].role="), ".")
	message, ok := messages[0].(map[string]any)
	if !ok {
		return
	}
	message["role"] = role
	switch {
	case strings.Contains(leaf, "content.type=array_of_content_parts"):
		message["content"] = []any{map[string]any{"type": "text", "text": "x"}}
	case strings.Contains(leaf, "content.type=string"):
		message["content"] = "x"
	default:
		if _, isString := message["content"].(string); !isString {
			if _, isArray := message["content"].([]any); !isArray {
				message["content"] = "x"
			}
		}
	}
	switch role {
	case "tool":
		if _, ok := message["tool_call_id"]; !ok {
			message["tool_call_id"] = "i"
		}
		call := map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"type": "function", "id": message["tool_call_id"], "function": map[string]any{"name": "f", "arguments": "{}"}}}}
		messages = []any{map[string]any{"role": "user", "content": "x"}, call, message}
	case "function":
		if _, ok := message["name"]; !ok {
			message["name"] = "f"
		}
		messages = []any{map[string]any{"role": "user", "content": "x"}, message}
	case "assistant":
		messages = []any{map[string]any{"role": "user", "content": "x"}, message}
	default:
		messages = []any{message, map[string]any{"role": "user", "content": "x"}}
	}
	root["messages"] = messages
}

func normalizeAnthropicFixture(root map[string]any, leaf string) {
	if strings.Contains(leaf, "messages[].content[]") {
		if messages, ok := root["messages"].([]any); ok {
			for _, item := range messages {
				message, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if _, ok := message["content"].([]any); !ok {
					message["content"] = []any{map[string]any{"type": "text", "text": "x"}}
				}
			}
		}
	}
	if strings.HasPrefix(leaf, "system[].") || leaf == "system[]" {
		if _, ok := root["system"].([]any); !ok {
			root["system"] = []any{map[string]any{"type": "text", "text": "system prompt"}}
		}
	}
}

func populateFixtureLeaf(value any, parts []string) {
	if len(parts) == 0 {
		return
	}
	if items, ok := value.([]any); ok {
		for _, item := range items {
			populateFixtureLeaf(item, parts)
		}
		return
	}
	object, ok := value.(map[string]any)
	if !ok {
		return
	}
	part := parts[0]
	key, selector, hasSelector := strings.Cut(part, "=")
	array := strings.HasSuffix(key, "[]")
	key = strings.TrimSuffix(key, "[]")
	if hasSelector {
		if key != "type" && len(parts) == 1 {
			object[key] = selector
			return
		}
		if object[key] != selector {
			object[key] = selector
		}
		populateFixtureLeaf(object, parts[1:])
		return
	}
	if array {
		items, _ := object[key].([]any)
		if len(items) == 0 {
			items = []any{newFixtureValue(parts[1:])}
			object[key] = items
		}
		for _, item := range items {
			populateFixtureLeaf(item, parts[1:])
		}
		return
	}
	if len(parts) == 1 {
		if current, exists := object[key]; !exists || current == "x" {
			object[key] = sampleString(key)
		}
		return
	}
	if key == "cache_control" && len(parts) == 2 && parts[1] == "type" {
		object[key] = map[string]any{"type": "ephemeral"}
		return
	}
	if armKey, arm, isArm := strings.Cut(parts[1], "="); isArm && armKey == "type" && len(parts) == 2 {
		if value, ok := shapeArmValues[arm]; ok {
			object[key] = value()
			return
		}
	}
	child, exists := object[key]
	_, isObject := child.(map[string]any)
	_, isArray := child.([]any)
	if !exists || (!isObject && !isArray) {
		child = newFixtureValue(parts[1:])
		if key == "cache_control" {
			// Translators reject a cache_control without its type, which would hide the leaf under test.
			child = map[string]any{"type": "ephemeral"}
		}
		object[key] = child
	}
	populateFixtureLeaf(child, parts[1:])
}

// sampleString keeps string leaves parseable by translators and enum leaves at a value translators carry.
func sampleString(key string) string {
	switch key {
	case "arguments", "input":
		return "{}"
	case "url":
		return "data:image/png;base64,AA=="
	case "effort":
		return "high"
	case "ttl":
		return "1h"
	}
	return "x"
}

func newFixtureValue(parts []string) any {
	if len(parts) == 0 {
		return "x"
	}
	if strings.HasSuffix(parts[0], "[]") {
		return []any{newFixtureValue(parts[1:])}
	}
	return make(map[string]any)
}

func sampleSDKJSON(t reflect.Type, target, current string, depth int, tag reflect.StructTag) (any, error) {
	if depth > 18 {
		return nil, fmt.Errorf("excessive schema depth at %q", current)
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "AA==", nil
		}
		childPath := current + "[]"
		child, err := sampleSDKJSON(t.Elem(), target, childPath, depth+1, reflect.StructTag(""))
		if err != nil {
			return nil, err
		}
		return []any{child}, nil
	case reflect.Map:
		if strings.Contains(current, "schema") {
			return map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}}, "required": []any{"answer"}, "additionalProperties": false}, nil
		}
		return map[string]any{}, nil
	case reflect.Interface:
		if strings.Contains(current, "schema") {
			return map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}}, "required": []any{"answer"}, "additionalProperties": false}, nil
		}
		return map[string]any{}, nil
	case reflect.Bool:
		return true, nil
	case reflect.String:
		if value := tag.Get("default"); value != "" {
			return value, nil
		}
		if strings.Contains(current, "audio.voice") {
			return "alloy", nil
		}
		switch strings.ToLower(current[strings.LastIndex(current, ".")+1:]) {
		case "role":
			return "user", nil
		case "model":
			return "model", nil
		case "voice":
			return "alloy", nil
		case "media_type":
			if strings.Contains(current, "document") {
				return "application/pdf", nil
			}
			return "image/png", nil
		case "arguments", "input":
			return "{}", nil
		case "data":
			return "AA==", nil
		case "file_data":
			return "data:application/pdf;base64,JVBERi0xLjQ=", nil
		case "url":
			return "https://example.invalid/item", nil
		case "format":
			return "wav", nil
		case "type":
			if strings.Contains(current, "cache_control") {
				return "ephemeral", nil
			}
			return "text", nil
		default:
			return "x", nil
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(1), nil
	case reflect.Float32, reflect.Float64:
		return float64(0.5), nil
	case reflect.Struct:
		inlineFields := make([]int, 0)
		for i := range t.NumField() {
			if strings.Contains(t.Field(i).Tag.Get("json"), "inline") && t.Field(i).IsExported() {
				inlineFields = append(inlineFields, i)
			}
		}
		if len(inlineFields) > 0 {
			selected := -1
			fallback := -1
			for _, i := range inlineFields {
				field := t.Field(i)
				armType := field.Type
				for armType.Kind() == reflect.Pointer {
					armType = armType.Elem()
				}
				selectorName, arm := sdkDefaultSelector(armType)
				if arm == "" {
					selectorName, arm = "type", sdkInlineArm(field.Name)
				}
				marker := "." + selectorName + "=" + arm
				if strings.Contains(target, marker) {
					selected = i
					break
				}
				branch := field.Type
				for branch.Kind() == reflect.Pointer {
					branch = branch.Elem()
				}
				if strings.HasPrefix(target, current+"[]") && (branch.Kind() == reflect.Slice || branch.Kind() == reflect.Array) {
					selected = i
					break
				}
				if fallback == -1 || field.Name == "OfUser" || field.Name == "OfText" {
					fallback = i
				}
			}
			if selected == -1 {
				selected = fallback
			}
			if selected < 0 {
				return nil, fmt.Errorf("no union arm at %q", current)
			}
			field := t.Field(selected)
			armType := field.Type
			for armType.Kind() == reflect.Pointer {
				armType = armType.Elem()
			}
			selectorName, arm := sdkDefaultSelector(armType)
			if arm == "" {
				selectorName, arm = "type", sdkInlineArm(field.Name)
			}
			return sampleSDKJSON(armType, target, current+"."+selectorName+"="+arm, depth+1, reflect.StructTag(""))
		}
		if t.NumField() == 0 {
			return map[string]any{}, nil
		}
		out := make(map[string]any)
		for i := range t.NumField() {
			field := t.Field(i)
			if !field.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "-" {
				continue
			}
			if name == "" {
				if field.Name == "Value" {
					value, err := sampleSDKJSON(field.Type, target, current, depth+1, field.Tag)
					if err != nil {
						return nil, err
					}
					return value, nil
				}
				continue
			}
			if field.Name == "Type" || field.Name == "Role" {
				value := field.Tag.Get("default")
				if value == "" {
					value = selectorValue(current, strings.ToLower(field.Name))
				}
				if value != "" {
					out[name] = value
					continue
				}
			}
			childPath := name
			if current != "" {
				childPath = current + "." + name
			}
			include := strings.Contains(field.Tag.Get("api"), "required") || field.Tag.Get("default") != "" || pathContains(target, childPath)
			if !include {
				continue
			}
			child, err := sampleSDKJSON(field.Type, target, childPath, depth+1, field.Tag)
			if err != nil {
				return nil, err
			}
			out[name] = child
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported SDK kind %s at %q", t.Kind(), current)
	}
}

func selectorValue(current, key string) string {
	marker := "." + key + "="
	index := strings.LastIndex(current, marker)
	if index < 0 {
		return ""
	}
	value := current[index+len(marker):]
	if end := strings.IndexByte(value, '.'); end >= 0 {
		value = value[:end]
	}
	return value
}

func pathContains(target, fieldPath string) bool {
	return target == fieldPath || strings.HasPrefix(target, fieldPath+".") || strings.HasPrefix(target, fieldPath+"[]")
}

func setTopLevel(base, name, value string) string {
	var m map[string]json.RawMessage
	_ = json.Unmarshal([]byte(base), &m)
	m[name] = json.RawMessage(value)
	b, _ := json.Marshal(m)
	return string(b)
}

const refusedOutcome = "error:refused:"

// weakenedRows are forwarded without the guarantee their row reports, so the translated request still changes.
var weakenedRows = map[coverageRowKey]bool{
	{coverageKey{"messages", filterapi.APISchemaOpenAI}, "output_config.format"}: true,
}

type coverageRowKey struct {
	key  coverageKey
	path string
}

func TestTranslatorFieldCoverageGuard(t *testing.T) {
	fixtures := inventoryFixtures()
	outDir := os.Getenv("UPDATE_TRANSLATOR_FIELD_COVERAGE_INVENTORY")
	regenerate := outDir != ""
	output := io.Discard
	var err error
	if regenerate {
		if err = os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
		file, createErr := os.Create(filepath.Join(outDir, "coverage-inventory.tsv"))
		if createErr != nil {
			t.Fatal(createErr)
		}
		defer file.Close()
		output = file
	}
	w := csv.NewWriter(output)
	w.Comma = '\t'
	if regenerate {
		_ = w.Write([]string{"input_schema", "leaf", "translator", "model", "outcome", "table_row"})
	}
	var guardFailures []string

	counts := map[summaryKey]int{}
	leafCounts := make(map[string]int, len(fixtures))
	for _, input := range []string{"anthropic_messages", "openai_chat"} {
		list := fixtures[input]
		seen := map[string]bool{}
		for _, fixture := range list {
			seen[fixture.leaf] = true
		}
		leafCounts[input] = len(seen)
		requestType := reflect.TypeOf(anthropicsdk.MessageNewParams{})
		if input == "openai_chat" {
			requestType = reflect.TypeOf(openaisdk.ChatCompletionNewParams{})
		}
		for _, leaf := range sdkLeafPaths(requestType) {
			if !seen[leaf] {
				t.Errorf("SDK leaf %s is missing from %s fixtures", leaf, input)
			}
		}
	}
	var silent []string
	var excludedBase []string
	var fixtureInvalids []string
	var modelDiffs []string
	modelOutcomes := map[string]map[string]string{}
	refusals := map[coverageRowKey][]string{}
	messagesSchemas := []filterapi.VersionedAPISchema{{Name: filterapi.APISchemaAnthropic, Prefix: "v1"}, {Name: filterapi.APISchemaAWSAnthropic, Version: "2023-06-01"}, {Name: filterapi.APISchemaGCPAnthropic, Version: "v1"}, {Name: filterapi.APISchemaOpenAI, Prefix: "v1"}, {Name: filterapi.APISchemaAWSBedrock}}
	chatSchemas := []filterapi.VersionedAPISchema{{Name: filterapi.APISchemaOpenAI, Prefix: "v1"}, {Name: filterapi.APISchemaAWSOpenAI}, {Name: filterapi.APISchemaAWSBedrock}, {Name: filterapi.APISchemaAWSAnthropic, Version: "2023-06-01"}, {Name: filterapi.APISchemaAzureOpenAI, Version: "2024-10-21"}, {Name: filterapi.APISchemaGCPVertexAI}, {Name: filterapi.APISchemaGCPAnthropic, Version: "v1"}}
	table := func(endpoint string, schema filterapi.VersionedAPISchema) map[string]FieldCoverage {
		rows, _ := FieldCoverageFor(endpoint, schema)
		return rows
	}
	pairSeen := map[string]bool{}
	for _, input := range []string{"anthropic_messages", "openai_chat"} {
		list := fixtures[input]
		endpoint, schemas := "messages", messagesSchemas
		if input == "openai_chat" {
			endpoint, schemas = "chat.completions", chatSchemas
		}
		for _, fixture := range list {
			baseline, fixtureInvalid := fixtureBaseline(fixture.raw, fixture.leaf, input)
			if fixtureInvalid != "" {
				fixtureInvalids = append(fixtureInvalids, input+"\t"+fixture.leaf+"\t"+fixtureInvalid)
			}
			decodeError := fixture.decodeError
			if decodeError == "" {
				if input == "anthropic_messages" {
					var parsed anthropic.MessagesRequest
					if err := json.Unmarshal([]byte(fixture.raw), &parsed); err != nil {
						decodeError = err.Error()
					}
				} else {
					var parsed openaischema.ChatCompletionRequest
					if err := json.Unmarshal([]byte(fixture.raw), &parsed); err != nil {
						decodeError = err.Error()
					}
				}
			}
			for _, schema := range schemas {
				name := fmt.Sprint(schema.Name)
				pairSeen[input+"/"+name] = true
				rows := table(endpoint, schema)
				for _, model := range []string{"claude-sonnet-4-5-20250929", "custom-model"} {
					outcome := ""
					switch {
					case fixtureInvalid != "":
						outcome = "fixture-invalid:" + fixtureInvalid
					case decodeError != "":
						outcome = "not-decodable:" + decodeError
					case input == "anthropic_messages":
						tr, selectErr := (MessagesEndpointSpec{}).GetTranslator(schema, "")
						outcome = sweepAnthropic(fixture.raw, baseline, fixture.leaf, model, name, tr, selectErr)
					default:
						tr, selectErr := (ChatCompletionsEndpointSpec{}).GetTranslator(schema, "")
						outcome = sweepOpenAI(fixture.raw, baseline, fixture.leaf, model, name, tr, selectErr)
					}
					before, beforeErr := AssessFieldCoverage(baseline, rows, model, true)
					after, afterErr := AssessFieldCoverage([]byte(fixture.raw), rows, model, true)
					newRejected, newIgnored := []string(nil), []string(nil)
					declared := false
					if beforeErr == nil && afterErr == nil {
						newRejected = newCoveragePaths(after.Rejected, before.Rejected)
						newIgnored = newCoveragePaths(after.Ignored, before.Ignored)
						declared = hasCoveragePathOrAncestor(after.Rejected, fixture.leaf) ||
							hasCoveragePathOrAncestor(after.Ignored, fixture.leaf) ||
							hasCoveragePathOrAncestor(after.Ignored, stripTypeSelectors(fixture.leaf)) ||
							hasCoveragePathOrDescendant(newRejected, fixture.leaf)
					}
					if observation := translatorObservation(outcome); observation != "" {
						for _, path := range uniqueSorted(append(coveragePathAndAncestors(after.Rejected, fixture.leaf), newRejected...)) {
							rowKey := coverageRowKey{coverageKey{endpoint, schema.Name}, path}
							refusals[rowKey] = append(refusals[rowKey], observation)
						}
					}
					// A request the input schema refuses fails at parse time, so it is never a silent drop.
					if strings.HasPrefix(outcome, "fixture-invalid:") {
						guardFailures = append(guardFailures, fmt.Sprintf("%s %s %s: %s", input, name, fixture.leaf, outcome))
					}
					switch {
					case outcome == "unchanged" && !declared:
						guardFailures = append(guardFailures, fmt.Sprintf("%s %s %s: unchanged without Hint/Passthrough coverage", input, name, fixture.leaf))
					case outcome == "changed" && !weakenedRows[coverageRowKey{coverageKey{endpoint, schema.Name}, stripTypeSelectors(fixture.leaf)}] && (hasCoveragePathOrAncestor(append(newRejected, newIgnored...), fixture.leaf) ||
						hasCoveragePathOrAncestor(append(newRejected, newIgnored...), stripTypeSelectors(fixture.leaf))):
						guardFailures = append(guardFailures, fmt.Sprintf("%s %s %s: changed despite unsupported coverage", input, name, fixture.leaf))
					case strings.HasPrefix(outcome, "error:") && !hasCoveragePathOrAncestor(after.Rejected, fixture.leaf) &&
						!hasCoveragePathOrAncestor(after.Rejected, stripTypeSelectors(fixture.leaf)):
						guardFailures = append(guardFailures, fmt.Sprintf("%s %s %s: errored without Content/OutputContract row (%s)", input, name, fixture.leaf, outcome))
					}
					writeInventoryRow(w, input, fixture.leaf, name, model, outcome, rows)
					if strings.HasPrefix(outcome, "excluded-base:") {
						excludedBase = append(excludedBase, name+"\t"+fixture.leaf+"\t"+strings.TrimPrefix(outcome, "excluded-base:"))
					}
					updateSummary(&counts, &silent, &modelOutcomes, input, fixture.leaf, name, model, outcome, rows)
				}
			}
		}
	}
	for input, schemas := range map[string][]filterapi.VersionedAPISchema{"anthropic_messages": messagesSchemas, "openai_chat": chatSchemas} {
		for _, schema := range schemas {
			key := input + "/" + fmt.Sprint(schema.Name)
			if !pairSeen[key] {
				t.Errorf("translator pair %s was not emitted", key)
			}
		}
	}
	for key, rows := range translatorFieldCoverage {
		for path, row := range rows {
			observations := refusals[coverageRowKey{key, path}]
			// structured_outputs is a vLLM field with no SDK fixture; gemini_helper_test.go covers the Vertex refusal.
			// The sweep has no embeddings fixtures; the translator embeddings tests cover these refusals.
			if len(observations) == 0 && (strings.HasPrefix(path, "structured_outputs.") || key.endpoint == "embeddings") {
				continue
			}
			observed := observedRefusal(observations)
			if row.TranslatorRefuses != observed {
				guardFailures = append(guardFailures, fmt.Sprintf("%s %s %s: TranslatorRefuses=%t but the translator refused every fixture=%t (%d fixtures)",
					key.endpoint, key.schema, path, row.TranslatorRefuses, observed, len(refusals[coverageRowKey{key, path}])))
			}
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		t.Fatal(err)
	}
	if len(guardFailures) > 0 {
		t.Errorf("translator field coverage violations (%d):\\n%s", len(guardFailures), strings.Join(uniqueSorted(guardFailures), "\\n"))
	}
	if file := os.Getenv("TRANSLATOR_FIELD_COVERAGE_GROUPS"); file != "" {
		if err := writeCoverageGroups(file, refusals); err != nil {
			t.Fatal(err)
		}
	}
	if !regenerate {
		return
	}
	var md strings.Builder
	md.WriteString("# Translator field coverage inventory\n\nSet `UPDATE_TRANSLATOR_FIELD_COVERAGE_INVENTORY=<output directory>` when running `go test ./internal/endpointspec -run '^TestTranslatorFieldCoverageGuard$' -count=1` to regenerate these files.\n\nCounts include each input leaf × applicable translator × known/unknown model. An unchanged result without Hint/Passthrough coverage is a silent drop.\n")
	for _, input := range []string{"anthropic_messages", "openai_chat"} {
		requestType := reflect.TypeOf(anthropicsdk.MessageNewParams{})
		if input == "openai_chat" {
			requestType = reflect.TypeOf(openaisdk.ChatCompletionNewParams{})
		}
		reflected := len(sdkLeafPaths(requestType))
		reference := map[string]int{"anthropic_messages": 341, "openai_chat": 49}[input]
		fmt.Fprintf(&md, "| %s | %d | %d | %d | %+d |\n", input, leafCounts[input], reflected, reference, reflected-reference)
	}
	md.WriteString("\nThe reference counts (341 Anthropic, 49 OpenAI) are the earlier SDK inventory. This test independently walks every reachable JSON-tagged SDK field and union arm, including deeper nested tool-result, citation, and server-tool schemas; its recursive counts therefore differ. Every recursively discovered leaf is emitted as a probe, and additional explicit fixtures cover source variants and request modes.\n\n## Base fields\n\nRequired model, max_tokens, and message fields are varied where they are leaves and otherwise kept as request scaffolding. Translator-specific unvaryable discriminators are listed below.\n\n## Translator pairs\n\n")
	md.WriteString("- Messages: Anthropic → AWSBedrock, AWSAnthropic, GCPAnthropic, Anthropic, OpenAI.\n")
	md.WriteString("- Chat Completions: OpenAI → AWSBedrock, AWSAnthropic, GCPAnthropic, GCPVertexAI, OpenAI, AzureOpenAI, AWSOpenAI.\n\n| Translator | changed | unchanged | error | not-decodable | fixture-invalid | base-excluded | silent drops |\n|---|---:|---:|---:|---:|---:|---:|---:|\n")
	keys := make([]string, 0)
	for k := range counts {
		keys = append(keys, k.translator)
	}
	sort.Strings(keys)
	keys = unique(keys)
	for _, tr := range keys {
		silentCount := 0
		for _, leaf := range uniqueSorted(silent) {
			if strings.HasPrefix(leaf, tr+"\t") {
				silentCount++
			}
		}
		fmt.Fprintf(&md, "| %s | %d | %d | %d | %d | %d | %d | %d |\n", tr, counts[summaryKey{tr, "changed"}], counts[summaryKey{tr, "unchanged"}], counts[summaryKey{tr, "error"}], counts[summaryKey{tr, "not-decodable"}], counts[summaryKey{tr, "fixture-invalid"}], counts[summaryKey{tr, "excluded-base"}], silentCount)
	}
	md.WriteString("\n## Fixture validity\n\n")
	if len(fixtureInvalids) == 0 {
		md.WriteString("All fixtures contain their declared leaf and produce a distinct normalized baseline.\n")
	} else {
		sort.Strings(fixtureInvalids)
		md.WriteString(strings.Join(unique(fixtureInvalids), "\n") + "\n")
	}
	md.WriteString("\n## Fixture validity\n\n")
	if len(fixtureInvalids) == 0 {
		md.WriteString("All fixtures contain their declared leaf and produce a distinct normalized baseline.\n")
	} else {
		sort.Strings(fixtureInvalids)
		md.WriteString(strings.Join(unique(fixtureInvalids), "\n") + "\n")
	}
	md.WriteString("\n## Excluded base fields\n\n")
	if len(excludedBase) == 0 {
		md.WriteString("None.\n")
	} else {
		sort.Strings(excludedBase)
		md.WriteString(strings.Join(unique(excludedBase), "\n") + "\n")
	}
	md.WriteString("\n## Unchanged leaves without a table row\n\n")
	if len(silent) == 0 {
		md.WriteString("None observed.\n")
	} else {
		sort.Strings(silent)
		md.WriteString(strings.Join(unique(silent), "\n") + "\n")
	}
	for key, outcomes := range modelOutcomes {
		if known, ok := outcomes["claude-sonnet-4-5-20250929"]; ok {
			if unknown, ok := outcomes["custom-model"]; ok && known != unknown {
				modelDiffs = append(modelDiffs, key+": known="+known+", custom-model="+unknown)
			}
		}
	}
	md.WriteString("\n## Top silent-drop groups by translator\n\n")
	groupsByTranslator := map[string]map[string]int{}
	for _, entry := range uniqueSorted(silent) {
		translatorName, leaf, _ := strings.Cut(entry, "\t")
		if translatorName == fmt.Sprint(filterapi.APISchemaAnthropic) || translatorName == fmt.Sprint(filterapi.APISchemaOpenAI) {
			continue
		}
		if groupsByTranslator[translatorName] == nil {
			groupsByTranslator[translatorName] = map[string]int{}
		}
		groupsByTranslator[translatorName][silentDropGroup(leaf)]++
	}
	for _, tr := range keys {
		groups := groupsByTranslator[tr]
		if len(groups) == 0 {
			continue
		}
		type groupCount struct {
			name  string
			count int
		}
		ordered := make([]groupCount, 0, len(groups))
		for name, count := range groups {
			ordered = append(ordered, groupCount{name, count})
		}
		sort.Slice(ordered, func(i, j int) bool {
			if ordered[i].count != ordered[j].count {
				return ordered[i].count > ordered[j].count
			}
			return ordered[i].name < ordered[j].name
		})
		fmt.Fprintf(&md, "### %s\n\n| Leaf prefix | Silent drops |\n|---|---:|\n", tr)
		for i, group := range ordered {
			if i == 20 {
				break
			}
			fmt.Fprintf(&md, "| %s | %d |\n", group.name, group.count)
		}
		md.WriteByte('\n')
	}
	md.WriteString("\n## Known vs unknown model differences\n\n")
	if len(modelDiffs) == 0 {
		md.WriteString("No differing outcomes observed.\n")
	} else {
		sort.Strings(modelDiffs)
		md.WriteString(strings.Join(unique(modelDiffs), "\n") + "\n")
	}
	fmt.Fprintf(&md, "\nRuntime: %s test process; translators are called in-process using endpoint-spec selection and request-body methods.\n", runtime.Version())
	if err := os.WriteFile(filepath.Join(outDir, "coverage-inventory.md"), []byte(md.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sweepAnthropic(raw string, baseline []byte, leaf, model, schema string, tr translator.AnthropicMessagesTranslator, selectErr error) string {
	return sweepTranslator(raw, baseline, leaf, model, "anthropic_messages", schema, selectErr, func(body []byte, request any) ([]byte, []byte, error) {
		req := request.(*anthropic.MessagesRequest)
		headers, out, err := tr.RequestBody(body, req, false)
		return requestPath(headers), out, err
	}, func(body []byte) (any, error) {
		var req anthropic.MessagesRequest
		err := json.Unmarshal(body, &req)
		return &req, err
	})
}

func sweepOpenAI(raw string, baseline []byte, leaf, model, schema string, tr translator.OpenAIChatCompletionTranslator, selectErr error) string {
	return sweepTranslator(raw, baseline, leaf, model, "openai_chat", schema, selectErr, func(body []byte, request any) ([]byte, []byte, error) {
		req := request.(*openaischema.ChatCompletionRequest)
		headers, out, err := tr.RequestBody(body, req, false)
		return requestPath(headers), out, err
	}, func(body []byte) (any, error) {
		var req openaischema.ChatCompletionRequest
		err := json.Unmarshal(body, &req)
		return &req, err
	})
}

func sweepTranslator(raw string, fixtureBaseline []byte, leaf, model, input, schema string, selectErr error, translate func([]byte, any) ([]byte, []byte, error), decode func([]byte) (any, error)) string {
	if selectErr != nil {
		return "error:" + selectErr.Error()
	}
	if input == "anthropic_messages" && schema == fmt.Sprint(filterapi.APISchemaAWSBedrock) && strings.HasSuffix(leaf, "image.source.type=base64") {
		return "excluded-base: AWSBedrock accepts only base64 image sources, so no valid alternate source discriminator exists"
	}
	original := []byte(strings.Replace(raw, `"model":"model"`, `"model":"`+model+`"`, 1))
	if leaf == "model" {
		encodedModel, _ := json.Marshal(model)
		original = []byte(setTopLevel(raw, "model", string(encodedModel)))
	} else {
		fixtureBaseline = []byte(strings.Replace(string(fixtureBaseline), `"model":"model"`, `"model":"`+model+`"`, 1))
	}
	request, err := decode(original)
	if err != nil {
		return "error:" + err.Error()
	}
	path, out, translateErr := translate(original, request)
	basePath, baseOut, err := translateBaseline(fixtureBaseline, translate, decode)
	// A required leaf's baseline can be untranslatable, so the nearest translatable ancestor removal stands in.
	for _, candidate := range ancestorBaselines(raw, leaf, input) {
		if err == nil {
			break
		}
		fixtureBaseline = []byte(strings.Replace(string(candidate), `"model":"model"`, `"model":"`+model+`"`, 1))
		basePath, baseOut, err = translateBaseline(fixtureBaseline, translate, decode)
	}
	if translateErr != nil {
		if err == nil && internalapi.GetUserFacingError(translateErr) != nil {
			return refusedOutcome + translateErr.Error()
		}
		return "error:" + translateErr.Error()
	}
	if err != nil {
		return "error:baseline:" + err.Error()
	}
	if len(out) == 0 {
		out = original
	}
	if len(baseOut) == 0 {
		baseOut = fixtureBaseline
	}
	if bytes.Equal(path, basePath) && bytes.Equal(normalizeJSON(out), normalizeJSON(baseOut)) {
		if value, ok := discriminatorDefaults[input+" "+leaf]; ok && strings.Contains(raw, `"type":"`+value+`"`) {
			return "excluded-base: the discriminator's only arm is its default, so removing it leaves the same request"
		}
		return "unchanged"
	}
	// A dropped arm still differs from its sibling arm, so also compare with the request that omits it.
	if dropped := withoutArm(original, leaf); dropped != nil {
		dropPath, dropOut, dropErr := translateBaseline(dropped, translate, decode)
		if len(dropOut) == 0 {
			dropOut = dropped
		}
		if dropErr == nil && bytes.Equal(path, dropPath) && bytes.Equal(normalizeJSON(out), normalizeJSON(dropOut)) {
			return "unchanged"
		}
	}
	return "changed"
}

// withoutArm removes the union arm a selector leaf names: matching array elements, or the field
// holding that arm.
func withoutArm(raw []byte, leaf string) []byte {
	parts := strings.Split(leaf, ".")
	key, selector, ok := strings.Cut(parts[len(parts)-1], "=")
	if !ok {
		return nil
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil
	}
	dropArm(root, parts[:len(parts)-1], key, selector)
	dropped, err := json.Marshal(root)
	if err != nil || bytes.Equal(normalizeJSON(raw), normalizeJSON(dropped)) {
		return nil
	}
	return dropped
}

func dropArm(value any, parts []string, key, selector string) {
	if items, ok := value.([]any); ok {
		for _, item := range items {
			dropArm(item, parts, key, selector)
		}
		return
	}
	object, ok := value.(map[string]any)
	if !ok {
		return
	}
	if len(parts) == 0 {
		if child := object[key]; child == selector || armDiscriminator(child) == selector {
			delete(object, key)
		}
		return
	}
	if parentKey, parentSelector, hasSelector := strings.Cut(parts[0], "="); hasSelector {
		if object[parentKey] == parentSelector {
			dropArm(object, parts[1:], key, selector)
		}
		return
	}
	name, isArray := strings.CutSuffix(parts[0], "[]")
	items, ok := object[name].([]any)
	if len(parts) > 1 || !isArray || !ok {
		dropArm(object[name], parts[1:], key, selector)
		return
	}
	kept := make([]any, 0, len(items))
	for _, item := range items {
		if element, isObject := item.(map[string]any); !isObject || element[key] != selector {
			kept = append(kept, item)
		}
	}
	object[name] = kept
}

func armDiscriminator(value any) any {
	if object, ok := value.(map[string]any); ok {
		return object["type"]
	}
	return nil
}

func fixtureBaseline(raw, leaf, input string) ([]byte, string) {
	if raw == "" {
		return nil, "empty fixture JSON"
	}
	var root any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return nil, "invalid JSON: " + err.Error()
	}
	if !fixtureLeafPresent(root, strings.Split(leaf, ".")) {
		return nil, "leaf is absent at its declared path"
	}
	// Removing a discriminator or required key can leave an undecodable request.
	invalid := ""
	if baseline, ok := shapeArmBaseline(root, leaf, input); ok {
		return baseline, ""
	}
	for parts := strings.Split(leaf, "."); len(parts) > 0; parts = parts[:len(parts)-1] {
		baseline, reason := fixtureBaselineAt(raw, strings.Join(parts, "."), leaf, input)
		if reason == "" {
			return baseline, ""
		}
		if invalid == "" {
			invalid = reason
		}
	}
	return nil, invalid
}

func translateBaseline(baseline []byte, translate func([]byte, any) ([]byte, []byte, error), decode func([]byte) (any, error)) ([]byte, []byte, error) {
	request, err := decode(baseline)
	if err != nil {
		return nil, nil, err
	}
	return translate(baseline, request)
}

// requestPath returns the outgoing :path, which carries the model on path-addressed backends.
func requestPath(headers []internalapi.Header) []byte {
	for _, h := range headers {
		if h[0] == ":path" {
			return []byte(h[1])
		}
	}
	return nil
}

func ancestorBaselines(raw, leaf, input string) [][]byte {
	var candidates [][]byte
	parts := strings.Split(leaf, ".")
	for end := len(parts) - 1; end > 0; end-- {
		if baseline, reason := fixtureBaselineAt(raw, strings.Join(parts[:end], "."), leaf, input); reason == "" {
			candidates = append(candidates, baseline)
		}
	}
	return candidates
}

func fixtureBaselineAt(raw, path, leaf, input string) ([]byte, string) {
	value, err := removeFixtureField([]byte(raw), path, input)
	if err != nil {
		return nil, "cannot construct baseline: " + err.Error()
	}
	if leaf == "max_tokens" {
		value.(map[string]any)["max_tokens"] = float64(2)
	}
	baseline, err := json.Marshal(value)
	if err != nil {
		return nil, "cannot encode baseline: " + err.Error()
	}
	if bytes.Equal(normalizeJSON([]byte(raw)), normalizeJSON(baseline)) {
		return nil, "baseline is identical after JSON normalization"
	}
	if err := decodeInventoryRequest(baseline, input); err != nil {
		return nil, "baseline is not decodable: " + err.Error()
	}
	return baseline, ""
}

// The field itself is often required, so a shape arm is compared against its sibling arm.
func shapeArmBaseline(root any, leaf, input string) ([]byte, bool) {
	cut := strings.LastIndex(leaf, ".type=")
	if cut < 0 {
		return nil, false
	}
	parent, last := leaf[:cut], leaf[cut+len(".type="):]
	alternates := map[string]string{"string": "array_of_content_parts", "array_of_content_parts": "string", "string_array": "string"}
	alternate, ok := alternates[last]
	if !ok {
		return nil, false
	}
	parts := strings.Split(parent, ".")
	clone, err := json.Marshal(root)
	if err != nil {
		return nil, false
	}
	var copied any
	if err = json.Unmarshal(clone, &copied); err != nil {
		return nil, false
	}
	setShapeArm(copied, parts, alternate)
	baseline, err := json.Marshal(copied)
	if err != nil || bytes.Equal(normalizeJSON(clone), normalizeJSON(baseline)) || decodeInventoryRequest(baseline, input) != nil {
		return nil, false
	}
	return baseline, true
}

func setShapeArm(value any, parts []string, arm string) {
	if items, ok := value.([]any); ok {
		for _, item := range items {
			setShapeArm(item, parts, arm)
		}
		return
	}
	object, ok := value.(map[string]any)
	if !ok || len(parts) == 0 {
		return
	}
	key, selector, hasSelector := strings.Cut(parts[0], "=")
	key = strings.TrimSuffix(key, "[]")
	if hasSelector {
		if object[key] != selector {
			return
		}
		setShapeArm(object, parts[1:], arm)
		return
	}
	if len(parts) == 1 {
		if _, exists := object[key]; exists {
			object[key] = alternateShapeArmValues[arm]()
		}
		return
	}
	setShapeArm(object[key], parts[1:], arm)
}

func decodeInventoryRequest(raw []byte, input string) error {
	if input == "anthropic_messages" {
		var parsed anthropic.MessagesRequest
		return json.Unmarshal(raw, &parsed)
	}
	var parsed openaischema.ChatCompletionRequest
	return json.Unmarshal(raw, &parsed)
}

func fixtureLeafPresent(value any, parts []string) bool {
	if len(parts) == 0 {
		return true
	}
	part := parts[0]
	key, selector, hasSelector := strings.Cut(part, "=")
	array := strings.HasSuffix(key, "[]")
	key = strings.TrimSuffix(key, "[]")
	if hasSelector && key == "type" {
		if _, isShapeArm := shapeArmValues[selector]; isShapeArm {
			return fixtureUnionArmMatches(value, selector) && fixtureLeafPresent(value, parts[1:])
		}
		if items, ok := value.([]any); ok {
			for _, item := range items {
				if fixtureUnionArmMatches(item, selector) && fixtureLeafPresent(item, parts[1:]) {
					return true
				}
			}
			return false
		}
		if !fixtureUnionArmMatches(value, selector) {
			return false
		}
		return fixtureLeafPresent(value, parts[1:])
	}
	object, ok := value.(map[string]any)
	if !ok {
		return false
	}
	child, exists := object[key]
	if !exists {
		return false
	}
	if hasSelector {
		matches := child == selector
		if nested, isObject := child.(map[string]any); isObject {
			matches = nested["type"] == selector
		}
		if !matches {
			return false
		}
		return fixtureLeafPresent(object, parts[1:])
	}
	if len(parts) == 1 {
		if !array {
			return true
		}
		items, isArray := child.([]any)
		return isArray && len(items) > 0
	}
	if !array {
		return fixtureLeafPresent(child, parts[1:])
	}
	items, ok := child.([]any)
	if !ok || len(items) == 0 {
		return false
	}
	for _, item := range items {
		if fixtureLeafPresent(item, parts[1:]) {
			return true
		}
	}
	return false
}

func removeFixtureField(raw []byte, leaf, input string) (any, error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	if input == "openai_chat" && leaf == "tools[].type=function" {
		delete(root.(map[string]any), "tools")
		return root, nil
	}
	if input == "openai_chat" && leaf == "tool_choice.function.name" {
		baselineJSONPath(root, strings.Split(leaf, "."), "", input, "tool_choice")
		choice := root.(map[string]any)["tool_choice"].(map[string]any)
		choice["function"].(map[string]any)["name"] = "f"
		return root, nil
	}
	if input == "anthropic_messages" && leaf == "container.type=containers" {
		root.(map[string]any)["container"] = "baseline-container"
		return root, nil
	}
	if input == "anthropic_messages" && leaf == "container.type=string" {
		root.(map[string]any)["container"] = map[string]any{"id": "baseline-container"}
		return root, nil
	}
	special := ""
	switch {
	case strings.HasPrefix(leaf, "tool_choice"):
		special = "tool_choice"
	case strings.HasPrefix(leaf, "response_format"):
		special = "response_format"
	case strings.HasPrefix(leaf, "output_config"):
		special = "output_config"
	}
	baselineJSONPath(root, strings.Split(leaf, "."), "", input, special)
	if strings.Contains(leaf[strings.LastIndex(leaf, ".")+1:], "=") && special == "response_format" {
		delete(root.(map[string]any), "response_format")
	}
	if strings.Contains(leaf, "=") && special == "output_config" {
		if config, ok := root.(map[string]any)["output_config"].(map[string]any); ok {
			delete(config, "format")
		}
	}
	if leaf == "model" {
		root.(map[string]any)["model"] = "baseline-model"
	}
	return root, nil
}

func fixtureUnionArmMatches(value any, selector string) bool {
	if object, ok := value.(map[string]any); ok {
		if discriminator, exists := object["type"]; exists {
			return discriminator == selector
		}
		return selector == "containers"
	}
	if _, ok := value.(string); ok {
		return selector == "string" || selector == "function_call_mode"
	}
	if items, ok := value.([]any); ok && len(items) > 0 {
		if _, isObject := items[0].(map[string]any); isObject {
			return selector == "array_of_content_parts"
		}
		return selector == "string_array"
	}
	return false
}

// shapeArmValues are the SDK's non-object union arms, which JSON tells apart by shape only.
var shapeArmValues = map[string]func() any{
	"string":                 func() any { return "x" },
	"function_call_mode":     func() any { return "auto" },
	"string_array":           func() any { return []any{"x", "y"} },
	"array_of_content_parts": func() any { return []any{map[string]any{"type": "text", "text": "x"}} },
}

// Different content from shapeArmValues, so an equivalent shape cannot hide a drop.
var alternateShapeArmValues = map[string]func() any{
	"string":                 func() any { return "alternate" },
	"array_of_content_parts": func() any { return []any{map[string]any{"type": "text", "text": "alternate"}} },
}

func baselineJSONPath(value any, parts []string, parentKey string, input, special string) {
	if len(parts) == 0 {
		return
	}
	part := parts[0]
	key, selector, hasSelector := strings.Cut(part, "=")
	array := strings.HasSuffix(key, "[]")
	key = strings.TrimSuffix(key, "[]")
	if object, ok := value.(map[string]any); ok {
		if hasSelector && key == "type" && object["type"] == nil {
			if len(parts) > 1 {
				baselineJSONPath(object, parts[1:], "", input, special)
			}
			return
		}
		if hasSelector {
			child := object[key]
			if nested, ok := child.(map[string]any); ok {
				if nested["type"] != selector {
					return
				}
				if len(parts) == 1 {
					switch {
					case special == "tool_choice" && input == "openai_chat":
						object[key] = alternateToolChoice(selector)
					case special == "tool_choice":
						nested["type"] = alternateToolChoice(selector)
					case special == "response_format" || special == "output_config":
						nested["type"] = alternateResponseFormat(selector)
					default:
						nested["type"] = alternateSelector(selector, input)
					}
					return
				}
				baselineJSONPath(nested, parts[1:], "", input, special)
				return
			}
			if child != selector {
				return
			}
			if len(parts) == 1 {
				switch {
				case key == "tool_choice":
					object[key] = alternateToolChoice(selector)
				case key == "type" && parentKey != "":
					replaceArmItem(object, parentKey, alternateSelector(selector, input), input)
				default:
					object[key] = alternateSelector(selector, input)
				}
				return
			}
			baselineJSONPath(object, parts[1:], "", input, special)
			return
		}
		if len(parts) == 1 {
			if key == "role" {
				object[key] = alternateRole(fmt.Sprint(object[key]))
			} else {
				delete(object, key)
			}
			return
		}
		child := object[key]
		if array {
			items, ok := child.([]any)
			if !ok {
				return
			}
			for _, item := range items {
				baselineJSONPath(item, parts[1:], key, input, special)
			}
			return
		}
		baselineJSONPath(child, parts[1:], "", input, special)
		return
	}
	if arrayValue, ok := value.([]any); ok {
		for _, item := range arrayValue {
			baselineJSONPath(item, parts, "", input, special)
		}
	}
}

// Flipping only the type would leave a hybrid object that tests neither arm.
func replaceArmItem(object map[string]any, parentKey, alternate, input string) {
	for k := range object {
		delete(object, k)
	}
	if parentKey == "tools" {
		object["name"] = "alternate"
		if input == "openai_chat" {
			object["type"] = "function"
			object["function"] = map[string]any{"name": "alternate", "parameters": map[string]any{"type": "object"}}
		} else {
			object["input_schema"] = map[string]any{"type": "object"}
		}
		return
	}
	object["type"] = alternate
	switch alternate {
	case "text":
		object["text"] = "alternate"
	case "image":
		object["source"] = map[string]any{"type": "base64", "media_type": "image/png", "data": "AA=="}
	case "image_url":
		object["image_url"] = map[string]any{"url": "data:image/png;base64,AA=="}
	}
}

func alternateSelector(selector, input string) string {
	if selector == "text" {
		if input == "openai_chat" {
			return "image_url"
		}
		return "image"
	}
	return "text"
}

func alternateResponseFormat(format string) string {
	if format == "json_object" {
		return "json_schema"
	}
	return "json_object"
}

func alternateRole(role string) string {
	if role == "assistant" {
		return "user"
	}
	return "assistant"
}

func alternateToolChoice(choice string) string {
	if choice == "none" {
		return "auto"
	}
	return "none"
}

func normalizeJSON(raw []byte) []byte {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return raw
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return normalized
}

func coverageTableLeaf(input, leaf string) string {
	if strings.HasPrefix(leaf, "messages[].content[].type=") && !strings.Contains(strings.SplitN(leaf, "=", 2)[1], ".") {
		if input == "openai_chat" && strings.HasSuffix(leaf, "=file") {
			return "messages[].content[].file"
		}
		return "messages[].content[].type"
	}
	if strings.HasPrefix(leaf, "tools[].type=") && !strings.Contains(strings.SplitN(leaf, "=", 2)[1], ".") {
		return "tools[].type"
	}
	if strings.HasPrefix(leaf, "messages[].content[].type=tool_result.content[].type=image") ||
		strings.HasPrefix(leaf, "messages[].content[].tool_result.content[].type=image") {
		return "messages[].content[].tool_result.content[].image"
	}
	if strings.HasPrefix(leaf, "messages[].role=") {
		return "messages[].role"
	}
	if strings.HasPrefix(leaf, "tool_choice") {
		return "tool_choice"
	}
	if strings.HasPrefix(leaf, "thinking") {
		return "thinking.type"
	}
	if leaf == "metadata.user_id" {
		return "metadata.user_id"
	}
	if strings.HasPrefix(leaf, "output_config") {
		return "output_config.format"
	}
	if strings.HasPrefix(leaf, "response_format") {
		return "response_format"
	}
	path := stripTypeSelectors(leaf)
	if strings.Contains(path, "cache_control") {
		switch {
		case strings.HasPrefix(path, "system[].cache_control"):
			return "system[].cache_control" + strings.TrimPrefix(path, "system[].cache_control")
		case strings.HasPrefix(path, "messages[].content[].cache_control"):
			return "messages[].content[].cache_control" + strings.TrimPrefix(path, "messages[].content[].cache_control")
		case strings.HasPrefix(path, "tools[].cache_control"):
			return "tools[].cache_control" + strings.TrimPrefix(path, "tools[].cache_control")
		case strings.HasPrefix(path, "cache_control"):
			return path
		}
	}
	if strings.HasPrefix(path, "messages[].content[].type") {
		return "messages[].content[].type"
	}
	if strings.HasPrefix(path, "tools[].type") {
		return "tools[].type"
	}
	if strings.HasPrefix(path, "tools[].strict") {
		if input == "openai_chat" {
			return "tools[].function.strict"
		}
		return "tools[].strict"
	}
	if strings.HasPrefix(path, "messages[].content[].file") {
		return "messages[].content[].file"
	}
	return path
}

func stripTypeSelectors(path string) string {
	for {
		start := strings.Index(path, ".type=")
		if start < 0 {
			return path
		}
		valueStart := start + len(".type=")
		if end := strings.IndexByte(path[valueStart:], '.'); end >= 0 {
			path = path[:start] + path[valueStart+end:]
		} else {
			path = path[:start]
		}
	}
}

func writeInventoryRow(w *csv.Writer, input, leaf, tr, model, outcome string, rows map[string]FieldCoverage) {
	table := "none"
	if row, ok := rows[coverageTableLeaf(input, leaf)]; ok {
		decision := map[CoverageDecision]string{Mapped: "Mapped", Passthrough: "Passthrough", Unsupported: "Unsupported"}[row.Decision]
		class := map[UnsupportedClass]string{Content: "Content", OutputContract: "OutputContract", Hint: "Hint"}[row.Class]
		table = fmt.Sprintf("decision=%s;class=%s;reason=%s", decision, class, strings.ReplaceAll(row.Reason, "\\t", " "))
		if row.ModelGate != nil {
			fallbackClass := map[UnsupportedClass]string{Content: "Content", OutputContract: "OutputContract", Hint: "Hint"}[row.ModelGate.FallbackClass]
			table += fmt.Sprintf(";models=%s;fallback=%s:%s", strings.Join(row.ModelGate.SupportedModels, ","), fallbackClass, row.ModelGate.FallbackReason)
		}
	}
	_ = w.Write([]string{input, leaf, tr, model, outcome, table})
}

func updateSummary(counts *map[summaryKey]int, silent *[]string, outcomes *map[string]map[string]string, input, leaf, tr, model, outcome string, rows map[string]FieldCoverage) {
	k := outcome
	switch {
	case strings.HasPrefix(k, "error:"):
		k = "error"
	case strings.HasPrefix(k, "not-decodable:"):
		k = "not-decodable"
	case strings.HasPrefix(k, "fixture-invalid:"):
		k = "fixture-invalid"
	case strings.HasPrefix(k, "excluded-base:"):
		k = "excluded-base"
	}
	(*counts)[summaryKey{tr, k}]++
	key := tr + "\t" + leaf
	if (*outcomes)[key] == nil {
		(*outcomes)[key] = map[string]string{}
	}
	(*outcomes)[key][model] = outcomeCategory(outcome)
	if outcome == "unchanged" {
		if _, ok := rows[coverageTableLeaf(input, leaf)]; !ok {
			*silent = append(*silent, tr+"\t"+leaf)
		}
	}
}

func outcomeCategory(outcome string) string {
	for _, category := range []string{"error:", "not-decodable:", "fixture-invalid:", "excluded-base:"} {
		if strings.HasPrefix(outcome, category) {
			return strings.TrimSuffix(category, ":")
		}
	}
	return outcome
}

func silentDropGroup(leaf string) string {
	if index := strings.Index(leaf, ".type="); index >= 0 {
		valueStart := index + len(".type=")
		if end := strings.IndexByte(leaf[valueStart:], '.'); end >= 0 {
			return leaf[:valueStart+end] + ".*"
		}
	}
	if index := strings.IndexByte(leaf, '='); index >= 0 {
		return leaf[:index] + "=*"
	}
	if index := strings.IndexByte(leaf, '.'); index >= 0 {
		return leaf[:index] + ".*"
	}
	return leaf
}

func hasCoveragePathOrAncestor(paths []string, leaf string) bool {
	return len(coveragePathAndAncestors(paths, leaf)) > 0
}

// hasCoveragePathOrDescendant reports a union arm whose block is rejected through its own field rows.
func hasCoveragePathOrDescendant(paths []string, leaf string) bool {
	path := runtimeCoveragePath(leaf)
	for _, candidate := range paths {
		if candidate == path || strings.HasPrefix(candidate, path+".") {
			return true
		}
	}
	return false
}

func coveragePathAndAncestors(paths []string, leaf string) []string {
	var matched []string
	path := runtimeCoveragePath(leaf)
	for {
		for _, candidate := range paths {
			if candidate == path {
				matched = append(matched, candidate)
			}
		}
		dot := strings.LastIndexByte(path, '.')
		if dot < 0 {
			return matched
		}
		path = path[:dot]
	}
}

// `type=V` and `role=V` become `V`; `key=V` becomes `key.V`.
func runtimeCoveragePath(leaf string) string {
	parts := strings.Split(leaf, ".")
	out := make([]string, 0, len(parts)+1)
	for _, part := range parts {
		key, value, isSelector := strings.Cut(part, "=")
		switch {
		case !isSelector:
			out = append(out, part)
		case key == "type" || key == "role":
			out = append(out, value)
		default:
			out = append(out, key, value)
		}
	}
	return strings.Join(out, ".")
}

func newCoveragePaths(current, baseline []string) []string {
	seen := make(map[string]bool, len(baseline))
	for _, path := range baseline {
		seen[path] = true
	}
	var added []string
	for _, path := range current {
		if !seen[path] {
			added = append(added, path)
		}
	}
	return added
}

func uniqueSorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return unique(out)
}

func unique(in []string) []string {
	if len(in) == 0 {
		return in
	}
	out := in[:1]
	for _, s := range in[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}

// Anthropic TextBlockParam.type is const "text", so removing it changes nothing.
var discriminatorDefaults = map[string]string{
	"anthropic_messages system[].type": "text",
}

// translatorObservation returns empty when the translator never saw the fixture.
func translatorObservation(outcome string) string {
	switch {
	case strings.HasPrefix(outcome, refusedOutcome):
		return "refused"
	case strings.HasPrefix(outcome, "error:baseline:"), outcome == "changed", outcome == "unchanged":
		return "accepted"
	case strings.HasPrefix(outcome, "error:"):
		return "failed"
	}
	return ""
}

func observedRefusal(observations []string) bool {
	for _, o := range observations {
		if o != "refused" {
			return false
		}
	}
	return len(observations) > 0
}
