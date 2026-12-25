// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

type mockInvokeModelSpan struct {
	responses []*awsbedrock.InvokeModelResponse
	chunks    []awsbedrock.InvokeModelStreamChunk
}

func (m *mockInvokeModelSpan) RecordResponse(r *awsbedrock.InvokeModelResponse) {
	m.responses = append(m.responses, r)
}

func (m *mockInvokeModelSpan) RecordResponseChunk(c *awsbedrock.InvokeModelStreamChunk) {
	m.chunks = append(m.chunks, *c)
}
func (m *mockInvokeModelSpan) EndSpanOnError(int, []byte) {}
func (m *mockInvokeModelSpan) EndSpan()                   {}

// invokeChunkFrame wraps a model chunk the way Bedrock does: base64 in a {"bytes":...} payload.
func invokeChunkFrame(t *testing.T, modelChunk string) []byte {
	t.Helper()
	payload := `{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(modelChunk)) + `"}`
	return converseFrame(t, "event", "chunk", payload)
}

func usageValues(u *metrics.TokenUsage) [5]uint32 {
	in, _ := u.InputTokens()
	out, _ := u.OutputTokens()
	total, _ := u.TotalTokens()
	cached, _ := u.CachedInputTokens()
	creation, _ := u.CacheCreationInputTokens()
	return [5]uint32{in, out, total, cached, creation}
}

func TestInvokeModelToAWSBedrock_RequestBody(t *testing.T) {
	raw := []byte(`{"anthropic_version":"bedrock-2023-05-31","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	tests := []struct {
		name, override, wantPath string
		req                      awsbedrock.InvokeModelRequest
	}{
		{"invoke", "", "/model/m/invoke", awsbedrock.InvokeModelRequest{ModelID: "m"}},
		{"stream", "", "/model/m/invoke-with-response-stream", awsbedrock.InvokeModelRequest{ModelID: "m", Stream: true}},
		{"override wins", "other", "/model/other/invoke", awsbedrock.InvokeModelRequest{ModelID: "m"}},
		{
			"arn slash is escaped", "", "/model/arn:aws:bedrock:r:1:inference-profile%2Fp/invoke",
			awsbedrock.InvokeModelRequest{ModelID: "arn:aws:bedrock:r:1:inference-profile/p"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewInvokeModelToAWSBedrockTranslator(tc.override)
			// Called twice: a retry must return the same untouched body.
			for range 2 {
				headers, body, err := tr.RequestBody(raw, &tc.req, false)
				require.NoError(t, err)
				require.Equal(t, raw, body)
				require.Contains(t, headers, internalapi.Header{pathHeaderName, tc.wantPath})
				require.Contains(t, headers, internalapi.Header{contentLengthHeaderName, strconv.Itoa(len(raw))})
			}
		})
	}
}

func TestInvokeModelToAWSBedrock_RemovedRequestHeaders(t *testing.T) {
	tr := NewInvokeModelToAWSBedrockTranslator("").(RequestHeadersRemover)
	require.ElementsMatch(t, []string{"x-amz-security-token", "x-amz-content-sha256"}, tr.RemovedRequestHeaders())
}

func TestInvokeModelToAWSBedrock_ResponseHeaders(t *testing.T) {
	headers, err := NewInvokeModelToAWSBedrockTranslator("").ResponseHeaders(map[string]string{"content-type": "application/vnd.amazon.eventstream"})
	require.NoError(t, err)
	require.Nil(t, headers)
}

func TestInvokeModelToAWSBedrock_ResponseBody_NonStreaming(t *testing.T) {
	newTr := func(t *testing.T) InvokeModelTranslator {
		tr := NewInvokeModelToAWSBedrockTranslator("")
		_, _, err := tr.RequestBody(nil, &awsbedrock.InvokeModelRequest{ModelID: "my-model"}, false)
		require.NoError(t, err)
		return tr
	}
	body := `{"embedding":[0.1,0.2],"inputTextTokenCount":3}`

	tests := []struct {
		name      string
		headers   map[string]string
		want      [5]uint32
		wantUsage bool
	}{
		{
			name:      "token counts",
			headers:   map[string]string{":status": "200", "x-amzn-bedrock-input-token-count": "10", "x-amzn-bedrock-output-token-count": "20"},
			want:      [5]uint32{10, 20, 30, 0, 0},
			wantUsage: true,
		},
		{
			name: "cache token counts",
			headers: map[string]string{
				"x-amzn-bedrock-input-token-count": "10", "x-amzn-bedrock-output-token-count": "20",
				"x-amzn-bedrock-cache-read-input-token-count": "5", "x-amzn-bedrock-cache-write-input-token-count": "2",
			},
			want:      [5]uint32{17, 20, 37, 5, 2},
			wantUsage: true,
		},
		{
			name:      "embeddings have no output tokens",
			headers:   map[string]string{"x-amzn-bedrock-input-token-count": "3"},
			want:      [5]uint32{3, 0, 3, 0, 0},
			wantUsage: true,
		},
		{name: "no headers", headers: map[string]string{":status": "200"}},
		{name: "invalid header", headers: map[string]string{"x-amzn-bedrock-input-token-count": "x", "x-amzn-bedrock-output-token-count": "-1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			span := &mockInvokeModelSpan{}
			headers, newBody, usage, model, err := newTr(t).ResponseBody(tc.headers, strings.NewReader(body), true, span)
			require.NoError(t, err)
			require.Nil(t, headers)
			require.Nil(t, newBody)
			require.Equal(t, "my-model", model)
			require.Len(t, span.responses, 1)
			if !tc.wantUsage {
				require.True(t, usage.IsZero())
				require.Nil(t, span.responses[0].Usage)
				return
			}
			require.Equal(t, tc.want, usageValues(&usage))
			require.NotNil(t, span.responses[0].Usage)
		})
	}

	t.Run("read error", func(t *testing.T) {
		_, _, _, _, err := newTr(t).ResponseBody(nil, errReader{}, true, nil)
		require.Error(t, err)
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestInvokeModelToAWSBedrock_ResponseBody_Streaming(t *testing.T) {
	newTr := func(t *testing.T) InvokeModelTranslator {
		tr := NewInvokeModelToAWSBedrockTranslator("")
		_, _, err := tr.RequestBody(nil, &awsbedrock.InvokeModelRequest{ModelID: "m", Stream: true}, false)
		require.NoError(t, err)
		return tr
	}
	start := invokeChunkFrame(t, `{"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1}}}`)
	delta := invokeChunkFrame(t, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`)
	stop := invokeChunkFrame(t, `{"type":"message_stop","amazon-bedrock-invocationMetrics":`+
		`{"inputTokenCount":10,"outputTokenCount":20,"invocationLatency":1798,"firstByteLatency":1507,"cacheReadInputTokenCount":5,"cacheWriteInputTokenCount":2}}`)
	want := [5]uint32{17, 20, 37, 5, 2}

	t.Run("single chunk", func(t *testing.T) {
		span := &mockInvokeModelSpan{}
		all := bytes.Join([][]byte{start, delta, stop}, nil)
		_, newBody, usage, model, err := newTr(t).ResponseBody(nil, bytes.NewReader(all), true, span)
		require.NoError(t, err)
		require.Nil(t, newBody)
		require.Equal(t, "m", model)
		require.Equal(t, want, usageValues(&usage))
		require.Len(t, span.chunks, 1)
		require.NotNil(t, span.chunks[0].Usage)
	})

	t.Run("other model families", func(t *testing.T) {
		for _, last := range []string{
			`{"outputText":"hi","index":0,"completionReason":"FINISH","amazon-bedrock-invocationMetrics":{"inputTokenCount":10,"outputTokenCount":20}}`,
			`{"generation":"hi","stop_reason":"stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":10,"outputTokenCount":20}}`,
		} {
			_, _, usage, _, err := newTr(t).ResponseBody(nil, bytes.NewReader(invokeChunkFrame(t, last)), true, nil)
			require.NoError(t, err)
			require.Equal(t, [5]uint32{10, 20, 30, 0, 0}, usageValues(&usage))
		}
	})

	t.Run("split mid-frame", func(t *testing.T) {
		tr := newTr(t)
		span := &mockInvokeModelSpan{}
		all := bytes.Join([][]byte{start, delta, stop}, nil)
		cut1 := len(start) + len(delta) + len(stop)/2
		cut2 := len(all) - 1
		for i, part := range [][]byte{all[:cut1], all[cut1:cut2], all[cut2:], nil} {
			_, newBody, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(part), i == 3, span)
			require.NoError(t, err)
			require.Nil(t, newBody)
			if i == 2 {
				require.Equal(t, want, usageValues(&usage))
			} else {
				require.True(t, usage.IsZero(), "call %d", i)
			}
		}
		require.Len(t, span.chunks, 1)
	})

	t.Run("exception and malformed frames ignored", func(t *testing.T) {
		span := &mockInvokeModelSpan{}
		exc := converseFrame(t, "exception", "throttlingException", `{"message":"slow down"}`)
		notJSON := converseFrame(t, "event", "chunk", `not json`)
		badInner := converseFrame(t, "event", "chunk", `{"bytes":"`+base64.StdEncoding.EncodeToString([]byte("not json"))+`"}`)
		all := bytes.Join([][]byte{exc, notJSON, badInner}, nil)
		_, newBody, usage, _, err := newTr(t).ResponseBody(nil, bytes.NewReader(all), true, span)
		require.NoError(t, err)
		require.Nil(t, newBody)
		require.True(t, usage.IsZero())
		require.Equal(t, []awsbedrock.InvokeModelStreamChunk{{}}, span.chunks, "only the end-of-stream chunk")
	})
}

func TestInvokeModelToAWSBedrock_ResponseBody_StreamWithoutMetrics(t *testing.T) {
	tr := NewInvokeModelToAWSBedrockTranslator("")
	_, _, err := tr.RequestBody(nil, &awsbedrock.InvokeModelRequest{ModelID: "m", Stream: true}, false)
	require.NoError(t, err)
	span := &mockInvokeModelSpan{}
	delta := invokeChunkFrame(t, `{"type":"content_block_delta"}`)
	for i, part := range [][]byte{delta, delta, nil} {
		_, _, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(part), i == 2, span)
		require.NoError(t, err)
		require.True(t, usage.IsZero())
	}
	require.Equal(t, []awsbedrock.InvokeModelStreamChunk{{}}, span.chunks)
}

func TestInvokeModelToAWSBedrock_ResponseBody_CorruptStream(t *testing.T) {
	tr := NewInvokeModelToAWSBedrockTranslator("")
	_, _, err := tr.RequestBody(nil, &awsbedrock.InvokeModelRequest{ModelID: "m", Stream: true}, false)
	require.NoError(t, err)
	bad := invokeChunkFrame(t, `{"type":"content_block_delta"}`)
	bad[len(bad)-1] ^= 0xff
	stop := invokeChunkFrame(t, `{"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":1,"outputTokenCount":2}}`)

	for _, part := range [][]byte{bad, stop} {
		_, newBody, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(part), false, nil)
		require.NoError(t, err)
		require.Nil(t, newBody)
		require.True(t, usage.IsZero())
	}
	require.Empty(t, tr.(*invokeModelToAWSBedrockTranslator).events.buf)
}

func TestInvokeModelToAWSBedrock_ResponseError_IsPassthrough(t *testing.T) {
	tr := NewInvokeModelToAWSBedrockTranslator("")
	headers, body, err := tr.ResponseError(map[string]string{":status": "429"}, strings.NewReader(`{"message":"x"}`))
	require.NoError(t, err)
	require.Nil(t, headers)
	require.Nil(t, body)
}

func TestInvokeModelToAWSBedrock_RequestBody_RejectsDotSegmentModel(t *testing.T) {
	for _, override := range []string{".", ".."} {
		t.Run(override, func(t *testing.T) {
			tr := NewInvokeModelToAWSBedrockTranslator(override)
			_, _, err := tr.RequestBody([]byte(`{}`), &awsbedrock.InvokeModelRequest{ModelID: "m"}, false)
			require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		})
	}
}
