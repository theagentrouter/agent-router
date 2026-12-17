// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"fmt"
	"io"
	"mime"
	"net/url"
	"path"
	"strconv"

	"github.com/envoyproxy/ai-gateway/internal/apischema/gcp"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// gcpDecisionsPath is the Decisions method path. The GCP auth handler prefixes it with
// /v1/projects/{project}/locations/{region}; Decisions is served only on the global, us,
// and eu locations.
const gcpDecisionsPath = "decisions"

// OpenAI Decisions question, answer, and content part types.
const (
	openAIDecisionTypePredicate = "predicate"
	openAIDecisionTypeChoice    = "choice"
	openAIDecisionTypeScore     = "score"
	openAIDecisionTypeRefusal   = "refusal"
	openAIDecisionPartText      = "input_text"
	openAIDecisionPartImage     = "input_image"
	openAIDecisionPartJSON      = "input_json"
)

// NewDecisionsOpenAIToGCPVertexAITranslator creates a translator from the OpenAI
// Decisions API to the Vertex AI Decisions API.
func NewDecisionsOpenAIToGCPVertexAITranslator(modelNameOverride internalapi.ModelNameOverride) OpenAIDecisionsTranslator {
	return &openAIToGCPVertexAITranslatorV1Decisions{modelNameOverride: modelNameOverride}
}

// openAIToGCPVertexAITranslatorV1Decisions translates OpenAI /v1/decisions to the
// Vertex AI Decisions API.
//
// OpenAI sends questions as an ordered array and answers them in an array
// matched by name; Vertex AI keys both questions and answers by question key.
// The translator keeps the question order from the request so it can rebuild
// the OpenAI answer array, the original choice values (strings or booleans),
// and the score level labels.
//
// https://developers.openai.com/api/reference/resources/decisions/methods/create
// https://docs.cloud.google.com/gemini/platform/models/capabilities/decisions/developer-guide
type openAIToGCPVertexAITranslatorV1Decisions struct {
	modelNameOverride internalapi.ModelNameOverride
	requestModel      internalapi.RequestModel
	questions         []vertexDecisionQuestion
}

// vertexDecisionQuestion records how one OpenAI question was sent to Vertex AI.
type vertexDecisionQuestion struct {
	// name is the OpenAI question name, empty when the caller did not set one.
	name string
	// key is the Vertex AI question key: name, or a generated key for an unnamed question.
	key string
	// openAIType is the OpenAI question type the answer is translated back to.
	openAIType string
	// choiceKeys are the Vertex AI option IDs of a choice question, in request order.
	choiceKeys []string
	// choiceValues are the original OpenAI choice values, index-aligned with choiceKeys.
	choiceValues []json.RawMessage
	// levelLabels are the OpenAI score level labels, indexed like the Vertex AI levels.
	levelLabels []string
}

// openAIDecisionInputItem is one item of an OpenAI Decisions input array.
type openAIDecisionInputItem struct {
	Type    string          `json:"type,omitempty"`
	Role    string          `json:"role,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`
}

// openAIDecisionContentPart is an input_text, input_image, or input_json part.
type openAIDecisionContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL string          `json:"image_url,omitempty"`
	Detail   string          `json:"detail,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// RequestBody implements [OpenAIDecisionsTranslator.RequestBody].
func (o *openAIToGCPVertexAITranslatorV1Decisions) RequestBody(_ []byte, req *openai.DecisionRequest, _ bool) (
	newHeaders []internalapi.Header, newBody []byte, err error,
) {
	o.requestModel = req.Model
	if o.modelNameOverride != "" {
		o.requestModel = o.modelNameOverride
	}

	input, err := openAIDecisionInputToVertex(req.Input)
	if err != nil {
		return nil, nil, err
	}
	questions, err := o.openAIDecisionQuestionsToVertex(req.Questions)
	if err != nil {
		return nil, nil, err
	}

	newBody, err = json.Marshal(gcp.DecisionRequest{Model: o.requestModel, Input: input, Questions: questions})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal Vertex AI decision request: %w", err)
	}
	newHeaders = []internalapi.Header{
		{pathHeaderName, gcpDecisionsPath},
		{contentLengthHeaderName, strconv.Itoa(len(newBody))},
	}
	return
}

// openAIDecisionInputToVertex converts the OpenAI input, a string or an array of user
// messages, to the Vertex AI input, a string or an array of content blocks. Vertex AI
// input has no roles, so only user messages are accepted.
func openAIDecisionInputToVertex(input json.RawMessage) (json.RawMessage, error) {
	var text string
	if err := json.Unmarshal(input, &text); err == nil {
		return input, nil
	}
	var items []openAIDecisionInputItem
	if err := json.Unmarshal(input, &items); err != nil {
		return nil, fmt.Errorf("%w: decision input must be a string or an array of messages", internalapi.ErrInvalidRequestBody)
	}
	var blocks []gcp.DecisionContent
	for i, item := range items {
		if (item.Type != "" && item.Type != "message") || item.Role != "user" {
			return nil, fmt.Errorf("%w: input[%d]: GCP Vertex AI Decisions accepts only user messages, got type %q role %q",
				internalapi.ErrInvalidRequestBody, i, item.Type, item.Role)
		}
		itemBlocks, err := openAIDecisionContentToVertex(item.Content, true)
		if err != nil {
			return nil, fmt.Errorf("input[%d]: %w", i, err)
		}
		blocks = append(blocks, itemBlocks...)
	}
	return json.Marshal(blocks)
}

// openAIDecisionContentToVertex converts message content or question instructions, a
// string or an array of parts, to Vertex AI content blocks. Vertex AI question
// instructions accept text only, so images are rejected when allowMedia is false.
// input_json data is serialized into a text block, as the Vertex AI guide describes for
// structured input.
func openAIDecisionContentToVertex(content json.RawMessage, allowMedia bool) ([]gcp.DecisionContent, error) {
	var text string
	if err := json.Unmarshal(content, &text); err == nil {
		return []gcp.DecisionContent{{Type: gcp.DecisionContentTypeText, Text: text}}, nil
	}
	var parts []openAIDecisionContentPart
	if err := json.Unmarshal(content, &parts); err != nil {
		return nil, fmt.Errorf("%w: content must be a string or an array of parts", internalapi.ErrInvalidRequestBody)
	}
	blocks := make([]gcp.DecisionContent, 0, len(parts))
	for _, part := range parts {
		switch {
		case part.Type == openAIDecisionPartText:
			blocks = append(blocks, gcp.DecisionContent{Type: gcp.DecisionContentTypeText, Text: part.Text})
		case part.Type == openAIDecisionPartJSON && allowMedia:
			blocks = append(blocks, gcp.DecisionContent{Type: gcp.DecisionContentTypeText, Text: string(part.Data)})
		case part.Type == openAIDecisionPartImage && allowMedia:
			block, err := openAIDecisionImageToVertex(part.ImageURL, part.Detail)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		default:
			return nil, fmt.Errorf("%w: content part type %q is not supported here by GCP Vertex AI Decisions",
				internalapi.ErrInvalidRequestBody, part.Type)
		}
	}
	return blocks, nil
}

// openAIDecisionImageToVertex converts an image_url, a base64 data URL or an HTTP(S)
// URL, to a Vertex AI image block. Vertex AI requires mime_type on every media block;
// for URLs it is taken from the file extension and defaults to JPEG, as the Gemini
// chat translator does. detail becomes the block's resolution.
func openAIDecisionImageToVertex(imageURL, detail string) (gcp.DecisionContent, error) {
	resolution, err := openAIDecisionDetailToVertexResolution(detail)
	if err != nil {
		return gcp.DecisionContent{}, err
	}
	parsed, err := url.Parse(imageURL)
	if err != nil || imageURL == "" {
		return gcp.DecisionContent{}, fmt.Errorf("%w: invalid image_url", internalapi.ErrInvalidRequestBody)
	}
	if parsed.Scheme == "data" {
		matches := regDataURI.FindStringSubmatch(imageURL)
		if len(matches) != 3 || matches[1] == "" || matches[2] == "" {
			return gcp.DecisionContent{}, fmt.Errorf("%w: image data URL must be data:<mime type>;base64,<data>", internalapi.ErrInvalidRequestBody)
		}
		return gcp.DecisionContent{Type: gcp.DecisionContentTypeImage, Data: imageURL[len(matches[0]):], MimeType: matches[1], Resolution: resolution}, nil
	}
	mimeType := mimeTypeImageJPEG
	if mt := mime.TypeByExtension(path.Ext(parsed.Path)); mt != "" {
		mimeType = mt
	}
	return gcp.DecisionContent{Type: gcp.DecisionContentTypeImage, URI: imageURL, MimeType: mimeType, Resolution: resolution}, nil
}

// openAIDecisionDetailToVertexResolution maps the OpenAI image detail to the Vertex AI
// image resolution. auto, the OpenAI default, leaves the resolution unset so Vertex AI
// applies its default. original, which asks OpenAI not to downscale the image, maps to
// the highest Vertex AI resolution.
func openAIDecisionDetailToVertexResolution(detail string) (string, error) {
	switch detail {
	case "", "auto":
		return "", nil
	case "low":
		return gcp.MediaResolutionLow, nil
	case "high":
		return gcp.MediaResolutionHigh, nil
	case "original":
		return gcp.MediaResolutionUltraHigh, nil
	default:
		return "", fmt.Errorf("%w: unsupported image detail %q (supported: low, high, auto, original)", internalapi.ErrInvalidRequestBody, detail)
	}
}

// openAIDecisionQuestionsToVertex converts the OpenAI question array to the Vertex AI
// question map and records each question's translation state for the response.
// Unnamed questions get the key question_<index>, made unique against the named ones.
func (o *openAIToGCPVertexAITranslatorV1Decisions) openAIDecisionQuestionsToVertex(questions []openai.DecisionQuestion) (map[string]gcp.DecisionQuestion, error) {
	names := make(map[string]struct{}, len(questions))
	for _, q := range questions {
		if q.Name == "" {
			continue
		}
		if _, dup := names[q.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate question name %q", internalapi.ErrInvalidRequestBody, q.Name)
		}
		names[q.Name] = struct{}{}
	}

	vertexQuestions := make(map[string]gcp.DecisionQuestion, len(questions))
	o.questions = make([]vertexDecisionQuestion, 0, len(questions))
	for i, q := range questions {
		state := vertexDecisionQuestion{name: q.Name, key: q.Name, openAIType: q.Type}
		if state.key == "" {
			state.key = "question_" + strconv.Itoa(i)
			for _, taken := names[state.key]; taken; _, taken = names[state.key] {
				state.key += "_"
			}
			names[state.key] = struct{}{}
		}

		instructions, err := openAIDecisionContentToVertex(q.Instructions, false)
		if err != nil {
			return nil, fmt.Errorf("question %q instructions: %w", state.key, err)
		}
		var instructionsJSON []byte
		if len(instructions) == 1 {
			// A single text block is sent as a plain string, the form the Vertex AI guide uses.
			instructionsJSON, err = json.Marshal(instructions[0].Text)
		} else {
			instructionsJSON, err = json.Marshal(instructions)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to marshal instructions: %w", err)
		}

		vq := gcp.DecisionQuestion{Instructions: instructionsJSON}
		switch q.Type {
		case openAIDecisionTypePredicate:
			vq.Type = gcp.DecisionTypeNoul
		case openAIDecisionTypeChoice:
			vq.Type = gcp.DecisionTypeChoice
			vq.Criteria, err = state.choiceCriteria(q.Choices)
		case openAIDecisionTypeScore:
			vq.Type = gcp.DecisionTypeScore
			vq.Criteria, err = state.scoreCriteria(q.Levels)
		default:
			return nil, fmt.Errorf("%w: question %q has unsupported type %q", internalapi.ErrInvalidRequestBody, state.key, q.Type)
		}
		if err != nil {
			return nil, err
		}
		vertexQuestions[state.key] = vq
		o.questions = append(o.questions, state)
	}
	return vertexQuestions, nil
}

// choiceCriteria builds the Vertex AI choice criteria, an object of option ID to
// description. A string value is used as the option ID as is; a boolean value becomes
// "true" or "false". Vertex AI requires a description, so an option without one is
// described by its option ID.
func (s *vertexDecisionQuestion) choiceCriteria(choices []openai.DecisionChoiceOption) (json.RawMessage, error) {
	criteria := make(map[string]string, len(choices))
	for _, c := range choices {
		var key string
		var b bool
		if err := json.Unmarshal(c.Value, &key); err != nil {
			if err := json.Unmarshal(c.Value, &b); err != nil {
				return nil, fmt.Errorf("%w: question %q: choice value must be a string or a boolean", internalapi.ErrInvalidRequestBody, s.key)
			}
			key = strconv.FormatBool(b)
		}
		if _, dup := criteria[key]; dup {
			return nil, fmt.Errorf("%w: question %q: duplicate choice value %q", internalapi.ErrInvalidRequestBody, s.key, key)
		}
		description := c.Description
		if description == "" {
			description = key
		}
		criteria[key] = description
		s.choiceKeys = append(s.choiceKeys, key)
		s.choiceValues = append(s.choiceValues, c.Value)
	}
	return json.Marshal(criteria)
}

// scoreCriteria builds the Vertex AI score criteria, an ordered array of level
// descriptions. Each level is sent as "<label>: <description>", or as the label alone
// when it has no description.
func (s *vertexDecisionQuestion) scoreCriteria(levels []openai.DecisionScoreLevel) (json.RawMessage, error) {
	criteria := make([]string, len(levels))
	s.levelLabels = make([]string, len(levels))
	for i, l := range levels {
		criteria[i] = l.Label
		if l.Description != "" {
			criteria[i] = l.Label + ": " + l.Description
		}
		s.levelLabels[i] = l.Label
	}
	return json.Marshal(criteria)
}

// ResponseHeaders implements [OpenAIDecisionsTranslator.ResponseHeaders].
func (*openAIToGCPVertexAITranslatorV1Decisions) ResponseHeaders(map[string]string) ([]internalapi.Header, error) {
	return nil, nil
}

// ResponseBody implements [OpenAIDecisionsTranslator.ResponseBody]. It rebuilds the
// OpenAI answer array in request question order. A question without an answer, which
// is every question when input safety filtering blocked the request, becomes a refusal
// answer. The Vertex AI response has no model field, so the request model is reported.
func (o *openAIToGCPVertexAITranslatorV1Decisions) ResponseBody(_ map[string]string, body io.Reader, _ bool, span tracingapi.DecisionsSpan) (
	newHeaders []internalapi.Header, newBody []byte, tokenUsage metrics.TokenUsage, responseModel internalapi.ResponseModel, err error,
) {
	var vertexResp gcp.DecisionResponse
	if err = json.NewDecoder(body).Decode(&vertexResp); err != nil {
		return nil, nil, tokenUsage, o.requestModel, fmt.Errorf("failed to unmarshal Vertex AI decision response: %w", err)
	}

	resp := openai.DecisionResponse{Answers: make([]openai.DecisionAnswer, 0, len(o.questions)), Model: o.requestModel}
	for i := range o.questions {
		var answer openai.DecisionAnswer
		answer, err = o.questions[i].openAIAnswer(vertexResp.Answers)
		if err != nil {
			return nil, nil, tokenUsage, o.requestModel, err
		}
		resp.Answers = append(resp.Answers, answer)
	}
	if u := vertexResp.Usage; u != nil {
		resp.Usage = &openai.ResponseUsage{
			InputTokens:        u.TotalInputTokens,
			InputTokensDetails: openai.ResponseUsageInputTokensDetails{CachedTokens: u.TotalCachedTokens},
			OutputTokens:       u.TotalOutputTokens,
			TotalTokens:        u.TotalTokens,
		}
		tokenUsage.SetInputTokens(uint32(u.TotalInputTokens))        // #nosec G115
		tokenUsage.SetCachedInputTokens(uint32(u.TotalCachedTokens)) // #nosec G115
		tokenUsage.SetOutputTokens(uint32(u.TotalOutputTokens))      // #nosec G115
		tokenUsage.SetTotalTokens(uint32(u.TotalTokens))             // #nosec G115
	}

	newBody, err = json.Marshal(resp)
	if err != nil {
		return nil, nil, tokenUsage, o.requestModel, fmt.Errorf("failed to marshal OpenAI decision response: %w", err)
	}
	if span != nil {
		span.RecordResponse(&resp)
	}
	newHeaders = []internalapi.Header{{contentLengthHeaderName, strconv.Itoa(len(newBody))}}
	return newHeaders, newBody, tokenUsage, o.requestModel, nil
}

// openAIAnswer translates the Vertex AI answer of one question to an OpenAI answer.
func (s *vertexDecisionQuestion) openAIAnswer(answers map[string]gcp.DecisionAnswer) (openai.DecisionAnswer, error) {
	answer := openai.DecisionAnswer{Name: s.name}
	va, ok := answers[s.key]
	if !ok {
		answer.Type = openAIDecisionTypeRefusal
		return answer, nil
	}
	answer.Type = s.openAIType
	switch {
	case s.openAIType == openAIDecisionTypePredicate && va.Type == gcp.DecisionTypeNoul:
		answer.Probability = va.Noul
	case s.openAIType == openAIDecisionTypeChoice && va.Type == gcp.DecisionTypeChoice:
		answer.Confidence = va.Confidence
		for i, key := range s.choiceKeys {
			if key == va.Choice {
				answer.Choice = s.choiceValues[i]
			}
			answer.Probabilities = append(answer.Probabilities, openai.DecisionProbability{
				Value: s.choiceValues[i], Probability: va.Probabilities[key],
			})
		}
		if answer.Choice == nil {
			return answer, fmt.Errorf("vertex AI answer %q chose unknown option %q", s.key, va.Choice)
		}
	case s.openAIType == openAIDecisionTypeScore && va.Type == gcp.DecisionTypeScore:
		answer.Score = va.Score
		answer.Confidence = va.Confidence
		for i, label := range s.levelLabels {
			answer.Probabilities = append(answer.Probabilities, openai.DecisionProbability{
				Value: json.RawMessage(strconv.Itoa(i)), Label: label, Probability: va.Probabilities[strconv.Itoa(i)],
			})
		}
	default:
		return answer, fmt.Errorf("vertex AI answer %q has type %q, want the answer to a %s question",
			s.key, va.Type, s.openAIType)
	}
	return answer, nil
}

// ResponseError implements [OpenAIDecisionsTranslator.ResponseError].
func (*openAIToGCPVertexAITranslatorV1Decisions) ResponseError(respHeaders map[string]string, body io.Reader) ([]internalapi.Header, []byte, error) {
	return convertGCPVertexAIErrorToOpenAI(respHeaders, body)
}
