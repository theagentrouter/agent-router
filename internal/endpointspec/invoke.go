// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"fmt"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/redaction"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

// InvokeModelEndpointSpec implements Spec for Bedrock InvokeModel and InvokeModelWithResponseStream.
//
// It is built per request: the model and the streaming flag are only in the URL.
type InvokeModelEndpointSpec struct {
	ModelID string
	Stream  bool
}

// ParseBody implements [Spec.ParseBody].
//
// The body format depends on the model family, so it is only checked to parse as JSON, which
// Bedrock requires for every model; Bedrock rejects the rest itself. It is not decoded, since it
// can carry megabytes of base64 media.
func (s InvokeModelEndpointSpec) ParseBody(body []byte, _ bool) (internalapi.OriginalModel, *awsbedrock.InvokeModelRequest, bool, []byte, error) {
	var raw json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", nil, false, nil, fmt.Errorf("%w: failed to parse JSON for Bedrock InvokeModel", internalapi.ErrMalformedRequest)
	}
	return s.ModelID, &awsbedrock.InvokeModelRequest{ModelID: s.ModelID, Stream: s.Stream, RawBody: body}, s.Stream, nil, nil
}

// ParseMultipartBody implements [Spec.ParseMultipartBody].
func (InvokeModelEndpointSpec) ParseMultipartBody([]byte, string, bool) (internalapi.OriginalModel, *awsbedrock.InvokeModelRequest, bool, []byte, error) {
	return "", nil, false, nil, errMultipartNotSupported
}

// GetTranslator implements [Spec.GetTranslator].
//
// Every schema whose backend is the Bedrock runtime endpoint is accepted, because InvokeModel is
// served there for all model families.
func (InvokeModelEndpointSpec) GetTranslator(schema filterapi.VersionedAPISchema, modelNameOverride string) (translator.InvokeModelTranslator, error) {
	switch schema.Name {
	case filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaAWSOpenAI:
		return translator.NewInvokeModelToAWSBedrockTranslator(modelNameOverride), nil
	default:
		return nil, fmt.Errorf("%w: the Bedrock InvokeModel endpoint only supports the AWSBedrock, AWSAnthropic and AWSOpenAI backend schemas, got %s",
			internalapi.ErrInvalidRequestBody, schema.Name)
	}
}

// RedactSensitiveInfoFromRequest implements [Spec.RedactSensitiveInfoFromRequest].
//
// The body has no known shape, so every string in it is redacted. The copy has no RawBody.
func (InvokeModelEndpointSpec) RedactSensitiveInfoFromRequest(req *awsbedrock.InvokeModelRequest) (*awsbedrock.InvokeModelRequest, error) {
	if req == nil {
		return nil, nil
	}
	out := &awsbedrock.InvokeModelRequest{ModelID: req.ModelID, Stream: req.Stream}
	if len(req.RawBody) == 0 {
		return out, nil
	}
	var body any
	if err := json.Unmarshal(req.RawBody, &body); err != nil {
		return nil, fmt.Errorf("failed to decode the Bedrock InvokeModel body for redaction")
	}
	out.Body = redaction.RedactAllJSONStrings(body)
	return out, nil
}
