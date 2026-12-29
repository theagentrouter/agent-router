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
var configurableHistograms = []string{
	genaiMetricClientTokenUsage,
	genaiMetricServerRequestDuration,
	genaiMetricServerTimeToFirstToken,
	genaiMetricServerTimePerOutputToken,
	mcpRequestDuration,
	mcpInitializationDuration,
}

// maxHistogramBoundaries limits the bucket boundaries per histogram, as each one adds a time series for
// every combination of attributes. The largest default has 21.
const maxHistogramBoundaries = 64

// ParseHistogramBuckets parses a JSON object mapping histogram metric names to their bucket boundaries,
// e.g. {"gen_ai.server.time_to_first_token":[0.1,1,10]}. An empty string means no overrides.
//
// This validates strictly because the OTel SDK only logs invalid boundaries and falls back to the defaults.
func ParseHistogramBuckets(s string) (map[string][]float64, error) {
	if s == "" {
		return nil, nil
	}
	// Decode into pointers, since a null would otherwise silently become a zero boundary.
	var raw map[string][]*float64
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("invalid histogram buckets JSON: %w", err)
	}
	buckets := make(map[string][]float64, len(raw))
	// Iterate in sorted order so that the reported error is deterministic.
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		if !slices.Contains(configurableHistograms, name) {
			return nil, fmt.Errorf("unknown histogram %q (allowed: %s)", name, strings.Join(configurableHistograms, ", "))
		}
		if len(raw[name]) == 0 {
			return nil, fmt.Errorf("histogram %q must have at least one bucket boundary", name)
		}
		if n := len(raw[name]); n > maxHistogramBoundaries {
			return nil, fmt.Errorf("histogram %q has %d bucket boundaries, the maximum is %d", name, n, maxHistogramBoundaries)
		}
		boundaries := make([]float64, 0, len(raw[name]))
		for i, b := range raw[name] {
			if b == nil {
				return nil, fmt.Errorf("histogram %q has a null bucket boundary at index %d", name, i)
			}
			boundaries = append(boundaries, *b)
		}
		if boundaries[0] < 0 {
			return nil, fmt.Errorf("histogram %q has a negative bucket boundary: %v", name, boundaries[0])
		}
		for i := 1; i < len(boundaries); i++ {
			if boundaries[i] <= boundaries[i-1] {
				return nil, fmt.Errorf("histogram %q bucket boundaries must be strictly increasing: %v", name, boundaries)
			}
		}
		buckets[name] = boundaries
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
