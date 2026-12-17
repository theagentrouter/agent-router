// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"testing"

	"github.com/stretchr/testify/require"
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
