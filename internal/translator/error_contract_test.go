// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultErrorContract(t *testing.T) {
	tests := []struct {
		status    int
		errorType string
	}{
		{400, "BadRequest"},
		{401, "Unauthorized"},
		{403, "Forbidden"},
		{404, "NotFound"},
		{413, "PayloadTooLarge"},
		{422, "UnprocessableEntity"},
		{429, "RateLimited"},
		{500, "InternalError"},
		{502, "BadGateway"},
		{503, "ServiceUnavailable"},
		{504, "GatewayTimeout"},
		{599, "UpstreamError"},
	}
	for _, test := range tests {
		contract := DefaultErrorContract(test.status)
		require.Equal(t, test.status, contract.Status)
		require.Equal(t, test.errorType, contract.Type)
	}
}

func TestOpenAIChatCompletionClassifyError(t *testing.T) {
	tr := &openAIToOpenAITranslatorV1ChatCompletion{}
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantType   string
		wantMsg    string
	}{
		{
			name:       "invalid request type uses bad request",
			status:     500,
			body:       `{"error":{"type":"invalid_request_error","message":"bad request"}}`,
			wantStatus: 400,
			wantType:   "BadRequest",
			wantMsg:    "bad request",
		},
		{
			name:       "invalid request code wins over provider type",
			status:     400,
			body:       `{"error":{"type":"invalid_request_error","code":"extra_forbidden","message":"bad field"}}`,
			wantStatus: 422,
			wantType:   "UnprocessableEntity",
			wantMsg:    "bad field",
		},
		{
			name:       "authentication",
			status:     500,
			body:       `{"error":{"type":"authentication_error","code":"invalid_api_key","message":"bad key"}}`,
			wantStatus: 401,
			wantType:   "Unauthorized",
			wantMsg:    "bad key",
		},
		{
			name:       "model not found code overrides invalid request type",
			status:     400,
			body:       `{"error":{"type":"invalid_request_error","code":"model_not_found","message":"missing model"}}`,
			wantStatus: 404,
			wantType:   "NotFound",
			wantMsg:    "missing model",
		},
		{
			name:       "rate limit type",
			status:     500,
			body:       `{"error":{"type":"rate_limit_error","message":"slow down"}}`,
			wantStatus: 429,
			wantType:   "RateLimited",
			wantMsg:    "slow down",
		},
		{
			name:       "overload code",
			status:     500,
			body:       `{"error":{"type":"server_error","code":"overloaded","message":"busy"}}`,
			wantStatus: 503,
			wantType:   "ServiceUnavailable",
			wantMsg:    "busy",
		},
		{
			name:       "unknown JSON retains status default",
			status:     502,
			body:       `{"error":{"type":"vendor_error","message":"vendor failed"}}`,
			wantStatus: 502,
			wantType:   "BadGateway",
			wantMsg:    "vendor failed",
		},
		{
			name:       "non JSON retains status default",
			status:     503,
			body:       `not json`,
			wantStatus: 503,
			wantType:   "ServiceUnavailable",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			contract := tr.ClassifyError(test.status, []byte(test.body))
			require.Equal(t, test.wantStatus, contract.Status)
			require.Equal(t, test.wantType, contract.Type)
			require.Equal(t, test.wantMsg, contract.Message)
		})
	}
}
