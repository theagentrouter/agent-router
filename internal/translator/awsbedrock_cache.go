// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

// bedrockCacheTTL forwards only "1h", the one TTL Converse takes explicitly; "5m" and unknown
// values return nil and fall through to the Bedrock 5-minute default.
func bedrockCacheTTL(ttl string) *string {
	if ttl == "1h" {
		return &ttl
	}
	return nil
}
