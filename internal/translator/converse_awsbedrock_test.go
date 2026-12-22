// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

type mockConverseSpan struct {
	responses []*awsbedrock.ConverseResponse
	chunks    []awsbedrock.ConverseStreamEvent
}

func (m *mockConverseSpan) RecordResponse(r *awsbedrock.ConverseResponse) {
	m.responses = append(m.responses, r)
}

func (m *mockConverseSpan) RecordResponseChunk(e *awsbedrock.ConverseStreamEvent) {
	m.chunks = append(m.chunks, *e)
}
func (m *mockConverseSpan) EndSpanOnError(int, []byte) {}
func (m *mockConverseSpan) EndSpan()                   {}

func converseFrame(t *testing.T, messageType, eventType string, payload string) []byte {
	t.Helper()
	var buf bytes.Buffer
	err := eventstream.NewEncoder().Encode(&buf, eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":event-type", Value: eventstream.StringValue(eventType)},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
			{Name: ":message-type", Value: eventstream.StringValue(messageType)},
		},
		Payload: []byte(payload),
	})
	require.NoError(t, err)
	return buf.Bytes()
}

// preludeDeclaring returns a frame prelude with a valid checksum that declares a frame of the given total length.
func preludeDeclaring(length uint32) []byte {
	p := make([]byte, 12)
	binary.BigEndian.PutUint32(p[0:], length)
	binary.BigEndian.PutUint32(p[4:], 0)
	binary.BigEndian.PutUint32(p[8:], crc32.ChecksumIEEE(p[:8]))
	return p
}

// requireRecordedEvents checks that the span only received the events its recorders use, which carry
// usage or a stop reason, and none of the generated content.
func requireRecordedEvents(t *testing.T, span *mockConverseSpan, wantTypes ...string) {
	t.Helper()
	types := make([]string, 0, len(span.chunks))
	for _, c := range span.chunks {
		types = append(types, c.EventType)
		require.Nil(t, c.Delta)
		require.Nil(t, c.Start)
	}
	require.Equal(t, wantTypes, types)
}

func TestConverseToAWSBedrock_RequestBody(t *testing.T) {
	raw := []byte(`{"messages":[{"role":"user","content":[{"text":"hi"}]}],"unknownFutureField":{"a":1}}`)
	tests := []struct {
		name, override, wantPath string
		req                      awsbedrock.ConverseRequest
	}{
		{"converse", "", "/model/m/converse", awsbedrock.ConverseRequest{ModelID: "m"}},
		{"stream", "", "/model/m/converse-stream", awsbedrock.ConverseRequest{ModelID: "m", Stream: true}},
		{"override wins", "other", "/model/other/converse", awsbedrock.ConverseRequest{ModelID: "m"}},
		{
			"arn slash is escaped", "", "/model/arn:aws:bedrock:r:1:inference-profile%2Fp/converse",
			awsbedrock.ConverseRequest{ModelID: "arn:aws:bedrock:r:1:inference-profile/p"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewConverseToAWSBedrockTranslator(tc.override)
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

func TestConverseToAWSBedrock_RemovedRequestHeaders(t *testing.T) {
	tr := NewConverseToAWSBedrockTranslator("").(RequestHeadersRemover)
	require.ElementsMatch(t, []string{"x-amz-security-token", "x-amz-content-sha256"}, tr.RemovedRequestHeaders())
}

func TestConverseToAWSBedrock_ResponseBody_NonStreaming(t *testing.T) {
	tr := NewConverseToAWSBedrockTranslator("")
	_, _, err := tr.RequestBody(nil, &awsbedrock.ConverseRequest{ModelID: "my-model"}, false)
	require.NoError(t, err)

	body := `{"output":{"message":{"role":"assistant","content":[{"text":"hello"}]}},"stopReason":"end_turn",` +
		`"usage":{"inputTokens":10,"outputTokens":20,"totalTokens":37,"cacheReadInputTokens":5,"cacheWriteInputTokens":2}}`
	span := &mockConverseSpan{}
	headers, newBody, usage, model, err := tr.ResponseBody(nil, strings.NewReader(body), true, span)
	require.NoError(t, err)
	require.Nil(t, headers)
	require.Nil(t, newBody)
	require.Equal(t, "my-model", model)
	require.Len(t, span.responses, 1)
	in, _ := usage.InputTokens()
	out, _ := usage.OutputTokens()
	total, _ := usage.TotalTokens()
	cached, _ := usage.CachedInputTokens()
	creation, _ := usage.CacheCreationInputTokens()
	require.Equal(t, []uint32{17, 20, 37, 5, 2}, []uint32{in, out, total, cached, creation})

	t.Run("non-JSON body", func(t *testing.T) {
		tr := NewConverseToAWSBedrockTranslator("")
		_, _, err := tr.RequestBody(nil, &awsbedrock.ConverseRequest{ModelID: "my-model"}, false)
		require.NoError(t, err)
		span := &mockConverseSpan{}
		_, newBody, usage, model, err := tr.ResponseBody(nil, strings.NewReader("not json"), true, span)
		require.NoError(t, err)
		require.Nil(t, newBody)
		require.True(t, usage.IsZero())
		require.Equal(t, "my-model", model)
		require.Empty(t, span.responses)
	})
}

func TestConverseToAWSBedrock_ResponseBody_Streaming(t *testing.T) {
	newTr := func(t *testing.T) ConverseTranslator {
		tr := NewConverseToAWSBedrockTranslator("")
		_, _, err := tr.RequestBody(nil, &awsbedrock.ConverseRequest{ModelID: "m", Stream: true}, false)
		require.NoError(t, err)
		return tr
	}
	start := converseFrame(t, "event", "messageStart", `{"role":"assistant"}`)
	delta := converseFrame(t, "event", "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"hi"}}`)
	meta := converseFrame(t, "event", "metadata",
		`{"usage":{"inputTokens":10,"outputTokens":20,"totalTokens":37,"cacheReadInputTokens":5,"cacheWriteInputTokens":2},"metrics":{"latencyMs":1}}`)
	requireUsage := func(t *testing.T, u [5]uint32, got interface {
		InputTokens() (uint32, bool)
		OutputTokens() (uint32, bool)
		TotalTokens() (uint32, bool)
		CachedInputTokens() (uint32, bool)
		CacheCreationInputTokens() (uint32, bool)
	},
	) {
		in, _ := got.InputTokens()
		out, _ := got.OutputTokens()
		total, _ := got.TotalTokens()
		cached, _ := got.CachedInputTokens()
		creation, _ := got.CacheCreationInputTokens()
		require.Equal(t, []uint32{in, out, total, cached, creation}, u[:])
	}
	want := [5]uint32{17, 20, 37, 5, 2}

	t.Run("generated text is counted once per frame", func(t *testing.T) {
		tr := newTr(t)
		all := bytes.Join([][]byte{
			start, delta,
			converseFrame(t, "event", "contentBlockDelta", `{"contentBlockIndex":1,"delta":{"reasoningContent":{"text":"hmm"}}}`),
			converseFrame(t, "event", "contentBlockDelta", `{"contentBlockIndex":1,"delta":{"reasoningContent":{"signature":"EqQBCgIYAhIM"}}}`),
			converseFrame(t, "event", "contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"a\":1}"}}}`),
		}, nil)
		for _, part := range [][]byte{all[:len(start)+len(delta)/2], all[len(start)+len(delta)/2:]} {
			_, _, _, _, err := tr.ResponseBody(nil, bytes.NewReader(part), false, nil)
			require.NoError(t, err)
		}
		require.Equal(t, len("hi")+len("hmm")+len(`{"a":1}`), tr.(StreamedTextCounter).StreamedTextBytes())
	})

	t.Run("single chunk", func(t *testing.T) {
		tr := newTr(t)
		span := &mockConverseSpan{}
		all := bytes.Join([][]byte{start, delta, meta}, nil)
		_, newBody, usage, model, err := tr.ResponseBody(nil, bytes.NewReader(all), true, span)
		require.NoError(t, err)
		require.Nil(t, newBody)
		require.Equal(t, "m", model)
		requireUsage(t, want, &usage)
		requireRecordedEvents(t, span, "metadata")
	})

	t.Run("split mid-frame", func(t *testing.T) {
		tr := newTr(t)
		span := &mockConverseSpan{}
		all := bytes.Join([][]byte{start, delta, meta}, nil)
		cut1 := len(start) + len(delta) + len(meta)/2
		cut2 := len(all) - 1
		for i, part := range [][]byte{all[:cut1], all[cut1:cut2], all[cut2:], nil} {
			_, newBody, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(part), i == 3, span)
			require.NoError(t, err)
			require.Nil(t, newBody)
			if i == 2 {
				requireUsage(t, want, &usage)
			} else {
				require.True(t, usage.IsZero(), "call %d", i)
			}
		}
		requireRecordedEvents(t, span, "metadata")
	})

	// A frame cut anywhere, including inside its headers, must wait for the next chunk and not be
	// mistaken for an undecodable one.
	t.Run("split at every offset", func(t *testing.T) {
		all := bytes.Join([][]byte{start, delta, meta}, nil)
		for i := 1; i < len(all); i++ {
			tr := newTr(t)
			span := &mockConverseSpan{}
			_, _, first, _, err := tr.ResponseBody(nil, bytes.NewReader(all[:i]), false, span)
			require.NoError(t, err)
			require.True(t, first.IsZero(), "offset %d", i)
			_, _, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(all[i:]), true, span)
			require.NoError(t, err)
			requireUsage(t, want, &usage)
			requireRecordedEvents(t, span, "metadata")
			require.False(t, tr.(*converseToAWSBedrockTranslator).undecodable, "offset %d", i)
		}
	})

	t.Run("declared length at the cap keeps waiting", func(t *testing.T) {
		tr := newTr(t)
		impl := tr.(*converseToAWSBedrockTranslator)
		prelude := preludeDeclaring(maxEventStreamFrame)
		_, _, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(prelude), false, &mockConverseSpan{})
		require.NoError(t, err)
		require.True(t, usage.IsZero())
		require.Equal(t, prelude, impl.buffered)
		require.False(t, impl.undecodable)
	})

	t.Run("frames around metadata", func(t *testing.T) {
		tr := newTr(t)
		span := &mockConverseSpan{}
		stop := converseFrame(t, "event", "messageStop", `{"stopReason":"end_turn"}`)
		all := bytes.Join([][]byte{start, delta, meta, stop}, nil)
		_, _, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(all), true, span)
		require.NoError(t, err)
		requireUsage(t, want, &usage)
		requireRecordedEvents(t, span, "metadata", "messageStop")
	})

	t.Run("exception ignored", func(t *testing.T) {
		tr := newTr(t)
		span := &mockConverseSpan{}
		exc := converseFrame(t, "exception", "throttlingException", `{"message":"slow down"}`)
		_, newBody, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(exc), true, span)
		require.NoError(t, err)
		require.Nil(t, newBody)
		require.True(t, usage.IsZero())
		require.Empty(t, span.chunks)
	})

	// A complete frame that fails to decode never becomes valid with more bytes, so the rest of the
	// stream must not be buffered and the usage that follows it is not reported.
	for _, tc := range []struct {
		name string
		bad  func() []byte
	}{
		{"corrupt checksum", func() []byte {
			f := converseFrame(t, "event", "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"hi"}}`)
			f[len(f)-1] ^= 0xff
			return f
		}},
		// The first header's name length is byte 12, right after the prelude. Making it too large sends
		// header parsing past the end of the header block, which fails with an EOF error although the
		// whole frame is present.
		{"corrupt header name length", func() []byte {
			f := converseFrame(t, "event", "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"hi"}}`)
			f[12] = 0xff
			return f
		}},
		{"declared length over the cap", func() []byte { return preludeDeclaring(maxEventStreamFrame + 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := newTr(t)
			impl := tr.(*converseToAWSBedrockTranslator)
			span := &mockConverseSpan{}
			first := bytes.Join([][]byte{start, tc.bad(), meta}, nil)
			_, _, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(first), false, span)
			require.NoError(t, err)
			require.True(t, usage.IsZero())
			require.Empty(t, impl.buffered)
			require.Empty(t, span.chunks)

			_, newBody, usage, _, err := tr.ResponseBody(nil, bytes.NewReader(meta), true, span)
			require.NoError(t, err)
			require.Nil(t, newBody)
			require.True(t, usage.IsZero())
			require.Empty(t, impl.buffered)
			require.Empty(t, span.chunks)
		})
	}
}

func TestConverseToAWSBedrock_ResponseError_IsPassthrough(t *testing.T) {
	tr := NewConverseToAWSBedrockTranslator("")
	headers, body, err := tr.ResponseError(map[string]string{":status": "429"}, strings.NewReader(`{"message":"x"}`))
	require.NoError(t, err)
	require.Nil(t, headers)
	require.Nil(t, body)
}

func TestConverseToAWSBedrock_RequestBody_RejectsDotSegmentModel(t *testing.T) {
	for _, override := range []string{".", ".."} {
		t.Run(override, func(t *testing.T) {
			tr := NewConverseToAWSBedrockTranslator(override)
			_, _, err := tr.RequestBody([]byte(`{}`), &awsbedrock.ConverseRequest{ModelID: "m"}, false)
			require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody)
		})
	}
}
