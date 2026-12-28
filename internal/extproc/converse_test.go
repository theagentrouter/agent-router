// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"log/slog"
	"net/http"
	"testing"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"

	awsbedrockschema "github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

type converseRouterFilter = routerProcessor[awsbedrockschema.ConverseRequest, awsbedrockschema.ConverseResponse, awsbedrockschema.ConverseStreamEvent, endpointspec.ConverseEndpointSpec]

func TestNewConverseFactory(t *testing.T) {
	factory := NewConverseFactory("/aws-bedrock", &mockMetricsFactory{}, tracingapi.NoopConverseTracer{})
	newProc := func(method, path string, upstream bool) (Processor, error) {
		return factory(&filterapi.RuntimeConfig{}, map[string]string{":method": method, ":path": path}, slog.New(slog.DiscardHandler), upstream, false)
	}

	t.Run("converse", func(t *testing.T) {
		p, err := newProc(http.MethodPost, "/aws-bedrock/model/m/converse", false)
		require.NoError(t, err)
		require.NotNil(t, p)
	})
	t.Run("converse-stream with query", func(t *testing.T) {
		p, err := newProc(http.MethodPost, "/aws-bedrock/model/m/converse-stream?x=1", false)
		require.NoError(t, err)
		require.NotNil(t, p)
	})
	for _, tc := range []struct{ name, method, path string }{
		{"wrong method", http.MethodGet, "/aws-bedrock/model/m/converse"},
		{"other operation", http.MethodPost, "/aws-bedrock/model/m/invoke"},
		{"empty model", http.MethodPost, "/aws-bedrock/model//converse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := newProc(tc.method, tc.path, false)
			require.ErrorIs(t, err, errNoProcessor)
			require.Nil(t, p)
		})
	}
	t.Run("upstream does not parse the path", func(t *testing.T) {
		p, err := newProc(http.MethodGet, "/aws-bedrock/model/m/invoke", true)
		require.NoError(t, err)
		require.NotNil(t, p)
	})
}

func TestNewConverseFactory_routerProcessRequestBody(t *testing.T) {
	factory := NewConverseFactory("/aws-bedrock", &mockMetricsFactory{}, tracingapi.NoopConverseTracer{})
	newRouter := func(t *testing.T) Processor {
		p, err := factory(&filterapi.RuntimeConfig{}, map[string]string{
			":method": http.MethodPost, ":path": "/aws-bedrock/model/m/converse-stream",
		}, slog.New(slog.DiscardHandler), false, false)
		require.NoError(t, err)
		return p
	}

	t.Run("valid body", func(t *testing.T) {
		resp, err := newRouter(t).ProcessRequestBody(t.Context(), &extprocv3.HttpBody{
			Body: []byte(`{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`),
		})
		require.NoError(t, err)
		common := resp.GetRequestBody().GetResponse()
		require.True(t, common.ClearRouteCache)
		var model string
		for _, h := range common.GetHeaderMutation().GetSetHeaders() {
			if h.GetHeader().GetKey() == internalapi.ModelNameHeaderKeyDefault {
				model = string(h.GetHeader().GetRawValue())
			}
		}
		require.Equal(t, "m", model)
	})

	t.Run("invalid JSON", func(t *testing.T) {
		resp, err := newRouter(t).ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(`{`)})
		require.NoError(t, err)
		require.EqualValues(t, 400, resp.GetImmediateResponse().GetStatus().GetCode())
	})
}

func TestNewConverseFactory_streamFlag(t *testing.T) {
	factory := NewConverseFactory("/aws-bedrock", &mockMetricsFactory{}, tracingapi.NoopConverseTracer{})
	for _, tc := range []struct {
		action     string
		wantStream bool
	}{
		{"converse", false},
		{"converse-stream", true},
	} {
		t.Run(tc.action, func(t *testing.T) {
			path := "/aws-bedrock/model/m/" + tc.action
			headers := map[string]string{":method": http.MethodPost, ":path": path}
			logger := slog.New(slog.DiscardHandler)
			cfg := &filterapi.RuntimeConfig{}

			router, err := factory(cfg, headers, logger, false, false)
			require.NoError(t, err)
			_, err = router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: []byte(`{}`)})
			require.NoError(t, err)
			require.Equal(t, tc.wantStream, router.(*converseRouterFilter).stream)

			upstream, err := factory(cfg, map[string]string{":path": "/model/m/" + tc.action}, logger, true, false)
			require.NoError(t, err)
			require.NoError(t, upstream.SetBackend(t.Context(), &filterapi.RuntimeBackend{
				Backend: &filterapi.Backend{Name: "b", Schema: filterapi.VersionedAPISchema{Name: filterapi.APISchemaAWSBedrock}},
			}, "route", router))
			resp, err := upstream.ProcessRequestHeaders(t.Context(), nil)
			require.NoError(t, err)
			var gotPath string
			for _, h := range resp.GetRequestHeaders().GetResponse().GetHeaderMutation().GetSetHeaders() {
				if h.GetHeader().GetKey() == ":path" {
					gotPath = string(h.GetHeader().GetRawValue())
				}
			}
			require.Equal(t, "/model/m/"+tc.action, gotPath)
		})
	}
}
