// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package awsbedrock

// ConverseRequest is a Converse request together with the fields that only the URL carries.
type ConverseRequest struct {
	ConverseInput
	ModelID string `json:"-"`
	Stream  bool   `json:"-"`
}
