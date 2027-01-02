// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"context"
	"io"
	"log/slog"
	"testing"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	openai "github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/bodymutator"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/headermutator"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/mutationcel"
)

// newTestConditionalMutation compiles the given CEL expression into a runtime conditional
// mutation for tests, failing the test on a compilation error.
func newTestConditionalMutation(t *testing.T, name, when string, headerMutation *filterapi.HTTPHeaderMutation, bodyMutation *filterapi.HTTPBodyMutation) filterapi.RuntimeConditionalMutation {
	t.Helper()
	prog, err := mutationcel.NewProgram(when)
	require.NoError(t, err)
	return filterapi.RuntimeConditionalMutation{
		ConditionalMutation: filterapi.ConditionalMutation{
			Name:           name,
			When:           when,
			HeaderMutation: headerMutation,
			BodyMutation:   bodyMutation,
		},
		CELProg: prog,
	}
}

// conditionalMutationTestProcessor builds an upstream processor with the given regular and
// conditional mutations, simulating the 1-based attempt number upstreamFilterCount.
func conditionalMutationTestProcessor(t *testing.T, attempt int, regular *filterapi.HTTPHeaderMutation, conditional []filterapi.RuntimeConditionalMutation, body *openai.ChatCompletionRequest, raw []byte, retBodyMutation []byte) *chatCompletionProcessorUpstreamFilter {
	t.Helper()
	return &chatCompletionProcessorUpstreamFilter{
		requestHeaders: map[string]string{
			":path":                               "/v1/chat/completions",
			internalapi.ModelNameHeaderKeyDefault: "test-model",
		},
		headerMutator:       headermutator.NewHeaderMutator(regular, map[string]string{}),
		bodyMutator:         bodymutator.NewBodyMutator(nil, raw),
		conditionalMutators: newConditionalMutators(conditional, raw),
		metrics:             &mockMetrics{},
		logger:              slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
		translator:          &mockTranslator{t: t, expRequestBody: body, expForceRequestBodyMutation: attempt > 1, retBodyMutation: retBodyMutation},
		parent: &chatCompletionProcessorRouterFilter{
			upstreamFilterCount:    attempt,
			originalRequestBody:    body,
			originalRequestBodyRaw: raw,
			originalModel:          "test-model",
			logger:                 slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})),
			config:                 &filterapi.RuntimeConfig{},
		},
	}
}

func Test_newConditionalMutators(t *testing.T) {
	t.Run("nil when the backend has no conditional mutation", func(t *testing.T) {
		require.Nil(t, newConditionalMutators(nil, []byte("{}")))
		require.Nil(t, newConditionalMutators([]filterapi.RuntimeConditionalMutation{}, []byte("{}")))
	})
	t.Run("keeps the list order and wires the fields", func(t *testing.T) {
		raw := []byte(`{"model":"test-model"}`)
		hm := &filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-foo", Value: "bar"}}}
		bm := &filterapi.HTTPBodyMutation{Remove: []string{"serviceTier"}}
		configured := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "first", "upstream.attempt == 1", hm, bm),
			newTestConditionalMutation(t, "second", "upstream.attempt == 2", nil, nil),
		}
		got := newConditionalMutators(configured, raw)
		require.Len(t, got, 2)
		require.Equal(t, "first", got[0].name)
		require.Equal(t, hm, got[0].headerMutation)
		require.True(t, got[0].bodyMutator.HasMutations())
		require.Equal(t, "second", got[1].name)
		require.Nil(t, got[1].headerMutation)
		require.False(t, got[1].bodyMutator.HasMutations())
	})
}

func Test_upstreamFilter_ConditionalMutations(t *testing.T) {
	body := &openai.ChatCompletionRequest{Model: "test-model"}
	raw := []byte(`{"model":"test-model","serviceTier":{"type":"flex"}}`)

	conditionalMutationNames := func(md *structpb.Struct) []string {
		if md == nil {
			return nil
		}
		inner := md.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
		if inner == nil {
			return nil
		}
		list := inner.Fields[conditionalMutationsMetadataKey].GetListValue()
		if list == nil {
			return nil
		}
		// An existing but empty list means that no conditional mutation fired, which is
		// distinct from the field being absent because no conditional mutation is configured.
		names := make([]string, 0, len(list.Values))
		for _, v := range list.Values {
			names = append(names, v.GetStringValue())
		}
		return names
	}

	t.Run("conditional header and body mutation fire on the first attempt", func(t *testing.T) {
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "flex", "upstream.attempt <= 2",
				&filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-service-tier", Value: "flex"}}},
				&filterapi.HTTPBodyMutation{Set: []filterapi.HTTPBodyField{{Path: "serviceTier", Value: `{"type":"flex"}`}}},
			),
		}
		p := conditionalMutationTestProcessor(t, 1, nil, conditional, body, raw, nil)
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		// CONTINUE_AND_REPLACE because the conditional body mutation fired although the
		// translator emitted no body and no regular mutation is configured.
		require.NotNil(t, commonRes.BodyMutation.GetBody())
		require.Contains(t, string(commonRes.BodyMutation.GetBody()), `"type":"flex"`)
		require.Contains(t, string(commonRes.BodyMutation.GetBody()), `"model":"test-model"`)

		var setHeader *string
		for _, h := range commonRes.HeaderMutation.SetHeaders {
			if h.Header.Key == "x-service-tier" {
				setHeader = new(string)
				*setHeader = string(h.Header.RawValue)
			}
		}
		require.NotNil(t, setHeader)
		require.Equal(t, "flex", *setHeader)
		require.Equal(t, "flex", p.requestHeaders["x-service-tier"])
		// The only remove is the always-present internal upstream host header: the regular
		// config has none and the conditional set's own remove dedup has nothing to drop.
		require.Equal(t, []string{internalapi.UpstreamHostHeader}, commonRes.HeaderMutation.RemoveHeaders)

		require.Equal(t, []string{"flex"}, conditionalMutationNames(resp.DynamicMetadata))
	})

	t.Run("conditional mutation does not fire on a later attempt and leaves nothing behind", func(t *testing.T) {
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "flex", "upstream.attempt <= 2",
				&filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-service-tier", Value: "flex"}}},
				&filterapi.HTTPBodyMutation{Remove: []string{"serviceTier"}},
			),
		}
		// Simulate attempt 3 on which "upstream.attempt <= 2" no longer holds. The header
		// set by the conditional mutation on a previous attempt is still on the request, so
		// the regular retry cleanup must emit a remove for it.
		p := conditionalMutationTestProcessor(t, 3, nil, conditional, body, raw, nil)
		p.headerMutator = headermutator.NewHeaderMutator(nil, map[string]string{"other": "value"})
		p.requestHeaders["x-service-tier"] = "flex"
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		// The body is restored to the original on a retry when the conditional body
		// mutation no longer fires, so the client-supplied serviceTier is back.
		require.Contains(t, string(commonRes.BodyMutation.GetBody()), `"serviceTier":{"type":"flex"}`)
		var setHeader *string
		for _, h := range commonRes.HeaderMutation.SetHeaders {
			if h.Header.Key == "x-service-tier" {
				setHeader = new(string)
				*setHeader = string(h.Header.RawValue)
			}
		}
		require.Nil(t, setHeader)
		require.Equal(t, []string{"x-service-tier", internalapi.UpstreamHostHeader}, commonRes.HeaderMutation.RemoveHeaders)
		// The header is gone from the local map but the metadata records that no
		// conditional mutation fired for this attempt.
		require.NotContains(t, p.requestHeaders, "x-service-tier")
		require.Equal(t, []string{}, conditionalMutationNames(resp.DynamicMetadata))
	})

	t.Run("conditional set re-applied on a retry wins over the retry cleanup remove", func(t *testing.T) {
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "flex", "upstream.attempt <= 2",
				&filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-service-tier", Value: "flex"}}},
				nil,
			),
		}
		// Attempt 2 still satisfies "upstream.attempt <= 2". The retry cleanup of the
		// regular mutator emits a remove for the header added on attempt 1, and the
		// conditional set must win over it.
		p := conditionalMutationTestProcessor(t, 2, nil, conditional, body, raw, nil)
		p.headerMutator = headermutator.NewHeaderMutator(nil, map[string]string{"other": "value"})
		p.requestHeaders["x-service-tier"] = "flex"
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		var setHeader *string
		for _, h := range commonRes.HeaderMutation.SetHeaders {
			if h.Header.Key == "x-service-tier" {
				setHeader = new(string)
				*setHeader = string(h.Header.RawValue)
			}
		}
		require.NotNil(t, setHeader)
		require.Equal(t, "flex", *setHeader)
		require.NotContains(t, commonRes.HeaderMutation.RemoveHeaders, "x-service-tier")
		require.Equal(t, []string{"flex"}, conditionalMutationNames(resp.DynamicMetadata))
	})

	t.Run("conditional set wins over the regular remove of the same header", func(t *testing.T) {
		regular := &filterapi.HTTPHeaderMutation{Remove: []string{"x-service-tier"}}
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "flex", "upstream.attempt <= 2",
				&filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-service-tier", Value: "flex"}}},
				nil,
			),
		}
		p := conditionalMutationTestProcessor(t, 1, regular, conditional, body, raw, nil)
		p.requestHeaders["x-service-tier"] = "premium"
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		require.NotContains(t, commonRes.HeaderMutation.RemoveHeaders, "x-service-tier")
		require.Equal(t, "flex", p.requestHeaders["x-service-tier"])
	})

	t.Run("CEL evaluation error is treated as false", func(t *testing.T) {
		// Indexing a missing header key errors at evaluation time.
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "flex", "request.headers['x-missing'] == 'x'",
				&filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-service-tier", Value: "flex"}}},
				nil,
			),
		}
		p := conditionalMutationTestProcessor(t, 1, nil, conditional, body, raw, nil)
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)
		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		for _, h := range commonRes.HeaderMutation.SetHeaders {
			require.NotEqual(t, "x-service-tier", h.Header.Key)
		}
		require.Equal(t, []string{}, conditionalMutationNames(resp.DynamicMetadata))
	})

	t.Run("non-boolean CEL result is treated as false", func(t *testing.T) {
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "flex", "upstream.attempt",
				&filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-service-tier", Value: "flex"}}},
				nil,
			),
		}
		p := conditionalMutationTestProcessor(t, 1, nil, conditional, body, raw, nil)
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)
		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		for _, h := range commonRes.HeaderMutation.SetHeaders {
			require.NotEqual(t, "x-service-tier", h.Header.Key)
		}
		require.Equal(t, []string{}, conditionalMutationNames(resp.DynamicMetadata))
	})

	t.Run("conditional body set applies after the regular body remove", func(t *testing.T) {
		regularBody := &filterapi.HTTPBodyMutation{Remove: []string{"serviceTier"}}
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "flex", "upstream.attempt <= 2", nil,
				&filterapi.HTTPBodyMutation{Set: []filterapi.HTTPBodyField{{Path: "serviceTier", Value: `{"type":"flex"}`}}},
			),
		}
		p := conditionalMutationTestProcessor(t, 1, nil, conditional, body, raw, nil)
		p.bodyMutator = bodymutator.NewBodyMutator(regularBody, raw)
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		require.Contains(t, string(commonRes.BodyMutation.GetBody()), `"serviceTier":{"type":"flex"}`)
		require.Equal(t, []string{"flex"}, conditionalMutationNames(resp.DynamicMetadata))
	})

	t.Run("conditional body remove applies after the regular body set", func(t *testing.T) {
		regularBody := &filterapi.HTTPBodyMutation{Set: []filterapi.HTTPBodyField{{Path: "serviceTier", Value: `{"type":"flex"}`}}}
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "drop", "upstream.attempt == 1", nil,
				&filterapi.HTTPBodyMutation{Remove: []string{"serviceTier"}},
			),
		}
		p := conditionalMutationTestProcessor(t, 1, nil, conditional, body, raw, nil)
		p.bodyMutator = bodymutator.NewBodyMutator(regularBody, raw)
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		require.NotContains(t, string(commonRes.BodyMutation.GetBody()), "serviceTier")
	})

	t.Run("conditional mutations apply in list order", func(t *testing.T) {
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "first", "upstream.attempt <= 2", nil,
				&filterapi.HTTPBodyMutation{Set: []filterapi.HTTPBodyField{{Path: "serviceTier", Value: `{"type":"flex"}`}}},
			),
			newTestConditionalMutation(t, "second", "upstream.attempt <= 2", nil,
				&filterapi.HTTPBodyMutation{Set: []filterapi.HTTPBodyField{{Path: "serviceTier", Value: `{"type":"standard"}`}}},
			),
		}
		p := conditionalMutationTestProcessor(t, 1, nil, conditional, body, raw, nil)
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)

		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		require.Contains(t, string(commonRes.BodyMutation.GetBody()), `"serviceTier":{"type":"standard"}`)
		require.Equal(t, []string{"first", "second"}, conditionalMutationNames(resp.DynamicMetadata))
	})

	t.Run("conditional mutation keyed on request.model", func(t *testing.T) {
		conditional := []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "cheap", "request.model == 'cheap-model'",
				&filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-service-tier", Value: "flex"}}},
				nil,
			),
		}
		p := conditionalMutationTestProcessor(t, 1, nil, conditional, body, raw, nil)
		// The model does not match.
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)
		commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		for _, h := range commonRes.HeaderMutation.SetHeaders {
			require.NotEqual(t, "x-service-tier", h.Header.Key)
		}

		// The model matches after the override.
		p = conditionalMutationTestProcessor(t, 1, nil, conditional, body, raw, nil)
		p.requestHeaders[internalapi.ModelNameHeaderKeyDefault] = "cheap-model"
		resp, err = p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)
		commonRes = resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
		var found bool
		for _, h := range commonRes.HeaderMutation.SetHeaders {
			if h.Header.Key == "x-service-tier" && string(h.Header.RawValue) == "flex" {
				found = true
			}
		}
		require.True(t, found)
	})

	t.Run("no conditional mutations configured leaves the metadata field absent", func(t *testing.T) {
		p := conditionalMutationTestProcessor(t, 1, nil, nil, body, raw, nil)
		resp, err := p.ProcessRequestHeaders(context.Background(), nil)
		require.NoError(t, err)
		require.Equal(t, []string(nil), conditionalMutationNames(resp.DynamicMetadata))
	})
}

func Test_upstreamFilter_SetBackend_ConditionalMutations(t *testing.T) {
	raw := []byte(`{"model":"test-model"}`)
	requestBody := &openai.ChatCompletionRequest{Model: "test-model"}
	headers := map[string]string{":path": "/v1/chat/completions"}

	backend := &filterapi.Backend{
		Name:   "test-backend",
		Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Version: "v1", Prefix: "v1"},
	}
	rp := &chatCompletionProcessorRouterFilter{
		originalRequestBody:    requestBody,
		originalRequestBodyRaw: raw,
		requestHeaders:         headers,
		upstreamFilterCount:    0, // SetBackend increments to 1.
		config:                 &filterapi.RuntimeConfig{},
		logger:                 slog.Default(),
	}
	p := &chatCompletionProcessorUpstreamFilter{
		requestHeaders: headers,
		metrics:        &mockMetrics{},
		logger:         slog.Default(),
	}
	rtBackend := &filterapi.RuntimeBackend{
		Backend: backend,
		ConditionalMutations: []filterapi.RuntimeConditionalMutation{
			newTestConditionalMutation(t, "flex", "upstream.attempt <= 2",
				&filterapi.HTTPHeaderMutation{Set: []filterapi.HTTPHeader{{Name: "x-service-tier", Value: "flex"}}},
				&filterapi.HTTPBodyMutation{Remove: []string{"serviceTier"}},
			),
		},
	}
	require.NoError(t, p.SetBackend(context.Background(), rtBackend, "test-route", rp))

	// Restore the translator replaced by SetBackend.
	p.translator = &mockTranslator{t: t, expRequestBody: requestBody, expForceRequestBodyMutation: false}
	require.Len(t, p.conditionalMutators, 1)
	require.Equal(t, "flex", p.conditionalMutators[0].name)

	resp, err := p.ProcessRequestHeaders(context.Background(), nil)
	require.NoError(t, err)
	commonRes := resp.Response.(*extprocv3.ProcessingResponse_RequestHeaders).RequestHeaders.Response
	require.NotNil(t, commonRes.BodyMutation.GetBody())
	var found bool
	for _, h := range commonRes.HeaderMutation.SetHeaders {
		if h.Header.Key == "x-service-tier" && string(h.Header.RawValue) == "flex" {
			found = true
		}
	}
	require.True(t, found)
}
