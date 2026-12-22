// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// See: https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html
var awsOneHourCacheModels = []string{
	"haiku-4-5",  // Claude Haiku 4.5
	"sonnet-4-5", // Claude Sonnet 4.5
	"sonnet-4-6", // Claude Sonnet 4.6
	"opus-4-5",   // Claude Opus 4.5
	"opus-4-6",   // Claude Opus 4.6
	"opus-4-7",   // Claude Opus 4.7
	"opus-4-8",   // Claude Opus 4.8
	"opus-5",     // Claude Opus 5 and 5.5
	"sonnet-5",   // Claude Sonnet 5 and 5.5
	"haiku-5",    // Claude Haiku 5.5
	"fable-5",    // Claude Fable 5, 5.1 and 5.2
	"mythos-5",   // Claude Mythos 5, 5.1 and 5.2
}

func bedrockCacheTTL(ttl string) *string {
	if ttl == "1h" {
		return &ttl
	}
	return nil
}

// Five-minute-only models such as Amazon Nova can reject ttl with a ValidationException.
func dropUnsupportedCacheTTL(model internalapi.RequestModel, system []*awsbedrock.SystemContentBlock, messages []*awsbedrock.Message, toolConfig *awsbedrock.ToolConfiguration) {
	if modelContainsAny(model, awsOneHourCacheModels) {
		return
	}
	for _, block := range system {
		if block.CachePoint != nil {
			block.CachePoint.TTL = nil
		}
	}
	for _, msg := range messages {
		for _, block := range msg.Content {
			if block.CachePoint != nil {
				block.CachePoint.TTL = nil
			}
		}
	}
	if toolConfig != nil {
		for _, tool := range toolConfig.Tools {
			if tool.CachePoint != nil {
				tool.CachePoint.TTL = nil
			}
		}
	}
}
