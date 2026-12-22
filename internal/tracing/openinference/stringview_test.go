// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package openinference

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func TestStringView(t *testing.T) {
	require.Empty(t, StringView(nil))
	require.Empty(t, StringView([]byte{}))
	b := []byte("hello")
	s := StringView(b)
	require.Equal(t, "hello", s)
	// StringView aliases the slice's backing array without copying. Verify the
	// data pointers are identical rather than mutating b while s is live, which
	// would violate Go's unsafe.String contract.
	require.Same(t, unsafe.SliceData(b), unsafe.StringData(s))
}
