// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"

	awsbedrockschema "github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/backendauth"
	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

// The AWS handler signs whatever body the processor hands it, so the signature only matches what
// Envoy forwards if the body mutation carries the client's bytes.
func TestConverseUpstream_SignatureCoversForwardedBody(t *testing.T) {
	const (
		model = "anthropic.claude-v2"
		host  = "bedrock-runtime.us-east-1.amazonaws.com"
	)
	body := []byte(`{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`)
	creds := aws.Credentials{AccessKeyID: "test", SecretAccessKey: "secret"}

	handler, err := backendauth.NewHandler(t.Context(), &filterapi.BackendAuth{AWSAuth: &filterapi.AWSAuth{
		CredentialFileLiteral: "[default]\naws_access_key_id=test\naws_secret_access_key=secret\n",
		Region:                "us-east-1",
	}})
	require.NoError(t, err)

	spec := endpointspec.ConverseEndpointSpec{ModelID: model}
	_, req, _, _, err := spec.ParseBody(body, false)
	require.NoError(t, err)

	headers := map[string]string{":method": http.MethodPost, ":path": "/aws-bedrock/model/" + model + "/converse"}
	u := &upstreamProcessor[awsbedrockschema.ConverseRequest, awsbedrockschema.ConverseResponse, awsbedrockschema.ConverseStreamEvent, endpointspec.ConverseEndpointSpec]{
		parent: &routerProcessor[awsbedrockschema.ConverseRequest, awsbedrockschema.ConverseResponse, awsbedrockschema.ConverseStreamEvent, endpointspec.ConverseEndpointSpec]{
			originalRequestBody:    req,
			originalRequestBodyRaw: body,
			originalModel:          model,
		},
		logger:         slog.New(slog.DiscardHandler),
		requestHeaders: headers,
		metrics:        &mockMetrics{},
		translator:     translator.NewConverseToAWSBedrockTranslator(""),
		handler:        handler,
	}

	resp, err := u.ProcessRequestHeaders(t.Context(), nil)
	require.NoError(t, err)
	common := resp.GetRequestHeaders().GetResponse()
	require.Equal(t, extprocv3.CommonResponse_CONTINUE_AND_REPLACE, common.GetStatus())
	require.Equal(t, body, common.GetBodyMutation().GetBody())

	set := map[string]string{}
	for _, h := range common.GetHeaderMutation().GetSetHeaders() {
		set[h.GetHeader().GetKey()] = string(h.GetHeader().GetRawValue())
	}
	auth, amzDate, path := set["Authorization"], set["X-Amz-Date"], set[":path"]
	require.NotEmpty(t, auth)
	require.Equal(t, "/model/"+model+"/converse", path)

	sign := func(t *testing.T, b []byte) string {
		ts, err := time.Parse("20060102T150405Z", amzDate)
		require.NoError(t, err)
		sum := sha256.Sum256(b)
		r, err := http.NewRequest(http.MethodPost, "https://"+host+path, bytes.NewReader(b))
		require.NoError(t, err)
		r.Host = host
		r.ContentLength = -1
		require.NoError(t, v4.NewSigner().SignHTTP(t.Context(), creds, r, hex.EncodeToString(sum[:]), "bedrock", "us-east-1", ts))
		return r.Header.Get("Authorization")
	}

	require.Equal(t, auth, sign(t, common.GetBodyMutation().GetBody()))
	require.NotEqual(t, auth, sign(t, []byte(`{"messages":[]}`)))
	require.NotEqual(t, auth, sign(t, nil))
}
