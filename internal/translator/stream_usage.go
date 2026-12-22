// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

// A translator serves one request, so streamUsage is never reset.
type streamUsage struct {
	usage  awsbedrock.TokenUsage
	seen   bool
	frames []func(*awsbedrock.TokenUsage) []byte
}

func (s *streamUsage) Observe(next awsbedrock.TokenUsage) {
	s.seen = true
	if next.InputTokens != 0 {
		s.usage.InputTokens = next.InputTokens
	}
	if next.OutputTokens != 0 {
		s.usage.OutputTokens = next.OutputTokens
	}
	if next.TotalTokens != 0 {
		s.usage.TotalTokens = next.TotalTokens
	}
	if next.CacheReadInputTokens != nil {
		s.usage.CacheReadInputTokens = next.CacheReadInputTokens
	}
	if next.CacheWriteInputTokens != nil {
		s.usage.CacheWriteInputTokens = next.CacheWriteInputTokens
	}
	if len(next.CacheDetails) != 0 {
		s.usage.CacheDetails = next.CacheDetails
	}
}

func (s *streamUsage) Usage() *awsbedrock.TokenUsage {
	if !s.seen {
		return nil
	}
	return &s.usage
}

func (s *streamUsage) Defer(frame func(*awsbedrock.TokenUsage) []byte) {
	s.frames = append(s.frames, frame)
}

func (s *streamUsage) Flush(endOfStream bool) [][]byte {
	if len(s.frames) == 0 || (!s.seen && !endOfStream) {
		return nil
	}
	frames := make([][]byte, 0, len(s.frames))
	for _, frame := range s.frames {
		frames = append(frames, frame(s.Usage()))
	}
	s.frames = nil
	return frames
}

// usageChange returns usage only on reads that change it, so cost metadata is rebuilt once per update.
type usageChange struct{ last metrics.TokenUsage }

func (c *usageChange) Next(current metrics.TokenUsage) metrics.TokenUsage {
	if current == c.last {
		return metrics.TokenUsage{}
	}
	c.last = current
	return current
}
