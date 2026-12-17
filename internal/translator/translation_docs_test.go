// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package translator

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	anthropicParam "github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	anthropicschema "github.com/envoyproxy/ai-gateway/internal/apischema/anthropic"
	"github.com/envoyproxy/ai-gateway/internal/apischema/awsbedrock"
	"github.com/envoyproxy/ai-gateway/internal/apischema/openai"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// translationDocsDir holds the API translation reference pages. Their value-mapping tables, each preceded by
// a `<!-- mapping-table: <name> -->` comment, are checked against the translators by the tests in this file.
const translationDocsDir = "../../site/docs/capabilities/llm-integrations/translation"

const (
	docOutputDropped  = "Dropped"
	docOutputRejected = "Rejected (422)"
	docAnyOtherValue  = "any other value"
)

// docMappingRow is one row of a value-mapping table: input values, the output and the condition text.
type docMappingRow struct {
	// inputs are the backtick-quoted values of the first column; `""` is read as the empty string.
	inputs []string
	// anyOther is true when the first column is "any other value" (the default branch).
	anyOther bool
	// output is the backtick-quoted value of the second column, or docOutputDropped / docOutputRejected.
	output    string
	condition string
}

var (
	docMappingMarker = regexp.MustCompile(`^<!-- mapping-table: ([a-z0-9-]+) -->$`)
	docCodeSpan      = regexp.MustCompile("`([^`]*)`")
)

// readDocMappingTables returns the rows of every marked table in the page, keyed by marker name.
func readDocMappingTables(t *testing.T, page string) map[string][]docMappingRow {
	t.Helper()
	f, err := os.Open(filepath.Join(translationDocsDir, page))
	require.NoError(t, err)
	defer f.Close()

	rowsByTable := map[string][]docMappingRow{}
	var current string
	var headerRows int
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if m := docMappingMarker.FindStringSubmatch(line); m != nil {
			require.NotContains(t, rowsByTable, m[1], "duplicate mapping table %q in %s", m[1], page)
			current, headerRows = m[1], 0
			rowsByTable[current] = nil
			continue
		}
		if current == "" || line == "" {
			continue
		}
		if !strings.HasPrefix(line, "|") {
			// The first non-table line after the table ends it.
			current = ""
			continue
		}
		if headerRows < 2 { // Header and separator rows.
			headerRows++
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		require.Len(t, cells, 3, "table %q in %s: row %q must have input, output and condition columns", current, page, line)
		row := docMappingRow{condition: strings.TrimSpace(cells[2])}
		if strings.TrimSpace(cells[0]) == docAnyOtherValue {
			row.anyOther = true
		} else {
			for _, m := range docCodeSpan.FindAllStringSubmatch(cells[0], -1) {
				row.inputs = append(row.inputs, docUnquoteEmpty(m[1]))
			}
			require.NotEmpty(t, row.inputs, "table %q in %s: row %q has no input value", current, page, line)
		}
		if m := docCodeSpan.FindStringSubmatch(cells[1]); m != nil {
			row.output = docUnquoteEmpty(m[1])
		} else {
			row.output = strings.TrimSpace(cells[1])
			require.Contains(t, []string{docOutputDropped, docOutputRejected}, row.output, "table %q in %s: row %q", current, page, line)
		}
		rowsByTable[current] = append(rowsByTable[current], row)
	}
	require.NoError(t, scanner.Err())
	for name, rows := range rowsByTable {
		require.NotEmpty(t, rows, "mapping table %q in %s has no rows", name, page)
	}
	return rowsByTable
}

func docUnquoteEmpty(s string) string {
	if s == `""` {
		return ""
	}
	return s
}

// requireUnlistedFollowDefault checks that every known input value missing from the table's explicit rows
// produces what the table's default row says, so a mapping added in code fails until the table lists it.
func requireUnlistedFollowDefault(t *testing.T, table string, rows []docMappingRow, known []string, check func(t *testing.T, input string, row docMappingRow)) {
	t.Helper()
	var listed []string
	var defaults []docMappingRow
	for _, row := range rows {
		listed = append(listed, row.inputs...)
		if row.anyOther {
			defaults = append(defaults, row)
		}
	}
	for _, input := range known {
		if slices.Contains(listed, input) {
			continue
		}
		require.NotEmpty(t, defaults, "table %q: %q is neither listed nor covered by an %q row", table, input, docAnyOtherValue)
		for _, row := range defaults {
			check(t, input, row)
		}
	}
}

func requireDocOutput(t *testing.T, row docMappingRow, input string, got string, err error) {
	t.Helper()
	if row.output == docOutputRejected {
		require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody, "input %q", input)
		return
	}
	require.NoError(t, err, "input %q", input)
	require.Equal(t, row.output, got, "input %q (condition %q)", input, row.condition)
}

// docToolChoice builds the tool_choice a client sends for a table input; JSON objects are used as written.
func docToolChoice(t *testing.T, input string) *openai.ChatCompletionToolChoiceUnion {
	t.Helper()
	raw := input
	if !strings.HasPrefix(input, "{") {
		quoted, err := json.Marshal(input)
		require.NoError(t, err)
		raw = string(quoted)
	}
	var choice openai.ChatCompletionToolChoiceUnion
	require.NoError(t, json.Unmarshal([]byte(raw), &choice), "input %q", input)
	return &choice
}

// TestTranslationDocMappingTables_ChatCompletions keeps the value tables of chat-completions.md equal to the
// OpenAI Chat Completions translators for Anthropic, AWS Bedrock Converse and Gemini.
func TestTranslationDocMappingTables_ChatCompletions(t *testing.T) {
	tables := readDocMappingTables(t, "chat-completions.md")

	checks := map[string]func(t *testing.T, rows []docMappingRow){
		"finish-reason-anthropic": func(t *testing.T, rows []docMappingRow) {
			for _, row := range rows {
				require.False(t, row.anyOther, "unknown stop reasons fail the translation; the page says so below the table")
				for _, input := range row.inputs {
					got, err := anthropicToOpenAIFinishReason(anthropic.StopReason(input))
					requireDocOutput(t, row, input, string(got), err)
				}
			}
			requireUnlistedFollowDefault(t, "finish-reason-anthropic", rows, []string{
				string(anthropic.StopReasonEndTurn), string(anthropic.StopReasonMaxTokens), string(anthropic.StopReasonStopSequence),
				string(anthropic.StopReasonToolUse), string(anthropic.StopReasonPauseTurn), string(anthropic.StopReasonRefusal),
				string(anthropicschema.StopReasonModelContextWindowExceeded),
			}, nil)
			_, err := anthropicToOpenAIFinishReason("unlisted_stop_reason")
			require.Error(t, err)
		},
		"finish-reason-bedrock": func(t *testing.T, rows []docMappingRow) {
			tr := &openAIToAWSBedrockTranslatorV1ChatCompletion{}
			check := func(t *testing.T, input string, row docMappingRow) {
				got := tr.bedrockStopReasonToOpenAIStopReason(&input)
				requireDocOutput(t, row, input, string(got), nil)
			}
			for _, row := range rows {
				for _, input := range row.inputs {
					check(t, input, row)
				}
				if row.anyOther {
					check(t, "unlisted_stop_reason", row)
				}
			}
			requireUnlistedFollowDefault(t, "finish-reason-bedrock", rows, []string{
				awsbedrock.StopReasonEndTurn, awsbedrock.StopReasonToolUse, awsbedrock.StopReasonMaxTokens,
				awsbedrock.StopReasonStopSequence, awsbedrock.StopReasonGuardrailIntervened, awsbedrock.StopReasonContentFiltered,
				awsbedrock.StopReasonMalformedModelOutput, awsbedrock.StopReasonMalformedToolUse,
				awsbedrock.StopReasonModelContextWindowExceeded,
			}, check)
		},
		"finish-reason-gemini": func(t *testing.T, rows []docMappingRow) {
			check := func(t *testing.T, input string, row docMappingRow) {
				var toolCalls []openai.ChatCompletionMessageToolCallParam
				if strings.HasPrefix(row.condition, "The candidate has tool calls") {
					toolCalls = []openai.ChatCompletionMessageToolCallParam{{Type: openai.ChatCompletionMessageToolCallTypeFunction}}
				}
				got := geminiFinishReasonToOpenAI(genai.FinishReason(input), toolCalls)
				requireDocOutput(t, row, input, string(got), nil)
			}
			for _, row := range rows {
				for _, input := range row.inputs {
					check(t, input, row)
				}
				if row.anyOther {
					check(t, "UNLISTED_FINISH_REASON", row)
				}
			}
			requireUnlistedFollowDefault(t, "finish-reason-gemini", rows, []string{
				string(genai.FinishReasonUnspecified), string(genai.FinishReasonStop), string(genai.FinishReasonMaxTokens),
				string(genai.FinishReasonSafety), string(genai.FinishReasonRecitation), string(genai.FinishReasonLanguage),
				string(genai.FinishReasonOther), string(genai.FinishReasonBlocklist), string(genai.FinishReasonProhibitedContent),
				string(genai.FinishReasonSPII), string(genai.FinishReasonMalformedFunctionCall), string(genai.FinishReasonImageSafety),
				string(genai.FinishReasonUnexpectedToolCall), string(genai.FinishReasonImageProhibitedContent),
				string(genai.FinishReasonNoImage), string(genai.FinishReasonImageRecitation), string(genai.FinishReasonImageOther),
			}, check)
		},
		"reasoning-effort-anthropic": func(t *testing.T, rows []docMappingRow) {
			check := func(t *testing.T, input string, row docMappingRow) {
				got, err := mapReasoningEffortToOutputConfigEffort(openai.ReasoningEffort(input))
				requireDocOutput(t, row, input, string(got), err)
			}
			for _, row := range rows {
				for _, input := range row.inputs {
					check(t, input, row)
				}
				if row.anyOther {
					check(t, "unlisted_effort", row)
				}
			}
			requireUnlistedFollowDefault(t, "reasoning-effort-anthropic", rows, knownReasoningEfforts, check)
		},
		"reasoning-effort-gemini": func(t *testing.T, rows []docMappingRow) {
			// Model names that satisfy each condition of the table. The caller only maps reasoning_effort on
			// Gemini 3 and later, so every name here is a Gemini 3 model.
			modelsByCondition := map[string][]string{
				"Gemini 3 and later":                                                                    {"gemini-3-flash", "gemini-3-pro", "gemini-3.1-pro"},
				"Gemini 3 and later, model name contains `flash`":                                       {"gemini-3-flash", "gemini-3.1-flash-lite-image"},
				"Gemini 3 and later, model name does not contain `flash`":                               {"gemini-3-pro", "gemini-3.1-pro"},
				"Gemini 3 and later, model name contains neither `gemini-3-pro` nor `flash-lite-image`": {"gemini-3-flash", "gemini-3.1-pro"},
				"Gemini 3 and later, model name contains `gemini-3-pro` or `flash-lite-image`":          {"gemini-3-pro", "gemini-3.1-flash-lite-image"},
			}
			check := func(t *testing.T, input string, row docMappingRow) {
				models, ok := modelsByCondition[row.condition]
				require.True(t, ok, "add model names for condition %q", row.condition)
				for _, model := range models {
					require.True(t, reasoningEffortAvailable(model), "model %q", model)
					got, err := mapReasoningEffortToThinkingLevel(openai.ReasoningEffort(input), model)
					requireDocOutput(t, row, input+" on "+model, string(got), err)
				}
			}
			for _, row := range rows {
				for _, input := range row.inputs {
					check(t, input, row)
				}
				if row.anyOther {
					check(t, "unlisted_effort", row)
				}
			}
			requireUnlistedFollowDefault(t, "reasoning-effort-gemini", rows, knownReasoningEfforts, check)
		},
		"tool-choice-anthropic": func(t *testing.T, rows []docMappingRow) {
			for _, row := range rows {
				require.False(t, row.anyOther, "unknown strings fail with 500; the page says so below the table")
				for _, input := range row.inputs {
					got, err := translateAnthropicToolChoice(docToolChoice(t, strings.ReplaceAll(input, "<name>", "get_weather")), anthropicParam.Opt[bool]{})
					require.NoError(t, err, "input %q", input)
					if row.output == docOutputDropped {
						require.True(t, got.OfAuto == nil && got.OfAny == nil && got.OfTool == nil && got.OfNone == nil, "input %q", input)
						continue
					}
					gotJSON, err := json.Marshal(got)
					require.NoError(t, err)
					require.JSONEq(t, strings.ReplaceAll(row.output, "<name>", "get_weather"), string(gotJSON), "input %q", input)
				}
			}
			_, err := translateAnthropicToolChoice(docToolChoice(t, "unlisted_choice"), anthropicParam.Opt[bool]{})
			require.Error(t, err)
			require.NoError(t, internalapi.GetUserFacingError(err), "an unknown tool_choice string is not a user-facing error, so the client gets a 500")
		},
		"tool-choice-bedrock": func(t *testing.T, rows []docMappingRow) {
			const claudeModel, otherModel = "anthropic.claude-sonnet-4-5", "amazon.nova-pro-v1:0"
			modelsByCondition := map[string][]string{
				"": {claudeModel, otherModel},
				"The tools stay in the request, so the model can still call them":                                {claudeModel, otherModel},
				"Every model; the object's `type` is not checked":                                                {claudeModel, otherModel},
				"Only when the request `model` (not `modelNameOverride`) contains both `anthropic` and `claude`": {claudeModel},
				"When the request `model` does not contain both `anthropic` and `claude`":                        {otherModel},
			}
			tools := []openai.Tool{{Type: openai.ToolTypeFunction, Function: &openai.FunctionDefinition{Name: "get_weather"}}}
			check := func(t *testing.T, input string, row docMappingRow) {
				models, ok := modelsByCondition[row.condition]
				require.True(t, ok, "add model names for condition %q", row.condition)
				for _, model := range models {
					got, err := openAIToolsToBedrockToolConfig(tools, docToolChoice(t, input), model)
					require.NoError(t, err, "input %q on %q", input, model)
					require.Len(t, got.Tools, 1, "input %q on %q", input, model)
					if row.output == docOutputDropped {
						require.Nil(t, got.ToolChoice, "input %q on %q", input, model)
						continue
					}
					gotJSON, err := json.Marshal(got.ToolChoice)
					require.NoError(t, err)
					want := strings.NewReplacer("<name>", "get_weather", "<value>", input).Replace(row.output)
					require.JSONEq(t, want, string(gotJSON), "input %q on %q", input, model)
				}
			}
			for _, row := range rows {
				for _, input := range row.inputs {
					check(t, strings.ReplaceAll(input, "<name>", "get_weather"), row)
				}
				if row.anyOther {
					check(t, "unlisted_choice", row)
				}
			}
		},
		"tool-choice-gemini": func(t *testing.T, rows []docMappingRow) {
			check := func(t *testing.T, input string, row docMappingRow) {
				got, err := openAIToolChoiceToGeminiToolConfig(docToolChoice(t, input))
				if row.output == docOutputRejected {
					require.ErrorIs(t, err, internalapi.ErrInvalidRequestBody, "input %q", input)
					return
				}
				require.NoError(t, err, "input %q", input)
				gotJSON, err := json.Marshal(got.FunctionCallingConfig)
				require.NoError(t, err)
				require.JSONEq(t, strings.ReplaceAll(row.output, "<name>", "get_weather"), string(gotJSON), "input %q", input)
			}
			for _, row := range rows {
				for _, input := range row.inputs {
					check(t, strings.ReplaceAll(input, "<name>", "get_weather"), row)
				}
				if row.anyOther {
					check(t, "unlisted_choice", row)
				}
			}
		},
	}

	var tableNames, checkNames []string
	for name := range tables {
		tableNames = append(tableNames, name)
	}
	for name := range checks {
		checkNames = append(checkNames, name)
	}
	require.ElementsMatch(t, checkNames, tableNames, "every mapping table on the page needs a check here, and every check needs its table")
	for name, check := range checks {
		t.Run(name, func(t *testing.T) { check(t, tables[name]) })
	}
}

// knownReasoningEfforts lists every reasoning_effort value the OpenAI schema defines.
var knownReasoningEfforts = []string{
	string(openai.ReasoningEffortNone), string(openai.ReasoningEffortMinimal), string(openai.ReasoningEffortLow),
	string(openai.ReasoningEffortMedium), string(openai.ReasoningEffortHigh), string(openai.ReasoningEffortXhigh),
	string(openai.ReasoningEffortMax),
}
