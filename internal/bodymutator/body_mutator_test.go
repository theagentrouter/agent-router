// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package bodymutator

import (
	"bytes"
	stdjson "encoding/json" //nolint: depguard // validate RFC 8259 output strictly in tests.
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestBodyMutator_Mutate_Set(t *testing.T) {
	bodyMutations := &filterapi.HTTPBodyMutation{
		Set: []filterapi.HTTPBodyField{
			{Path: "service_tier", Value: "\"scale\""},
			{Path: "max_tokens", Value: "100"},
			{Path: "temperature", Value: "0.7"},
		},
	}

	originalBody := []byte(`{"model": "gpt-4", "service_tier": "default", "messages": []}`)
	mutator := NewBodyMutator(bodyMutations, originalBody)

	requestBody := []byte(`{"model": "gpt-4", "service_tier": "default", "messages": []}`)

	mutatedBody, err := mutator.Mutate(requestBody)
	require.NoError(t, err)

	var result map[string]interface{}
	err = json.Unmarshal(mutatedBody, &result)
	require.NoError(t, err)

	require.Equal(t, "scale", result["service_tier"])
	require.Equal(t, float64(100), result["max_tokens"])
	require.Equal(t, 0.7, result["temperature"])
	require.Equal(t, "gpt-4", result["model"])
}

func TestBodyMutator_Mutate_Remove(t *testing.T) {
	bodyMutations := &filterapi.HTTPBodyMutation{
		Remove: []string{"service_tier", "internal_flag"},
	}

	originalBody := []byte(`{"model": "gpt-4", "service_tier": "default", "internal_flag": true, "messages": []}`)
	mutator := NewBodyMutator(bodyMutations, originalBody)

	requestBody := []byte(`{"model": "gpt-4", "service_tier": "default", "internal_flag": true, "messages": []}`)
	before := bytes.Clone(requestBody)

	mutatedBody, err := mutator.Mutate(requestBody)
	require.NoError(t, err)
	require.Equal(t, before, requestBody, "removing fields must preserve the caller's request body")

	var result map[string]interface{}
	err = json.Unmarshal(mutatedBody, &result)
	require.NoError(t, err)

	require.NotContains(t, result, "service_tier")
	require.NotContains(t, result, "internal_flag")
	require.Equal(t, "gpt-4", result["model"])
	require.Contains(t, result, "messages")
}

func TestBodyMutator_Mutate_SetAndRemove(t *testing.T) {
	bodyMutations := &filterapi.HTTPBodyMutation{
		Set: []filterapi.HTTPBodyField{
			{Path: "service_tier", Value: "\"premium\""},
			{Path: "new_field", Value: "\"added\""},
		},
		Remove: []string{"internal_flag"},
	}

	originalBody := []byte(`{"model": "gpt-4", "service_tier": "default", "internal_flag": true}`)
	mutator := NewBodyMutator(bodyMutations, originalBody)

	requestBody := []byte(`{"model": "gpt-4", "service_tier": "default", "internal_flag": true}`)

	mutatedBody, err := mutator.Mutate(requestBody)
	require.NoError(t, err)

	var result map[string]interface{}
	err = json.Unmarshal(mutatedBody, &result)
	require.NoError(t, err)

	require.Equal(t, "premium", result["service_tier"])
	require.Equal(t, "added", result["new_field"])
	require.NotContains(t, result, "internal_flag")
	require.Equal(t, "gpt-4", result["model"])
}

func TestBodyMutator_Mutate_ComplexValues(t *testing.T) {
	bodyMutations := &filterapi.HTTPBodyMutation{
		Set: []filterapi.HTTPBodyField{
			{Path: "object_field", Value: `{"nested": "value", "number": 42}`},
			{Path: "array_field", Value: `[1, 2, 3]`},
			{Path: "null_field", Value: "null"},
			{Path: "boolean_field", Value: "true"},
		},
	}

	originalBody := []byte(`{"model": "gpt-4"}`)
	mutator := NewBodyMutator(bodyMutations, originalBody)

	requestBody := []byte(`{"model": "gpt-4"}`)

	mutatedBody, err := mutator.Mutate(requestBody)
	require.NoError(t, err)

	var result map[string]interface{}
	err = json.Unmarshal(mutatedBody, &result)
	require.NoError(t, err)

	require.Equal(t, "gpt-4", result["model"])

	// Check object field
	objectField, ok := result["object_field"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "value", objectField["nested"])
	require.Equal(t, float64(42), objectField["number"])

	// Check array field
	arrayField, ok := result["array_field"].([]interface{})
	require.True(t, ok)
	require.Equal(t, []interface{}{float64(1), float64(2), float64(3)}, arrayField)

	// Check null field
	require.Nil(t, result["null_field"])

	// Check boolean field
	require.Equal(t, true, result["boolean_field"])
}

func TestBodyMutator_Mutate_NoMutations(t *testing.T) {
	mutator := NewBodyMutator(nil, nil)

	requestBody := []byte(`{"model": "gpt-4", "service_tier": "default"}`)

	mutatedBody, err := mutator.Mutate(requestBody)
	require.NoError(t, err)

	require.Equal(t, requestBody, mutatedBody)
}

func TestBodyMutator_Mutate_InvalidJSON(t *testing.T) {
	bodyMutations := &filterapi.HTTPBodyMutation{
		Set: []filterapi.HTTPBodyField{
			{Path: "service_tier", Value: "premium"},
		},
	}

	originalBody := []byte(`{"model": "gpt-4"}`)
	mutator := NewBodyMutator(bodyMutations, originalBody)

	invalidRequestBody := []byte(`{invalid json}`)

	// sjson is more graceful and can handle malformed JSON
	mutatedBody, err := mutator.Mutate(invalidRequestBody)
	require.NoError(t, err)
	require.NotNil(t, mutatedBody)

	// The result should have the mutation applied
	require.Contains(t, string(mutatedBody), "service_tier")
	require.Contains(t, string(mutatedBody), "premium")
}

func TestBodyMutator_Mutate_InvalidJSONValue(t *testing.T) {
	bodyMutations := &filterapi.HTTPBodyMutation{
		Set: []filterapi.HTTPBodyField{
			{Path: "service_tier", Value: "not valid json but will be treated as string"},
			{Path: "valid_field", Value: "\"valid\""},
		},
	}

	originalBody := []byte(`{"model": "gpt-4"}`)
	mutator := NewBodyMutator(bodyMutations, originalBody)

	requestBody := []byte(`{"model": "gpt-4"}`)

	mutatedBody, err := mutator.Mutate(requestBody)
	require.NoError(t, err)

	var result map[string]interface{}
	err = json.Unmarshal(mutatedBody, &result)
	require.NoError(t, err)

	// Invalid JSON values should be treated as strings
	require.Equal(t, "not valid json but will be treated as string", result["service_tier"])
	require.Equal(t, "valid", result["valid_field"])
}

func TestBodyMutator_Mutate_DoesNotMutateInput(t *testing.T) {
	const original = `{"model":"gpt-4","service_tier":"default"}`
	for _, tc := range []struct {
		name   string
		remove []string
		value  string
		want   string
	}{
		{
			name:  "shorter quoted value",
			value: `"scale"`,
			want:  `{"model":"gpt-4","service_tier":"scale"}`,
		},
		{
			name:   "longer plain value after removing an absent key",
			remove: []string{"absent_key"},
			value:  "priority",
			want:   `{"model":"gpt-4","service_tier":"priority"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutator := NewBodyMutator(&filterapi.HTTPBodyMutation{
				Remove: tc.remove,
				Set:    []filterapi.HTTPBodyField{{Path: "service_tier", Value: tc.value}},
			}, nil)
			requestBody := []byte(original)

			mutatedBody, err := mutator.Mutate(requestBody)
			require.NoError(t, err)
			require.Equal(t, []byte(tc.want), mutatedBody)
			require.True(t, bytes.Equal([]byte(original), requestBody), "Mutate must not modify the caller's buffer")
		})
	}
}

func TestBodyMutator_Mutate_InvalidJSONLikeStrings(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "iso date", value: "2023-06-01"},
		{name: "semver version", value: "1.2.3"},
		{name: "leading plus number", value: "+123"},
		{name: "leading zero number", value: "007"},
		{name: "lone minus", value: "-"},
		{name: "incomplete exponent", value: "1e"},
		{name: "single quote char", value: `"`},
		{name: "multiple quoted tokens", value: `"a" "b"`},
		{name: "unescaped newline in quotes", value: "\"line1\nline2\""},
		{name: "braces not valid json", value: "{not json}"},
		{name: "concatenated json objects", value: `{"a":1}{"b":2}`},
		{name: "brackets not valid json", value: "[foo]"},
		{name: "multiple json numbers", value: "1 2"},
		{name: "empty string", value: ""},
		{name: "whitespace only", value: "   "},
		{name: "non-ascii whitespace before digits", value: "\u00a042"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mutator := NewBodyMutator(&filterapi.HTTPBodyMutation{
				Set: []filterapi.HTTPBodyField{{Path: "field", Value: tc.value}},
			}, nil)
			mutatedBody, err := mutator.Mutate([]byte(`{"model":"gpt-4"}`))
			require.NoError(t, err)
			require.True(t, stdjson.Valid(mutatedBody), "mutated body must be valid RFC 8259 JSON: %s", string(mutatedBody))

			var result map[string]any
			require.NoError(t, json.Unmarshal(mutatedBody, &result), "mutated body must unmarshal cleanly: %s", string(mutatedBody))
			require.Equal(t, tc.value, result["field"])
			require.Equal(t, "gpt-4", result["model"])
		})
	}
}

func TestBodyMutator_Mutate_WhitespacePaddedJSON(t *testing.T) {
	mutator := NewBodyMutator(&filterapi.HTTPBodyMutation{
		Set: []filterapi.HTTPBodyField{
			{Path: "max_tokens", Value: "  42  "},
			{Path: "stream", Value: "\ttrue\n"},
			{Path: "service_tier", Value: `  "scale"  `},
			{Path: "meta", Value: " {\"k\": 1} "},
			{Path: "padded_plain", Value: "  hello  "},
		},
	}, nil)
	mutatedBody, err := mutator.Mutate([]byte(`{"model":"gpt-4"}`))
	require.NoError(t, err)
	require.True(t, stdjson.Valid(mutatedBody))

	var result map[string]any
	require.NoError(t, json.Unmarshal(mutatedBody, &result))
	require.Equal(t, float64(42), result["max_tokens"])
	stream, ok := result["stream"].(bool)
	require.True(t, ok)
	require.True(t, stream)
	require.Equal(t, "scale", result["service_tier"])
	require.Equal(t, map[string]any{"k": float64(1)}, result["meta"])
	require.Equal(t, "  hello  ", result["padded_plain"])
}
