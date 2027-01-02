// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"github.com/google/cel-go/cel"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/envoyproxy/ai-gateway/internal/bodymutator"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// conditionalMutator holds one conditional mutation of a backend: its compiled CEL program
// and the mutators for its header and body mutations. It is created per backend in
// [upstreamProcessor.SetBackend] and evaluated per upstream attempt.
type conditionalMutator struct {
	name           string
	prog           cel.Program
	headerMutation *filterapi.HTTPHeaderMutation
	bodyMutator    *bodymutator.BodyMutator
}

// newConditionalMutators creates the conditional mutators for a backend from its runtime
// configuration, keeping the list order. Returns nil when the backend has no conditional
// mutation.
func newConditionalMutators(configured []filterapi.RuntimeConditionalMutation, originalBody []byte) []*conditionalMutator {
	if len(configured) == 0 {
		return nil
	}
	mutators := make([]*conditionalMutator, 0, len(configured))
	for _, cm := range configured {
		mutators = append(mutators, &conditionalMutator{
			name:           cm.Name,
			prog:           cm.CELProg,
			headerMutation: cm.HeaderMutation,
			bodyMutator:    bodymutator.NewBodyMutator(cm.BodyMutation, originalBody),
		})
	}
	return mutators
}

// conditionalMutationsMetadataKey is the key under internalapi.AIGatewayFilterMetadataNamespace
// that holds the names of the conditional mutations that applied to the current attempt.
const conditionalMutationsMetadataKey = "conditional_mutations"

// buildConditionalMutationsDynamicMetadata records the names of the fired conditional
// mutations in the dynamic metadata, usable in access logs. The list is empty when no
// condition fired, which is still written so that a retry that stops applying a mutation
// overwrites the value recorded for the previous attempt.
func buildConditionalMutationsDynamicMetadata(fired []*conditionalMutator) *structpb.Struct {
	values := make([]*structpb.Value, 0, len(fired))
	for _, cm := range fired {
		values = append(values, structpb.NewStringValue(cm.name))
	}
	return &structpb.Struct{
		Fields: map[string]*structpb.Value{
			internalapi.AIGatewayFilterMetadataNamespace: {
				Kind: &structpb.Value_StructValue{
					StructValue: &structpb.Struct{
						Fields: map[string]*structpb.Value{
							conditionalMutationsMetadataKey: {
								Kind: &structpb.Value_ListValue{
									ListValue: &structpb.ListValue{Values: values},
								},
							},
						},
					},
				},
			},
		},
	}
}
