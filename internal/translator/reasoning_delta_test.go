// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
)

func TestReasoningDeltaHelpers(t *testing.T) {
	require.Equal(t, &openai.ChatCompletionResponseChunkChoiceDelta{
		ReasoningContent: &openai.StreamReasoningContent{Text: "hmm"},
	}, reasoningTextDelta("hmm"))
	require.Equal(t, openai.ThinkingBlock{Type: "thinking", Signature: "c2ln"}, thinkingSignatureBlock("c2ln"))
	require.Equal(t, openai.ThinkingBlock{Type: "redacted_thinking", Data: "ZGF0YQ=="}, redactedThinkingBlock("ZGF0YQ=="))
}

func TestHasMessagePayload(t *testing.T) {
	tests := []struct {
		name  string
		delta openai.ChatCompletionResponseChunkChoiceDelta
		want  bool
	}{
		{name: "empty", want: false},
		{name: "role only", delta: openai.ChatCompletionResponseChunkChoiceDelta{Role: openai.ChatMessageRoleAssistant}, want: false},
		{name: "content", delta: openai.ChatCompletionResponseChunkChoiceDelta{Content: ptr.To("")}, want: true},
		{name: "tool calls", delta: openai.ChatCompletionResponseChunkChoiceDelta{ToolCalls: []openai.ChatCompletionChunkChoiceDeltaToolCall{{}}}, want: true},
		{name: "reasoning content", delta: *reasoningTextDelta("hmm"), want: true},
		{name: "thinking blocks", delta: openai.ChatCompletionResponseChunkChoiceDelta{ThinkingBlocks: []openai.ThinkingBlock{thinkingSignatureBlock("c2ln")}}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, hasMessagePayload(&tc.delta))
		})
	}
}
