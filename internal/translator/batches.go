// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"errors"
	"fmt"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
)

// ErrUnsupportedBatchEndpoint is returned (wrapped) by a create translator's RequestBody when the
// backend's provider cannot run batches for the requested endpoint. The processor answers it with
// a 400 invalid_request_error. Which endpoints are supported is decided per provider translator.
var ErrUnsupportedBatchEndpoint = errors.New("unsupported batch endpoint")

// ErrUnsupportedBatchInput is returned (wrapped) by a create translator's RequestBody when the
// backend's provider cannot read the batch input, for example a Cloud Storage URI sent to an
// OpenAI backend. The processor answers it with a 400 invalid_request_error.
var ErrUnsupportedBatchInput = errors.New("unsupported batch input")

// BatchesRequest is the OpenAI-shaped request context passed to a Batches translator
// as the reused generic Translator's ReqT.
type BatchesRequest struct {
	// NativeID is the backend-native batch id, already substituted by the processor; "" for
	// create and list.
	NativeID string
	// Path is the request :path, already native-rewritten by the processor.
	Path string
	// Method is the request :method.
	Method string
	// Model is the routing model recorded in the gateway id (or the list "?model=" parameter).
	Model string
	// Query is the list query with the native "after" cursor already substituted; "" otherwise.
	Query string
	// Endpoint is the batch "endpoint" from the create request body; "" for other operations.
	Endpoint openai.BatchNewParamsEndpoint
	// ModelNameOverride is the backend's model name override, if any; "" otherwise.
	ModelNameOverride string
}

// BatchesTranslator maps the OpenAI Batch API request/response shapes to a provider's batch API.
// SpanT is `any` because batches have no tracing span.
type BatchesTranslator = Translator[BatchesRequest, any]

// BodylessResponseTranslator is implemented by a BatchesTranslator whose ResponseBody builds the
// batch without reading the upstream body, so an empty successful response body is valid for it.
// The GCP Vertex AI cancel translator is one: Vertex AI answers a cancel without the job.
type BodylessResponseTranslator interface {
	// AcceptsEmptyResponseBody reports whether an empty successful response body is valid.
	AcceptsEmptyResponseBody() bool
}

// NewBatchCreateTranslator selects the POST /v1/batches translator.
//
// The create translator owns endpoint support: its RequestBody receives the requested endpoint in
// [BatchesRequest.Endpoint] and returns an error wrapping [ErrUnsupportedBatchEndpoint] when the
// provider cannot run batches for it. The OpenAI translator accepts every endpoint and leaves
// validation to the upstream; the GCP Vertex AI translator accepts chat completions and embeddings.
func NewBatchCreateTranslator(schema filterapi.VersionedAPISchema) (BatchesTranslator, error) {
	switch schema.Name {
	case filterapi.APISchemaOpenAI:
		return &openAIBatchCreateTranslator{newOpenAIBatchPassthrough(schema.OpenAIPrefix())}, nil
	case filterapi.APISchemaGCPVertexAI:
		return &openAIToGCPVertexAIBatchCreateTranslator{}, nil
	default:
		return nil, errUnsupportedBatchesSchema(schema)
	}
}

// NewBatchRetrieveTranslator selects the GET /v1/batches/{id} translator.
func NewBatchRetrieveTranslator(schema filterapi.VersionedAPISchema) (BatchesTranslator, error) {
	switch schema.Name {
	case filterapi.APISchemaOpenAI:
		return &openAIBatchRetrieveTranslator{newOpenAIBatchPassthrough(schema.OpenAIPrefix())}, nil
	case filterapi.APISchemaGCPVertexAI:
		return &openAIToGCPVertexAIBatchRetrieveTranslator{}, nil
	default:
		return nil, errUnsupportedBatchesSchema(schema)
	}
}

// NewBatchCancelTranslator selects the POST /v1/batches/{id}/cancel translator.
func NewBatchCancelTranslator(schema filterapi.VersionedAPISchema) (BatchesTranslator, error) {
	switch schema.Name {
	case filterapi.APISchemaOpenAI:
		return &openAIBatchCancelTranslator{newOpenAIBatchPassthrough(schema.OpenAIPrefix())}, nil
	case filterapi.APISchemaGCPVertexAI:
		return &openAIToGCPVertexAIBatchCancelTranslator{}, nil
	default:
		return nil, errUnsupportedBatchesSchema(schema)
	}
}

// NewBatchListTranslator selects the GET /v1/batches translator.
func NewBatchListTranslator(schema filterapi.VersionedAPISchema) (BatchesTranslator, error) {
	switch schema.Name {
	case filterapi.APISchemaOpenAI:
		return &openAIBatchListTranslator{newOpenAIBatchPassthrough(schema.OpenAIPrefix())}, nil
	case filterapi.APISchemaGCPVertexAI:
		return &openAIToGCPVertexAIBatchListTranslator{}, nil
	default:
		return nil, errUnsupportedBatchesSchema(schema)
	}
}

// errUnsupportedBatchesSchema is returned when a Batches route points at a backend whose batch
// translation does not exist.
func errUnsupportedBatchesSchema(schema filterapi.VersionedAPISchema) error {
	return fmt.Errorf("unsupported API schema for batches: backend=%s", schema)
}
