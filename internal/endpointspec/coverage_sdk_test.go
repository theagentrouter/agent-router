// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"reflect"
	"strings"
	"testing"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go"
	openaisdk "github.com/openai/openai-go/v3"
	"github.com/stretchr/testify/require"
)

var messageFieldCorpus = strings.Fields(`
max_tokens messages model inference_geo temperature top_k top_p user_profile_id workspace_id
container cache_control diagnostics metadata output_config service_tier stop_sequences system
thinking tool_choice tools
`)

var chatFieldCorpus = strings.Fields(`
messages model frequency_penalty logprobs max_completion_tokens max_tokens n presence_penalty seed
store temperature top_logprobs top_p parallel_tool_calls prompt_cache_key safety_identifier user audio
logit_bias metadata modalities moderation prompt_cache_retention reasoning_effort service_tier stop
stream_options verbosity function_call functions prediction response_format tool_choice tools
web_search_options
`)

func TestSDKTopLevelFieldsHaveCorpusLeaves(t *testing.T) {
	for _, test := range []struct {
		name   string
		typeOf reflect.Type
		paths  []string
	}{
		{name: "anthropic_messages", typeOf: reflect.TypeOf(anthropicsdk.MessageNewParams{}), paths: messageFieldCorpus},
		{name: "openai_chat", typeOf: reflect.TypeOf(openaisdk.ChatCompletionNewParams{}), paths: chatFieldCorpus},
	} {
		t.Run(test.name, func(t *testing.T) {
			corpus := make(map[string]struct{}, len(test.paths))
			for _, path := range test.paths {
				corpus[path] = struct{}{}
			}
			for i := 0; i < test.typeOf.NumField(); i++ {
				jsonName := strings.Split(test.typeOf.Field(i).Tag.Get("json"), ",")[0]
				if jsonName == "-" || jsonName == "" {
					continue
				}
				_, ok := corpus[jsonName]
				require.Truef(t, ok, "SDK field %q has no corpus leaf", jsonName)
			}
		})
	}
}
