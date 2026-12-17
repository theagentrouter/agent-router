// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package endpointspec

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

const coverageGroupsCommand = "TRANSLATOR_FIELD_COVERAGE_GROUPS=<file> go test ./internal/endpointspec -run '^TestTranslatorFieldCoverageGuard$' -count=1"

func writeCoverageGroups(file string, refusals map[coverageRowKey][]string) error {
	keys := make([]coverageKey, 0, len(translatorFieldCoverage))
	for key := range translatorFieldCoverage {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].endpoint != keys[j].endpoint {
			return keys[i].endpoint < keys[j].endpoint
		}
		return keys[i].schema < keys[j].schema
	})
	className := map[UnsupportedClass]string{Content: "Content", OutputContract: "OutputContract"}
	var body strings.Builder
	var summary strings.Builder
	total := [2]int{}
	summary.WriteString("| Endpoint | Backend schema | (i) always rejected | (ii) rejected only in strict mode |\n|---|---|---:|---:|\n")
	for _, key := range keys {
		var groups [2][]string
		paths := make([]string, 0, len(translatorFieldCoverage[key]))
		for path := range translatorFieldCoverage[key] {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			row := translatorFieldCoverage[key][path]
			class, reason, gate := row.Class, row.Reason, ""
			if row.ModelGate != nil {
				class, reason = row.ModelGate.FallbackClass, row.ModelGate.FallbackReason
				gate = " (models other than " + strings.Join(row.ModelGate.SupportedModels, ", ") + ")"
			} else if row.Decision != Unsupported {
				continue
			}
			if class != Content && class != OutputContract {
				continue
			}
			counts := map[string]int{}
			for _, o := range refusals[coverageRowKey{key, path}] {
				counts[o]++
			}
			group := 1
			if row.TranslatorRefuses {
				group = 0
			}
			groups[group] = append(groups[group], fmt.Sprintf("| `%s`%s | %s | %s | %d | %d | %d |", path, gate, className[class], reason, counts["refused"], counts["failed"], counts["accepted"]))
		}
		if len(groups[0])+len(groups[1]) == 0 {
			continue
		}
		total[0] += len(groups[0])
		total[1] += len(groups[1])
		fmt.Fprintf(&summary, "| %s | %s | %d | %d |\n", key.endpoint, key.schema, len(groups[0]), len(groups[1]))
		for i, title := range []string{"(i) always rejected: the translator already refuses it", "(ii) rejected only with strict field coverage, otherwise ignored"} {
			fmt.Fprintf(&body, "\n### %s → %s: %s (%d)\n\n", key.endpoint, key.schema, title, len(groups[i]))
			if len(groups[i]) == 0 {
				body.WriteString("None.\n")
				continue
			}
			body.WriteString("| Path | Class | Reason | Refused | Failed | Accepted |\n|---|---|---|---:|---:|---:|\n")
			body.WriteString(strings.Join(groups[i], "\n") + "\n")
		}
	}
	fmt.Fprintf(&summary, "| **total** | | **%d** | **%d** |\n", total[0], total[1])
	out := "# Field coverage groups\n\nRegenerate: `" + coverageGroupsCommand + "`\n\n" +
		"Group (i) rows carry `TranslatorRefuses`; the guard fails unless the translator refused every generated fixture carrying the row. " +
		"Group (ii) rows reach the translator today, which drops the field (Accepted) or fails with a non-user-facing error (Failed); they are rejected only with `-fieldCoverage=strict` and are otherwise listed in ignored fields. " +
		"Refused, Failed and Accepted count the guard's generated requests attributed to the row, across a known and an unknown model: " +
		"Refused is a user-facing translator error (422 today), Failed is any other translator error (500 today), Accepted means the translator produced a request. All zero means no generated fixture reached the row.\n\n" +
		"## Counts\n\n" + summary.String() + "\n## Paths\n" + body.String()
	return os.WriteFile(file, []byte(out), 0o600)
}
