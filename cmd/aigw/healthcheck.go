// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/tetratelabs/func-e/experimental/admin"

	"github.com/envoyproxy/ai-gateway/internal/json"
)

// healthcheck performs looks up the Envoy subprocess, gets its admin port,
// and returns no error when ready.
func healthcheck(ctx context.Context, _, stderr io.Writer) error {
	// Give up to 1 second for the health check
	ctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{}))
	// In docker, pid 1 is the aigw process
	return doHealthcheck(ctx, 1, logger)
}

func doHealthcheck(ctx context.Context, aigwPid int, logger *slog.Logger) error {
	if adminClient, err := admin.NewAdminClient(ctx, aigwPid); err != nil {
		logger.Error("Failed to find Envoy admin server", "error", err)
		return err
	} else if err = adminClient.IsReady(ctx); err != nil {
		logger.Error("Envoy admin server is not ready", "adminPort", adminClient.Port(), "error", err)
		return err
	} else if err = checkListeners(ctx, adminClient); err != nil {
		logger.Error("Envoy listeners are not serving", "adminPort", adminClient.Port(), "error", err)
		return err
	}
	return nil
}

// checkListeners returns an error when Envoy rejected a listener it received from Envoy Gateway, or has none
// active. Envoy reports ready in both cases, while the gateway does not serve the listener's traffic.
func checkListeners(ctx context.Context, adminClient interface {
	Get(ctx context.Context, path string) ([]byte, error)
},
) error {
	raw, err := adminClient.Get(ctx, "/config_dump?resource=dynamic_listeners")
	if err != nil {
		return fmt.Errorf("failed to read the listeners: %w", err)
	}
	var dump struct {
		Configs []struct {
			Name        string          `json:"name"`
			ActiveState json.RawMessage `json:"active_state"`
			ErrorState  *struct {
				Details string `json:"details"`
			} `json:"error_state"`
		} `json:"configs"`
	}
	if err = json.Unmarshal(raw, &dump); err != nil {
		return fmt.Errorf("failed to parse the listeners: %w", err)
	}
	var rejected []string
	active := 0
	for _, listener := range dump.Configs {
		if listener.ErrorState != nil {
			rejected = append(rejected, fmt.Sprintf("%s: %s", listener.Name, listener.ErrorState.Details))
		}
		if len(listener.ActiveState) > 0 {
			active++
		}
	}
	if len(rejected) > 0 {
		return fmt.Errorf("envoy rejected listeners: %s", strings.Join(rejected, "; "))
	}
	if active == 0 {
		return errors.New("envoy has no active listeners")
	}
	return nil
}
