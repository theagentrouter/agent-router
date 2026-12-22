// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// maxEventStreamFrame is the largest frame the event stream format allows: a 16 MiB payload,
// 128 KiB of headers and 16 bytes of framing. The decoder itself enforces no limit.
const maxEventStreamFrame = 1<<24 + 1<<17 + 16

// NewConverseToAWSBedrockTranslator creates a passthrough translator for native Bedrock
// Converse and ConverseStream requests.
func NewConverseToAWSBedrockTranslator(modelNameOverride internalapi.ModelNameOverride) ConverseTranslator {
	return &converseToAWSBedrockTranslator{modelNameOverride: modelNameOverride}
}

type converseToAWSBedrockTranslator struct {
	modelNameOverride internalapi.ModelNameOverride
	requestModel      internalapi.RequestModel
	stream            bool
	buffered          []byte
	undecodable       bool
	textBytes         int
}

// StreamedTextBytes implements [StreamedTextCounter].
func (c *converseToAWSBedrockTranslator) StreamedTextBytes() int { return c.textBytes }

// RemovedRequestHeaders implements [RequestHeadersRemover].
//
// The gateway re-signs the request, but a client session token or payload hash would otherwise
// survive next to the gateway's signature and make AWS reject it.
func (c *converseToAWSBedrockTranslator) RemovedRequestHeaders() []string {
	return []string{"x-amz-security-token", "x-amz-content-sha256"}
}

// RequestBody implements [ConverseTranslator.RequestBody].
//
// The raw body must be returned even though it is unchanged: the AWS auth handler signs
// whatever body this returns, and an empty one would not match what Envoy sends.
func (c *converseToAWSBedrockTranslator) RequestBody(raw []byte, body *awsbedrock.ConverseRequest, _ bool) (
	newHeaders []internalapi.Header, newBody []byte, err error,
) {
	c.stream = body.Stream
	c.requestModel = cmp.Or(c.modelNameOverride, body.ModelID)
	action := "converse"
	if c.stream {
		action = "converse-stream"
	}
	model, err := modelPathSegment(c.requestModel)
	if err != nil {
		return nil, nil, err
	}
	path := fmt.Sprintf("/model/%s/%s", model, action)
	return []internalapi.Header{
		{pathHeaderName, path},
		{contentLengthHeaderName, strconv.Itoa(len(raw))},
	}, raw, nil
}

// ResponseHeaders implements [ConverseTranslator.ResponseHeaders].
func (c *converseToAWSBedrockTranslator) ResponseHeaders(map[string]string) ([]internalapi.Header, error) {
	return nil, nil
}

// ResponseBody implements [ConverseTranslator.ResponseBody].
func (c *converseToAWSBedrockTranslator) ResponseBody(_ map[string]string, body io.Reader, _ bool, span tracingapi.ConverseSpan) (
	newHeaders []internalapi.Header, newBody []byte, tokenUsage metrics.TokenUsage, responseModel internalapi.ResponseModel, err error,
) {
	responseModel = c.requestModel
	buf, err := io.ReadAll(body)
	if err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("failed to read body: %w", err)
	}
	if c.stream {
		if c.undecodable {
			return nil, nil, metrics.TokenUsage{}, responseModel, nil
		}
		c.buffered = append(c.buffered, buf...)
		return nil, nil, c.consumeEvents(span), responseModel, nil
	}
	var resp awsbedrock.ConverseResponse
	if json.Unmarshal(buf, &resp) != nil {
		return nil, nil, metrics.TokenUsage{}, responseModel, nil
	}
	if resp.Usage != nil {
		tokenUsage = converseTokenUsage(resp.Usage)
	}
	if span != nil {
		span.RecordResponse(&resp)
	}
	return nil, nil, tokenUsage, responseModel, nil
}

func (c *converseToAWSBedrockTranslator) consumeEvents(span tracingapi.ConverseSpan) (tokenUsage metrics.TokenUsage) {
	for {
		msg, ok := c.nextFrame()
		if !ok {
			return tokenUsage
		}
		event, ok := converseStreamEvent(msg)
		if ok && event.Delta != nil {
			c.textBytes += converseDeltaTextBytes(event.Delta)
		}
		if !ok || (event.Usage == nil && event.StopReason == nil) {
			// The span keeps every chunk until it ends and the recorders only read usage and the stop
			// reason, so content events are not handed over.
			continue
		}
		if span != nil {
			span.RecordResponseChunk(&event)
		}
		if event.EventType == awsbedrock.ConverseStreamEventTypeMetadata.String() && event.Usage != nil {
			tokenUsage = converseTokenUsage(event.Usage)
			tokenUsage.SetFinal()
		}
	}
}

// nextFrame removes the next whole frame from the buffer. It reports false when there is none yet
// or when the stream can no longer be decoded.
//
// The decoder reports an unfinished frame and a corrupt one with the same EOF errors, so it is
// only given whole frames. A frame that fails to decode, or declares more than the format
// allows, never becomes valid with more bytes: stop parsing instead of buffering the stream.
func (c *converseToAWSBedrockTranslator) nextFrame() (eventstream.Message, bool) {
	if len(c.buffered) < 4 {
		return eventstream.Message{}, false
	}
	size := binary.BigEndian.Uint32(c.buffered)
	switch {
	case size > maxEventStreamFrame:
		return c.giveUp()
	case uint64(len(c.buffered)) < uint64(size):
		return eventstream.Message{}, false
	}
	msg, err := eventstream.NewDecoder().Decode(bytes.NewReader(c.buffered[:size]), nil)
	if err != nil {
		return c.giveUp()
	}
	c.buffered = c.buffered[size:]
	return msg, true
}

func (c *converseToAWSBedrockTranslator) giveUp() (eventstream.Message, bool) {
	c.undecodable, c.buffered = true, nil
	return eventstream.Message{}, false
}

// converseStreamEvent returns the event carried by msg. It reports false for exception frames and
// payloads that are not an event.
func converseStreamEvent(msg eventstream.Message) (event awsbedrock.ConverseStreamEvent, ok bool) {
	if t := msg.Headers.Get(":message-type"); t != nil && t.String() == "exception" {
		return event, false
	}
	if et := msg.Headers.Get(":event-type"); et != nil {
		event.EventType = et.String()
	}
	return event, json.Unmarshal(msg.Payload, &event) == nil
}

func converseDeltaTextBytes(d *awsbedrock.ConverseStreamEventContentBlockDelta) (n int) {
	if d.Text != nil {
		n += len(*d.Text)
	}
	if d.ToolUse != nil {
		n += len(d.ToolUse.Input)
	}
	if d.ReasoningContent != nil {
		n += len(d.ReasoningContent.Text)
	}
	return n
}

func converseTokenUsage(u *awsbedrock.TokenUsage) metrics.TokenUsage {
	return metrics.ExtractTokenUsageFromExplicitCaching(u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheWriteInputTokens)
}

// ResponseError implements [ConverseTranslator.ResponseError]. The native AWS error is returned
// to the client untouched so SDK error types keep working.
func (c *converseToAWSBedrockTranslator) ResponseError(map[string]string, io.Reader) ([]internalapi.Header, []byte, error) {
	return nil, nil, nil
}
