// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestConverseEndpointSpec_ParseBody(t *testing.T) {
	spec := ConverseEndpointSpec{ModelID: "m", Stream: true}

	t.Run("valid", func(t *testing.T) {
		body := []byte(`{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`)
		model, req, stream, mutated, err := spec.ParseBody(body, false)
		require.NoError(t, err)
		require.Equal(t, "m", model)
		require.True(t, stream)
		require.Nil(t, mutated)
		require.Equal(t, "m", req.ModelID)
		require.Len(t, req.Messages, 1)
	})
	t.Run("invalid JSON is a malformed request", func(t *testing.T) {
		_, _, _, _, err := spec.ParseBody([]byte(`{`), false)
		require.ErrorIs(t, err, internalapi.ErrMalformedRequest)
	})
	t.Run("parse error does not leak the body", func(t *testing.T) {
		_, _, _, _, err := spec.ParseBody([]byte(`{"text":"SECRET-SENTINEL"} oops`), false)
		require.ErrorIs(t, err, internalapi.ErrMalformedRequest)
		require.NotContains(t, err.Error(), "SECRET-SENTINEL")
	})
	t.Run("valid JSON that does not fit the typed struct is still accepted", func(t *testing.T) {
		model, req, _, _, err := spec.ParseBody([]byte(`{"messages":"not-a-list","somethingNew":1}`), false)
		require.NoError(t, err)
		require.Equal(t, "m", model)
		require.NotNil(t, req)
		require.Empty(t, req.Messages)
		require.Equal(t, "m", req.ModelID)
		require.True(t, req.Stream)
	})
}

func TestConverseEndpointSpec_GetTranslator(t *testing.T) {
	spec := ConverseEndpointSpec{}
	for _, name := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaAWSOpenAI} {
		_, err := spec.GetTranslator(filterapi.VersionedAPISchema{Name: name}, "")
		require.NoError(t, err, string(name))
	}
	for _, name := range []filterapi.APISchemaName{filterapi.APISchemaOpenAI, filterapi.APISchemaGCPVertexAI} {
		_, err := spec.GetTranslator(filterapi.VersionedAPISchema{Name: name}, "")
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody, string(name))
		require.ErrorContains(t, err, "only supports the AWSBedrock, AWSAnthropic and AWSOpenAI backend schemas")
	}
}

func TestConverseEndpointSpec_ParseMultipartBody(t *testing.T) {
	_, _, _, _, err := ConverseEndpointSpec{}.ParseMultipartBody(nil, "", false)
	require.Error(t, err)
}

// Guards the redactor against fields added to the schema later: every sentinel placed in a
// user-content position must be gone from the serialized redacted request.
func TestConverseEndpointSpec_Redact(t *testing.T) {
	body := `{
	  "system":[{"text":"SECRET-SYSTEM"},{"guardContent":{"text":{"text":"SECRET-GUARD","qualifiers":["grounding_source"]}}},{"cachePoint":{"type":"default"}}],
	  "messages":[
	    {"role":"user","content":[
	      {"text":"SECRET-TEXT"},
	      {"image":{"format":"png","source":{"bytes":"U0VDUkVULUlNQUdF"}}},
	      {"document":{"format":"txt","name":"SECRET-DOCNAME","source":{"bytes":"U0VDUkVULURPQw=="}}}]},
	    {"role":"assistant","content":[
	      {"toolUse":{"toolUseId":"t1","name":"lookup","input":{"q":"SECRET-TOOLINPUT","type":"LEAK1","x":{"type":"LEAK2"},"y":{"type":{"k":"LEAK5"}},"z":[{"type":["LEAK6"]}]}}},
	      {"reasoningContent":{"reasoningText":{"text":"SECRET-REASONING","signature":"SECRET-SIG"}}},
	      {"reasoningContent":{"redactedContent":"U0VDUkVULVJFREFDVEVE"}},
	      {"cachePoint":{"type":"default"}}]},
	    {"role":"user","content":[
	      {"toolResult":{"toolUseId":"t1","status":"success","content":[
	        {"text":"SECRET-TOOLRESULT"},
	        {"json":"{\"a\":\"SECRET-TOOLJSON\"}"},
	        {"image":{"format":"png","source":{"bytes":"U0VDUkVULVRSSU1H"}}},
	        {"document":{"format":"txt","name":"SECRET-TRDOC","source":{"bytes":"U0VDUkVULVRSRE9D"}}}]}}]}],
	  "toolConfig":{"toolChoice":{"tool":{"name":"lookup"}},"tools":[{"toolSpec":{"name":"lookup","description":"SECRET-TOOLDESC","inputSchema":{"json":{"type":"object","description":"SECRET-SCHEMA","properties":{"type":{"description":"LEAK4"}}}}}},{"cachePoint":{"type":"default"}}]},
	  "additionalModelRequestFields":{"note":"SECRET-ADDITIONAL","top_k":5,"type":"LEAK3"},
	  "inferenceConfig":{"maxTokens":10,"stopSequences":["STOP"]},
	  "guardrailConfig":{"guardrailIdentifier":"gr","guardrailVersion":"1"}
	}`
	spec := ConverseEndpointSpec{ModelID: "m"}
	_, req, _, _, err := spec.ParseBody([]byte(body), false)
	require.NoError(t, err)

	// A silently empty struct would make the redaction assertions vacuous.
	require.Len(t, req.System, 3)
	require.Len(t, req.Messages, 3)
	require.Equal(t, "SECRET-TOOLINPUT", req.Messages[1].Content[0].ToolUse.Input["q"])
	require.Equal(t, "SECRET-SIG", req.Messages[1].Content[1].ReasoningContent.ReasoningText.Signature)
	require.NotEmpty(t, req.Messages[1].Content[2].ReasoningContent.RedactedContent)
	require.Len(t, req.Messages[2].Content[0].ToolResult.Content, 4)
	require.Equal(t, "SECRET-GUARD", *req.System[1].GuardContent.Text.Text)
	require.Len(t, req.ToolConfig.Tools, 2)
	require.Equal(t, "SECRET-TOOLDESC", *req.ToolConfig.Tools[0].ToolSpec.Description)
	require.NotEmpty(t, req.Messages[0].Content[1].Image.Source.Bytes)
	before, err := json.Marshal(req)
	require.NoError(t, err)

	redacted, err := spec.RedactSensitiveInfoFromRequest(req)
	require.NoError(t, err)
	out, err := json.Marshal(redacted)
	require.NoError(t, err)
	require.NotContains(t, string(out), "SECRET")
	require.NotContains(t, string(out), "LEAK")
	require.NotContains(t, string(out), "U0VDUkVULUlNQUdF") // base64 of SECRET-IMAGE
	require.NotContains(t, string(out), "U0VDUkVULURPQw==") // base64 of SECRET-DOC
	require.NotContains(t, string(out), "U0VDUkVULVJFREFDVEVE")
	require.NotContains(t, string(out), "U0VDUkVULVRSSU1H")
	require.NotContains(t, string(out), "U0VDUkVULVRSRE9D")
	require.Contains(t, string(out), "REDACTED")
	require.Contains(t, string(out), `"role":"user"`)
	// Structure and configuration survive.
	require.Contains(t, string(out), `"name":"lookup"`)
	require.Contains(t, string(out), `"maxTokens":10`)
	require.NotContains(t, string(out), "STOP")
	require.Contains(t, string(out), `"stopSequences":["[REDACTED`)
	require.Contains(t, string(out), `"cachePoint":{"type":"default"}`)
	require.Equal(t, "m", redacted.ModelID)

	// Mutating the original must not reach the redacted copy.
	req.Messages[1].Content[0].ToolUse.Input["x"].(map[string]any)["type"] = "MUTATED"
	req.AdditionalModelRequestFields["type"] = "MUTATED"
	req.ToolConfig.Tools[0].ToolSpec.InputSchema.JSON.(map[string]any)["properties"].(map[string]any)["type"] = "MUTATED"
	mutated, err := json.Marshal(redacted)
	require.NoError(t, err)
	require.JSONEq(t, string(out), string(mutated))
	req.Messages[1].Content[0].ToolUse.Input["x"].(map[string]any)["type"] = "LEAK2"
	req.AdditionalModelRequestFields["type"] = "LEAK3"
	req.ToolConfig.Tools[0].ToolSpec.InputSchema.JSON.(map[string]any)["properties"].(map[string]any)["type"] = map[string]any{"description": "LEAK4"}

	require.Equal(t, "SECRET-TEXT", *req.Messages[0].Content[0].Text, "the original request must not be modified")
	after, err := json.Marshal(req)
	require.NoError(t, err)
	require.JSONEq(t, string(before), string(after))
}

func TestConverseEndpointSpec_Redact_Nil(t *testing.T) {
	redacted, err := ConverseEndpointSpec{}.RedactSensitiveInfoFromRequest(nil)
	require.NoError(t, err)
	require.Nil(t, redacted)
}

func TestConverseEndpointSpec_Redact_NilSafe(t *testing.T) {
	spec := ConverseEndpointSpec{}
	req := &awsbedrock.ConverseRequest{ConverseInput: awsbedrock.ConverseInput{
		System: []*awsbedrock.SystemContentBlock{nil, {Text: ptr.To("SECRET-SYS")}},
		Messages: []*awsbedrock.Message{nil, {Role: "user", Content: []*awsbedrock.ContentBlock{
			nil,
			{Text: ptr.To("SECRET-TEXT")},
			{ToolResult: &awsbedrock.ToolResultBlock{Content: []*awsbedrock.ToolResultContentBlock{nil, {Text: ptr.To("SECRET-TR")}}}},
		}}},
		ToolConfig: &awsbedrock.ToolConfiguration{Tools: []*awsbedrock.Tool{nil, {ToolSpec: &awsbedrock.ToolSpecification{Description: ptr.To("SECRET-DESC")}}}},
	}}
	redacted, err := spec.RedactSensitiveInfoFromRequest(req)
	require.NoError(t, err)
	require.Nil(t, redacted.System[0])
	require.Nil(t, redacted.Messages[0])
	require.Nil(t, redacted.Messages[1].Content[0])
	require.Nil(t, redacted.Messages[1].Content[2].ToolResult.Content[0])
	require.Nil(t, redacted.ToolConfig.Tools[0])
	out, err := json.Marshal(redacted)
	require.NoError(t, err)
	require.NotContains(t, string(out), "SECRET")
	require.Contains(t, string(out), "REDACTED")
	require.Equal(t, "user", redacted.Messages[1].Role)
	require.Nil(t, redacted.ToolConfig.Tools[1].ToolSpec.InputSchema)
}

func TestConverseEndpointSpec_ToolResultJSONObject(t *testing.T) {
	spec := ConverseEndpointSpec{ModelID: "m", Stream: true}
	body := []byte(`{"messages":[{"role":"user","content":[{"toolResult":{"toolUseId":"t1","content":[{"json":{"secret":"LEAK-ME"}}]}}]}]}`)
	model, req, stream, _, err := spec.ParseBody(body, false)
	require.NoError(t, err)
	require.Equal(t, "m", model)
	require.True(t, stream)
	require.Equal(t, "m", req.ModelID)
	require.Empty(t, req.Messages)

	var redacted *awsbedrock.ConverseRequest
	require.NotPanics(t, func() {
		redacted, err = spec.RedactSensitiveInfoFromRequest(req)
	})
	require.NoError(t, err)
	out, err := json.Marshal(redacted)
	require.NoError(t, err)
	require.NotContains(t, string(out), "LEAK-ME")
}
