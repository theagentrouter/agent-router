// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func TestIgnoredFieldsDynamicMetadataIsUncapped(t *testing.T) {
	for _, count := range []int{0, 1, ignoredFieldsHeaderLimit, ignoredFieldsHeaderLimit + 1, 200} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			paths := make([]string, count)
			for i := range paths {
				paths[i] = fmt.Sprintf("field.%d", i)
			}
			md := buildIgnoredFieldsDynamicMetadata(paths)
			if count == 0 {
				require.Nil(t, md)
				return
			}
			got := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields[IgnoredFieldsMetadataKey].GetStringValue()
			require.Equal(t, strings.Join(paths, ", "), got)
			require.NotContains(t, got, "more")
		})
	}
}

func BenchmarkIgnoredFieldsDynamicMetadata(b *testing.B) {
	for _, count := range []int{0, 200} {
		paths := make([]string, count)
		for i := range paths {
			paths[i] = fmt.Sprintf("messages[].content[].field_%d", i)
		}
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = buildIgnoredFieldsDynamicMetadata(paths)
			}
		})
	}
}

func TestFormatIgnoredFieldHeader(t *testing.T) {
	tests := []struct {
		name  string
		count int
		want  string
	}{
		{name: "zero", want: ""},
		{name: "one", count: 1, want: "field.0"},
		{name: "many under limit", count: ignoredFieldsHeaderLimit, want: "field.0, field.1, field.2"},
		{name: "cap plus one", count: ignoredFieldsHeaderLimit + 1, want: "field.0, field.1, field.2, and 1 more"},
		{name: "large", count: 200, want: "field.0, field.1, field.2, and 197 more"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			paths := make([]string, test.count)
			for i := range paths {
				paths[i] = fmt.Sprintf("field.%d", i)
			}
			got := formatIgnoredFieldHeader(paths)
			require.Equal(t, test.want, got)
			require.LessOrEqual(t, strings.Count(got, ","), ignoredFieldsHeaderLimit)
		})
	}
}
