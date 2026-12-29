// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package mainlib

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	prometheusmodel "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/proto"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

func TestStartAdminServer_Metrics(t *testing.T) {
	tests := []struct {
		name           string
		metricFamilies []*prometheusmodel.MetricFamily
		expectedBody   string
	}{
		{
			name: "successful chat completion - ollama with qwen2.5:0.5b",
			metricFamilies: []*prometheusmodel.MetricFamily{
				{
					Name: proto.String("gen_ai_client_token_usage"),
					Help: proto.String("Number of tokens processed."),
					Type: prometheusmodel.MetricType_HISTOGRAM.Enum(),
					Metric: []*prometheusmodel.Metric{
						{
							Label: []*prometheusmodel.LabelPair{
								{Name: proto.String("gen_ai_operation_name"), Value: proto.String("chat")},
								{Name: proto.String("gen_ai_provider_name"), Value: proto.String("openai")},
								{Name: proto.String("gen_ai_request_model"), Value: proto.String("qwen2.5:0.5b")},
								{Name: proto.String("gen_ai_response_model"), Value: proto.String("qwen2.5:0.5b")},
								{Name: proto.String("gen_ai_token_type"), Value: proto.String("input")},
								{Name: proto.String("otel_scope_name"), Value: proto.String("envoyproxy/ai-gateway")},
								{Name: proto.String("otel_scope_schema_url"), Value: proto.String("")},
								{Name: proto.String("otel_scope_version"), Value: proto.String("")},
							},
							Histogram: &prometheusmodel.Histogram{
								SampleCount: proto.Uint64(1),
								SampleSum:   proto.Float64(44),
								Bucket: []*prometheusmodel.Bucket{
									{CumulativeCount: proto.Uint64(1), UpperBound: proto.Float64(math.Inf(1))},
								},
							},
						},
						{
							Label: []*prometheusmodel.LabelPair{
								{Name: proto.String("gen_ai_operation_name"), Value: proto.String("chat")},
								{Name: proto.String("gen_ai_provider_name"), Value: proto.String("openai")},
								{Name: proto.String("gen_ai_request_model"), Value: proto.String("qwen2.5:0.5b")},
								{Name: proto.String("gen_ai_response_model"), Value: proto.String("qwen2.5:0.5b")},
								{Name: proto.String("gen_ai_token_type"), Value: proto.String("output")},
								{Name: proto.String("otel_scope_name"), Value: proto.String("envoyproxy/ai-gateway")},
								{Name: proto.String("otel_scope_schema_url"), Value: proto.String("")},
								{Name: proto.String("otel_scope_version"), Value: proto.String("")},
							},
							Histogram: &prometheusmodel.Histogram{
								SampleCount: proto.Uint64(1),
								SampleSum:   proto.Float64(14),
								Bucket: []*prometheusmodel.Bucket{
									{CumulativeCount: proto.Uint64(1), UpperBound: proto.Float64(math.Inf(1))},
								},
							},
						},
					},
				},
				{
					Name: proto.String("gen_ai_server_request_duration_seconds"),
					Help: proto.String("Generative AI server request duration such as time-to-last byte or last output token."),
					Type: prometheusmodel.MetricType_HISTOGRAM.Enum(),
					Metric: []*prometheusmodel.Metric{
						{
							Label: []*prometheusmodel.LabelPair{
								{Name: proto.String("gen_ai_operation_name"), Value: proto.String("chat")},
								{Name: proto.String("gen_ai_provider_name"), Value: proto.String("openai")},
								{Name: proto.String("gen_ai_request_model"), Value: proto.String("qwen2.5:0.5b")},
								{Name: proto.String("gen_ai_response_model"), Value: proto.String("qwen2.5:0.5b")},
								{Name: proto.String("otel_scope_name"), Value: proto.String("envoyproxy/ai-gateway")},
								{Name: proto.String("otel_scope_schema_url"), Value: proto.String("")},
								{Name: proto.String("otel_scope_version"), Value: proto.String("")},
							},
							Histogram: &prometheusmodel.Histogram{
								SampleCount: proto.Uint64(1),
								SampleSum:   proto.Float64(10.808095311),
								Bucket: []*prometheusmodel.Bucket{
									{CumulativeCount: proto.Uint64(1), UpperBound: proto.Float64(math.Inf(1))},
								},
							},
						},
					},
				},
			},
			expectedBody: `# HELP gen_ai_client_token_usage Number of tokens processed.
# TYPE gen_ai_client_token_usage histogram
gen_ai_client_token_usage_bucket{gen_ai_operation_name="chat",gen_ai_provider_name="openai",gen_ai_request_model="qwen2.5:0.5b",gen_ai_response_model="qwen2.5:0.5b",gen_ai_token_type="input",otel_scope_name="envoyproxy/ai-gateway",otel_scope_schema_url="",otel_scope_version="",le="+Inf"} 1
gen_ai_client_token_usage_sum{gen_ai_operation_name="chat",gen_ai_provider_name="openai",gen_ai_request_model="qwen2.5:0.5b",gen_ai_response_model="qwen2.5:0.5b",gen_ai_token_type="input",otel_scope_name="envoyproxy/ai-gateway",otel_scope_schema_url="",otel_scope_version=""} 44
gen_ai_client_token_usage_count{gen_ai_operation_name="chat",gen_ai_provider_name="openai",gen_ai_request_model="qwen2.5:0.5b",gen_ai_response_model="qwen2.5:0.5b",gen_ai_token_type="input",otel_scope_name="envoyproxy/ai-gateway",otel_scope_schema_url="",otel_scope_version=""} 1
gen_ai_client_token_usage_bucket{gen_ai_operation_name="chat",gen_ai_provider_name="openai",gen_ai_request_model="qwen2.5:0.5b",gen_ai_response_model="qwen2.5:0.5b",gen_ai_token_type="output",otel_scope_name="envoyproxy/ai-gateway",otel_scope_schema_url="",otel_scope_version="",le="+Inf"} 1
gen_ai_client_token_usage_sum{gen_ai_operation_name="chat",gen_ai_provider_name="openai",gen_ai_request_model="qwen2.5:0.5b",gen_ai_response_model="qwen2.5:0.5b",gen_ai_token_type="output",otel_scope_name="envoyproxy/ai-gateway",otel_scope_schema_url="",otel_scope_version=""} 14
gen_ai_client_token_usage_count{gen_ai_operation_name="chat",gen_ai_provider_name="openai",gen_ai_request_model="qwen2.5:0.5b",gen_ai_response_model="qwen2.5:0.5b",gen_ai_token_type="output",otel_scope_name="envoyproxy/ai-gateway",otel_scope_schema_url="",otel_scope_version=""} 1
# HELP gen_ai_server_request_duration_seconds Generative AI server request duration such as time-to-last byte or last output token.
# TYPE gen_ai_server_request_duration_seconds histogram
gen_ai_server_request_duration_seconds_bucket{gen_ai_operation_name="chat",gen_ai_provider_name="openai",gen_ai_request_model="qwen2.5:0.5b",gen_ai_response_model="qwen2.5:0.5b",otel_scope_name="envoyproxy/ai-gateway",otel_scope_schema_url="",otel_scope_version="",le="+Inf"} 1
gen_ai_server_request_duration_seconds_sum{gen_ai_operation_name="chat",gen_ai_provider_name="openai",gen_ai_request_model="qwen2.5:0.5b",gen_ai_response_model="qwen2.5:0.5b",otel_scope_name="envoyproxy/ai-gateway",otel_scope_schema_url="",otel_scope_version=""} 10.808095311
gen_ai_server_request_duration_seconds_count{gen_ai_operation_name="chat",gen_ai_provider_name="openai",gen_ai_request_model="qwen2.5:0.5b",gen_ai_response_model="qwen2.5:0.5b",otel_scope_name="envoyproxy/ai-gateway",otel_scope_schema_url="",otel_scope_version=""} 1
`,
		},
		{
			name:           "no metrics - no requests made yet",
			metricFamilies: []*prometheusmodel.MetricFamily{},
			expectedBody:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lis, err := listen(t.Context(), t.Name(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer lis.Close() //nolint:errcheck

			mockHealthClient := &mockHealthClient{
				checkResp: &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING},
			}
			mockRegistry := &mockPrometheusGatherer{metricFamilies: tt.metricFamilies}

			s := startAdminServer(lis, slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})), mockRegistry, mockHealthClient)
			defer s.Shutdown(context.Background()) //nolint:errcheck

			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			s.Handler.ServeHTTP(rr, req)

			require.Equal(t, http.StatusOK, rr.Code)
			require.Equal(t, tt.expectedBody, rr.Body.String())
		})
	}
}

// erringConfigReceiver is a [filterapi.ConfigReceiver] whose loads fail while failing is set.
type erringConfigReceiver struct{ failing atomic.Bool }

func (r *erringConfigReceiver) LoadConfig(context.Context, *filterapi.Config) error {
	if r.failing.Load() {
		return errors.New("rejected")
	}
	return nil
}

func TestStartAdminServer_FilterConfigMetrics(t *testing.T) {
	promRegistry := prometheus.NewRegistry()
	promReader, err := otelprom.New(otelprom.WithRegisterer(promRegistry))
	require.NoError(t, err)
	t.Setenv("OTEL_SDK_DISABLED", "true")
	meter, metricsShutdown, err := metrics.NewMeterFromEnv(t.Context(), io.Discard, promReader)
	require.NoError(t, err)
	defer metricsShutdown(context.Background()) //nolint:errcheck

	lis, err := listen(t.Context(), t.Name(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := startAdminServer(lis, slog.New(slog.DiscardHandler), promRegistry, &mockHealthClient{})
	defer s.Shutdown(context.Background()) //nolint:errcheck

	// scrape returns the value of every filter config series by name, receiver and result.
	scrape := func(t *testing.T) map[string]float64 {
		t.Helper()
		rr := httptest.NewRecorder()
		s.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		require.Equal(t, http.StatusOK, rr.Code)
		parser := expfmt.NewTextParser(model.UTF8Validation)
		families, parseErr := parser.TextToMetricFamilies(rr.Body)
		require.NoError(t, parseErr)
		series := map[string]float64{}
		for name, family := range families {
			if !strings.HasPrefix(name, "filter_config_") {
				continue
			}
			for _, m := range family.Metric {
				key := name
				for _, l := range m.Label {
					if l.GetName() == "receiver" || l.GetName() == "result" {
						key += " " + l.GetValue()
					}
				}
				series[key] = m.GetCounter().GetValue() + m.GetGauge().GetValue()
			}
		}
		return series
	}

	synctest.Test(t, func(t *testing.T) {
		const tick = 5 * time.Second
		bundleDir := t.TempDir()
		publish := func() {
			raw := []byte("version: dev\n")
			index, indexErr := filterapi.MarshalConfigBundleIndex(&filterapi.ConfigBundleIndex{
				Checksum: filterapi.ConfigBundleChecksum(raw),
				Parts:    []filterapi.ConfigBundlePart{{Name: "part", Path: "part"}},
			})
			require.NoError(t, indexErr)
			for name, content := range map[string][]byte{"part": raw, filterapi.ConfigBundleIndexFileName: index} {
				path := filepath.Join(bundleDir, name)
				require.NoError(t, os.WriteFile(path, content, 0o600))
				require.NoError(t, os.Chtimes(path, time.Now(), time.Now()))
			}
		}
		// The clock is the fake one of the synctest bubble, so this does not wait and runs exactly one tick.
		nextTick := func() {
			time.Sleep(tick)
			synctest.Wait()
		}

		publish()
		start := float64(time.Now().Unix())
		extprocReceiver, mcpReceiver := &erringConfigReceiver{}, &erringConfigReceiver{}
		l := slog.New(slog.DiscardHandler)
		require.NoError(t, filterapi.StartConfigBundleWatcher(t.Context(), bundleDir, extprocReceiver, l, tick,
			metrics.NewFilterConfigLoad(meter, metrics.FilterConfigReceiverExtProc)))
		require.NoError(t, filterapi.StartConfigBundleWatcher(t.Context(), bundleDir, mcpReceiver, l, tick,
			metrics.NewFilterConfigLoad(meter, metrics.FilterConfigReceiverMCP)))

		const (
			loads       = "filter_config_loads_total"
			lastSuccess = "filter_config_last_successful_load_timestamp_seconds"
		)
		expected := map[string]float64{
			loads + " extproc success": 1,
			loads + " mcp success":     1,
			lastSuccess + " extproc":   start,
			lastSuccess + " mcp":       start,
		}
		require.Equal(t, expected, scrape(t))
		nextTick()
		require.Equal(t, expected, scrape(t), "an unchanged config")

		// Only the extproc rejects the new config, on two ticks.
		extprocReceiver.failing.Store(true)
		publish()
		nextTick()
		nextTick()
		expected[loads+" extproc error"] = 2
		expected[loads+" mcp success"] = 2
		expected[lastSuccess+" mcp"] = start + 2*tick.Seconds()
		require.Equal(t, expected, scrape(t), "a config that the extproc rejects")

		extprocReceiver.failing.Store(false)
		nextTick()
		expected[loads+" extproc success"] = 2
		expected[lastSuccess+" extproc"] = start + 4*tick.Seconds()
		require.Equal(t, expected, scrape(t), "the recovery")
	})
}

func TestStartAdminServer_Health(t *testing.T) {
	tests := []struct {
		name               string
		healthClient       *mockHealthClient
		expectedStatusCode int
		expectedBody       string
	}{
		{
			name: "healthy - ExternalProcessorServer is serving",
			healthClient: &mockHealthClient{
				checkResp: &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING},
			},
			expectedStatusCode: http.StatusOK,
			expectedBody:       "OK\n",
		},
		{
			name: "unhealthy - ExternalProcessorServer not serving",
			healthClient: &mockHealthClient{
				checkResp: &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_NOT_SERVING},
			},
			expectedStatusCode: http.StatusInternalServerError,
			expectedBody:       "unhealthy status: NOT_SERVING\n",
		},
		{
			name: "error - ExternalProcessorServer check RPC failed",
			healthClient: &mockHealthClient{
				checkErr: fmt.Errorf("connection refused"),
			},
			expectedStatusCode: http.StatusInternalServerError,
			expectedBody:       "health check RPC failed: connection refused\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lis, err := listen(t.Context(), t.Name(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer lis.Close() //nolint:errcheck

			mockRegistry := &mockPrometheusGatherer{metricFamilies: []*prometheusmodel.MetricFamily{}}
			s := startAdminServer(lis, slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{})), mockRegistry, tt.healthClient)
			defer s.Shutdown(context.Background()) //nolint:errcheck

			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/health", nil)
			s.Handler.ServeHTTP(rr, req)

			require.Equal(t, tt.expectedStatusCode, rr.Code)
			require.Equal(t, tt.expectedBody, rr.Body.String())
		})
	}
}

type mockPrometheusGatherer struct {
	metricFamilies []*prometheusmodel.MetricFamily
}

func (m *mockPrometheusGatherer) Gather() ([]*prometheusmodel.MetricFamily, error) {
	return m.metricFamilies, nil
}

type mockHealthClient struct {
	checkResp *grpc_health_v1.HealthCheckResponse
	checkErr  error
}

func (m *mockHealthClient) Check(context.Context, *grpc_health_v1.HealthCheckRequest, ...grpc.CallOption) (*grpc_health_v1.HealthCheckResponse, error) {
	if m.checkErr != nil {
		return nil, m.checkErr
	}
	return m.checkResp, nil
}

func (m *mockHealthClient) List(context.Context, *grpc_health_v1.HealthListRequest, ...grpc.CallOption) (*grpc_health_v1.HealthListResponse, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockHealthClient) Watch(context.Context, *grpc_health_v1.HealthCheckRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[grpc_health_v1.HealthCheckResponse], error) {
	return nil, fmt.Errorf("not implemented")
}

func TestNewGrpcClient(t *testing.T) {
	tests := []struct {
		name          string
		setupListener func(t *testing.T) net.Addr
		opts          []grpc.DialOption
		expectedError string
	}{
		{
			name: "tcp listener",
			setupListener: func(t *testing.T) net.Addr {
				lis, err := listen(t.Context(), t.Name(), "tcp", "127.0.0.1:0")
				require.NoError(t, err)
				t.Cleanup(func() { lis.Close() })
				return lis.Addr()
			},
		},
		{
			name: "unix listener",
			setupListener: func(t *testing.T) net.Addr {
				unixPath := t.TempDir() + "/test.sock"
				lis, err := listen(t.Context(), t.Name(), "unix", unixPath)
				require.NoError(t, err)
				t.Cleanup(func() { lis.Close() })
				return lis.Addr()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr := tt.setupListener(t)

			conn, err := newGrpcClient(addr, tt.opts...)

			if tt.expectedError != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.expectedError)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, conn)
			defer conn.Close()
		})
	}
}
