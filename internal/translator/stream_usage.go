// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

// streamUsage merges Converse stream usage across ResponseBody reads and holds the frames that report it.
// A translator serves a single request, so it is never reset.
type streamUsage struct {
	usage  awsbedrock.TokenUsage
	seen   bool
	frames []func(*awsbedrock.TokenUsage) []byte
}

// Observe merges a usage event; fields that next leaves unset keep their earlier values.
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

// Usage returns the merged usage, or nil before any usage event.
func (s *streamUsage) Usage() *awsbedrock.TokenUsage {
	if !s.seen {
		return nil
	}
	return &s.usage
}

// Defer queues a frame that Flush renders with the merged usage.
func (s *streamUsage) Defer(frame func(*awsbedrock.TokenUsage) []byte) {
	s.frames = append(s.frames, frame)
}

// Flush renders and drops the queued frames once usage was seen or the stream ends.
// Frames rendered at end of stream without usage receive nil.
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

// usageChange passes cumulative stream usage through only on reads that change it, so the
// processor rebuilds request-cost metadata once per usage update rather than on every chunk.
type usageChange struct{ last metrics.TokenUsage }

// Next returns current if it differs from the previous call's value, otherwise zero usage.
func (c *usageChange) Next(current metrics.TokenUsage) metrics.TokenUsage {
	if current == c.last {
		return metrics.TokenUsage{}
	}
	c.last = current
	return current
}
