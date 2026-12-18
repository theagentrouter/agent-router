// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestPathMatchesTypedNestedFields(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}`)
	var request any
	require.NoError(t, json.Unmarshal(body, &request))

	for _, test := range []struct {
		name string
		path string
		want bool
	}{
		{name: "typed content", path: "messages[].content[].text.cache_control", want: true},
		{name: "non-matching type", path: "messages[].content[].image.cache_control", want: false},
		{name: "nested tool result", path: "messages[].content[].tool_result.content[].text.cache_control", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "nested tool result" {
				body = []byte(`{"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}]}`)
				require.NoError(t, json.Unmarshal(body, &request))
			}
			require.Equal(t, test.want, pathMatches(request, strings.Split(test.path, "."), func(any) bool { return true }, false))
		})
	}
}

func TestFieldCoverageRegistryMatchesMessageAndChatTranslators(t *testing.T) {
	for _, test := range []struct {
		endpoint         string
		schema           filterapi.APISchemaName
		selectTranslator func(filterapi.VersionedAPISchema) error
	}{
		{endpoint: "messages", schema: filterapi.APISchemaGCPAnthropic, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (MessagesEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "messages", schema: filterapi.APISchemaAWSAnthropic, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (MessagesEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "messages", schema: filterapi.APISchemaAnthropic, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (MessagesEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "messages", schema: filterapi.APISchemaOpenAI, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (MessagesEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "messages", schema: filterapi.APISchemaAWSBedrock, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (MessagesEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "chat.completions", schema: filterapi.APISchemaOpenAI, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (ChatCompletionsEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "chat.completions", schema: filterapi.APISchemaAWSOpenAI, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (ChatCompletionsEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "chat.completions", schema: filterapi.APISchemaAWSBedrock, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (ChatCompletionsEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "chat.completions", schema: filterapi.APISchemaAWSAnthropic, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (ChatCompletionsEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "chat.completions", schema: filterapi.APISchemaAzureOpenAI, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (ChatCompletionsEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "chat.completions", schema: filterapi.APISchemaGCPVertexAI, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (ChatCompletionsEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
		{endpoint: "chat.completions", schema: filterapi.APISchemaGCPAnthropic, selectTranslator: func(s filterapi.VersionedAPISchema) error {
			_, err := (ChatCompletionsEndpointSpec{}).GetTranslator(s, "")
			return err
		}},
	} {
		t.Run(string(test.schema)+"/"+test.endpoint, func(t *testing.T) {
			schema := filterapi.VersionedAPISchema{Name: test.schema}
			require.NoError(t, test.selectTranslator(schema))
			coverage, ok := FieldCoverageFor(test.endpoint, schema)
			require.True(t, ok, "selected translator has no field coverage table")
			for path, row := range coverage {
				require.NotEmpty(t, path)
				switch row.Decision {
				case Mapped, Passthrough:
					if row.ModelGate == nil {
						require.Zero(t, row.Class)
						require.Empty(t, row.Reason)
					} else {
						require.NotEmpty(t, row.ModelGate.SupportedModels)
						require.NotZero(t, row.ModelGate.FallbackClass)
						require.NotEmpty(t, row.ModelGate.FallbackReason)
					}
				case Unsupported:
					require.NotZero(t, row.Class)
					require.NotEmpty(t, row.Reason)
				default:
					require.FailNow(t, "unknown coverage decision", "%q: %d", path, row.Decision)
				}
			}
		})
	}
}

func TestAssessFieldCoverageMatchRoles(t *testing.T) {
	coverage := map[string]FieldCoverage{
		"messages[].content[].tool_use": {Decision: Unsupported, Class: Content, Reason: "user only", MatchRoles: []string{"user"}},
	}
	assistant := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"i","name":"f","input":{}}]}]}`)
	result, err := AssessFieldCoverage(assistant, coverage, "", true)
	require.NoError(t, err)
	require.Empty(t, result.Rejected)

	user := []byte(`{"messages":[{"role":"assistant","content":"x"},{"role":"user","content":[{"type":"tool_use","id":"i","name":"f","input":{}}]}]}`)
	result, err = AssessFieldCoverage(user, coverage, "", true)
	require.NoError(t, err)
	require.Equal(t, []string{"messages[].content[].tool_use"}, result.Rejected)
}

func TestFieldCoveragePathsHaveNoCommaOrSpace(t *testing.T) {
	for key, rows := range translatorFieldCoverage {
		for path := range rows {
			if strings.ContainsAny(path, ", ") {
				t.Errorf("%s %s: path %q contains a comma or space", key.endpoint, key.schema, path)
			}
		}
	}
}
