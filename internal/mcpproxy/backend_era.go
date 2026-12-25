// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"errors"
	"net/http"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// A discovery failure can suggest trying the legacy handshake, but cannot
// prove that initialize will succeed. A modern error likewise says nothing
// about support for legacy clients on a dual-era endpoint.
type discoveryEvidence uint8

const (
	discoveryInconclusive discoveryEvidence = iota
	discoveryLegacyRejection
	discoveryModernError
)

// classifyDiscoveryFailure is specific to server/discover. A tools/call
// error must never trigger a retry under another protocol.
func classifyDiscoveryFailure(err error) discoveryEvidence {
	var status int
	var raw json.RawMessage
	var rpcErr *backendJSONRPCError
	var statusErr *backendStatusError
	switch {
	case errors.As(err, &rpcErr):
		// HTTP 4xx responses with JSON-RPC bodies retain their HTTP status.
		// In particular, an authentication failure can carry an ordinary
		// application error code without saying anything about the protocol.
		status, raw = rpcErr.status, rpcErr.raw
	case errors.As(err, &statusErr):
		status = statusErr.status
		var body struct {
			Error json.RawMessage `json:"error"`
		}
		_ = json.Unmarshal(statusErr.body, &body)
		raw = body.Error
	default:
		return discoveryInconclusive
	}
	switch status {
	case 0, http.StatusOK, http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed:
		// A JSON-RPC error from a successful HTTP exchange has status zero.
	default:
		return discoveryInconclusive
	}
	switch jsonRPCErrorCode(raw) {
	case errCodeHeaderMismatch, errCodeMissingRequiredCapability, errCodeUnsupportedProtocolVersion:
		return discoveryModernError
	default:
		return discoveryLegacyRejection
	}
}
