// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package awsbedrock

import (
	"errors"
	"net/url"
	"strings"
)

// ModelAction is the last segment of a Bedrock runtime path "/model/{modelId}/{action}".
type ModelAction string

const (
	// ModelActionConverse is the Converse API.
	ModelActionConverse ModelAction = "converse"
	// ModelActionConverseStream is the ConverseStream API.
	ModelActionConverseStream ModelAction = "converse-stream"
	// ModelActionInvoke is the InvokeModel API.
	ModelActionInvoke ModelAction = "invoke"
	// ModelActionInvokeStream is the InvokeModelWithResponseStream API.
	ModelActionInvokeStream ModelAction = "invoke-with-response-stream"
)

// Stream reports whether the action answers with an event stream.
func (a ModelAction) Stream() bool {
	return a == ModelActionConverseStream || a == ModelActionInvokeStream
}

// ErrNotModelPath is returned when a request path is not a supported Bedrock runtime model path.
var ErrNotModelPath = errors.New("not a supported Bedrock model path")

// ParseModelPath extracts the model ID and the action from "{prefix}/model/{modelId}/{action}".
// A trailing slash on prefix is ignored.
//
// The action is taken from the last segment so that an unescaped inference profile ARN,
// which contains a slash, still parses.
//
// rawPath is the Envoy ":path" value and the returned model ID is percent-decoded.
// Every failure wraps [ErrNotModelPath].
func ParseModelPath(prefix, rawPath string) (modelID string, action ModelAction, err error) {
	prefix = strings.TrimSuffix(prefix, "/")
	p, _, _ := strings.Cut(rawPath, "?")
	rest, ok := strings.CutPrefix(p, prefix+"/model/")
	if !ok {
		return "", "", ErrNotModelPath
	}
	i := strings.LastIndexByte(rest, '/')
	if i <= 0 {
		return "", "", ErrNotModelPath
	}
	escapedID := rest[:i]
	switch action = ModelAction(rest[i+1:]); action {
	case ModelActionConverse, ModelActionConverseStream, ModelActionInvoke, ModelActionInvokeStream:
	default:
		return "", "", ErrNotModelPath
	}
	modelID, perr := url.PathUnescape(escapedID)
	if perr != nil || !validModelID(modelID) {
		return "", "", ErrNotModelPath
	}
	return modelID, action, nil
}

// validModelID rejects IDs that could alter the upstream path or smuggle control characters.
func validModelID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for seg := range strings.SplitSeq(id, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
