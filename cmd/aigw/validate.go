// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// cmdValidate corresponds to `aigw validate` command.
type cmdValidate struct {
	Paths []string `arg:"" name:"paths" help:"Path(s) to AI Gateway config YAML file(s) to validate." type:"path" min:"1"`
}

// validate statically checks AI Gateway config YAML files by running them through
// the real controller pipeline against a fake Kubernetes client. This catches all
// errors that the controllers would catch at runtime without requiring a live cluster.
func validate(ctx context.Context, c *cmdValidate, stdout, stderr io.Writer) error {
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{}))

	yamlInput, err := readYamlsAsString(c.Paths)
	if err != nil {
		return err
	}

	aigwRoutes, mcpRoutes, aiSvcBackends, backendSecurityPolicies,
		backendTLSConfigs, referenceGrants, gws, secrets, _, egBackends, err := collectObjects(yamlInput, io.Discard, logger)
	if err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	for _, route := range aigwRoutes {
		if err = validateParentRefs("AIGatewayRoute", route.Name, route.Spec.ParentRefs); err != nil {
			return err
		}
	}
	for _, route := range mcpRoutes {
		if len(route.Spec.ParentRefs) == 0 {
			return fmt.Errorf("config validation failed: MCPRoute %q spec.parentRefs must contain at least one Gateway reference", route.Name)
		}
		if err = validateParentRefs("MCPRoute", route.Name, route.Spec.ParentRefs); err != nil {
			return err
		}
	}

	if _, _, _, _, _, _, _, _, _, err = translateCustomResourceObjects(
		ctx,
		aigwRoutes, mcpRoutes, aiSvcBackends, backendSecurityPolicies,
		backendTLSConfigs, referenceGrants, gws, secrets, egBackends,
		logger,
	); err != nil {
		return fmt.Errorf("config validation failed: %w", err)
	}

	_, _ = fmt.Fprintln(stdout, "OK: config is valid")
	return nil
}

// The fake client skips CRD admission. Both route CRDs default an omitted parent kind to Gateway.
func validateParentRefs(routeKind, routeName string, parents []gwapiv1.ParentReference) error {
	if len(parents) > 16 {
		return fmt.Errorf("config validation failed: %s %q spec.parentRefs must contain at most 16 Gateway references", routeKind, routeName)
	}
	for i, parent := range parents {
		if parent.Kind != nil && *parent.Kind != "Gateway" {
			return fmt.Errorf("config validation failed: %s %q spec.parentRefs[%d].kind %q: only Gateway is supported",
				routeKind, routeName, i, *parent.Kind)
		}
	}
	return nil
}
