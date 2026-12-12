// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"strings"

	"github.com/tidwall/gjson"
)

func normalizeBedrockThinking(body []byte, path string) []byte {
	path, _, _ = strings.Cut(path, "?")
	if !strings.HasSuffix(path, "/chat/completions") {
		return nil
	}
	thinking := gjson.GetBytes(body, "thinking")
	if thinking.Get("type").String() != "adaptive" {
		return nil
	}
	// Bedrock's OpenAI-compatible Chat Completions API accepts enabled without a budget.
	const enabled = `{"type":"enabled"}`
	end := thinking.Index + len(thinking.Raw)
	normalized := make([]byte, 0, len(body)-len(thinking.Raw)+len(enabled))
	normalized = append(normalized, body[:thinking.Index]...)
	normalized = append(normalized, enabled...)
	return append(normalized, body[end:]...)
}
