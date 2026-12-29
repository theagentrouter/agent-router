// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"log/slog"
	"testing"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

func TestMessageThreads(t *testing.T) {
	const (
		create      = `{"type":"create"}`
		continued   = `{"type":"continue","previous_message_id":"msg_1"}`
		threadsBeta = "message-threads-2026-08-12"
		otherBeta   = "context-1m-2025-08-07"
	)
	filter := func(mode string, values ...string) []filterapi.HTTPHeaderValueFilter {
		return []filterapi.HTTPHeaderValueFilter{{Name: "anthropic-beta", Mode: mode, Values: values}}
	}
	messages := NewFactory(&mockMetricsFactory{}, tracingapi.NoopMessageTracer{}, endpointspec.MessagesEndpointSpec{})
	for _, tc := range []struct {
		name        string
		schema      filterapi.APISchemaName
		thread      string
		betas       string
		filters     []filterapi.HTTPHeaderValueFilter
		wantRefused bool
	}{
		{name: "OpenAI, create", schema: filterapi.APISchemaOpenAI, thread: create, betas: threadsBeta, wantRefused: true},
		{name: "OpenAI, continue", schema: filterapi.APISchemaOpenAI, thread: continued, betas: threadsBeta, wantRefused: true},
		{name: "OpenAI, null", schema: filterapi.APISchemaOpenAI, thread: "null"},
		{name: "AWSBedrock, create", schema: filterapi.APISchemaAWSBedrock, thread: create, betas: threadsBeta, wantRefused: true},
		{name: "AWSBedrock, continue", schema: filterapi.APISchemaAWSBedrock, thread: continued, betas: threadsBeta, wantRefused: true},
		{name: "AWSBedrock, null", schema: filterapi.APISchemaAWSBedrock, thread: "null"},
		{name: "Anthropic", schema: filterapi.APISchemaAnthropic, thread: continued, betas: threadsBeta},
		{name: "AWSAnthropic, built-in list", schema: filterapi.APISchemaAWSAnthropic, thread: create, betas: threadsBeta, wantRefused: true},
		{name: "AWSAnthropic, built-in list, null", schema: filterapi.APISchemaAWSAnthropic, thread: "null", betas: threadsBeta},
		{
			name: "AWSAnthropic, filter drops the beta", schema: filterapi.APISchemaAWSAnthropic, thread: continued,
			betas: otherBeta + "," + threadsBeta, filters: filter("Allowlist", otherBeta), wantRefused: true,
		},
		{
			name: "AWSAnthropic, filter keeps the beta", schema: filterapi.APISchemaAWSAnthropic, thread: continued,
			betas: otherBeta + "," + threadsBeta, filters: filter("Denylist", otherBeta),
		},
		{name: "AWSAnthropic, sent without the beta", schema: filterapi.APISchemaAWSAnthropic, thread: create, betas: otherBeta},
		{name: "GCPAnthropic, no filter", schema: filterapi.APISchemaGCPAnthropic, thread: continued, betas: threadsBeta},
		{
			name: "GCPAnthropic, filter drops the beta", schema: filterapi.APISchemaGCPAnthropic, thread: create,
			betas: threadsBeta, filters: filter("Denylist", threadsBeta), wantRefused: true,
		},
		{
			name: "GCPAnthropic, filter keeps the beta", schema: filterapi.APISchemaGCPAnthropic, thread: create,
			betas: otherBeta + "," + threadsBeta, filters: filter("Denylist", otherBeta),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"alias","max_tokens":100,"messages":[{"role":"user","content":"Hello"}],"thread":` + tc.thread + `}`)
			cfg := &filterapi.RuntimeConfig{}
			headers := func() map[string]string {
				return map[string]string{
					":path": "/v1/messages", ":method": "POST", "content-type": "application/json", "anthropic-beta": tc.betas,
				}
			}
			router, err := messages(cfg, headers(), slog.Default(), false, false)
			require.NoError(t, err)
			resp, err := router.ProcessRequestBody(t.Context(), &extprocv3.HttpBody{Body: body, EndOfStream: true})
			require.NoError(t, err)
			require.Nil(t, resp.GetImmediateResponse())

			upstream, err := messages(cfg, headers(), slog.Default(), true, false)
			require.NoError(t, err)
			backend := &filterapi.RuntimeBackend{Backend: &filterapi.Backend{
				Name:               "upstream",
				Schema:             filterapi.VersionedAPISchema{Name: tc.schema, Version: "vertex-2023-10-16"},
				HeaderValueFilters: tc.filters,
			}}
			require.NoError(t, upstream.SetBackend(t.Context(), backend, "route", router))
			resp, err = upstream.ProcessRequestHeaders(t.Context(), nil)
			require.NoError(t, err)

			if tc.wantRefused {
				refusal := resp.GetImmediateResponse()
				require.NotNil(t, refusal)
				require.Equal(t, typev3.StatusCode_BadRequest, refusal.Status.Code)
				require.JSONEq(t, `{"type":"error","error":{"type":"invalid_request_error","code":"400",`+
					`"message":"invalid request body: the backend does not support message threads, send the whole conversation without thread",`+
					`"details":{"error_code":"thread_unsupported_request"}}}`, string(refusal.Body))
				return
			}
			require.Nil(t, resp.GetImmediateResponse())
			sent := resp.GetRequestHeaders().GetResponse().GetBodyMutation().GetBody()
			if sent == nil {
				sent = body
			}
			switch tc.schema {
			case filterapi.APISchemaOpenAI, filterapi.APISchemaAWSBedrock:
				require.False(t, gjson.GetBytes(sent, "thread").Exists())
			default:
				require.JSONEq(t, tc.thread, gjson.GetBytes(sent, "thread").Raw)
			}
		})
	}
}
