// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func normalizeBedrockThinking(body []byte, path string) ([]byte, error) {
	path, _, _ = strings.Cut(path, "?")
	if !strings.HasSuffix(path, "/chat/completions") || gjson.GetBytes(body, "thinking.type").String() != "adaptive" {
		return nil, nil
	}
	// Bedrock's OpenAI-compatible Chat Completions API accepts enabled without a budget.
	return sjson.SetRawBytes(body, "thinking", []byte(`{"type":"enabled"}`))
}
