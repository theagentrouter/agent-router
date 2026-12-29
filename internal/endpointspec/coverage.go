// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"cmp"
	"encoding/base64"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

// CoverageDecision describes how a translator handles an input field.
type CoverageDecision uint8

const (
	// Mapped fields are translated to an equivalent target field.
	Mapped CoverageDecision = iota + 1
	// Passthrough fields are forwarded unchanged because the target supports them natively.
	Passthrough
	// Unsupported fields cannot be represented by the target.
	Unsupported
)

// UnsupportedClass groups unsupported fields by their client-visible importance.
type UnsupportedClass uint8

const (
	// Content fields carry material needed to answer the request.
	Content UnsupportedClass = iota + 1
	// OutputContract fields express guarantees the client relies on.
	OutputContract
	// Hint fields do not have a meaningful target equivalent.
	Hint
)

// FieldCoverage records the contract for one input field path.
type FieldCoverage struct {
	Decision           CoverageDecision
	Class              UnsupportedClass
	Reason             string
	MatchValuePrefixes []string
	MatchValues        []any
	// IgnoreValues are values that change nothing in the translated request; they use FallbackClass.
	IgnoreValues  []any
	FallbackClass UnsupportedClass
	// MatchModelValue further limits matching values by the routed model and the client body model.
	MatchModelValue func(model, bodyModel string, value any) bool
	// MatchRoles limits a messages[] row to messages with one of these roles.
	MatchRoles []string
	// MatchMessage further limits a messages[] row to messages it accepts.
	MatchMessage func(message map[string]any) bool
	// MatchRequest further limits the row to requests it accepts, for fields whose effect depends on other top-level fields.
	MatchRequest func(request map[string]any) bool
	// MatchUntyped also matches elements that omit type for the row's type segment, for union
	// arms that decoding selects by default.
	MatchUntyped bool
	ModelGate    *ModelGate
	// MootWhen skips the row when a top-level request field equals the value (nil: absent or empty), because the translation already satisfies the field.
	MootWhen map[string]any
	// TranslatorRefuses marks a row whose requests the translator already fails with a user-facing error.
	TranslatorRefuses bool
}

// ModelGate applies a mapped field only to listed model-name substrings; other models use its fallback class.
type ModelGate struct {
	SupportedModels []string
	FallbackClass   UnsupportedClass
	FallbackReason  string
	// FeatureModel maps the request model to the model whose features the translator applies.
	FeatureModel func(string) string
	// Refuses reports values the translator rejects on a supported model.
	Refuses func(model string, value any) bool
}

type coverageKey struct {
	endpoint string
	schema   filterapi.APISchemaName
}

func init() {
	for key, rows := range map[coverageKey]map[string]FieldCoverage{
		{endpoint: "messages", schema: filterapi.APISchemaOpenAI}:               droppedMessagesFieldCoverage("OpenAI Chat"),
		{endpoint: "messages", schema: filterapi.APISchemaAWSBedrock}:           droppedMessagesFieldCoverage("Converse"),
		{endpoint: "chat.completions", schema: filterapi.APISchemaAWSAnthropic}: droppedChatFieldCoverage("Anthropic Messages", false),
		{endpoint: "chat.completions", schema: filterapi.APISchemaGCPAnthropic}: droppedChatFieldCoverage("Anthropic Messages", false),
		{endpoint: "chat.completions", schema: filterapi.APISchemaAWSBedrock}:   droppedChatFieldCoverage("Converse", false),
		{endpoint: "chat.completions", schema: filterapi.APISchemaGCPVertexAI}:  droppedChatFieldCoverage("Vertex AI", true),
	} {
		coverage := translatorFieldCoverage[key]
		for path := range rows {
			if _, exists := coverage[path]; !exists {
				coverage[path] = rows[path]
			}
		}
	}
}

// droppedChatFieldCoverage lists the OpenAI Chat Completions fields that no non-OpenAI backend translation carries,
// plus the sampling, result-shape and safety fields only Vertex AI maps.
func droppedChatFieldCoverage(backend string, vertex bool) map[string]FieldCoverage {
	rows := map[string]FieldCoverage{}
	add := func(class UnsupportedClass, reason string, paths ...string) {
		for _, path := range paths {
			rows[path] = FieldCoverage{Decision: Unsupported, Class: class, Reason: backend + " " + reason}
		}
	}
	if !vertex {
		add(Hint, "has no equivalent field", "frequency_penalty", "presence_penalty", "seed")
		add(OutputContract, "does not apply safety settings", "safetySettings[]")
		rows["generationConfig.media_resolution"] = FieldCoverage{Decision: Unsupported, Class: Hint, Reason: backend + " does not apply media resolution", IgnoreValues: []any{""}}
		for path, harmless := range map[string]any{"logprobs": false, "top_logprobs": float64(0), "n": float64(1)} {
			rows[path] = FieldCoverage{
				Decision: Unsupported, Class: OutputContract, Reason: backend + " does not return this result shape",
				IgnoreValues: []any{harmless}, FallbackClass: Hint,
			}
		}
	}
	add(Hint, "has no equivalent field", "audio", "modalities", "prediction", "prompt_cache_key", "prompt_cache_retention",
		"moderation", "safety_identifier", "store", "stream_options", "verbosity", "metadata", "logit_bias", "parallel_tool_calls", "user")
	add(Hint, "does not carry message names", "messages[].assistant.name", "messages[].developer.name", "messages[].system.name", "messages[].user.name")
	add(Content, "does not carry assistant audio references", "messages[].assistant.audio")
	add(Content, "does not support web search options", "web_search_options")
	add(Content, "does not support legacy function calling", "functions[]", "function_call", "messages[].assistant.function_call")
	add(Content, "does not carry assistant refusals", "messages[].assistant.refusal")
	reasoning := FieldCoverage{
		Decision: Unsupported, Class: Hint, Reason: backend + " cannot replay reasoning text without a signature", IgnoreValues: []any{""},
		MatchMessage: func(message map[string]any) bool { return !reasoningFillsSignedBlock(message, backend == "Converse") },
	}
	if vertex {
		reasoning.MatchMessage = nil
	} else {
		rows["messages[].assistant.thinking_blocks[].thinking"] = FieldCoverage{
			Decision: Unsupported, Class: Hint, Reason: backend + " replays only signed thinking", IgnoreValues: []any{""},
			MatchMessage: hasUnsignedThinkingBlock,
		}
		rows["messages[].assistant.content[].thinking.signature"] = FieldCoverage{
			Decision: Unsupported, Class: Content, Reason: backend + " replays inline thinking only with its text", IgnoreValues: []any{""},
			MatchMessage: func(message map[string]any) bool { return hasInlineThinkingPart(message, textlessSigned) },
		}
		if backend != "Converse" {
			rows["messages[].assistant.content[].thinking.text"] = FieldCoverage{
				Decision: Unsupported, Class: Hint, Reason: backend + " replays inline thinking only with its signature", IgnoreValues: []any{""},
				MatchMessage: func(message map[string]any) bool { return hasInlineThinkingPart(message, unsignedWithText) },
			}
		}
	}
	rows["messages[].assistant.reasoning_content"] = reasoning
	// Translators replay only string reasoning_content, as text for a signed thinking_blocks entry, so an object carrying opaque data loses it.
	for _, path := range []string{
		"signature", "redactedContent", "reasoningContent.reasoningText.signature", "reasoningContent.redactedContent",
	} {
		rows["messages[].assistant.reasoning_content."+path] = FieldCoverage{
			Decision: Unsupported, Class: Content, Reason: backend + " cannot replay opaque data from object reasoning_content", IgnoreValues: []any{""},
		}
	}
	refusal := rows["messages[].assistant.refusal"]
	refusal.IgnoreValues = []any{""}
	rows["messages[].assistant.refusal"] = refusal
	rows["messages[].assistant.tool_calls[].custom"] = FieldCoverage{
		Decision: Unsupported, Class: Content, Reason: backend + " does not support custom tools", TranslatorRefuses: true,
	}
	// System and developer turns keep only text parts; user turns have their own rows, and Converse's unrestricted rows cover every role but images.
	for _, role := range []string{"system", "developer"} {
		add(Content, "drops image content of system and developer messages", "messages[]."+role+".content[].image_url")
		if backend != "Converse" {
			add(Content, "drops file and audio content of system and developer messages", "messages[]."+role+".content[].file", "messages[]."+role+".content[].input_audio")
		}
	}
	add(Content, "does not support URL audio content", "messages[].content[].audio_url")
	add(Content, "does not support URL video content", "messages[].content[].video_url")
	rows["messages[].content[].image_url.detail"] = FieldCoverage{
		Decision: Unsupported, Class: Hint, Reason: backend + " does not carry image detail", IgnoreValues: []any{"", "auto"},
		MatchModelValue: func(model, _ string, _ any) bool {
			return !vertex || !translator.MediaResolutionAvailable(internalapi.GCPFeatureModel(model))
		},
	}
	if backend != "Converse" {
		add(Content, "does not carry the JSON schema description", "response_format.json_schema.json_schema.description")
		add(Hint, "does not carry the JSON schema name", "response_format.json_schema.json_schema.name")
		add(Hint, "does not carry the JSON schema strict flag", "response_format.json_schema.json_schema.strict")
		description := rows["response_format.json_schema.json_schema.description"]
		description.IgnoreValues = []any{""}
		rows["response_format.json_schema.json_schema.description"] = description
	}
	add(OutputContract, "does not apply structured output",
		"structured_outputs.json", "structured_outputs.regex", "structured_outputs.choice",
		"structured_outputs.grammar", "structured_outputs.structural_tag", "structured_outputs.whitespace_pattern")
	for _, path := range []string{"structured_outputs.regex", "structured_outputs.grammar", "structured_outputs.whitespace_pattern"} {
		row := rows[path]
		row.IgnoreValues = []any{""}
		rows[path] = row
	}
	if vertex {
		for _, path := range []string{"structured_outputs.grammar", "structured_outputs.structural_tag", "structured_outputs.whitespace_pattern"} {
			row := rows[path]
			row.TranslatorRefuses = true
			rows[path] = row
		}
	}
	functionCall := rows["function_call"]
	functionCall.MootWhen = map[string]any{"functions": nil}
	rows["function_call"] = functionCall
	add(OutputContract, "does not support this tool choice", "tool_choice.allowed_tools", "tool_choice.custom")
	return rows
}

// droppedMessagesFieldCoverage lists Messages fields that both the Converse and OpenAI Chat translations drop.
func droppedMessagesFieldCoverage(backend string) map[string]FieldCoverage {
	rows := map[string]FieldCoverage{}
	add := func(class UnsupportedClass, reason string, paths ...string) {
		for _, path := range paths {
			rows[path] = FieldCoverage{Decision: Unsupported, Class: class, Reason: backend + " " + reason}
		}
	}
	add(Hint, "has no context-management edit controls", "context_management.edits[]")
	add(Hint, "has no request metadata field", "metadata.user_id")
	add(Hint, "has no top-level cache-control field", "cache_control")
	add(Hint, "has no service tier field", "service_tier")
	add(Hint, "has no inference geography field", "inference_geo")
	add(Hint, "has no speed hint", "speed")
	add(Hint, "has no diagnostics field", "diagnostics")
	add(Hint, "has no container field", "container")
	add(Content, "does not support Anthropic MCP servers", "mcp_servers[]")
	add(Content, "translation drops tools of unknown type", "tools[].function")
	add(Hint, "does not preserve the thinking display setting", "thinking.enabled.display")
	for _, path := range []string{
		"tool_choice.auto.disable_parallel_tool_use",
		"tool_choice.any.disable_parallel_tool_use",
		"tool_choice.tool.disable_parallel_tool_use",
	} {
		rows[path] = FieldCoverage{
			Decision:      Unsupported,
			Class:         OutputContract,
			Reason:        backend + " does not preserve serial tool use",
			MatchValues:   []any{true},
			FallbackClass: Hint,
			MootWhen:      map[string]any{"tools": nil},
		}
	}
	add(Content, "does not carry citations", "system[].citations[]", "messages[].content[].text.citations[]", "messages[].content[].tool_result.content[].text.citations[]")
	add(Content, "does not carry file-backed images", "messages[].content[].image.source.file")
	rows["messages[].content[].image"] = FieldCoverage{Decision: Unsupported, Class: Content, Reason: backend + " does not carry assistant images", MatchRoles: []string{"assistant"}}
	rows["messages[].content[].tool_result"] = FieldCoverage{
		Decision: Unsupported, Class: Content, Reason: backend + " carries tool results only in user messages", MatchRoles: []string{"assistant"},
		MatchModelValue: func(_, _ string, value any) bool { return toolResultHasContent(value) },
	}
	add(Hint, "does not apply image transformations", "messages[].content[].image.transformations", "messages[].content[].tool_result.content[].image.transformations")
	add(Content, "does not carry tool-set results", "messages[].content[].tool_result.toolset_name")
	add(OutputContract, "does not preserve strict tool contracts", "tools[].strict", "tools[].custom.strict")
	rows["tools[].strict"] = FieldCoverage{Decision: Unsupported, Class: OutputContract, Reason: backend + " does not preserve strict tool contracts", MatchValues: []any{true}, FallbackClass: Hint}
	rows["tools[].custom.strict"] = FieldCoverage{Decision: Unsupported, Class: OutputContract, Reason: backend + " does not preserve strict tool contracts", MatchValues: []any{true}, FallbackClass: Hint, MatchUntyped: true}
	// Converse has no none tool choice, so only OpenAI Chat disables tool use for it.
	if backend != "Converse" {
		for _, path := range []string{"tools[].strict", "tools[].custom.strict"} {
			row := rows[path]
			row.MootWhen = map[string]any{"tool_choice": map[string]any{"type": "none"}}
			rows[path] = row
		}
	}
	add(Content, "does not carry tool caller restrictions", "tools[].custom.allowed_callers[]")
	callers := rows["tools[].custom.allowed_callers[]"]
	callers.IgnoreValues = []any{"direct"}
	rows["tools[].custom.allowed_callers[]"] = callers
	add(Content, "does not carry tool input examples", "tools[].custom.input_examples[]")
	add(Hint, "has no deferred tool loading", "tools[].custom.defer_loading")
	add(Hint, "has no eager tool input streaming", "tools[].custom.eager_input_streaming")
	// A Messages tool without type decodes as a custom tool.
	for path := range rows {
		if strings.HasPrefix(path, "tools[].custom.") {
			row := rows[path]
			row.MatchUntyped = true
			rows[path] = row
		}
	}
	for prefix, blocks := range map[string]map[string][]string{
		"messages[].content[].": {
			"document":                               {"source", "title", "context", "citations"},
			"search_result":                          {"source", "title", "content[]", "citations"},
			"server_tool_use":                        {"id", "name", "input", "caller"},
			"container_upload":                       {"file_id"},
			"code_execution_tool_result":             {"tool_use_id", "content"},
			"bash_code_execution_tool_result":        {"tool_use_id", "content"},
			"text_editor_code_execution_tool_result": {"tool_use_id", "content"},
			"tool_search_tool_result":                {"tool_use_id", "content"},
			"web_fetch_tool_result":                  {"tool_use_id", "content", "caller"},
			"web_search_tool_result":                 {"tool_use_id", "content", "caller"},
		},
		"messages[].content[].tool_result.content[].": {
			"document":       {"source", "title", "context", "citations"},
			"search_result":  {"source", "title", "content[]", "citations"},
			"image":          {"source"},
			"browser_state":  {"state_changes[]", "tabs[]"},
			"tool_reference": {"tool_name"},
		},
	} {
		for block, fields := range blocks {
			for _, field := range fields {
				add(Content, "does not carry "+block+" blocks", prefix+block+"."+field)
			}
			add(Hint, "does not carry "+block+" cache control", prefix+block+".cache_control")
		}
	}
	for _, block := range []string{"tool_use", "thinking", "redacted_thinking"} {
		class := Hint
		if block == "tool_use" {
			class = Content
		}
		rows["messages[].content[]."+block] = FieldCoverage{Decision: Unsupported, Class: class, Reason: backend + " carries " + block + " blocks only in assistant messages", MatchRoles: []string{"user"}}
	}
	for _, tool := range []string{
		"bash_20250124", "browser_toolset_20260801", "code_execution_20250522", "code_execution_20250825", "code_execution_20260120",
		"code_execution_20260521", "computer_20250124", "computer_toolset_20260801", "memory_20250818", "text_editor_20250124",
		"text_editor_20250429", "text_editor_20250728", "tool_search_tool_bm25_20251119", "tool_search_tool_regex20251119",
		"web_fetch_20250910", "web_fetch_20260209", "web_fetch_20260309", "web_fetch_20260318", "web_search_20250305",
		"web_search_20260209", "web_search_20260318",
	} {
		prefix := "tools[]." + tool + "."
		add(Content, "does not run Anthropic server tools", prefix+"name", prefix+"allowed_callers[]", prefix+"input_examples[]", prefix+"configs",
			prefix+"allowed_domains[]", prefix+"blocked_domains[]", prefix+"max_uses", prefix+"max_content_tokens", prefix+"user_location",
			prefix+"url_sources", prefix+"citations", prefix+"response_inclusion", prefix+"max_characters")
		add(OutputContract, "does not run Anthropic server tools", prefix+"strict")
		add(Hint, "does not run Anthropic server tools", prefix+"cache_control", prefix+"defer_loading", prefix+"use_cache")
	}
	return rows
}

var translatorFieldCoverage = map[coverageKey]map[string]FieldCoverage{
	{endpoint: "messages", schema: filterapi.APISchemaGCPAnthropic}: {},
	{endpoint: "messages", schema: filterapi.APISchemaAWSAnthropic}: {},
	{endpoint: "messages", schema: filterapi.APISchemaAnthropic}:    {},
	{endpoint: "messages", schema: filterapi.APISchemaAWSBedrock}: {
		"output_config.format":                                          {Decision: Unsupported, Class: OutputContract, Reason: "Converse translation does not apply structured output"},
		"output_config.effort":                                          {Decision: Unsupported, Class: Hint, Reason: "Converse translation does not forward effort"},
		"thinking.adaptive.display":                                     {Decision: Mapped},
		"messages[].content[].text.cache_control.ttl":                   {Decision: Unsupported, Class: Hint, Reason: "Converse cache points have no TTL"},
		"messages[].content[].image.cache_control.ttl":                  {Decision: Unsupported, Class: Hint, Reason: "Converse cache points have no TTL"},
		"messages[].content[].tool_result.cache_control.ttl":            {Decision: Unsupported, Class: Hint, Reason: "Converse cache points have no TTL"},
		"messages[].content[].cache_control.ttl":                        {Decision: Unsupported, Class: Hint, Reason: "Converse cache points have no TTL"},
		"system[].cache_control.ttl":                                    {Decision: Unsupported, Class: Hint, Reason: "Converse cache points have no TTL"},
		"tools[].cache_control.ttl":                                     {Decision: Unsupported, Class: Hint, Reason: "Converse cache points have no TTL"},
		"messages[].content[].tool_result.content[].text.cache_control": {Decision: Unsupported, Class: Hint, Reason: "Converse has no cache point inside tool results"},
		"messages[].content[].image.source.url":                         {Decision: Unsupported, Class: Content, Reason: "Converse accepts only base64 image sources", TranslatorRefuses: true, MatchRoles: []string{"user"}},
		"messages[].content[].image.source.file":                        {Decision: Unsupported, Class: Content, Reason: "Converse accepts only base64 image sources", TranslatorRefuses: true, MatchRoles: []string{"user"}},
		"messages[].content[].type":                                     {Decision: Unsupported, Class: Content, Reason: "Converse does not support file and audio content", MatchValuePrefixes: []string{"file", "audio"}},
		"tool_choice.none":                                              {Decision: Unsupported, Class: OutputContract, Reason: "Converse cannot disable tool use", MootWhen: map[string]any{"tools": nil}},
	},
	{endpoint: "messages", schema: filterapi.APISchemaOpenAI}: {
		"messages[].system":                                             {Decision: Unsupported, Class: Content, Reason: "OpenAI translation drops system turns inside messages"},
		"output_config.format":                                          {Decision: Unsupported, Class: OutputContract, Reason: "OpenAI translation sends the schema without strict enforcement"},
		"output_config.effort":                                          {Decision: Mapped},
		"thinking.adaptive.display":                                     {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat does not preserve the thinking display setting"},
		"top_k":                                                         {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no top_k field"},
		"system[].cache_control":                                        {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no cache-control field"},
		"tools[].cache_control":                                         {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no cache-control field"},
		"tools[].custom.cache_control":                                  {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no cache-control field"},
		"messages[].content[].cache_control":                            {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no cache-control field"},
		"messages[].content[].text.cache_control":                       {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no cache-control field"},
		"messages[].content[].image.cache_control":                      {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no cache-control field"},
		"messages[].content[].tool_use.cache_control":                   {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no cache-control field"},
		"messages[].content[].tool_result.cache_control":                {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no cache-control field"},
		"messages[].content[].tool_result.content[].text.cache_control": {Decision: Unsupported, Class: Hint, Reason: "OpenAI Chat has no cache-control field"},
		"messages[].content[].tool_result.is_error":                     {Decision: Unsupported, Class: Content, Reason: "OpenAI Chat tool messages have no error flag", MatchValues: []any{true}, FallbackClass: Hint},
		"messages[].content[].type":                                     {Decision: Unsupported, Class: Content, Reason: "OpenAI Chat does not accept unsupported content blocks", MatchValuePrefixes: []string{"audio", "file"}},
	},
	{endpoint: "chat.completions", schema: filterapi.APISchemaOpenAI}:      {},
	{endpoint: "chat.completions", schema: filterapi.APISchemaAWSOpenAI}:   {},
	{endpoint: "chat.completions", schema: filterapi.APISchemaAzureOpenAI}: {},
	{endpoint: "chat.completions", schema: filterapi.APISchemaAWSAnthropic}: {
		"messages[].assistant.content[].redacted_thinking": anthropicRedactedContentRow,
		"messages[].assistant.thinking_blocks[]":           skippedSidecarRow,
		"stop":                                             {Decision: Mapped},
		"parallel_tool_calls":                              {Decision: Mapped},
		"messages[].tool.tool_call_id":                     {Decision: Mapped},
		"messages[].content[].file":                        {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support file content", TranslatorRefuses: true, MatchRoles: []string{"user"}},
		"messages[].content[].input_audio":                 {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support input audio", TranslatorRefuses: true, MatchRoles: []string{"user"}},
		"messages[].assistant.content[].image_url":         {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not carry assistant images", TranslatorRefuses: true},
		"thinking.enabled.includeThoughts":                 {Decision: Unsupported, Class: Hint, Reason: "Anthropic Messages has no thought-output control"},
		"tools[].function.cache_control.ttl":               {Decision: Unsupported, Class: Hint, Reason: "Anthropic Messages tool cache control has no TTL"},
		"response_format.json_object":                      {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not support JSON object response format", TranslatorRefuses: true},
		"response_format.text":                             {Decision: Unsupported, Class: Hint, Reason: "Anthropic Messages ignores unconstrained text format"},
		"service_tier":                                     {Decision: Unsupported, Class: Hint, Reason: "Anthropic Messages on Bedrock has no OpenAI service tier field"},
		"tools[].custom":                                   {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support custom tools", TranslatorRefuses: true},
		"tools[].google_search":                            {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support google_search tools", TranslatorRefuses: true},
		"tools[].enterprise_search":                        {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support enterprise_search tools", TranslatorRefuses: true},
		"tools[].image_generation":                         {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support image_generation tools", TranslatorRefuses: true},
		"reasoning_effort": {Decision: Mapped, ModelGate: &ModelGate{
			SupportedModels: []string{"opus-4-5", "opus-4-6", "opus-4-7", "opus-4-8", "opus-5", "opus-5-5", "sonnet-4-6", "sonnet-5", "sonnet-5-5", "haiku-5-5", "fable-5", "mythos-5", "mythos-preview"},
			FallbackClass:   Hint,
			FallbackReason:  "Anthropic reasoning effort is unavailable for this model on Bedrock",
			Refuses:         anthropicEffortRefuses,
		}},
		"response_format.json_schema": {Decision: Mapped, ModelGate: &ModelGate{
			SupportedModels: []string{"opus-4-5", "sonnet-4-5", "haiku-4-5", "opus-4-6", "sonnet-4-6"},
			FallbackClass:   OutputContract,
			FallbackReason:  "Anthropic structured output is unavailable for this model on Bedrock",
		}, TranslatorRefuses: true},
		"structured_outputs.json": {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not apply structured output"},
		"guided_json":             {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not apply guided JSON output"},
		"guided_regex":            {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not apply guided regex output", IgnoreValues: []any{""}},
		"guided_choice":           {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not apply guided choice output"},
		"modalities[]":            {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not support audio output", MatchValuePrefixes: []string{"audio"}, FallbackClass: Hint},
	},
	{endpoint: "chat.completions", schema: filterapi.APISchemaGCPAnthropic}: {
		"messages[].assistant.content[].redacted_thinking": anthropicRedactedContentRow,
		"messages[].assistant.thinking_blocks[]":           skippedSidecarRow,
		"stop":                                             {Decision: Mapped},
		"parallel_tool_calls":                              {Decision: Mapped},
		"messages[].tool.tool_call_id":                     {Decision: Mapped},
		"messages[].content[].file":                        {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support file content", TranslatorRefuses: true, MatchRoles: []string{"user"}},
		"messages[].content[].input_audio":                 {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support input audio", TranslatorRefuses: true, MatchRoles: []string{"user"}},
		"messages[].assistant.content[].image_url":         {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not carry assistant images", TranslatorRefuses: true},
		"thinking.enabled.includeThoughts":                 {Decision: Unsupported, Class: Hint, Reason: "Anthropic Messages has no thought-output control"},
		"tools[].function.cache_control.ttl":               {Decision: Unsupported, Class: Hint, Reason: "Anthropic Messages tool cache control has no TTL"},
		"response_format.json_object":                      {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not support JSON object response format", TranslatorRefuses: true},
		"response_format.text":                             {Decision: Unsupported, Class: Hint, Reason: "Anthropic Messages ignores unconstrained text format"},
		"service_tier":                                     {Decision: Unsupported, Class: Hint, Reason: "Anthropic Messages on Vertex AI has no OpenAI service tier field"},
		"tools[].custom":                                   {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support custom tools", TranslatorRefuses: true},
		"tools[].google_search":                            {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support google_search tools", TranslatorRefuses: true},
		"tools[].enterprise_search":                        {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support enterprise_search tools", TranslatorRefuses: true},
		"tools[].image_generation":                         {Decision: Unsupported, Class: Content, Reason: "Anthropic Messages does not support image_generation tools", TranslatorRefuses: true},
		"reasoning_effort": {Decision: Mapped, ModelGate: &ModelGate{
			SupportedModels: []string{"opus-4-5", "opus-4-6", "opus-4-7", "opus-4-8", "opus-5", "opus-5-5", "sonnet-4-6", "sonnet-5", "sonnet-5-5", "haiku-5-5", "fable-5", "mythos-5", "mythos-preview"},
			FallbackClass:   Hint,
			FallbackReason:  "Anthropic reasoning effort is unavailable for this model on Vertex AI",
			Refuses:         anthropicEffortRefuses,
		}},
		"response_format.json_schema": {Decision: Mapped, ModelGate: &ModelGate{
			SupportedModels: []string{"opus-4-5", "sonnet-4-5", "haiku-4-5", "opus-4-6", "sonnet-4-6", "opus-4-7", "opus-4-8", "opus-5", "opus-5-5", "sonnet-5", "sonnet-5-5", "haiku-5-5", "fable-5", "mythos-5", "mythos-preview"},
			FallbackClass:   OutputContract,
			FallbackReason:  "Anthropic structured output is unavailable for this model on Vertex AI",
		}, TranslatorRefuses: true},
		"structured_outputs.json": {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not apply structured output"},
		"guided_json":             {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not apply guided JSON output"},
		"guided_regex":            {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not apply guided regex output", IgnoreValues: []any{""}},
		"guided_choice":           {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not apply guided choice output"},
		"modalities[]":            {Decision: Unsupported, Class: OutputContract, Reason: "Anthropic Messages does not support audio output", MatchValuePrefixes: []string{"audio"}, FallbackClass: Hint},
	},
	{endpoint: "chat.completions", schema: filterapi.APISchemaAWSBedrock}: {
		"messages[].assistant.content[].redacted_thinking": {
			Decision: Unsupported, Class: Content, Reason: "Converse translation accepts only base64 redacted thinking", TranslatorRefuses: true,
			MatchModelValue: func(_, _ string, value any) bool { return nonBase64RedactedContent(value) },
		},
		"service_tier":              {Decision: Mapped},
		"tools[].custom.custom":     {Decision: Unsupported, Class: Content, Reason: "Converse does not support custom tools"},
		"messages[].content[].file": {Decision: Unsupported, Class: Content, Reason: "Converse translation does not carry file content"},
		"messages[].content[].image_url.url": {
			Decision: Unsupported, Class: Content, Reason: "Converse translation accepts only data URI images", TranslatorRefuses: true,
			MatchModelValue: func(_, _ string, value any) bool { url, _ := value.(string); return !strings.HasPrefix(url, "data:") },
			MatchRoles:      []string{"user"},
		},
		"messages[].content[].input_audio":       {Decision: Unsupported, Class: Content, Reason: "Converse translation does not carry input audio"},
		"messages[].tool.tool_call_id":           {Decision: Mapped},
		"tool_choice":                            {Decision: Unsupported, Class: OutputContract, Reason: "Converse cannot disable tool use or force a named tool on this model", MatchModelValue: converseDropsToolChoice, MootWhen: map[string]any{"tools": nil}},
		"parallel_tool_calls":                    {Decision: Unsupported, Class: OutputContract, Reason: "Converse does not preserve serial tool use", MatchValues: []any{false}, FallbackClass: Hint, MootWhen: map[string]any{"tools": nil}},
		"response_format.json_schema":            {Decision: Unsupported, Class: OutputContract, Reason: "Converse translation does not apply structured output"},
		"response_format.json_object":            {Decision: Unsupported, Class: OutputContract, Reason: "Converse translation does not apply JSON output"},
		"response_format.text":                   {Decision: Unsupported, Class: Hint, Reason: "Converse ignores unconstrained text format"},
		"tools[].function.eager_input_streaming": {Decision: Unsupported, Class: Hint, Reason: "Converse has no eager tool input streaming"},
		"thinking.enabled.includeThoughts":       {Decision: Unsupported, Class: Hint, Reason: "Converse has no thought-output control"},
		"tools[].function.strict":                {Decision: Unsupported, Class: OutputContract, Reason: "Converse does not preserve strict function contracts", MatchValues: []any{true}, FallbackClass: Hint},
		"tools[].function.function.strict":       {Decision: Unsupported, Class: OutputContract, Reason: "Converse does not preserve strict function contracts", MatchValues: []any{true}, FallbackClass: Hint},
		"structured_outputs.json":                {Decision: Unsupported, Class: OutputContract, Reason: "Converse does not apply structured output"},
		"guided_json":                            {Decision: Unsupported, Class: OutputContract, Reason: "Converse does not apply guided JSON output"},
		"guided_regex":                           {Decision: Unsupported, Class: OutputContract, Reason: "Converse does not apply guided regex output", IgnoreValues: []any{""}},
		"guided_choice":                          {Decision: Unsupported, Class: OutputContract, Reason: "Converse does not apply guided choice output"},
		"modalities[]":                           {Decision: Unsupported, Class: OutputContract, Reason: "Converse does not support audio output", MatchValuePrefixes: []string{"audio"}, FallbackClass: Hint},
		"tools[].google_search":                  {Decision: Unsupported, Class: Content, Reason: "Converse does not run built-in search tools"},
		"tools[].enterprise_search":              {Decision: Unsupported, Class: Content, Reason: "Converse does not run built-in search tools"},
		"tools[].web_search_20260209":            {Decision: Unsupported, Class: Content, Reason: "Converse does not run built-in search tools"},
		"tools[].image_generation":               {Decision: Unsupported, Class: Content, Reason: "Converse does not run built-in image generation"},
		"messages[].assistant.thinking_blocks[].redacted_thinking.data": {
			Decision: Unsupported, Class: Content, Reason: "Converse replays only base64 redacted thinking", TranslatorRefuses: true,
			MatchModelValue: func(_, _ string, value any) bool { return !isBase64String(value) },
			MatchMessage:    func(message map[string]any) bool { return !hasInlineThinking(message["content"]) },
		},
		"messages[].assistant.content[].image_url":        {Decision: Unsupported, Class: Content, Reason: "Converse translation does not carry assistant images"},
		"messages[].assistant.thinking_blocks[]":          skippedSidecarRow,
		"messages[].content[].cache_control.ttl":          {Decision: Unsupported, Class: Hint, Reason: "Converse cache points have no TTL"},
		"messages[].tool.cache_control":                   {Decision: Unsupported, Class: Hint, Reason: "Converse translation drops tool message cache control"},
		"messages[].assistant.tool_calls[].cache_control": {Decision: Unsupported, Class: Hint, Reason: "Converse translation drops tool call cache control"},
		"tools[].function.cache_control.ttl":              {Decision: Unsupported, Class: Hint, Reason: "Converse cache points have no TTL"},
	},
	{endpoint: "chat.completions", schema: filterapi.APISchemaGCPVertexAI}: {
		"response_format":                                  {Decision: Mapped},
		"stop":                                             {Decision: Mapped},
		"messages[].content[].file":                        {Decision: Mapped},
		"messages[].content[].input_audio":                 {Decision: Mapped},
		"messages[].assistant.content[].refusal":           {Decision: Unsupported, Class: Content, Reason: "Vertex AI does not carry assistant refusal content", MatchModelValue: nonEmptyBlockField("refusal")},
		"structured_outputs.json":                          {Decision: Mapped},
		"structured_outputs.regex":                         {Decision: Mapped},
		"structured_outputs.choice":                        {Decision: Mapped},
		"service_tier":                                     {Decision: Unsupported, Class: Hint, Reason: "Vertex AI has no service tier field"},
		"tools[].custom":                                   {Decision: Unsupported, Class: Content, Reason: "Vertex AI does not support custom tools", TranslatorRefuses: true},
		"tools[].image_generation":                         {Decision: Unsupported, Class: Content, Reason: "Vertex AI does not support image generation tools", TranslatorRefuses: true},
		"tools[].web_search_20260209":                      {Decision: Unsupported, Class: Content, Reason: "Vertex AI does not support Anthropic web search tools", TranslatorRefuses: true},
		"messages[].content[].file.file_id":                {Decision: Unsupported, Class: Content, Reason: "Vertex AI translation does not resolve file IDs", TranslatorRefuses: true, MatchRoles: []string{"user"}, IgnoreValues: []any{""}},
		"thinking.enabled.display":                         {Decision: Unsupported, Class: Hint, Reason: "Vertex AI does not apply the thinking display setting", IgnoreValues: []any{""}},
		"thinking.adaptive.display":                        {Decision: Unsupported, Class: Hint, Reason: "Vertex AI does not apply the thinking display setting", IgnoreValues: []any{""}},
		"messages[].assistant.tool_calls[].custom":         {Decision: Unsupported, Class: Content, Reason: "Vertex AI does not support custom tools", TranslatorRefuses: true},
		"messages[].assistant.content[].redacted_thinking": {Decision: Unsupported, Class: Content, Reason: "Vertex AI translation does not accept inline redacted thinking", TranslatorRefuses: true},
		"parallel_tool_calls":                              {Decision: Unsupported, Class: OutputContract, Reason: "Vertex AI does not preserve serial tool use", MatchValues: []any{false}, FallbackClass: Hint, MootWhen: map[string]any{"tool_choice": "none", "tools": noFunctionTools{}}},
		"messages[].assistant.thinking_blocks[].redacted_thinking.data": {Decision: Unsupported, Class: Content, Reason: "Vertex AI translation does not replay redacted thinking", IgnoreValues: []any{""}},
		"messages[].assistant.thinking_blocks[].thinking.thinking":      {Decision: Unsupported, Class: Hint, Reason: "Vertex AI translation does not replay thought summaries", MatchModelValue: hasThinkingText},
		"tools[].function.strict":                                       {Decision: Unsupported, Class: OutputContract, Reason: "Vertex AI does not preserve strict function contracts", MatchValues: []any{true}, FallbackClass: Hint, MootWhen: map[string]any{"tool_choice": "none"}},
		"modalities[]":                                                  {Decision: Unsupported, Class: OutputContract, Reason: "Vertex AI does not support audio output", MatchValuePrefixes: []string{"audio"}, FallbackClass: Hint},
		"tools[].function.function.strict":                              {Decision: Unsupported, Class: OutputContract, Reason: "Vertex AI does not preserve strict function contracts", MatchValues: []any{true}, FallbackClass: Hint, MootWhen: map[string]any{"tool_choice": "none"}},
		"messages[].assistant.thinking_blocks[]":                        vertexUnreplayedSignatureRow,
		"messages[].assistant.content[].thinking.signature":             vertexUnreplayedInlineSignatureRow,
		"messages[].content[].cache_control":                            {Decision: Unsupported, Class: Hint, Reason: "Vertex AI has no cache-control field"},
		"messages[].tool.cache_control":                                 {Decision: Unsupported, Class: Hint, Reason: "Vertex AI has no cache-control field"},
		"messages[].assistant.tool_calls[].cache_control":               {Decision: Unsupported, Class: Hint, Reason: "Vertex AI has no cache-control field"},
		"tools[].function.cache_control":                                {Decision: Unsupported, Class: Hint, Reason: "Vertex AI has no cache-control field"},
		"messages[].assistant.content[].image_url":                      {Decision: Unsupported, Class: Content, Reason: "Vertex AI does not carry assistant images", TranslatorRefuses: true},
		"tools[].function.eager_input_streaming":                        {Decision: Unsupported, Class: Hint, Reason: "Vertex AI has no eager tool input streaming"},
		"reasoning_effort": {Decision: Mapped, ModelGate: &ModelGate{
			SupportedModels: []string{"gemini-3", "gemini-4"},
			FallbackClass:   Hint,
			FallbackReason:  "Vertex AI reasoning effort is unavailable for this model",
			FeatureModel:    internalapi.GCPFeatureModel,
			Refuses:         geminiEffortRefuses,
		}},
		"generationConfig.media_resolution": {
			Decision: Unsupported, Class: Hint, Reason: "Vertex AI applies media resolution only on Gemini 3 and later", IgnoreValues: []any{""},
			MatchModelValue: func(model, _ string, _ any) bool {
				return !translator.MediaResolutionAvailable(internalapi.GCPFeatureModel(model))
			},
		},
	},
	{endpoint: "embeddings", schema: filterapi.APISchemaAWSBedrock}: {
		"encoding_format": {Decision: Unsupported, Class: OutputContract, Reason: "Bedrock embedding responses use float vectors", MatchValuePrefixes: []string{"base64"}, FallbackClass: Hint},
		"messages":        {Decision: Unsupported, Class: Content, Reason: "Bedrock Titan embeddings take only input", TranslatorRefuses: true},
		"title":           {Decision: Unsupported, Class: Content, Reason: "Bedrock Titan embeddings have no document title", IgnoreValues: []any{""}},
		"task_type":       {Decision: Unsupported, Class: OutputContract, Reason: "Bedrock Titan embeddings have no task type", IgnoreValues: []any{""}},
		"auto_truncate":   {Decision: Unsupported, Class: Hint, Reason: "Bedrock Titan embeddings have no truncation switch"},
		"user":            {Decision: Unsupported, Class: Hint, Reason: "Bedrock Titan embeddings have no end-user field", IgnoreValues: []any{""}},
		"input": {
			Decision: Unsupported, Class: Content, Reason: "Bedrock Titan embeddings take one text input", TranslatorRefuses: true,
			MatchModelValue: func(_, _ string, value any) bool { return !singleTextInput(value) },
		},
	},
	{endpoint: "embeddings", schema: filterapi.APISchemaGCPVertexAI}: {
		"encoding_format":                       {Decision: Unsupported, Class: OutputContract, Reason: "Vertex AI embedding responses use float vectors", MatchValuePrefixes: []string{"base64"}, FallbackClass: Hint},
		"user":                                  {Decision: Unsupported, Class: Hint, Reason: "Vertex AI embeddings have no end-user field", IgnoreValues: []any{""}},
		"messages[].content[].audio_url":        {Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings do not carry URL audio content", MatchRoles: []string{"user"}},
		"messages[].content[].video_url":        {Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings do not carry URL video content", MatchRoles: []string{"user"}},
		"messages[].content[].image_url.detail": {Decision: Unsupported, Class: Hint, Reason: "Vertex AI embeddings have no media resolution", IgnoreValues: []any{""}},
		"messages": {
			Decision: Unsupported, Class: Content, Reason: "Vertex AI predict embedding models take only input", TranslatorRefuses: true,
			MatchModelValue: func(model, _ string, _ any) bool { return !vertexEmbedContentModel(model) },
		},
		"input": {
			Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings take text inputs, and object inputs only on predict models", TranslatorRefuses: true,
			MatchModelValue: func(model, _ string, value any) bool {
				return vertexRefusesInput(vertexEmbedContentModel(model), value)
			},
		},
		"messages[].assistant.tool_calls":        {Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings use only user messages", IgnoreValues: []any{[]any{}}},
		"messages[].assistant.audio":             {Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings use only user messages"},
		"messages[].assistant.refusal":           {Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings use only user messages", IgnoreValues: []any{""}},
		"messages[].assistant.reasoning_content": {Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings use only user messages", IgnoreValues: []any{"", nil}},
		"messages[].assistant.thinking_blocks":   {Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings use only user messages", IgnoreValues: []any{[]any{}}},
		"input[].title": {
			Decision: Unsupported, Class: Content, Reason: "Vertex AI predict embeddings drop item titles unless the task type is RETRIEVAL_DOCUMENT, and a global title replaces them", IgnoreValues: []any{""},
			MatchModelValue: func(model, _ string, _ any) bool { return !vertexEmbedContentModel(model) },
			MatchRequest:    vertexDropsItemTitle,
		},
		"messages[].assistant.function_call": {Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings use only user messages"},
		"messages[].content[].file.file_id": {
			Decision: Unsupported, Class: Content, Reason: "Vertex AI translation does not resolve file IDs", TranslatorRefuses: true,
			MatchRoles: []string{"user"}, IgnoreValues: []any{""},
		},
		"messages[].content": {
			Decision: Unsupported, Class: Content, Reason: "Vertex AI embeddings use only user messages",
			MatchRoles: []string{"system", "developer", "assistant", "tool", "function"}, IgnoreValues: []any{"", []any{}},
		},
	},
}

// FieldCoverageFor returns the input-field contract for a translator selected by endpoint and backend schema.
func FieldCoverageFor(endpoint string, schema filterapi.VersionedAPISchema) (map[string]FieldCoverage, bool) {
	coverage, ok := translatorFieldCoverage[coverageKey{endpoint: endpoint, schema: schema.Name}]
	return coverage, ok
}

// FieldCoverage returns the field contract for the Messages endpoint.
func (MessagesEndpointSpec) FieldCoverage(schema filterapi.VersionedAPISchema) (map[string]FieldCoverage, bool) {
	return FieldCoverageFor("messages", schema)
}

// FieldCoverage returns the field contract for the Chat Completions endpoint.
func (ChatCompletionsEndpointSpec) FieldCoverage(schema filterapi.VersionedAPISchema) (map[string]FieldCoverage, bool) {
	return FieldCoverageFor("chat.completions", schema)
}

// FieldCoverage returns the field contract for the Embeddings endpoint.
func (EmbeddingsEndpointSpec) FieldCoverage(schema filterapi.VersionedAPISchema) (map[string]FieldCoverage, bool) {
	return FieldCoverageFor("embeddings", schema)
}

// CoverageResult contains unsupported paths found in one request.
type CoverageResult struct {
	Rejected []string
	Ignored  []string
}

// AssessFieldCoverage rejects Content and OutputContract fields the translator refuses, or all of them when strict, and ignores the rest.
func AssessFieldCoverage(body []byte, coverage map[string]FieldCoverage, modelName string, strict bool) (CoverageResult, error) {
	var request any
	if err := json.Unmarshal(body, &request); err != nil {
		return CoverageResult{}, err
	}
	object, _ := request.(map[string]any)
	bodyModel, _ := object["model"].(string)
	var result CoverageResult
	for path := range coverage {
		row := coverage[path]
		if row.mootIn(request) || (row.MatchRequest != nil && !row.MatchRequest(object)) {
			continue
		}
		scope := request
		if len(row.MatchRoles) > 0 || row.MatchMessage != nil {
			scope = messagesWhere(request, func(message map[string]any) bool {
				role, _ := message["role"].(string)
				return (len(row.MatchRoles) == 0 || slices.Contains(row.MatchRoles, role)) &&
					(row.MatchMessage == nil || row.MatchMessage(message))
			})
		}
		parts := strings.Split(path, ".")
		leaf := row.matchesValue
		if row.MatchModelValue != nil {
			model := cmp.Or(modelName, bodyModel)
			leaf = func(value any) bool { return row.matchesValue(value) && row.MatchModelValue(model, bodyModel, value) }
		}
		var matchedValues []any
		matched := pathMatches(scope, parts, func(value any) bool {
			if !leaf(value) {
				return false
			}
			matchedValues = append(matchedValues, value)
			return true
		}, row.MatchUntyped)
		if !matched {
			if row.FallbackClass == Hint && pathMatches(scope, parts, func(any) bool { return true }, row.MatchUntyped) {
				result.Ignored = append(result.Ignored, path)
			}
			continue
		}
		class := row.Class
		unsupported := row.Decision == Unsupported
		if row.ModelGate != nil {
			gateModel := modelName
			if row.ModelGate.FeatureModel != nil {
				gateModel = row.ModelGate.FeatureModel(modelName)
			}
			supported := false
			for _, model := range row.ModelGate.SupportedModels {
				supported = supported || strings.Contains(strings.ToLower(gateModel), strings.ToLower(model))
			}
			if supported {
				if row.ModelGate.Refuses != nil && slices.ContainsFunc(matchedValues, func(v any) bool { return row.ModelGate.Refuses(gateModel, v) }) {
					result.Rejected = append(result.Rejected, path)
				}
				continue
			}
			unsupported = true
			class = row.ModelGate.FallbackClass
		}
		if !unsupported {
			continue
		}
		switch {
		case (class == Content || class == OutputContract) && (strict || row.TranslatorRefuses):
			result.Rejected = append(result.Rejected, path)
		case class == Content, class == OutputContract, class == Hint:
			result.Ignored = append(result.Ignored, path)
		}
	}
	sort.Strings(result.Rejected)
	sort.Strings(result.Ignored)
	return result, nil
}

// converseDropsToolChoice mirrors openAIToolsToBedrockToolConfig: none is dropped, and a named string choice applies only to Claude.
func converseDropsToolChoice(model, bodyModel string, value any) bool {
	choice, _ := value.(string)
	switch choice {
	case "", "auto", "required":
		return false
	case "none":
		return true
	}
	// Mirrors openai_awsbedrock.go, which falls back to the body model when the override names no Claude model.
	if !strings.Contains(model, "claude") && bodyModel != "" {
		model = bodyModel
	}
	return !strings.Contains(model, "anthropic") || !strings.Contains(model, "claude")
}

// anthropicRedactedContentRow mirrors RedactedContentUnion: base64 strings decode to bytes, which Anthropic translation refuses.
// skippedSidecarRow covers thinking_blocks the translators skip because the content holds inline thinking.
var skippedSidecarRow = FieldCoverage{
	Decision: Unsupported, Class: Content, Reason: "thinking_blocks are not replayed when the content holds thinking",
	MatchMessage: skipsDistinctSidecar,
	MatchModelValue: func(_, _ string, value any) bool {
		block, _ := value.(map[string]any)
		key, _ := sidecarKey(block)
		return key != ""
	},
}

// vertexUnreplayedSignatureRow and vertexUnreplayedInlineSignatureRow cover thought signatures assistantMsgToGeminiParts replays nowhere.
var (
	vertexUnreplayedSignatureRow = FieldCoverage{
		Decision: Unsupported, Class: Content, Reason: "Vertex AI replays one thought signature per assistant turn",
		MatchMessage: func(message map[string]any) bool { return unreplayedSignatures(message, false) },
	}
	vertexUnreplayedInlineSignatureRow = FieldCoverage{
		Decision: Unsupported, Class: Content, Reason: "Vertex AI replays one thought signature per assistant turn", IgnoreValues: []any{""},
		MatchMessage: func(message map[string]any) bool { return unreplayedSignatures(message, true) },
	}
)

// unreplayedSignatures mirrors assistantMsgToGeminiParts: the first signature (inline, else thinking_blocks) goes on
// the first tool call; without tool calls, each thinking part with text keeps its own, or else the first part gets it.
// It reports a signature of the inline thinking parts or of thinking_blocks that none of these carries.
func unreplayedSignatures(message map[string]any, inlineOnly bool) bool {
	var sidecar, inline, onParts []string
	blocks, _ := message["thinking_blocks"].([]any)
	for _, item := range blocks {
		block, _ := item.(map[string]any)
		if signature, _ := block["signature"].(string); signature != "" {
			sidecar = append(sidecar, signature)
		}
	}
	parts, ok := message["content"].([]any)
	if !ok {
		parts = []any{message["content"]}
	}
	hasParts := false
	for _, part := range parts {
		if text, isText := part.(string); isText {
			hasParts = hasParts || text != ""
			continue
		}
		block, _ := part.(map[string]any)
		text, _ := block["text"].(string)
		signature, _ := block["signature"].(string)
		switch block["type"] {
		case "text":
			hasParts = hasParts || text != ""
		case "thinking":
			hasParts = hasParts || text != ""
			if signature != "" {
				inline = append(inline, signature)
				if text != "" {
					onParts = append(onParts, signature)
				}
			}
		}
	}
	chosen := ""
	if all := append(slices.Clone(inline), sidecar...); len(all) > 0 {
		chosen = all[0]
	}
	replayed := onParts
	if toolCalls, _ := message["tool_calls"].([]any); len(toolCalls) > 0 {
		replayed = []string{chosen}
	} else if len(replayed) == 0 && hasParts {
		replayed = []string{chosen}
	}
	candidates := sidecar
	if inlineOnly {
		candidates = inline
	}
	return slices.ContainsFunc(candidates, func(signature string) bool { return !slices.Contains(replayed, signature) })
}

// toolResultHasContent reports a tool_result block that carries model-facing content: non-empty text or any non-text block.
func toolResultHasContent(block any) bool {
	object, _ := block.(map[string]any)
	content := object["content"]
	if text, ok := content.(string); ok {
		return text != ""
	}
	items, _ := content.([]any)
	return slices.ContainsFunc(items, func(item any) bool {
		entry, _ := item.(map[string]any)
		text, _ := entry["text"].(string)
		return entry["type"] != "text" || text != ""
	})
}

// skipsDistinctSidecar reports inline thinking beside a sidecar block whose opaque value the content lacks.
func skipsDistinctSidecar(message map[string]any) bool {
	if !hasInlineThinking(message["content"]) {
		return false
	}
	parts, ok := message["content"].([]any)
	if !ok {
		parts = []any{message["content"]}
	}
	blocks, _ := message["thinking_blocks"].([]any)
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		key, field := sidecarKey(block)
		if key == "" || slices.ContainsFunc(parts, func(part any) bool {
			inline, _ := part.(map[string]any)
			v, _ := inline[field].(string)
			return v == key
		}) {
			continue
		}
		return true
	}
	return false
}

// sidecarKey returns the opaque value a replayed block carries and the inline field holding the same value.
func sidecarKey(block map[string]any) (string, string) {
	switch block["type"] {
	case "redacted_thinking":
		data, _ := block["data"].(string)
		return data, "redactedContent"
	case "thinking":
		signature, _ := block["signature"].(string)
		return signature, "signature"
	}
	return "", ""
}

var anthropicRedactedContentRow = FieldCoverage{
	Decision: Unsupported, Class: Content, Reason: "Anthropic Messages translation accepts only non-base64 redacted thinking", TranslatorRefuses: true,
	MatchModelValue: func(_, _ string, value any) bool { return base64RedactedContent(value) },
}

func base64RedactedContent(block any) bool {
	text, ok := redactedContent(block)
	return ok && isBase64String(text)
}

// nonBase64RedactedContent excludes an absent redactedContent, which Converse translation skips instead of refusing.
func nonBase64RedactedContent(block any) bool {
	text, ok := redactedContent(block)
	return ok && !isBase64String(text)
}

func redactedContent(block any) (string, bool) {
	object, _ := block.(map[string]any)
	text, ok := object["redactedContent"].(string)
	return text, ok
}

func isBase64String(value any) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(text)
	return err == nil
}

// singleTextInput mirrors openAIToAWSBedrockTranslatorV1Embedding: a string or a one-string array.
func singleTextInput(value any) bool {
	if values, ok := value.([]any); ok && len(values) == 1 {
		value = values[0]
	}
	_, ok := value.(string)
	return ok
}

// vertexRefusesInput mirrors collectInputTexts (embedContent) and setInstances (predict) in openai_gcpvertexai_embeddings.go.
func vertexRefusesInput(embedContent bool, value any) bool {
	items := []any{value}
	if values, ok := value.([]any); ok {
		items = values
	}
	for _, item := range items {
		switch item.(type) {
		case string:
		case map[string]any:
			if embedContent {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// vertexDropsItemTitle reports an input item whose title openAIEmbeddingToGeminiMessage clears or replaces with the
// global title.
func vertexDropsItemTitle(request map[string]any) bool {
	globalTaskType, _ := request["task_type"].(string)
	globalTitle, _ := request["title"].(string)
	items := []any{request["input"]}
	if values, ok := request["input"].([]any); ok {
		items = values
	}
	return slices.ContainsFunc(items, func(item any) bool {
		object, _ := item.(map[string]any)
		title, _ := object["title"].(string)
		taskType, _ := object["task_type"].(string)
		if title == "" || title == globalTitle {
			return false
		}
		return globalTitle != "" || translator.VertexEmbeddingDropsItemTitle(openai.EmbeddingTaskType(cmp.Or(globalTaskType, taskType)), "")
	})
}

// vertexEmbedContentModel mirrors isEmbedContentModel in internal/translator/openai_gcpvertexai_embeddings.go.
func vertexEmbedContentModel(model string) bool {
	return strings.Contains(model, "gemini") && model != "gemini-embedding-001"
}

// noFunctionTools as a MootWhen value matches a tools array without function tools.
type noFunctionTools struct{}

func (row *FieldCoverage) mootIn(request any) bool {
	object, _ := request.(map[string]any)
	for key, value := range row.MootWhen {
		field := object[key]
		if _, ok := value.(noFunctionTools); ok {
			items, _ := field.([]any)
			if !slices.ContainsFunc(items, func(item any) bool { tool, _ := item.(map[string]any); return tool["type"] == "function" }) {
				return true
			}
		} else if value == nil {
			if items, _ := field.([]any); len(items) == 0 {
				return true
			}
		} else if reflect.DeepEqual(field, value) {
			return true
		}
	}
	return false
}

func (row *FieldCoverage) matchesValue(value any) bool {
	if slices.ContainsFunc(row.IgnoreValues, func(ignored any) bool { return reflect.DeepEqual(value, ignored) }) {
		return false
	}
	if len(row.MatchValuePrefixes) == 0 && len(row.MatchValues) == 0 {
		return true
	}
	text, isText := value.(string)
	return slices.ContainsFunc(row.MatchValuePrefixes, func(prefix string) bool { return isText && strings.HasPrefix(text, prefix) }) ||
		slices.ContainsFunc(row.MatchValues, func(match any) bool { return reflect.DeepEqual(value, match) })
}

// FieldCoverageProvider exposes the contract associated with a selected endpoint translator.
type FieldCoverageProvider interface {
	FieldCoverage(filterapi.VersionedAPISchema) (map[string]FieldCoverage, bool)
}

func messagesWhere(request any, keep func(map[string]any) bool) any {
	object, _ := request.(map[string]any)
	messages, _ := object["messages"].([]any)
	var kept []any
	for _, item := range messages {
		message, _ := item.(map[string]any)
		if message != nil && keep(message) {
			kept = append(kept, message)
		}
	}
	return map[string]any{"messages": kept}
}

func pathMatches(value any, parts []string, leaf func(any) bool, matchUntyped bool) bool {
	if len(parts) == 0 {
		return value != nil && leaf(value)
	}
	part := parts[0]
	array := strings.HasSuffix(part, "[]")
	key := strings.TrimSuffix(part, "[]")
	object, ok := value.(map[string]any)
	if !ok {
		return false
	}

	child, hasChild := object[key]
	if !hasChild {
		// ToolUnion.UnmarshalJSON decodes an empty type as custom.
		if typ, _ := object["type"].(string); !array && matchUntyped && typ == "" {
			return pathMatches(object, parts[1:], leaf, false)
		}
		return !array && (object["type"] == key || object["role"] == key) &&
			pathMatches(object, parts[1:], leaf, matchUntyped)
	}
	if array {
		values, ok := child.([]any)
		if !ok {
			// StringOrAssistantRoleContentUnion also decodes a single content object.
			single, isObject := child.(map[string]any)
			if !isObject {
				return false
			}
			values = []any{single}
		}
		for _, item := range values {
			if pathMatches(item, parts[1:], leaf, matchUntyped) {
				return true
			}
		}
		return false
	}

	matched := false
	if len(parts) == 1 {
		matched = child != nil && leaf(child)
	} else {
		matched = pathMatches(child, parts[1:], leaf, matchUntyped)
	}
	if object["type"] == key || object["role"] == key {
		return pathMatches(object, parts[1:], leaf, matchUntyped) || matched
	}
	return matched
}

// hasInlineThinking mirrors the Converse translator, which replays thinking_blocks only when content holds no thinking.
func hasInlineThinking(content any) bool {
	parts, ok := content.([]any)
	if !ok {
		parts = []any{content}
	}
	for _, part := range parts {
		block, _ := part.(map[string]any)
		if typ, _ := block["type"].(string); typ == "thinking" || typ == "redacted_thinking" {
			return true
		}
	}
	return false
}

// reasoningFillsSignedBlock mirrors the translators, which use reasoning_content as the text of the
// only signed thinking block when that block has none and the content holds no thinking; Converse
// also needs it to be the only block.
func reasoningFillsSignedBlock(message map[string]any, converse bool) bool {
	blocks, _ := message["thinking_blocks"].([]any)
	if hasInlineThinking(message["content"]) || (converse && len(blocks) != 1) {
		return false
	}
	var signed []map[string]any
	for _, item := range blocks {
		block, _ := item.(map[string]any)
		if signature, _ := block["signature"].(string); block["type"] == "thinking" && signature != "" {
			signed = append(signed, block)
		}
	}
	if _, isText := message["reasoning_content"].(string); !isText || len(signed) != 1 {
		return false
	}
	text, _ := signed[0]["thinking"].(string)
	data, _ := signed[0]["data"].(string)
	return text == "" && data == ""
}

func hasUnsignedThinkingBlock(message map[string]any) bool {
	blocks, _ := message["thinking_blocks"].([]any)
	for _, item := range blocks {
		block, _ := item.(map[string]any)
		signature, _ := block["signature"].(string)
		text, _ := block["thinking"].(string)
		if block["type"] == "thinking" && signature == "" && text != "" {
			return true
		}
	}
	return false
}

// hasInlineThinkingPart reports whether one inline thinking part, array or singleton, satisfies match.
func hasInlineThinkingPart(message map[string]any, match func(text, signature string, hasText bool) bool) bool {
	parts, ok := message["content"].([]any)
	if !ok {
		parts = []any{message["content"]}
	}
	for _, part := range parts {
		block, _ := part.(map[string]any)
		text, hasText := block["text"].(string)
		signature, _ := block["signature"].(string)
		if block["type"] == "thinking" && match(text, signature, hasText) {
			return true
		}
	}
	return false
}

// textlessSigned matches the signature translators drop when Text is nil.
func textlessSigned(_, signature string, hasText bool) bool { return !hasText && signature != "" }

// unsignedWithText matches the text processAssistantContent drops without a signature.
func unsignedWithText(text, signature string, _ bool) bool { return text != "" && signature == "" }

// hasThinkingText reports a nonempty thinking string; the thinking.thinking path hands over the whole block.
var hasThinkingText = nonEmptyBlockField("thinking")

// nonEmptyBlockField matches a nonempty string, reading key when the path hands over the whole block.
func nonEmptyBlockField(key string) func(_, _ string, value any) bool {
	return func(_, _ string, value any) bool {
		if block, ok := value.(map[string]any); ok {
			value = block[key]
		}
		text, _ := value.(string)
		return text != ""
	}
}

// anthropicEffortRefuses mirrors mapReasoningEffortToOutputConfigEffort.
func anthropicEffortRefuses(_ string, value any) bool {
	switch value {
	case "", "low", "medium", "high", "xhigh", "max":
		return false
	}
	return true
}

// geminiEffortRefuses mirrors mapReasoningEffortToThinkingLevel.
func geminiEffortRefuses(model string, value any) bool {
	switch value {
	case "none", "minimal":
		return !strings.Contains(strings.ToLower(model), "flash")
	case "", "low", "medium", "high", "xhigh":
		return false
	}
	return true
}
