// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"strings"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

func TestAuthorizationSelector(t *testing.T) {
	const key = "native-filter"
	selector := AuthorizationSelector{}
	_, err := selector.Check(t.Context(), &authv3.CheckRequest{})
	require.Error(t, err)
	attrs := &authv3.AttributeContext{ContextExtensions: map[string]string{internalapi.RouteAuthorizationContext: key, "protocol": "model", "matches": `[{"models":["public"]}]`}}
	check := func(t *testing.T, wantSkip bool) {
		t.Helper()
		resp, err := selector.Check(t.Context(), &authv3.CheckRequest{Attributes: attrs})
		require.NoError(t, err)
		require.Equal(t, wantSkip, resp.DynamicMetadata.Fields[key].GetBoolValue())
	}
	for _, name := range []string{"", "public", "public-v2"} {
		md, err := structpb.NewStruct(map[string]any{internalapi.ExtAuthPublicModel: name})
		require.NoError(t, err)
		attrs.MetadataContext = &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{internalapi.AIGatewayFilterMetadataNamespace: md}}
		check(t, name == "public-v2")
	}
	attrs.ContextExtensions["protocol"] = "mcp"
	attrs.ContextExtensions["matches"] = `[{"methods":["tools/list"]},{"methods":["tools/call"],"tools":["catalog__read.?*"]}]`
	for _, tc := range []struct {
		name, body string
		skip       bool
	}{
		{"method", `{"jsonrpc":"2.0","method":"tools/list","id":1}`, false},
		{"other method", `{"jsonrpc":"2.0","method":"ping","id":1}`, true},
		{"complete public name", `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"catalog__read.é","arguments":{}}}`, false},
		{"different tool", `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"catalog__readX1"}}`, true},
		{"missing name", `{"jsonrpc":"2.0","method":"tools/call","params":{}}`, false},
		{"ambiguous name", `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"a","Name":"b"}}`, false},
		{"partial", `{"jsonrpc":`, false},
		{"batch", `[{"jsonrpc":"2.0","method":"ping"}]`, false},
		{"over inspection limit", strings.Repeat(" ", internalapi.ExtAuthSelectorBodyLimit) + `{"jsonrpc":"2.0","method":"ping"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attrs.Request = &authv3.AttributeContext_Request{Http: &authv3.AttributeContext_HttpRequest{Method: "POST", RawBody: []byte(tc.body)}}
			check(t, tc.skip)
		})
	}
}

func TestPublishRoutingModel(t *testing.T) {
	for _, phase := range []string{"headers", "body"} {
		t.Run(phase, func(t *testing.T) {
			var mutation extprocv3.HeaderMutation
			setOverwriteHeader(&mutation, internalapi.ModelNameHeaderKeyDefault, "public-model")
			common := &extprocv3.CommonResponse{HeaderMutation: &mutation}
			resp := &extprocv3.ProcessingResponse{DynamicMetadata: buildContentLengthDynamicMetadataOnRequest(24)}
			if phase == "headers" {
				resp.Response = &extprocv3.ProcessingResponse_RequestHeaders{RequestHeaders: &extprocv3.HeadersResponse{Response: common}}
			} else {
				resp.Response = &extprocv3.ProcessingResponse_RequestBody{RequestBody: &extprocv3.BodyResponse{Response: common}}
			}
			publishRoutingModel(resp)
			fields := resp.DynamicMetadata.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue().Fields
			require.Equal(t, "public-model", fields[internalapi.ExtAuthPublicModel].GetStringValue())
			require.EqualValues(t, 24, fields["content_length"].GetNumberValue())
		})
	}
}
