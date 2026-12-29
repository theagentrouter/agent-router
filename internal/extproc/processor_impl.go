// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3http "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/google/cel-go/cel"
	"golang.org/x/net/http/httpguts"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/backendauth"
	"github.com/envoyproxy/ai-gateway/internal/bodymutator"
	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/headermutator"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/llmcostcel"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

// LogRequestHeaderAttributes is the mapping of request headers to log as dynamic metadata attributes.
// This is configured at the startup of the extproc server.
var LogRequestHeaderAttributes map[string]string

// NewFactory creates a ProcessorFactory with the given parameters.
//
// Type Parameters:
// * ReqT: The request type.
// * RespT: The response type.
// * RespChunkT: The chunk type for streaming responses.
//
// Parameters:
// * f: Metrics factory for creating metrics instances.
// * tracer: Request tracer for tracing requests and responses.
// * parseBody: Function to parse the request body.
// * selectTranslator: Function to select the appropriate translator based on the output schema.
// * spec: The endpoint spec used by the router processors; it also binds the type parameters.
//
// Returns:
// * ProcessorFactory: A factory function to create processors based on the configuration.
func NewFactory[ReqT any, RespT any, RespChunkT any, EndpointSpecT endpointspec.Spec[ReqT, RespT, RespChunkT]](
	f metrics.Factory,
	tracer tracingapi.RequestTracer[ReqT, RespT, RespChunkT],
	spec EndpointSpecT,
) ProcessorFactory {
	return func(config *filterapi.RuntimeConfig, requestHeaders map[string]string, logger *slog.Logger, isUpstreamFilter bool, enableRedaction bool) (Processor, error) {
		logger = logger.With("isUpstreamFilter", fmt.Sprintf("%v", isUpstreamFilter))
		if !isUpstreamFilter {
			p := newRouterProcessor[ReqT, RespT, RespChunkT, EndpointSpecT](config, requestHeaders, logger, tracer, enableRedaction)
			p.eh = spec
			return p, nil
		}
		return newUpstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT](requestHeaders, f.NewMetrics(), logger), nil
	}
}

type (
	// routerProcessor implements [Processor] for the router filter for the standard LLM endpoints.
	routerProcessor[ReqT, RespT, RespChunkT any, EndpointSpecT endpointspec.Spec[ReqT, RespT, RespChunkT]] struct {
		eh EndpointSpecT

		passThroughProcessor
		// upstreamFilter is the upstream filter that is used to process the request at the upstream filter.
		// This will be updated when the request is retried.
		//
		// On the response handling path, we don't need to do any operation until successful, so we use the implementation
		// of the upstream filter to handle the response at the router filter.
		//
		// TODO: this is a bit of a hack and dirty workaround, so revert this to a cleaner design later.
		upstreamFilter *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]
		logger         *slog.Logger
		config         *filterapi.RuntimeConfig
		requestHeaders map[string]string
		// originalRequestBody is the original request body that is passed to the upstream filter.
		// This is used to perform the transformation of the request body on the original input
		// when the request is retried.
		originalRequestBody    *ReqT
		originalRequestBodyRaw []byte
		originalModel          internalapi.OriginalModel
		forceBodyMutation      bool
		// tracer is the tracer used for requests.
		tracer tracingapi.RequestTracer[ReqT, RespT, RespChunkT]
		// span is the tracing span for this request, created in ProcessRequestBody.
		span tracingapi.Span[RespT, RespChunkT]
		// upstreamFilterCount is the number of upstream filters that have been processed.
		// This is used to determine if the request is a retry request.
		upstreamFilterCount int
		// localReplyEmitted records that the gateway answered the request itself with an
		// ImmediateResponse. Envoy sends that local reply back through the response path,
		// where it would otherwise be handled as if it came from the upstream.
		localReplyEmitted bool
		stream            bool
		debugLogEnabled   bool
		enableRedaction   bool
	}
	// upstreamProcessor implements [Processor] for the upstream filter for the standard LLM endpoints.
	//
	// This will be used together with [routerProcessor].
	upstreamProcessor[ReqT, RespT, RespChunkT any, EndpointSpecT endpointspec.Spec[ReqT, RespT, RespChunkT]] struct {
		parent *routerProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]

		logger                   *slog.Logger
		requestHeaders           map[string]string
		responseHeaders          map[string]string
		responseEncoding         string
		compressedBuf            []byte // accumulates raw compressed bytes across streaming chunks
		decompressedOffset       int    // tracks decompressed bytes already returned
		responseStreamTerminated bool   // a terminal SSE error was returned; discard any later upstream chunks
		translator               translator.Translator[ReqT, tracingapi.Span[RespT, RespChunkT]]
		modelNameOverride        internalapi.ModelNameOverride
		headerMutator            *headermutator.HeaderMutator
		bodyMutator              *bodymutator.BodyMutator
		backendName              string
		aiServiceBackendName     string
		bedrockOpenAI            bool
		routeName                string
		handler                  filterapi.BackendAuthHandler
		// unsupportedBackendErr is set by SetBackend and answered as a 422 in ProcessRequestHeaders.
		unsupportedBackendErr error
		// cost is the cost of the request that is accumulated during the processing of the response.
		costs    metrics.TokenUsage
		estimate *costEstimate
		// metrics tracking.
		metrics metrics.Metrics
	}
)

func newRouterProcessor[ReqT, RespT, RespChunkT any, EndpointSpecT endpointspec.Spec[ReqT, RespT, RespChunkT]](
	config *filterapi.RuntimeConfig,
	requestHeaders map[string]string,
	logger *slog.Logger,
	tracer tracingapi.RequestTracer[ReqT, RespT, RespChunkT],
	enableRedaction bool,
) *routerProcessor[ReqT, RespT, RespChunkT, EndpointSpecT] {
	debugLogEnabled := logger.Enabled(context.Background(), slog.LevelDebug)
	return &routerProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]{
		config:            config,
		requestHeaders:    requestHeaders,
		logger:            logger,
		tracer:            tracer,
		forceBodyMutation: false,
		debugLogEnabled:   debugLogEnabled,
		enableRedaction:   enableRedaction,
	}
}

func newUpstreamProcessor[ReqT, RespT, RespChunkT any, EndpointSpecT endpointspec.Spec[ReqT, RespT, RespChunkT]](
	reqHeader map[string]string, metrics metrics.Metrics,
	logger *slog.Logger,
) *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT] {
	return &upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]{
		requestHeaders: reqHeader,
		metrics:        metrics,
		logger:         logger,
	}
}

// ProcessResponseHeaders implements [Processor.ProcessResponseHeaders].
func (r *routerProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) ProcessResponseHeaders(ctx context.Context, headerMap *corev3.HeaderMap) (*extprocv3.ProcessingResponse, error) {
	// If the request failed to route and/or immediate response was returned before the upstream filter was set,
	// r.upstreamFilter can be nil.
	if r.upstreamFilter != nil { // See the comment on the "upstreamFilter" field.
		return r.upstreamFilter.ProcessResponseHeaders(ctx, headerMap)
	}
	return r.passThroughProcessor.ProcessResponseHeaders(ctx, headerMap)
}

// ProcessResponseBody implements [Processor.ProcessResponseBody].
func (r *routerProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) ProcessResponseBody(ctx context.Context, body *extprocv3.HttpBody) (resp *extprocv3.ProcessingResponse, err error) {
	// If the request failed to route and/or immediate response was returned before the upstream filter was set,
	// r.upstreamFilter can be nil.
	if r.upstreamFilter != nil { // See the comment on the "upstreamFilter" field.
		resp, err = r.upstreamFilter.ProcessResponseBody(ctx, body)
	} else {
		resp, err = r.passThroughProcessor.ProcessResponseBody(ctx, body)
	}
	return
}

// formatUserFacingErrorJSON formats a user-facing error as a JSON response body.
// Returns JSON in format: {"type":"error","error":{"type":"<errorType>","code":"<statusCode>","message":"<message>"}}
// The values are JSON-encoded, so messages that quote user input (e.g. a malformed parameter) stay valid JSON.
func formatUserFacingErrorJSON(errorType string, statusCode int, message string) []byte {
	// Marshalling a struct of plain strings cannot fail.
	body, _ := json.Marshal(userFacingError{
		Type: "error",
		Error: userFacingErrorDetail{
			Type:    errorType,
			Code:    strconv.Itoa(statusCode),
			Message: message,
		},
	})
	return body
}

type userFacingError struct {
	Type  string                `json:"type"`
	Error userFacingErrorDetail `json:"error"`
}

type userFacingErrorDetail struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// respondLocally answers the request from the gateway itself instead of dispatching it upstream.
//
// The immediate response is delivered as an Envoy local reply, which travels back through the
// response path. It records that on the parent so [upstreamProcessor.ProcessResponseBody] can
// skip it, and ends the span here because the response path no longer will.
func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) respondLocally(ctx context.Context, statusCode int, errorType, message string) *extprocv3.ProcessingResponse {
	u.metrics.RecordRequestCompletion(ctx, false, u.requestHeaders)
	resp := createUserFacingErrorResponse(statusCode, errorType, message)
	// Envoy keeps an earlier attempt's estimate across retries and only the router sees the final response,
	// so the local reply zeroes the charge.
	if hasRequestCosts(u.parent.config) {
		resp.DynamicMetadata = u.dropCostEstimate()
	}
	u.parent.localReplyEmitted = true
	if u.parent.span != nil {
		u.parent.span.EndSpanOnError(statusCode, resp.GetImmediateResponse().GetBody())
	}
	return resp
}

// createUserFacingErrorResponse creates an ImmediateResponse for user-facing errors with JSON body.
func createUserFacingErrorResponse(statusCode int, errorType string, message string) *extprocv3.ProcessingResponse {
	body := formatUserFacingErrorJSON(errorType, statusCode, message)
	headerMutation := &extprocv3.HeaderMutation{}
	setHeader(headerMutation, "content-type", "application/json")
	setHeader(headerMutation, "content-length", strconv.Itoa(len(body)))

	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ImmediateResponse{
			ImmediateResponse: &extprocv3.ImmediateResponse{
				Status:     &typev3.HttpStatus{Code: typev3.StatusCode(statusCode)}, // #nosec G115 - HTTP status codes are always in valid int32 range
				Headers:    headerMutation,
				Body:       body,
				GrpcStatus: &extprocv3.GrpcStatus{Status: uint32(codes.InvalidArgument)},
			},
		},
	}
}

// ProcessRequestBody implements [Processor.ProcessRequestBody].
func (r *routerProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) ProcessRequestBody(ctx context.Context, rawBody *extprocv3.HttpBody) (*extprocv3.ProcessingResponse, error) {
	var (
		originalModel       internalapi.OriginalModel
		body                *ReqT
		stream              bool
		mutatedOriginalBody []byte
		err                 error
	)
	costConfigured := hasRequestCosts(r.config)
	contentType := r.requestHeaders["content-type"]
	if isMultipart(contentType) {
		originalModel, body, stream, mutatedOriginalBody, err = r.eh.ParseMultipartBody(rawBody.Body, contentType, costConfigured)
	} else {
		originalModel, body, stream, mutatedOriginalBody, err = r.eh.ParseBody(rawBody.Body, costConfigured)
	}
	if err != nil {
		if userFacingErr := internalapi.GetUserFacingError(err); userFacingErr != nil {
			// return to user as 400 -  e.g., "malformed request: failed to parse JSON for /v1/chat/completions"
			r.logger.Error("returning user-facing error for malformed request", slog.String("error", err.Error()))
			return createUserFacingErrorResponse(400, "BadRequest", userFacingErr.Error()), nil
		}
		return nil, fmt.Errorf("failed to parse request body: %w", err)
	}
	// The decoded model aliases the request body; clone it so the header map, metrics, and
	// other consumers that outlive the request don't retain the body.
	originalModel = strings.Clone(originalModel)
	// Control characters are not valid in the header value. httpguts applies the same rule as
	// Envoy's codec, so SP and HTAB stay valid and only controls and DEL are refused.
	if !httpguts.ValidHeaderFieldValue(originalModel) {
		r.logger.Error("rejecting model name due to invalid characters")
		return createUserFacingErrorResponse(400, "BadRequest",
			"malformed request: model name contains invalid characters"), nil
	}

	// Use the request-scoped logger from context if available, otherwise fall back to processor logger
	logger := loggerFromContext(ctx)
	if logger == nil {
		logger = r.logger
	}

	// Only log parsed request body when redaction is enabled
	if r.debugLogEnabled && r.enableRedaction {
		if redactedBody, err := r.eh.RedactSensitiveInfoFromRequest(body); err != nil {
			logger.Warn("failed to redact sensitive info from request, ignoring and continuing", slog.Any("error", err))
		} else {
			if jsonBody, err := json.Marshal(redactedBody); err != nil {
				logger.Error("failed to marshal redacted request for logging, ignoring and continuing", slog.Any("error", err))
			} else {
				logger.Debug("request body processing", slog.Any("request", string(jsonBody)))
			}
		}
	}

	if mutatedOriginalBody != nil {
		r.originalRequestBodyRaw = mutatedOriginalBody
		r.forceBodyMutation = true
	} else {
		r.originalRequestBodyRaw = rawBody.Body
	}

	r.requestHeaders[internalapi.ModelNameHeaderKeyDefault] = originalModel

	var additionalHeaders []*corev3.HeaderValueOption
	additionalHeaders = append(additionalHeaders, &corev3.HeaderValueOption{
		// Set the original model to the request header with the key `x-ai-eg-model`.
		// This header is owned by the gateway, so overwrite any client-supplied value instead of appending.
		AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
		Header:       &corev3.HeaderValue{Key: internalapi.ModelNameHeaderKeyDefault, RawValue: []byte(originalModel)},
	})
	originalPath := r.requestHeaders[":path"]
	// This original-path header is owned by extproc, so set it unconditionally.
	// A client-supplied or pre-existing value must not shadow the gateway's own value,
	// as downstream logic (e.g. processor lookup on retry) keys off it.
	r.requestHeaders[originalPathHeader] = originalPath
	additionalHeaders = append(additionalHeaders, &corev3.HeaderValueOption{
		// Overwrite unconditionally so a client-supplied or pre-existing value is replaced, not appended.
		AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
		Header:       &corev3.HeaderValue{Key: originalPathHeader, RawValue: []byte(originalPath)},
	})
	r.originalModel = originalModel
	r.originalRequestBody = body
	r.stream = stream

	// Tracing may need to inject headers, so create a header mutation here.
	headerMutation := &extprocv3.HeaderMutation{
		SetHeaders: additionalHeaders,
	}
	// Trace the client body (rawBody.Body), not originalRequestBodyRaw. ParseBody may
	// rewrite originalRequestBodyRaw (e.g. inject stream_options.include_usage when
	// request costs are enabled); that mutated slice is only for upstream replay.
	// When there is no mutation the two share the same backing array, so span
	// attributes can still alias the processor-retained buffer.
	r.span = r.tracer.StartSpanAndInjectHeaders(
		ctx,
		r.requestHeaders,
		&headerMutationCarrier{m: headerMutation},
		body,
		rawBody.Body,
	)

	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestBody{
			RequestBody: &extprocv3.BodyResponse{
				Response: &extprocv3.CommonResponse{
					HeaderMutation:  headerMutation,
					ClearRouteCache: true,
				},
			},
		},
	}, nil
}

func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) onRetry() bool {
	return u.parent.upstreamFilterCount > 1
}

// ProcessRequestHeaders implements [Processor.ProcessRequestHeaders].
//
// At the upstream filter, we already have the original request body at request headers phase.
// So, we simply do the translation and upstream auth at this stage, and send them back to Envoy
// with the status CONTINUE_AND_REPLACE. This allows Envoy to not send the request body again
// to the extproc.
func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) ProcessRequestHeaders(ctx context.Context, _ *corev3.HeaderMap) (res *extprocv3.ProcessingResponse, err error) {
	defer func() {
		if err != nil {
			u.metrics.RecordRequestCompletion(ctx, false, u.requestHeaders)
		}
	}()

	// Start tracking metrics for this request.
	u.metrics.StartRequest(u.requestHeaders)
	// Set the original model from the request body before any overrides
	u.metrics.SetOriginalModel(u.parent.originalModel)
	// Set the request model for metrics from the original model or override if applied.
	reqModel := cmp.Or(u.requestHeaders[internalapi.ModelNameHeaderKeyDefault], u.parent.originalModel)
	u.metrics.SetRequestModel(reqModel)

	if u.unsupportedBackendErr != nil {
		return u.respondLocally(ctx, 422, "UnprocessableEntity", u.unsupportedBackendErr.Error()), nil
	}

	// We force the body mutation in the following cases:
	// * The request is a retry request because the body mutation might have happened the previous iteration.
	// * The request is a streaming request, and the IncludeUsage option is set to false since we need to ensure that
	//	the token usage is calculated correctly without being bypassed.
	forceBodyMutation := u.onRetry() || u.parent.forceBodyMutation
	newHeaders, newBody, err := u.translator.RequestBody(u.parent.originalRequestBodyRaw, u.parent.originalRequestBody, forceBodyMutation)
	if err != nil {
		if userFacingErr := internalapi.GetUserFacingError(err); userFacingErr != nil {
			// return to user as 422 -  e.g., "invalid request body: tool_choice type not supported"
			u.logger.Info("returning user-facing error for invalid request", slog.String("error", err.Error()))
			return u.respondLocally(ctx, 422, "UnprocessableEntity", userFacingErr.Error()), nil
		}
		return nil, fmt.Errorf("failed to transform request: %w", err)
	}

	headerMutation, bodyMutation := mutationsFromTranslationResult(newHeaders, newBody)

	// Apply header mutations from the route and also restore original headers on retry.
	if h := u.headerMutator; h != nil {
		sets, removes := u.headerMutator.Mutate(u.requestHeaders, u.onRetry())
		headerMutation.RemoveHeaders = append(headerMutation.RemoveHeaders, removes...)
		for _, hdr := range sets {
			headerMutation.SetHeaders = append(headerMutation.SetHeaders, &corev3.HeaderValueOption{
				AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
				Header: &corev3.HeaderValue{
					Key:      hdr.Key(),
					RawValue: []byte(hdr.Value()),
				},
			})
		}
	}

	// Decide whether the upstream filter should replace the request body at
	// all. If the translator emitted no body, no backend HTTPBodyMutation is
	// configured, and we're not forcing body replay (retry or
	// streaming-without-usage), then issuing CONTINUE_AND_REPLACE with the
	// captured original body would clobber any body mutation applied by an
	// earlier ext_proc filter in the chain.
	mutatorHasMutations := u.bodyMutator != nil && u.bodyMutator.HasMutations()
	wantBodyReplace := bodyMutation != nil || forceBodyMutation || mutatorHasMutations

	if wantBodyReplace {
		// Apply body mutations from the route and also restore original body on retry.
		bodyMutation = applyBodyMutation(u.bodyMutator, bodyMutation, u.parent.originalRequestBodyRaw, u.logger)
	}

	// Ensure bodyMutation is not nil for subsequent processing
	if bodyMutation == nil {
		bodyMutation = &extprocv3.BodyMutation{}
	}

	for _, h := range headerMutation.SetHeaders {
		u.requestHeaders[h.Header.Key] = string(h.Header.RawValue)
	}

	if u.bedrockOpenAI && wantBodyReplace {
		if body := normalizeBedrockThinking(bodyMutation.GetBody(), u.requestHeaders[":path"]); body != nil {
			bodyMutation.Mutation = &extprocv3.BodyMutation_Body{Body: body}
		}
	}

	// x-ai-eg-upstream-host is an internal, controller-derived value consumed by backend auth handlers
	// (e.g. the AWS handler, via the upstream-host metadata attribute). Strip any copy — including one a
	// downstream client spoofed — so it never egresses to the upstream provider.
	headerMutation.RemoveHeaders = append(headerMutation.RemoveHeaders, internalapi.UpstreamHostHeader)

	var authHeaders []internalapi.Header
	if h := u.handler; h != nil {
		var hdrs []internalapi.Header
		hdrs, err = h.Do(ctx, u.requestHeaders, bodyMutation.GetBody())
		if err != nil {
			if errors.Is(err, backendauth.ErrCredentialMissing) {
				return u.respondLocally(ctx, 401, "Unauthorized", "missing upstream credential"), nil
			}
			return nil, fmt.Errorf("failed to do auth request: %w", err)
		}
		authHeaders = hdrs
		for _, h := range hdrs {
			headerMutation.SetHeaders = append(headerMutation.SetHeaders, &corev3.HeaderValueOption{
				AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
				Header:       &corev3.HeaderValue{Key: h.Key(), RawValue: []byte(h.Value())},
			})
		}
	}

	costMetadata := u.startCostEstimate()

	// Client headers listed by the translator are dropped, including copies the header mutator restores
	// on a retry. Only a value the gateway sets on purpose (backend auth, or the route's own set list)
	// is kept.
	if remover, ok := u.translator.(translator.RequestHeadersRemover); ok {
		for _, name := range remover.RemovedRequestHeaders() {
			if authSetsHeader(authHeaders, name) || u.headerMutator.SetsHeader(name) {
				continue
			}
			headerMutation.SetHeaders = withoutSetHeader(headerMutation.SetHeaders, name)
			headerMutation.RemoveHeaders = append(headerMutation.RemoveHeaders, name)
		}
	}

	if !wantBodyReplace {
		// No body change -> no content-length restamp; emit CONTINUE so Envoy
		// keeps whatever body the previous filter in the chain produced.
		return &extprocv3.ProcessingResponse{
			Response: &extprocv3.ProcessingResponse_RequestHeaders{
				RequestHeaders: &extprocv3.HeadersResponse{
					Response: &extprocv3.CommonResponse{
						HeaderMutation: headerMutation,
						Status:         extprocv3.CommonResponse_CONTINUE,
					},
				},
			},
			// Cost keys are user-chosen, so they go first and cannot shadow the gateway's own keys.
			DynamicMetadata: mergeDynamicMetadata(
				mergeDynamicMetadata(costMetadata, buildBackendDynamicMetadata(u.backendName, u.requestHeaders[internalapi.ModelNameHeaderKeyDefault])),
				buildRequestHeaderDynamicMetadata(u.requestHeaders),
			),
		}, nil
	}

	dm := mergeDynamicMetadata(costMetadata, buildBackendDynamicMetadata(u.backendName, u.requestHeaders[internalapi.ModelNameHeaderKeyDefault]))
	dm = mergeDynamicMetadata(dm, buildRequestHeaderDynamicMetadata(u.requestHeaders))
	if bm := bodyMutation.GetBody(); bm != nil {
		dm = mergeDynamicMetadata(dm, buildContentLengthDynamicMetadataOnRequest(len(bm)))
	}
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestHeaders{
			RequestHeaders: &extprocv3.HeadersResponse{
				Response: &extprocv3.CommonResponse{
					HeaderMutation: headerMutation, BodyMutation: bodyMutation,
					Status: extprocv3.CommonResponse_CONTINUE_AND_REPLACE,
				},
			},
		},
		DynamicMetadata: dm,
	}, nil
}

// ProcessRequestBody implements [Processor.ProcessRequestBody].
func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) ProcessRequestBody(context.Context, *extprocv3.HttpBody) (res *extprocv3.ProcessingResponse, err error) {
	panic("BUG: ProcessRequestBody should not be called in the upstream filter")
}

// ProcessResponseHeaders implements [Processor.ProcessResponseHeaders].
func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) ProcessResponseHeaders(ctx context.Context, headers *corev3.HeaderMap) (res *extprocv3.ProcessingResponse, err error) {
	// See the same check in ProcessResponseBody: the headers of a local reply are ours as well,
	// so they are passed through untouched.
	if u.parent.localReplyEmitted {
		return &extprocv3.ProcessingResponse{
			Response: &extprocv3.ProcessingResponse_ResponseHeaders{
				ResponseHeaders: &extprocv3.HeadersResponse{},
			},
		}, nil
	}

	defer func() {
		if err != nil {
			u.metrics.RecordRequestCompletion(ctx, false, u.requestHeaders)
		}
	}()

	u.responseHeaders = headersToMap(headers)
	if enc := u.responseHeaders["content-encoding"]; enc != "" {
		u.responseEncoding = enc
	}
	// Reset streaming decompression state for new response (important for retries).
	u.compressedBuf = nil
	u.decompressedOffset = 0
	u.responseStreamTerminated = false
	newHeaders, err := u.translator.ResponseHeaders(u.responseHeaders)
	if err != nil {
		return nil, fmt.Errorf("failed to transform response headers: %w", err)
	}
	code, _ := strconv.Atoi(u.responseHeaders[":status"])
	var dm *structpb.Struct
	if u.estimate != nil && !isGoodStatusCode(code) {
		dm = u.dropCostEstimate()
	}
	// A header-only error never reaches ProcessResponseBody, so it is translated here.
	if !isGoodStatusCode(code) && u.responseHeaders["content-length"] == "0" {
		if errHeaders, errBody, errErr := u.translator.ResponseError(u.responseHeaders, bytes.NewReader(nil)); errErr == nil && len(errBody) > 0 {
			headerMutation, bodyMutation := mutationsFromTranslationResult(errHeaders, errBody)
			headerMutation = removeContentEncodingIfNeeded(headerMutation, bodyMutation, u.responseHeaders["content-encoding"] != "")
			if u.parent.span != nil {
				u.parent.span.EndSpanOnError(code, errBody)
			}
			u.metrics.RecordRequestCompletion(ctx, false, u.requestHeaders)
			return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseHeaders{
				ResponseHeaders: &extprocv3.HeadersResponse{
					Response: &extprocv3.CommonResponse{HeaderMutation: headerMutation, BodyMutation: bodyMutation, Status: extprocv3.CommonResponse_CONTINUE_AND_REPLACE},
				},
			}, DynamicMetadata: dm}, nil
		}
	}
	var mode *extprocv3http.ProcessingMode
	if u.parent.stream && u.responseHeaders[":status"] == "200" {
		// We only stream the response if the status code is 200 and the response is a stream.
		mode = &extprocv3http.ProcessingMode{ResponseBodyMode: extprocv3http.ProcessingMode_STREAMED}
	}
	headerMutation, _ := mutationsFromTranslationResult(newHeaders, nil)
	// When switching to streamed mode, remove content-length so Envoy does
	// not truncate the response to the first body chunk. The upstream may
	// include content-length (e.g. computed by a prior hop's HTTP/2 codec
	// when transfer-encoding: chunked was copied by an EPP ext_proc), which
	// is invalid for a streaming SSE response.
	if mode != nil {
		headerMutation.RemoveHeaders = append(headerMutation.RemoveHeaders, "content-length")
	}
	return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseHeaders{
		ResponseHeaders: &extprocv3.HeadersResponse{
			Response: &extprocv3.CommonResponse{HeaderMutation: headerMutation},
		},
	}, ModeOverride: mode, DynamicMetadata: dm}, nil
}

// ProcessResponseBody implements [Processor.ProcessResponseBody].
func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) ProcessResponseBody(ctx context.Context, body *extprocv3.HttpBody) (res *extprocv3.ProcessingResponse, err error) {
	// A local reply the gateway produced itself is not an upstream response: translating it would
	// rewrite the body we just wrote, and completion was already recorded when it was produced.
	// This returns before the deferred recording below is registered.
	if u.parent.localReplyEmitted {
		return &extprocv3.ProcessingResponse{
			Response: &extprocv3.ProcessingResponse_ResponseBody{
				ResponseBody: &extprocv3.BodyResponse{},
			},
		}, nil
	}
	if u.responseStreamTerminated {
		// The terminal error event has already been sent downstream. Replace any
		// later provider chunks with an empty body so they cannot appear after it.
		_, bodyMutation := mutationsFromTranslationResult(nil, []byte{})
		return &extprocv3.ProcessingResponse{
			Response: &extprocv3.ProcessingResponse_ResponseBody{
				ResponseBody: &extprocv3.BodyResponse{
					Response: &extprocv3.CommonResponse{BodyMutation: bodyMutation},
				},
			},
		}, nil
	}

	recordRequestCompletionErr := false
	defer func() {
		if err != nil || recordRequestCompletionErr {
			u.metrics.RecordRequestCompletion(ctx, false, u.requestHeaders)
			return
		}
		if body.EndOfStream {
			u.metrics.RecordRequestCompletion(ctx, true, u.requestHeaders)
		}
	}()

	// Decompress the body if needed.
	// For streaming responses with content-encoding, use stateful decompression
	// that accumulates compressed bytes across chunks.
	var decodingResult contentDecodingResult
	if u.parent.stream && u.responseEncoding != "" {
		decodingResult, err = u.decodeStreamingContent(body.Body, body.EndOfStream)
	} else {
		decodingResult, err = decodeContentIfNeeded(body.Body, u.responseEncoding)
	}
	if err != nil {
		return nil, err
	}

	// Assume all responses have a valid status code header.
	if code, _ := strconv.Atoi(u.responseHeaders[":status"]); !isGoodStatusCode(code) {
		var newHeaders []internalapi.Header
		var newBody []byte
		newHeaders, newBody, err = u.translator.ResponseError(u.responseHeaders, decodingResult.reader)
		if err != nil {
			return nil, fmt.Errorf("failed to transform response error: %w", err)
		}
		headerMutation, bodyMutation := mutationsFromTranslationResult(newHeaders, newBody)
		// Remove content-encoding header if original body encoded but was mutated in the processor.
		headerMutation = removeContentEncodingIfNeeded(headerMutation, bodyMutation, decodingResult.isEncoded)
		if u.parent.span != nil {
			b := bodyMutation.GetBody()
			if b == nil {
				b = body.Body
			}
			u.parent.span.EndSpanOnError(code, b)
		}
		// Mark so the deferred handler records failure.
		recordRequestCompletionErr = true
		return &extprocv3.ProcessingResponse{
			Response: &extprocv3.ProcessingResponse_ResponseBody{
				ResponseBody: &extprocv3.BodyResponse{
					Response: &extprocv3.CommonResponse{
						HeaderMutation: headerMutation,
						BodyMutation:   bodyMutation,
					},
				},
			},
		}, nil
	}

	newHeaders, newBody, tokenUsage, responseModel, err := u.translator.ResponseBody(u.responseHeaders, decodingResult.reader, body.EndOfStream, u.parent.span)
	if err != nil {
		var streamErr *translator.StreamOverloadedError
		var responseErr *translator.StreamResponseError
		if u.parent.stream && (errors.As(err, &streamErr) || errors.As(err, &responseErr)) && len(newBody) > 0 {
			if u.logger != nil {
				u.logger.Warn("upstream returned an error in the response stream")
			}
			u.responseStreamTerminated = true
			recordRequestCompletionErr = true
			headerMutation, bodyMutation := mutationsFromTranslationResult(newHeaders, newBody)
			headerMutation = removeContentEncodingIfNeeded(headerMutation, bodyMutation, decodingResult.isEncoded)
			if u.parent.span != nil {
				code, _ := strconv.Atoi(u.responseHeaders[":status"])
				u.parent.span.EndSpanOnError(code, newBody)
			}
			// The batch carrying the error may also carry the first output, so observe it first.
			// No later callback runs, so this batch publishes the final charge.
			var dm *structpb.Struct
			u.costs.Override(tokenUsage)
			if u.estimate != nil {
				u.estimate.observe(&u.costs, newBody)
			}
			if u.estimate.unused(&u.costs) {
				dm = u.dropCostEstimate()
			} else if hasRequestCosts(u.parent.config) {
				if dm, err = u.chargedCostMetadata(responseModel, false); err != nil {
					u.logger.Warn("skipping cost metadata", slog.String("error", err.Error()))
				}
			}
			return &extprocv3.ProcessingResponse{
				Response: &extprocv3.ProcessingResponse_ResponseBody{
					ResponseBody: &extprocv3.BodyResponse{
						Response: &extprocv3.CommonResponse{
							HeaderMutation: headerMutation,
							BodyMutation:   bodyMutation,
						},
					},
				},
				DynamicMetadata: dm,
			}, nil
		}
		return nil, fmt.Errorf("failed to transform response: %w", err)
	}
	headerMutation, bodyMutation := mutationsFromTranslationResult(newHeaders, newBody)

	// Remove content-encoding header if original body encoded but was mutated in the processor.
	headerMutation = removeContentEncodingIfNeeded(headerMutation, bodyMutation, decodingResult.isEncoded)

	resp := &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ResponseBody{
			ResponseBody: &extprocv3.BodyResponse{
				Response: &extprocv3.CommonResponse{
					HeaderMutation: headerMutation,
					BodyMutation:   bodyMutation,
				},
			},
		},
	}

	// Translator reports the latest cumulative token usage which we use to override existing costs.
	u.costs.Override(tokenUsage)
	if u.parent.stream && u.estimate != nil {
		if counter, ok := any(u.translator).(translator.StreamedTextCounter); ok {
			u.estimate.observeText(&u.costs, counter.StreamedTextBytes())
		} else {
			streamed := newBody
			if streamed == nil {
				streamed = body.Body
				if u.responseEncoding != "" {
					streamed = decodingResult.decoded
				}
			}
			u.estimate.observe(&u.costs, streamed)
		}
	}

	// Set the response model for metrics
	u.metrics.SetResponseModel(responseModel)

	// Record metrics.
	if u.parent.stream {
		// Token latency is only recorded for streaming responses, otherwise it doesn't make sense since
		// these metrics are defined as a difference between the two output events.
		out, _ := u.costs.OutputTokens()
		u.metrics.RecordTokenLatency(ctx, out, body.EndOfStream, u.requestHeaders)
		// Emit usage once at end-of-stream using final totals.
		if body.EndOfStream {
			u.metrics.RecordTokenUsage(ctx, u.costs, u.requestHeaders)
		}
	} else {
		u.metrics.RecordTokenUsage(ctx, u.costs, u.requestHeaders)
	}

	// Build dynamic metadata as soon as the accumulated usage changes (i.e. the chunk that carries
	// the usage payload), not only at end-of-stream. This ensures the access log still captures usage
	// even if the downstream client disconnects right after the terminal chunk, before EndOfStream
	// is observed by the extproc. The EndOfStream write below remains as the final refresh.
	if !body.EndOfStream && u.costs.Final() && u.estimate.unused(&u.costs) {
		// The stream failed before any output, and the client may leave before EndOfStream.
		resp.DynamicMetadata = u.dropCostEstimate()
	} else if (body.EndOfStream || !tokenUsage.IsZero() || u.estimate.due()) && hasRequestCosts(u.parent.config) {
		if resp.DynamicMetadata, err = u.chargedCostMetadata(responseModel, body.EndOfStream); err != nil {
			return nil, err
		}
	}

	if body.EndOfStream && u.parent.span != nil {
		u.parent.span.EndSpan()
	}
	return resp, nil
}

// decodeStreamingContent handles decompression for streaming responses with content-encoding.
// It accumulates raw compressed bytes across chunks and re-decompresses from the beginning each time,
// returning only the newly decompressed data. This is necessary because gzip streams are stateful
// and a new decompressor cannot be created mid-stream without the full preceding data.
func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) decodeStreamingContent(chunk []byte, endOfStream bool) (contentDecodingResult, error) {
	u.compressedBuf = append(u.compressedBuf, chunk...)
	decodingResult, err := decodeContentIfNeeded(u.compressedBuf, u.responseEncoding)
	if err != nil {
		return contentDecodingResult{}, err
	}
	allDecompressed, readErr := io.ReadAll(decodingResult.reader)
	if readErr != nil {
		if endOfStream || !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return contentDecodingResult{}, fmt.Errorf("failed to decompress streaming content: %w", readErr)
		}
		// For non-final chunks, ErrUnexpectedEOF is expected: the gzip stream is incomplete
		// (footer not yet received), but all data up to this point is valid.
	}
	newData := allDecompressed[u.decompressedOffset:]
	u.decompressedOffset = len(allDecompressed)
	return contentDecodingResult{reader: bytes.NewReader(newData), isEncoded: true, decoded: newData}, nil
}

func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) chargedCostMetadata(responseModel string, endOfStream bool) (*structpb.Struct, error) {
	usage, estimated := u.costs, false
	if !endOfStream && u.estimate != nil {
		usage, estimated = u.estimate.charge(u.costs)
	}
	metadata, err := u.costMetadata(&usage, responseModel)
	switch {
	case err != nil && !estimated:
		return nil, fmt.Errorf("failed to build dynamic metadata: %w", err)
	case err != nil:
		u.logger.Warn("skipping estimated cost metadata", slog.String("error", err.Error()))
		return nil, nil
	}
	if u.parent.stream {
		u.mergeWithTokenLatencyMetadata(metadata)
	}
	return metadata, nil
}

func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) costMetadata(usage *metrics.TokenUsage, responseModel string) (*structpb.Struct, error) {
	identity := resolveAIServiceBackendName(u.aiServiceBackendName, u.backendName)
	return buildDynamicMetadataWithBackendIdentity(u.parent.config.GlobalRequestCosts, u.parent.config.RequestCosts, usage, u.requestHeaders, u.backendName, identity, u.routeName, responseModel)
}

func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) startCostEstimate() *structpb.Struct {
	// Multipart bodies carry binary uploads, which a bytes-per-token estimate does not fit.
	if !hasRequestCosts(u.parent.config) || isMultipart(u.parent.requestHeaders["content-type"]) {
		return nil
	}
	u.estimate = newCostEstimate(u.parent.originalRequestBodyRaw, u.parent.originalRequestBody)
	usage, _ := u.estimate.charge(u.costs)
	metadata, err := u.costMetadata(&usage, "")
	if err != nil {
		u.logger.Warn("skipping estimated cost metadata", slog.String("error", err.Error()))
		// Envoy still holds the previous attempt's charge and backend identity, so replace both.
		metadata, _ = u.costMetadata(nil, "")
	}
	return metadata
}

func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) dropCostEstimate() *structpb.Struct {
	u.estimate = nil
	// A nil usage is never evaluated, so the reset cannot fail.
	metadata, _ := u.costMetadata(nil, "")
	return metadata
}

func hasRequestCosts(config *filterapi.RuntimeConfig) bool {
	return config != nil && (len(config.RequestCosts) > 0 || len(config.GlobalRequestCosts) > 0)
}

func isMultipart(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(contentType), "multipart/form-data")
}

const (
	estimatedBytesPerToken = 4
	costEstimateStep       = 64
	// costEstimateSampleInterval: later chunks are scanned this often, the rest scale by the scanned text share.
	costEstimateSampleInterval = 16
	// minInlineBinary: a shorter base64-looking string may be an identifier or a long word.
	minInlineBinary = 1024
)

func estimatedTokens(bytes int) uint32 {
	return uint32((bytes + estimatedBytesPerToken - 1) / estimatedBytesPerToken) // #nosec G115
}

// newCostEstimate leaves output to the upstream count when the stream echoes the prompt as generated text.
func newCostEstimate(body []byte, req any) *costEstimate {
	c, ok := req.(*openai.CompletionRequest)
	return &costEstimate{inputTokens: estimatedTokens(len(body) - inlineBinaryBytes(body)), outputReported: ok && c.Echo}
}

// inlineBinaryBytes returns the size of the base64 strings in a JSON body. Providers do not bill
// images, audio and documents by their encoded size, so those bytes say nothing about tokens.
func inlineBinaryBytes(body []byte) (n int) {
	for len(body) >= minInlineBinary {
		q := bytes.IndexByte(body, '"')
		if q < 0 {
			return n
		}
		value, rest, ok := cutJSONString(body[q+1:])
		if !ok {
			return n
		}
		if len(value) >= minInlineBinary && isBase64(value) {
			n += len(value)
		}
		body = rest
	}
	return n
}

// isBase64 accepts a raw or data URL payload in either alphabet, with line breaks and JSON escapes.
func isBase64(value []byte) bool {
	if bytes.HasPrefix(value, []byte("data:")) {
		value = value[bytes.IndexByte(value, ',')+1:]
	}
	for i, c := range value {
		if !isBase64Char(rune(c)) && (c != '\\' || !isBase64Escape(value[i+1:])) {
			return false
		}
	}
	return true
}

func isBase64Char(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '+' || c == '/' || c == '-' || c == '_' || c == '='
}

// isBase64Escape takes what follows the backslash of a JSON escape.
func isBase64Escape(escape []byte) bool {
	switch {
	case len(escape) == 0:
		return false
	case escape[0] == '/', escape[0] == 'n', escape[0] == 'r':
		return true
	case escape[0] != 'u' || len(escape) < 5:
		return false
	}
	c, err := strconv.ParseUint(string(escape[1:5]), 16, 16)
	return err == nil && (isBase64Char(rune(c)) || c == '\n' || c == '\r')
}

type costEstimate struct {
	inputTokens                              uint32
	chunks                                   uint32
	streamedBytes, sampledBytes, sampledText uint32
	writtenOutput, reportedOutput            uint32
	// outputReported: upstream reported output after text was estimated, or the streamed text is not all output.
	outputReported bool
	// midLine, skipping and skipLine track SSE framing across chunks.
	midLine, skipping, skipLine bool
	pending, scratch            []byte
}

// maxPendingLine bounds the carried partial line; a longer one is scanned as if it started fresh.
const maxPendingLine = 64 << 10

func (e *costEstimate) outputTokens() uint32 {
	if e.sampledBytes == 0 {
		return 0
	}
	return estimatedTokens(int(uint64(e.sampledText) * uint64(e.streamedBytes) / uint64(e.sampledBytes))) // #nosec G115
}

// unused reports that the upstream neither reported input nor streamed any text, so nothing is owed.
func (e *costEstimate) unused(reported *metrics.TokenUsage) bool {
	if e == nil {
		return false
	}
	_, ok := reported.InputTokens()
	return !ok && e.outputTokens() == 0
}

// settle takes the upstream's output count over the estimate once it covers the streamed text.
func (e *costEstimate) settle(reported *metrics.TokenUsage) (changed bool) {
	if e.outputReported {
		return false
	}
	output, ok := reported.OutputTokens()
	changed = output != e.reportedOutput
	e.reportedOutput = output
	// A final count includes whatever text came with it. A failure can be final without a count.
	e.outputReported = (reported.Final() && ok) || (changed && e.outputTokens() > 0)
	return changed
}

// observeText takes the size of all text streamed so far from a translator that decodes the stream.
func (e *costEstimate) observeText(reported *metrics.TokenUsage, textBytes int) {
	if e.settle(reported); !e.outputReported {
		n := uint32(textBytes) // #nosec G115
		e.streamedBytes, e.sampledBytes, e.sampledText = n, n, n
	}
}

func (e *costEstimate) observe(reported *metrics.TokenUsage, streamed []byte) {
	changed := e.settle(reported)
	if e.outputReported || len(streamed) == 0 {
		return
	}
	e.chunks++
	kept := e.dropUncounted(streamed)
	defer e.carryLine(kept)
	if len(kept) == 0 {
		return
	}
	warmup := e.sampledText == 0
	if warmup || e.chunks%costEstimateSampleInterval == 0 {
		lines := kept
		if len(e.pending) > 0 {
			e.scratch = append(append(e.scratch[:0], e.pending...), kept...)
			lines = e.scratch
		}
		lines = lines[:bytes.LastIndexByte(lines, '\n')+1]
		text, textEnd := scanStreamedText(lines)
		// A scanned chunk without text is known to add nothing, so it must not dilute the text share.
		if warmup && text == 0 {
			return
		}
		e.sampledBytes += uint32(len(lines)) // #nosec G115
		e.sampledText += uint32(text)        // #nosec G115
		// Usage that follows the text is the final count; usage ahead of it (Anthropic message_start) is a floor.
		if changed && text > 0 && bytes.LastIndex(lines, []byte(`"usage`)) > textEnd {
			e.outputReported = true
		}
	}
	e.streamedBytes += uint32(len(kept)) // #nosec G115
}

func (e *costEstimate) carryLine(kept []byte) {
	if i := bytes.LastIndexByte(kept, '\n'); i >= 0 {
		e.pending = append(e.pending[:0], kept[i+1:]...)
	} else {
		e.pending = append(e.pending, kept...)
	}
	if len(e.pending) > maxPendingLine {
		e.pending = e.pending[:0]
	}
}

var (
	opaqueMarkers    = [][]byte{[]byte(`"signature_delta"`), []byte(`"redacted_thinking"`)}
	uncountedMarkers = append([][]byte{[]byte(".done"), []byte("response.completed"), []byte("response.incomplete"), []byte("response.failed")}, opaqueMarkers...)
)

func containsAny(b []byte, markers [][]byte) bool {
	return slices.ContainsFunc(markers, func(m []byte) bool { return bytes.Contains(b, m) })
}

func isSnapshotEvent(name []byte) bool {
	switch string(name) {
	case "response.completed", "response.incomplete", "response.failed":
		return true
	}
	return bytes.HasSuffix(name, []byte(".done"))
}

// isOpaqueLine checks only the head of a data line, where the Anthropic block type sits.
func isOpaqueLine(line []byte) bool {
	return containsAny(line[:min(len(line), 256)], opaqueMarkers)
}

// dropUncounted drops Responses snapshot events and opaque Anthropic blobs, which would double count or skew the estimate.
func (e *costEstimate) dropUncounted(streamed []byte) []byte {
	if !e.skipping && !e.skipLine && !containsAny(streamed, uncountedMarkers) {
		e.midLine = streamed[len(streamed)-1] != '\n'
		return streamed
	}
	kept := streamed[:0:0]
	for b := streamed; len(b) > 0; {
		seg := b
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			seg = b[:i+1]
		}
		b = b[len(seg):]
		if !e.midLine {
			line := bytes.TrimRight(seg, "\r\n")
			switch {
			case len(line) == 0:
				e.skipLine, e.skipping = e.skipping, false
			case bytes.HasPrefix(line, []byte("event:")):
				e.skipping = isSnapshotEvent(bytes.TrimSpace(line[len("event:"):]))
				e.skipLine = e.skipping
			default:
				e.skipLine = e.skipping || isOpaqueLine(line)
			}
		}
		if !e.skipLine {
			kept = append(kept, seg...)
		}
		e.midLine = seg[len(seg)-1] != '\n'
	}
	return kept
}

func (e *costEstimate) due() bool {
	return e != nil && !e.outputReported && e.outputTokens() >= e.writtenOutput+costEstimateStep
}

// charge prefers reported counts, but an output count reported before text (Anthropic message_start) is a floor.
func (e *costEstimate) charge(reported metrics.TokenUsage) (metrics.TokenUsage, bool) {
	usage, estimated := reported, false
	input, ok := reported.InputTokens()
	if !ok {
		input = e.inputTokens
		usage.SetInputTokens(input)
		estimated = true
	}
	output, _ := reported.OutputTokens()
	e.writtenOutput = e.outputTokens()
	if !e.outputReported && e.writtenOutput > output {
		output = e.writtenOutput
		usage.SetOutputTokens(output)
		estimated = true
	}
	if estimated {
		usage.SetTotalTokens(input + output)
	}
	return usage, estimated
}

func streamedTextBytes(b []byte) int {
	n, _ := scanStreamedText(b)
	return n
}

func scanStreamedText(b []byte) (n, end int) {
	full := len(b)
	for {
		q := bytes.IndexByte(b, '"')
		if q < 0 {
			return n, end
		}
		key, rest, ok := cutJSONString(b[q+1:])
		if !ok {
			return n, end
		}
		rest = trimJSONSpace(rest)
		if len(rest) == 0 || rest[0] != ':' {
			b = rest
			continue
		}
		rest = trimJSONSpace(rest[1:])
		if len(rest) == 0 || rest[0] != '"' {
			b = rest
			continue
		}
		value, rest, ok := cutJSONString(rest[1:])
		if isGeneratedTextKey(key) {
			n += len(value)
			end = full - len(rest)
		}
		if !ok {
			return n, end
		}
		b = rest
	}
}

func cutJSONString(s []byte) (value, rest []byte, ok bool) {
	for i := 0; ; {
		j := bytes.IndexByte(s[i:], '"')
		if j < 0 {
			return s, nil, false
		}
		j += i
		k := j
		for k > 0 && s[k-1] == '\\' {
			k--
		}
		if (j-k)%2 == 0 {
			return s[:j], s[j+1:], true
		}
		i = j + 1
	}
}

func trimJSONSpace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n') {
		b = b[1:]
	}
	return b
}

func isGeneratedTextKey(key []byte) bool {
	switch string(key) {
	case "content", "text", "delta", "arguments", "partial_json", "thinking", "reasoning_content", "reasoning", "refusal":
		return true
	}
	return false
}

// SetBackend implements [Processor.SetBackend].
func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) SetBackend(ctx context.Context, backend *filterapi.RuntimeBackend, routeName string, routeProcessor Processor) (err error) {
	defer func() {
		if err != nil {
			u.metrics.RecordRequestCompletion(ctx, false, u.requestHeaders)
		}
	}()
	rp, ok := routeProcessor.(*routerProcessor[ReqT, RespT, RespChunkT, EndpointSpecT])
	if !ok {
		panic(fmt.Sprintf("BUG: expected routeProcessor to be of type *routerProcessor[%T], got %T", rp, routeProcessor))
	}
	rp.upstreamFilterCount++
	u.metrics.SetBackend(backend.Backend)
	// Some semantic conventions record the provider, which is only known now
	// that routing has resolved a backend.
	if bs, ok := rp.span.(tracingapi.BackendSpan); ok {
		bs.RecordBackend(tracingapi.Backend{
			Schema: string(backend.Backend.Schema.Name),
			Name:   backend.Backend.Name,
		})
	}
	u.modelNameOverride = backend.Backend.ModelNameOverride
	u.backendName = backend.Backend.Name
	u.aiServiceBackendName = resolveAIServiceBackendName(
		backend.Backend.AIServiceBackendName, u.backendName,
	)
	u.bedrockOpenAI = isBedrockOpenAIBackend(backend.Backend.Schema.Name, u.requestHeaders[internalapi.UpstreamHostHeader])
	u.routeName = routeName
	u.handler = backend.Handler
	u.headerMutator = headermutator.NewHeaderMutator(backend.Backend.HeaderMutation, rp.requestHeaders)
	u.bodyMutator = bodymutator.NewBodyMutator(backend.Backend.BodyMutation, rp.originalRequestBodyRaw)
	// Header-derived labels/CEL must be able to see the overridden request model.
	if u.modelNameOverride != "" {
		u.requestHeaders[internalapi.ModelNameHeaderKeyDefault] = u.modelNameOverride
	}
	u.parent = rp // Set parent before GetTranslator so it can access rp.eh

	u.translator, err = u.parent.eh.GetTranslator(backend.Backend.Schema, u.modelNameOverride)
	if err != nil {
		if userFacingErr := internalapi.GetUserFacingError(err); userFacingErr != nil {
			// The endpoint is not supported for this backend's API schema. That is a mismatch between the
			// request and the configuration, not an internal failure, so it is answered with a 4xx in
			// ProcessRequestHeaders instead of failing the stream, which Envoy would turn into a 500.
			u.logger.Info("backend does not support the requested endpoint",
				slog.String("backend", backend.Backend.Name), slog.String("error", err.Error()))
			u.unsupportedBackendErr = userFacingErr
			return nil
		}
		return fmt.Errorf("failed to create translator for backend %s: %w", backend.Backend.Name, err)
	}
	if setter, ok := u.translator.(translator.ContentTypeSetter); ok {
		setter.SetContentType(rp.requestHeaders["content-type"])
	}
	rp.upstreamFilter = u // Only assign after translator is confirmed valid

	if headerSetter, ok := u.translator.(translator.RequestHeadersSetter); ok {
		headerSetter.SetRequestHeaders(u.requestHeaders)
	}

	if filters := backend.Backend.HeaderValueFilters; len(filters) > 0 {
		if filterSetter, ok := u.translator.(translator.HeaderValueFilterSetter); ok {
			for _, f := range filters {
				filterSetter.SetHeaderValueFilter(f.Name, f.Mode, f.Values)
			}
		}
	}

	switch redactor := u.translator.(type) {
	case translator.ResponseRedactor:
		redactor.SetRedactionConfig(u.parent.debugLogEnabled, u.parent.enableRedaction, u.logger)
	case translator.AnthropicResponseRedactor:
		redactor.SetRedactionConfig(u.parent.debugLogEnabled, u.parent.enableRedaction, u.logger)
	default:
		if u.parent.debugLogEnabled && u.parent.enableRedaction {
			u.logger.Debug("translator does not support redaction", slog.String("backend", backend.Backend.Name))
		}
	}

	return
}

func (u *upstreamProcessor[ReqT, RespT, RespChunkT, EndpointSpecT]) mergeWithTokenLatencyMetadata(metadata *structpb.Struct) {
	timeToFirstTokenMs := u.metrics.GetTimeToFirstTokenMs()
	interTokenLatencyMs := u.metrics.GetInterTokenLatencyMs()
	innerVal := metadata.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
	if innerVal == nil {
		innerVal = &structpb.Struct{Fields: map[string]*structpb.Value{}}
		metadata.Fields[internalapi.AIGatewayFilterMetadataNamespace] = structpb.NewStructValue(innerVal)
	}
	innerVal.Fields["token_latency_ttft"] = &structpb.Value{Kind: &structpb.Value_NumberValue{NumberValue: timeToFirstTokenMs}}
	innerVal.Fields["token_latency_itl"] = &structpb.Value{Kind: &structpb.Value_NumberValue{NumberValue: interTokenLatencyMs}}
}

// buildContentLengthDynamicMetadataOnRequest builds dynamic metadata for the request with content length.
//
// This is necessary to ensure that the content length can be set after the extproc filter has processed the request,
// which will happen in the header mutation filter.
//
// This is needed since the content length header is unconditionally cleared by Envoy as we use REPLACE_AND_CONTINUE
// processing mode in the request headers phase at upstream filter. This is sort of a workaround, and it is necessary
// for now.
//
// The value must be a string, not a number. Envoy renders non-string metadata through its JSON number
// serializer (std::to_chars on libc++ builds), which picks the shortest notation: 100000 becomes "1e+05",
// 200000 "2e+05", 1000000 "1e+06". That is not a valid content-length, so upstreams reset or stall the
// request whenever the rewritten body length is such a round number. String values are copied verbatim.
func buildContentLengthDynamicMetadataOnRequest(contentLength int) *structpb.Struct {
	metadata := &structpb.Struct{
		Fields: map[string]*structpb.Value{
			internalapi.AIGatewayFilterMetadataNamespace: {
				Kind: &structpb.Value_StructValue{
					StructValue: &structpb.Struct{
						Fields: map[string]*structpb.Value{
							"content_length": structpb.NewStringValue(strconv.Itoa(contentLength)),
						},
					},
				},
			},
		},
	}
	return metadata
}

// buildBackendDynamicMetadata emits the backend resolved for this request by
// [upstreamProcessor.SetBackend] and the model sent to it (x-ai-eg-model after any override).
// Emitting them during decode is what makes them readable on the response path: Envoy applies
// route-level response header mutations in the router filter, which runs before this filter
// when encoding.
func buildBackendDynamicMetadata(backendName, modelNameOverride string) *structpb.Struct {
	if backendName == "" {
		return nil
	}
	return &structpb.Struct{
		Fields: map[string]*structpb.Value{
			internalapi.AIGatewayFilterMetadataNamespace: {
				Kind: &structpb.Value_StructValue{
					StructValue: &structpb.Struct{
						Fields: map[string]*structpb.Value{
							"backend_name":        structpb.NewStringValue(backendName),
							"model_name_override": structpb.NewStringValue(modelNameOverride),
						},
					},
				},
			},
		},
	}
}

func buildRequestHeaderDynamicMetadata(requestHeaders map[string]string) *structpb.Struct {
	if len(LogRequestHeaderAttributes) == 0 {
		return nil
	}
	fields := make(map[string]*structpb.Value, len(LogRequestHeaderAttributes))
	for header, attr := range LogRequestHeaderAttributes {
		value, ok := requestHeaders[header]
		if !ok || value == "" {
			continue
		}
		fields[attr] = &structpb.Value{Kind: &structpb.Value_StringValue{StringValue: value}}
	}
	if len(fields) == 0 {
		return nil
	}
	return &structpb.Struct{
		Fields: map[string]*structpb.Value{
			internalapi.AIGatewayFilterMetadataNamespace: {
				Kind: &structpb.Value_StructValue{
					StructValue: &structpb.Struct{Fields: fields},
				},
			},
		},
	}
}

func mergeDynamicMetadata(base, extra *structpb.Struct) *structpb.Struct {
	if base == nil {
		return extra
	}
	if extra == nil {
		return base
	}
	baseFields := base.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
	if baseFields == nil {
		baseFields = &structpb.Struct{Fields: map[string]*structpb.Value{}}
		base.Fields[internalapi.AIGatewayFilterMetadataNamespace] = structpb.NewStructValue(baseFields)
	}
	extraFields := extra.Fields[internalapi.AIGatewayFilterMetadataNamespace].GetStructValue()
	if extraFields == nil {
		return base
	}
	for k, v := range extraFields.Fields {
		baseFields.Fields[k] = v
	}
	return base
}

// evalCost is a helper function that computes the cost value based on the cost type and CEL program.
func evalCost(costType filterapi.LLMRequestCostType, celProg cel.Program, costs *metrics.TokenUsage, requestHeaders map[string]string, backendName, routeName string) (uint64, error) {
	// A nil usage is an uncharged response; a CEL rule need not be defined at zero usage.
	if costs == nil {
		return 0, nil
	}
	var cost uint64
	switch costType {
	case filterapi.LLMRequestCostTypeInputToken:
		v, _ := costs.InputTokens()
		cost = uint64(v)
	case filterapi.LLMRequestCostTypeCachedInputToken:
		v, _ := costs.CachedInputTokens()
		cost = uint64(v)
	case filterapi.LLMRequestCostTypeCacheCreationInputToken:
		v, _ := costs.CacheCreationInputTokens()
		cost = uint64(v)
	case filterapi.LLMRequestCostTypeOutputToken:
		v, _ := costs.OutputTokens()
		cost = uint64(v)
	case filterapi.LLMRequestCostTypeTotalToken:
		v, _ := costs.TotalTokens()
		cost = uint64(v)
	case filterapi.LLMRequestCostTypeReasoningToken:
		v, _ := costs.ReasoningTokens()
		cost = uint64(v)
	case filterapi.LLMRequestCostTypeCEL:
		var err error

		in, _ := costs.InputTokens()
		cachedIn, _ := costs.CachedInputTokens()
		cacheCreation, _ := costs.CacheCreationInputTokens()
		out, _ := costs.OutputTokens()
		total, _ := costs.TotalTokens()
		reasoning, _ := costs.ReasoningTokens()
		cost, err = llmcostcel.EvaluateProgram(
			celProg,
			requestHeaders[internalapi.ModelNameHeaderKeyDefault],
			backendName,
			routeName,
			in,
			cachedIn,
			cacheCreation,
			out,
			total,
			reasoning,
		)
		if err != nil {
			return 0, fmt.Errorf("failed to evaluate CEL expression: %w", err)
		}
	default:
		return 0, fmt.Errorf("unknown cost type: %s", costType)
	}
	return cost, nil
}

// evalRuntimeGlobalRequestCost computes the cost value for a single global runtime cost rule.
func evalRuntimeGlobalRequestCost(rc *filterapi.RuntimeGlobalRequestCost, costs *metrics.TokenUsage, requestHeaders map[string]string, backendName, routeName string) (uint64, error) {
	return evalCost(rc.Type, rc.CELProg, costs, requestHeaders, backendName, routeName)
}

// evalRuntimeRequestCost computes the cost value for a single route-scoped runtime cost rule.
func evalRuntimeRequestCost(rc *filterapi.RuntimeRequestCost, costs *metrics.TokenUsage, requestHeaders map[string]string, backendName, routeName string) (uint64, error) {
	return evalCost(rc.Type, rc.CELProg, costs, requestHeaders, backendName, routeName)
}

// buildDynamicMetadata creates metadata for rate limiting and cost tracking.
// This function is called by the upstream filter at the end of the stream (body.EndOfStream=true), and,
// for streaming responses, also as soon as a chunk carries new usage so the access log still captures it
// if the downstream client disconnects before EndOfStream is observed. It is not called for failed requests.
// The metadata includes token usage costs and model information for downstream processing.
// Two-tier precedence: for each metadataKey, check route-scoped requestCosts first (matching RouteName == routeName).
// If found, use it. Otherwise, fall back to globalRequestCosts. If neither exists, the key is not emitted.
func buildDynamicMetadata(globalRequestCosts []filterapi.RuntimeGlobalRequestCost, requestCosts []filterapi.RuntimeRequestCost, costs *metrics.TokenUsage, requestHeaders map[string]string, backendName, routeName, responseModel string) (*structpb.Struct, error) {
	identity := resolveAIServiceBackendName("", backendName)
	return buildDynamicMetadataWithBackendIdentity(globalRequestCosts, requestCosts, costs, requestHeaders, backendName, identity, routeName, responseModel)
}

// resolveAIServiceBackendName returns the explicitly resolved AIServiceBackend
// identity when available, otherwise derives it from the runtime backend name.
// The final fallback preserves the original backend name for non-AI backends.
func resolveAIServiceBackendName(explicitName, backendName string) string {
	if explicitName != "" {
		return explicitName
	}
	if derivedName := internalapi.AIServiceBackendName(backendName); derivedName != "" {
		return derivedName
	}
	return backendName
}

func buildDynamicMetadataWithBackendIdentity(globalRequestCosts []filterapi.RuntimeGlobalRequestCost, requestCosts []filterapi.RuntimeRequestCost, costs *metrics.TokenUsage, requestHeaders map[string]string, backendName, aiServiceBackendName, routeName, responseModel string) (*structpb.Struct, error) {
	metadata := make(map[string]*structpb.Value, len(requestCosts)+len(globalRequestCosts)+3)

	// Track which metadata keys have been populated by route-scoped costs.
	populatedKeys := make(map[string]struct{})

	shortBackend := aiServiceBackendName

	actualModel := requestHeaders[internalapi.ModelNameHeaderKeyDefault]

	// First, process route-scoped costs that match this route.
	// Route-scoped costs must have a RouteName set (validated at runtime config creation).
	for i := range requestCosts {
		rc := &requestCosts[i]
		if rc.Backend != "" && rc.Backend != shortBackend {
			continue
		}
		if rc.RouteName != routeName {
			continue
		}
		if rc.Model != "" && rc.Model != actualModel {
			continue
		}
		cost, err := evalRuntimeRequestCost(rc, costs, requestHeaders, backendName, routeName)
		if err != nil {
			return nil, err
		}
		metadata[rc.MetadataKey] = &structpb.Value{Kind: &structpb.Value_NumberValue{NumberValue: float64(cost)}}
		populatedKeys[rc.MetadataKey] = struct{}{}
	}

	// Then, process global costs for keys not already populated.
	for i := range globalRequestCosts {
		rc := &globalRequestCosts[i]
		if _, exists := populatedKeys[rc.MetadataKey]; exists {
			continue // Route-scoped cost already set this key.
		}
		cost, err := evalRuntimeGlobalRequestCost(rc, costs, requestHeaders, backendName, routeName)
		if err != nil {
			return nil, err
		}
		metadata[rc.MetadataKey] = &structpb.Value{Kind: &structpb.Value_NumberValue{NumberValue: float64(cost)}}
	}

	metadata["model_name_override"] = &structpb.Value{Kind: &structpb.Value_StringValue{StringValue: actualModel}}

	if backendName != "" {
		// backend_name itself is emitted by buildBackendDynamicMetadata in the request
		// headers phase, so it is already on the stream by the time this runs.
		//
		// ai_service_backend_name stores the short "namespace/name" format, which the quota
		// rate limit descriptor actions match against the rate limit service config.
		metadata["ai_service_backend_name"] = &structpb.Value{Kind: &structpb.Value_StringValue{StringValue: shortBackend}}
	}
	if routeName != "" {
		metadata["route_name"] = &structpb.Value{Kind: &structpb.Value_StringValue{StringValue: routeName}}
	}

	// responseModel is the actual model that served the request.
	if responseModel != "" {
		metadata["response_model"] = &structpb.Value{Kind: &structpb.Value_StringValue{StringValue: responseModel}}
	}

	if len(metadata) == 0 {
		return nil, nil
	}

	return &structpb.Struct{
		Fields: map[string]*structpb.Value{
			internalapi.AIGatewayFilterMetadataNamespace: {
				Kind: &structpb.Value_StructValue{
					StructValue: &structpb.Struct{Fields: metadata},
				},
			},
		},
	}, nil
}
