// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mcpproxy

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestValidateModernResponseStringID(t *testing.T) {
	for _, tc := range []struct {
		name      string
		id        string
		response  string
		wantError bool
	}{
		{name: "unicode escape", id: "abc", response: `"\u0061bc"`},
		{name: "escaped slash", id: "a/b", response: `"a\/b"`},
		{name: "HTML escape", id: "<value>", response: `"\u003cvalue\u003e"`},
		{name: "different string", id: "abc", response: `"abd"`, wantError: true},
		{name: "numeric type", id: "123", response: `123`, wantError: true},
		{name: "null", id: "abc", response: `null`, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateModernJSONRPCResponse(&jsonrpc.Request{ID: mustID(tc.id)}, map[string]json.RawMessage{
				"id": json.RawMessage(tc.response), "result": json.RawMessage(`{}`),
			})
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
