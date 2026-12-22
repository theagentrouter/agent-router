// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/net/http/httpguts"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/bodymutator"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/headermutator"
	"github.com/envoyproxy/ai-gateway/internal/idcodec"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

// batchesPathMarker is the canonical Batch API path segment. The registered route prefix may be
// preceded by a configurable root/OpenAI prefix, so the operation is derived from the suffix
// that follows this marker rather than from the full path.
const batchesPathMarker = "/v1/batches"

// batchFileIDFields are the batch object fields that carry file ids. They are rewritten between
// gateway file ids and backend-native file ids.
var batchFileIDFields = []string{"input_file_id", "output_file_id", "error_file_id"}

// batchesOperation identifies which Batch API endpoint a request targets.
type batchesOperation int

const (
	batchesOpCreate   batchesOperation = iota // POST /v1/batches
	batchesOpList                             // GET  /v1/batches
	batchesOpRetrieve                         // GET  /v1/batches/{id}
	batchesOpCancel                           // POST /v1/batches/{id}/cancel
)

// NewBatchesProcessorFactory returns a [ProcessorFactory] for the OpenAI Batch API endpoints
// ("/v1/batches", "/v1/batches/{id}", "/v1/batches/{id}/cancel"), using the given backend id codec.
//
// Requests are routed by model, and each route must resolve to exactly one backend:
//
//   - Create: routed by the backend and model recorded in the gateway "input_file_id", which is
//     rewritten to the backend-native file id before forwarding.
//   - Retrieve/cancel: the gateway batch id in the path is decoded and the path rewritten to the
//     backend-native id. The decoded backend must be the one serving the matched route.
//   - List: routed by "?model=" or the model recorded in a gateway "after" batch id.
//   - Responses: "id" becomes a gateway batch id and input/output/error file ids become gateway
//     file ids for the same backend and model, so the output can be fetched via the Files API.
//
// flagCodec is built from the command line flags and is used only when the filter config does not
// carry its own file id encryption config (see [filterapi.RuntimeConfig.FileIDCodec]).
func NewBatchesProcessorFactory(flagCodec idcodec.Codec) ProcessorFactory {
	return func(config *filterapi.RuntimeConfig, requestHeaders map[string]string, logger *slog.Logger, isUpstreamFilter bool, _ bool) (Processor, error) {
		codec := flagCodec
		if config != nil && config.FileIDCodec != nil {
			codec = config.FileIDCodec
		}
		return &batchesProcessor{
			codec:            codec,
			config:           config,
			requestHeaders:   requestHeaders,
			logger:           logger,
			isUpstreamFilter: isUpstreamFilter,
		}, nil
	}
}

// batchesProcessor implements [Processor] for the Batch API at both the router and upstream
// filter levels, mirroring [filesProcessor]: the router instance holds the per-request state and
// rewrites ids, while the upstream instance only captures the selected backend via SetBackend.
type batchesProcessor struct {
	codec            idcodec.Codec
	config           *filterapi.RuntimeConfig
	requestHeaders   map[string]string
	logger           *slog.Logger
	isUpstreamFilter bool

	op batchesOperation
	// backend is the LB-selected backend used to encode response ids; set only by SetBackend.
	backend *backendKey
	// decodedBackend is the backend decoded from a request id (input_file_id, path batch id, or a
	// list "after" id). SetBackend verifies the route-selected backend matches it.
	decodedBackend *backendKey
	// routingModel is the model used to route the request, recorded in minted response ids.
	routingModel string

	translator      translator.BatchesTranslator
	responseHeaders map[string]string

	// batchesRequestMetadata is the upstream request (without body) for translator.RequestBody.
	batchesRequestMetadata translator.BatchesRequest
	// requestBody is the native-id-substituted create body for translator.RequestBody.
	requestBody []byte

	// routeProcessor is the router processor, set by SetBackend on the upstream filter.
	routeProcessor *batchesProcessor
	// handler is the backend auth handler of the selected backend, set by SetBackend on the upstream filter.
	handler filterapi.BackendAuthHandler
	// backendName is the selected composite backend name used in access-log metadata.
	backendName string
	// headerMutator applies the selected backend's configured header mutation, set by SetBackend on
	// the upstream filter.
	headerMutator *headermutator.HeaderMutator
	// bodyMutator applies the selected backend's configured body mutation to a create request, set
	// by SetBackend on the upstream filter.
	bodyMutator *bodymutator.BodyMutator
}

var _ Processor = (*batchesProcessor)(nil)

// ProcessRequestHeaders implements [Processor.ProcessRequestHeaders].
func (p *batchesProcessor) ProcessRequestHeaders(ctx context.Context, _ *corev3.HeaderMap) (*extprocv3.ProcessingResponse, error) {
	if p.isUpstreamFilter {
		return p.translateUpstreamRequest(ctx)
	}

	method := p.requestHeaders[":method"]
	path := p.requestHeaders[":path"]
	op, id, err := classifyBatchesRequest(method, path)
	if err != nil {
		p.logger.Error("unsupported batches request", slog.String("method", method), slog.String("path", path))
		return createUserFacingErrorResponse(http.StatusNotFound, "NotFoundError", "unsupported Batch API request"), nil
	}
	p.op = op
	p.batchesRequestMetadata = translator.BatchesRequest{Path: path, Method: method}

	switch op {
	case batchesOpCreate:
		// Routing depends on input_file_id in the JSON body; defer to ProcessRequestBody.
		return requestHeadersResponse(p.newRequestHeaderMutation(), false), nil
	case batchesOpList:
		return p.handleListRequestHeaders()
	default: // retrieve, cancel
		return p.handleIDBearingRequestHeaders(op, id)
	}
}

// translateUpstreamRequest runs translator.RequestBody at the upstream filter, after SetBackend,
// and applies the returned headers and body. It mirrors filesProcessor.translateUpstreamRequest.
// The create translator owns provider-specific endpoint support: an error wrapping
// [translator.ErrUnsupportedBatchEndpoint] becomes a 400.
func (p *batchesProcessor) translateUpstreamRequest(ctx context.Context) (*extprocv3.ProcessingResponse, error) {
	rp := p.routeProcessor
	if rp == nil || rp.translator == nil {
		// No backend resolved.
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestHeaders{}}, nil
	}
	newHeaders, newBody, err := rp.translator.RequestBody(rp.requestBody, &rp.batchesRequestMetadata, false)
	if err != nil {
		if errors.Is(err, translator.ErrUnsupportedBatchEndpoint) {
			p.logger.Info("rejecting batch create with endpoint unsupported by backend",
				slog.String("endpoint", string(rp.batchesRequestMetadata.Endpoint)), slog.String("error", err.Error()))
			return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error", err.Error()), nil
		}
		if errors.Is(err, translator.ErrUnsupportedBatchInput) {
			p.logger.Info("rejecting batch create with input unsupported by backend", slog.String("error", err.Error()))
			return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error", err.Error()), nil
		}
		if userFacingErr := internalapi.GetUserFacingError(err); userFacingErr != nil {
			p.logger.Info("returning user-facing error for invalid batches request", slog.String("error", err.Error()))
			return createUserFacingErrorResponse(http.StatusUnprocessableEntity, "UnprocessableEntity", userFacingErr.Error()), nil
		}
		return nil, fmt.Errorf("failed to transform batches request: %w", err)
	}
	if p.bodyMutator.HasMutations() {
		// Apply the configured body mutation after the native input_file_id substitution and before
		// auth, so that request signing covers the body actually sent upstream.
		if newBody == nil {
			newBody = rp.requestBody
		}
		if mutated, mutErr := p.bodyMutator.Mutate(newBody); mutErr != nil {
			p.logger.Error("failed to apply body mutation to batches request", slog.String("error", mutErr.Error()))
		} else {
			newBody = mutated
		}
	}
	headerMutation, bodyMutation := mutationsFromTranslationResult(newHeaders, newBody)
	applyBackendHeaderMutation(p.headerMutator, p.requestHeaders, headerMutation)
	authBody := newBody
	if authBody == nil {
		authBody = rp.requestBody
	}
	if resp, err := applyUpstreamBackendAuth(ctx, p.handler, p.requestHeaders, headerMutation, authBody); err != nil || resp != nil {
		return resp, err
	}
	dm := mergeDynamicMetadata(
		buildBackendDynamicMetadata(p.backendName, p.requestHeaders[internalapi.ModelNameHeaderKeyDefault]),
		buildRequestHeaderDynamicMetadata(p.requestHeaders),
	)
	if bodyMutation == nil {
		return &extprocv3.ProcessingResponse{
			Response: &extprocv3.ProcessingResponse_RequestHeaders{
				RequestHeaders: &extprocv3.HeadersResponse{
					Response: &extprocv3.CommonResponse{
						HeaderMutation: headerMutation,
						Status:         extprocv3.CommonResponse_CONTINUE,
					},
				},
			},
			DynamicMetadata: dm,
		}, nil
	}
	setOverwriteHeader(headerMutation, "content-length", strconv.Itoa(len(newBody)))
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestHeaders{
			RequestHeaders: &extprocv3.HeadersResponse{
				Response: &extprocv3.CommonResponse{
					HeaderMutation: headerMutation,
					BodyMutation:   bodyMutation,
					Status:         extprocv3.CommonResponse_CONTINUE_AND_REPLACE,
				},
			},
		},
		DynamicMetadata: mergeDynamicMetadata(dm, buildContentLengthDynamicMetadataOnRequest(len(newBody))),
	}, nil
}

// handleListRequestHeaders sets up routing for GET /v1/batches. It is routed by "?model=", falling
// back to the model recorded in a gateway "after" batch id, which is rewritten to the native id.
// The routing-only "model" parameter is never forwarded upstream.
func (p *batchesProcessor) handleListRequestHeaders() (*extprocv3.ProcessingResponse, error) {
	path := p.requestHeaders[":path"]
	headerMutation := p.newRequestHeaderMutation()

	model := queryParam(path, "model")
	upstreamPath := setQueryParam(path, "model", "")

	if after := queryParam(path, "after"); after != "" {
		decoded, err := p.codec.Decode(after)
		if err != nil || decoded.Kind != idcodec.KindBatch || !isSafeNativeID(decoded.NativeID) {
			p.logger.Error("rejecting batches list request with undecodable after id", slog.String("after", after))
			return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error", "invalid after cursor"), nil
		}
		p.decodedBackend = &backendKey{namespace: decoded.Namespace, name: decoded.Name}
		if model == "" {
			model = decoded.Model
		}
		upstreamPath = setQueryParam(upstreamPath, "after", decoded.NativeID)
	}

	if model == "" {
		p.logger.Error("list batches request is missing the required model query parameter", slog.String("path", path))
		return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error", "the 'model' query parameter is required"), nil
	}
	if resp := p.rejectInvalidModel(model); resp != nil {
		return resp, nil
	}
	p.routeByModel(headerMutation, model)
	setOverwriteHeader(headerMutation, ":path", upstreamPath)
	p.batchesRequestMetadata.Path = upstreamPath
	p.batchesRequestMetadata.Model = model
	_, p.batchesRequestMetadata.Query = splitQuery(upstreamPath)
	return requestHeadersResponse(headerMutation, true), nil
}

// handleIDBearingRequestHeaders decodes the gateway batch id in the path, routes by the model
// recorded in it, and rewrites the path to the backend-native id. A forged id or an id of another
// kind yields a 404.
func (p *batchesProcessor) handleIDBearingRequestHeaders(op batchesOperation, gatewayID string) (*extprocv3.ProcessingResponse, error) {
	decoded, err := p.codec.Decode(gatewayID)
	if err != nil || decoded.Kind != idcodec.KindBatch || !isSafeNativeID(decoded.NativeID) {
		p.logger.Error("rejecting batches request with undecodable id", slog.String("id", gatewayID))
		return createUserFacingErrorResponse(http.StatusNotFound, "NotFoundError", fmt.Sprintf("No such Batch object: %s", gatewayID)), nil
	}
	p.decodedBackend = &backendKey{namespace: decoded.Namespace, name: decoded.Name}
	p.routingModel = decoded.Model

	headerMutation := p.newRequestHeaderMutation()
	nativePath := p.rewrittenPath(op, decoded.NativeID)
	setOverwriteHeader(headerMutation, ":path", nativePath)
	p.batchesRequestMetadata.NativeID = decoded.NativeID
	p.batchesRequestMetadata.Path = nativePath
	p.batchesRequestMetadata.Model = decoded.Model
	if decoded.Model != "" {
		p.routeByModel(headerMutation, decoded.Model)
	}
	return requestHeadersResponse(headerMutation, true), nil
}

// newRequestHeaderMutation returns a header mutation that preserves the original (client-facing)
// request path in originalPathHeader, so the upstream filter resolves this processor.
func (p *batchesProcessor) newRequestHeaderMutation() *extprocv3.HeaderMutation {
	headerMutation := &extprocv3.HeaderMutation{}
	setOverwriteHeader(headerMutation, originalPathHeader, p.requestHeaders[":path"])
	return headerMutation
}

// rejectInvalidModel returns a 400 response when a client-supplied model (the list "?model="
// parameter, which is percent-decoded, or a storage-URI create's JSON "model", which can hold
// escapes) cannot be used, and nil otherwise. The model must be:
//   - a valid header value: Envoy rejects a header mutation carrying control characters and
//     resets the stream. httpguts applies the same rule as Envoy's codec: SP and HTAB are valid,
//     other controls and DEL are not.
//   - recordable in a gateway id: the model is encoded into every batch id and list cursor in
//     the response, and idcodec rejects some characters. Failing only then would return a 502
//     after the upstream already created the job, losing its batch id.
//
// Models decoded from gateway ids were checked when the id was minted, so they are not checked
// again.
func (p *batchesProcessor) rejectInvalidModel(model string) *extprocv3.ProcessingResponse {
	if httpguts.ValidHeaderFieldValue(model) && idcodec.ValidModel(model) {
		return nil
	}
	p.logger.Error("rejecting batches request due to invalid model name characters",
		slog.String("path", p.requestHeaders[":path"]))
	return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error",
		"malformed request: model name contains invalid characters")
}

// routeByModel records model as the routing model and sets the model header used for route matching.
func (p *batchesProcessor) routeByModel(headerMutation *extprocv3.HeaderMutation, model string) {
	p.routingModel = model
	setOverwriteHeader(headerMutation, internalapi.ModelNameHeaderKeyDefault, model)
	p.requestHeaders[internalapi.ModelNameHeaderKeyDefault] = model
}

// ProcessRequestBody implements [Processor.ProcessRequestBody]. Only create has a body to process:
// the gateway input_file_id is decoded to route the request and replaced by the native file id.
func (p *batchesProcessor) ProcessRequestBody(_ context.Context, rawBody *extprocv3.HttpBody) (*extprocv3.ProcessingResponse, error) {
	if p.isUpstreamFilter || p.op != batchesOpCreate {
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestBody{}}, nil
	}
	body := rawBody.GetBody()
	if !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
		return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error", "request body must be a JSON object"), nil
	}
	// gjson/sjson read and rewrite only the first occurrence of a member, while common upstream
	// parsers use the last one. A repeated input_file_id could therefore pass the ownership check
	// with a gateway id and have the provider use a later, unvalidated id, so reject duplicates.
	if key, dup := duplicateTopLevelKey(body); dup {
		p.logger.Info("rejecting batch create with duplicate member", slog.String("key", key))
		return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("duplicate field %q in request body", key)), nil
	}

	// Endpoint support is provider-specific, so it is checked by the create translator in the
	// upstream filter once the backend is known (see translateUpstreamRequest).
	p.batchesRequestMetadata.Endpoint = openai.BatchNewParamsEndpoint(gjson.GetBytes(body, "endpoint").String())

	inputFileID := gjson.GetBytes(body, "input_file_id").String()
	if inputFileID == "" {
		return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error", "the 'input_file_id' field is required"), nil
	}
	if isStorageURI(inputFileID) {
		return p.handleStorageURICreate(body)
	}
	decoded, err := p.codec.Decode(inputFileID)
	if err != nil || decoded.Kind != idcodec.KindFile || !isSafeNativeID(decoded.NativeID) {
		p.logger.Info("rejecting batch create with undecodable input_file_id", slog.String("input_file_id", inputFileID))
		return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("invalid input_file_id: %s", inputFileID)), nil
	}
	if decoded.Model == "" {
		return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error",
			"input_file_id carries no routing model"), nil
	}
	p.decodedBackend = &backendKey{namespace: decoded.Namespace, name: decoded.Name}

	newBody, err := sjson.SetBytes(body, "input_file_id", decoded.NativeID)
	if err != nil {
		p.logger.Error("failed to rewrite batch input_file_id", slog.String("error", err.Error()))
		return createUserFacingErrorResponse(http.StatusInternalServerError, "internal_error", "failed to rewrite input_file_id"), nil
	}
	p.requestBody = newBody

	headerMutation := p.newRequestHeaderMutation()
	p.routeByModel(headerMutation, decoded.Model)
	p.batchesRequestMetadata.Model = decoded.Model
	setOverwriteHeader(headerMutation, "content-length", strconv.Itoa(len(newBody)))
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestBody{RequestBody: &extprocv3.BodyResponse{
			Response: &extprocv3.CommonResponse{
				HeaderMutation:  headerMutation,
				BodyMutation:    &extprocv3.BodyMutation{Mutation: &extprocv3.BodyMutation_Body{Body: newBody}},
				ClearRouteCache: true,
			},
		}},
	}, nil
}

// handleStorageURICreate routes a create whose input_file_id is a provider storage URI (e.g. a
// "gs://" Cloud Storage URI) rather than a gateway file id. There is no id to carry the model, so
// the request is routed by the "model" extension field, and the URI is forwarded unchanged.
func (p *batchesProcessor) handleStorageURICreate(body []byte) (*extprocv3.ProcessingResponse, error) {
	model := gjson.GetBytes(body, "model").String()
	if model == "" {
		return createUserFacingErrorResponse(http.StatusBadRequest, "invalid_request_error",
			"the 'model' field is required when input_file_id is a storage URI"), nil
	}
	if resp := p.rejectInvalidModel(model); resp != nil {
		return resp, nil
	}
	p.requestBody = body
	headerMutation := p.newRequestHeaderMutation()
	p.routeByModel(headerMutation, model)
	p.batchesRequestMetadata.Model = model
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestBody{RequestBody: &extprocv3.BodyResponse{
			Response: &extprocv3.CommonResponse{HeaderMutation: headerMutation, ClearRouteCache: true},
		}},
	}, nil
}

// isStorageURI reports whether a batch file field holds a provider storage URI ("gs://...")
// instead of a gateway file id. Such values are forwarded and returned unchanged.
func isStorageURI(v string) bool {
	return strings.HasPrefix(v, "gs://")
}

// ProcessResponseHeaders implements [Processor.ProcessResponseHeaders]. Captures the upstream
// response headers for the status check and translator calls.
func (p *batchesProcessor) ProcessResponseHeaders(_ context.Context, headers *corev3.HeaderMap) (*extprocv3.ProcessingResponse, error) {
	if !p.isUpstreamFilter {
		p.responseHeaders = make(map[string]string, len(headers.GetHeaders()))
		for _, h := range headers.GetHeaders() {
			p.responseHeaders[h.Key] = string(h.GetRawValue())
		}
	}
	return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseHeaders{}}, nil
}

// ProcessResponseBody implements [Processor.ProcessResponseBody]. Successful bodies are decoded
// per content-encoding and get their backend-native ids re-encoded into gateway ids; error bodies
// pass through unchanged.
func (p *batchesProcessor) ProcessResponseBody(_ context.Context, body *extprocv3.HttpBody) (*extprocv3.ProcessingResponse, error) {
	if p.isUpstreamFilter {
		return passThroughResponseBody(), nil
	}
	// Upstreams may compress the response (e.g. Vertex AI answers with gzip). Every rewrite below
	// works on the decoded JSON, so decode once and drop content-encoding when the body is replaced.
	raw, isEncoded, err := decodeResponseBody(body.GetBody(), p.responseHeaders["content-encoding"])
	if !isSuccessStatus(p.responseHeaders) {
		if err != nil {
			// The upstream error must still reach the client: pass it through unchanged rather than
			// replacing it with a gateway decode error.
			p.logger.Error("failed to decode batches error response body; passing it through", slog.String("error", err.Error()))
			return passThroughResponseBody(), nil
		}
		return withDecodedBody(p.translateResponseError(raw), isEncoded), nil
	}
	if err != nil {
		p.logger.Error("failed to decode batches response body", slog.String("error", err.Error()))
		return batchesReEncodeError("failed to decode upstream batches response"), nil
	}
	workingBody, errResp := p.translatedResponseBody(raw)
	if errResp != nil {
		return errResp, nil
	}
	var newBody []byte
	if p.op == batchesOpList {
		newBody, err = p.reEncodeList(workingBody)
	} else {
		newBody, err = p.reEncodeBatch(workingBody, "")
	}
	if err != nil {
		p.logger.Error("failed to re-encode batches response", slog.String("error", err.Error()))
		return batchesReEncodeError(err.Error()), nil
	}
	return withDecodedBody(bodyMutationResponse(newBody), isEncoded), nil
}

// translatedResponseBody validates that the response can be re-encoded and runs the translator.
func (p *batchesProcessor) translatedResponseBody(raw []byte) ([]byte, *extprocv3.ProcessingResponse) {
	if p.backend == nil {
		if p.routingModel != "" {
			p.logger.Error("no route matched the batch model; backend unknown", slog.String("model", p.routingModel))
			return nil, batchesReEncodeError(fmt.Sprintf("no backend route found for model %q", p.routingModel))
		}
		return nil, batchesReEncodeError("backend unknown for upstream batches response")
	}
	// Only a translator that builds the batch without reading the body (e.g. the GCP Vertex AI
	// cancel translator) accepts an empty body; for the others it is an error.
	if len(raw) == 0 && !acceptsEmptyResponseBody(p.translator) {
		return nil, batchesReEncodeError("empty body in upstream batches response")
	}
	if p.translator == nil || p.responseHeaders == nil {
		return raw, nil
	}
	_, mutatedBody, _, _, err := p.translator.ResponseBody(p.responseHeaders, bytes.NewReader(raw), true, nil)
	if err != nil {
		p.logger.Error("failed to translate batches response body", slog.String("error", err.Error()))
		return nil, batchesReEncodeError("failed to process upstream batches response")
	}
	if mutatedBody != nil {
		return mutatedBody, nil
	}
	return raw, nil
}

// acceptsEmptyResponseBody reports whether t builds the response without reading the body.
func acceptsEmptyResponseBody(t translator.BatchesTranslator) bool {
	b, ok := t.(translator.BodylessResponseTranslator)
	return ok && b.AcceptsEmptyResponseBody()
}

// translateResponseError runs translator.ResponseError on a non-2xx response body so provider
// error envelopes reach the client in the OpenAI shape. If translation fails, the upstream error
// is passed through unchanged rather than replaced by a gateway error.
func (p *batchesProcessor) translateResponseError(raw []byte) *extprocv3.ProcessingResponse {
	if p.translator == nil {
		return passThroughResponseBody()
	}
	newHeaders, newBody, err := p.translator.ResponseError(p.responseHeaders, bytes.NewReader(raw))
	if err != nil {
		p.logger.Error("failed to translate batches error response; passing it through", slog.String("error", err.Error()))
		return passThroughResponseBody()
	}
	return translatedBodyResponse(newHeaders, newBody)
}

// encodeID encodes a backend-native id of the given kind into a gateway id for the current backend.
func (p *batchesProcessor) encodeID(kind, nativeID string) (string, error) {
	if !isSafeNativeID(nativeID) {
		return "", fmt.Errorf("unsafe backend-native %s id %q", kind, nativeID)
	}
	return p.codec.Encode(&idcodec.BackendID{
		Namespace: p.backend.namespace,
		Name:      p.backend.name,
		Kind:      kind,
		Model:     p.routingModel,
		NativeID:  nativeID,
	})
}

// reEncodeBatch rewrites the batch object found at the gjson path prefix (e.g. "" or "data.3.").
// "id" is required and becomes a gateway batch id; non-empty file id fields become gateway file
// ids. Unknown fields are preserved.
func (p *batchesProcessor) reEncodeBatch(body []byte, prefix string) ([]byte, error) {
	nativeID := gjson.GetBytes(body, prefix+"id").String()
	if nativeID == "" {
		return nil, fmt.Errorf("missing id in upstream batches response")
	}
	gw, err := p.encodeID(idcodec.KindBatch, nativeID)
	if err != nil {
		return nil, fmt.Errorf("failed to encode batch id in upstream batches response")
	}
	if body, err = sjson.SetBytes(body, prefix+"id", gw); err != nil {
		return nil, err
	}
	for _, field := range batchFileIDFields {
		v := gjson.GetBytes(body, prefix+field)
		if v.Type != gjson.String || v.String() == "" || isStorageURI(v.String()) {
			continue
		}
		gw, err := p.encodeID(idcodec.KindFile, v.String())
		if err != nil {
			return nil, fmt.Errorf("failed to encode %s in upstream batches response", field)
		}
		if body, err = sjson.SetBytes(body, prefix+field, gw); err != nil {
			return nil, err
		}
	}
	return body, nil
}

// reEncodeList re-encodes every batch in a list page plus first_id/last_id.
func (p *batchesProcessor) reEncodeList(body []byte) ([]byte, error) {
	data := gjson.GetBytes(body, "data")
	if !data.IsArray() {
		return nil, fmt.Errorf("invalid or non-list body in upstream batches list response")
	}
	var err error
	for i := range len(data.Array()) {
		if body, err = p.reEncodeBatch(body, "data."+strconv.Itoa(i)+"."); err != nil {
			return nil, err
		}
	}
	// Never leak backend-native first_id/last_id.
	for _, field := range []string{"first_id", "last_id"} {
		v := gjson.GetBytes(body, field)
		if v.Type != gjson.String || v.String() == "" {
			continue
		}
		gw, err := p.encodeID(idcodec.KindBatch, v.String())
		if err != nil {
			return nil, fmt.Errorf("failed to encode %s in upstream batches list response", field)
		}
		if body, err = sjson.SetBytes(body, field, gw); err != nil {
			return nil, err
		}
	}
	return body, nil
}

// SetBackend implements [Processor.SetBackend]. It enforces the single-backend restriction,
// verifies that a backend decoded from a request id matches the selected backend, records the
// backend used to encode response ids, and resolves the translator. On a retry the last backend wins.
func (p *batchesProcessor) SetBackend(_ context.Context, backend *filterapi.RuntimeBackend, _ string, routeProcessor Processor) error {
	rp, ok := routeProcessor.(*batchesProcessor)
	if !ok {
		panic(fmt.Sprintf("BUG: expected routeProcessor to be *batchesProcessor, got %T", routeProcessor))
	}

	if n := routeRuleBackendCount(rp.config, backend.Backend.Name); n > 1 {
		rp.logger.Error("batch API supports exactly one backend per route rule",
			slog.String("backend", backend.Backend.Name), slog.Int("backends", n))
		return fmt.Errorf("batch API supports exactly one backend per route rule, but the rule serving %q has %d backends", backend.Backend.Name, n)
	}

	identity, ok := backendIdentity(backend.Backend)
	if !ok {
		return fmt.Errorf("could not parse backend identity %q for batches request", backend.Backend.Name)
	}
	ns, name := identity.namespace, identity.name
	if d := rp.decodedBackend; d != nil && (d.namespace != ns || d.name != name) {
		rp.logger.Error("id belongs to a different backend than the one serving the route",
			slog.String("id_backend", d.namespace+"/"+d.name), slog.String("selected_backend", ns+"/"+name))
		return fmt.Errorf("id belongs to backend %s/%s, but the request was routed to %s/%s", d.namespace, d.name, ns, name)
	}
	rp.backend = &identity
	rp.batchesRequestMetadata.ModelNameOverride = backend.Backend.ModelNameOverride
	p.routeProcessor = rp
	p.handler = backend.Handler
	p.backendName = backend.Backend.Name
	p.headerMutator = headermutator.NewHeaderMutator(backend.Backend.HeaderMutation, rp.requestHeaders)
	if rp.op == batchesOpCreate {
		// Only create carries a JSON body; the other operations have none to mutate.
		p.bodyMutator = bodymutator.NewBodyMutator(backend.Backend.BodyMutation, rp.requestBody)
	}

	if err := rp.resolveTranslator(backend.Backend.Schema); err != nil {
		return fmt.Errorf("batch API not supported for schema %s: %w", backend.Backend.Schema.Name, err)
	}
	return nil
}

// resolveTranslator selects the BatchesTranslator for the backend schema and the receiver's op.
func (p *batchesProcessor) resolveTranslator(schema filterapi.VersionedAPISchema) error {
	var t translator.BatchesTranslator
	var err error
	switch p.op {
	case batchesOpCreate:
		t, err = translator.NewBatchCreateTranslator(schema)
	case batchesOpList:
		t, err = translator.NewBatchListTranslator(schema)
	case batchesOpRetrieve:
		t, err = translator.NewBatchRetrieveTranslator(schema)
	case batchesOpCancel:
		t, err = translator.NewBatchCancelTranslator(schema)
	default:
		return fmt.Errorf("resolveTranslator: unsupported operation %d", p.op)
	}
	if err != nil {
		return err
	}
	p.translator = t
	return nil
}

// rewrittenPath reconstructs the request path with the backend-native id in place of the gateway
// id, preserving any configured prefix before the "/v1/batches" marker and the query.
func (p *batchesProcessor) rewrittenPath(op batchesOperation, nativeID string) string {
	pathOnly, query := splitQuery(p.requestHeaders[":path"])
	idx := strings.LastIndex(pathOnly, batchesPathMarker)
	base := pathOnly[:idx+len(batchesPathMarker)]
	suffix := "/" + url.PathEscape(nativeID)
	if op == batchesOpCancel {
		suffix += "/cancel"
	}
	return base + suffix + query
}

// classifyBatchesRequest determines the Batch API operation and (where present) the path id.
func classifyBatchesRequest(method, rawPath string) (op batchesOperation, id string, err error) {
	pathOnly, _ := splitQuery(rawPath)
	idx := strings.LastIndex(pathOnly, batchesPathMarker)
	if idx == -1 {
		return 0, "", fmt.Errorf("not a batches path: %s", rawPath)
	}
	suffix := pathOnly[idx+len(batchesPathMarker):]

	if suffix == "" || suffix == "/" {
		switch method {
		case http.MethodPost:
			return batchesOpCreate, "", nil
		case http.MethodGet:
			return batchesOpList, "", nil
		}
		return 0, "", fmt.Errorf("unsupported method %s for %s", method, rawPath)
	}
	if !strings.HasPrefix(suffix, "/") {
		return 0, "", fmt.Errorf("not a batches path: %s", rawPath)
	}

	segs := strings.Split(suffix[1:], "/")
	switch {
	case len(segs) == 1 && segs[0] != "" && method == http.MethodGet:
		return batchesOpRetrieve, segs[0], nil
	case len(segs) == 2 && segs[0] != "" && segs[1] == "cancel" && method == http.MethodPost:
		return batchesOpCancel, segs[0], nil
	}
	return 0, "", fmt.Errorf("unsupported method %s for %s", method, rawPath)
}

// batchesReEncodeError returns an HTTP 502 ImmediateResponse for responses whose ids cannot be
// safely re-encoded; forwarding them would leak backend-native ids.
func batchesReEncodeError(msg string) *extprocv3.ProcessingResponse {
	return createUserFacingErrorResponse(http.StatusBadGateway, "upstream_error", msg)
}
