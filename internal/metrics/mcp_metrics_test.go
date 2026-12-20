// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package metrics

import (
	"net/http"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"

	"github.com/envoyproxy/ai-gateway/internal/testing/testotel"
)

func TestNewMCP(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, nil, false)
	require.NotNil(t, m)
}

func TestRecordMetricWithCustomAttributes(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, map[string]string{
		"x-tracing-enrichment-user-region": "user.region",
		"agent-session-id":                 "session.id",
		"CustomAttr":                       "custom.attr",
	}, false)
	require.NotNil(t, m)

	req, err := http.NewRequest("GET", "https://example.com", nil)
	require.NoError(t, err)
	req.Header.Set("X-Tracing-Enrichment-User-Region", "us-east-1") // should be included in metrics
	req.Header.Set("X-Other-Attr", "other")                         // should be ignored
	req.Header.Set("agent-session-id", "123")                       // should be ignored as the value in the metadata takes precedence

	m = m.WithRequestAttributes(req)

	startAt := time.Now().Add(-1 * time.Minute)
	m.RecordRequestDuration(t.Context(), startAt, &mcpsdk.InitializeParams{
		Meta: map[string]any{
			"Agent-Session-Id": "sess-4567", // alphabetical order wins when multiple values match case-insensitively
			"agent-session-id": "sess-1234",
			"customattr":       "custom-value1", // exact match should win over case-insensitive match
			"CustomAttr":       "custom-value2",
		},
	})

	count, sum := testotel.GetHistogramValues(t, mr, mcpRequestDuration,
		attribute.NewSet(
			attribute.String("user.region", "us-east-1"),
			attribute.String("session.id", "sess-4567"),
			attribute.String("custom.attr", "custom-value2"),
		))
	require.Equal(t, uint64(1), count)
	require.Equal(t, 60, int(sum))
}

func TestRecordRequestDuration(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, nil, false)
	require.NotNil(t, m)
	startAt := time.Now().Add(-1 * time.Minute)
	m.RecordRequestDuration(t.Context(), startAt, nil)

	count, sum := testotel.GetHistogramValues(t, mr, mcpRequestDuration, attribute.NewSet())
	require.Equal(t, uint64(1), count)
	require.Equal(t, 60, int(sum))
}

func TestRecordRequestErrorDuration(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, nil, false)
	require.NotNil(t, m)
	startAt := time.Now().Add(-30 * time.Second)
	m.RecordRequestErrorDuration(t.Context(), startAt, MCPErrorUnsupportedProtocolVersion, nil)

	count, sum := testotel.GetHistogramValues(t, mr, mcpRequestDuration, attribute.NewSet(
		attribute.Key(mcpAttributeErrorType).String(string(MCPErrorUnsupportedProtocolVersion)),
	))
	require.Equal(t, uint64(1), count)
	require.Equal(t, 30, int(sum))
}

func TestRecordMethodCount(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, nil, false)
	require.NotNil(t, m)

	m.RecordMethodCount(t.Context(), "test_method_name", nil)
	attrs := attribute.NewSet(
		attribute.Key(mcpAttributeMethodName).String("test_method_name"),
		attribute.Key(mcpAttributeStatusName).String(string(MCPStatusSuccess)),
	)
	val := testotel.GetCounterValue(t, mr, mcpMethodCount, attrs)
	require.Equal(t, float64(1), val)

	m.RecordMethodErrorCount(t.Context(), "test_method_name", nil, MCPStatusError)
	attrs = attribute.NewSet(
		attribute.Key(mcpAttributeMethodName).String("test_method_name"),
		attribute.Key(mcpAttributeStatusName).String(string(MCPStatusError)),
	)
	val = testotel.GetCounterValue(t, mr, mcpMethodCount, attrs)
	require.Equal(t, float64(1), val)
}

func TestRecordMethodCountToolName(t *testing.T) {
	tests := []struct {
		name     string
		enabled  bool
		method   string
		toolName string
		wantTool bool
	}{
		{name: "enabled tools/call", enabled: true, method: "tools/call", toolName: "sum", wantTool: true},
		{name: "disabled tools/call", enabled: false, method: "tools/call", toolName: "sum"},
		{name: "enabled other method", enabled: true, method: "prompts/get", toolName: "sum"},
		{name: "enabled missing tool name", enabled: true, method: "tools/call"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mr := metric.NewManualReader()
			meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")
			m := NewMCP(meter, nil, tc.enabled).WithToolName(tc.toolName).WithBackend("backend1")

			m.RecordMethodCount(t.Context(), tc.method, nil)
			m.RecordMethodErrorCount(t.Context(), tc.method, nil, MCPStatusFailed)

			for _, status := range []MCPStatusType{MCPStatusSuccess, MCPStatusFailed} {
				attrs := []attribute.KeyValue{
					attribute.String(mcpAttributeBackend, "backend1"),
					attribute.String(mcpAttributeMethodName, tc.method),
					attribute.String(mcpAttributeStatusName, string(status)),
				}
				if tc.wantTool {
					attrs = append(attrs, attribute.String(mcpAttributeToolName, tc.toolName))
				}
				val := testotel.GetCounterValue(t, mr, mcpMethodCount, attribute.NewSet(attrs...))
				require.Equal(t, float64(1), val)
			}
		})
	}
}

func TestWithToolNameDoesNotLeak(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")
	base := NewMCP(meter, nil, true)

	base.WithToolName("sum").RecordMethodCount(t.Context(), "tools/call", nil)
	base.RecordMethodCount(t.Context(), "tools/call", nil)

	withTool := attribute.NewSet(
		attribute.String(mcpAttributeMethodName, "tools/call"),
		attribute.String(mcpAttributeStatusName, string(MCPStatusSuccess)),
		attribute.String(mcpAttributeToolName, "sum"),
	)
	withoutTool := attribute.NewSet(
		attribute.String(mcpAttributeMethodName, "tools/call"),
		attribute.String(mcpAttributeStatusName, string(MCPStatusSuccess)),
	)
	require.Equal(t, float64(1), testotel.GetCounterValue(t, mr, mcpMethodCount, withTool))
	require.Equal(t, float64(1), testotel.GetCounterValue(t, mr, mcpMethodCount, withoutTool))
}

func TestRecordInitializationDuration(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, nil, false)
	require.NotNil(t, m)

	startAt := time.Now().Add(-45 * time.Second)
	m.RecordInitializationDuration(t.Context(), startAt, nil)

	count, sum := testotel.GetHistogramValues(t, mr, mcpInitializationDuration, attribute.NewSet())
	require.Equal(t, uint64(1), count)
	require.Equal(t, 45, int(sum))
}

func TestRecordCapabilitiesNegotiated(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, nil, false)
	require.NotNil(t, m)

	m.RecordClientCapabilities(t.Context(), &mcpsdk.ClientCapabilities{
		Experimental: map[string]any{
			"exp1": struct{}{},
			"exp2": struct{}{},
		},
		Roots: struct {
			ListChanged bool "json:\"listChanged,omitempty\""
		}{ListChanged: true},
		Sampling: &mcpsdk.SamplingCapabilities{},
	}, nil)
	m.RecordServerCapabilities(t.Context(), &mcpsdk.ServerCapabilities{
		Experimental: map[string]any{
			"exp1": struct{}{},
		},
		Completions: &mcpsdk.CompletionCapabilities{},
		Logging:     &mcpsdk.LoggingCapabilities{},
		Prompts:     &mcpsdk.PromptCapabilities{ListChanged: true},
		Resources:   &mcpsdk.ResourceCapabilities{ListChanged: true, Subscribe: true},
		Tools:       &mcpsdk.ToolCapabilities{ListChanged: true},
	}, nil)
	require.Equal(t, float64(2), testotel.GetCounterValue(t, mr, mcpCapabilitiesNegotiated, attribute.NewSet(
		attribute.Key(mcpAttributeCapabilityType).String(string(mcpCapabilityTypeExperimental)),
		attribute.Key(mcpAttributeCapabilitySide).String(string(mcpCapabilitySideClient)),
	)))
	require.Equal(t, float64(1), testotel.GetCounterValue(t, mr, mcpCapabilitiesNegotiated, attribute.NewSet(
		attribute.Key(mcpAttributeCapabilityType).String(string(mcpCapabilityTypeRoots)),
		attribute.Key(mcpAttributeCapabilitySide).String(string(mcpCapabilitySideClient)),
	)))

	require.Equal(t, float64(1), testotel.GetCounterValue(t, mr, mcpCapabilitiesNegotiated, attribute.NewSet(
		attribute.Key(mcpAttributeCapabilityType).String(string(mcpCapabilityTypeSampling)),
		attribute.Key(mcpAttributeCapabilitySide).String(string(mcpCapabilitySideClient)),
	)))

	for _, serverCapability := range []mcpCapabilityType{
		mcpCapabilityTypeExperimental,
		mcpCapabilityTypeCompletions,
		mcpCapabilityTypePrompts,
		mcpCapabilityTypeResources,
		mcpCapabilityTypeTools,
	} {
		require.Equal(t, float64(1), testotel.GetCounterValue(t, mr, mcpCapabilitiesNegotiated, attribute.NewSet(
			attribute.Key(mcpAttributeCapabilityType).String(string(serverCapability)),
			attribute.Key(mcpAttributeCapabilitySide).String(string(mcpCapabilitySideServer)),
		)))
	}
}

func TestRecordProgressNotifications(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, nil, false)
	require.NotNil(t, m)

	m.RecordProgress(t.Context(), nil)
	val := testotel.GetCounterValue(t, mr, mpcProgressNotifications, attribute.NewSet())
	require.Equal(t, float64(1), val)

	m.RecordProgress(t.Context(), nil)
	val = testotel.GetCounterValue(t, mr, mpcProgressNotifications, attribute.NewSet())
	require.Equal(t, float64(2), val)
}

func TestWithBackend(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, nil, false)
	require.NotNil(t, m)

	// Record metrics with backend label
	mWithBackend := m.WithBackend("test-backend")
	startAt := time.Now().Add(-1 * time.Minute)
	mWithBackend.RecordRequestDuration(t.Context(), startAt, nil)

	count, sum := testotel.GetHistogramValues(t, mr, mcpRequestDuration,
		attribute.NewSet(
			attribute.String(mcpAttributeBackend, "test-backend"),
		))
	require.Equal(t, uint64(1), count)
	require.Equal(t, 60, int(sum))

	// Test method count with backend
	mWithBackend.RecordMethodCount(t.Context(), "tools/call", nil)
	attrs := attribute.NewSet(
		attribute.String(mcpAttributeBackend, "test-backend"),
		attribute.Key(mcpAttributeMethodName).String("tools/call"),
		attribute.Key(mcpAttributeStatusName).String(string(MCPStatusSuccess)),
	)
	val := testotel.GetCounterValue(t, mr, mcpMethodCount, attrs)
	require.Equal(t, float64(1), val)

	// Test initialization duration with backend
	mWithBackend2 := m.WithBackend("another-backend")
	initStart := time.Now().Add(-30 * time.Second)
	mWithBackend2.RecordInitializationDuration(t.Context(), initStart, nil)

	count, sum = testotel.GetHistogramValues(t, mr, mcpInitializationDuration,
		attribute.NewSet(
			attribute.String(mcpAttributeBackend, "another-backend"),
		))
	require.Equal(t, uint64(1), count)
	require.Equal(t, 30, int(sum))
}

func TestWithBackendAndRequestAttributes(t *testing.T) {
	mr := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(mr)).Meter("test")

	m := NewMCP(meter, map[string]string{
		"x-region": "user.region",
	}, false)
	require.NotNil(t, m)

	req, err := http.NewRequest("GET", "https://example.com", nil)
	require.NoError(t, err)
	req.Header.Set("X-Region", "us-west-2")

	// Chain WithRequestAttributes and WithBackend
	mWithAttrs := m.WithRequestAttributes(req).WithBackend("backend-1")

	startAt := time.Now().Add(-20 * time.Second)
	mWithAttrs.RecordRequestDuration(t.Context(), startAt, nil)

	count, sum := testotel.GetHistogramValues(t, mr, mcpRequestDuration,
		attribute.NewSet(
			attribute.String("user.region", "us-west-2"),
			attribute.String(mcpAttributeBackend, "backend-1"),
		))
	require.Equal(t, uint64(1), count)
	require.Equal(t, 20, int(sum))
}
