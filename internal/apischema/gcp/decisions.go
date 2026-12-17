// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package gcp

import "github.com/envoyproxy/ai-gateway/internal/json"

// Vertex AI Decisions question and answer types.
const (
	DecisionTypeNoul   = "noul"
	DecisionTypeChoice = "choice"
	DecisionTypeScore  = "score"
)

// Vertex AI Decisions input content block types.
const (
	DecisionContentTypeText     = "text"
	DecisionContentTypeImage    = "image"
	DecisionContentTypeAudio    = "audio"
	DecisionContentTypeVideo    = "video"
	DecisionContentTypeDocument = "document"
)

// DecisionRequest is the request body of the Vertex AI Decisions API
// (POST /v1/projects/{project}/locations/{location}/decisions).
// Input is raw because it is either a string or an array of [DecisionContent] blocks.
// Docs: https://docs.cloud.google.com/gemini/platform/models/capabilities/decisions/developer-guide
// SDK: https://github.com/googleapis/go-genai/blob/v1.83.0/interactions/models/decisions/createdecisionrequest.go
type DecisionRequest struct {
	Model     string                      `json:"model"`
	Input     json.RawMessage             `json:"input"`
	Questions map[string]DecisionQuestion `json:"questions"`
}

// DecisionQuestion is a noul, choice, or score question. Instructions is raw
// because it is either a string or an array of text [DecisionContent] blocks.
// Criteria is raw because its shape depends on Type: an object with
// true_description and false_description for noul (optional), an object of
// option ID to description for choice, and an ordered array of level
// descriptions for score.
// SDK: https://github.com/googleapis/go-genai/blob/v1.83.0/interactions/models/decisions/choicequestion.go
type DecisionQuestion struct {
	Type         string          `json:"type"`
	Instructions json.RawMessage `json:"instructions"`
	Criteria     json.RawMessage `json:"criteria,omitempty"`
}

// DecisionContent is one input or instruction content block. Media blocks
// (image, audio, video, document) need MimeType and either base64 Data or a URI.
// Resolution applies to image blocks only.
// SDK: https://github.com/googleapis/go-genai/blob/v1.83.0/interactions/models/interactions/imagecontent.go
type DecisionContent struct {
	Type       string `json:"type"`
	Text       string `json:"text,omitempty"`
	Data       string `json:"data,omitempty"`
	URI        string `json:"uri,omitempty"`
	MimeType   string `json:"mime_type,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// Vertex AI image resolutions.
// SDK: https://github.com/googleapis/go-genai/blob/v1.83.0/interactions/models/interactions/mediaresolution.go
const (
	MediaResolutionLow       = "low"
	MediaResolutionHigh      = "high"
	MediaResolutionUltraHigh = "ultra_high"
)

// DecisionResponse is the response body of the Vertex AI Decisions API.
// Answers is keyed by the question key of the request. A request blocked by
// input safety filtering returns no answers and sets PromptFeedback.
// SDK: https://github.com/googleapis/go-genai/blob/v1.83.0/interactions/models/decisions/createdecisionresponse.go
type DecisionResponse struct {
	Answers        map[string]DecisionAnswer `json:"answers,omitempty"`
	PromptFeedback *DecisionPromptFeedback   `json:"prompt_feedback,omitempty"`
	Usage          *DecisionUsage            `json:"usage,omitempty"`
}

// DecisionAnswer is a noul, choice, or score answer. Noul is the probability
// of yes. Choice is the most probable option ID. Score is the expected value
// over the 0-based level indices. Probabilities is keyed by option ID for
// choice and by level index for score.
// SDK: https://github.com/googleapis/go-genai/blob/v1.83.0/interactions/models/decisions/scoreanswer.go
type DecisionAnswer struct {
	Type          string             `json:"type"`
	Noul          *float64           `json:"noul,omitempty"`
	Choice        string             `json:"choice,omitempty"`
	Score         *float64           `json:"score,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Legend        map[string]string  `json:"legend,omitempty"`
	Confidence    *float64           `json:"confidence,omitempty"`
}

// DecisionPromptFeedback explains why input safety filtering blocked a request.
// SDK: https://github.com/googleapis/go-genai/blob/v1.83.0/interactions/models/decisions/promptfeedback.go
type DecisionPromptFeedback struct {
	BlockReason        string `json:"block_reason,omitempty"`
	BlockReasonMessage string `json:"block_reason_message,omitempty"`
}

// DecisionUsage is the token usage of a Decisions request. Output tokens are always 0.
// SDK: https://github.com/googleapis/go-genai/blob/v1.83.0/interactions/models/interactions/usage.go
type DecisionUsage struct {
	TotalInputTokens  int64 `json:"total_input_tokens,omitempty"`
	TotalCachedTokens int64 `json:"total_cached_tokens,omitempty"`
	TotalOutputTokens int64 `json:"total_output_tokens,omitempty"`
	TotalTokens       int64 `json:"total_tokens,omitempty"`
}
