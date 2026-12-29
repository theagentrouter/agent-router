// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package metrics

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// configurableHistograms are the histograms whose bucket boundaries can be overridden.
// Keep this in sync with the HistogramMetricName enum in the GatewayConfig API.
var configurableHistograms = []string{
	genaiMetricClientTokenUsage,
	genaiMetricServerRequestDuration,
	genaiMetricServerTimeToFirstToken,
	genaiMetricServerTimePerOutputToken,
	mcpRequestDuration,
	mcpInitializationDuration,
}

// ParseHistogramBuckets parses a JSON object mapping histogram metric names to their bucket boundaries,
// e.g. {"gen_ai.server.time_to_first_token":[0.1,1,10]}. An empty string means no overrides.
//
// This validates strictly because the OTel SDK only logs invalid boundaries and falls back to the defaults.
func ParseHistogramBuckets(s string) (map[string][]float64, error) {
	if s == "" {
		return nil, nil
	}
	var buckets map[string][]float64
	if err := json.Unmarshal([]byte(s), &buckets); err != nil {
		return nil, fmt.Errorf("invalid histogram buckets JSON: %w", err)
	}
	// Iterate in sorted order so that the reported error is deterministic.
	for _, name := range slices.Sorted(maps.Keys(buckets)) {
		if !slices.Contains(configurableHistograms, name) {
			return nil, fmt.Errorf("unknown histogram %q (allowed: %s)", name, strings.Join(configurableHistograms, ", "))
		}
		boundaries := buckets[name]
		if len(boundaries) == 0 {
			return nil, fmt.Errorf("histogram %q must have at least one bucket boundary", name)
		}
		if boundaries[0] < 0 {
			return nil, fmt.Errorf("histogram %q has a negative bucket boundary: %v", name, boundaries[0])
		}
		for i := 1; i < len(boundaries); i++ {
			if boundaries[i] <= boundaries[i-1] {
				return nil, fmt.Errorf("histogram %q bucket boundaries must be strictly increasing: %v", name, boundaries)
			}
		}
	}
	return buckets, nil
}

// histogramBucketViews returns one view per overridden histogram. Boundaries set by a view take precedence
// over the defaults given at instrument creation, and histograms without a view keep those defaults.
func histogramBucketViews(buckets map[string][]float64) []sdkmetric.View {
	views := make([]sdkmetric.View, 0, len(buckets))
	for name, boundaries := range buckets {
		views = append(views, sdkmetric.NewView(
			sdkmetric.Instrument{Name: name},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: boundaries}},
		))
	}
	return views
}
