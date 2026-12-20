// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

const (
	IgnoredFieldsHeader      = "x-ai-eg-ignored-fields"
	ignoredFieldsHeaderLimit = 3
	// IgnoredFieldsMetadataKey holds every ignored path, uncapped, for the access log.
	IgnoredFieldsMetadataKey = "ignored_fields"
)

// buildIgnoredFieldsDynamicMetadata always sets the key while coverage is on, so a retry replaces an earlier attempt's value.
func buildIgnoredFieldsDynamicMetadata(paths []string) *structpb.Struct {
	if FieldCoverage == internalapi.FieldCoverageOff {
		return nil
	}
	return &structpb.Struct{Fields: map[string]*structpb.Value{
		internalapi.AIGatewayFilterMetadataNamespace: structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{
			IgnoredFieldsMetadataKey: structpb.NewStringValue(strings.Join(paths, ", ")),
		}}),
	}}
}

func formatIgnoredFieldHeader(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	if len(paths) <= ignoredFieldsHeaderLimit {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(paths[:ignoredFieldsHeaderLimit], ", "), len(paths)-ignoredFieldsHeaderLimit)
}
