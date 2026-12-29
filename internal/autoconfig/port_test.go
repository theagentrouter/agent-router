// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package autoconfig

import (
	"strings"
	"testing"
)

// TestParseURLRejectsOutOfRangePort guards the port validation in parseURL.
// strconv.Atoi happily parses 99999 and 0, but neither is a valid TCP port;
// without a range check these flow into the generated provider config.
func TestParseURLRejectsOutOfRangePort(t *testing.T) {
	for _, baseURL := range []string{
		"https://api.example.com:99999/v1",
		"http://api.example.com:0/v1",
	} {
		t.Run(baseURL, func(t *testing.T) {
			_, err := parseURL(baseURL)
			if err == nil {
				t.Fatalf("parseURL(%q) accepted an out-of-range port", baseURL)
			}
			if !strings.Contains(err.Error(), "port") {
				t.Fatalf("parseURL(%q) error %q does not mention the port", baseURL, err)
			}
		})
	}
}
