// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package metrics

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	internaltesting "github.com/envoyproxy/ai-gateway/internal/testing"
	"github.com/envoyproxy/ai-gateway/internal/tracing/otelgenai"
)

// recordUsage records usage once per given operation and returns every collected metric by name.
func recordUsage(t *testing.T, usage TokenUsage, operations ...GenAIOperation) map[string]metricdata.Metrics {
	t.Helper()
	reader := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(reader)).Meter("test")
	for _, operation := range operations {
		m := NewMetricsFactory(meter, map[string]string{"x-team": "team"}, operation).NewMetrics()
		m.SetOriginalModel("original")
		m.SetRequestModel("requested")
		m.SetResponseModel("answered")
		m.SetBackend(&filterapi.Backend{Name: "ns/claude", Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAnthropic}})
		m.RecordTokenUsage(t.Context(), usage, map[string]string{"x-team": "search"})
	}
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &data))
	collected := map[string]metricdata.Metrics{}
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			collected[m.Name] = m
		}
	}
	return collected
}

func fullUsage() (usage TokenUsage) {
	usage.SetInputTokens(1000)
	usage.SetCachedInputTokens(600)
	usage.SetCacheCreationInputTokens(300)
	usage.SetOutputTokens(50)
	usage.SetReasoningTokens(20)
	return usage
}

func TestUsageCounters(t *testing.T) {
	t.Setenv(EnvMetricsSemConv, "gen_ai")
	collected := recordUsage(t, fullUsage(), GenAIOperationMessages)

	attrs := []attribute.KeyValue{
		// The spans call the messages endpoint "chat" too: it is the value the conventions define.
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.provider.name", "anthropic"),
		attribute.String("gen_ai.original.model", "original"),
		attribute.String("gen_ai.request.model", "requested"),
		attribute.String("gen_ai.response.model", "answered"),
		attribute.String("gen_ai.backend", "ns/claude"),
		attribute.String("team", "search"),
	}
	withModality := append([]attribute.KeyValue{attribute.String("gen_ai.token.modality", "unknown")}, attrs...)
	for _, tc := range []struct {
		name  string
		value int64
		attrs []attribute.KeyValue
	}{
		{"gen_ai.client.inference.usage.input_tokens", 1000, withModality},
		{"gen_ai.client.inference.usage.output_tokens", 50, withModality},
		{"gen_ai.client.inference.usage.cache_read.input_tokens", 600, withModality},
		{"gen_ai.client.inference.usage.cache_write.input_tokens", 300, withModality},
		{"gen_ai.client.inference.usage.reasoning.output_tokens", 20, attrs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Contains(t, collected, tc.name)
			require.Equal(t, "{token}", collected[tc.name].Unit)
			sum, ok := collected[tc.name].Data.(metricdata.Sum[int64])
			require.True(t, ok)
			require.True(t, sum.IsMonotonic)
			require.Len(t, sum.DataPoints, 1)
			require.Equal(t, tc.value, sum.DataPoints[0].Value)
			require.Equal(t, attribute.NewSet(tc.attrs...), sum.DataPoints[0].Attributes)
		})
	}
	// The existing histogram stays, with its own operation name.
	histogram := collected[genaiMetricClientTokenUsage].Data.(metricdata.Histogram[float64])
	require.Len(t, histogram.DataPoints, 5)
	operation, _ := histogram.DataPoints[0].Attributes.Value(genaiAttributeOperationName)
	require.Equal(t, "messages", operation.AsString())
}

func TestUsageCounters_onlyPositiveCounts(t *testing.T) {
	t.Setenv(EnvMetricsSemConv, "gen_ai")
	var usage TokenUsage
	usage.SetInputTokens(10)
	usage.SetCachedInputTokens(0)
	collected := recordUsage(t, usage, GenAIOperationChat)
	require.Contains(t, collected, genaiMetricInferenceUsageInputTokens)
	for _, name := range []string{
		genaiMetricInferenceUsageOutputTokens, genaiMetricInferenceUsageCacheReadInputTokens,
		genaiMetricInferenceUsageCacheWriteInputTokens, genaiMetricInferenceUsageReasoningOutputTokens,
	} {
		require.NotContains(t, collected, name)
	}
}

func TestUsageCounters_offByDefault(t *testing.T) {
	internaltesting.ClearTestEnv(t)
	collected := recordUsage(t, fullUsage(), GenAIOperationChat)
	require.Len(t, collected, 1)
	require.Contains(t, collected, genaiMetricClientTokenUsage)
}

func TestUsageCounters_onlyInference(t *testing.T) {
	t.Setenv(EnvMetricsSemConv, "gen_ai")
	collected := recordUsage(t, fullUsage(), GenAIOperationEmbedding, GenAIOperationRerank,
		GenAIOperationTokenize, GenAIOperationCountTokens, GenAIOperationResponsesInputTokens)
	require.Len(t, collected, 1)
	require.Contains(t, collected, genaiMetricClientTokenUsage)
}

func TestNewMeterFromEnv_unknownSemConv(t *testing.T) {
	t.Setenv(EnvMetricsSemConv, "genai")
	_, _, err := NewMeterFromEnv(t.Context(), io.Discard, metric.NewManualReader())
	require.EqualError(t, err, `invalid AI_GATEWAY_METRICS_SEMCONV "genai": must be unset or gen_ai`)
}

// TestInferenceOperationNames_matchTracing pins the operation names of the counters against the ones the gen_ai
// spans record, so that both signals can be joined on gen_ai.operation.name.
func TestInferenceOperationNames_matchTracing(t *testing.T) {
	require.Equal(t, map[GenAIOperation]string{
		GenAIOperationChat:            string(otelgenai.OperationChat),
		GenAIOperationMessages:        string(otelgenai.OperationChat),
		GenAIOperationResponses:       string(otelgenai.OperationChat),
		GenAIOperationConverse:        string(otelgenai.OperationChat),
		GenAIOperationCompletion:      string(otelgenai.OperationTextCompletion),
		GenAIOperationDecisions:       string(otelgenai.OperationDecisions),
		GenAIOperationImageGeneration: string(otelgenai.OperationImageGeneration),
		GenAIOperationSpeech:          string(otelgenai.OperationSpeech),
		GenAIOperationTranscription:   string(otelgenai.OperationTranscription),
		GenAIOperationTranslation:     string(otelgenai.OperationTranslation),
		GenAIOperationSystemOne:       string(otelgenai.OperationSystemOne),
	}, inferenceOperationNames)
}

// TestUsageCounters_prometheusNames checks the names that the metrics documentation gives for Prometheus.
func TestUsageCounters_prometheusNames(t *testing.T) {
	t.Setenv(EnvMetricsSemConv, "gen_ai")
	registry := prometheus.NewRegistry()
	reader, err := otelprom.New(otelprom.WithRegisterer(registry))
	require.NoError(t, err)
	meter, shutdown, err := NewMeterFromEnv(t.Context(), io.Discard, reader)
	require.NoError(t, err)
	t.Cleanup(func() { _ = shutdown(context.Background()) })
	NewMetricsFactory(meter, nil, GenAIOperationChat).NewMetrics().RecordTokenUsage(t.Context(), fullUsage(), nil)

	families, err := registry.Gather()
	require.NoError(t, err)
	var names []string
	for _, family := range families {
		if strings.HasPrefix(family.GetName(), "gen_ai_client_inference_usage_") {
			names = append(names, family.GetName())
		}
	}
	require.ElementsMatch(t, []string{
		"gen_ai_client_inference_usage_input_tokens_total",
		"gen_ai_client_inference_usage_output_tokens_total",
		"gen_ai_client_inference_usage_cache_read_input_tokens_total",
		"gen_ai_client_inference_usage_cache_write_input_tokens_total",
		"gen_ai_client_inference_usage_reasoning_output_tokens_total",
	}, names)
}
