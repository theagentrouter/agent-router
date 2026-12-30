// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strconv"
	"strings"

	"github.com/tidwall/sjson"
	"google.golang.org/genai"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/redaction"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// NewChatCompletionOpenAIToOpenAITranslator implements [Factory] for OpenAI to OpenAI translation.
func NewChatCompletionOpenAIToOpenAITranslator(prefix string, modelNameOverride internalapi.ModelNameOverride) OpenAIChatCompletionTranslator {
	return &openAIToOpenAITranslatorV1ChatCompletion{modelNameOverride: modelNameOverride, path: path.Join("/", prefix, "chat/completions")}
}

// NewChatCompletionOpenAIToAWSOpenAITranslator implements [Factory] for OpenAI to AWS OpenAI-compatible translation.
// The request body is always returned so that AWS SigV4 authentication signs the body Envoy sends upstream.
func NewChatCompletionOpenAIToAWSOpenAITranslator(prefix string, modelNameOverride internalapi.ModelNameOverride) OpenAIChatCompletionTranslator {
	return &openAIToOpenAITranslatorV1ChatCompletion{
		modelNameOverride:        modelNameOverride,
		path:                     path.Join("/", prefix, "chat/completions"),
		forceRequestBodyMutation: true,
	}
}

// openAIToOpenAITranslatorV1ChatCompletion is a passthrough translator for OpenAI Chat Completions API.
// May apply model overrides but otherwise preserves the OpenAI format:
// https://platform.openai.com/docs/api-reference/chat/create
type openAIToOpenAITranslatorV1ChatCompletion struct {
	modelNameOverride internalapi.ModelNameOverride
	// AWS authentication signs bodyMutation.GetBody(), so AWS-compatible
	// requests must emit the original body even when this translator does not
	// otherwise mutate it. This ensures Envoy sends the exact bytes that were signed.
	forceRequestBodyMutation bool
	// requestModel serves as fallback for non-compliant OpenAI backends that
	// don't return model in responses, ensuring metrics/tracing always have a model.
	requestModel          internalapi.RequestModel
	stream                bool
	streamExpectedChoices int
	streamSuppressDone    bool
	openaiStreamState
	// The path of the chat completions endpoint to be used for the request. It is prefixed with the OpenAI path prefix.
	path string
	// Redaction configuration for debug logging
	debugLogEnabled bool
	enableRedaction bool
	logger          *slog.Logger
}

// RequestBody implements [OpenAIChatCompletionTranslator.RequestBody].
func (o *openAIToOpenAITranslatorV1ChatCompletion) RequestBody(original []byte, req *openai.ChatCompletionRequest, forceBodyMutation bool) (
	newHeaders []internalapi.Header, newBody []byte, err error,
) {
	o.setStreamRequestConfig(req)
	// Store the request model to use as fallback for response model
	o.requestModel = req.Model
	if o.modelNameOverride != "" {
		// If modelName is set we override the model to be used for the request.
		newBody, err = sjson.SetBytesOptions(original, "model", o.modelNameOverride, sjsonOptions)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to set model name: %w", err)
		}
		// Make everything coherent.
		o.requestModel = o.modelNameOverride
	}

	// Always set the path header to the chat completions endpoint so that the request is routed correctly.
	newHeaders = []internalapi.Header{{pathHeaderName, o.path}}

	newBody = forceOriginalBodyIfEmpty(forceBodyMutation || o.forceRequestBodyMutation, newBody, original)

	if len(newBody) > 0 {
		newHeaders = append(newHeaders, internalapi.Header{contentLengthHeaderName, strconv.Itoa(len(newBody))})
	}
	return
}

// ResponseError implements [OpenAIChatCompletionTranslator.ResponseError]
// For OpenAI based backend we return the OpenAI error type as is.
// If connection fails the error body is translated to OpenAI error type for events such as HTTP 503 or 504.
func (o *openAIToOpenAITranslatorV1ChatCompletion) ResponseError(respHeaders map[string]string, body io.Reader) ([]internalapi.Header, []byte, error) {
	return convertErrorOpenAIToOpenAIError(respHeaders, body)
}

// convertErrorOpenAIToOpenAIError implements ResponseError conversion logic for OpenAI to OpenAI translation.
func convertErrorOpenAIToOpenAIError(respHeaders map[string]string, body io.Reader) (newHeaders []internalapi.Header, newBody []byte, err error) {
	if !strings.Contains(respHeaders[contentTypeHeaderName], jsonContentType) {
		var openaiError openai.Error
		buf, err := io.ReadAll(body)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read error body: %w", err)
		}
		statusCode := respHeaders[statusHeaderName]
		openaiError = openai.Error{
			Type: "error",
			Error: openai.ErrorType{
				Type:    openAIBackendError,
				Message: string(buf),
				Code:    &statusCode,
			},
		}
		newBody, err = json.Marshal(openaiError)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal error body: %w", err)
		}
		newHeaders = append(newHeaders,
			internalapi.Header{contentTypeHeaderName, jsonContentType},
			internalapi.Header{contentLengthHeaderName, strconv.Itoa(len(newBody))},
		)
	}
	return
}

const (
	// maxSSEEventBufferBytes bounds the raw multiline data lines retained for a
	// single SSE event block so a malformed stream without blank lines cannot
	// grow per-event memory without bound.
	maxSSEEventBufferBytes = 1 << 20 // 1 MiB
	// maxSSEEventDataLines bounds the number of data lines retained for a single
	// SSE event block (including empty "data:" lines).
	maxSSEEventDataLines = 4096
)

var (
	sseIDPrefix    = []byte("id:")
	sseRetryPrefix = []byte("retry:")
)

type sseEventType uint8

const (
	sseEventTypeDefault sseEventType = iota
	sseEventTypeError
	sseEventTypeCustom
)

type streamChoiceFinish struct {
	index        int64
	finishReason openai.ChatCompletionChoicesFinishReason
}

type streamChunkSummary struct {
	hasError           bool
	invalidChoiceIndex bool
	choices            []streamChoiceFinish
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) setStreamRequestConfig(req *openai.ChatCompletionRequest) {
	o.stream = req.Stream
	o.streamSuppressDone = false
	if req.Stream && req.N != nil && *req.N > 1 {
		o.streamExpectedChoices = *req.N
	} else {
		o.streamExpectedChoices = 0
	}
}

// ObserveMutatedRequestBody implements [MutatedRequestBodyObserver.ObserveMutatedRequestBody].
// Reconciles stream completion expectations with the effective upstream request body
// after route/backend HTTPBodyMutation is applied.
func (o *openAIToOpenAITranslatorV1ChatCompletion) ObserveMutatedRequestBody(body []byte) {
	if !o.stream || len(body) == 0 {
		return
	}
	var req struct {
		Stream *bool `json:"stream"`
		N      *int  `json:"n"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		// Fail closed if the mutated body's choice count cannot be parsed.
		o.streamSuppressDone = true
		return
	}
	if req.Stream != nil && !*req.Stream {
		o.streamSuppressDone = true
		return
	}
	o.streamSuppressDone = false
	if req.N != nil && *req.N > 1 {
		o.streamExpectedChoices = *req.N
	} else {
		o.streamExpectedChoices = 0
	}
}

// openaiStreamState groups all per-response streaming fields so ResponseHeaders
// resets them atomically across retries without risking missed fields.
type openaiStreamState struct {
	// streamingResponseModel stores the actual model from streaming responses
	streamingResponseModel  internalapi.ResponseModel
	buffered                []byte
	streamChoiceFinished    map[int64]bool
	streamEventType         sseEventType
	streamEventDataLines    [][]byte
	streamEventDataBytes    int
	streamEventDataCount    int
	streamEventNonEmptyCnt  int
	streamEventParsedChunks []streamChunkSummary
	streamEventOverflowed   bool
	streamEventOmittedRaw   bool
	streamPendingDone       bool
	streamSeenDone          bool
	streamSeenError         bool
	streamHasTrailingData   bool
	streamInvalidIndex      bool
	streamBOMChecked        bool
	streamLastByteCR        bool
	streamTrailingEOLCount  int
	streamUsesCRLF          bool
	streamUsesCR            bool
}

// ResponseHeaders implements [OpenAIChatCompletionTranslator.ResponseHeaders].
func (o *openAIToOpenAITranslatorV1ChatCompletion) ResponseHeaders(map[string]string) (newHeaders []internalapi.Header, err error) {
	// Reset per-response streaming state in case a translator instance is reused across retries.
	o.openaiStreamState = openaiStreamState{}
	return nil, nil
}

// ResponseBody implements [OpenAIChatCompletionTranslator.ResponseBody].
// OpenAI supports model virtualization through automatic routing and resolution,
// so we return the actual model from the response body which may differ from the requested model
// (e.g., request "gpt-4o" → response "gpt-4o-2024-08-06").
func (o *openAIToOpenAITranslatorV1ChatCompletion) ResponseBody(respHeaders map[string]string, body io.Reader, endOfStream bool, span tracingapi.ChatCompletionSpan) (
	newHeaders []internalapi.Header, newBody []byte, tokenUsage metrics.TokenUsage, responseModel string, err error,
) {
	if o.stream {
		var buf []byte
		buf, err = io.ReadAll(body)
		if err != nil {
			return nil, nil, tokenUsage, o.requestModel, fmt.Errorf("failed to read body: %w", err)
		}
		o.updateStreamLineEndings(buf)
		o.buffered = append(o.buffered, buf...)
		tokenUsage = o.extractUsageFromBufferEventWithEOF(span, endOfStream)
		if endOfStream && o.shouldSynthesizeStreamDone(respHeaders) {
			newBody = appendStreamDoneSentinel(buf, o.streamTrailingEOLCount, o.streamUsesCRLF, o.streamUsesCR, o.streamLastByteCR, o.streamPendingDone)
		}
		// Use stored streaming response model, fallback to request model for non-compliant backends
		responseModel = cmp.Or(o.streamingResponseModel, o.requestModel)
		return
	}
	resp := &openai.ChatCompletionResponse{}
	if err := json.NewDecoder(body).Decode(&resp); err != nil {
		return nil, nil, tokenUsage, responseModel, fmt.Errorf("failed to unmarshal body: %w", err)
	}
	// A JSON `null` body decodes into a nil *resp without an error (the decode
	// target is a **ChatCompletionResponse), which some upstreams return with a
	// 200 status. Treat it as an empty response so we report zero usage and fall
	// back to the request model, mirroring the streaming path, instead of
	// dereferencing nil below.
	if resp == nil {
		resp = &openai.ChatCompletionResponse{}
	}

	// Redact and log response when enabled
	if o.debugLogEnabled && o.enableRedaction && o.logger != nil {
		redactedResp := o.RedactBody(resp)
		if jsonBody, marshalErr := json.Marshal(redactedResp); marshalErr == nil {
			o.logger.Debug("response body processing", slog.Any("response", string(jsonBody)))
		}
	}

	tokenUsage.SetInputTokens(uint32(resp.Usage.PromptTokens))      //nolint:gosec
	tokenUsage.SetOutputTokens(uint32(resp.Usage.CompletionTokens)) //nolint:gosec
	tokenUsage.SetTotalTokens(uint32(resp.Usage.TotalTokens))       //nolint:gosec
	if resp.Usage.PromptTokensDetails != nil {
		tokenUsage.SetCachedInputTokens(uint32(resp.Usage.PromptTokensDetails.CachedTokens))                   //nolint:gosec
		tokenUsage.SetCacheCreationInputTokens(uint32(resp.Usage.PromptTokensDetails.CacheWriteTokensValue())) //nolint:gosec
	}
	if resp.Usage.CompletionTokensDetails != nil {
		tokenUsage.SetReasoningTokens(uint32(resp.Usage.CompletionTokensDetails.ReasoningTokens)) //nolint:gosec
	}
	// Fallback to request model for test or non-compliant OpenAI backends
	responseModel = cmp.Or(resp.Model, o.requestModel)
	if span != nil {
		span.RecordResponse(resp)
	}
	return
}

// extractUsageFromBufferEvent extracts the token usage from the buffered event.
// It scans complete lines and returns the latest usage found in this batch.
func (o *openAIToOpenAITranslatorV1ChatCompletion) extractUsageFromBufferEvent(span tracingapi.ChatCompletionSpan) (tokenUsage metrics.TokenUsage) {
	return o.extractUsageFromBufferEventWithEOF(span, false)
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) extractUsageFromBufferEventWithEOF(span tracingapi.ChatCompletionSpan, endOfStream bool) (tokenUsage metrics.TokenUsage) {
	if !o.streamBOMChecked {
		switch {
		case len(o.buffered) >= 3:
			o.buffered = bytes.TrimPrefix(o.buffered, []byte{0xEF, 0xBB, 0xBF})
			o.streamBOMChecked = true
		case endOfStream || (len(o.buffered) > 0 && o.buffered[0] != 0xEF) || (len(o.buffered) == 2 && o.buffered[1] != 0xBB):
			o.streamBOMChecked = true
		default:
			return
		}
	}
	for {
		var (
			line           []byte
			isUnterminated bool
		)
		if i := bytes.IndexAny(o.buffered, "\r\n"); i != -1 {
			if o.buffered[i] == '\r' {
				switch {
				case i+1 < len(o.buffered):
					line = o.buffered[:i]
					if o.buffered[i+1] == '\n' {
						o.buffered = o.buffered[i+2:]
					} else {
						o.buffered = o.buffered[i+1:]
					}
				case endOfStream:
					line = o.buffered[:i]
					o.buffered = nil
				default:
					// Wait for the next chunk to distinguish CRLF from standalone CR.
					return
				}
			} else {
				line = o.buffered[:i]
				o.buffered = o.buffered[i+1:]
			}
		} else if endOfStream && len(o.buffered) > 0 {
			line = o.buffered
			o.buffered = nil
			isUnterminated = true
		} else {
			break
		}
		if len(line) == 0 {
			o.dispatchSSEEvent(span, &tokenUsage, false)
			continue
		}
		if line[0] == ':' {
			continue
		}
		if eventName, ok := cutSSEFieldPrefix(line, sseEventPrefix); ok || bytes.Equal(line, []byte("event")) {
			switch {
			case len(eventName) == 0 || bytes.Equal(eventName, []byte("message")):
				o.streamEventType = sseEventTypeDefault
			case bytes.Equal(eventName, []byte("error")):
				o.streamEventType = sseEventTypeError
			default:
				o.streamEventType = sseEventTypeCustom
			}
			if isUnterminated {
				o.streamHasTrailingData = true
			}
			continue
		}
		if _, ok := cutSSEFieldPrefix(line, sseIDPrefix); ok {
			if isUnterminated {
				o.streamHasTrailingData = true
			}
			continue
		}
		if _, ok := cutSSEFieldPrefix(line, sseRetryPrefix); ok {
			if isUnterminated {
				o.streamHasTrailingData = true
			}
			continue
		}
		data, ok := cutSSEDataPrefix(line)
		// A field without a colon has an empty value, so a bare "data" is
		// equivalent to "data:" and still contributes to the event's data buffer.
		if !ok && !bytes.Equal(line, []byte("data")) {
			if isUnterminated {
				o.streamHasTrailingData = true
			}
			continue
		}
		trimmedData := bytes.TrimSpace(data)
		if isUnterminated && len(trimmedData) == 0 {
			// A truncated bare "data:" / "data: " prefix at EOF with no newline indicates an incomplete frame.
			o.streamHasTrailingData = true
			continue
		}
		if o.streamEventOverflowed {
			continue
		}
		if o.streamEventOmittedRaw {
			// An earlier single valid JSON line in this event block already exceeded
			// maxSSEEventBufferBytes and omitted raw buffering; any additional data
			// line in the same block overflows the block and must fail closed.
			o.markStreamEventOverflow()
			continue
		}
		// Preserve immediate per-line usage/model/span extraction for single-line JSON
		// chunks regardless of SSE event type so telemetry does not depend on event:/data:
		// ordering (non-default events are still excluded from choice/DONE tracking at
		// dispatch time). Skip standalone "{}" / non-object lines so pretty-printed
		// multiline JSON fragments are parsed as one joined payload.
		var parsedSummary *streamChunkSummary
		if len(trimmedData) > 2 && trimmedData[0] == '{' && !bytes.Equal(trimmedData, sseDoneMessage) {
			event := &openai.ChatCompletionResponseChunk{}
			if err := json.Unmarshal(data, event); err == nil {
				summary := o.summarizeStreamChunk(event, data)
				parsedSummary = &summary
				o.recordStreamChunkMetrics(event, span, &tokenUsage)
			}
		}
		o.streamEventDataCount++
		if len(trimmedData) > 0 {
			o.streamEventNonEmptyCnt++
		}
		if o.streamEventDataCount > maxSSEEventDataLines {
			o.markStreamEventOverflow()
			continue
		}
		if parsedSummary != nil {
			o.streamEventParsedChunks = append(o.streamEventParsedChunks, *parsedSummary)
			// A single valid JSON line does not need its raw bytes retained if it
			// exceeds the multiline buffer cap (e.g. a large tool-call argument).
			if len(o.streamEventDataLines) == 0 && len(data)+1 > maxSSEEventBufferBytes {
				o.streamEventOmittedRaw = true
				continue
			}
		}
		if o.streamEventDataBytes+len(data)+1 > maxSSEEventBufferBytes {
			o.markStreamEventOverflow()
			continue
		}
		o.streamEventDataBytes += len(data) + 1
		o.streamEventDataLines = append(o.streamEventDataLines, bytes.Clone(data))
	}
	if endOfStream && (o.streamEventDataCount > 0 || o.streamEventType != sseEventTypeDefault) {
		o.dispatchSSEEvent(span, &tokenUsage, true)
	}
	return
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) markStreamEventOverflow() {
	o.streamEventOverflowed = true
	o.streamEventOmittedRaw = false
	o.streamHasTrailingData = true
	o.streamEventDataLines = nil
	o.streamEventDataBytes = 0
	o.streamEventParsedChunks = nil
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) dispatchSSEEvent(span tracingapi.ChatCompletionSpan, tokenUsage *metrics.TokenUsage, atEOF bool) {
	eventType := o.streamEventType
	dataLines := o.streamEventDataLines
	dataCount := o.streamEventDataCount
	nonEmptyLines := o.streamEventNonEmptyCnt
	parsedChunks := o.streamEventParsedChunks
	overflowed := o.streamEventOverflowed
	o.streamEventType = sseEventTypeDefault
	o.streamEventDataLines = nil
	o.streamEventDataBytes = 0
	o.streamEventDataCount = 0
	o.streamEventNonEmptyCnt = 0
	o.streamEventParsedChunks = nil
	o.streamEventOverflowed = false
	o.streamEventOmittedRaw = false

	// An event name alone does not dispatch an SSE event.
	if dataCount == 0 {
		return
	}
	if eventType == sseEventTypeError {
		o.streamSeenError = true
	}
	if overflowed {
		return
	}
	if eventType != sseEventTypeDefault {
		// Named events do not contribute choice completion or DONE markers, but a
		// valid JSON error payload still prevents synthesizing successful completion.
		if nonEmptyLines == 1 && len(parsedChunks) == 1 {
			o.streamSeenError = o.streamSeenError || parsedChunks[0].hasError
		} else if len(dataLines) > 0 {
			joined := bytes.Join(dataLines, []byte{'\n'})
			// A named error payload can be valid JSON without conforming to the
			// chat completion schema (for example, with a null timestamp).
			o.streamSeenError = o.streamSeenError || hasNonNullErrorField(joined)
			if nonEmptyLines > 1 {
				event := &openai.ChatCompletionResponseChunk{}
				if err := json.Unmarshal(joined, event); err == nil {
					o.recordStreamChunkMetrics(event, span, tokenUsage)
				}
			}
		}
		return
	}
	// Fast path only when the event contains a single non-empty data line that already
	// parsed as JSON (including >maxSSEEventBufferBytes single-line chunks that omitted
	// raw buffering). Multi-data-line blocks must validate the newline-joined payload so
	// missing blank lines between two JSON chunks do not synthesize [DONE].
	if nonEmptyLines == 1 && len(parsedChunks) == 1 {
		o.applyStreamChunkSummary(parsedChunks[0])
		return
	}
	if nonEmptyLines == 0 {
		return
	}
	joined := bytes.Join(dataLines, []byte{'\n'})
	trimmed := bytes.TrimSpace(joined)
	if bytes.Equal(trimmed, sseDoneMessage) {
		if atEOF {
			o.streamPendingDone = true
		} else {
			o.streamSeenDone = true
		}
		return
	}
	event := &openai.ChatCompletionResponseChunk{}
	if err := json.Unmarshal(joined, event); err != nil {
		o.streamHasTrailingData = true
		for i := range parsedChunks {
			if parsedChunks[i].hasError {
				o.streamSeenError = true
			}
		}
		return
	}
	o.applyStreamChunkSummary(o.summarizeStreamChunk(event, joined))
	o.recordStreamChunkMetrics(event, span, tokenUsage)
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) summarizeStreamChunk(event *openai.ChatCompletionResponseChunk, raw []byte) streamChunkSummary {
	if hasNonNullErrorField(raw) {
		return streamChunkSummary{hasError: true}
	}
	var choices []streamChoiceFinish
	if len(event.Choices) > 0 {
		// The full chunk's int64 index cannot distinguish a missing or null
		// index from zero. Multiple requested choices require explicit indices.
		if o.streamExpectedChoices > 1 && !hasExplicitStreamChoiceIndices(raw, len(event.Choices)) {
			return streamChunkSummary{invalidChoiceIndex: true}
		}
		choices = make([]streamChoiceFinish, len(event.Choices))
		for i := range event.Choices {
			choices[i] = streamChoiceFinish{
				index:        event.Choices[i].Index,
				finishReason: event.Choices[i].FinishReason,
			}
		}
	}
	return streamChunkSummary{choices: choices}
}

func hasExplicitStreamChoiceIndices(raw []byte, count int) bool {
	var payload struct {
		Choices []struct {
			Index *int64 `json:"index"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || len(payload.Choices) != count {
		return false
	}
	for _, choice := range payload.Choices {
		if choice.Index == nil {
			return false
		}
	}
	return true
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) applyStreamChunkSummary(summary streamChunkSummary) {
	if summary.hasError {
		o.streamSeenError = true
		return
	}
	if summary.invalidChoiceIndex {
		o.streamInvalidIndex = true
		return
	}
	for _, ch := range summary.choices {
		if o.streamChoiceFinished == nil {
			o.streamChoiceFinished = make(map[int64]bool, len(summary.choices))
		}
		if ch.finishReason == openai.ChatCompletionChoicesFinishReasonError {
			o.streamSeenError = true
		} else if ch.finishReason != "" {
			o.streamChoiceFinished[ch.index] = true
		} else if _, exists := o.streamChoiceFinished[ch.index]; !exists {
			o.streamChoiceFinished[ch.index] = false
		}
	}
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) recordStreamChunkMetrics(event *openai.ChatCompletionResponseChunk, span tracingapi.ChatCompletionSpan, tokenUsage *metrics.TokenUsage) {
	if span != nil {
		span.RecordResponseChunk(event)
	}
	if event.Model != "" {
		// Store the response model for future batches
		o.streamingResponseModel = event.Model
	}
	if usage := event.Usage; usage != nil {
		tokenUsage.SetInputTokens(uint32(usage.PromptTokens))      //nolint:gosec
		tokenUsage.SetOutputTokens(uint32(usage.CompletionTokens)) //nolint:gosec
		tokenUsage.SetTotalTokens(uint32(usage.TotalTokens))       //nolint:gosec
		if usage.PromptTokensDetails != nil {
			tokenUsage.SetCachedInputTokens(uint32(usage.PromptTokensDetails.CachedTokens))                   //nolint:gosec
			tokenUsage.SetCacheCreationInputTokens(uint32(usage.PromptTokensDetails.CacheWriteTokensValue())) //nolint:gosec
		}
		if usage.CompletionTokensDetails != nil {
			tokenUsage.SetReasoningTokens(uint32(usage.CompletionTokensDetails.ReasoningTokens)) //nolint:gosec
		}
	}
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) updateStreamLineEndings(buf []byte) {
	for _, b := range buf {
		switch b {
		case '\r':
			o.streamUsesCR = true
			if o.streamTrailingEOLCount < 2 {
				o.streamTrailingEOLCount++
			}
			o.streamLastByteCR = true
		case '\n':
			if o.streamLastByteCR {
				// Complete a CRLF pair without counting it as a second line break.
				o.streamUsesCRLF = true
				o.streamLastByteCR = false
			} else if o.streamTrailingEOLCount < 2 {
				o.streamTrailingEOLCount++
			}
		default:
			o.streamTrailingEOLCount = 0
			o.streamLastByteCR = false
		}
	}
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) shouldSynthesizeStreamDone(respHeaders map[string]string) bool {
	if o.streamSuppressDone || o.streamSeenDone || o.streamSeenError || o.streamHasTrailingData || o.streamInvalidIndex || len(o.streamChoiceFinished) == 0 {
		return false
	}
	if o.streamExpectedChoices > 1 {
		if len(o.streamChoiceFinished) < o.streamExpectedChoices {
			return false
		}
		for i := 0; i < o.streamExpectedChoices; i++ {
			if !o.streamChoiceFinished[int64(i)] {
				return false
			}
		}
	}
	if enc := strings.TrimSpace(getHeaderIgnoreCase(respHeaders, "content-encoding")); enc != "" && !strings.EqualFold(enc, "identity") {
		// Streaming response headers were already flushed with content-encoding and earlier
		// chunks were forwarded compressed; mutating only the final chunk to uncompressed bytes
		// would corrupt the downstream stream.
		return false
	}
	if ct := strings.TrimSpace(getHeaderIgnoreCase(respHeaders, contentTypeHeaderName)); ct != "" {
		mediaType, _, _ := strings.Cut(ct, ";")
		if !strings.EqualFold(strings.TrimSpace(mediaType), eventStreamContentType) {
			return false
		}
	}
	for _, finished := range o.streamChoiceFinished {
		if !finished {
			return false
		}
	}
	return true
}

func getHeaderIgnoreCase(headers map[string]string, name string) string {
	if v, ok := headers[name]; ok {
		return v
	}
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func appendStreamDoneSentinel(buf []byte, trailingEOLCount int, useCRLF, useCR, lastByteCR, pendingDone bool) []byte {
	eol := "\n"
	if useCRLF {
		eol = "\r\n"
	} else if useCR {
		eol = "\r"
	}
	var sep string
	if useCRLF && lastByteCR {
		// Complete the dangling CR of a CRLF stream before adding any remaining blank line.
		if trailingEOLCount <= 1 {
			sep = "\n\r\n"
		} else {
			sep = "\n"
		}
	} else {
		switch trailingEOLCount {
		case 0:
			sep = eol + eol
		case 1:
			sep = eol
		}
	}
	if pendingDone {
		// Upstream already sent `data: [DONE]` without the terminating blank line;
		// emit only the missing event boundary so compliant SSE parsers dispatch it
		// instead of discarding the unterminated event at EOF.
		out := make([]byte, 0, len(buf)+len(sep))
		out = append(out, buf...)
		out = append(out, sep...)
		return out
	}
	out := make([]byte, 0, len(buf)+len(sep)+len(sseDataPrefixSpace)+len(sseDoneMessage)+2*len(eol))
	out = append(out, buf...)
	out = append(out, sep...)
	out = append(out, sseDataPrefixSpace...)
	out = append(out, sseDoneMessage...)
	out = append(out, eol...)
	out = append(out, eol...)
	return out
}

func hasNonNullErrorField(data []byte) bool {
	// An escaped JSON key can spell "error" with Unicode escapes.
	// Avoid decoding the common case only when neither spelling is possible.
	if !bytes.Contains(data, []byte(`"error"`)) && !bytes.Contains(data, []byte(`\u`)) {
		return false
	}
	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return false
	}
	trimmed := bytes.TrimSpace(payload.Error)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// SetRedactionConfig implements [ResponseRedactor.SetRedactionConfig].
func (o *openAIToOpenAITranslatorV1ChatCompletion) SetRedactionConfig(debugLogEnabled, enableRedaction bool, logger *slog.Logger) {
	o.debugLogEnabled = debugLogEnabled
	o.enableRedaction = enableRedaction
	o.logger = logger
}

// RedactBody implements [ResponseRedactor.RedactBody].
// Creates a redacted copy of the response for safe logging without modifying the original.
func (o *openAIToOpenAITranslatorV1ChatCompletion) RedactBody(resp *openai.ChatCompletionResponse) *openai.ChatCompletionResponse {
	if resp == nil {
		return nil
	}

	// Create a shallow copy of the response
	redacted := *resp

	// Redact choices (contains AI-generated content)
	if len(resp.Choices) > 0 {
		redacted.Choices = make([]openai.ChatCompletionResponseChoice, len(resp.Choices))
		for i := range resp.Choices {
			redactedChoice := resp.Choices[i]
			redactedChoice.Message = redactResponseMessage(&resp.Choices[i].Message)
			redacted.Choices[i] = redactedChoice
		}
	}

	return &redacted
}

// redactResponseMessage redacts sensitive content from a chat completion response message.
func redactResponseMessage(msg *openai.ChatCompletionResponseChoiceMessage) openai.ChatCompletionResponseChoiceMessage {
	redactedMsg := *msg
	if msg.Refusal != nil {
		refusal := redaction.RedactString(*msg.Refusal)
		redactedMsg.Refusal = &refusal
	}

	// Redact message content (AI-generated text)
	if msg.Content != nil {
		redactedContent := redaction.RedactString(*msg.Content)
		redactedMsg.Content = &redactedContent
	}

	// Redact tool call arguments (may contain data derived from user messages).
	// Function name is kept — it is the tool API name, not user data.
	if len(msg.ToolCalls) > 0 {
		redactedMsg.ToolCalls = make([]openai.ChatCompletionMessageToolCallParam, len(msg.ToolCalls))
		for i, tc := range msg.ToolCalls {
			redactedToolCall := tc
			redactedToolCall.Function.Arguments = redaction.RedactString(tc.Function.Arguments)
			redactedMsg.ToolCalls[i] = redactedToolCall
		}
	}

	// Redact audio data if present
	if msg.Audio != nil {
		redactedAudio := *msg.Audio
		redactedAudio.Data = redaction.RedactString(msg.Audio.Data)
		redactedAudio.Transcript = redaction.RedactString(msg.Audio.Transcript)
		redactedMsg.Audio = &redactedAudio
	}

	// Redact reasoning content if present
	if msg.ReasoningContent != nil {
		redactedMsg.ReasoningContent = redactReasoningContent(msg.ReasoningContent)
	}
	redactedMsg.ThinkingBlocks = redactThinkingBlocks(msg.ThinkingBlocks)
	redactRefusalAndSources(msg, &redactedMsg)

	return redactedMsg
}

// redactRefusalAndSources redacts the refusal text, URL citations and grounding metadata of msg into out. The refusal is model-generated and can repeat the request; citation URLs and titles and the grounding search queries and retrieved chunks come from searches driven by the request. Every chat completion message redactor calls this so a field a provider starts populating later is not logged by one translator and redacted by another.
func redactRefusalAndSources(msg, out *openai.ChatCompletionResponseChoiceMessage) {
	if msg.Refusal != nil {
		out.Refusal = ptr.To(redaction.RedactString(*msg.Refusal))
	}
	if msg.Annotations != nil {
		annotations := make([]openai.Annotation, len(*msg.Annotations))
		for i, a := range *msg.Annotations {
			annotations[i] = a
			if a.URLCitation != nil {
				citation := *a.URLCitation
				citation.URL = redaction.RedactString(citation.URL)
				citation.Title = redaction.RedactString(citation.Title)
				annotations[i].URLCitation = &citation
			}
		}
		out.Annotations = &annotations
	}
	if msg.GroundingMetadata != nil {
		out.GroundingMetadata = redactGroundingMetadata(msg.GroundingMetadata)
	}
}

// redactGroundingMetadata redacts every string in the grounding metadata, keeping its shape, scores and indices. It round-trips through JSON because GroundingMetadata is a deep tree of SDK types; if the redacted tree does not decode back (a []byte field cannot hold a placeholder), it returns nil so nothing unredacted is logged.
func redactGroundingMetadata(gm *genai.GroundingMetadata) *genai.GroundingMetadata {
	b, err := json.Marshal(gm)
	if err != nil {
		return nil
	}
	var generic any
	if err = json.Unmarshal(b, &generic); err != nil {
		return nil
	}
	redacted, err := json.Marshal(redaction.RedactJSONTree(generic))
	if err != nil {
		return nil
	}
	var out genai.GroundingMetadata
	if err = json.Unmarshal(redacted, &out); err != nil {
		return nil
	}
	return &out
}

// redactThinkingBlocks redacts the text, signature and encrypted data of each thinking block. Translators copy the model's reasoning into ThinkingBlocks as well as ReasoningContent, so redacting only ReasoningContent would still log the reasoning. Only the block type is kept.
func redactThinkingBlocks(blocks []openai.ThinkingBlock) []openai.ThinkingBlock {
	if len(blocks) == 0 {
		return blocks
	}
	redacted := make([]openai.ThinkingBlock, len(blocks))
	for i, tb := range blocks {
		redacted[i] = openai.ThinkingBlock{
			Type:      tb.Type,
			Thinking:  redaction.RedactString(tb.Thinking),
			Signature: redaction.RedactString(tb.Signature),
			Data:      redaction.RedactString(tb.Data),
		}
	}
	return redacted
}

// redactReasoningContent redacts sensitive content from reasoning content union.
func redactReasoningContent(rc *openai.ReasoningContentUnion) *openai.ReasoningContentUnion {
	if rc == nil {
		return nil
	}

	switch reasoningContent := rc.Value.(type) {
	// Handle string type (e.g., from qwen model)
	case string:
		return &openai.ReasoningContentUnion{
			Value: redaction.RedactString(reasoningContent),
		}
	// Handle ReasoningContent type (e.g., from AWS Bedrock)
	case *openai.ReasoningContent:
		block := reasoningContent.ReasoningContent
		if block == nil {
			return rc
		}
		// The signature and the redacted content both carry the full reasoning in encrypted form, so they are redacted along with the text, matching redactThinkingBlocks.
		redactedBlock := &awsbedrock.ReasoningContentBlock{}
		if block.ReasoningText != nil {
			redactedBlock.ReasoningText = &awsbedrock.ReasoningTextBlock{
				Text:      redaction.RedactString(block.ReasoningText.Text),
				Signature: redaction.RedactString(block.ReasoningText.Signature),
			}
		}
		if len(block.RedactedContent) > 0 {
			redactedBlock.RedactedContent = []byte(redaction.RedactString(string(block.RedactedContent)))
		}
		return &openai.ReasoningContentUnion{Value: &openai.ReasoningContent{ReasoningContent: redactedBlock}}
	}

	return rc
}
