// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2elib

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// The two lists of names include restartable init containers (native sidecars).
const gatewayPodDetails = `jsonpath={range .items[*]}{.metadata.uid}{"\t"}{.metadata.deletionTimestamp}{"\t"}` +
	`pod={.metadata.name} phase={.status.phase} ready={.status.conditions[?(@.type=="Ready")].status} ` +
	`init=[{.spec.initContainers[*].name}] containers=[{.spec.containers[*].name}]{"\n"}{end}`

func logGatewayReadiness(t *testing.T, namespace, selector string) {
	const budget = 3 * time.Second
	if deadline, ok := t.Deadline(); ok && time.Until(deadline) < budget+time.Second {
		t.Log("gateway snapshot skipped near test deadline")
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	get := func(resource, filter, format string) (string, error) {
		cmd := Kubectl(ctx, "get", resource, "-n", namespace, filter, "-o", format)
		// Don't copy kubectl warnings, event messages or command errors to the test log.
		cmd.Stdout, cmd.Stderr = nil, nil
		cmd.WaitDelay = 250 * time.Millisecond
		out, err := cmd.Output()
		return string(out), err
	}
	t.Logf("gateway snapshot after timeout (expected ai-gateway-extproc)\n%s", gatewaySnapshot(selector, get))
}

func gatewaySnapshot(selector string, get func(resource, filter, format string) (string, error)) string {
	out, err := get("pods", "--selector="+selector, gatewayPodDetails)
	if err != nil {
		return "pod list unavailable"
	}
	if out == "" {
		return "no matching pods"
	}

	const limit = 4
	var result strings.Builder
	for i, line := range strings.SplitN(strings.TrimSuffix(out, "\n"), "\n", limit+1) {
		if i == limit {
			result.WriteString("additional pods omitted\n")
			break
		}
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 || fields[0] == "" || len(fields[0]) > 64 || strings.Contains(fields[0], ",") || !strings.HasPrefix(fields[2], "pod=") {
			result.WriteString("malformed pod row\n")
			continue
		}
		uid, deletion, details := fields[0], fields[1], fields[2]
		if len(details) > 512 {
			details = details[:512] + "..."
		}
		fmt.Fprintf(&result, "uid=%s %s", uid, details)
		if deletion != "" {
			fmt.Fprintf(&result, " deleteBy=%.32s", deletion)
			// Events can outlive a pod. Match by UID and report only the affected container.
			paths, err := get("events", "--field-selector=involvedObject.uid="+uid+",reason=FailedPreStopHook",
				"jsonpath={.items[*].involvedObject.fieldPath}")
			if err != nil {
				result.WriteString(" hookEvents=unavailable")
			} else {
				events := strings.Fields(paths)
				for _, path := range []string{"spec.containers{envoy}", "spec.containers{shutdown-manager}", "spec.initContainers{shutdown-manager}"} {
					if slices.Contains(events, path) {
						result.WriteString(" FailedPreStopHook=" + path)
					}
				}
			}
		}
		result.WriteByte('\n')
	}
	return strings.TrimSuffix(result.String(), "\n")
}
