// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"cmp"
	"fmt"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// NewConverseToAWSBedrockTranslator creates a passthrough translator for native Bedrock
// Converse and ConverseStream requests.
func NewConverseToAWSBedrockTranslator(modelNameOverride internalapi.ModelNameOverride) ConverseTranslator {
	return &converseToAWSBedrockTranslator{modelNameOverride: modelNameOverride}
}

type converseToAWSBedrockTranslator struct {
	modelNameOverride internalapi.ModelNameOverride
	requestModel      internalapi.RequestModel
	stream            bool
	events            awsEventStream
}

// RemovedRequestHeaders implements [RequestHeadersRemover].
func (c *converseToAWSBedrockTranslator) RemovedRequestHeaders() []string {
	return awsBedrockRuntimeRemovedHeaders
}

// RequestBody implements [ConverseTranslator.RequestBody].
func (c *converseToAWSBedrockTranslator) RequestBody(raw []byte, body *awsbedrock.ConverseRequest, _ bool) (
	newHeaders []internalapi.Header, newBody []byte, err error,
) {
	c.stream = body.Stream
	c.requestModel = cmp.Or(c.modelNameOverride, body.ModelID)
	action := awsbedrock.ModelActionConverse
	if c.stream {
		action = awsbedrock.ModelActionConverseStream
	}
	headers, err := awsBedrockRuntimeRequestHeaders(raw, c.requestModel, action)
	if err != nil {
		return nil, nil, err
	}
	return headers, raw, nil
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
		c.events.push(buf)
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
		msg, ok := c.events.next()
		if !ok {
			return tokenUsage
		}
		event, ok := converseStreamEvent(msg)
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
		}
	}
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

func converseTokenUsage(u *awsbedrock.TokenUsage) metrics.TokenUsage {
	return metrics.ExtractTokenUsageFromExplicitCaching(u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheWriteInputTokens)
}

// ResponseError implements [ConverseTranslator.ResponseError]. The native AWS error is returned
// to the client untouched so SDK error types keep working.
func (c *converseToAWSBedrockTranslator) ResponseError(map[string]string, io.Reader) ([]internalapi.Header, []byte, error) {
	return nil, nil, nil
}
