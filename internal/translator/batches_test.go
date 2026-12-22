// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

func TestOpenAIBatchesTranslators_Identity(t *testing.T) {
	translators := map[string]BatchesTranslator{
		"create":   &openAIBatchCreateTranslator{},
		"retrieve": &openAIBatchRetrieveTranslator{},
		"cancel":   &openAIBatchCancelTranslator{},
		"list":     &openAIBatchListTranslator{},
	}

	for op, tr := range translators {
		t.Run(op+"/ResponseHeaders is a no-op", func(t *testing.T) {
			hdrs, err := tr.ResponseHeaders(map[string]string{"content-type": "application/json"})
			require.NoError(t, err)
			require.Nil(t, hdrs)
		})

		t.Run(op+"/ResponseBody passes through with zero usage", func(t *testing.T) {
			hdrs, body, usage, model, err := tr.ResponseBody(
				map[string]string{}, bytes.NewReader([]byte(`{"id":"batch_native"}`)), true, nil)
			require.NoError(t, err)
			require.Nil(t, hdrs)
			require.Nil(t, body)
			require.Equal(t, metrics.TokenUsage{}, usage)
			require.Empty(t, model)
		})

		t.Run(op+"/ResponseError is a no-op", func(t *testing.T) {
			hdrs, body, err := tr.ResponseError(map[string]string{}, bytes.NewReader([]byte(`{"error":{}}`)))
			require.NoError(t, err)
			require.Nil(t, hdrs)
			require.Nil(t, body)
		})
	}
}

func TestNewBatchTranslators(t *testing.T) {
	type opCase struct {
		newTranslator func(filterapi.VersionedAPISchema) (BatchesTranslator, error)
		wantType      BatchesTranslator
		wantGCPType   BatchesTranslator
	}
	ops := map[string]opCase{
		"create":   {NewBatchCreateTranslator, &openAIBatchCreateTranslator{}, &openAIToGCPVertexAIBatchCreateTranslator{}},
		"retrieve": {NewBatchRetrieveTranslator, &openAIBatchRetrieveTranslator{}, &openAIToGCPVertexAIBatchRetrieveTranslator{}},
		"cancel":   {NewBatchCancelTranslator, &openAIBatchCancelTranslator{}, &openAIToGCPVertexAIBatchCancelTranslator{}},
		"list":     {NewBatchListTranslator, &openAIBatchListTranslator{}, &openAIToGCPVertexAIBatchListTranslator{}},
	}

	openAISchemas := []filterapi.VersionedAPISchema{
		{Name: filterapi.APISchemaOpenAI},
		{Name: filterapi.APISchemaOpenAI, Prefix: "v1"},
	}
	unsupportedSchemas := []filterapi.VersionedAPISchema{
		{Name: filterapi.APISchemaAWSBedrock},
		{Name: filterapi.APISchemaAzureOpenAI},
		{Name: filterapi.APISchemaGCPAnthropic},
		{Name: filterapi.APISchemaAnthropic},
		{Name: filterapi.APISchemaAWSAnthropic},
		{Name: filterapi.APISchemaCohere},
	}

	for op, tc := range ops {
		for _, schema := range openAISchemas {
			t.Run(op+"/openai returns its own concrete identity", func(t *testing.T) {
				tr, err := tc.newTranslator(schema)
				require.NoError(t, err)
				require.IsType(t, tc.wantType, tr)
			})
		}
		t.Run(op+"/gcp vertex ai returns its translator", func(t *testing.T) {
			tr, err := tc.newTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaGCPVertexAI})
			require.NoError(t, err)
			require.IsType(t, tc.wantGCPType, tr)
		})
		for _, schema := range unsupportedSchemas {
			t.Run(op+"/"+string(schema.Name)+" fails closed", func(t *testing.T) {
				tr, err := tc.newTranslator(schema)
				require.Error(t, err)
				require.Nil(t, tr)
				require.Contains(t, err.Error(), "unsupported API schema for batches")
			})
		}
	}
}

func TestOpenAIBatchCreateTranslator_AcceptsAllEndpoints(t *testing.T) {
	tr, err := NewBatchCreateTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI})
	require.NoError(t, err)
	for _, ep := range []openai.BatchNewParamsEndpoint{
		openai.BatchNewParamsEndpointV1ChatCompletions,
		openai.BatchNewParamsEndpointV1Embeddings,
		openai.BatchNewParamsEndpointV1Completions,
		openai.BatchNewParamsEndpointV1Responses,
		openai.BatchNewParamsEndpointV1Moderations,
		openai.BatchNewParamsEndpointV1ImagesGenerations,
		openai.BatchNewParamsEndpointV1ImagesEdits,
		openai.BatchNewParamsEndpointV1Videos,
		"/v1/not-yet-known",
	} {
		hdrs, body, err := tr.RequestBody([]byte(`{}`), &BatchesRequest{Endpoint: ep}, false)
		require.NoError(t, err, ep)
		require.Equal(t, []internalapi.Header{{":path", "/batches"}}, hdrs)
		require.Nil(t, body)
	}
}

func TestOpenAIBatchesTranslators_RequestPathPrefix(t *testing.T) {
	type tc struct {
		newTranslator func(filterapi.VersionedAPISchema) (BatchesTranslator, error)
		req           BatchesRequest
		wantSuffix    string
	}
	ops := map[string]tc{
		"create":   {NewBatchCreateTranslator, BatchesRequest{Path: "/v1/batches", Method: "POST"}, "/batches"},
		"retrieve": {NewBatchRetrieveTranslator, BatchesRequest{NativeID: "batch_n", Path: "/v1/batches/batch_n"}, "/batches/batch_n"},
		"cancel":   {NewBatchCancelTranslator, BatchesRequest{NativeID: "batch_n", Path: "/v1/batches/batch_n/cancel"}, "/batches/batch_n/cancel"},
		"list":     {NewBatchListTranslator, BatchesRequest{Path: "/v1/batches?after=batch_n&limit=2", Query: "?after=batch_n&limit=2"}, "/batches?after=batch_n&limit=2"},
	}
	prefixes := map[string]string{"": "", "v1": "/v1", "/v1beta/openai": "/v1beta/openai", "/compatibility/v1/": "/compatibility/v1"}
	for op, c := range ops {
		for prefix, wantPrefix := range prefixes {
			t.Run(op+"/prefix="+prefix, func(t *testing.T) {
				tr, err := c.newTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: prefix})
				require.NoError(t, err)
				req := c.req
				hdrs, body, err := tr.RequestBody([]byte("ignored"), &req, false)
				require.NoError(t, err)
				require.Nil(t, body)
				require.Equal(t, []internalapi.Header{{":path", wantPrefix + c.wantSuffix}}, hdrs)
			})
		}
	}
}

func TestOpenAIBatchCreateTranslator_StripsExtensionFields(t *testing.T) {
	tr, err := NewBatchCreateTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: "v1"})
	require.NoError(t, err)
	raw := []byte(`{"input_file_id":"file-1","endpoint":"/v1/chat/completions","completion_window":"24h",` +
		`"model":"gpt-4o","output_uri_prefix":"gs://b/o/","display_name":"d","labels":{"a":"b"},"metadata":{"k":"v"}}`)
	hdrs, body, err := tr.RequestBody(raw, &BatchesRequest{Path: "/v1/batches"}, false)
	require.NoError(t, err)
	require.Equal(t, []internalapi.Header{{":path", "/v1/batches"}}, hdrs)
	require.JSONEq(t, `{"input_file_id":"file-1","endpoint":"/v1/chat/completions","completion_window":"24h","metadata":{"k":"v"}}`, string(body))
}

func TestOpenAIBatchesTranslators_EscapeNativeID(t *testing.T) {
	for op, tc := range map[string]struct {
		newTranslator func(filterapi.VersionedAPISchema) (BatchesTranslator, error)
		suffix        string
	}{
		"retrieve": {NewBatchRetrieveTranslator, ""},
		"cancel":   {NewBatchCancelTranslator, "/cancel"},
	} {
		for nativeID, escaped := range map[string]string{
			"batch-1?x=y":  "batch-1%3Fx=y",
			"batch-1#frag": "batch-1%23frag",
			"batch 1":      "batch%201",
			"batch-é":      "batch-%C3%A9",
		} {
			t.Run(op+"/"+nativeID, func(t *testing.T) {
				tr, err := tc.newTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: "/compat/v1"})
				require.NoError(t, err)
				req := &BatchesRequest{NativeID: nativeID, Path: "/v1/batches/" + escaped + tc.suffix + "?tag=a%2Fb"}
				headers, body, err := tr.RequestBody(nil, req, false)
				require.NoError(t, err)
				require.Nil(t, body)
				require.Equal(t, []internalapi.Header{{":path", "/compat/v1/batches/" + escaped + tc.suffix + "?tag=a%2Fb"}}, headers)
			})
		}
	}
}

func TestOpenAIBatchCreateTranslator_RejectsStorageURIInput(t *testing.T) {
	tr, err := NewBatchCreateTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: "v1"})
	require.NoError(t, err)
	_, _, err = tr.RequestBody([]byte(`{"input_file_id":"gs://b/in.jsonl","endpoint":"/v1/chat/completions","model":"gpt-4o"}`),
		&BatchesRequest{Path: "/v1/batches"}, false)
	require.ErrorIs(t, err, ErrUnsupportedBatchInput)
	require.ErrorContains(t, err, "only on GCP Vertex AI backends")
}
