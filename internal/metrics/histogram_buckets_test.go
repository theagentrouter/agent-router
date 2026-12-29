// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package metrics

import (
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	internaltesting "github.com/envoyproxy/ai-gateway/internal/testing"
)

func TestParseHistogramBuckets(t *testing.T) {
	// nBoundaries returns the JSON config with the boundaries 0 to n-1, along with its parsed form.
	nBoundaries := func(n int) (string, map[string][]float64) {
		strs, floats := make([]string, n), make([]float64, n)
		for i := range n {
			strs[i], floats[i] = strconv.Itoa(i), float64(i)
		}
		return `{"mcp.request.duration":[` + strings.Join(strs, ",") + `]}`, map[string][]float64{"mcp.request.duration": floats}
	}
	maxInput, maxWant := nBoundaries(maxHistogramBoundaries)
	tooManyInput, _ := nBoundaries(maxHistogramBoundaries + 1)

	for _, tc := range []struct {
		name, input string
		want        map[string][]float64
		expErr      string
	}{
		{name: "empty"},
		{
			name:  "valid",
			input: `{"gen_ai.server.time_to_first_token":[0,0.5,10],"mcp.request.duration":[1]}`,
			want: map[string][]float64{
				"gen_ai.server.time_to_first_token": {0, 0.5, 10},
				"mcp.request.duration":              {1},
			},
		},
		{name: "not JSON", input: "foo", expErr: "invalid histogram buckets JSON"},
		{name: "wrong type", input: `{"mcp.request.duration":["1"]}`, expErr: "invalid histogram buckets JSON"},
		{name: "unknown metric", input: `{"foo":[1]}`, expErr: `unknown histogram "foo"`},
		{name: "no boundaries", input: `{"mcp.request.duration":[]}`, expErr: "at least one bucket boundary"},
		{name: "null boundaries", input: `{"mcp.request.duration":null}`, expErr: "at least one bucket boundary"},
		{name: "only null", input: `{"mcp.request.duration":[null]}`, expErr: "null bucket boundary at index 0"},
		{name: "leading null", input: `{"mcp.request.duration":[null,1]}`, expErr: "null bucket boundary at index 0"},
		{name: "null in the middle", input: `{"mcp.request.duration":[1,null,2]}`, expErr: "null bucket boundary at index 1"},
		{name: "maximum boundaries", input: maxInput, want: maxWant},
		{name: "too many boundaries", input: tooManyInput, expErr: "has 65 bucket boundaries, the maximum is 64"},
		{name: "negative", input: `{"mcp.request.duration":[-1,1]}`, expErr: "negative bucket boundary"},
		{name: "decreasing", input: `{"mcp.request.duration":[2,1]}`, expErr: "strictly increasing"},
		{name: "duplicate", input: `{"mcp.request.duration":[1,1.0]}`, expErr: "strictly increasing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseHistogramBuckets(tc.input)
			if tc.expErr != "" {
				require.ErrorContains(t, err, tc.expErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// collectHistogramBounds records a value in every histogram and returns the resulting bounds by metric name.
func collectHistogramBounds(t *testing.T, buckets map[string][]float64) map[string][]float64 {
	t.Helper()
	internaltesting.ClearTestEnv(t)
	reader := sdkmetric.NewManualReader()
	meter, shutdown, err := NewMeterFromEnv(t.Context(), io.Discard, reader, buckets)
	require.NoError(t, err)
	defer func() { _ = shutdown(t.Context()) }()

	g := newGenAI(meter)
	g.tokenUsage.Record(t.Context(), 1)
	g.requestLatency.Record(t.Context(), 1)
	g.firstTokenLatency.Record(t.Context(), 1)
	g.outputTokenLatency.Record(t.Context(), 1)
	m := NewMCP(meter, nil).(*mcp)
	m.requestDuration.Record(t.Context(), 1)
	m.initializationDuration.Record(t.Context(), 1)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	bounds := make(map[string][]float64)
	for _, metric := range rm.ScopeMetrics[0].Metrics {
		if h, ok := metric.Data.(metricdata.Histogram[float64]); ok {
			require.NotContains(t, bounds, metric.Name, "a view must not duplicate the metric")
			require.Len(t, h.DataPoints, 1)
			bounds[metric.Name] = h.DataPoints[0].Bounds
		}
	}
	return bounds
}

func TestNewMeterFromEnv_HistogramBuckets(t *testing.T) {
	defaults := collectHistogramBounds(t, nil)
	require.Len(t, defaults, len(configurableHistograms))

	for _, name := range configurableHistograms {
		t.Run(name, func(t *testing.T) {
			custom := []float64{0.25, 7, 1234}
			require.Contains(t, defaults, name)
			require.NotEqual(t, custom, defaults[name])

			// Only the overridden histogram changes.
			want := make(map[string][]float64, len(defaults))
			for k, v := range defaults {
				want[k] = v
			}
			want[name] = custom
			require.Equal(t, want, collectHistogramBounds(t, map[string][]float64{name: custom}))
		})
	}
}
