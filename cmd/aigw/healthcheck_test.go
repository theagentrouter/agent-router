// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	func_e "github.com/tetratelabs/func-e"
	"github.com/tetratelabs/func-e/api"
	"github.com/tetratelabs/func-e/experimental/admin"
)

func Test_healthcheck(t *testing.T) {
	pid := os.Getpid()

	t.Run("returns error when no envoy subprocess", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, nil))
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		err := doHealthcheck(ctx, pid, logger)
		require.EqualError(t, err, "timeout waiting for Envoy process: no Envoy process found")
		// Contains not Equal because there's a timestamp
		require.Contains(t, buf.String(), "Failed to find Envoy admin server")
	})

	t.Run("returns an error when ready without listeners", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var healthCheckErr error
		var log bytes.Buffer

		// Even though AdminClient.IsReady exists, we don't have it injected in
		// Docker. This intentionally ignores the parameter.
		startupHook := func(ctx context.Context, _ admin.AdminClient, _ string) error {
			logger := slog.New(slog.NewTextHandler(&log, nil))
			healthCheckErr = doHealthcheck(ctx, pid, logger)
			// Cancel immediately to stop Envoy and complete test quickly
			cancel()
			return nil
		}

		// Run with minimal Envoy config
		err := func_e.Run(ctx, []string{
			"--config-yaml",
			"admin: {address: {socket_address: {address: '127.0.0.1', port_value: 0}}}",
		}, api.Out(io.Discard), api.EnvoyOut(io.Discard), api.EnvoyErr(io.Discard), admin.WithStartupHook(startupHook))

		// Expect nil error since Run returns nil on context cancellation (documented behavior)
		require.NoError(t, err)

		require.EqualError(t, healthCheckErr, "envoy has no active listeners")
		require.Contains(t, log.String(), "Envoy listeners are not serving")
	})
}

func Test_checkListeners(t *testing.T) {
	const (
		active   = `{"name":"default/aigw-run/http","active_state":{"version_info":"1","listener":{"name":"default/aigw-run/http"}}}`
		rejected = `{"name":"default/aigw-run/https","error_state":{"failed_configuration":{},` +
			`"details":"Proto constraint validation failed: invalid jwks uri"}}`
		warming = `{"name":"default/aigw-run/warming","warming_state":{"version_info":"2"}}`
	)
	for _, tc := range []struct {
		name, body, wantErr string
	}{
		{name: "one active listener", body: `{"configs":[` + active + `]}`},
		{name: "active and warming", body: `{"configs":[` + active + `,` + warming + `]}`},
		{
			name:    "a rejected listener next to an active one",
			body:    `{"configs":[` + active + `,` + rejected + `]}`,
			wantErr: "envoy rejected listeners: default/aigw-run/https: Proto constraint validation failed: invalid jwks uri",
		},
		{
			// A listener update that failed keeps the previous version active, but the new configuration is not served.
			name: "a rejected update of an active listener",
			body: `{"configs":[{"name":"default/aigw-run/http","active_state":{"version_info":"1"},` +
				`"error_state":{"details":"duplicate filter"}}]}`,
			wantErr: "envoy rejected listeners: default/aigw-run/http: duplicate filter",
		},
		{name: "only warming", body: `{"configs":[` + warming + `]}`, wantErr: "envoy has no active listeners"},
		{name: "no listeners", body: `{}`, wantErr: "envoy has no active listeners"},
		{name: "invalid JSON", body: `not json`, wantErr: "failed to parse the listeners: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeEnvoyAdmin(t)
			f.configDumpBody = tc.body
			err := checkListeners(t.Context(), f)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("admin API error", func(t *testing.T) {
		f := newFakeEnvoyAdmin(t)
		f.server.Close()
		require.ErrorContains(t, checkListeners(t.Context(), f), "failed to read the listeners: ")
	})
}
