// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bytes"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// hoistSystemRoleMessages moves every system-role message out of the messages array and into the
// top-level system field.
//
// Clients such as Claude Code send a system-role message next to the top-level system field. The
// Anthropic API accepts one only on newer models, and Vertex AI and Bedrock reject it with a 400. The
// text is a system prompt either way, so it is moved to where every model expects it.
//
// The top-level system field comes first, then each system-role message in the order it appeared. A
// message whose content has no text (an image, a tool result) contributes nothing and is still removed,
// as forwarding it would fail the same way. Array blocks stay raw so metadata such as cache_control
// survives.
//
// The body is returned as is when it has no system-role message.
func hoistSystemRoleMessages(raw []byte) ([]byte, error) {
	messages := gjson.GetBytes(raw, "messages")
	if !messages.IsArray() {
		return raw, nil
	}

	var kept, hoisted []string
	found := false
	for _, msg := range messages.Array() {
		if msg.Get("role").String() != "system" {
			kept = append(kept, msg.Raw)
			continue
		}
		found = true
		content := msg.Get("content")
		blocks, err := textBlocksOf(&content)
		if err != nil {
			return nil, err
		}
		hoisted = append(hoisted, blocks...)
	}
	if !found {
		return raw, nil
	}

	system := gjson.GetBytes(raw, "system")
	blocks, err := textBlocksOf(&system)
	if err != nil {
		return nil, err
	}
	blocks = append(blocks, hoisted...)

	out, err := sjson.SetRawBytes(raw, "messages", rawJSONArray(kept))
	if err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		// The API rejects an empty system array.
		return sjson.DeleteBytes(out, "system")
	}
	return sjson.SetRawBytes(out, "system", rawJSONArray(blocks))
}

// textBlocksOf returns the non-empty text blocks of a content or system value, which is absent, a
// string, or an array of blocks.
func textBlocksOf(value *gjson.Result) ([]string, error) {
	if value.Type == gjson.String {
		if value.String() == "" {
			return nil, nil
		}
		block, err := sjson.Set(`{"type":"text"}`, "text", value.String())
		if err != nil {
			return nil, err
		}
		return []string{block}, nil
	}
	var blocks []string
	for _, block := range value.Array() {
		if block.Get("type").String() == "text" && block.Get("text").String() != "" {
			blocks = append(blocks, block.Raw)
		}
	}
	return blocks, nil
}

func rawJSONArray(parts []string) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, p := range parts {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(p)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}
