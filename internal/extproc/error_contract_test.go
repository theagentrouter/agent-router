// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"bytes"
	"compress/gzip"
	"errors"
	"strconv"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

type errorContractClassifierFunc func(int, []byte) translator.ErrorContract

func (f errorContractClassifierFunc) ClassifyError(status int, body []byte) translator.ErrorContract {
	return f(status, body)
}

func TestCanonicalizeErrorResponse(t *testing.T) {
	t.Run("status default and plain text message", func(t *testing.T) {
		headers, body, err := canonicalizeErrorResponse(502, []byte("upstream unavailable"), nil, nil, nil)
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"error","error":{"type":"BadGateway","code":"502","message":"upstream unavailable"}}`, string(body))
		require.Equal(t, map[string]string{
			":status":        "502",
			"content-type":   "application/json",
			"content-length": strconv.Itoa(len(body)),
		}, canonicalHeaderValues(headers))
	})

	t.Run("classifier overrides status type and message", func(t *testing.T) {
		classifier := errorContractClassifierFunc(func(status int, body []byte) translator.ErrorContract {
			require.Equal(t, 500, status)
			require.JSONEq(t, `{"error":{"message":"provider message"}}`, string(body))
			return translator.ErrorContract{Status: 429, Type: "RateLimited", Message: "slow down"}
		})
		headers, body, err := canonicalizeErrorResponse(
			500,
			[]byte(`{"error":{"message":"provider message"}}`),
			[]byte(`{"error":{"message":"translated message"}}`),
			[]internalapi.Header{{":status", "500"}, {"Content-Type", "text/plain"}, {"content-length", "999"}, {"x-keep", "yes"}},
			classifier,
		)
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"error","error":{"type":"RateLimited","code":"429","message":"slow down"}}`, string(body))
		values := canonicalHeaderValues(headers)
		require.Equal(t, "429", values[":status"])
		require.Equal(t, "application/json", values["content-type"])
		require.Equal(t, "yes", values["x-keep"])
		require.Len(t, headers, 4)
	})

	t.Run("translated envelope supplies fallback message", func(t *testing.T) {
		_, body, err := canonicalizeErrorResponse(400, nil, []byte(`{"error":{"message":"bad request"}}`), nil, nil)
		require.NoError(t, err)
		var payload openai.Error
		require.NoError(t, json.Unmarshal(body, &payload))
		require.Equal(t, "bad request", payload.Error.Message)
		require.Equal(t, "BadRequest", payload.Error.Type)
	})

	t.Run("generic message field supplies message", func(t *testing.T) {
		_, body, err := canonicalizeErrorResponse(500, []byte(`{"message":"quota exhausted"}`), nil, nil, nil)
		require.NoError(t, err)
		var payload openai.Error
		require.NoError(t, json.Unmarshal(body, &payload))
		require.Equal(t, "quota exhausted", payload.Error.Message)
		require.Equal(t, "InternalError", payload.Error.Type)
	})

	t.Run("message-less JSON uses status fallback message", func(t *testing.T) {
		_, body, err := canonicalizeErrorResponse(502, []byte(`{"error":{"code":"upstream_code"}}`), nil, nil, nil)
		require.NoError(t, err)
		var payload openai.Error
		require.NoError(t, json.Unmarshal(body, &payload))
		require.Equal(t, "upstream request failed with status 502", payload.Error.Message)
	})

	t.Run("message-less translated JSON falls through to plain raw text", func(t *testing.T) {
		_, body, err := canonicalizeErrorResponse(502, []byte("plain upstream failure"), []byte(`{"error":{"code":"upstream_code"}}`), nil, nil)
		require.NoError(t, err)
		var payload openai.Error
		require.NoError(t, json.Unmarshal(body, &payload))
		require.Equal(t, "plain upstream failure", payload.Error.Message)
	})

	t.Run("empty bodies use status fallback message", func(t *testing.T) {
		_, body, err := canonicalizeErrorResponse(502, nil, nil, nil, nil)
		require.NoError(t, err)
		var payload openai.Error
		require.NoError(t, json.Unmarshal(body, &payload))
		require.Equal(t, "upstream request failed with status 502", payload.Error.Message)
		require.Equal(t, "BadGateway", payload.Error.Type)
	})
}

func TestMarshalCanonicalErrorEscapesMessage(t *testing.T) {
	body, err := marshalCanonicalError("BadRequest", 400, "quote \" and newline\nstay valid")
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"error","error":{"type":"BadRequest","code":"400","message":"quote \" and newline\nstay valid"}}`, string(body))
}

func TestProcessResponseBodyErrorContract(t *testing.T) {
	raw := []byte(`{"error":{"type":"rate_limit_error","message":"slow down","code":"rate_limit_exceeded"}}`)

	t.Run("disabled preserves translator result", func(t *testing.T) {
		mt := &classifyingMockTranslator{
			mockTranslator: &mockTranslator{
				t:                 t,
				expResponseBody:   &extprocv3.HttpBody{Body: raw},
				retHeaderMutation: []internalapi.Header{{"foo", "bar"}},
				retBodyMutation:   []byte("provider-error"),
			},
			contract: translator.ErrorContract{Status: 429, Type: "RateLimited", Message: "slow down"},
		}
		span := &mockChatCompletionSpan{}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:      mt,
			metrics:         &mockMetrics{},
			responseHeaders: map[string]string{":status": "500"},
			parent:          &chatCompletionProcessorRouterFilter{span: span},
		}
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: raw, EndOfStream: true})
		require.NoError(t, err)
		common := res.GetResponseBody().GetResponse()
		require.Equal(t, "provider-error", string(common.GetBodyMutation().GetBody()))
		require.Len(t, common.GetHeaderMutation().GetSetHeaders(), 1)
		require.Equal(t, "foo", common.GetHeaderMutation().GetSetHeaders()[0].GetHeader().GetKey())
		require.Nil(t, mt.received)
		require.Equal(t, 500, span.errorStatusCode)
	})

	t.Run("enabled falls back when error translation fails", func(t *testing.T) {
		mt := &mockTranslator{
			t:               t,
			expResponseBody: &extprocv3.HttpBody{Body: []byte{}},
			retErr:          errors.New("EOF"),
		}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:      mt,
			metrics:         &mockMetrics{},
			responseHeaders: map[string]string{":status": "503", "content-type": "application/json"},
			parent:          &chatCompletionProcessorRouterFilter{normalizeErrorContract: true},
		}
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte{}, EndOfStream: true})
		require.NoError(t, err)
		common := res.GetResponseBody().GetResponse()
		headers := canonicalMutationHeaders(common.GetHeaderMutation().GetSetHeaders())
		require.Equal(t, "503", headers[":status"])
		require.JSONEq(t, `{"type":"error","error":{"type":"ServiceUnavailable","code":"503","message":"upstream request failed with status 503"}}`, string(common.GetBodyMutation().GetBody()))
	})

	t.Run("enabled canonicalizes plain error", func(t *testing.T) {
		mt := &classifyingMockTranslator{
			mockTranslator: &mockTranslator{t: t, expResponseBody: &extprocv3.HttpBody{Body: raw}},
			contract:       translator.ErrorContract{Status: 429, Type: "RateLimited", Message: "slow down"},
		}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:      mt,
			metrics:         &mockMetrics{},
			responseHeaders: map[string]string{":status": "500"},
			parent:          &chatCompletionProcessorRouterFilter{normalizeErrorContract: true},
		}
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: raw, EndOfStream: true})
		require.NoError(t, err)
		common := res.GetResponseBody().GetResponse()
		require.JSONEq(t, `{"type":"error","error":{"type":"RateLimited","code":"429","message":"slow down"}}`, string(common.GetBodyMutation().GetBody()))
		require.Equal(t, raw, mt.received)
		headers := canonicalMutationHeaders(common.GetHeaderMutation().GetSetHeaders())
		require.Equal(t, "429", headers[":status"])
		require.Equal(t, "application/json", headers["content-type"])
	})

	t.Run("enabled records normalized status on span", func(t *testing.T) {
		mt := &classifyingMockTranslator{
			mockTranslator: &mockTranslator{t: t, expResponseBody: &extprocv3.HttpBody{Body: raw}},
			contract:       translator.ErrorContract{Status: 503, Type: "Overloaded", Message: "slow down"},
		}
		span := &mockChatCompletionSpan{}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:      mt,
			metrics:         &mockMetrics{},
			responseHeaders: map[string]string{":status": "500"},
			parent:          &chatCompletionProcessorRouterFilter{normalizeErrorContract: true, span: span},
		}
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: raw, EndOfStream: true})
		require.NoError(t, err)
		common := res.GetResponseBody().GetResponse()
		headers := canonicalMutationHeaders(common.GetHeaderMutation().GetSetHeaders())
		require.Equal(t, "503", headers[":status"])
		require.Equal(t, 1, span.endedOnErrorCount)
		require.Equal(t, 503, span.errorStatusCode)
		require.Equal(t, common.GetBodyMutation().GetBody(), span.errorBody)
	})

	t.Run("enabled classifies GCP Anthropic overload", func(t *testing.T) {
		gcpRaw := []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
		p := &chatCompletionProcessorUpstreamFilter{
			translator:      translator.NewChatCompletionOpenAIToGCPAnthropicTranslator("", ""),
			metrics:         &mockMetrics{},
			responseHeaders: map[string]string{":status": "529", "content-type": "application/json"},
			parent:          &chatCompletionProcessorRouterFilter{normalizeErrorContract: true},
		}
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: gcpRaw, EndOfStream: true})
		require.NoError(t, err)
		common := res.GetResponseBody().GetResponse()
		headers := canonicalMutationHeaders(common.GetHeaderMutation().GetSetHeaders())
		require.Equal(t, "503", headers[":status"])
		require.JSONEq(t, `{"type":"error","error":{"type":"ServiceUnavailable","code":"503","message":"Overloaded"}}`, string(common.GetBodyMutation().GetBody()))
	})

	t.Run("enabled classifies decompressed gzip error", func(t *testing.T) {
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		_, err := writer.Write(raw)
		require.NoError(t, err)
		require.NoError(t, writer.Close())

		mt := &classifyingMockTranslator{
			mockTranslator: &mockTranslator{t: t, expResponseBody: &extprocv3.HttpBody{Body: raw}},
			contract:       translator.ErrorContract{Status: 429, Type: "RateLimited", Message: "slow down"},
		}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:       mt,
			metrics:          &mockMetrics{},
			responseHeaders:  map[string]string{":status": "500", "content-encoding": "gzip"},
			responseEncoding: "gzip",
			parent:           &chatCompletionProcessorRouterFilter{normalizeErrorContract: true},
		}
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: compressed.Bytes(), EndOfStream: true})
		require.NoError(t, err)
		common := res.GetResponseBody().GetResponse()
		require.Equal(t, raw, mt.received)
		require.Contains(t, common.GetHeaderMutation().GetRemoveHeaders(), "content-encoding")
		require.JSONEq(t, `{"type":"error","error":{"type":"RateLimited","code":"429","message":"slow down"}}`, string(common.GetBodyMutation().GetBody()))
	})

	t.Run("enabled removes content-encoding for empty gzip error", func(t *testing.T) {
		mt := &classifyingMockTranslator{
			mockTranslator: &mockTranslator{t: t, expResponseBody: &extprocv3.HttpBody{Body: []byte{}}},
			contract:       translator.ErrorContract{Status: 502, Type: "BadGateway"},
		}
		p := &chatCompletionProcessorUpstreamFilter{
			translator:       mt,
			metrics:          &mockMetrics{},
			responseHeaders:  map[string]string{":status": "502", "content-encoding": "gzip"},
			responseEncoding: "gzip",
			parent:           &chatCompletionProcessorRouterFilter{normalizeErrorContract: true},
		}
		res, err := p.ProcessResponseBody(t.Context(), &extprocv3.HttpBody{Body: []byte{}, EndOfStream: true})
		require.NoError(t, err)
		common := res.GetResponseBody().GetResponse()
		require.Contains(t, common.GetHeaderMutation().GetRemoveHeaders(), "content-encoding")
		require.JSONEq(t, `{"type":"error","error":{"type":"BadGateway","code":"502","message":"upstream request failed with status 502"}}`, string(common.GetBodyMutation().GetBody()))
	})
}

type classifyingMockTranslator struct {
	*mockTranslator
	contract translator.ErrorContract
	received []byte
}

func (m *classifyingMockTranslator) ClassifyError(_ int, body []byte) translator.ErrorContract {
	m.received = append([]byte(nil), body...)
	return m.contract
}

func canonicalHeaderValues(headers []internalapi.Header) map[string]string {
	values := make(map[string]string, len(headers))
	for _, header := range headers {
		values[header.Key()] = header.Value()
	}
	return values
}

func canonicalMutationHeaders(headers []*corev3.HeaderValueOption) map[string]string {
	values := make(map[string]string, len(headers))
	for _, header := range headers {
		values[header.GetHeader().GetKey()] = string(header.GetHeader().GetRawValue())
	}
	return values
}
