// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package metrics

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/envoyproxy/ai-gateway/internal/testing/testotel"
)

func TestFilterConfigLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mr := metric.NewManualReader()
		meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")
		extproc := NewFilterConfigLoad(meter, FilterConfigReceiverExtProc)
		mcp := NewFilterConfigLoad(meter, FilterConfigReceiverMCP)

		requireLoads := func(receiver, result string, expected float64) {
			t.Helper()
			require.Equal(t, expected, testotel.GetCounterValue(t, mr, filterConfigLoads, attribute.NewSet(
				attribute.String(filterConfigAttributeReceiver, receiver),
				attribute.String(filterConfigAttributeResult, result),
			)))
		}
		lastSuccess := func() map[string]float64 {
			t.Helper()
			var data metricdata.ResourceMetrics
			require.NoError(t, mr.Collect(t.Context(), &data))
			values := map[string]float64{}
			for _, sm := range data.ScopeMetrics {
				for _, m := range sm.Metrics {
					if m.Name != filterConfigLastSuccessfulLoad {
						continue
					}
					for _, dp := range m.Data.(metricdata.Gauge[float64]).DataPoints {
						receiver, _ := dp.Attributes.Value(filterConfigAttributeReceiver)
						values[receiver.AsString()] = dp.Value
					}
				}
			}
			return values
		}

		mcp.RecordConfigLoad(t.Context(), false)
		requireLoads("mcp", "error", 1)
		require.Empty(t, lastSuccess(), "no timestamp before the first successful load")

		first := float64(time.Now().Unix())
		extproc.RecordConfigLoad(t.Context(), true)
		requireLoads("extproc", "success", 1)
		require.Equal(t, map[string]float64{"extproc": first}, lastSuccess())

		time.Sleep(time.Minute) // Advances the fake clock of the synctest bubble.
		extproc.RecordConfigLoad(t.Context(), false)
		requireLoads("extproc", "error", 1)
		require.Equal(t, map[string]float64{"extproc": first}, lastSuccess(), "an error must not move the timestamp")

		extproc.RecordConfigLoad(t.Context(), true)
		requireLoads("extproc", "success", 2)
		require.Equal(t, map[string]float64{"extproc": first + 60}, lastSuccess())
		requireLoads("mcp", "error", 1)
	})
}
