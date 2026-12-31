// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// awsBedrockRuntimeRemovedHeaders are the client headers the native Bedrock passthroughs drop.
//
// The gateway re-signs the request, but a client session token or payload hash would otherwise
// survive next to the gateway's signature and make AWS reject it.
var awsBedrockRuntimeRemovedHeaders = []string{"x-amz-security-token", "x-amz-content-sha256"}

// awsBedrockRuntimeRequestHeaders returns the headers that forward raw to "/model/{model}/{action}".
//
// Callers must also return raw itself as the new body even though it is unchanged: the AWS auth
// handler signs whatever body the translator returns, and an empty one would not match what Envoy sends.
func awsBedrockRuntimeRequestHeaders(raw []byte, model string, action awsbedrock.ModelAction) ([]internalapi.Header, error) {
	segment, err := modelPathSegment(model)
	if err != nil {
		return nil, err
	}
	return []internalapi.Header{
		{pathHeaderName, fmt.Sprintf("/model/%s/%s", segment, action)},
		{contentLengthHeaderName, strconv.Itoa(len(raw))},
	}, nil
}

// maxEventStreamFrame is the largest frame the event stream format allows: a 16 MiB payload,
// 128 KiB of headers and 16 bytes of framing. The decoder itself enforces no limit.
const maxEventStreamFrame = 1<<24 + 1<<17 + 16

// awsEventStream accumulates an AWS event stream across response body chunks.
type awsEventStream struct {
	buf         []byte
	undecodable bool
}

// push appends a chunk of the response body, unless the stream can no longer be decoded.
func (s *awsEventStream) push(data []byte) {
	if !s.undecodable {
		s.buf = append(s.buf, data...)
	}
}

// next removes the next whole frame from the buffer. It reports false when there is none yet
// or when the stream can no longer be decoded.
//
// The decoder reports an unfinished frame and a corrupt one with the same EOF errors, so it is
// only given whole frames. A frame that fails to decode, or declares more than the format
// allows, never becomes valid with more bytes: stop parsing instead of buffering the stream.
func (s *awsEventStream) next() (eventstream.Message, bool) {
	if len(s.buf) < 4 {
		return eventstream.Message{}, false
	}
	size := binary.BigEndian.Uint32(s.buf)
	switch {
	case size > maxEventStreamFrame:
		return s.giveUp()
	case uint64(len(s.buf)) < uint64(size):
		return eventstream.Message{}, false
	}
	msg, err := eventstream.NewDecoder().Decode(bytes.NewReader(s.buf[:size]), nil)
	if err != nil {
		return s.giveUp()
	}
	s.buf = s.buf[size:]
	return msg, true
}

func (s *awsEventStream) giveUp() (eventstream.Message, bool) {
	s.undecodable, s.buf = true, nil
	return eventstream.Message{}, false
}
