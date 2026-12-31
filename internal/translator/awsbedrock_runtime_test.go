// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func TestAWSBedrockRuntimeRequestHeaders(t *testing.T) {
	headers, err := awsBedrockRuntimeRequestHeaders([]byte(`{"a":1}`), "arn:aws:bedrock:r:1:inference-profile/p", awsbedrock.ModelActionInvoke)
	require.NoError(t, err)
	require.Equal(t, []internalapi.Header{
		{pathHeaderName, "/model/arn:aws:bedrock:r:1:inference-profile%2Fp/invoke"},
		{contentLengthHeaderName, "7"},
	}, headers)
}

func TestAWSBedrockRuntimeRequestHeaders_RejectsDotSegmentModel(t *testing.T) {
	for _, model := range []string{"", ".", ".."} {
		_, err := awsBedrockRuntimeRequestHeaders(nil, model, awsbedrock.ModelActionInvoke)
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody, model)
	}
}

func decodedPayloads(s *awsEventStream, parts ...[]byte) []string {
	var out []string
	for _, p := range parts {
		s.push(p)
		for {
			m, ok := s.next()
			if !ok {
				break
			}
			out = append(out, string(m.Payload))
		}
	}
	return out
}

func TestAWSEventStream(t *testing.T) {
	a := converseFrame(t, "event", "chunk", `{"n":1}`)
	b := converseFrame(t, "event", "chunk", `{"n":2}`)
	all := bytes.Join([][]byte{a, b}, nil)

	// A cut anywhere, including inside the prelude or the headers, must wait for the next chunk.
	t.Run("split at every offset", func(t *testing.T) {
		for i := 0; i <= len(all); i++ {
			s := &awsEventStream{}
			require.Equal(t, []string{`{"n":1}`, `{"n":2}`}, decodedPayloads(s, all[:i], all[i:]), "split at %d", i)
			require.Empty(t, s.buf, "split at %d", i)
			require.False(t, s.undecodable, "split at %d", i)
		}
	})

	t.Run("exception frames are returned like any other", func(t *testing.T) {
		exc := converseFrame(t, "exception", "throttlingException", `{"message":"slow down"}`)
		s := &awsEventStream{}
		require.Equal(t, []string{`{"n":1}`, `{"message":"slow down"}`, `{"n":2}`}, decodedPayloads(s, bytes.Join([][]byte{a, exc, b}, nil)))
	})

	// A large declared length is a frame still in flight, not a broken one.
	t.Run("a large frame is buffered until complete", func(t *testing.T) {
		big := converseFrame(t, "event", "chunk", `{"n":"`+strings.Repeat("x", 1<<20)+`"}`)
		s := &awsEventStream{}
		require.Empty(t, decodedPayloads(s, big[:len(big)/2]))
		require.False(t, s.undecodable)
		require.Len(t, decodedPayloads(s, big[len(big)/2:]), 1)
		require.Empty(t, s.buf)
	})

	// The decoder reads past the header block and reports EOF, although the whole frame is present.
	t.Run("a frame declaring more than the format allows stops decoding", func(t *testing.T) {
		s := &awsEventStream{}
		require.Equal(t, []string{`{"n":1}`}, decodedPayloads(s, bytes.Join([][]byte{a, preludeDeclaring(maxEventStreamFrame + 1)}, nil), a))
		require.True(t, s.undecodable)
		require.Empty(t, s.buf)
	})

	t.Run("a frame declaring less than its own framing stops decoding", func(t *testing.T) {
		s := &awsEventStream{}
		require.Empty(t, decodedPayloads(s, preludeDeclaring(8), a))
		require.True(t, s.undecodable)
		require.Empty(t, s.buf)
	})

	t.Run("a header overrunning its block stops decoding without buffering the rest", func(t *testing.T) {
		bad := bytes.Clone(b)
		bad[12] = 0xff
		s := &awsEventStream{}
		require.Equal(t, []string{`{"n":1}`}, decodedPayloads(s, bytes.Join([][]byte{a, bad}, nil), a))
		require.True(t, s.undecodable)
		require.Empty(t, s.buf)
	})

	t.Run("an invalid header stops decoding without buffering the rest", func(t *testing.T) {
		bad := bytes.Clone(b)
		// The value type of the first header, after the 12-byte prelude, its name length and ":event-type".
		bad[12+1+len(":event-type")] = 0xff
		s := &awsEventStream{}
		require.Equal(t, []string{`{"n":1}`}, decodedPayloads(s, bytes.Join([][]byte{a, bad}, nil), a))
		require.True(t, s.undecodable)
		require.Empty(t, s.buf)
	})

	t.Run("a corrupt frame stops decoding without buffering the rest", func(t *testing.T) {
		bad := bytes.Clone(b)
		bad[len(bad)-1] ^= 0xff
		s := &awsEventStream{}
		require.Equal(t, []string{`{"n":1}`}, decodedPayloads(s, bytes.Join([][]byte{a, bad}, nil), a, a))
		require.True(t, s.undecodable)
		require.Empty(t, s.buf)
	})
}
