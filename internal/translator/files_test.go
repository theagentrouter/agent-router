// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

func TestOpenAIFilesTranslators_Identity(t *testing.T) {
	// Every per-op type is its own concrete identity; assert each one's response methods are no-ops.
	translators := map[string]FilesTranslator{
		"upload":   &openAIFileUploadTranslator{},
		"retrieve": &openAIFileRetrieveTranslator{},
		"content":  &openAIFileContentTranslator{},
		"delete":   &openAIFileDeleteTranslator{},
		"list":     &openAIFileListTranslator{},
	}

	for op, tr := range translators {
		t.Run(op+"/ResponseHeaders is a no-op", func(t *testing.T) {
			hdrs, err := tr.ResponseHeaders(map[string]string{"content-type": "application/json"})
			require.NoError(t, err)
			require.Nil(t, hdrs)
		})

		t.Run(op+"/ResponseBody passes through with zero usage", func(t *testing.T) {
			hdrs, body, usage, model, err := tr.ResponseBody(
				map[string]string{}, bytes.NewReader([]byte(`{"id":"file-native"}`)), true, nil)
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

func TestNewFileTranslators(t *testing.T) {
	// Each per-op constructor shares the same schema gate (identity for OpenAI, fail-closed
	// otherwise) but returns its OWN concrete per-op type.
	type opCase struct {
		newTranslator func(filterapi.VersionedAPISchema) (FilesTranslator, error)
		wantType      FilesTranslator
	}
	ops := map[string]opCase{
		"upload":   {NewFileUploadTranslator, &openAIFileUploadTranslator{}},
		"retrieve": {NewFileRetrieveTranslator, &openAIFileRetrieveTranslator{}},
		"content":  {NewFileContentTranslator, &openAIFileContentTranslator{}},
		"delete":   {NewFileDeleteTranslator, &openAIFileDeleteTranslator{}},
		"list":     {NewFileListTranslator, &openAIFileListTranslator{}},
	}

	openAISchemas := []filterapi.VersionedAPISchema{
		{Name: filterapi.APISchemaOpenAI},
		{Name: filterapi.APISchemaOpenAI, Prefix: "v1"},
	}
	unsupportedSchemas := []filterapi.VersionedAPISchema{
		{Name: filterapi.APISchemaAWSBedrock},
		{Name: filterapi.APISchemaAzureOpenAI},
		{Name: filterapi.APISchemaGCPVertexAI},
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
		for _, schema := range unsupportedSchemas {
			t.Run(op+"/"+string(schema.Name)+" fails closed", func(t *testing.T) {
				tr, err := tc.newTranslator(schema)
				require.Error(t, err)
				require.Nil(t, tr)
				require.Contains(t, err.Error(), "unsupported API schema for files")
			})
		}
	}
}

func TestOpenAIFilesTranslators_RequestPathPrefix(t *testing.T) {
	type tc struct {
		newTranslator func(filterapi.VersionedAPISchema) (FilesTranslator, error)
		req           FilesRequest
		wantSuffix    string
	}
	ops := map[string]tc{
		"upload":   {NewFileUploadTranslator, FilesRequest{Path: "/v1/files", Method: "POST"}, "/files"},
		"retrieve": {NewFileRetrieveTranslator, FilesRequest{NativeID: "file-n", Path: "/v1/files/file-n"}, "/files/file-n"},
		"content":  {NewFileContentTranslator, FilesRequest{NativeID: "file-n", Path: "/v1/files/file-n/content"}, "/files/file-n/content"},
		"delete":   {NewFileDeleteTranslator, FilesRequest{NativeID: "file-n", Path: "/v1/files/file-n"}, "/files/file-n"},
		"list":     {NewFileListTranslator, FilesRequest{Path: "/v1/files?after=file-n&limit=2", Query: "?after=file-n&limit=2"}, "/files?after=file-n&limit=2"},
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

func TestOpenAIFilesTranslators_EscapeNativeID(t *testing.T) {
	for op, tc := range map[string]struct {
		newTranslator func(filterapi.VersionedAPISchema) (FilesTranslator, error)
		suffix        string
	}{
		"retrieve": {NewFileRetrieveTranslator, ""},
		"content":  {NewFileContentTranslator, "/content"},
		"delete":   {NewFileDeleteTranslator, ""},
	} {
		for nativeID, escaped := range map[string]string{
			"file-1?x=y":  "file-1%3Fx=y",
			"file-1#frag": "file-1%23frag",
			"file 1":      "file%201",
			"file-é":      "file-%C3%A9",
		} {
			t.Run(op+"/"+nativeID, func(t *testing.T) {
				tr, err := tc.newTranslator(filterapi.VersionedAPISchema{Name: filterapi.APISchemaOpenAI, Prefix: "/compat/v1"})
				require.NoError(t, err)
				req := &FilesRequest{NativeID: nativeID, Path: "/v1/files/" + escaped + tc.suffix + "?tag=a%2Fb"}
				headers, body, err := tr.RequestBody(nil, req, false)
				require.NoError(t, err)
				require.Nil(t, body)
				require.Equal(t, []internalapi.Header{{":path", "/compat/v1/files/" + escaped + tc.suffix + "?tag=a%2Fb"}}, headers)
			})
		}
	}
}
