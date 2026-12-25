// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package awsbedrock

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseModelPath(t *testing.T) {
	const arn = "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-3-5-sonnet-20241022-v2:0"
	tests := []struct {
		name       string
		prefix     string
		path       string
		wantModel  string
		wantAction ModelAction
		wantErr    bool
	}{
		{name: "converse", prefix: "/aws-bedrock", path: "/aws-bedrock/model/anthropic.claude-3-5-sonnet-20241022-v2:0/converse", wantModel: "anthropic.claude-3-5-sonnet-20241022-v2:0", wantAction: ModelActionConverse},
		{name: "escaped colon", prefix: "/aws-bedrock", path: "/aws-bedrock/model/anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse", wantModel: "anthropic.claude-3-5-sonnet-20241022-v2:0", wantAction: ModelActionConverse},
		{name: "stream", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m/converse-stream", wantModel: "m", wantAction: ModelActionConverseStream},
		{name: "escaped arn", prefix: "/aws-bedrock", path: "/aws-bedrock/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Ainference-profile%2Fus.anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse", wantModel: arn, wantAction: ModelActionConverse},
		{name: "unescaped arn", prefix: "/aws-bedrock", path: "/aws-bedrock/model/" + arn + "/converse", wantModel: arn, wantAction: ModelActionConverse},
		{name: "query string is ignored", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m/converse?x=1", wantModel: "m", wantAction: ModelActionConverse},
		{name: "empty prefix", prefix: "", path: "/model/m/converse", wantModel: "m", wantAction: ModelActionConverse},
		{name: "custom prefix", prefix: "/gw/bedrock", path: "/gw/bedrock/model/m/converse", wantModel: "m", wantAction: ModelActionConverse},
		{name: "invoke", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m/invoke", wantModel: "m", wantAction: ModelActionInvoke},
		{name: "invoke stream", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m/invoke-with-response-stream", wantModel: "m", wantAction: ModelActionInvokeStream},
		{name: "unescaped arn invoke", prefix: "/aws-bedrock", path: "/aws-bedrock/model/" + arn + "/invoke", wantModel: arn, wantAction: ModelActionInvoke},
		{name: "invoke stream with trailing slash", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m/invoke-with-response-stream/", wantErr: true},
		{name: "async invoke is not supported", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m/async-invoke", wantErr: true},
		{name: "count-tokens is not supported", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m/count-tokens", wantErr: true},
		{name: "empty model", prefix: "/aws-bedrock", path: "/aws-bedrock/model//converse", wantErr: true},
		{name: "no action", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m", wantErr: true},
		{name: "wrong prefix", prefix: "/aws-bedrock", path: "/other/model/m/converse", wantErr: true},
		{name: "prefix must match a segment", prefix: "/aws-bedrock", path: "/aws-bedrockX/model/m/converse", wantErr: true},
		{name: "bad escape", prefix: "/aws-bedrock", path: "/aws-bedrock/model/%zz/converse", wantErr: true},
		{name: "trailing slash after action", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m/converse/", wantErr: true},
		{name: "uppercase action", prefix: "/aws-bedrock", path: "/aws-bedrock/model/m/Converse", wantErr: true},
		{name: "unescaped arn stream", prefix: "/aws-bedrock", path: "/aws-bedrock/model/" + arn + "/converse-stream", wantModel: arn, wantAction: ModelActionConverseStream},
		{name: "double encoded is decoded once", prefix: "/aws-bedrock", path: "/aws-bedrock/model/a%252Fb/converse", wantModel: "a%2Fb", wantAction: ModelActionConverse},
		{name: "dot dot model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/../converse", wantErr: true},
		{name: "escaped dot dot model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/%2e%2e/converse", wantErr: true},
		{name: "dot dot segment inside model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/a/../b/converse", wantErr: true},
		{name: "dot segment model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/./converse", wantErr: true},
		{name: "nul in model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/a%00b/converse", wantErr: true},
		{name: "newline in model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/a%0ab/converse", wantErr: true},
		{name: "carriage return in model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/a%0db/converse", wantErr: true},
		{name: "del in model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/a%7fb/converse", wantErr: true},
		{name: "path is the prefix and model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/", wantErr: true},
		{name: "path has no model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/converse", wantErr: true},
		{name: "root prefix", prefix: "/", path: "/model/m/converse", wantModel: "m", wantAction: ModelActionConverse},
		{name: "prefix with trailing slash", prefix: "/aws-bedrock/", path: "/aws-bedrock/model/m/converse", wantModel: "m", wantAction: ModelActionConverse},
		{name: "very long model", prefix: "/aws-bedrock", path: "/aws-bedrock/model/" + strings.Repeat("a", 100000) + "/converse", wantModel: strings.Repeat("a", 100000), wantAction: ModelActionConverse},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model, action, err := ParseModelPath(tc.prefix, tc.path)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrNotModelPath)
				require.Empty(t, model)
				require.Empty(t, action)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantModel, model)
			require.Equal(t, tc.wantAction, action)
		})
	}
}

func TestModelAction_Stream(t *testing.T) {
	require.False(t, ModelActionConverse.Stream())
	require.True(t, ModelActionConverseStream.Stream())
	require.False(t, ModelActionInvoke.Stream())
	require.True(t, ModelActionInvokeStream.Stream())
}
