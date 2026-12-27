// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package awsbedrock

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestConverseRequest_URLFieldsNotSerialized(t *testing.T) {
	b, err := json.Marshal(ConverseRequest{ModelID: "m", Stream: true})
	require.NoError(t, err)
	require.NotContains(t, string(b), "ModelID")
	require.NotContains(t, string(b), "Stream")
}
