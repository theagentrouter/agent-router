// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package forwardproxy

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseNoProxy(t *testing.T) {
	invalid := []string{"10.0.0.0/33", "fd00::/129", "1.2.3.4.5", "::::", "....", "*.corp", "example.com:443"}
	m, ignored := ParseNoProxy(append([]string{".Example.COM", "10.0.0.0/8", "::1"}, invalid...))
	require.Equal(t, invalid, ignored)
	require.True(t, m.Matches("", "api.example.com"))
	require.True(t, m.Matches("10.1.2.3", ""))
	require.True(t, m.Matches("::1", ""))
	require.False(t, m.Matches("", "1.2.3.4.5"))
	require.False(t, m.Matches("192.0.2.1", ""))
}
