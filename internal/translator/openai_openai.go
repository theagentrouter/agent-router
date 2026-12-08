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
	requestModel internalapi.RequestModel
	// streamingResponseModel stores the actual model from streaming responses
	streamingResponseModel internalapi.ResponseModel
	stream                 bool
	buffered               []byte
	streamExpectedChoices  int
	streamChoiceFinished   map[int64]bool
	streamEventHasData     bool
	streamEventNonMessage  bool
	streamPendingDone      bool
	streamSeenDone         bool
	streamSeenError        bool
	streamHasTrailingData  bool
	streamTrailingLFCount  int
	streamUsesCRLF         bool
	// The path of the chat completions endpoint to be used for the request. It is prefixed with the OpenAI path prefix.
	path string
	// Redaction configuration for debug logging
	debugLogEnabled bool
	enableRedaction bool
	logger          *slog.Logger
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) setStreamRequest(req *openai.ChatCompletionRequest) {
	o.streamExpectedChoices = 0
	if req.Stream {
		o.stream = true
		if req.N != nil && *req.N > 1 {
			o.streamExpectedChoices = *req.N
		}
	}
}

// RequestBody implements [OpenAIChatCompletionTranslator.RequestBody].
func (o *openAIToOpenAITranslatorV1ChatCompletion) RequestBody(original []byte, req *openai.ChatCompletionRequest, forceBodyMutation bool) (
	newHeaders []internalapi.Header, newBody []byte, err error,
) {
	o.setStreamRequest(req)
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

// ResponseHeaders implements [OpenAIChatCompletionTranslator.ResponseHeaders].
func (o *openAIToOpenAITranslatorV1ChatCompletion) ResponseHeaders(map[string]string) (newHeaders []internalapi.Header, err error) {
	// Reset per-response streaming state in case a translator instance is reused across retries.
	o.buffered = nil
	o.streamingResponseModel = ""
	o.streamChoiceFinished = nil
	o.streamEventHasData = false
	o.streamEventNonMessage = false
	o.streamPendingDone = false
	o.streamSeenDone = false
	o.streamSeenError = false
	o.streamHasTrailingData = false
	o.streamTrailingLFCount = 0
	o.streamUsesCRLF = false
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
			newBody = appendStreamDoneSentinel(buf, o.streamTrailingLFCount, o.streamUsesCRLF, o.streamPendingDone)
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
	for {
		var (
			line           []byte
			isUnterminated bool
		)
		if i := bytes.IndexByte(o.buffered, '\n'); i != -1 {
			line = o.buffered[:i]
			o.buffered = o.buffered[i+1:]
		} else if endOfStream && len(o.buffered) > 0 {
			line = o.buffered
			o.buffered = nil
			isUnterminated = true
		} else {
			return
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(line) == 0 {
			// Per the SSE spec, an event is only dispatched on a blank line;
			// promote a pending [DONE] frame to seen only once terminated.
			if o.streamPendingDone {
				o.streamSeenDone = true
				o.streamPendingDone = false
			}
			o.streamEventHasData = false
			o.streamEventNonMessage = false
			continue
		}
		if line[0] == ':' {
			continue
		}
		if _, ok := cutSSEFieldPrefix(line, []byte("id:")); ok {
			if isUnterminated {
				o.streamHasTrailingData = true
			}
			continue
		}
		if _, ok := cutSSEFieldPrefix(line, []byte("retry:")); ok {
			if isUnterminated {
				o.streamHasTrailingData = true
			}
			continue
		}
		if eventName, ok := cutSSEFieldPrefix(line, []byte("event:")); ok {
			trimmedEvent := bytes.TrimSpace(eventName)
			if bytes.Equal(trimmedEvent, []byte("error")) {
				o.streamSeenError = true
			}
			o.streamEventNonMessage = len(trimmedEvent) > 0 && !bytes.Equal(trimmedEvent, []byte("message"))
			if o.streamEventNonMessage {
				o.streamPendingDone = false
			}
			if isUnterminated {
				o.streamHasTrailingData = true
			}
			continue
		}
		data, ok := cutSSEDataPrefix(line)
		if !ok {
			o.streamPendingDone = false
			if isUnterminated {
				o.streamHasTrailingData = true
			}
			continue
		}
		trimmedData := bytes.TrimSpace(data)
		if !o.streamEventHasData && !o.streamEventNonMessage && bytes.Equal(trimmedData, sseDoneMessage) {
			o.streamEventHasData = true
			o.streamPendingDone = true
			continue
		}
		o.streamEventHasData = true
		o.streamPendingDone = false
		if len(trimmedData) == 0 {
			continue
		}
		event := &openai.ChatCompletionResponseChunk{}
		if err := json.Unmarshal(data, event); err != nil {
			if isUnterminated {
				o.streamHasTrailingData = true
			}
			continue
		}
		if len(event.Choices) == 0 && bytes.Contains(data, []byte(`"error"`)) && hasNonNullErrorField(data) {
			o.streamSeenError = true
		}
		for i := range event.Choices {
			if o.streamChoiceFinished == nil {
				o.streamChoiceFinished = make(map[int64]bool, len(event.Choices))
			}
			idx := event.Choices[i].Index
			if event.Choices[i].FinishReason != "" {
				o.streamChoiceFinished[idx] = true
			} else if _, exists := o.streamChoiceFinished[idx]; !exists {
				o.streamChoiceFinished[idx] = false
			}
		}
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
			// Do not mark buffering done; keep scanning to return the latest usage in this batch.
		}
	}
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) updateStreamLineEndings(buf []byte) {
	if bytes.Contains(buf, []byte("\r\n")) {
		o.streamUsesCRLF = true
	}
	for _, b := range buf {
		switch b {
		case '\n':
			if o.streamTrailingLFCount < 2 {
				o.streamTrailingLFCount++
			}
		case '\r':
			// Ignore CR so CRLF ("\r\n\r\n") counts as two line breaks like "\n\n".
		default:
			o.streamTrailingLFCount = 0
		}
	}
}

func (o *openAIToOpenAITranslatorV1ChatCompletion) shouldSynthesizeStreamDone(respHeaders map[string]string) bool {
	if o.streamSeenDone || o.streamSeenError || o.streamHasTrailingData || len(o.streamChoiceFinished) == 0 {
		return false
	}
	if o.streamExpectedChoices > 1 && len(o.streamChoiceFinished) < o.streamExpectedChoices {
		return false
	}
	if enc := strings.TrimSpace(getHeaderIgnoreCase(respHeaders, "content-encoding")); enc != "" && !strings.EqualFold(enc, "identity") {
		// Streaming response headers were already flushed with content-encoding and earlier
		// chunks were forwarded compressed; mutating only the final chunk to uncompressed bytes
		// would corrupt the downstream stream.
		return false
	}
	if ct := strings.TrimSpace(getHeaderIgnoreCase(respHeaders, contentTypeHeaderName)); ct != "" {
		mediaType, _, _ := strings.Cut(ct, ";")
		if !strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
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

func appendStreamDoneSentinel(buf []byte, trailingLFCount int, useCRLF bool, pendingDone bool) []byte {
	eol := "\n"
	if useCRLF {
		eol = "\r\n"
	}
	var sep string
	switch trailingLFCount {
	case 0:
		sep = eol + eol
	case 1:
		sep = eol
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
	doneFrame := "data: [DONE]" + eol + eol
	out := make([]byte, 0, len(buf)+len(sep)+len(doneFrame))
	out = append(out, buf...)
	out = append(out, sep...)
	out = append(out, doneFrame...)
	return out
}

func hasNonNullErrorField(data []byte) bool {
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
