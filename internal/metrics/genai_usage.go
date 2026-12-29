// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package metrics

import (
	"context"
	"fmt"
	"os"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// EnvMetricsSemConv selects the semantic conventions the metrics follow in addition to the default ones.
// It is the metrics counterpart of AI_GATEWAY_TRACING_SEMCONV.
const EnvMetricsSemConv = "AI_GATEWAY_METRICS_SEMCONV"

// metricsSemConvGenAI adds the token usage counters of the OpenTelemetry GenAI semantic conventions v0.1.0.
const metricsSemConvGenAI = "gen_ai"

const (
	// Token usage counters. The cache counters are subsets of the input counter and the reasoning counter is a
	// subset of the output counter.
	// See: https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/model/gen-ai/token-metrics.yaml
	genaiMetricInferenceUsageInputTokens           = "gen_ai.client.inference.usage.input_tokens"             //nolint:gosec // metric name, not credential
	genaiMetricInferenceUsageOutputTokens          = "gen_ai.client.inference.usage.output_tokens"            //nolint:gosec // metric name, not credential
	genaiMetricInferenceUsageCacheReadInputTokens  = "gen_ai.client.inference.usage.cache_read.input_tokens"  //nolint:gosec // metric name, not credential
	genaiMetricInferenceUsageCacheWriteInputTokens = "gen_ai.client.inference.usage.cache_write.input_tokens" //nolint:gosec // metric name, not credential
	genaiMetricInferenceUsageReasoningOutputTokens = "gen_ai.client.inference.usage.reasoning.output_tokens"  //nolint:gosec // metric name, not credential

	genaiAttributeTokenModality = "gen_ai.token.modality" //nolint:gosec // attribute name, not credential
	// The conventions require "unknown" when the modality cannot be determined. TokenUsage does not carry it.
	genaiTokenModalityUnknown = "unknown"
)

// inferenceOperationNames maps the inference endpoints to the gen_ai.operation.name of their counters. It is the
// value that the gen_ai spans record: the one the conventions define, or a custom one where they define none.
// Endpoints that are missing here are not inference and have no usage counters: embeddings, rerank and the
// endpoints that only count tokens.
var inferenceOperationNames = map[GenAIOperation]string{
	GenAIOperationChat:            "chat",
	GenAIOperationMessages:        "chat",
	GenAIOperationResponses:       "chat",
	GenAIOperationConverse:        "chat",
	GenAIOperationCompletion:      "text_completion",
	GenAIOperationDecisions:       "decisions",
	GenAIOperationImageGeneration: "image_generation",
	GenAIOperationSpeech:          "speech",
	GenAIOperationTranscription:   "transcription",
	GenAIOperationTranslation:     "translation",
	GenAIOperationSystemOne:       "systemone",
}

// usageCounters are the gen_ai.client.inference.usage.* counters of one inference endpoint.
type usageCounters struct {
	operationName                                   attribute.KeyValue
	input, output, cacheRead, cacheWrite, reasoning metric.Int64Counter
}

// checkMetricsSemConvEnv returns an error for an unknown EnvMetricsSemConv value, so that a typo fails startup
// instead of leaving a billing dashboard empty.
func checkMetricsSemConvEnv() error {
	if v := os.Getenv(EnvMetricsSemConv); v != "" && v != metricsSemConvGenAI {
		return fmt.Errorf("invalid %s %q: must be unset or %s", EnvMetricsSemConv, v, metricsSemConvGenAI)
	}
	return nil
}

// newUsageCountersFromEnv returns nil when the counters are not enabled or the operation is not inference.
func newUsageCountersFromEnv(meter metric.Meter, operation GenAIOperation) *usageCounters {
	name, ok := inferenceOperationNames[operation]
	if !ok || os.Getenv(EnvMetricsSemConv) != metricsSemConvGenAI {
		return nil
	}
	counter := func(name, description string) metric.Int64Counter {
		return mustRegisterInt64Counter(meter, name, metric.WithDescription(description), metric.WithUnit("{token}"))
	}
	return &usageCounters{
		operationName: attribute.String(genaiAttributeOperationName, name),
		input:         counter(genaiMetricInferenceUsageInputTokens, "The number of input (prompt) tokens used, including cached tokens."),
		output:        counter(genaiMetricInferenceUsageOutputTokens, "The number of output (completion) tokens used, including reasoning tokens."),
		cacheRead:     counter(genaiMetricInferenceUsageCacheReadInputTokens, "The number of input tokens served from a provider-managed cache."),
		cacheWrite:    counter(genaiMetricInferenceUsageCacheWriteInputTokens, "The number of input tokens written to a provider-managed cache."),
		reasoning:     counter(genaiMetricInferenceUsageReasoningOutputTokens, "The number of output tokens used for reasoning."),
	}
}

// add adds the usage of one finished operation. attrs are the attributes shared with the other metrics.
func (c *usageCounters) add(ctx context.Context, usage *TokenUsage, attrs attribute.Set) {
	if c == nil {
		return
	}
	modality := attribute.String(genaiAttributeTokenModality, genaiTokenModalityUnknown)
	for _, m := range []struct {
		counter metric.Int64Counter
		tokens  func() (uint32, bool)
		attrs   []attribute.KeyValue
	}{
		{c.input, usage.InputTokens, []attribute.KeyValue{c.operationName, modality}},
		{c.output, usage.OutputTokens, []attribute.KeyValue{c.operationName, modality}},
		{c.cacheRead, usage.CachedInputTokens, []attribute.KeyValue{c.operationName, modality}},
		{c.cacheWrite, usage.CacheCreationInputTokens, []attribute.KeyValue{c.operationName, modality}},
		// The conventions do not split reasoning tokens by modality.
		{c.reasoning, usage.ReasoningTokens, []attribute.KeyValue{c.operationName}},
	} {
		// The conventions only allow known, strictly positive measurements.
		if tokens, ok := m.tokens(); ok && tokens > 0 {
			m.counter.Add(ctx, int64(tokens), metric.WithAttributeSet(attrs), metric.WithAttributes(m.attrs...))
		}
	}
}
