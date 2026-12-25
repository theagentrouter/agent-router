// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

// canonicalizeErrorResponse converts a translated upstream error into the
// canonical OpenAI-compatible envelope and aligns the downstream HTTP status,
// content type, and content length with that body.
func canonicalizeErrorResponse(
	status int,
	rawBody, translatedBody []byte,
	headers []internalapi.Header,
	classifier translator.ErrorContractClassifier,
) ([]internalapi.Header, []byte, error) {
	contract := translator.DefaultErrorContract(status)
	if classifier != nil {
		classified := classifier.ClassifyError(status, rawBody)
		if classified.Status >= 200 && classified.Status <= 599 {
			contract.Status = classified.Status
		}
		if classified.Type != "" {
			contract.Type = classified.Type
		}
		if classified.Message != "" {
			contract.Message = classified.Message
		}
	}
	if contract.Message == "" {
		contract.Message = canonicalErrorMessage(translatedBody, rawBody, status)
	}

	statusCode := strconv.Itoa(contract.Status)
	payload, err := marshalCanonicalError(contract.Type, contract.Status, contract.Message)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal canonical error: %w", err)
	}
	headers = upsertCanonicalHeader(headers, ":status", statusCode)
	headers = upsertCanonicalHeader(headers, "content-type", "application/json")
	headers = upsertCanonicalHeader(headers, "content-length", strconv.Itoa(len(payload)))
	return headers, payload, nil
}

func marshalCanonicalError(errorType string, statusCode int, message string) ([]byte, error) {
	code := strconv.Itoa(statusCode)
	return json.Marshal(openai.Error{
		Type: "error",
		Error: openai.ErrorType{
			Type:    errorType,
			Code:    &code,
			Message: message,
		},
	})
}

func canonicalErrorMessage(translatedBody, rawBody []byte, status int) string {
	for _, body := range [][]byte{translatedBody, rawBody} {
		if len(body) == 0 {
			continue
		}
		var envelope openai.Error
		if err := json.Unmarshal(body, &envelope); err == nil && envelope.Error.Message != "" {
			return envelope.Error.Message
		}
		var generic struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(body, &generic); err == nil && generic.Message != "" {
			return generic.Message
		}
		// Valid JSON without a message is not plain error text; try the next
		// body before using the status-based fallback.
		var document any
		if err := json.Unmarshal(body, &document); err == nil {
			continue
		}
		if message := strings.TrimSpace(string(body)); message != "" {
			return message
		}
	}
	return fmt.Sprintf("upstream request failed with status %d", status)
}

func upsertCanonicalHeader(headers []internalapi.Header, key, value string) []internalapi.Header {
	updated := make([]internalapi.Header, 0, len(headers)+1)
	for _, header := range headers {
		if !strings.EqualFold(header.Key(), key) {
			updated = append(updated, header)
		}
	}
	return append(updated, internalapi.Header{key, value})
}

func canonicalStatusCode(headers []internalapi.Header, fallback int) int {
	for _, header := range headers {
		if strings.EqualFold(header.Key(), ":status") {
			if status, err := strconv.Atoi(header.Value()); err == nil {
				return status
			}
		}
	}
	return fallback
}
