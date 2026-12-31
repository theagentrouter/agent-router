// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/endpointspec"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/metrics"
	"github.com/envoyproxy/ai-gateway/internal/tracing/tracingapi"
)

// NewBedrockRuntimeFactory creates the processors for the native Bedrock runtime model actions:
// Converse, ConverseStream, InvokeModel and InvokeModelWithResponseStream.
//
// The actions share one route, so the action in the path picks the processor. The upstream
// processor must have the same type as its router parent, so it is picked from the original path.
// The model is part of the URL, so the router-side spec is built per request.
func NewBedrockRuntimeFactory(
	prefix string,
	converseMetrics metrics.Factory, converseTracer tracingapi.ConverseTracer,
	invokeMetrics metrics.Factory, invokeTracer tracingapi.InvokeModelTracer,
) ProcessorFactory {
	converseUpstream := NewFactory(converseMetrics, converseTracer, endpointspec.ConverseEndpointSpec{})
	invokeUpstream := NewFactory(invokeMetrics, invokeTracer, endpointspec.InvokeModelEndpointSpec{})
	return func(config *filterapi.RuntimeConfig, headers map[string]string, logger *slog.Logger, isUpstream, enableRedaction bool) (Processor, error) {
		path := headers[":path"]
		if isUpstream {
			path = headers[originalPathHeader]
		} else if headers[":method"] != http.MethodPost {
			return nil, errNoProcessor
		}
		model, action, err := awsbedrock.ParseModelPath(prefix, path)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errNoProcessor, err)
		}
		var newProcessor ProcessorFactory
		switch action {
		case awsbedrock.ModelActionConverse, awsbedrock.ModelActionConverseStream:
			newProcessor = converseUpstream
			if !isUpstream {
				newProcessor = NewFactory(converseMetrics, converseTracer, endpointspec.ConverseEndpointSpec{ModelID: model, Stream: action.Stream()})
			}
		default:
			newProcessor = invokeUpstream
			if !isUpstream {
				newProcessor = NewFactory(invokeMetrics, invokeTracer, endpointspec.InvokeModelEndpointSpec{ModelID: model, Stream: action.Stream()})
			}
		}
		return newProcessor(config, headers, logger, isUpstream, enableRedaction)
	}
}
