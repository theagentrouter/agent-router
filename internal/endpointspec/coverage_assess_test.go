// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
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
				if schema != filterapi.APISchemaGCPVertexAI || !tc.vertexMapped {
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
			{"auto", "tool_choice.auto.disable_parallel_tool_use", `{"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`},
			{"any", "tool_choice.any.disable_parallel_tool_use", `{"tool_choice":{"type":"any","disable_parallel_tool_use":true}}`},
			{"tool", "tool_choice.tool.disable_parallel_tool_use", `{"tool_choice":{"type":"tool","name":"lookup","disable_parallel_tool_use":true}}`},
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
	result, err := AssessFieldCoverage([]byte(`{"tool_choice":{"type":"auto","disable_parallel_tool_use":false}}`), rows, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)
	require.Equal(t, []string{"tool_choice.auto.disable_parallel_tool_use"}, result.Ignored)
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
				body:         `{"parallel_tool_calls":false}`,
				wantRejected: []string{"parallel_tool_calls"},
			},
			{
				name:        "true remains a hint",
				body:        `{"parallel_tool_calls":true}`,
				wantIgnored: []string{"parallel_tool_calls"},
			},
			{
				name:        "other values remain a hint",
				body:        `{"parallel_tool_calls":"other"}`,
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
