// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package json_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestTokenStreamByteFragments(t *testing.T) {
	// Multi-byte text, escaped quotes, delimiters within strings and a number
	// that looks complete many times before its exponent ends.
	const raw = `{"k":["上海\\\"},","\\","\u0074",-1.25e-30,true,null,{}]}`
	var tokens json.TokenStream
	var kinds strings.Builder
	for i := range len(raw) {
		err := tokens.Feed(raw[i:i+1], func(end int, tok json.Token) error {
			require.GreaterOrEqual(t, end, 0)
			require.LessOrEqual(t, end, 1)
			kinds.WriteByte(byte(tok.Kind()))
			if tok.Kind() == '0' {
				require.Equal(t, "-1.25e-30", tok.String())
			}
			return nil
		})
		require.NoError(t, err)
	}
	require.Equal(t, `{"["""0tn{}]}`, kinds.String())
	require.Zero(t, tokens.StackDepth())
	require.Equal(t, int64(len(raw)), tokens.InputOffset())
	require.True(t, json.ValidStrict([]byte(raw)))
}

func TestTokenStreamRejectsDuplicateAndInvalidValues(t *testing.T) {
	for _, raw := range []string{`{"key":1,"\u006bey":2}`, `{"nested":[{"a":1,"a":2}]}`, `{"k":+1}`, `[falsex]`, `{"k":"\z"}`} {
		var tokens json.TokenStream
		require.Error(t, tokens.Feed(raw, func(int, json.Token) error { return nil }))
		require.False(t, json.ValidStrict([]byte(raw)))
	}
}
