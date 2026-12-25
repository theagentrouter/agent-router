// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"fmt"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

const upstreamRequestSummaryDynamicMetadataKey = "upstream_request_summary"

const maxUpstreamSummaryEntries = 32

var upstreamSummarySettingKeys = map[string]struct{}{
	"max_tokens": {}, "maxTokens": {}, "max_completion_tokens": {}, "max_output_tokens": {}, "maxOutputTokens": {},
	"effort": {}, "reasoning_effort": {}, "budget_tokens": {}, "ttl": {}, "temperature": {},
	"top_p": {}, "topP": {}, "top_k": {}, "topK": {}, "stream": {}, "service_tier": {},
	"parallel_tool_calls": {}, "disable_parallel_tool_use": {},
}

var upstreamSummaryTypeParents = map[string]struct{}{
	"thinking": {}, "tool_choice": {}, "cache_control": {}, "cachePoint": {}, "reasoning": {},
}

// upstreamSummaryContainerKeys lists the only objects the walk descends into. Anything else
// (metadata, tool-call payloads, schemas) can hold arbitrary keys that collide with the
// setting allowlist.
var upstreamSummaryContainerKeys = map[string]struct{}{
	"system": {}, "messages": {}, "content": {}, "toolConfig": {}, "toolChoice": {}, "tool_choice": {},
	"thinking": {}, "reasoning": {}, "output_config": {}, "cache_control": {}, "cachePoint": {},
	"inferenceConfig": {}, "additionalModelRequestFields": {}, "generationConfig": {},
	"thinkingConfig": {}, "functionCallingConfig": {},
}

var upstreamSummarySettingPaths = map[string]struct{}{
	"additionalModelRequestFields.reasoning_config":  {},
	"generationConfig.thinkingConfig.thinkingBudget": {},
	"generationConfig.thinkingConfig.thinkingLevel":  {},
	"toolConfig.functionCallingConfig.mode":          {},
}

func buildUpstreamRequestSummaryDynamicMetadata(body []byte, requestPath string) *structpb.Struct {
	if !UpstreamRequestSummary {
		return nil
	}
	summary := summarizeUpstreamRequest(body, requestPath)
	if summary == "" && body == nil && requestPath != "" {
		summary = "path=" + truncateSummaryValue(requestPath)
	}
	if summary == "" {
		return nil
	}
	return &structpb.Struct{Fields: map[string]*structpb.Value{
		internalapi.AIGatewayFilterMetadataNamespace: structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{
			upstreamRequestSummaryDynamicMetadataKey: structpb.NewStringValue(summary),
		}}),
	}}
}

func summarizeUpstreamRequest(body []byte, requestPath string) string {
	start := 0
	for start < len(body) && strings.ContainsRune(" \t\n\r", rune(body[start])) {
		start++
	}
	if start == len(body) || body[start] != '{' {
		return ""
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return ""
	}

	counts := make(map[string]int)
	add := func(entry string, count int) {
		if count == 0 {
			count = 1
		}
		counts[entry] += count
	}
	var walk func(gjson.Result, string, string)
	walk = func(value gjson.Result, path, parent string) {
		if !value.IsObject() {
			return
		}
		value.ForEach(func(key, child gjson.Result) bool {
			name := key.String()
			childPath := name
			if path != "" {
				childPath = path + "." + name
			}
			if name == "system" || name == "messages" || name == "content" {
				childPath = path
			}
			if name == "tools" && child.IsArray() {
				items, tools := 0, 0
				child.ForEach(func(_, item gjson.Result) bool {
					items++
					cacheKeys, otherKeys, toolCount := 0, 0, 1
					item.ForEach(func(itemKey, itemValue gjson.Result) bool {
						switch k := itemKey.String(); k {
						case "cachePoint", "cache_control":
							cacheKeys++
							add(childPath+"[]."+k, 1)
							walk(itemValue, childPath+"[]."+k, k)
						default:
							otherKeys++
							if childPath == "tools" && k == "functionDeclarations" {
								toolCount = max(1, int(itemValue.Get("#").Int()))
							}
						}
						return true
					})
					// Converse marks a tool cache point as its own tools element.
					if cacheKeys == 0 || otherKeys > 0 {
						tools += toolCount
					}
					return true
				})
				if tools > 0 || items == 0 {
					add(childPath+"[]", tools)
				}
				return true
			}
			if (name == "tool_choice" || name == "toolChoice") && child.Type == gjson.String {
				add(childPath+"="+summaryScalar(&child), 1)
				return true
			}
			if name == "cachePoint" || name == "cache_control" {
				add(childPath, 1)
			}
			if (parent == "toolChoice" || parent == "tool_choice") && (name == "auto" || name == "any" || name == "tool") {
				add(childPath, 1)
			}
			if name == "type" {
				if _, allowed := upstreamSummaryTypeParents[parent]; allowed {
					add(childPath+"="+summaryScalar(&child), 1)
				}
				return true
			}
			if _, allowed := upstreamSummarySettingPaths[childPath]; allowed {
				if scalar, ok := summaryValue(&child); ok {
					add(childPath+"="+scalar, 1)
				}
				return true
			}
			if _, allowed := upstreamSummarySettingKeys[name]; allowed {
				if scalar, ok := summaryValue(&child); ok {
					add(childPath+"="+scalar, 1)
				}
				return true
			}
			if _, container := upstreamSummaryContainerKeys[name]; !container {
				return true
			}
			if child.IsObject() {
				walk(child, childPath, name)
			} else if child.IsArray() {
				child.ForEach(func(_, item gjson.Result) bool {
					if item.IsObject() {
						walk(item, childPath, name)
					}
					return true
				})
			}
			return true
		})
	}

	walk(root, "", "")

	entries := make([]string, 0, len(counts))
	for entry, count := range counts {
		if count > 1 {
			entry = fmt.Sprintf("%s (%d)", entry, count)
		}
		entries = append(entries, entry)
	}
	sort.Strings(entries)
	if len(entries) > maxUpstreamSummaryEntries {
		more := len(entries) - maxUpstreamSummaryEntries
		entries = entries[:maxUpstreamSummaryEntries]
		entries = append(entries, fmt.Sprintf("and %d more", more))
	}
	if requestPath != "" {
		entries = append([]string{"path=" + truncateSummaryValue(requestPath)}, entries...)
	}
	return strings.Join(entries, ", ")
}

func summaryValue(value *gjson.Result) (string, bool) {
	if value.IsArray() {
		return "[]", true
	}
	switch value.Type {
	case gjson.String:
		return truncateSummaryValue(value.String()), true
	case gjson.Number, gjson.True, gjson.False, gjson.Null:
		return truncateSummaryValue(value.Raw), true
	default:
		return "", false
	}
}

func summaryScalar(value *gjson.Result) string {
	if scalar, ok := summaryValue(value); ok {
		return scalar
	}
	return ""
}

func truncateSummaryValue(value string) string {
	runes, cutoff := 0, 0
	for i := range value {
		if runes == 63 {
			cutoff = i
		}
		if runes == 64 {
			return value[:cutoff] + "…"
		}
		runes++
	}
	return value
}
