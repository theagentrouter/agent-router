// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"regexp"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// Mantle supports public and PrivateLink endpoints: https://docs.aws.amazon.com/bedrock/latest/userguide/vpc-interface-endpoints.html
var bedrockMantleHost = regexp.MustCompile(`^(?:bedrock-mantle\.[a-z0-9-]+\.api\.aws|vpce-[a-z0-9-]+\.bedrock-mantle\.[a-z0-9-]+\.vpce\.amazonaws\.com)$`)

func isBedrockOpenAIBackend(schema filterapi.APISchemaName, host string) bool {
	return schema == filterapi.APISchemaAWSOpenAI || (schema == filterapi.APISchemaOpenAI &&
		(internalapi.AWSBedrockRegionFromHost(host) != "" || bedrockMantleHost.MatchString(host)))
}
