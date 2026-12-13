// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/envoyproxy/ai-gateway/internal/apischema/gcp"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
)

const (
	// gcpBatchPredictionJobsPath is the Vertex AI batch prediction jobs collection, relative to
	// "/v1/projects/{project}/locations/{region}/". The GCP backend auth handler adds the prefix.
	gcpBatchPredictionJobsPath = "batchPredictionJobs"
	// gcsURIScheme is the scheme of Cloud Storage URIs accepted as batch input.
	gcsURIScheme = "gs://"
	// gcpBatchFormatJSONL is the Vertex AI batch instances/predictions format used by the gateway.
	gcpBatchFormatJSONL = "jsonl"
	// gcpModelResourcePrefix prefixes a Google publisher model in a Vertex AI resource name.
	gcpModelResourcePrefix = "publishers/" + gcpModelPublisherGoogle + "/models/"
	// gcpBatchDefaultDisplayNamePrefix is the display name prefix used when none is given.
	gcpBatchDefaultDisplayNamePrefix = "aigw-batch-"
	// gcpMaxLabels and gcpMaxLabelLength are the Vertex AI label limits.
	gcpMaxLabels      = 64
	gcpMaxLabelLength = 63
	// gcpEndpointLabel is the gateway-owned Vertex AI job label that records the batch endpoint,
	// which the job itself does not store. Label values cannot hold "/", so the endpoint is stored
	// by its short name (see gcpEndpointLabelValues).
	gcpEndpointLabel = "aigw-endpoint"
	// gcpListCursorPrefix marks a list cursor minted from a Vertex AI page token. The token is
	// base64url-encoded after it, so the cursor is a safe single path segment for any token value
	// and is told apart from a batch id exactly rather than by its shape.
	gcpListCursorPrefix = "pagetoken-"
)

// gcpEndpointLabelValues maps each batch endpoint Vertex AI supports to its endpoint label value.
var gcpEndpointLabelValues = map[openai.BatchNewParamsEndpoint]string{
	openai.BatchNewParamsEndpointV1ChatCompletions: "chat_completions",
	openai.BatchNewParamsEndpointV1Embeddings:      "embeddings",
}

// gcpBatchNow returns the current time; it is a variable so tests can make it deterministic.
var gcpBatchNow = time.Now

// openAIToGCPVertexAIBatchCreateTranslator translates POST /v1/batches to
// POST batchPredictionJobs. The batch input must be a Cloud Storage URI ("gs://...") holding
// Vertex AI batch JSONL; the gateway does not rewrite the input file.
type openAIToGCPVertexAIBatchCreateTranslator struct {
	gcpVertexAIBatchResponse
}

// openAIToGCPVertexAIBatchRetrieveTranslator translates GET /v1/batches/{id} to
// GET batchPredictionJobs/{id}.
type openAIToGCPVertexAIBatchRetrieveTranslator struct {
	gcpVertexAIBatchResponse
}

// openAIToGCPVertexAIBatchCancelTranslator translates POST /v1/batches/{id}/cancel to
// POST batchPredictionJobs/{id}:cancel. Vertex AI answers a cancel with an empty object, so the
// translator synthesizes a "cancelling" batch.
type openAIToGCPVertexAIBatchCancelTranslator struct {
	gcpVertexAIBatchErrors
	nativeID string
	model    string
}

// openAIToGCPVertexAIBatchListTranslator translates GET /v1/batches to GET batchPredictionJobs.
// The Vertex AI page token is returned as last_id (the processor encrypts it into a gateway batch
// id) and is sent back as pageToken when the client passes it as "after".
type openAIToGCPVertexAIBatchListTranslator struct {
	gcpVertexAIBatchErrors
	model string
}

var (
	_ BodylessResponseTranslator = (*openAIToGCPVertexAIBatchCancelTranslator)(nil)

	_ BatchesTranslator = (*openAIToGCPVertexAIBatchCreateTranslator)(nil)
	_ BatchesTranslator = (*openAIToGCPVertexAIBatchRetrieveTranslator)(nil)
	_ BatchesTranslator = (*openAIToGCPVertexAIBatchCancelTranslator)(nil)
	_ BatchesTranslator = (*openAIToGCPVertexAIBatchListTranslator)(nil)
)

// gcpVertexAIBatchErrors implements the response header and error methods shared by every Vertex
// AI batch translator.
type gcpVertexAIBatchErrors struct{}

// ResponseHeaders implements [Translator.ResponseHeaders].
func (gcpVertexAIBatchErrors) ResponseHeaders(map[string]string) ([]internalapi.Header, error) {
	return nil, nil
}

// ResponseError implements [Translator.ResponseError] by converting the Vertex AI error envelope
// to the OpenAI one.
func (gcpVertexAIBatchErrors) ResponseError(respHeaders map[string]string, body io.Reader) (
	newHeaders []internalapi.Header, mutatedBody []byte, err error,
) {
	return convertGCPVertexAIErrorToOpenAI(respHeaders, body)
}

// gcpVertexAIBatchResponse converts a single BatchPredictionJob response to an OpenAI batch.
type gcpVertexAIBatchResponse struct {
	gcpVertexAIBatchErrors
}

// ResponseBody implements [Translator.ResponseBody].
func (gcpVertexAIBatchResponse) ResponseBody(_ map[string]string, body io.Reader, _ bool, _ any) (
	newHeaders []internalapi.Header, mutatedBody []byte, tokenUsage metrics.TokenUsage,
	responseModel internalapi.ResponseModel, err error,
) {
	var job gcp.BatchPredictionJob
	if err = json.NewDecoder(body).Decode(&job); err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("failed to decode Vertex AI batch prediction job: %w", err)
	}
	batch, err := gcpBatchPredictionJobToOpenAI(&job)
	if err != nil {
		return nil, nil, metrics.TokenUsage{}, "", err
	}
	mutatedBody, err = json.Marshal(batch)
	if err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("failed to encode batch: %w", err)
	}
	return jsonBodyHeaders(mutatedBody), mutatedBody, metrics.TokenUsage{}, batch.Model, nil
}

// RequestBody implements [Translator.RequestBody].
func (t *openAIToGCPVertexAIBatchCreateTranslator) RequestBody(raw []byte, req *BatchesRequest, _ bool) (
	newHeaders []internalapi.Header, mutatedBody []byte, err error,
) {
	var params openai.BatchNewParams
	if err = json.Unmarshal(raw, &params); err != nil {
		return nil, nil, fmt.Errorf("%w: failed to parse batch create request: %w", internalapi.ErrMalformedRequest, err)
	}
	switch params.Endpoint {
	case openai.BatchNewParamsEndpointV1ChatCompletions, openai.BatchNewParamsEndpointV1Embeddings:
	default:
		return nil, nil, fmt.Errorf("%w: GCP Vertex AI batches support only %q and %q, got %q",
			ErrUnsupportedBatchEndpoint, openai.BatchNewParamsEndpointV1ChatCompletions,
			openai.BatchNewParamsEndpointV1Embeddings, params.Endpoint)
	}
	if !strings.HasPrefix(params.InputFileID, gcsURIScheme) {
		return nil, nil, fmt.Errorf("%w: GCP Vertex AI batches require input_file_id to be a Cloud Storage URI (gs://...)",
			internalapi.ErrInvalidRequestBody)
	}
	// Responses always report the 24h window, so accept only that value rather than silently
	// running a job under a window the client did not ask for.
	if params.CompletionWindow != openai.BatchNewParamsCompletionWindow24h {
		return nil, nil, fmt.Errorf("%w: completion_window must be %q, got %q", internalapi.ErrInvalidRequestBody,
			openai.BatchNewParamsCompletionWindow24h, params.CompletionWindow)
	}
	// Vertex AI batch jobs cannot expire their output, and the results are written to the client's
	// own Cloud Storage prefix. Reject the option rather than accept it and leave the output in
	// place, which could violate the client's retention policy; use bucket lifecycle rules instead.
	if params.OutputExpiresAfter != nil {
		return nil, nil, fmt.Errorf("%w: output_expires_after is not supported for GCP Vertex AI batches; "+
			"set an object lifecycle rule on the output bucket instead", internalapi.ErrInvalidRequestBody)
	}

	model := req.ModelNameOverride
	if model == "" {
		model = params.Model
	}
	if model == "" {
		model = req.Model
	}
	if model == "" {
		return nil, nil, fmt.Errorf("%w: the 'model' field is required for GCP Vertex AI batches", internalapi.ErrInvalidRequestBody)
	}

	var vendor openai.GCPVertexAIBatchVendorFields
	if params.GCPVertexAIBatchVendorFields != nil {
		vendor = *params.GCPVertexAIBatchVendorFields
	}
	outputPrefix := vendor.OutputURIPrefix
	if outputPrefix == "" {
		outputPrefix = defaultGCSOutputPrefix(params.InputFileID)
	} else if !strings.HasPrefix(outputPrefix, gcsURIScheme) {
		return nil, nil, fmt.Errorf("%w: output_uri_prefix must be a Cloud Storage URI (gs://...)", internalapi.ErrInvalidRequestBody)
	}
	displayName := vendor.DisplayName
	if displayName == "" {
		displayName = gcpBatchDefaultDisplayNamePrefix + strconv.FormatInt(gcpBatchNow().Unix(), 10)
	}
	// Labels come only from the explicit "labels" field. Batch metadata is not copied into them:
	// Vertex AI label rules would alter it, and OpenAI returns metadata as stored.
	// One label slot is reserved for the endpoint label, so it is never dropped by the cap.
	labels := sanitizeGCPLabels(vendor.Labels, gcpMaxLabels-1)
	if labels == nil {
		labels = make(map[string]string, 1)
	}
	labels[gcpEndpointLabel] = gcpEndpointLabelValues[params.Endpoint]

	job := gcp.BatchPredictionJob{
		DisplayName: displayName,
		Model:       gcpModelResourceName(model),
		InputConfig: &gcp.BatchInputConfig{
			InstancesFormat: gcpBatchFormatJSONL,
			GCSSource:       &gcp.GCSSource{URIs: []string{params.InputFileID}},
		},
		OutputConfig: &gcp.BatchOutputConfig{
			PredictionsFormat: gcpBatchFormatJSONL,
			GCSDestination:    &gcp.GCSDestination{OutputURIPrefix: outputPrefix},
		},
		Labels: labels,
	}
	mutatedBody, err = json.Marshal(&job)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to encode Vertex AI batch prediction job: %w", err)
	}
	return []internalapi.Header{{pathHeaderName, gcpBatchPredictionJobsPath}}, mutatedBody, nil
}

// RequestBody implements [Translator.RequestBody].
func (t *openAIToGCPVertexAIBatchRetrieveTranslator) RequestBody(_ []byte, req *BatchesRequest, _ bool) (
	newHeaders []internalapi.Header, mutatedBody []byte, err error,
) {
	return []internalapi.Header{{pathHeaderName, gcpBatchPredictionJobsPath + "/" + url.PathEscape(req.NativeID)}}, nil, nil
}

// RequestBody implements [Translator.RequestBody].
func (t *openAIToGCPVertexAIBatchCancelTranslator) RequestBody(_ []byte, req *BatchesRequest, _ bool) (
	newHeaders []internalapi.Header, mutatedBody []byte, err error,
) {
	t.nativeID = req.NativeID
	// Report the upstream model, as create, retrieve and list do.
	t.model = req.Model
	if req.ModelNameOverride != "" {
		t.model = req.ModelNameOverride
	}
	path := gcpBatchPredictionJobsPath + "/" + url.PathEscape(req.NativeID) + ":cancel"
	return []internalapi.Header{{pathHeaderName, path}}, []byte("{}"), nil
}

// AcceptsEmptyResponseBody implements [BodylessResponseTranslator]: the cancel response body is
// not read, so an empty one is valid.
func (t *openAIToGCPVertexAIBatchCancelTranslator) AcceptsEmptyResponseBody() bool { return true }

// ResponseBody implements [Translator.ResponseBody]. Vertex AI answers a successful cancel with
// an empty object, so a minimal "cancelling" batch is returned; clients retrieve the batch for the
// full state.
func (t *openAIToGCPVertexAIBatchCancelTranslator) ResponseBody(_ map[string]string, _ io.Reader, _ bool, _ any) (
	newHeaders []internalapi.Header, mutatedBody []byte, tokenUsage metrics.TokenUsage,
	responseModel internalapi.ResponseModel, err error,
) {
	batch := openai.Batch{
		ID:               t.nativeID,
		Object:           "batch",
		Endpoint:         gcpBatchEndpointForModel(t.model),
		Model:            t.model,
		CompletionWindow: string(openai.BatchNewParamsCompletionWindow24h),
		Status:           openai.BatchStatusCancelling,
	}
	now := gcpBatchNow().Unix()
	batch.CancellingAt = &now
	mutatedBody, err = json.Marshal(batch)
	if err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("failed to encode batch: %w", err)
	}
	return jsonBodyHeaders(mutatedBody), mutatedBody, metrics.TokenUsage{}, t.model, nil
}

// RequestBody implements [Translator.RequestBody]. "limit" becomes pageSize and the native
// "after" cursor (a Vertex AI page token) becomes pageToken.
func (t *openAIToGCPVertexAIBatchListTranslator) RequestBody(_ []byte, req *BatchesRequest, _ bool) (
	newHeaders []internalapi.Header, mutatedBody []byte, err error,
) {
	t.model = req.Model
	if req.ModelNameOverride != "" {
		t.model = req.ModelNameOverride
	}
	in, err := url.ParseQuery(strings.TrimPrefix(req.Query, "?"))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid query: %w", internalapi.ErrMalformedRequest, err)
	}
	out := url.Values{}
	// OpenAI defaults "limit" to 20; Vertex AI's own default differs, so always send a pageSize.
	limit := in.Get("limit")
	if limit == "" {
		limit = gcpDefaultListLimit
	}
	out.Set("pageSize", limit)
	if after := in.Get("after"); after != "" {
		token, ok := decodeGCPListCursor(after)
		if !ok {
			return nil, nil, fmt.Errorf("%w: for GCP Vertex AI batches, pass the list response's last_id as 'after'",
				internalapi.ErrInvalidRequestBody)
		}
		out.Set("pageToken", token)
	}
	path := gcpBatchPredictionJobsPath
	if encoded := out.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return []internalapi.Header{{pathHeaderName, path}}, nil, nil
}

// ResponseBody implements [Translator.ResponseBody]. Jobs for other models are dropped, so a page
// may hold fewer than "limit" batches while has_more is still true.
func (t *openAIToGCPVertexAIBatchListTranslator) ResponseBody(_ map[string]string, body io.Reader, _ bool, _ any) (
	newHeaders []internalapi.Header, mutatedBody []byte, tokenUsage metrics.TokenUsage,
	responseModel internalapi.ResponseModel, err error,
) {
	var resp gcp.ListBatchPredictionJobsResponse
	if err = json.NewDecoder(body).Decode(&resp); err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("failed to decode Vertex AI batch prediction job list: %w", err)
	}
	list := openai.BatchListResponse{Object: "list", Data: []openai.Batch{}, HasMore: resp.NextPageToken != ""}
	wantModel := gcpModelResourceName(t.model)
	for i := range resp.BatchPredictionJobs {
		job := &resp.BatchPredictionJobs[i]
		if t.model != "" && job.Model != wantModel {
			continue
		}
		batch, convErr := gcpBatchPredictionJobToOpenAI(job)
		if convErr != nil {
			return nil, nil, metrics.TokenUsage{}, "", convErr
		}
		list.Data = append(list.Data, *batch)
	}
	if len(list.Data) > 0 {
		list.FirstID = list.Data[0].ID
	}
	// last_id is set only when it is a usable "after" cursor: the next Vertex AI page token, which
	// the processor encrypts into a gateway batch id. A job id is not accepted as "after", so the
	// last page has no last_id.
	if resp.NextPageToken != "" {
		list.LastID = encodeGCPListCursor(resp.NextPageToken)
	}
	mutatedBody, err = json.Marshal(list)
	if err != nil {
		return nil, nil, metrics.TokenUsage{}, "", fmt.Errorf("failed to encode batch list: %w", err)
	}
	return jsonBodyHeaders(mutatedBody), mutatedBody, metrics.TokenUsage{}, "", nil
}

// gcpBatchPredictionJobToOpenAI converts a Vertex AI batch prediction job to an OpenAI batch.
// The returned id is the backend-native job id; the processor encodes it into a gateway id.
func gcpBatchPredictionJobToOpenAI(job *gcp.BatchPredictionJob) (*openai.Batch, error) {
	nativeID := job.Name[strings.LastIndex(job.Name, "/")+1:]
	if nativeID == "" {
		return nil, fmt.Errorf("missing name in Vertex AI batch prediction job")
	}
	model := strings.TrimPrefix(job.Model, gcpModelResourcePrefix)
	// Job labels are not returned as metadata: they are Vertex AI labels, not batch metadata.
	batch := &openai.Batch{
		ID:               nativeID,
		Object:           "batch",
		Endpoint:         gcpBatchEndpoint(job.Labels[gcpEndpointLabel], model),
		Model:            model,
		CompletionWindow: string(openai.BatchNewParamsCompletionWindow24h),
		Status:           gcpJobStateToBatchStatus(job.State),
	}
	if in := job.InputConfig; in != nil && in.GCSSource != nil && len(in.GCSSource.URIs) > 0 {
		batch.InputFileID = in.GCSSource.URIs[0]
	}
	if out := job.OutputInfo; out != nil && out.GCSOutputDirectory != "" {
		dir := out.GCSOutputDirectory
		batch.OutputFileID = &dir
	}
	// The job error is set only for failed or cancelled jobs. Partial failures (for example input
	// files that could not be read) are reported on otherwise successful jobs, so both are returned.
	var errs []openai.BatchError
	if e, ok := gcpRPCStatusToBatchError(job.Error); ok {
		errs = append(errs, e)
	}
	for i := range job.PartialFailures {
		if e, ok := gcpRPCStatusToBatchError(&job.PartialFailures[i]); ok {
			errs = append(errs, e)
		}
	}
	if len(errs) > 0 {
		batch.Errors = &openai.BatchErrors{Object: "list", Data: errs}
	}
	// An incompleteCount of -1 means the number of unfinished requests is unknown, so the total is
	// unknown too; request_counts is omitted rather than reporting a total that is too low.
	if s := job.CompletionStats; s != nil && s.IncompleteCount >= 0 {
		total := s.SuccessfulCount + s.FailedCount + s.IncompleteCount
		batch.RequestCounts = &openai.BatchRequestCounts{Total: total, Completed: s.SuccessfulCount, Failed: s.FailedCount}
	}

	var err error
	if batch.CreatedAt, err = parseGCPTime(job.CreateTime); err != nil {
		return nil, err
	}
	start, err := parseGCPTime(job.StartTime)
	if err != nil {
		return nil, err
	}
	if start != 0 {
		batch.InProgressAt = &start
	}
	end, err := parseGCPTime(job.EndTime)
	if err != nil {
		return nil, err
	}
	if end != 0 {
		switch batch.Status {
		case openai.BatchStatusCompleted:
			batch.CompletedAt = &end
		case openai.BatchStatusFailed:
			batch.FailedAt = &end
		case openai.BatchStatusCancelled:
			batch.CancelledAt = &end
		case openai.BatchStatusExpired:
			batch.ExpiredAt = &end
		}
	}
	return batch, nil
}

// gcpRPCStatusToBatchError converts a Vertex AI error status to an OpenAI batch error. It reports
// false for a nil or empty status.
func gcpRPCStatusToBatchError(st *gcp.RPCStatus) (openai.BatchError, bool) {
	if st == nil || (st.Message == "" && st.Code == nil) {
		return openai.BatchError{}, false
	}
	e := openai.BatchError{Message: st.Message}
	if st.Code != nil {
		e.Code = strconv.Itoa(int(*st.Code))
	}
	return e, true
}

// gcpJobStateToBatchStatus maps a Vertex AI job state to an OpenAI batch status.
func gcpJobStateToBatchStatus(state gcp.JobState) openai.BatchStatus {
	switch state {
	case gcp.JobStateRunning, gcp.JobStateUpdating, gcp.JobStatePaused:
		return openai.BatchStatusInProgress
	case gcp.JobStateSucceeded, gcp.JobStatePartiallySucceeded:
		return openai.BatchStatusCompleted
	case gcp.JobStateFailed:
		return openai.BatchStatusFailed
	case gcp.JobStateCancelling:
		return openai.BatchStatusCancelling
	case gcp.JobStateCancelled:
		return openai.BatchStatusCancelled
	case gcp.JobStateExpired:
		return openai.BatchStatusExpired
	default: // queued, pending, unspecified
		return openai.BatchStatusValidating
	}
}

// gcpDefaultListLimit is the OpenAI Batch API's default list page size.
const gcpDefaultListLimit = "20"

// gcpBatchEndpoint returns the batch endpoint recorded in a job's endpoint label. Jobs created
// outside the gateway have no label; for them, and for the cancel response, which has no job to
// read, the endpoint is inferred from the model name (see gcpBatchEndpointForModel).
func gcpBatchEndpoint(label, model string) openai.BatchNewParamsEndpoint {
	for endpoint, value := range gcpEndpointLabelValues {
		if value == label {
			return endpoint
		}
	}
	return gcpBatchEndpointForModel(model)
}

// gcpBatchEndpointForModel guesses the batch endpoint from a Vertex AI model name, since a job
// does not record its endpoint. It is a guess: an embeddings model whose name does not contain
// "embedding" is reported as chat completions.
func gcpBatchEndpointForModel(model string) openai.BatchNewParamsEndpoint {
	if strings.Contains(model, "embedding") {
		return openai.BatchNewParamsEndpointV1Embeddings
	}
	return openai.BatchNewParamsEndpointV1ChatCompletions
}

// gcpModelResourceName returns the Vertex AI publisher model resource name for a model. Models
// that are already resource names are returned unchanged.
func gcpModelResourceName(model string) string {
	if model == "" || strings.Contains(model, "/") {
		return model
	}
	return gcpModelResourcePrefix + model
}

// defaultGCSOutputPrefix returns "<input directory>/output/" for a gs:// input URI.
func defaultGCSOutputPrefix(inputURI string) string {
	rest := strings.TrimPrefix(inputURI, gcsURIScheme)
	if i := strings.LastIndex(rest, "/"); i != -1 {
		return gcsURIScheme + rest[:i] + "/output/"
	}
	return gcsURIScheme + rest + "/output/"
}

// encodeGCPListCursor turns a Vertex AI page token into a list cursor. Page tokens are opaque and
// may contain characters such as "/", so the token is base64url-encoded.
func encodeGCPListCursor(pageToken string) string {
	return gcpListCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(pageToken))
}

// decodeGCPListCursor returns the Vertex AI page token of a list cursor, or false when after is
// not a cursor minted by encodeGCPListCursor (for example a batch id).
func decodeGCPListCursor(after string) (string, bool) {
	encoded, ok := strings.CutPrefix(after, gcpListCursorPrefix)
	if !ok || encoded == "" {
		return "", false
	}
	token, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(token) == 0 {
		return "", false
	}
	return string(token), true
}

// parseGCPTime parses an RFC3339 Vertex AI timestamp into Unix seconds; "" yields 0.
func parseGCPTime(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, fmt.Errorf("invalid timestamp %q in Vertex AI batch prediction job: %w", s, err)
	}
	return t.Unix(), nil
}

// sanitizeGCPLabels converts arbitrary key/value pairs to valid Vertex AI labels: lowercase
// letters, digits, '_' and '-', at most 63 characters, keys starting with a letter, and at most
// maxLabels labels. Keys that sanitize to nothing are dropped. Keys are visited in sorted order so
// the labels kept under the cap do not depend on map iteration order.
func sanitizeGCPLabels(in map[string]string, maxLabels int) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, min(len(in), maxLabels))
	for _, k := range slices.Sorted(maps.Keys(in)) {
		v := in[k]
		key := sanitizeGCPLabelPart(k)
		if key == "" {
			continue
		}
		if r := rune(key[0]); !unicode.IsLetter(r) {
			key = "m_" + key
			if len(key) > gcpMaxLabelLength {
				key = key[:gcpMaxLabelLength]
			}
		}
		out[key] = sanitizeGCPLabelPart(v)
		if len(out) == maxLabels {
			break
		}
	}
	return out
}

func sanitizeGCPLabelPart(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if b.Len() == gcpMaxLabelLength {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// jsonBodyHeaders returns the content headers for a translated JSON body.
func jsonBodyHeaders(body []byte) []internalapi.Header {
	return []internalapi.Header{
		{contentTypeHeaderName, jsonContentType},
		{contentLengthHeaderName, strconv.Itoa(len(body))},
	}
}
