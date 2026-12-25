// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"cmp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
)

func TestModelGatedStructuredOutputCoverage(t *testing.T) {
	body := []byte(`{"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}}}`)
	coverage := map[string]FieldCoverage{
		"output_config.format": {Decision: Mapped, ModelGate: &ModelGate{
			SupportedModels: []string{"haiku-4-5"},
			FallbackClass:   OutputContract,
			FallbackReason:  "not supported",
		}},
	}
	for _, test := range []struct {
		model    string
		rejected bool
	}{
		{model: "claude-haiku-4-5-20251001"},
		{model: "unknown-model", rejected: true},
	} {
		result, err := AssessFieldCoverage(body, coverage, test.model, true)
		require.NoError(t, err)
		if test.rejected {
			require.Equal(t, []string{"output_config.format"}, result.Rejected)
		} else {
			require.Empty(t, result.Rejected)
		}
	}
}

func TestAssessTypeConditionedCoveragePath(t *testing.T) {
	coverage := map[string]FieldCoverage{
		"tools[].web_fetch_20250910.max_uses":                 {Decision: Unsupported, Class: Content},
		"messages[].content[].tool_result.content[].document": {Decision: Unsupported, Class: Content},
	}
	result, err := AssessFieldCoverage([]byte(`{"tools":[{"type":"web_fetch_20250910","max_uses":5},{"type":"function","name":"search"}],"messages":[{"content":[{"type":"tool_result","content":[{"type":"document","source":{"type":"text","data":"x"}}]},{"type":"text","text":"ok"}]}]}`), coverage, "", true)
	require.NoError(t, err)
	require.Equal(t, []string{"messages[].content[].tool_result.content[].document", "tools[].web_fetch_20250910.max_uses"}, result.Rejected)

	result, err = AssessFieldCoverage([]byte(`{"tools":[{"type":"function","name":"search"}],"messages":[{"content":[{"type":"text","text":"ok"}]}]}`), coverage, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
}

func TestAssessFieldCoverageByClass(t *testing.T) {
	coverage := map[string]FieldCoverage{
		"messages[].content[].document": {Decision: Unsupported, Class: Content, Reason: "not supported"},
		"thinking.type":                 {Decision: Unsupported, Class: Hint, Reason: "ignored"},
		"output_config.format":          {Decision: Mapped},
	}

	t.Run("empty request", func(t *testing.T) {
		result, err := AssessFieldCoverage([]byte(`{"messages":[]}`), coverage, "", true)
		require.NoError(t, err)
		require.Empty(t, result.Rejected)
		require.Empty(t, result.Ignored)
	})
	t.Run("reject content and ignore hint", func(t *testing.T) {
		result, err := AssessFieldCoverage([]byte(`{"messages":[{"content":[{"document":{"type":"text"}}]}],"thinking":{"type":"adaptive"}}`), coverage, "", true)
		require.NoError(t, err)
		require.Equal(t, []string{"messages[].content[].document"}, result.Rejected)
		require.Equal(t, []string{"thinking.type"}, result.Ignored)
	})
}

func TestAssessFieldCoverageStrictOnlyGatesFieldsTheTranslatorAccepts(t *testing.T) {
	coverage := map[string]FieldCoverage{
		"messages[].content[].document": {Decision: Unsupported, Class: Content, TranslatorRefuses: true},
		"tool_choice.none":              {Decision: Unsupported, Class: OutputContract},
		"thinking.type":                 {Decision: Unsupported, Class: Hint},
	}
	body := []byte(`{"messages":[{"content":[{"document":{"type":"text"}}]}],"tool_choice":{"type":"none"},"thinking":{"type":"adaptive"}}`)

	result, err := AssessFieldCoverage(body, coverage, "", false)
	require.NoError(t, err)
	require.Equal(t, []string{"messages[].content[].document"}, result.Rejected)
	require.Equal(t, []string{"thinking.type", "tool_choice.none"}, result.Ignored)

	result, err = AssessFieldCoverage(body, coverage, "", true)
	require.NoError(t, err)
	require.Equal(t, []string{"messages[].content[].document", "tool_choice.none"}, result.Rejected)
	require.Equal(t, []string{"thinking.type"}, result.Ignored)
}

func TestAssessFieldCoverageFixedRows(t *testing.T) {
	tests := []struct {
		name         string
		endpoint     string
		schema       filterapi.APISchemaName
		body         string
		wantRejected []string
		wantIgnored  []string
	}{
		{
			name:        "untyped Messages tool is a custom tool",
			endpoint:    "messages",
			schema:      filterapi.APISchemaAWSBedrock,
			body:        `{"tools":[{"name":"f","input_schema":{"type":"object"},"defer_loading":true}]}`,
			wantIgnored: []string{"tools[].custom.defer_loading"},
		},
		{
			name:     "Anthropic chat backend maps parallel_tool_calls",
			endpoint: "chat.completions",
			schema:   filterapi.APISchemaAWSAnthropic,
			body:     `{"parallel_tool_calls":false,"tools":[{"type":"function","function":{"name":"f"}}]}`,
		},
		{
			name:         "Converse drops chat file and audio content",
			endpoint:     "chat.completions",
			schema:       filterapi.APISchemaAWSBedrock,
			body:         `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"x"}},{"type":"input_audio","input_audio":{"data":"x","format":"wav"}}]}]}`,
			wantRejected: []string{"messages[].content[].file", "messages[].content[].input_audio"},
		},
		{
			name:         "Converse cannot honor tool_choice none",
			endpoint:     "chat.completions",
			schema:       filterapi.APISchemaAWSBedrock,
			body:         `{"tool_choice":"none","tools":[{"type":"function","function":{"name":"f"}}]}`,
			wantRejected: []string{"tool_choice"},
		},
		{
			name:     "Vertex tool_choice none satisfies serial tool use",
			endpoint: "chat.completions",
			schema:   filterapi.APISchemaGCPVertexAI,
			body:     `{"tool_choice":"none","parallel_tool_calls":false,"tools":[{"type":"function","function":{"name":"f"}}]}`,
		},
		{
			name:         "Vertex auto tool use still rejects serial tool use",
			endpoint:     "chat.completions",
			schema:       filterapi.APISchemaGCPVertexAI,
			body:         `{"tool_choice":"auto","parallel_tool_calls":false,"tools":[{"type":"function","function":{"name":"f"}}]}`,
			wantRejected: []string{"parallel_tool_calls"},
		},
		{
			name:         "Converse tool_choice none does not satisfy serial tool use",
			endpoint:     "chat.completions",
			schema:       filterapi.APISchemaAWSBedrock,
			body:         `{"tool_choice":"none","parallel_tool_calls":false,"tools":[{"type":"function","function":{"name":"f"}}]}`,
			wantRejected: []string{"parallel_tool_calls", "tool_choice"},
		},
		{
			name:     "Converse serial tool use without tools",
			endpoint: "chat.completions",
			schema:   filterapi.APISchemaAWSBedrock,
			body:     `{"tool_choice":"none","parallel_tool_calls":false}`,
		},
		{
			name:     "Vertex serial tool use with empty tools",
			endpoint: "chat.completions",
			schema:   filterapi.APISchemaGCPVertexAI,
			body:     `{"parallel_tool_calls":false,"tools":[]}`,
		},
		{
			name:     "Converse honors tool_choice auto",
			endpoint: "chat.completions",
			schema:   filterapi.APISchemaAWSBedrock,
			body:     `{"tool_choice":"auto","tools":[{"type":"function","function":{"name":"f"}}]}`,
		},
		{
			name:        "Converse accepts non-strict function tools",
			endpoint:    "chat.completions",
			schema:      filterapi.APISchemaAWSBedrock,
			body:        `{"tools":[{"type":"function","function":{"name":"f","strict":false}}]}`,
			wantIgnored: []string{"tools[].function.function.strict", "tools[].function.strict"},
		},
		{
			name:        "Vertex accepts non-strict function tools",
			endpoint:    "chat.completions",
			schema:      filterapi.APISchemaGCPVertexAI,
			body:        `{"tools":[{"type":"function","function":{"name":"f","strict":false}}]}`,
			wantIgnored: []string{"tools[].function.function.strict", "tools[].function.strict"},
		},
		{
			name:        "Messages accepts non-strict tools",
			endpoint:    "messages",
			schema:      filterapi.APISchemaAWSBedrock,
			body:        `{"tools":[{"name":"f","input_schema":{"type":"object"},"strict":false}]}`,
			wantIgnored: []string{"tools[].custom.strict", "tools[].strict"},
		},
		{
			name:         "Converse drops structured-output extensions",
			endpoint:     "chat.completions",
			schema:       filterapi.APISchemaAWSBedrock,
			body:         `{"structured_outputs":{"json":{"type":"object"}},"guided_json":{"type":"object"},"guided_regex":"x","guided_choice":["a"]}`,
			wantRejected: []string{"guided_choice", "guided_json", "guided_regex", "structured_outputs.json"},
		},
		{
			name:         "AWS Anthropic drops structured-output extensions",
			endpoint:     "chat.completions",
			schema:       filterapi.APISchemaAWSAnthropic,
			body:         `{"structured_outputs":{"json":{"type":"object"}},"guided_json":{"type":"object"},"guided_regex":"x","guided_choice":["a"]}`,
			wantRejected: []string{"guided_choice", "guided_json", "guided_regex", "structured_outputs.json"},
		},
		{
			name:         "GCP Anthropic drops structured-output extensions",
			endpoint:     "chat.completions",
			schema:       filterapi.APISchemaGCPAnthropic,
			body:         `{"structured_outputs":{"json":{"type":"object"}},"guided_json":{"type":"object"},"guided_regex":"x","guided_choice":["a"]}`,
			wantRejected: []string{"guided_choice", "guided_json", "guided_regex", "structured_outputs.json"},
		},
		{
			name:        "Converse accepts text output modality",
			endpoint:    "chat.completions",
			schema:      filterapi.APISchemaAWSBedrock,
			body:        `{"modalities":["text"]}`,
			wantIgnored: []string{"modalities", "modalities[]"},
		},
		{
			name:         "Converse rejects audio output modality",
			endpoint:     "chat.completions",
			schema:       filterapi.APISchemaAWSBedrock,
			body:         `{"modalities":["audio"]}`,
			wantRejected: []string{"modalities[]"},
			wantIgnored:  []string{"modalities"},
		},
		{
			name:        "Anthropic accepts text output modality",
			endpoint:    "chat.completions",
			schema:      filterapi.APISchemaAWSAnthropic,
			body:        `{"modalities":["text"]}`,
			wantIgnored: []string{"modalities", "modalities[]"},
		},
		{
			name:         "Anthropic rejects audio output modality",
			endpoint:     "chat.completions",
			schema:       filterapi.APISchemaAWSAnthropic,
			body:         `{"modalities":["audio"]}`,
			wantRejected: []string{"modalities[]"},
			wantIgnored:  []string{"modalities"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, found := FieldCoverageFor(tt.endpoint, filterapi.VersionedAPISchema{Name: tt.schema})
			require.True(t, found)
			result, err := AssessFieldCoverage([]byte(tt.body), rows, "custom-model", true)
			require.NoError(t, err)
			require.Equal(t, tt.wantRejected, result.Rejected)
			require.Equal(t, tt.wantIgnored, result.Ignored)
		})
	}
}

func TestAssessFieldCoverageReportsDroppedMediaAndStructuredOutput(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{
		filterapi.APISchemaAWSAnthropic,
		filterapi.APISchemaGCPAnthropic,
		filterapi.APISchemaAWSBedrock,
		filterapi.APISchemaGCPVertexAI,
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		t.Run(string(schema)+"/media URLs", func(t *testing.T) {
			result, err := AssessFieldCoverage([]byte(`{"messages":[{"role":"user","content":[{"type":"audio_url","audio_url":{"url":"https://example.com/audio.wav"}},{"type":"video_url","video_url":{"url":"https://example.com/video.mp4"}}]}]}`), rows, "", true)
			require.NoError(t, err)
			require.Equal(t, []string{"messages[].content[].audio_url", "messages[].content[].video_url"}, result.Rejected)
		})
		for _, tc := range []struct {
			field, value string
			vertexMapped bool
		}{
			{"json", `{"type":"object"}`, true},
			{"regex", `"x"`, true},
			{"choice", `["x"]`, true},
			{"grammar", `"x"`, false},
			{"structural_tag", `{"type":"structural_tag"}`, false},
			{"whitespace_pattern", `"x"`, false},
		} {
			t.Run(string(schema)+"/structured_outputs."+tc.field, func(t *testing.T) {
				body := []byte(`{"structured_outputs":{"` + tc.field + `":` + tc.value + `}}`)
				var strictWant, reportWant CoverageResult
				switch {
				case schema == filterapi.APISchemaGCPVertexAI && !tc.vertexMapped:
					strictWant.Rejected = []string{"structured_outputs." + tc.field}
					reportWant.Rejected = strictWant.Rejected
				case schema != filterapi.APISchemaGCPVertexAI:
					strictWant.Rejected = []string{"structured_outputs." + tc.field}
					reportWant.Ignored = strictWant.Rejected
				}
				strict, err := AssessFieldCoverage(body, rows, "", true)
				require.NoError(t, err)
				require.Equal(t, strictWant, strict)
				report, err := AssessFieldCoverage(body, rows, "", false)
				require.NoError(t, err)
				require.Equal(t, reportWant, report)
			})
		}
	}
}

func TestAssessFieldCoverageVertexRefusalContent(t *testing.T) {
	const path = "messages[].assistant.content[].refusal"
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"text","text":"answer"},{"type":"refusal","refusal":"cannot answer"}]}]}`)
	strict, err := AssessFieldCoverage(body, rows, "", true)
	require.NoError(t, err)
	require.Equal(t, CoverageResult{Rejected: []string{path}}, strict)
	report, err := AssessFieldCoverage(body, rows, "", false)
	require.NoError(t, err)
	require.Equal(t, CoverageResult{Ignored: []string{path}}, report)
}

func TestAssessFieldCoverageStrictlyRejectsDroppedSerialToolUse(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaOpenAI, filterapi.APISchemaAWSBedrock} {
		rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for _, tc := range []struct {
			name, path, body string
		}{
			{"auto", "tool_choice.auto.disable_parallel_tool_use", `{"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`},
			{"any", "tool_choice.any.disable_parallel_tool_use", `{"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"tool_choice":{"type":"any","disable_parallel_tool_use":true}}`},
			{"tool", "tool_choice.tool.disable_parallel_tool_use", `{"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"lookup","disable_parallel_tool_use":true}}`},
		} {
			t.Run(string(schema)+"/"+tc.name, func(t *testing.T) {
				result, err := AssessFieldCoverage([]byte(tc.body), rows, "", true)
				require.NoError(t, err)
				require.Equal(t, []string{tc.path}, result.Rejected)
			})
		}
	}
	rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI})
	require.True(t, found)
	result, err := AssessFieldCoverage([]byte(`{"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":false}}`), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Equal(t, []string{"tool_choice.auto.disable_parallel_tool_use"}, result.Ignored)
}

func TestAssessFieldCoverageToolResultErrorFlagOnlyRejectsTrue(t *testing.T) {
	rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI})
	require.True(t, found)
	const path = "messages[].content[].tool_result.is_error"
	for _, tc := range []struct {
		name       string
		body       string
		wantStrict CoverageResult
		wantReport CoverageResult
	}{
		{
			name:       "error tool result",
			body:       `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":"x","is_error":true}]}]}`,
			wantStrict: CoverageResult{Rejected: []string{path}},
			wantReport: CoverageResult{Ignored: []string{path}},
		},
		{
			name:       "explicit successful tool result",
			body:       `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":"x","is_error":false}]}]}`,
			wantStrict: CoverageResult{Ignored: []string{path}},
			wantReport: CoverageResult{Ignored: []string{path}},
		},
		{
			name: "omitted error flag",
			body: `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":"x"}]}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			strict, err := AssessFieldCoverage([]byte(tc.body), rows, "", true)
			require.NoError(t, err)
			require.Equal(t, tc.wantStrict, strict)
			report, err := AssessFieldCoverage([]byte(tc.body), rows, "", false)
			require.NoError(t, err)
			require.Equal(t, tc.wantReport, report)
		})
	}
}

func TestAssessFieldCoverageConverseDropsBuiltinSearchTools(t *testing.T) {
	for _, tc := range []struct{ path, tool string }{
		{"tools[].google_search", `{"type":"google_search"}`},
		{"tools[].enterprise_search", `{"type":"enterprise_search"}`},
		{"tools[].web_search_20260209", `{"type":"web_search_20260209","name":"web_search"}`},
		{"tools[].image_generation", `{"type":"image_generation"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
			require.True(t, found)
			body := `{"model":"m","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"f"}},` + tc.tool + `]}`
			strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Equal(t, []string{tc.path}, strict.Rejected)
			report, err := AssessFieldCoverage([]byte(body), rows, "", false)
			require.NoError(t, err)
			require.Equal(t, []string{tc.path}, report.Ignored)
		})
	}

	// A function tool alone stays accepted, and google_search is mapped on Vertex and passed through on OpenAI.
	functionOnly := `{"model":"m","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"f"}}]}`
	googleSearch := `{"model":"m","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"f"}},{"type":"google_search"}]}`
	for _, tc := range []struct {
		schema filterapi.APISchemaName
		body   string
	}{
		{filterapi.APISchemaAWSBedrock, functionOnly},
		{filterapi.APISchemaGCPVertexAI, googleSearch},
		{filterapi.APISchemaOpenAI, googleSearch},
	} {
		t.Run(string(tc.schema)+" accepts the tools", func(t *testing.T) {
			rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
			require.True(t, found)
			result, err := AssessFieldCoverage([]byte(tc.body), rows, "", true)
			require.NoError(t, err)
			require.Empty(t, result.Rejected)
			require.Empty(t, result.Ignored)
		})
	}
}

func TestAssessFieldCoverageAssistantAudioReferencesAreContent(t *testing.T) {
	const path = "messages[].assistant.audio"
	const body = `{"model":"m","messages":[{"role":"assistant","audio":{"id":"audio-1"},"content":"previous answer"},{"role":"user","content":"transcribe it"}]}`
	for _, schema := range []filterapi.APISchemaName{
		filterapi.APISchemaAWSBedrock,
		filterapi.APISchemaAWSAnthropic,
		filterapi.APISchemaGCPAnthropic,
		filterapi.APISchemaGCPVertexAI,
	} {
		t.Run(string(schema), func(t *testing.T) {
			rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
			require.True(t, found)
			strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Equal(t, []string{path}, strict.Rejected)
			report, err := AssessFieldCoverage([]byte(body), rows, "", false)
			require.NoError(t, err)
			require.Equal(t, []string{path}, report.Ignored)
		})
	}
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI})
	require.True(t, found)
	result, err := AssessFieldCoverage([]byte(body), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Empty(t, result.Ignored)
}

func TestAssessFieldCoverageDroppedSafetySettings(t *testing.T) {
	const body = `{"model":"m","messages":[{"role":"user","content":"hello"}],"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_ONLY_HIGH"}]}`
	for _, schema := range []filterapi.APISchemaName{
		filterapi.APISchemaAWSBedrock,
		filterapi.APISchemaAWSAnthropic,
		filterapi.APISchemaGCPAnthropic,
	} {
		t.Run(string(schema), func(t *testing.T) {
			rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
			require.True(t, found)
			strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Equal(t, []string{"safetySettings[]"}, strict.Rejected)
			report, err := AssessFieldCoverage([]byte(body), rows, "", false)
			require.NoError(t, err)
			require.Equal(t, []string{"safetySettings[]"}, report.Ignored)
			empty, err := AssessFieldCoverage([]byte(`{"model":"m","messages":[{"role":"user","content":"hello"}],"safetySettings":[]}`), rows, "", true)
			require.NoError(t, err)
			require.Empty(t, empty.Rejected)
		})
	}
	// Vertex forwards the decoded vendor extension.
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	result, err := AssessFieldCoverage([]byte(body), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Empty(t, result.Ignored)
}

func TestAssessFieldCoverageConverseReplaysRedactedThinking(t *testing.T) {
	const path = "messages[].assistant.thinking_blocks[].redacted_thinking.data"
	const body = `{"model":"m","messages":[{"role":"assistant","content":"answer","thinking_blocks":[{"type":"redacted_thinking","data":"T1BQUEVFTkJMT0NL"}]},{"role":"user","content":"continue"}]}`
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	const inlineThinking = `[{"type":"redacted_thinking","redactedContent":"b3BhcXVlIQ=="}]`
	result, err := AssessFieldCoverage([]byte(`{"model":"m","messages":[{"role":"assistant","content":`+inlineThinking+`,"thinking_blocks":[{"type":"redacted_thinking","data":"opaque!"}]},{"role":"user","content":"continue"}]}`), rows, "", false)
	require.NoError(t, err)
	require.Empty(t, result.Rejected, "content thinking wins, so the sidecar is never read")

	for data, want := range map[string][]string{"T1BQUEVFTkJMT0NL": nil, "opaque!": {path}} {
		body := `{"model":"m","messages":[{"role":"assistant","content":"answer","thinking_blocks":[{"type":"redacted_thinking","data":"` + data + `"}]},{"role":"user","content":"continue"}]}`
		for _, strict := range []bool{true, false} {
			result, err := AssessFieldCoverage([]byte(body), rows, "", strict)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected, data)
			require.Empty(t, result.Ignored, data)
		}
	}

	for _, tc := range []struct {
		name   string
		schema filterapi.APISchemaName
		body   string
	}{
		{
			name:   "signed thinking block is replayed",
			schema: filterapi.APISchemaAWSBedrock,
			body:   `{"model":"m","messages":[{"role":"assistant","content":"answer","thinking_blocks":[{"type":"thinking","thinking":"x","signature":"sig"}]},{"role":"user","content":"continue"}]}`,
		},
		{
			name:   "anthropic translates redacted thinking",
			schema: filterapi.APISchemaAWSAnthropic,
			body:   body,
		},
		{
			name:   "vertex anthropic translates redacted thinking",
			schema: filterapi.APISchemaGCPAnthropic,
			body:   body,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
			require.True(t, found)
			result, err := AssessFieldCoverage([]byte(tc.body), rows, "", true)
			require.NoError(t, err)
			require.Empty(t, result.Rejected)
			require.Empty(t, result.Ignored)
		})
	}
}

func TestAssessFieldCoverageResultShapeOptionsAreOutputContracts(t *testing.T) {
	const scaffold = `{"model":"m","messages":[{"role":"user","content":"hello"}],`
	for _, schema := range []filterapi.APISchemaName{
		filterapi.APISchemaAWSBedrock,
		filterapi.APISchemaAWSAnthropic,
		filterapi.APISchemaGCPAnthropic,
	} {
		for _, tc := range []struct {
			name       string
			body       string
			wantStrict CoverageResult
			wantReport CoverageResult
		}{
			{
				name:       "logprobs requested",
				body:       scaffold + `"logprobs":true}`,
				wantStrict: CoverageResult{Rejected: []string{"logprobs"}},
				wantReport: CoverageResult{Ignored: []string{"logprobs"}},
			},
			{
				name:       "top_logprobs requested",
				body:       scaffold + `"top_logprobs":5}`,
				wantStrict: CoverageResult{Rejected: []string{"top_logprobs"}},
				wantReport: CoverageResult{Ignored: []string{"top_logprobs"}},
			},
			{
				name:       "multiple completions requested",
				body:       scaffold + `"n":2}`,
				wantStrict: CoverageResult{Rejected: []string{"n"}},
				wantReport: CoverageResult{Ignored: []string{"n"}},
			},
			{
				name:       "harmless defaults stay hints",
				body:       scaffold + `"logprobs":false,"n":1}`,
				wantStrict: CoverageResult{Ignored: []string{"logprobs", "n"}},
				wantReport: CoverageResult{Ignored: []string{"logprobs", "n"}},
			},
			{
				name:       "sampling hints stay hints",
				body:       scaffold + `"frequency_penalty":0.5}`,
				wantStrict: CoverageResult{Ignored: []string{"frequency_penalty"}},
				wantReport: CoverageResult{Ignored: []string{"frequency_penalty"}},
			},
		} {
			t.Run(string(schema)+"/"+tc.name, func(t *testing.T) {
				rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
				require.True(t, found)
				strict, err := AssessFieldCoverage([]byte(tc.body), rows, "", true)
				require.NoError(t, err)
				require.Equal(t, tc.wantStrict, strict)
				report, err := AssessFieldCoverage([]byte(tc.body), rows, "", false)
				require.NoError(t, err)
				require.Equal(t, tc.wantReport, report)
			})
		}
	}

	// Vertex maps all three options into its generation config.
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	result, err := AssessFieldCoverage([]byte(scaffold+`"logprobs":true,"top_logprobs":5,"n":2}`), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Empty(t, result.Ignored)
}

func TestAssessFieldCoverageConverseNamedToolChoiceByModel(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	body := []byte(`{"tool_choice":"get_current_weather","tools":[{"type":"function","function":{"name":"get_current_weather"}}]}`)
	for model, want := range map[string][]string{
		"amazon.nova-pro-v1:0":                 {"tool_choice"},
		"anthropic.claude-3-5-sonnet-20240620": nil,
	} {
		t.Run(model+"/none prefix", func(t *testing.T) {
			named := []byte(`{"tool_choice":"none_tool","tools":[{"type":"function","function":{"name":"none_tool"}}]}`)
			result, err := AssessFieldCoverage(named, rows, model, true)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected)
		})
		t.Run(model, func(t *testing.T) {
			result, err := AssessFieldCoverage(body, rows, model, true)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected)
		})
	}
}

func TestAssessFieldCoverageRedactedThinkingOnVertex(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for data, want := range map[string][]string{"opaque": {"messages[].assistant.thinking_blocks[].redacted_thinking.data"}, "": nil} {
		body := []byte(`{"messages":[{"role":"assistant","content":"ok","thinking_blocks":[{"type":"redacted_thinking","data":"` + data + `"}]}]}`)
		result, err := AssessFieldCoverage(body, rows, "", true)
		require.NoError(t, err)
		require.Equal(t, want, result.Rejected, data)
	}
}

func TestAssessFieldCoverageEmptyMCPServers(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaOpenAI, filterapi.APISchemaAWSBedrock} {
		rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		result, err := AssessFieldCoverage([]byte(`{"mcp_servers":[]}`), rows, "", true)
		require.NoError(t, err)
		require.Empty(t, result.Rejected, schema)
		result, err = AssessFieldCoverage([]byte(`{"mcp_servers":[{"type":"url","url":"https://x","name":"x"}]}`), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, []string{"mcp_servers[]"}, result.Rejected, schema)
	}
}

func TestAssessFieldCoverageMessagesSystemTurnOnOpenAI(t *testing.T) {
	rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI})
	require.True(t, found)
	body := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"system","content":"be brief"}]}`)
	result, err := AssessFieldCoverage(body, rows, "", true)
	require.NoError(t, err)
	require.Equal(t, []string{"messages[].system"}, result.Rejected)
}

func TestAssessFieldCoverageIgnoresEmptyStructuredOutputConstraints(t *testing.T) {
	body := []byte(`{"structured_outputs":{"json":{"type":"object"},"regex":"","grammar":"","whitespace_pattern":""}}`)
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	result, err := AssessFieldCoverage(body, rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Empty(t, result.Ignored)

	result, err = AssessFieldCoverage([]byte(`{"structured_outputs":{"json":{"type":"object"},"grammar":"root ::= x"}}`), rows, "", true)
	require.NoError(t, err)
	require.Equal(t, []string{"structured_outputs.grammar"}, result.Rejected)
}

func TestAssessFieldCoverageValueSensitiveParallelToolCalls(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaGCPVertexAI} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)

		for _, tc := range []struct {
			name         string
			body         string
			wantRejected []string
			wantIgnored  []string
		}{
			{
				name:         "false rejects dropped serial tool use",
				body:         `{"parallel_tool_calls":false,"tools":[{"type":"function","function":{"name":"f"}}]}`,
				wantRejected: []string{"parallel_tool_calls"},
			},
			{
				name:        "true remains a hint",
				body:        `{"parallel_tool_calls":true,"tools":[{"type":"function","function":{"name":"f"}}]}`,
				wantIgnored: []string{"parallel_tool_calls"},
			},
			{
				name:        "other values remain a hint",
				body:        `{"parallel_tool_calls":"other","tools":[{"type":"function","function":{"name":"f"}}]}`,
				wantIgnored: []string{"parallel_tool_calls"},
			},
		} {
			t.Run(string(schema)+"/"+tc.name, func(t *testing.T) {
				result, err := AssessFieldCoverage([]byte(tc.body), rows, "", true)
				require.NoError(t, err)
				require.Equal(t, tc.wantRejected, result.Rejected)
				require.Equal(t, tc.wantIgnored, result.Ignored)
			})
		}
	}
}

func TestAssessFieldCoverageMessagesToolChoiceWithoutTools(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaOpenAI, filterapi.APISchemaAWSBedrock} {
		rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for _, body := range []string{
			`{"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`,
			`{"tools":[],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`,
		} {
			result, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Empty(t, result.Rejected, "%s %s", schema, body)
		}
		result, err := AssessFieldCoverage([]byte(`{"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, []string{"tool_choice.auto.disable_parallel_tool_use"}, result.Rejected, schema)
	}
	rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	result, err := AssessFieldCoverage([]byte(`{"tool_choice":{"type":"none"}}`), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	result, err = AssessFieldCoverage([]byte(`{"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"none"}}`), rows, "", true)
	require.NoError(t, err)
	require.Equal(t, []string{"tool_choice.none"}, result.Rejected)
}

func TestAssessFieldCoverageIgnoresEmptyGuidedRegex(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		result, err := AssessFieldCoverage([]byte(`{"guided_regex":""}`), rows, "", true)
		require.NoError(t, err)
		require.Empty(t, result.Rejected, schema)
		result, err = AssessFieldCoverage([]byte(`{"guided_regex":"a+"}`), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, []string{"guided_regex"}, result.Rejected, schema)
	}
}

func TestAssessFieldCoverageLegacyFunctionCallWithoutFunctions(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic, filterapi.APISchemaGCPVertexAI} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		result, err := AssessFieldCoverage([]byte(`{"function_call":"none"}`), rows, "", true)
		require.NoError(t, err)
		require.Empty(t, result.Rejected, schema)
		result, err = AssessFieldCoverage([]byte(`{"functions":[{"name":"f"}],"function_call":"none"}`), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, []string{"function_call", "functions[]"}, result.Rejected, schema)
	}
}

func TestAssessFieldCoverageAssistantRefusalByValue(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	for refusal, want := range map[string][]string{
		``:                nil,
		`,"refusal":""`:   nil,
		`,"refusal":"no"`: {"messages[].assistant.refusal"},
	} {
		body := `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"x"` + refusal + `}]}`
		result, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, want, result.Rejected, refusal)
	}
}

func TestAssessFieldCoverageCustomToolCallersAndEmptyType(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaOpenAI, filterapi.APISchemaAWSBedrock} {
		rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for tool, want := range map[string][]string{
			`{"name":"f","input_schema":{},"allowed_callers":["direct"]}`:                    nil,
			`{"name":"f","input_schema":{},"allowed_callers":["code_execution_20250825"]}`:   {"tools[].custom.allowed_callers[]"},
			`{"type":"","name":"f","input_schema":{},"input_examples":[{"input":{}}]}`:       {"tools[].custom.input_examples[]"},
			`{"type":"custom","name":"f","input_schema":{},"input_examples":[{"input":{}}]}`: {"tools[].custom.input_examples[]"},
		} {
			body := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}],"tools":[` + tool + `]}`
			result, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected, "%s %s", schema, tool)
		}
	}
}

func TestAssessFieldCoverageThinkingReplayOnVertex(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	body := `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"x","thinking_blocks":[{"type":"thinking","thinking":"reasoning","signature":"c2ln"}]}]}`
	for _, strict := range []bool{true, false} {
		result, err := AssessFieldCoverage([]byte(body), rows, "", strict)
		require.NoError(t, err)
		require.Empty(t, result.Rejected)
		require.Equal(t, []string{"messages[].assistant.thinking_blocks[].thinking.thinking"}, result.Ignored)
	}
}

func TestAssessFieldCoverageRefusedToolArms(t *testing.T) {
	for schema, arms := range map[filterapi.APISchemaName][]string{
		filterapi.APISchemaGCPVertexAI:  {"image_generation", "web_search_20260209"},
		filterapi.APISchemaAWSAnthropic: {"google_search", "enterprise_search", "image_generation"},
		filterapi.APISchemaGCPAnthropic: {"google_search", "enterprise_search", "image_generation"},
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for _, arm := range arms {
			for _, strict := range []bool{true, false} {
				result, err := AssessFieldCoverage([]byte(`{"tools":[{"type":"`+arm+`"}]}`), rows, "", strict)
				require.NoError(t, err)
				require.Equal(t, []string{"tools[]." + arm}, result.Rejected, "%s %s", schema, arm)
			}
		}
	}
}

func TestAssessFieldCoverageVertexFileID(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for file, want := range map[string][]string{
		`{"file_id":"file-abc123"}`:                        {"messages[].content[].file.file_id"},
		`{"file_data":"data:application/pdf;base64,AA=="}`: nil,
	} {
		for _, strict := range []bool{true, false} {
			result, err := AssessFieldCoverage([]byte(`{"messages":[{"role":"user","content":[{"type":"file","file":`+file+`}]}]}`), rows, "", strict)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected, file)
		}
	}
}

func TestAssessFieldCoverageVertexEmbeddingURLMedia(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for _, arm := range []string{"audio_url", "video_url"} {
		body := `{"model":"gemini-embedding-2-preview","messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"` + arm + `","` + arm + `":{"url":"https://example.invalid/m"}}]}]}`
		strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, []string{"messages[].content[]." + arm}, strict.Rejected)
		report, err := AssessFieldCoverage([]byte(body), rows, "", false)
		require.NoError(t, err)
		require.Equal(t, []string{"messages[].content[]." + arm}, report.Ignored)
	}
}

func TestAssessFieldCoverageVertexEmbeddingNonUserTurns(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for role, want := range map[string][]string{"system": {"messages[].content"}, "assistant": {"messages[].content"}, "user": nil} {
		body := `{"model":"gemini-embedding-2-preview","messages":[{"role":"user","content":"hi"},{"role":"` + role + `","content":"more"}]}`
		strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, want, strict.Rejected, role)
		report, err := AssessFieldCoverage([]byte(body), rows, "", false)
		require.NoError(t, err)
		require.Equal(t, want, report.Ignored, role)
	}
	empty, err := AssessFieldCoverage([]byte(`{"model":"gemini-embedding-2-preview","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":""}]}`), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, empty.Rejected)
}

func TestAssessFieldCoverageConverseChatImageURL(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	for url, want := range map[string][]string{
		"https://example.invalid/a.png": {"messages[].content[].image_url.url"},
		"data:image/png;base64,AA==":    nil,
	} {
		for _, strict := range []bool{true, false} {
			result, err := AssessFieldCoverage([]byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+url+`"}}]}]}`), rows, "", strict)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected, url)
		}
	}
}

func TestAssessFieldCoverageVertexStrictToolsWithNoneChoice(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	tools := `"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"},"strict":true}}]`
	for choice, want := range map[string][]string{`"none"`: nil, `"auto"`: {"tools[].function.function.strict", "tools[].function.strict"}} {
		result, err := AssessFieldCoverage([]byte(`{"model":"gemini-2.5-flash",`+tools+`,"tool_choice":`+choice+`}`), rows, "gemini-2.5-flash", true)
		require.NoError(t, err)
		require.Equal(t, want, result.Rejected, choice)
	}
}

func TestAssessFieldCoverageConverseNamedToolChoiceWithOpaqueOverride(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	arn := "arn:aws:bedrock:us-east-1:123456789012:provisioned-model/abc"
	tools := `"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"tool_choice":"f"`
	for body, want := range map[string][]string{
		"anthropic.claude-3-5-sonnet-20240620-v1:0": nil,
		"meta.llama3-70b-instruct-v1:0":             {"tool_choice"},
	} {
		result, err := AssessFieldCoverage([]byte(`{"model":"`+body+`",`+tools+`}`), rows, arn, true)
		require.NoError(t, err)
		require.Equal(t, want, result.Rejected, body)
	}
}

func TestAssessFieldCoverageVertexSerialToolsWithGroundingOnly(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for tools, want := range map[string][]string{
		`[{"type":"google_search"},{"type":"enterprise_search"}]`:                                nil,
		`[{"type":"google_search"},{"type":"function","function":{"name":"f","parameters":{}}}]`: {"parallel_tool_calls"},
	} {
		result, err := AssessFieldCoverage([]byte(`{"tools":`+tools+`,"parallel_tool_calls":false}`), rows, "gemini-2.5-flash", true)
		require.NoError(t, err)
		require.Equal(t, want, result.Rejected, tools)
	}
}

func TestAssessFieldCoverageVertexEmbeddingFileID(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for file, want := range map[string][]string{
		`{"file_id":"file-abc"}`:                      {"messages[].content[].file.file_id"},
		`{"file_id":""}`:                              nil,
		`{"file_data":"data:text/plain;base64,aGk="}`: nil,
	} {
		body := `{"model":"gemini-embedding-2-preview","messages":[{"role":"user","content":[{"type":"file","file":` + file + `}]}]}`
		for _, strict := range []bool{true, false} {
			result, err := AssessFieldCoverage([]byte(body), rows, "gemini-embedding-2-preview", strict)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected, file)
		}
	}
}

func TestAssessFieldCoverageMessagesStrictToolsWithNoneChoice(t *testing.T) {
	tools := `"tools":[{"name":"f","input_schema":{"type":"object"},"strict":true}]`
	for _, tc := range []struct {
		schema filterapi.APISchemaName
		choice string
		want   []string
	}{
		{filterapi.APISchemaOpenAI, `{"type":"none"}`, nil},
		{filterapi.APISchemaOpenAI, `{"type":"auto"}`, []string{"tools[].custom.strict", "tools[].strict"}},
		{filterapi.APISchemaAWSBedrock, `{"type":"none"}`, []string{"tool_choice.none", "tools[].custom.strict", "tools[].strict"}},
	} {
		rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		result, err := AssessFieldCoverage([]byte(`{"model":"m",`+tools+`,"tool_choice":`+tc.choice+`}`), rows, "m", true)
		require.NoError(t, err)
		sort.Strings(result.Rejected)
		require.Equal(t, tc.want, result.Rejected, "%s %s", tc.schema, tc.choice)
	}
}

func TestAssessFieldCoverageBedrockEmbeddingMessages(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	for body, want := range map[string][]string{
		`{"model":"amazon.titan-embed-text-v2:0","messages":[{"role":"user","content":"hi"}]}`: {"messages"},
		`{"model":"amazon.titan-embed-text-v2:0","input":"hi"}`:                                nil,
	} {
		for _, strict := range []bool{true, false} {
			result, err := AssessFieldCoverage([]byte(body), rows, "amazon.titan-embed-text-v2:0", strict)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected, body)
		}
	}
}

func TestAssessFieldCoverageVertexEmbeddingMessagesByModel(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for model, want := range map[string][]string{
		"gemini-embedding-001":      {"messages"},
		"gemini-embedding-2-exp":    nil,
		"text-multilingual-embed-2": {"messages"},
	} {
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hello"}]}`
		for _, strict := range []bool{true, false} {
			result, err := AssessFieldCoverage([]byte(body), rows, model, strict)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected, model)
		}
	}
	result, err := AssessFieldCoverage([]byte(`{"model":"gemini-embedding-001","input":"hello"}`), rows, "gemini-embedding-001", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
}

func TestAssessFieldCoverageVertexEmbeddingAssistantToolCalls(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	const model = "gemini-embedding-2-exp"
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`
	result, err := AssessFieldCoverage([]byte(body), rows, model, true)
	require.NoError(t, err)
	require.Equal(t, []string{"messages[].assistant.tool_calls"}, result.Rejected)

	result, err = AssessFieldCoverage([]byte(body), rows, model, false)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Contains(t, result.Ignored, "messages[].assistant.tool_calls")
}

func TestAssessFieldCoverageVertexInlineRedactedThinking(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	body := `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"redacted_thinking","redactedContent":"YWJj"}]}]}`
	for _, strict := range []bool{true, false} {
		result, err := AssessFieldCoverage([]byte(body), rows, "gemini-2.5-pro", strict)
		require.NoError(t, err)
		require.Equal(t, []string{"messages[].assistant.content[].redacted_thinking"}, result.Rejected)
	}
}

func TestAssessFieldCoverageInlineRedactedThinkingEncoding(t *testing.T) {
	const path = "messages[].assistant.content[].redacted_thinking"
	for _, tc := range []struct {
		schema        filterapi.APISchemaName
		data          string
		wantRejection bool
	}{
		{filterapi.APISchemaAWSAnthropic, "YWJj", true},
		{filterapi.APISchemaGCPAnthropic, "YWJj", true},
		{filterapi.APISchemaGCPAnthropic, "opaque!", false},
		{filterapi.APISchemaAWSBedrock, "opaque!", true},
		{filterapi.APISchemaAWSBedrock, "YWJj", false},
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"},` +
			`{"role":"assistant","content":[{"type":"redacted_thinking","redactedContent":"` + tc.data + `"}]}]}`
		result, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, tc.wantRejection, slices.Contains(result.Rejected, path), "%s %s", tc.schema, tc.data)
	}
}

func TestAssessFieldCoverageAbsentInlineRedactedContent(t *testing.T) {
	const path = "messages[].assistant.content[].redacted_thinking"
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	for _, block := range []string{`{"type":"redacted_thinking","redactedContent":null}`, `{"type":"redacted_thinking"}`} {
		body := `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"ok"},` + block + `]}]}`
		result, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.NotContains(t, result.Rejected, path, block)
	}
}

func TestAssessFieldCoverageJSONSchemaDescription(t *testing.T) {
	const path = "response_format.json_schema.json_schema.description"
	for _, tc := range []struct {
		schema filterapi.APISchemaName
		model  string
	}{
		{filterapi.APISchemaGCPVertexAI, "gemini-3-pro-preview"},
		{filterapi.APISchemaAWSAnthropic, "claude-sonnet-4-5"},
		{filterapi.APISchemaGCPAnthropic, "claude-sonnet-4-5"},
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		for description, dropped := range map[string]bool{"Answer in French.": true, "": false} {
			body := `{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema","json_schema":{"name":"x","description":"` + description + `","schema":{"type":"object"}}}}`
			strict, err := AssessFieldCoverage([]byte(body), rows, tc.model, true)
			require.NoError(t, err)
			require.Equal(t, dropped, slices.Contains(strict.Rejected, path), "%s %q", tc.schema, description)
			report, err := AssessFieldCoverage([]byte(body), rows, tc.model, false)
			require.NoError(t, err)
			require.Equal(t, dropped, slices.Contains(report.Ignored, path), "%s %q", tc.schema, description)
			require.NotContains(t, report.Rejected, path)
		}
	}
}

func TestAssessFieldCoverageAnthropicChatMedia(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for path, part := range map[string]string{
			"messages[].content[].file":        `{"type":"file","file":{"file_data":"data:application/pdf;base64,AA=="}}`,
			"messages[].content[].input_audio": `{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}`,
		} {
			body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[` + part + `]}]}`
			report, err := AssessFieldCoverage([]byte(body), rows, "", false)
			require.NoError(t, err)
			require.Contains(t, report.Rejected, path, "%s %s", schema, path)
		}
	}
}

func TestAssessFieldCoverageAnthropicChatToolCacheTTL(t *testing.T) {
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","cache_control":{"type":"ephemeral","ttl":"1h"}}}]}`
		for _, strict := range []bool{false, true} {
			result, err := AssessFieldCoverage([]byte(body), rows, "", strict)
			require.NoError(t, err)
			require.Contains(t, result.Ignored, "tools[].function.cache_control.ttl", "%s strict=%t", schema, strict)
			require.Empty(t, result.Rejected)
		}
	}
}

func TestAssessFieldCoverageMessagesToOpenAIOutputFormat(t *testing.T) {
	rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI})
	require.True(t, found)
	body := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}}}`
	strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
	require.NoError(t, err)
	require.Equal(t, []string{"output_config.format"}, strict.Rejected)
	report, err := AssessFieldCoverage([]byte(body), rows, "", false)
	require.NoError(t, err)
	require.Empty(t, report.Rejected)
	require.Equal(t, []string{"output_config.format"}, report.Ignored)
}

func TestAssessFieldCoverageVertexEmbeddingAssistantAudio(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	body := `{"model":"gemini-embedding-2-exp","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"audio":{"id":"audio_123"}}]}`
	result, err := AssessFieldCoverage([]byte(body), rows, "gemini-embedding-2-exp", true)
	require.NoError(t, err)
	require.Equal(t, []string{"messages[].assistant.audio"}, result.Rejected)
}

func TestAssessFieldCoverageBedrockEmbeddingBatchInput(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	for input, want := range map[string][]string{
		`"one"`:              nil,
		`["one"]`:            nil,
		`["first","second"]`: {"input"},
		`[1,2]`:              {"input"},
	} {
		for _, strict := range []bool{true, false} {
			result, err := AssessFieldCoverage([]byte(`{"model":"amazon.titan-embed-text-v2:0","input":`+input+`}`), rows, "", strict)
			require.NoError(t, err)
			require.Equal(t, want, result.Rejected, input)
		}
	}
}

func TestAssessFieldCoverageVertexEmbeddingInputShapes(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	object := `{"content":"hello","task_type":"RETRIEVAL_DOCUMENT"}`
	for _, tc := range []struct {
		model, input string
		want         []string
	}{
		{"gemini-embedding-2-exp", `"hello"`, nil},
		{"gemini-embedding-2-exp", `["a","b"]`, nil},
		{"gemini-embedding-2-exp", object, []string{"input"}},
		{"gemini-embedding-2-exp", `[` + object + `]`, []string{"input"}},
		{"gemini-embedding-2-exp", `[1,2]`, []string{"input"}},
		{"text-embedding-005", object, nil},
		{"text-embedding-005", `[` + object + `]`, nil},
		{"text-embedding-005", `[1,2]`, []string{"input"}},
	} {
		result, err := AssessFieldCoverage([]byte(`{"model":"`+tc.model+`","input":`+tc.input+`}`), rows, tc.model, true)
		require.NoError(t, err)
		require.Equal(t, tc.want, result.Rejected, "%s %s", tc.model, tc.input)
	}
}

func TestAssessFieldCoverageVertexEmbeddingAssistantOnlyTurns(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for assistant, want := range map[string][]string{
		`"refusal":"I cannot help with that request."`: {"messages[].assistant.refusal"},
		`"refusal":""`:                  nil,
		`"reasoning_content":"thought"`: {"messages[].assistant.reasoning_content"},
		`"thinking_blocks":[{"type":"thinking","thinking":"t","signature":"s"}]`: {"messages[].assistant.thinking_blocks"},
		`"thinking_blocks":[]`:                          nil,
		`"function_call":{"name":"f","arguments":"{}"}`: {"messages[].assistant.function_call"},
	} {
		body := `{"model":"gemini-embedding-2-exp","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,` + assistant + `}]}`
		result, err := AssessFieldCoverage([]byte(body), rows, "gemini-embedding-2-exp", true)
		require.NoError(t, err)
		require.Equal(t, want, result.Rejected, assistant)
	}
}

func TestAssessFieldCoverageMessagesFunctionToolOnConverse(t *testing.T) {
	const body = `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"Bash","input_schema":{"type":"object"}},{"type":"function","function":{"name":"lost","parameters":{"type":"object"}}}]}`
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaOpenAI} {
		rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		result, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, []string{"tools[].function"}, result.Rejected, schema)
	}
}

func TestAssessFieldCoverageVertexEmbeddingFunctionRole(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	body := `{"model":"gemini-embedding-2-exp","messages":[{"role":"user","content":"hi"},{"role":"function","name":"f","content":"result"}]}`
	result, err := AssessFieldCoverage([]byte(body), rows, "gemini-embedding-2-exp", true)
	require.NoError(t, err)
	require.Equal(t, []string{"messages[].content"}, result.Rejected)
}

func TestAssessFieldCoverageBedrockEmbeddingVendorFields(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	for extra, want := range map[string]CoverageResult{
		`,"title":"Doc"`:                    {Rejected: []string{"title"}},
		`,"title":""`:                       {},
		`,"task_type":"RETRIEVAL_DOCUMENT"`: {Rejected: []string{"task_type"}},
		`,"auto_truncate":false`:            {Ignored: []string{"auto_truncate"}},
	} {
		result, err := AssessFieldCoverage([]byte(`{"model":"amazon.titan-embed-text-v2:0","input":"hello"`+extra+`}`), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, want.Rejected, result.Rejected, extra)
		require.Equal(t, want.Ignored, result.Ignored, extra)
	}
}

func TestAssessFieldCoverageSingletonAssistantContent(t *testing.T) {
	const path = "messages[].assistant.content[].redacted_thinking"
	for _, content := range []string{
		`{"type":"redacted_thinking","redactedContent":"YWJj"}`,
		`[{"type":"redacted_thinking","redactedContent":"YWJj"}]`,
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPAnthropic})
		require.True(t, found)
		body := `{"model":"m","messages":[{"role":"assistant","content":` + content + `},{"role":"user","content":"go"}]}`
		result, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, []string{path}, result.Rejected, content)
	}
}

func TestAssessFieldCoverageUnreplayedReasoningContent(t *testing.T) {
	const path = "messages[].assistant.reasoning_content"
	for _, tc := range []struct {
		name      string
		schema    filterapi.APISchemaName
		extra     string
		reasoning string
		content   string
		want      []string
	}{
		{name: "object reasoning cannot fill signed block", schema: filterapi.APISchemaAWSBedrock, reasoning: `{"text":"why"}`, extra: `,"thinking_blocks":[{"type":"thinking","signature":"sig"}]`, want: []string{path}},
		{name: "converse without blocks", schema: filterapi.APISchemaAWSBedrock, want: []string{path}},
		{name: "anthropic without blocks", schema: filterapi.APISchemaGCPAnthropic, want: []string{path}},
		{name: "vertex", schema: filterapi.APISchemaGCPVertexAI, extra: `,"thinking_blocks":[{"type":"thinking","signature":"sig"}]`, want: []string{path}},
		{name: "converse fills signed block", schema: filterapi.APISchemaAWSBedrock, extra: `,"thinking_blocks":[{"type":"thinking","signature":"sig"}]`},
		{name: "anthropic fills signed block", schema: filterapi.APISchemaAWSAnthropic, extra: `,"thinking_blocks":[{"type":"thinking","signature":"sig"},{"type":"redacted_thinking","data":"YWJj"}]`},
		{name: "converse with two blocks", schema: filterapi.APISchemaAWSBedrock, extra: `,"thinking_blocks":[{"type":"thinking","signature":"sig"},{"type":"redacted_thinking","data":"YWJj"}]`, want: []string{path}},
		{name: "anthropic inline thinking skips sidecar", schema: filterapi.APISchemaGCPAnthropic, content: `[{"type":"thinking","thinking":"inline","signature":"s1"},{"type":"text","text":"answer"}]`, extra: `,"thinking_blocks":[{"type":"thinking","signature":"sig"}]`, want: []string{path}},
		{name: "signed block has own text", schema: filterapi.APISchemaAWSAnthropic, extra: `,"thinking_blocks":[{"type":"thinking","thinking":"own","signature":"sig"}]`, want: []string{path}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
			require.True(t, found)
			body := `{"model":"m","messages":[{"role":"assistant","content":` + cmp.Or(tc.content, `"answer"`) + `,"reasoning_content":` + cmp.Or(tc.reasoning, `"why"`) + tc.extra + `},{"role":"user","content":"go"}]}`
			result, err := AssessFieldCoverage([]byte(body), rows, "", false)
			require.NoError(t, err)
			require.Empty(t, result.Rejected)
			require.Equal(t, tc.want, slices.DeleteFunc(result.Ignored, func(p string) bool { return p != path }))
		})
	}
}

func TestAssessFieldCoverageUnsignedThinkingSidecar(t *testing.T) {
	const path = "messages[].assistant.thinking_blocks[].thinking"
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for blocks, want := range map[string][]string{
			`[{"type":"thinking","thinking":"previous reasoning"}]`:                 {path},
			`[{"type":"thinking","thinking":"previous reasoning","signature":"s"}]`: nil,
		} {
			body := `{"model":"m","messages":[{"role":"assistant","content":"answer","thinking_blocks":` + blocks + `},{"role":"user","content":"go"}]}`
			result, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Empty(t, result.Rejected, schema)
			require.Equal(t, want, slices.DeleteFunc(result.Ignored, func(p string) bool { return p != path }), schema)
		}
	}
}

func TestAssessFieldCoverageMessagesAssistantImage(t *testing.T) {
	const path = "messages[].content[].image"
	image := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}`
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaOpenAI, filterapi.APISchemaAWSBedrock} {
		rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for role, want := range map[string][]string{"assistant": {path}, "user": nil} {
			body := `{"model":"m","max_tokens":1,"messages":[{"role":"` + role + `","content":[{"type":"text","text":"see"},` + image + `]},{"role":"user","content":"go"}]}`
			result, err := AssessFieldCoverage([]byte(body), rows, "", false)
			require.NoError(t, err)
			require.Equal(t, want, slices.DeleteFunc(result.Ignored, func(p string) bool { return p != path }), "%s %s", schema, role)
		}
	}
}

func TestAssessFieldCoverageConverseAssistantURLImageIsIgnoredNotRefused(t *testing.T) {
	rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	image := `{"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}}`
	for role, rejected := range map[string]bool{"assistant": false, "user": true} {
		body := `{"model":"m","max_tokens":1,"messages":[{"role":"` + role + `","content":[{"type":"text","text":"see"},` + image + `]},{"role":"user","content":"go"}]}`
		result, err := AssessFieldCoverage([]byte(body), rows, "", false)
		require.NoError(t, err)
		require.Equal(t, rejected, slices.Contains(result.Rejected, "messages[].content[].image.source.url"), role)
	}
}

func TestAssessFieldCoverageVertexThoughtSummaryNeedsText(t *testing.T) {
	const path = "messages[].assistant.thinking_blocks[].thinking.thinking"
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for block, want := range map[string][]string{
		`{"type":"thinking","signature":"c2ln"}`:                   nil,
		`{"type":"thinking","thinking":"","signature":"c2ln"}`:     nil,
		`{"type":"thinking","thinking":"plan","signature":"c2ln"}`: {path},
	} {
		body := `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"thinking_blocks":[` + block + `],"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"ok"}]}`
		result, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, want, slices.DeleteFunc(result.Ignored, func(p string) bool { return p != path }), block)
	}
}

func TestAssessFieldCoverageReasoningEffortTranslatorRefusals(t *testing.T) {
	for _, tc := range []struct {
		schema filterapi.APISchemaName
		model  string
		effort string
		want   []string
	}{
		{filterapi.APISchemaGCPVertexAI, "gemini-3-pro-preview", "minimal", []string{"reasoning_effort"}},
		{filterapi.APISchemaGCPVertexAI, "gemini-3-pro-preview", "none", []string{"reasoning_effort"}},
		{filterapi.APISchemaGCPVertexAI, "gemini-3-flash-preview", "minimal", nil},
		{filterapi.APISchemaGCPVertexAI, "gemini-3-pro-preview", "high", nil},
		{filterapi.APISchemaAWSAnthropic, "claude-opus-4-5", "minimal", []string{"reasoning_effort"}},
		{filterapi.APISchemaGCPAnthropic, "claude-opus-4-5", "none", []string{"reasoning_effort"}},
		{filterapi.APISchemaGCPAnthropic, "claude-opus-4-5", "max", nil},
		{filterapi.APISchemaAWSAnthropic, "claude-3-haiku", "minimal", nil},
		{filterapi.APISchemaGCPVertexAI, "gemini-3-pro-preview", "", nil},
		{filterapi.APISchemaAWSAnthropic, "claude-opus-4-5", "", nil},
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		body := `{"model":"` + tc.model + `","reasoning_effort":"` + tc.effort + `","messages":[{"role":"user","content":"hi"}]}`
		for _, strict := range []bool{false, true} {
			result, err := AssessFieldCoverage([]byte(body), rows, tc.model, strict)
			require.NoError(t, err)
			require.Equal(t, tc.want, result.Rejected, "%s %s %s strict=%v", tc.schema, tc.model, tc.effort, strict)
		}
	}
}

func TestAssessFieldCoverageSkippedDistinctSidecarBesideInlineThinking(t *testing.T) {
	const path = "messages[].assistant.thinking_blocks[]"
	inline := `[{"type":"thinking","text":"plan","signature":"c2ln"},{"type":"text","text":"answer"}]`
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for sidecar, want := range map[string]bool{
			`[{"type":"redacted_thinking","data":"c2VjcmV0"}]`: true,
			`[{"type":"thinking","signature":"b3RoZXI="}]`:     true,
			`[{"type":"thinking","signature":"c2ln"}]`:         false,
			`[{"type":"thinking","thinking":"x"}]`:             false,
		} {
			body := `{"model":"claude-opus-4-5","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":` + inline + `,"thinking_blocks":` + sidecar + `},{"role":"user","content":"go"}]}`
			report, err := AssessFieldCoverage([]byte(body), rows, "", false)
			require.NoError(t, err)
			require.Equal(t, want, slices.Contains(report.Ignored, path), "%s %s report", schema, sidecar)
			strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Equal(t, want, slices.Contains(strict.Rejected, path), "%s %s strict", schema, sidecar)
		}
		withoutInline := `{"model":"claude-opus-4-5","messages":[{"role":"assistant","content":"answer","thinking_blocks":[{"type":"thinking","signature":"c2ln"}]},{"role":"user","content":"go"}]}`
		result, err := AssessFieldCoverage([]byte(withoutInline), rows, "", true)
		require.NoError(t, err)
		require.NotContains(t, result.Rejected, path, schema)
	}
}

func TestAssessFieldCoverageVertexEmptyInlineRefusal(t *testing.T) {
	const path = "messages[].assistant.content[].refusal"
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for refusal, want := range map[string]bool{`""`: false, `"no"`: true} {
		body := `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"ok"},{"type":"refusal","refusal":` + refusal + `}]},{"role":"user","content":"go"}]}`
		result, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, want, slices.Contains(result.Rejected, path), refusal)
	}
}

func TestAssessFieldCoverageConverseChatCacheTTL(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	body := `{"model":"anthropic.claude-sonnet-4-5","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}}]}`
	result, err := AssessFieldCoverage([]byte(body), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Subset(t, result.Ignored, []string{"messages[].content[].cache_control.ttl", "tools[].function.cache_control.ttl"})
}

func TestAssessFieldCoverageTextlessInlineThinking(t *testing.T) {
	const path = "messages[].assistant.content[].thinking.signature"
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for part, want := range map[string]bool{
			`{"type":"thinking","signature":"c2ln"}`:                                    true,
			`{"type":"thinking","thinking":"prior","signature":"c2ln"}`:                 true,
			`{"type":"thinking","text":"prior","signature":"c2ln"}`:                     false,
			`{"type":"thinking","text":"prior","signature":"c2ln"},{"type":"thinking"}`: false,
		} {
			contents := []string{`[` + part + `,{"type":"text","text":"ok"}]`}
			if !strings.Contains(part, "},{") {
				contents = append(contents, part)
			}
			for _, content := range contents {
				body := `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":` + content + `},{"role":"user","content":"go"}]}`
				result, err := AssessFieldCoverage([]byte(body), rows, "", true)
				require.NoError(t, err)
				require.Equal(t, want, slices.Contains(result.Rejected, path), "%s %s", schema, content)
			}
		}
	}
}

func TestAssessFieldCoverageChatImageDetail(t *testing.T) {
	const path = "messages[].content[].image_url.detail"
	for _, tc := range []struct {
		schema  filterapi.APISchemaName
		model   string
		dropped bool
	}{
		{filterapi.APISchemaAWSBedrock, "anthropic.claude-sonnet-4-5", true},
		{filterapi.APISchemaAWSAnthropic, "claude-sonnet-4-5", true},
		{filterapi.APISchemaGCPAnthropic, "claude-sonnet-4-5", true},
		{filterapi.APISchemaGCPVertexAI, "gemini-2.5-pro", true},
		{filterapi.APISchemaGCPVertexAI, "gemini-3-pro-preview", false},
		{filterapi.APISchemaGCPVertexAI, "endpoints/123", false},
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		for detail, want := range map[string]bool{"high": tc.dropped, "auto": false} {
			body := `{"model":"` + tc.model + `","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA==","detail":"` + detail + `"}}]}]}`
			result, err := AssessFieldCoverage([]byte(body), rows, tc.model, true)
			require.NoError(t, err)
			require.Empty(t, result.Rejected, tc.model)
			require.Equal(t, want, slices.Contains(result.Ignored, path), "%s %s %s", tc.schema, tc.model, detail)
		}
	}
}

func TestAssessFieldCoverageVertexEmbeddingImageDetail(t *testing.T) {
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	body := `{"model":"gemini-embedding-2","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA==","detail":"high"}}]}]}`
	result, err := AssessFieldCoverage([]byte(body), rows, "gemini-embedding-2", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Contains(t, result.Ignored, "messages[].content[].image_url.detail")
}

func TestAssessFieldCoverageUnsignedInlineThinking(t *testing.T) {
	const path = "messages[].assistant.content[].thinking.text"
	for schema, dropped := range map[filterapi.APISchemaName]bool{filterapi.APISchemaAWSAnthropic: true, filterapi.APISchemaGCPAnthropic: true, filterapi.APISchemaAWSBedrock: false} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for part, want := range map[string]bool{
			`{"type":"thinking","text":"prior reasoning"}`:                    dropped,
			`{"type":"thinking","text":"prior reasoning","signature":"c2ln"}`: false,
		} {
			body := `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[` + part + `,{"type":"text","text":"answer"}]},{"role":"user","content":"go"}]}`
			result, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Empty(t, result.Rejected, schema)
			require.Equal(t, want, slices.Contains(result.Ignored, path), "%s %s", schema, part)
		}
	}
}

// vertexChatRequest translates a chat body for Vertex AI and returns the outgoing request.
func vertexChatRequest(t *testing.T, body string) string {
	t.Helper()
	_, req, _, _, err := (ChatCompletionsEndpointSpec{}).ParseBody([]byte(body), false)
	require.NoError(t, err)
	tr, err := (ChatCompletionsEndpointSpec{}).GetTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI}, "")
	require.NoError(t, err)
	_, out, err := tr.RequestBody([]byte(body), req, false)
	require.NoError(t, err)
	return string(out)
}

func TestAssessFieldCoverageVertexUnreplayedSignatures(t *testing.T) {
	const path = "messages[].assistant.thinking_blocks[]"
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	const (
		sigA     = `{"type":"thinking","signature":"c2lnQQ=="}`
		sigB     = `{"type":"thinking","signature":"c2lnQg=="}`
		toolCall = `,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]`
	)
	for _, tc := range []struct {
		name, content, extra string
		blocks               []string
		dropped, redundant   bool
	}{
		{"two signatures beside text", `"answer"`, "", []string{sigA, sigB}, true, false},
		{"one signature beside text", `"answer"`, "", []string{sigA}, false, false},
		{"repeated signature", `"answer"`, "", []string{sigA, sigA}, false, true},
		{"two signatures on a tool call", `"answer"`, toolCall, []string{sigA, sigB}, true, false},
		{"one signature on a tool call", `"answer"`, toolCall, []string{sigA}, false, false},
		{"signature beside empty turn", `""`, "", []string{sigA}, true, false},
		{"inline signature on thinking text wins", `[{"type":"thinking","text":"plan","signature":"c2lnQg=="},{"type":"text","text":"answer"}]`, "", []string{sigA}, true, false},
		{"sidecar equals inline signature", `[{"type":"thinking","text":"plan","signature":"c2lnQQ=="},{"type":"text","text":"answer"}]`, "", []string{sigA}, false, true},
		{"textless inline signature falls back to sidecar", `[{"type":"thinking","signature":"c2lnQQ=="},{"type":"text","text":"answer"}]`, "", []string{sigA}, false, true},
		{"second sidecar beside inline signature on tool call", `[{"type":"thinking","signature":"c2lnQQ=="}]`, toolCall, []string{sigA, sigB}, true, false},
	} {
		blocks := `[` + strings.Join(tc.blocks, ",") + `]`
		body := `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":` + tc.content + tc.extra + `,"thinking_blocks":` + blocks + `},{"role":"user","content":"go"}]}`
		report, err := AssessFieldCoverage([]byte(body), rows, "", false)
		require.NoError(t, err)
		require.Equal(t, tc.dropped, slices.Contains(report.Ignored, path), "%s report", tc.name)
		strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, tc.dropped, slices.Contains(strict.Rejected, path), "%s strict", tc.name)

		// A block whose signature repeats a replayed one carries nothing, so only the other cases pin the translator:
		// removing a dropped block must leave the output equal, and removing a replayed one must change it.
		if tc.redundant {
			continue
		}
		full := vertexChatRequest(t, body)
		unchanged := false
		for i := range tc.blocks {
			rest := slices.Delete(slices.Clone(tc.blocks), i, i+1)
			reduced := strings.Replace(body, blocks, `[`+strings.Join(rest, ",")+`]`, 1)
			unchanged = unchanged || vertexChatRequest(t, reduced) == full
		}
		require.Equal(t, tc.dropped, unchanged, "%s translator", tc.name)
	}
}

func TestAssessFieldCoverageVertexUnreplayedInlineSignatures(t *testing.T) {
	const path = "messages[].assistant.content[].thinking.signature"
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	const (
		toolCall = `,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]`
		answer   = `{"type":"text","text":"answer"}`
	)
	type part struct{ text, signature string }
	render := func(p part, withSignature bool) string {
		out := `{"type":"thinking"`
		if p.text != "" {
			out += `,"text":"` + p.text + `"`
		}
		if withSignature {
			out += `,"signature":"` + p.signature + `"`
		}
		return out + `}`
	}
	for _, tc := range []struct {
		name, extra, sidecar string
		parts                []part
		text, single         bool
		dropped              bool
	}{
		{name: "textless signature beside a signed thought", parts: []part{{"", "c2lnQQ=="}, {"plan", "c2lnQg=="}}, dropped: true},
		{name: "two signed thoughts", parts: []part{{"one", "c2lnQQ=="}, {"two", "c2lnQg=="}}},
		{name: "textless signature goes on the first part", parts: []part{{"", "c2lnQQ=="}}, text: true},
		{name: "textless signature without any part", parts: []part{{"", "c2lnQQ=="}}, dropped: true},
		{name: "second signed thought on a tool call", parts: []part{{"one", "c2lnQQ=="}, {"two", "c2lnQg=="}}, extra: toolCall, dropped: true},
		{name: "one signed thought on a tool call", parts: []part{{"one", "c2lnQQ=="}}, extra: toolCall},
		{name: "single signed thought object", parts: []part{{"one", "c2lnQQ=="}}, single: true},
		{name: "sidecar signature does not displace the inline one", parts: []part{{"", "c2lnQQ=="}}, text: true, sidecar: `{"type":"thinking","signature":"c2lnQg=="}`},
	} {
		rendered := make([]string, len(tc.parts))
		for i, p := range tc.parts {
			rendered[i] = render(p, true)
		}
		if tc.text {
			rendered = append(rendered, answer)
		}
		content := `[` + strings.Join(rendered, ",") + `]`
		if tc.single {
			content = rendered[0]
		}
		message := `"content":` + content + tc.extra
		if tc.sidecar != "" {
			message += `,"thinking_blocks":[` + tc.sidecar + `]`
		}
		body := `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"},{"role":"assistant",` + message + `},{"role":"user","content":"go"}]}`
		report, err := AssessFieldCoverage([]byte(body), rows, "", false)
		require.NoError(t, err)
		require.Equal(t, tc.dropped, slices.Contains(report.Ignored, path), "%s report", tc.name)
		strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
		require.NoError(t, err)
		require.Equal(t, tc.dropped, slices.Contains(strict.Rejected, path), "%s strict", tc.name)

		// Stripping a signature leaves the translator output equal exactly when the translator never replayed it.
		full := vertexChatRequest(t, body)
		unchanged := false
		for i, p := range tc.parts {
			reduced := strings.Replace(body, rendered[i], render(p, false), 1)
			unchanged = unchanged || vertexChatRequest(t, reduced) == full
		}
		require.Equal(t, tc.dropped, unchanged, "%s translator", tc.name)
	}
}

func TestAssessFieldCoverageVertexChatCacheControl(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	body := `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"},"cache_control":{"type":"ephemeral"}}}]}`
	result, err := AssessFieldCoverage([]byte(body), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Subset(t, result.Ignored, []string{"messages[].content[].cache_control", "tools[].function.cache_control"})

	result, err = AssessFieldCoverage([]byte(strings.NewReplacer(`,"cache_control":{"type":"ephemeral"}`, "").Replace(body)), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Ignored)
}

func TestAssessFieldCoverageVertexGenerationConfigMediaResolution(t *testing.T) {
	const path = "generationConfig.media_resolution"
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	for _, tc := range []struct {
		model, resolution string
		dropped           bool
	}{
		{"gemini-2.5-pro", "MEDIA_RESOLUTION_HIGH", true},
		{"gemini-2.5-pro", "", false},
		{"gemini-3-pro-preview", "MEDIA_RESOLUTION_HIGH", false},
		{"endpoints/123", "MEDIA_RESOLUTION_HIGH", false},
	} {
		body := `{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}],"generationConfig":{"media_resolution":"` + tc.resolution + `"}}`
		result, err := AssessFieldCoverage([]byte(body), rows, tc.model, true)
		require.NoError(t, err)
		require.Empty(t, result.Rejected, tc.model)
		require.Equal(t, tc.dropped, slices.Contains(result.Ignored, path), "%s %q", tc.model, tc.resolution)
	}
}

func TestAssessFieldCoverageEmbeddingEndUser(t *testing.T) {
	for _, tc := range []struct {
		schema filterapi.APISchemaName
		model  string
	}{
		{filterapi.APISchemaAWSBedrock, "amazon.titan-embed-text-v2:0"},
		{filterapi.APISchemaGCPVertexAI, "text-embedding-005"},
	} {
		rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		for user, want := range map[string]bool{`,"user":"u-1"`: true, `,"user":""`: false, ``: false} {
			result, err := AssessFieldCoverage([]byte(`{"model":"`+tc.model+`","input":"hello"`+user+`}`), rows, tc.model, true)
			require.NoError(t, err)
			require.Empty(t, result.Rejected, tc.schema)
			require.Equal(t, want, slices.Contains(result.Ignored, "user"), "%s %s", tc.schema, user)
		}
	}
}

func TestAssessFieldCoverageConverseAssistantImageURLIsDroppedNotRefused(t *testing.T) {
	rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock})
	require.True(t, found)
	for _, tc := range []struct {
		role, url string
		rejected  bool
		dropped   bool
	}{
		{"user", "https://example.invalid/a.png", true, false},
		{"user", "data:image/png;base64,AA==", false, false},
		{"assistant", "https://example.invalid/a.png", false, true},
		{"assistant", "data:image/png;base64,AA==", false, true},
	} {
		content := `[{"type":"text","text":"see"},{"type":"image_url","image_url":{"url":"` + tc.url + `"}}]`
		body := `{"model":"anthropic.claude-sonnet-4-5","messages":[{"role":"` + tc.role + `","content":` + content + `},{"role":"user","content":"go"}]}`
		for _, strict := range []bool{false, true} {
			result, err := AssessFieldCoverage([]byte(body), rows, "", strict)
			require.NoError(t, err)
			require.Equal(t, tc.rejected, slices.Contains(result.Rejected, "messages[].content[].image_url.url"), "%s %s %v", tc.role, tc.url, strict)
			require.Equal(t, tc.dropped && strict, slices.Contains(result.Rejected, "messages[].assistant.content[].image_url"), "%s %s %v", tc.role, tc.url, strict)
			require.Equal(t, tc.dropped && !strict, slices.Contains(result.Ignored, "messages[].assistant.content[].image_url"), "%s %s %v", tc.role, tc.url, strict)
		}
	}
}

func messagesRequest(t *testing.T, schema filterapi.APISchemaName, body string) string {
	t.Helper()
	_, req, _, _, err := (MessagesEndpointSpec{}).ParseBody([]byte(body), false)
	require.NoError(t, err)
	tr, err := (MessagesEndpointSpec{}).GetTranslator(filterapi.VersionedAPISchema{Name: schema}, "")
	require.NoError(t, err)
	_, out, err := tr.RequestBody([]byte(body), req, false)
	require.NoError(t, err)
	return string(out)
}

func TestAssessFieldCoverageMessagesAssistantToolResult(t *testing.T) {
	const path = "messages[].content[].tool_result"
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaOpenAI, filterapi.APISchemaAWSBedrock} {
		rows, found := FieldCoverageFor("messages", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for _, tc := range []struct {
			name, content string
			dropped       bool
		}{
			{"text string", `"result"`, true},
			{"text blocks", `[{"type":"text","text":"result"}]`, true},
			{"image block", `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]`, true},
			{"empty string", `""`, false},
			{"empty text block", `[{"type":"text","text":""}]`, false},
			{"no content", `[]`, false},
		} {
			for _, role := range []string{"assistant", "user"} {
				toolResult := `{"type":"tool_result","tool_use_id":"t1","content":` + tc.content + `}`
				body := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"},{"role":"` + role + `","content":[{"type":"text","text":"answer"},` + toolResult + `]},{"role":"user","content":"go"}]}`
				want := tc.dropped && role == "assistant"
				result, err := AssessFieldCoverage([]byte(body), rows, "", false)
				require.NoError(t, err)
				require.Equal(t, want, slices.Contains(result.Ignored, path), "%s %s %s report", schema, tc.name, role)
				strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
				require.NoError(t, err)
				require.Equal(t, want, slices.Contains(strict.Rejected, path), "%s %s %s strict", schema, tc.name, role)

				// Only a row for content the translator drops may fire: removing the block from a
				// dropped turn leaves the translation equal, and removing it from a user turn changes it.
				if !tc.dropped {
					continue
				}
				reduced := strings.Replace(body, `,`+toolResult, "", 1)
				require.Equal(t, role == "assistant", messagesRequest(t, schema, body) == messagesRequest(t, schema, reduced), "%s %s %s translator", schema, tc.name, role)
			}
		}
	}
}

// chatRequest translates a chat body for the schema and returns the outgoing request.
func chatRequest(t *testing.T, schema filterapi.APISchemaName, body string) string {
	t.Helper()
	_, req, _, _, err := (ChatCompletionsEndpointSpec{}).ParseBody([]byte(body), false)
	require.NoError(t, err)
	tr, err := (ChatCompletionsEndpointSpec{}).GetTranslator(filterapi.VersionedAPISchema{Name: schema}, "")
	require.NoError(t, err)
	_, out, err := tr.RequestBody([]byte(body), req, false)
	require.NoError(t, err)
	return string(out)
}

func TestAssessFieldCoverageChatMediaResolutionDroppedOutsideVertex(t *testing.T) {
	const path = "generationConfig.media_resolution"
	for _, tc := range []struct {
		schema filterapi.APISchemaName
		model  string
	}{
		{filterapi.APISchemaAWSBedrock, "anthropic.claude-3-5-sonnet-20241022-v2:0"},
		{filterapi.APISchemaAWSAnthropic, "anthropic.claude-sonnet-4-5-20250929-v1:0"},
		{filterapi.APISchemaGCPAnthropic, "claude-sonnet-4-5@20250929"},
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		for resolution, want := range map[string]bool{"MEDIA_RESOLUTION_HIGH": true, "": false} {
			body := `{"model":"` + tc.model + `","messages":[{"role":"user","content":[{"type":"text","text":"see"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}],"generationConfig":{"media_resolution":"` + resolution + `"}}`
			result, err := AssessFieldCoverage([]byte(body), rows, tc.model, true)
			require.NoError(t, err)
			require.Empty(t, result.Rejected, tc.schema)
			require.Equal(t, want, slices.Contains(result.Ignored, path), "%s %q", tc.schema, resolution)
		}
		high := `{"model":"` + tc.model + `","messages":[{"role":"user","content":[{"type":"text","text":"see"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}],"generationConfig":{"media_resolution":"MEDIA_RESOLUTION_HIGH"}}`
		none := strings.Replace(high, `,"generationConfig":{"media_resolution":"MEDIA_RESOLUTION_HIGH"}`, "", 1)
		require.Equal(t, chatRequest(t, tc.schema, none), chatRequest(t, tc.schema, high), tc.schema)
	}
}

func TestAssessFieldCoverageChatCustomToolCallIsRefused(t *testing.T) {
	const path = "messages[].assistant.tool_calls[].custom"
	body := `{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"custom","custom":{"name":"f","input":"x"}}]},{"role":"user","content":"go"}]}`
	for _, schema := range []filterapi.APISchemaName{
		filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic, filterapi.APISchemaAWSBedrock, filterapi.APISchemaGCPVertexAI,
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for _, strict := range []bool{false, true} {
			result, err := AssessFieldCoverage([]byte(body), rows, "", strict)
			require.NoError(t, err)
			require.Contains(t, result.Rejected, path, "%s strict=%t", schema, strict)
		}
	}
}

func TestAssessFieldCoverageObjectReasoningContentOpaqueData(t *testing.T) {
	const path = "messages[].assistant.reasoning_content"
	for _, schema := range []filterapi.APISchemaName{
		filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic, filterapi.APISchemaAWSBedrock, filterapi.APISchemaGCPVertexAI,
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for reasoning, want := range map[string][]string{
			`"plan"`:                             nil,
			`{"text":"plan"}`:                    nil,
			`{"text":"plan","signature":""}`:     nil,
			`{"text":"plan","signature":"c2ln"}`: {path + ".signature"},
			`{"redactedContent":"YWJj"}`:         {path + ".redactedContent"},
			`{"reasoningContent":{"reasoningText":{"text":"plan","signature":"c2ln"}}}`: {path + ".reasoningContent.reasoningText.signature"},
			`{"reasoningContent":{"redactedContent":"YWJj"}}`:                           {path + ".reasoningContent.redactedContent"},
		} {
			body := `{"model":"m","messages":[{"role":"assistant","content":"answer","reasoning_content":` + reasoning + `},{"role":"user","content":"go"}]}`
			lenient, err := AssessFieldCoverage([]byte(body), rows, "", false)
			require.NoError(t, err)
			require.Empty(t, lenient.Rejected, "%s %s", schema, reasoning)
			strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Equal(t, want, strict.Rejected, "%s %s", schema, reasoning)
		}
	}
}

func TestAssessFieldCoverageChatReviewedRows(t *testing.T) {
	const system = `{"model":"claude-sonnet-4-5","messages":[{"role":"system","content":[{"type":"text","text":"x"},{"type":"file","file":{"file_data":"data:application/pdf;base64,AA=="}}]},{"role":"user","content":"hi"}]}`
	const assistantImage = `{"model":"claude-sonnet-4-5","messages":[{"role":"assistant","content":[{"type":"text","text":"x"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]},{"role":"user","content":"hi"}]}`
	const tool = `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","eager_input_streaming":false}}]}`
	const thoughts = `{"model":"m","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled","budget_tokens":2048,"includeThoughts":true}}`
	assess := func(schema filterapi.APISchemaName, body string) CoverageResult {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		report, err := AssessFieldCoverage([]byte(body), rows, "", false)
		require.NoError(t, err)
		return report
	}
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic} {
		require.Empty(t, assess(schema, system).Rejected, schema)
		require.Equal(t, []string{"messages[].system.content[].file"}, assess(schema, system).Ignored, schema)
		require.Contains(t, assess(schema, assistantImage).Rejected, "messages[].assistant.content[].image_url", schema)
		require.Contains(t, assess(schema, thoughts).Ignored, "thinking.enabled.includeThoughts", schema)
		require.Empty(t, assess(schema, tool).Ignored, schema)
	}
	require.Contains(t, assess(filterapi.APISchemaAWSBedrock, tool).Ignored, "tools[].function.eager_input_streaming")
	require.Contains(t, assess(filterapi.APISchemaGCPVertexAI, tool).Ignored, "tools[].function.eager_input_streaming")
	require.Contains(t, assess(filterapi.APISchemaAWSBedrock, thoughts).Ignored, "thinking.enabled.includeThoughts")
	require.Empty(t, assess(filterapi.APISchemaGCPVertexAI, thoughts).Ignored)
}

// vertexEmbeddingRequest translates an embeddings body for Vertex AI and returns the outgoing request.
func vertexEmbeddingRequest(t *testing.T, body string) string {
	t.Helper()
	_, req, _, _, err := (EmbeddingsEndpointSpec{}).ParseBody([]byte(body), false)
	require.NoError(t, err)
	tr, err := (EmbeddingsEndpointSpec{}).GetTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI}, "")
	require.NoError(t, err)
	_, out, err := tr.RequestBody([]byte(body), req, false)
	require.NoError(t, err)
	return string(out)
}

func TestAssessFieldCoverageVertexEmbeddingItemTitle(t *testing.T) {
	const (
		path     = "input[].title"
		lost     = `{"content":"body","title":"Lost title"`
		kept     = `{"content":"body","title":"Kept title"`
		document = `,"task_type":"RETRIEVAL_DOCUMENT"`
		query    = `,"task_type":"RETRIEVAL_QUERY"`
	)
	rows, found := FieldCoverageFor("embeddings", filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
	require.True(t, found)
	// An item title named "Lost" is one the translator clears or replaces with the global title; the others survive.
	for _, tc := range []struct {
		name, model, input, extra string
	}{
		{"no task type", "text-embedding-005", lost + `}`, ""},
		{"retrieval document item", "text-embedding-005", kept + document + `}`, ""},
		{"other item task type", "text-embedding-005", lost + query + `}`, ""},
		{"global query overrides item document", "text-embedding-005", lost + document + `}`, `,"task_type":"RETRIEVAL_QUERY"`},
		{"global document overrides item query", "text-embedding-005", kept + query + `}`, `,"task_type":"RETRIEVAL_DOCUMENT"`},
		{"global title replaces item title", "text-embedding-005", lost + document + `}`, `,"title":"Global title"`},
		{"item title equals global title", "text-embedding-005", `{"content":"body","title":"Global title"}`, `,"title":"Global title"`},
		{"global title without item title", "text-embedding-005", `{"content":"body"}`, `,"title":"Global title"`},
		{"empty global title", "text-embedding-005", lost + `}`, `,"title":""`},
		{"empty item title", "text-embedding-005", `{"content":"body","title":""}`, ""},
		{"no item title", "text-embedding-005", `{"content":"body"}`, ""},
		{"array one dropped", "text-embedding-005", `[` + kept + document + `},` + lost + `}]`, ""},
		{"array all kept", "text-embedding-005", `[` + kept + document + `},` + kept + document + `}]`, ""},
		{"array global document", "text-embedding-005", `[` + kept + `},` + kept + query + `}]`, `,"task_type":"RETRIEVAL_DOCUMENT"`},
		{"string content array", "text-embedding-005", `{"content":["a","b"],"title":"Lost title"}`, ""},
		{"plain string input", "text-embedding-005", `"body"`, ""},
		{"gemini-embedding-001", "gemini-embedding-001", lost + `}`, ""},
	} {
		body := `{"model":"` + tc.model + `","input":` + tc.input + tc.extra + `}`
		dropped := strings.Contains(tc.input, "Lost title")
		for _, strict := range []bool{false, true} {
			result, err := AssessFieldCoverage([]byte(body), rows, tc.model, strict)
			require.NoError(t, err)
			var wantRejected, wantIgnored []string
			switch {
			case dropped && strict:
				wantRejected = []string{path}
			case dropped:
				wantIgnored = []string{path}
			}
			require.Equal(t, wantRejected, result.Rejected, "%s strict=%t", tc.name, strict)
			require.Equal(t, wantIgnored, result.Ignored, "%s strict=%t", tc.name, strict)
		}
		sent := vertexEmbeddingRequest(t, body)
		require.NotContains(t, sent, "Lost title", "%s translator", tc.name)
		for _, title := range []string{"Kept title", "Global title"} {
			if strings.Contains(tc.input+tc.extra, title) {
				require.Contains(t, sent, title, "%s translator", tc.name)
			}
		}
	}

	body := `{"model":"gemini-embedding-2-preview","input":` + lost + `}}`
	result, err := AssessFieldCoverage([]byte(body), rows, "gemini-embedding-2-preview", true)
	require.NoError(t, err)
	require.Equal(t, []string{"input"}, result.Rejected, "embedContent models refuse object input instead")
}

func TestAssessFieldCoverageChatToolCacheControl(t *testing.T) {
	const (
		path = "messages[].tool.cache_control"
		tool = `{"role":"tool","tool_call_id":"c1","content":"result","cache_control":{"type":"ephemeral"}}`
	)
	body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},` + tool + `]}`
	for _, tc := range []struct {
		schema filterapi.APISchemaName
		body   string
		want   []string
	}{
		{filterapi.APISchemaAWSBedrock, body, []string{path}},
		{filterapi.APISchemaGCPVertexAI, body, []string{path}},
		{filterapi.APISchemaAWSAnthropic, body, nil},
		{filterapi.APISchemaGCPAnthropic, body, nil},
		{filterapi.APISchemaAWSBedrock, strings.Replace(body, `,"cache_control":{"type":"ephemeral"}`, "", 1), nil},
		{filterapi.APISchemaGCPVertexAI, strings.Replace(body, `,"cache_control":{"type":"ephemeral"}`, "", 1), nil},
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		for _, strict := range []bool{false, true} {
			result, err := AssessFieldCoverage([]byte(tc.body), rows, "", strict)
			require.NoError(t, err)
			require.Equal(t, tc.want, result.Ignored, "%s strict=%t", tc.schema, strict)
			require.Empty(t, result.Rejected, "%s strict=%t", tc.schema, strict)
		}
	}
}

func TestAssessFieldCoverageChatNonUserMediaParts(t *testing.T) {
	const (
		file  = `{"type":"file","file":{"file_id":"file-123"}}`
		audio = `{"type":"input_audio","input_audio":{"data":"QVVESU9EQVRB","format":"wav"}}`
	)
	for _, schema := range []filterapi.APISchemaName{filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic, filterapi.APISchemaGCPVertexAI} {
		t.Run(string(schema), func(t *testing.T) {
			rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
			require.True(t, found)
			for _, part := range []struct{ name, json, marker, userPath string }{
				{"file", file, "file-123", "messages[].content[].file"},
				{"input_audio", audio, "QVVESU9EQVRB", "messages[].content[].input_audio"},
			} {
				// The translators drop the media of system and developer turns and keep their text.
				for _, role := range []string{"system", "developer"} {
					body := `{"model":"claude-sonnet-4-5","messages":[{"role":"` + role + `","content":[{"type":"text","text":"keep me"},` + part.json + `]},{"role":"user","content":"hi"}]}`
					sent := chatRequest(t, schema, body)
					require.Contains(t, sent, "keep me", "%s %s %s", schema, role, part.name)
					require.NotContains(t, sent, part.marker, "%s %s %s", schema, role, part.name)
					want := []string{"messages[]." + role + ".content[]." + part.name}
					report, err := AssessFieldCoverage([]byte(body), rows, "", false)
					require.NoError(t, err)
					require.Empty(t, report.Rejected, "%s %s %s", schema, role, part.name)
					require.Equal(t, want, report.Ignored, "%s %s %s", schema, role, part.name)
					strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
					require.NoError(t, err)
					require.Equal(t, want, strict.Rejected, "%s %s %s", schema, role, part.name)
				}
				// A user turn with the same part is refused by the translator, except that Vertex AI carries inline audio.
				body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[` + part.json + `]}]}`
				report, err := AssessFieldCoverage([]byte(body), rows, "", false)
				require.NoError(t, err)
				if schema == filterapi.APISchemaGCPVertexAI && part.name == "input_audio" {
					require.Empty(t, report.Rejected, "%s %s", schema, part.name)
					continue
				}
				path := part.userPath
				if schema == filterapi.APISchemaGCPVertexAI {
					path += ".file_id"
				}
				require.Equal(t, []string{path}, report.Rejected, "%s %s", schema, part.name)
			}
		})
	}
}

// A system or developer turn keeps its text and loses an image part on every backend; the user path of the same image is carried.
func TestAssessFieldCoverageChatNonUserImage(t *testing.T) {
	const image = `{"type":"image_url","image_url":{"url":"data:image/png;base64,SU1BR0VEQVRB"}}`
	for _, schema := range []filterapi.APISchemaName{
		filterapi.APISchemaAWSBedrock, filterapi.APISchemaGCPVertexAI, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaGCPAnthropic,
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: schema})
		require.True(t, found)
		for _, role := range []string{"system", "developer"} {
			body := `{"model":"claude-sonnet-4-5","messages":[{"role":"` + role + `","content":[{"type":"text","text":"keep me"},` + image + `]},{"role":"user","content":"hi"}]}`
			sent := chatRequest(t, schema, body)
			require.Contains(t, sent, "keep me", "%s %s", schema, role)
			require.NotContains(t, sent, "SU1BR0VEQVRB", "%s %s", schema, role)
			want := []string{"messages[]." + role + ".content[].image_url"}
			report, err := AssessFieldCoverage([]byte(body), rows, "", false)
			require.NoError(t, err)
			require.Empty(t, report.Rejected, "%s %s", schema, role)
			require.Equal(t, want, report.Ignored, "%s %s", schema, role)
			strict, err := AssessFieldCoverage([]byte(body), rows, "", true)
			require.NoError(t, err)
			require.Equal(t, want, strict.Rejected, "%s %s", schema, role)
		}
		user := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[` + image + `]}]}`
		require.Contains(t, chatRequest(t, schema, user), "SU1BR0VEQVRB", schema)
		report, err := AssessFieldCoverage([]byte(user), rows, "", true)
		require.NoError(t, err)
		require.Empty(t, report.Ignored, schema)
		require.Empty(t, report.Rejected, schema)
	}
}

// cache_control on a tool call is lost on Converse and Vertex, for every call of the message; the Anthropic backends carry it.
func TestAssessFieldCoverageChatToolCallCacheControl(t *testing.T) {
	const path = "messages[].assistant.tool_calls[].cache_control"
	call := func(id, cache string) string {
		return `{"id":"` + id + `","type":"function","function":{"name":"f","arguments":"{}"}` + cache + `}`
	}
	cache := `,"cache_control":{"type":"ephemeral"}`
	message := func(calls ...string) string {
		return `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"},{"role":"assistant","tool_calls":[` + strings.Join(calls, ",") + `]}]}`
	}
	for _, tc := range []struct {
		schema filterapi.APISchemaName
		body   string
		want   []string
	}{
		{filterapi.APISchemaAWSBedrock, message(call("c1", cache)), []string{path}},
		{filterapi.APISchemaAWSBedrock, message(call("c1", ""), call("c2", cache)), []string{path}},
		{filterapi.APISchemaGCPVertexAI, message(call("c1", cache)), []string{path}},
		{filterapi.APISchemaGCPVertexAI, message(call("c1", ""), call("c2", cache)), []string{path}},
		{filterapi.APISchemaAWSAnthropic, message(call("c1", ""), call("c2", cache)), nil},
		{filterapi.APISchemaGCPAnthropic, message(call("c1", ""), call("c2", cache)), nil},
		{filterapi.APISchemaAWSBedrock, message(call("c1", ""), call("c2", "")), nil},
		{filterapi.APISchemaGCPVertexAI, message(call("c1", ""), call("c2", "")), nil},
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		for _, strict := range []bool{false, true} {
			result, err := AssessFieldCoverage([]byte(tc.body), rows, "", strict)
			require.NoError(t, err)
			require.Equal(t, tc.want, result.Ignored, "%s strict=%t %s", tc.schema, strict, tc.body)
			require.Empty(t, result.Rejected, "%s strict=%t", tc.schema, strict)
		}
	}
}

func TestAssessFieldCoverageChatThinkingDisplay(t *testing.T) {
	for _, tc := range []struct {
		schema    filterapi.APISchemaName
		model     string
		forwarded bool
	}{
		{filterapi.APISchemaGCPVertexAI, "gemini-2.5-pro", false},
		{filterapi.APISchemaAWSBedrock, "anthropic.claude-sonnet-4-5-20250929-v1:0", true},
		{filterapi.APISchemaAWSAnthropic, "anthropic.claude-sonnet-4-5-20250929-v1:0", true},
		{filterapi.APISchemaGCPAnthropic, "claude-sonnet-4-5@20250929", true},
	} {
		rows, found := FieldCoverageFor("chat.completions", filterapi.VersionedAPISchema{Name: tc.schema})
		require.True(t, found)
		for _, thinking := range []struct{ name, json string }{
			{"enabled", `{"type":"enabled","budget_tokens":2048,"display":"summarized"}`},
			{"adaptive", `{"type":"adaptive","display":"summarized"}`},
		} {
			body := `{"model":"` + tc.model + `","max_tokens":4096,"messages":[{"role":"user","content":"hi"}],"thinking":` + thinking.json + `}`
			require.Equal(t, tc.forwarded, strings.Contains(chatRequest(t, tc.schema, body), "summarized"), "%s %s translator", tc.schema, thinking.name)
			var want []string
			if !tc.forwarded {
				want = []string{"thinking." + thinking.name + ".display"}
			}
			for _, strict := range []bool{false, true} {
				result, err := AssessFieldCoverage([]byte(body), rows, tc.model, strict)
				require.NoError(t, err)
				require.Equal(t, want, result.Ignored, "%s %s strict=%t", tc.schema, thinking.name, strict)
				require.Empty(t, result.Rejected, "%s %s strict=%t", tc.schema, thinking.name, strict)
			}
			unset := strings.Replace(body, `,"display":"summarized"`, "", 1)
			result, err := AssessFieldCoverage([]byte(unset), rows, tc.model, true)
			require.NoError(t, err)
			require.Empty(t, result.Ignored, "%s %s without display", tc.schema, thinking.name)
		}
	}
}
