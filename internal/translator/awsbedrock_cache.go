// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

func bedrockCacheTTL(ttl string) *string {
	if ttl == "1h" {
		return &ttl
	}
	return nil
}
