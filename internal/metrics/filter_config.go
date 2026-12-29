// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package metrics

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
)

const (
	// filterConfigLoads counts the attempts to load a changed filter config.
	//
	// Dimensions:
	// - receiver
	// - result
	filterConfigLoads = "filter_config.loads"
	// filterConfigLastSuccessfulLoad is the unix time of the last successful load of the filter config.
	//
	// Dimensions:
	// - receiver
	filterConfigLastSuccessfulLoad = "filter_config.last_successful_load.timestamp"

	filterConfigAttributeReceiver = "receiver"
	filterConfigAttributeResult   = "result"

	filterConfigResultSuccess = "success"
	filterConfigResultError   = "error"
)

// FilterConfigReceiver identifies the component that a filter config is loaded into. Each one has its own watcher.
type FilterConfigReceiver string

const (
	FilterConfigReceiverExtProc FilterConfigReceiver = "extproc"
	FilterConfigReceiverMCP     FilterConfigReceiver = "mcp"
)

type filterConfigLoad struct {
	loads              metric.Float64Counter
	lastSuccessfulLoad metric.Float64Gauge
	receiver           attribute.KeyValue
}

// NewFilterConfigLoad creates the metrics for the filter config loads of the given receiver.
func NewFilterConfigLoad(meter metric.Meter, receiver FilterConfigReceiver) filterapi.ConfigLoadMetrics {
	return &filterConfigLoad{
		loads: mustRegisterCounter(meter,
			filterConfigLoads,
			metric.WithDescription("Total number of attempts to load a changed filter config"),
		),
		lastSuccessfulLoad: mustRegisterGauge(meter,
			filterConfigLastSuccessfulLoad,
			metric.WithDescription("Unix timestamp of the last successful filter config load"),
			metric.WithUnit("s"),
		),
		receiver: attribute.String(filterConfigAttributeReceiver, string(receiver)),
	}
}

// RecordConfigLoad implements [filterapi.ConfigLoadMetrics.RecordConfigLoad].
func (f *filterConfigLoad) RecordConfigLoad(ctx context.Context, success bool) {
	result := filterConfigResultError
	if success {
		result = filterConfigResultSuccess
		f.lastSuccessfulLoad.Record(ctx, float64(time.Now().UnixMilli())/1000, metric.WithAttributes(f.receiver))
	}
	f.loads.Add(ctx, 1, metric.WithAttributes(f.receiver, attribute.String(filterConfigAttributeResult, result)))
}
