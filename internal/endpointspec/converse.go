// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"fmt"
	"slices"

	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/redaction"
	"github.com/envoyproxy/ai-gateway/internal/translator"
)

// ConverseEndpointSpec implements Spec for Bedrock Converse and ConverseStream.
//
// It is built per request: the model and the streaming flag are only in the URL.
type ConverseEndpointSpec struct {
	ModelID string
	Stream  bool
}

// ParseBody implements [Spec.ParseBody].
//
// The typed request only feeds tracing and redaction, because the body is forwarded as received.
// A body that is valid JSON but does not fit the typed struct (for example a toolResult whose
// "json" is an object) is therefore still accepted, with an empty request for tracing and redaction.
func (s ConverseEndpointSpec) ParseBody(body []byte, _ bool) (internalapi.OriginalModel, *awsbedrock.ConverseRequest, bool, []byte, error) {
	req := &awsbedrock.ConverseRequest{ModelID: s.ModelID, Stream: s.Stream}
	if err := json.Unmarshal(body, &req.ConverseInput); err != nil {
		// internal/json has no Valid; decoding into any tells a syntax error from a type mismatch.
		var generic any
		if json.Unmarshal(body, &generic) != nil {
			return "", nil, false, nil, fmt.Errorf("%w: failed to parse JSON for Bedrock Converse", internalapi.ErrMalformedRequest)
		}
		req.ConverseInput = awsbedrock.ConverseInput{}
	}
	return s.ModelID, req, s.Stream, nil, nil
}

// ParseMultipartBody implements [Spec.ParseMultipartBody].
func (ConverseEndpointSpec) ParseMultipartBody([]byte, string, bool) (internalapi.OriginalModel, *awsbedrock.ConverseRequest, bool, []byte, error) {
	return "", nil, false, nil, errMultipartNotSupported
}

// GetTranslator implements [Spec.GetTranslator].
//
// Every schema whose backend is the Bedrock runtime endpoint is accepted, because Converse is
// served there for all model families.
func (ConverseEndpointSpec) GetTranslator(schema filterapi.VersionedAPISchema, modelNameOverride string) (translator.ConverseTranslator, error) {
	switch schema.Name {
	case filterapi.APISchemaAWSBedrock, filterapi.APISchemaAWSAnthropic, filterapi.APISchemaAWSOpenAI:
		return translator.NewConverseToAWSBedrockTranslator(modelNameOverride), nil
	default:
		return nil, fmt.Errorf("%w: the Bedrock Converse endpoint only supports the AWSBedrock, AWSAnthropic and AWSOpenAI backend schemas, got %s",
			internalapi.ErrInvalidRequestBody, schema.Name)
	}
}

// RedactSensitiveInfoFromRequest implements [Spec.RedactSensitiveInfoFromRequest].
//
// Every slice, map and pointer in the copy is rebuilt so that it shares no memory with req.
func (ConverseEndpointSpec) RedactSensitiveInfoFromRequest(req *awsbedrock.ConverseRequest) (*awsbedrock.ConverseRequest, error) {
	if req == nil {
		return nil, nil
	}
	out := &awsbedrock.ConverseRequest{ModelID: req.ModelID, Stream: req.Stream}
	in := &req.ConverseInput
	dst := &out.ConverseInput

	dst.AdditionalModelResponseFieldPaths = slices.Clone(in.AdditionalModelResponseFieldPaths)
	for i, p := range dst.AdditionalModelResponseFieldPaths {
		dst.AdditionalModelResponseFieldPaths[i] = cloneString(p)
	}
	// Free-form model parameters can carry caller data, so every string leaf is redacted.
	if in.AdditionalModelRequestFields != nil {
		dst.AdditionalModelRequestFields = redactJSONObject(in.AdditionalModelRequestFields)
	}
	if g := in.GuardrailConfig; g != nil {
		dst.GuardrailConfig = &awsbedrock.GuardrailConfiguration{
			GuardrailIdentifier: cloneString(g.GuardrailIdentifier),
			GuardrailVersion:    cloneString(g.GuardrailVersion),
			Trace:               cloneString(g.Trace),
		}
	}
	if c := in.InferenceConfig; c != nil {
		cc := *c
		cc.MaxTokens = cloneValue(c.MaxTokens)
		cc.Temperature = cloneValue(c.Temperature)
		cc.TopP = cloneValue(c.TopP)
		cc.StopSequences = mapStrings(c.StopSequences, redaction.RedactString)
		dst.InferenceConfig = &cc
	}
	dst.ServiceTier = cloneValue(in.ServiceTier)

	dst.Messages = mapSlice(in.Messages, redactConverseMessage)
	dst.System = mapSlice(in.System, redactConverseSystemBlock)
	if in.ToolConfig != nil {
		dst.ToolConfig = redactConverseToolConfig(in.ToolConfig)
	}
	return out, nil
}

// mapSlice keeps nil elements and a nil slice as they are.
func mapSlice[T any](in []*T, f func(*T) *T) []*T {
	if in == nil {
		return nil
	}
	out := make([]*T, len(in))
	for i, e := range in {
		if e != nil {
			out[i] = f(e)
		}
	}
	return out
}

func cloneValue[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func mapStrings(in []string, f func(string) string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}

func cloneString(p *string) *string { return cloneValue(p) }

func redactStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	return new(redaction.RedactString(*p))
}

func redactBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return []byte(redaction.RedactString(string(b)))
}

func redactJSONObject(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	redacted, _ := redaction.RedactAllJSONStrings(m).(map[string]any)
	return redacted
}

func redactConverseSystemBlock(b *awsbedrock.SystemContentBlock) *awsbedrock.SystemContentBlock {
	out := &awsbedrock.SystemContentBlock{
		Text:       redactStringPtr(b.Text),
		CachePoint: cloneValue(b.CachePoint),
	}
	if g := b.GuardContent; g != nil {
		out.GuardContent = &awsbedrock.GuardrailConverseContentBlock{}
		if t := g.Text; t != nil {
			out.GuardContent.Text = &awsbedrock.GuardrailConverseTextBlock{
				Qualifiers: slices.Clone(t.Qualifiers),
				Text:       redactStringPtr(t.Text),
			}
			for i, q := range out.GuardContent.Text.Qualifiers {
				out.GuardContent.Text.Qualifiers[i] = cloneString(q)
			}
		}
	}
	return out
}

func redactConverseMessage(m *awsbedrock.Message) *awsbedrock.Message {
	return &awsbedrock.Message{Role: m.Role, Content: mapSlice(m.Content, redactConverseContentBlock)}
}

func redactConverseContentBlock(b *awsbedrock.ContentBlock) *awsbedrock.ContentBlock {
	out := &awsbedrock.ContentBlock{
		Text:       redactStringPtr(b.Text),
		CachePoint: cloneValue(b.CachePoint),
	}
	if b.Image != nil {
		out.Image = redactConverseImage(b.Image)
	}
	if b.Document != nil {
		out.Document = redactConverseDocument(b.Document)
	}
	if tu := b.ToolUse; tu != nil {
		out.ToolUse = &awsbedrock.ToolUseBlock{Name: tu.Name, ToolUseID: tu.ToolUseID, Input: redactJSONObject(tu.Input)}
	}
	if tr := b.ToolResult; tr != nil {
		out.ToolResult = &awsbedrock.ToolResultBlock{
			Status:    cloneString(tr.Status),
			ToolUseID: cloneString(tr.ToolUseID),
			Content:   mapSlice(tr.Content, redactConverseToolResultContent),
		}
	}
	if rc := b.ReasoningContent; rc != nil {
		out.ReasoningContent = &awsbedrock.ReasoningContentBlock{RedactedContent: redactBytes(rc.RedactedContent)}
		if rt := rc.ReasoningText; rt != nil {
			out.ReasoningContent.ReasoningText = &awsbedrock.ReasoningTextBlock{
				Text:      redaction.RedactString(rt.Text),
				Signature: redaction.RedactString(rt.Signature),
			}
		}
	}
	return out
}

func redactConverseToolResultContent(c *awsbedrock.ToolResultContentBlock) *awsbedrock.ToolResultContentBlock {
	out := &awsbedrock.ToolResultContentBlock{Text: redactStringPtr(c.Text), JSON: redactStringPtr(c.JSON)}
	if c.Image != nil {
		out.Image = redactConverseImage(c.Image)
	}
	if c.Document != nil {
		out.Document = redactConverseDocument(c.Document)
	}
	return out
}

func redactConverseImage(i *awsbedrock.ImageBlock) *awsbedrock.ImageBlock {
	return &awsbedrock.ImageBlock{Format: i.Format, Source: awsbedrock.ImageSource{Bytes: redactBytes(i.Source.Bytes)}}
}

func redactConverseDocument(d *awsbedrock.DocumentBlock) *awsbedrock.DocumentBlock {
	return &awsbedrock.DocumentBlock{
		Format: d.Format,
		Name:   redaction.RedactString(d.Name),
		Source: awsbedrock.DocumentSource{Bytes: redactBytes(d.Source.Bytes)},
	}
}

func redactConverseToolConfig(c *awsbedrock.ToolConfiguration) *awsbedrock.ToolConfiguration {
	out := &awsbedrock.ToolConfiguration{Tools: mapSlice(c.Tools, redactConverseTool)}
	if tc := c.ToolChoice; tc != nil {
		out.ToolChoice = &awsbedrock.ToolChoice{Any: cloneValue(tc.Any), Auto: cloneValue(tc.Auto)}
		if tc.Tool != nil {
			out.ToolChoice.Tool = &awsbedrock.SpecificToolChoice{Name: cloneString(tc.Tool.Name)}
		}
	}
	return out
}

func redactConverseTool(t *awsbedrock.Tool) *awsbedrock.Tool {
	out := &awsbedrock.Tool{CachePoint: cloneValue(t.CachePoint)}
	if s := t.ToolSpec; s != nil {
		out.ToolSpec = &awsbedrock.ToolSpecification{Name: cloneString(s.Name), Description: redactStringPtr(s.Description)}
		if s.InputSchema != nil {
			out.ToolSpec.InputSchema = &awsbedrock.ToolInputSchema{JSON: redaction.RedactAllJSONStrings(s.InputSchema.JSON)}
		}
	}
	return out
}
