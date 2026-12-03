// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// envoyGatewayMetricsURL is where the embedded Envoy Gateway serves its Prometheus metrics.
var envoyGatewayMetricsURL = "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(egv1a1.GatewayMetricsPort)) + "/metrics"

// envoyGatewayMetricsTimeout bounds each read of the Envoy Gateway metrics, so a hanging metrics server cannot stall
// a reload.
var envoyGatewayMetricsTimeout = 5 * time.Second

// envoyGatewayUpdatesMetric counts, per Envoy Gateway runner and message, the updates the runner processed and the
// ones it failed to process, e.g. an xDS snapshot that failed validation and was not sent to Envoy. Envoy Gateway
// only logs those failures.
const envoyGatewayUpdatesMetric = "watchable_subscribe_total"

// envoyGatewayUpdates counts the updates Envoy Gateway processed so far.
type envoyGatewayUpdates struct {
	// xds is the number of xDS updates the xDS runner processed, including failed ones.
	xds float64
	// failed is the number of updates any runner failed to process.
	failed float64
}

// readEnvoyGatewayUpdates reads the update counts from the Envoy Gateway metrics at url.
func readEnvoyGatewayUpdates(ctx context.Context, url string) (envoyGatewayUpdates, error) {
	ctx, cancel := context.WithTimeout(ctx, envoyGatewayMetricsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return envoyGatewayUpdates{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return envoyGatewayUpdates{}, fmt.Errorf("reading the Envoy Gateway metrics: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return envoyGatewayUpdates{}, fmt.Errorf("reading the Envoy Gateway metrics: %s", resp.Status)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		return envoyGatewayUpdates{}, fmt.Errorf("parsing the Envoy Gateway metrics: %w", err)
	}
	var updates envoyGatewayUpdates
	for _, metric := range families[envoyGatewayUpdatesMetric].GetMetric() {
		labels := map[string]string{}
		for _, label := range metric.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		value := metric.GetCounter().GetValue()
		switch {
		case labels["status"] == "failure":
			updates.failed += value
		case labels["runner"] == "xds" && labels["message"] == "xds-ir":
			updates.xds += value
		}
	}
	return updates, nil
}
