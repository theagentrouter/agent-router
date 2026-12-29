// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package json // nolint: revive

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMarshalSorted(t *testing.T) {
	input := map[string]any{
		"z": 9,
		"a": 2,
		"m": map[string]any{"y": 2, "x": 1},
		"d": 4,
		"b": 1,
		"c": 3,
	}
	const want = `{"a":2,"b":1,"c":3,"d":4,"m":{"x":1,"y":2},"z":9}`
	for range 50 {
		out, err := MarshalSorted(input)
		require.NoError(t, err)
		require.Equal(t, want, string(out)) //nolint:testifylint // Exact JSON key order matters for determinism.
	}

	raw := RawMessage(`{"z":1,"a":2,"m":{"d":4,"b":3}}`)
	out, err := MarshalSorted(raw)
	require.NoError(t, err)
	require.Equal(t, string(raw), string(out))

	roundTrip, err := Marshal(input)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, Unmarshal(roundTrip, &decoded))
	require.Len(t, decoded, len(input))
}
