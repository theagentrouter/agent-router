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

// NewConverseFactory creates the processors for native Bedrock Converse and ConverseStream.
//
// The model is part of the URL, so the router-side spec is built per request. The upstream
// filter reads the spec from its parent router processor and needs no path of its own.
func NewConverseFactory(prefix string, f metrics.Factory, tracer tracingapi.ConverseTracer) ProcessorFactory {
	upstream := NewFactory(f, tracer, endpointspec.ConverseEndpointSpec{})
	return func(config *filterapi.RuntimeConfig, headers map[string]string, logger *slog.Logger, isUpstream, enableRedaction bool) (Processor, error) {
		if isUpstream {
			return upstream(config, headers, logger, true, enableRedaction)
		}
		if headers[":method"] != http.MethodPost {
			return nil, errNoProcessor
		}
		model, action, err := awsbedrock.ParseModelPath(prefix, headers[":path"])
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errNoProcessor, err)
		}
		return NewFactory(f, tracer, endpointspec.ConverseEndpointSpec{ModelID: model, Stream: action.Stream()})(config, headers, logger, false, enableRedaction)
	}
}
