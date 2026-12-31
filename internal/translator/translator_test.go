// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStreamOverloadedError(t *testing.T) {
	cause := errors.New("upstream overload")
	err := &StreamOverloadedError{Err: cause}
	require.EqualError(t, err, "upstream overloaded mid-stream: upstream overload")
	require.ErrorIs(t, err, cause)

	require.EqualError(t, &StreamOverloadedError{}, "upstream overloaded mid-stream")
}

func TestStreamResponseError(t *testing.T) {
	cause := errors.New("api_error")
	err := &StreamResponseError{Err: cause}
	require.ErrorIs(t, err, cause)
	require.EqualError(t, err, "upstream failed mid-stream: api_error")
	require.EqualError(t, &StreamResponseError{}, "upstream failed mid-stream")
}

func TestDefaultErrorContract(t *testing.T) {
	tests := []struct {
		status    int
		errorType string
	}{
		{400, "BadRequest"},
		{401, "Unauthorized"},
		{403, "Forbidden"},
		{404, "NotFound"},
		{408, "RequestTimeout"},
		{409, "Conflict"},
		{413, "PayloadTooLarge"},
		{422, "UnprocessableEntity"},
		{429, "RateLimited"},
		{500, "InternalError"},
		{501, "NotImplemented"},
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
