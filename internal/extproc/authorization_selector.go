// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extproc

import (
	"context"
	"slices"
	"strings"

	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	"github.com/tidwall/match"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	kjson "sigs.k8s.io/json"

	ai "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// AuthorizationSelector supplies a skip decision to the next Envoy ext_authz filter.
// The configured HTTP authorization service remains responsible for every selected request.
type AuthorizationSelector struct {
	authv3.UnimplementedAuthorizationServer
}

func (AuthorizationSelector) Check(_ context.Context, req *authv3.CheckRequest) (*authv3.CheckResponse, error) {
	attrs := req.GetAttributes()
	settings := attrs.GetContextExtensions()
	key := settings[internalapi.RouteAuthorizationContext]
	var rules []ai.AuthorizationMatch
	if key == "" || json.Unmarshal([]byte(settings["matches"]), &rules) != nil || len(rules) == 0 {
		return nil, status.Error(codes.InvalidArgument, "missing external authorization selectors")
	}
	var skip bool
	switch settings["protocol"] {
	case "model":
		model := attrs.GetMetadataContext().GetFilterMetadata()[internalapi.AIGatewayFilterMetadataNamespace].GetFields()[internalapi.ExtAuthPublicModel].GetStringValue()
		skip = model != "" && !slices.ContainsFunc(rules, func(rule ai.AuthorizationMatch) bool {
			return len(rule.Models) == 0 || rule.Methods != nil || rule.Tools != nil || slices.Contains(rule.Models, model)
		})
	case "mcp":
		skip = skipMCPAuthorization(attrs.GetRequest().GetHttp(), rules)
	default:
		return nil, status.Error(codes.InvalidArgument, "unknown external authorization protocol")
	}
	return &authv3.CheckResponse{
		Status:          status.New(codes.OK, "").Proto(),
		HttpResponse:    &authv3.CheckResponse_OkResponse{OkResponse: &authv3.OkHttpResponse{}},
		DynamicMetadata: &structpb.Struct{Fields: map[string]*structpb.Value{key: structpb.NewBoolValue(skip)}},
	}, nil
}

func skipMCPAuthorization(req *authv3.AttributeContext_HttpRequest, rules []ai.AuthorizationMatch) bool {
	headers := req.GetHeaders()
	if req.GetMethod() != "POST" || len(req.GetRawBody()) >= internalapi.ExtAuthSelectorBodyLimit ||
		headers["x-envoy-auth-partial-body"] == "true" || headers["content-encoding"] != "" {
		return false
	}
	// The proxy and its SDK can accept different JSON field casing. Only skip
	// a check when the method and (for tools/call) the public name are unambiguous.
	var msg struct {
		JSONRPC string          `json:"jsonrpc"`
		Method  string          `json:"method"`
		ID      json.RawMessage `json:"id"`
		Params  json.RawMessage `json:"params"`
	}
	strict, err := kjson.UnmarshalStrict(req.GetRawBody(), &msg)
	if err != nil || len(strict) != 0 || msg.JSONRPC != "2.0" || msg.Method == "" {
		return false
	}
	var tool string
	if msg.Method == "tools/call" {
		var params map[string]json.RawMessage
		strict, err = kjson.UnmarshalStrict(msg.Params, &params, kjson.DisallowDuplicateFields)
		if err != nil || len(strict) != 0 {
			return false
		}
		for key := range params {
			if key != "name" && strings.EqualFold(key, "name") {
				return false
			}
		}
		if err = json.Unmarshal(params["name"], &tool); err != nil || tool == "" {
			return false
		}
	}
	for _, rule := range rules {
		if len(rule.Methods) == 0 || rule.Models != nil || (rule.Tools != nil && (len(rule.Tools) == 0 || !slices.Equal(rule.Methods, []string{"tools/call"}))) {
			return false
		}
		if !slices.Contains(rule.Methods, msg.Method) {
			continue
		}
		if len(rule.Tools) == 0 {
			return false
		}
		for _, pattern := range rule.Tools {
			// Only * and ? are special in the API. Bound the work and authorize
			// conservatively if matching a complex pattern exceeds that bound.
			matched, stopped := match.MatchLimit(tool, strings.ReplaceAll(pattern, `\`, `\\`), 16)
			if matched || stopped {
				return false
			}
		}
	}
	return true
}
