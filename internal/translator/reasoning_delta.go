// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
)

// These helpers are the single place that knows how model reasoning maps onto an
// OpenAI Chat Completions stream delta: reasoning text goes to the plain-string
// delta.reasoning_content, while signatures and redacted thinking, which cannot be
// represented in a plain string, go to delta.thinking_blocks.

func reasoningTextDelta(text string) *openai.ChatCompletionResponseChunkChoiceDelta {
	return &openai.ChatCompletionResponseChunkChoiceDelta{
		ReasoningContent: &openai.StreamReasoningContent{Text: text},
	}
}

// thinkingSignatureBlock returns the thinking block that carries the signature of a
// thinking block, which clients must echo back to continue a thinking + tool-use turn.
func thinkingSignatureBlock(signature string) openai.ThinkingBlock {
	return openai.ThinkingBlock{
		Type:      string(openai.ChatCompletionAssistantMessageParamContentTypeThinking),
		Signature: signature,
	}
}

// redactedThinkingBlock returns the thinking block that carries encrypted redacted
// thinking data, which clients must echo back unchanged.
func redactedThinkingBlock(data string) openai.ThinkingBlock {
	return openai.ThinkingBlock{
		Type: string(openai.ChatCompletionAssistantMessageParamContentTypeRedactedThinking),
		Data: data,
	}
}

// hasMessagePayload reports whether a delta carries assistant output (content, tool
// calls, or reasoning), and so can be the stream's first, role-bearing chunk.
func hasMessagePayload(d *openai.ChatCompletionResponseChunkChoiceDelta) bool {
	return d.Content != nil || len(d.ToolCalls) > 0 ||
		d.ReasoningContent != nil || len(d.ThinkingBlocks) > 0
}
