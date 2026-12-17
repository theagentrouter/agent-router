// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// newVertexDecisionsTranslator runs RequestBody on reqBody and returns the translator
// with its request state, the translated body, and the headers.
func newVertexDecisionsTranslator(t *testing.T, modelNameOverride, reqBody string) (OpenAIDecisionsTranslator, []internalapi.Header, []byte) {
	t.Helper()
	var req openai.DecisionRequest
	require.NoError(t, json.Unmarshal([]byte(reqBody), &req))
	tr := NewDecisionsOpenAIToGCPVertexAITranslator(modelNameOverride)
	headers, body, err := tr.RequestBody([]byte(reqBody), &req, false)
	require.NoError(t, err)
	return tr, headers, body
}

func TestDecisionsOpenAIToGCPVertexAITranslator_RequestBody(t *testing.T) {
	tests := []struct {
		name              string
		modelNameOverride string
		reqBody           string
		expBody           string
	}{
		{
			name:    "string input and every question type",
			reqBody: `{"model":"gemini-decision-2","input":"Order 8821: left earcup cuts out.","safety_identifier":"user-1","questions":[{"type":"predicate","name":"defect","instructions":"Is this a hardware defect?"},{"type":"choice","name":"queue","instructions":"Pick a queue.","choices":[{"value":"billing","description":"Charges"},{"value":"replacement"}]},{"type":"score","name":"churn","instructions":"Rate churn risk.","levels":[{"label":"low","description":"No frustration"},{"label":"high"}]}]}`,
			expBody: `{"model":"gemini-decision-2","input":"Order 8821: left earcup cuts out.","questions":{
				"defect":{"type":"noul","instructions":"Is this a hardware defect?"},
				"queue":{"type":"choice","instructions":"Pick a queue.","criteria":{"billing":"Charges","replacement":"replacement"}},
				"churn":{"type":"score","instructions":"Rate churn risk.","criteria":["low: No frustration","high"]}}}`,
		},
		{
			name:              "model override",
			modelNameOverride: "gemini-decision-2",
			reqBody:           `{"model":"decider","input":"hi","questions":[{"type":"predicate","name":"q","instructions":"yes?"}]}`,
			expBody:           `{"model":"gemini-decision-2","input":"hi","questions":{"q":{"type":"noul","instructions":"yes?"}}}`,
		},
		{
			name:    "boolean choice values and unnamed questions get unique keys",
			reqBody: `{"model":"m","input":"confirm","questions":[{"type":"choice","instructions":"answer it","choices":[{"value":true},{"value":false,"description":"No"}]},{"type":"predicate","name":"question_1","instructions":"named"},{"type":"predicate","instructions":"unnamed"}]}`,
			expBody: `{"model":"m","input":"confirm","questions":{
				"question_0":{"type":"choice","instructions":"answer it","criteria":{"true":"true","false":"No"}},
				"question_1":{"type":"noul","instructions":"named"},
				"question_2":{"type":"noul","instructions":"unnamed"}}}`,
		},
		{
			name:    "unnamed question key collides with a later name",
			reqBody: `{"model":"m","input":"x","questions":[{"type":"predicate","instructions":"a"},{"type":"predicate","name":"question_0","instructions":"b"}]}`,
			expBody: `{"model":"m","input":"x","questions":{"question_0_":{"type":"noul","instructions":"a"},"question_0":{"type":"noul","instructions":"b"}}}`,
		},
		{
			name:    "user messages with text, json, and images",
			reqBody: `{"model":"m","input":[{"role":"user","content":"Claim note."},{"type":"message","role":"user","content":[{"type":"input_text","text":"Photo:"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_image","image_url":"https://example.com/a/photo.webp?sig=1","detail":"high"},{"type":"input_image","image_url":"https://example.com/photo"},{"type":"input_json","data":{"order":{"charges":[49,49]}}}]}],"questions":[{"type":"predicate","name":"damage","instructions":[{"type":"input_text","text":"Visible damage?"},{"type":"input_text","text":"Ignore glare."}]}]}`,
			expBody: `{"model":"m","input":[
				{"type":"text","text":"Claim note."},
				{"type":"text","text":"Photo:"},
				{"type":"image","data":"AAAA","mime_type":"image/png"},
				{"type":"image","uri":"https://example.com/a/photo.webp?sig=1","mime_type":"image/webp","resolution":"high"},
				{"type":"image","uri":"https://example.com/photo","mime_type":"image/jpeg"},
				{"type":"text","text":"{\"order\":{\"charges\":[49,49]}}"}],
				"questions":{"damage":{"type":"noul","instructions":[{"type":"text","text":"Visible damage?"},{"type":"text","text":"Ignore glare."}]}}}`,
		},
		{
			name:    "image detail levels",
			reqBody: `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"low"},{"type":"input_image","image_url":"data:image/png;base64,BBBB","detail":"auto"},{"type":"input_image","image_url":"data:image/png;base64,CCCC","detail":"original"}]}],"questions":[{"type":"predicate","name":"q","instructions":"x"}]}`,
			expBody: `{"model":"m","input":[
				{"type":"image","data":"AAAA","mime_type":"image/png","resolution":"low"},
				{"type":"image","data":"BBBB","mime_type":"image/png"},
				{"type":"image","data":"CCCC","mime_type":"image/png","resolution":"ultra_high"}],
				"questions":{"q":{"type":"noul","instructions":"x"}}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, headers, body := newVertexDecisionsTranslator(t, tc.modelNameOverride, tc.reqBody)
			require.JSONEq(t, tc.expBody, string(body))
			require.Equal(t, []internalapi.Header{
				{pathHeaderName, "decisions"},
				{contentLengthHeaderName, strconv.Itoa(len(body))},
			}, headers)
		})
	}
}

func TestDecisionsOpenAIToGCPVertexAITranslator_RequestBody_Errors(t *testing.T) {
	tests := []struct {
		name    string
		reqBody string
		expErr  string
	}{
		{
			name:    "assistant message",
			reqBody: `{"model":"m","input":[{"role":"assistant","content":"hi"}],"questions":[{"type":"predicate","name":"q","instructions":"x"}]}`,
			expErr:  `input[0]: GCP Vertex AI Decisions accepts only user messages, got type "" role "assistant"`,
		},
		{
			name:    "developer message",
			reqBody: `{"model":"m","input":[{"role":"developer","content":"rules"}],"questions":[{"type":"predicate","name":"q","instructions":"x"}]}`,
			expErr:  `role "developer"`,
		},
		{
			name:    "function call output",
			reqBody: `{"model":"m","input":[{"type":"function_call_output","call_id":"c","output":"x"}],"questions":[{"type":"predicate","name":"q","instructions":"x"}]}`,
			expErr:  `got type "function_call_output"`,
		},
		{
			name:    "image in question instructions",
			reqBody: `{"model":"m","input":"x","questions":[{"type":"predicate","name":"q","instructions":[{"type":"input_image","image_url":"https://example.com/ref.jpg"}]}]}`,
			expErr:  `question "q" instructions: invalid request body: content part type "input_image" is not supported here`,
		},
		{
			name:    "image data URL without base64",
			reqBody: `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png,AAAA"}]}],"questions":[{"type":"predicate","name":"q","instructions":"x"}]}`,
			expErr:  "image data URL must be data:<mime type>;base64,<data>",
		},
		{
			name:    "unknown image detail",
			reqBody: `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"medium"}]}],"questions":[{"type":"predicate","name":"q","instructions":"x"}]}`,
			expErr:  `unsupported image detail "medium" (supported: low, high, auto, original)`,
		},
		{
			name:    "unknown question type",
			reqBody: `{"model":"m","input":"x","questions":[{"type":"ranking","name":"q","instructions":"x"}]}`,
			expErr:  `question "q" has unsupported type "ranking"`,
		},
		{
			name:    "duplicate question names",
			reqBody: `{"model":"m","input":"x","questions":[{"type":"predicate","name":"q","instructions":"x"},{"type":"predicate","name":"q","instructions":"y"}]}`,
			expErr:  `duplicate question name "q"`,
		},
		{
			name:    "string and boolean choice values map to the same option ID",
			reqBody: `{"model":"m","input":"x","questions":[{"type":"choice","name":"q","instructions":"x","choices":[{"value":true},{"value":"true"}]}]}`,
			expErr:  `question "q": duplicate choice value "true"`,
		},
		{
			name:    "numeric choice value",
			reqBody: `{"model":"m","input":"x","questions":[{"type":"choice","name":"q","instructions":"x","choices":[{"value":1}]}]}`,
			expErr:  "choice value must be a string or a boolean",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var req openai.DecisionRequest
			require.NoError(t, json.Unmarshal([]byte(tc.reqBody), &req))
			_, _, err := NewDecisionsOpenAIToGCPVertexAITranslator("").RequestBody([]byte(tc.reqBody), &req, false)
			require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
			require.ErrorContains(t, err, tc.expErr)
		})
	}
}

func TestDecisionsOpenAIToGCPVertexAITranslator_ResponseBody(t *testing.T) {
	const reqBody = `{"model":"gemini-decision-2","input":"x","questions":[
		{"type":"score","name":"churn","instructions":"r","levels":[{"label":"none"},{"label":"mild"},{"label":"cancel"}]},
		{"type":"predicate","name":"defect","instructions":"d"},
		{"type":"choice","instructions":"c","choices":[{"value":true},{"value":false}]},
		{"type":"choice","name":"queue","instructions":"q","choices":[{"value":"replacement"},{"value":"billing"}]}]}`
	tr, _, _ := newVertexDecisionsTranslator(t, "", reqBody)

	// Vertex AI orders answers by key; probabilities such as 0.1 and 0.7 have no exact binary form.
	const vertexResp = `{
		"answers": {
			"queue": {"type":"choice","choice":"replacement","probabilities":{"billing":0.1,"replacement":0.9},"confidence":0.9},
			"question_2": {"type":"choice","choice":"false","probabilities":{"true":0.3,"false":0.7},"confidence":0.7},
			"defect": {"type":"noul","noul":0,"confidence":1},
			"churn": {"type":"score","score":1.1,"probabilities":{"0":0.1,"1":0.7,"2":0.2},"legend":{"0":"none","1":"mild","2":"cancel"},"confidence":0.55}
		},
		"usage": {"input_tokens_by_modality":[{"modality":"text","tokens":98}],"total_input_tokens":98,"total_cached_tokens":7,"total_output_tokens":0,"total_tokens":98}
	}`
	headers, body, usage, responseModel, err := tr.ResponseBody(nil, strings.NewReader(vertexResp), true, nil)
	require.NoError(t, err)
	require.Equal(t, "gemini-decision-2", responseModel)
	require.Equal(t, []internalapi.Header{{contentLengthHeaderName, strconv.Itoa(len(body))}}, headers)
	require.JSONEq(t, `{
		"answers": [
			{"type":"score","name":"churn","score":1.1,"probabilities":[{"value":0,"label":"none","probability":0.1},{"value":1,"label":"mild","probability":0.7},{"value":2,"label":"cancel","probability":0.2}],"confidence":0.55},
			{"type":"predicate","name":"defect","probability":0},
			{"type":"choice","choice":false,"probabilities":[{"value":true,"probability":0.3},{"value":false,"probability":0.7}],"confidence":0.7},
			{"type":"choice","name":"queue","choice":"replacement","probabilities":[{"value":"replacement","probability":0.9},{"value":"billing","probability":0.1}],"confidence":0.9}
		],
		"model": "gemini-decision-2",
		"usage": {"input_tokens":98,"input_tokens_details":{"cached_tokens":7,"cache_write_tokens":0,"cache_creation_input_tokens":0},"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":98}
	}`, string(body))

	inputTokens, ok := usage.InputTokens()
	require.True(t, ok)
	require.Equal(t, uint32(98), inputTokens)
	cachedTokens, ok := usage.CachedInputTokens()
	require.True(t, ok)
	require.Equal(t, uint32(7), cachedTokens)
	outputTokens, ok := usage.OutputTokens()
	require.True(t, ok)
	require.Zero(t, outputTokens)
	totalTokens, ok := usage.TotalTokens()
	require.True(t, ok)
	require.Equal(t, uint32(98), totalTokens)
}

func TestDecisionsOpenAIToGCPVertexAITranslator_ResponseBody_Refusals(t *testing.T) {
	const reqBody = `{"model":"m","input":"x","questions":[{"type":"predicate","name":"a","instructions":"a"},{"type":"predicate","name":"b","instructions":"b"}]}`

	t.Run("blocked input refuses every question", func(t *testing.T) {
		tr, _, _ := newVertexDecisionsTranslator(t, "", reqBody)
		_, body, usage, _, err := tr.ResponseBody(nil, strings.NewReader(`{"prompt_feedback":{"block_reason":"safety"}}`), true, nil)
		require.NoError(t, err)
		require.JSONEq(t, `{"answers":[{"type":"refusal","name":"a"},{"type":"refusal","name":"b"}],"model":"m"}`, string(body))
		_, ok := usage.InputTokens()
		require.False(t, ok)
	})

	t.Run("missing answer is a refusal", func(t *testing.T) {
		tr, _, _ := newVertexDecisionsTranslator(t, "", reqBody)
		_, body, _, _, err := tr.ResponseBody(nil, strings.NewReader(`{"answers":{"b":{"type":"noul","noul":0.98,"confidence":0.98}}}`), true, nil)
		require.NoError(t, err)
		require.JSONEq(t, `{"answers":[{"type":"refusal","name":"a"},{"type":"predicate","name":"b","probability":0.98}],"model":"m"}`, string(body))
	})
}

func TestDecisionsOpenAIToGCPVertexAITranslator_ResponseBody_Errors(t *testing.T) {
	const reqBody = `{"model":"m","input":"x","questions":[{"type":"choice","name":"q","instructions":"q","choices":[{"value":"a"},{"value":"b"}]}]}`
	tests := []struct {
		name   string
		resp   string
		expErr string
	}{
		{name: "invalid json", resp: `{`, expErr: "failed to unmarshal Vertex AI decision response"},
		{name: "unknown option", resp: `{"answers":{"q":{"type":"choice","choice":"c","probabilities":{"c":1}}}}`, expErr: `vertex AI answer "q" chose unknown option "c"`},
		{name: "answer type differs", resp: `{"answers":{"q":{"type":"noul","noul":0.5}}}`, expErr: `vertex AI answer "q" has type "noul", want the answer to a choice question`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr, _, _ := newVertexDecisionsTranslator(t, "", reqBody)
			_, _, _, _, err := tr.ResponseBody(nil, strings.NewReader(tc.resp), true, nil)
			require.ErrorContains(t, err, tc.expErr)
		})
	}
}

func TestDecisionsOpenAIToGCPVertexAITranslator_ResponseError(t *testing.T) {
	tr := NewDecisionsOpenAIToGCPVertexAITranslator("")
	body := `{"error":{"code":404,"message":"Location us-central1 is not supported.","status":"NOT_FOUND"}}`
	headers, newBody, err := tr.ResponseError(map[string]string{statusHeaderName: "404"}, strings.NewReader(body))
	require.NoError(t, err)
	require.Len(t, headers, 2)
	require.JSONEq(t, `{"type":"error","error":{"type":"NOT_FOUND","message":"Location us-central1 is not supported.","code":"404"}}`, string(newBody))
}
