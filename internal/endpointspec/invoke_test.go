// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

func TestInvokeModelEndpointSpec_ParseBody(t *testing.T) {
	spec := InvokeModelEndpointSpec{ModelID: "m", Stream: true}

	for _, body := range []string{
		`{"anthropic_version":"bedrock-2023-05-31","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`,
		`{"inputText":"hi"}`,
		`{"prompt":"hi","max_gen_len":8}`,
	} {
		t.Run(body, func(t *testing.T) {
			model, req, stream, mutated, err := spec.ParseBody([]byte(body), false)
			require.NoError(t, err)
			require.Equal(t, "m", model)
			require.True(t, stream)
			require.Nil(t, mutated)
			require.Equal(t, "m", req.ModelID)
			require.True(t, req.Stream)
			require.Equal(t, []byte(body), req.RawBody)
			require.Nil(t, req.Body)
		})
	}
	t.Run("invalid JSON is a malformed request", func(t *testing.T) {
		_, _, _, _, err := spec.ParseBody([]byte(`{`), false)
		require.ErrorIs(t, err, internalapi.ErrMalformedRequest)
	})
	t.Run("empty body is a malformed request", func(t *testing.T) {
		_, _, _, _, err := spec.ParseBody(nil, false)
		require.ErrorIs(t, err, internalapi.ErrMalformedRequest)
	})
	t.Run("trailing garbage is a malformed request", func(t *testing.T) {
		_, _, _, _, err := spec.ParseBody([]byte(`{"inputText":"hi"}}`), false)
		require.ErrorIs(t, err, internalapi.ErrMalformedRequest)
	})
	t.Run("parse error does not leak the body", func(t *testing.T) {
		_, _, _, _, err := spec.ParseBody([]byte(`{"inputText":"SECRET-SENTINEL"} oops`), false)
		require.ErrorIs(t, err, internalapi.ErrMalformedRequest)
		require.NotContains(t, err.Error(), "SECRET-SENTINEL")
	})
}

func TestInvokeModelEndpointSpec_GetTranslator(t *testing.T) {
	spec := InvokeModelEndpointSpec{}
	for _, name := range []filterapi.APISchemaName{filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaAWSOpenAI} {
		tr, err := spec.GetTranslator(filterapi.VersionedAPISchema{Name: name}, "")
		require.NoError(t, err, string(name))
		require.NotNil(t, tr, string(name))
	}
	for _, name := range []filterapi.APISchemaName{filterapi.APISchemaOpenAI, filterapi.APISchemaAnthropic, filterapi.APISchemaGCPAnthropic} {
		_, err := spec.GetTranslator(filterapi.VersionedAPISchema{Name: name}, "")
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody, string(name))
	}
}

func TestInvokeModelEndpointSpec_ParseMultipartBody(t *testing.T) {
	_, _, _, _, err := InvokeModelEndpointSpec{}.ParseMultipartBody(nil, "", false)
	require.Error(t, err)
}

func TestInvokeModelEndpointSpec_Redact(t *testing.T) {
	const sentinel = "SECRET-SENTINEL"
	body := []byte(`{"anthropic_version":"bedrock-2023-05-31","system":"` + sentinel + `",` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"` + sentinel + `"}]}],` +
		`"tools":[{"name":"t","input_schema":{"type":"object","properties":{"a":{"type":"string","description":"` + sentinel + `"}}}}],` +
		`"max_tokens":8}`)
	spec := InvokeModelEndpointSpec{ModelID: "m", Stream: true}
	_, req, _, _, err := spec.ParseBody(body, false)
	require.NoError(t, err)

	redacted, err := spec.RedactSensitiveInfoFromRequest(req)
	require.NoError(t, err)
	require.Equal(t, "m", redacted.ModelID)
	require.True(t, redacted.Stream)
	require.Nil(t, redacted.RawBody)
	out, err := json.Marshal(redacted)
	require.NoError(t, err)
	require.NotContains(t, string(out), sentinel)
	require.Contains(t, string(out), `"max_tokens":8`)
	require.Contains(t, string(out), `"modelId":"m"`)

	require.Equal(t, body, req.RawBody, "the original request must not be mutated")
}

func TestInvokeModelEndpointSpec_Redact_Nil(t *testing.T) {
	out, err := InvokeModelEndpointSpec{}.RedactSensitiveInfoFromRequest(nil)
	require.NoError(t, err)
	require.Nil(t, out)

	out, err = InvokeModelEndpointSpec{}.RedactSensitiveInfoFromRequest(&awsbedrock.InvokeModelRequest{ModelID: "m"})
	require.NoError(t, err)
	require.Equal(t, &awsbedrock.InvokeModelRequest{ModelID: "m"}, out)

	_, err = InvokeModelEndpointSpec{}.RedactSensitiveInfoFromRequest(&awsbedrock.InvokeModelRequest{RawBody: []byte(`{`)})
	require.Error(t, err)
}
