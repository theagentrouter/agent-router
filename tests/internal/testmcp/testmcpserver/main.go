// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/envoyproxy/ai-gateway/tests/internal/testmcp"
)

var logger = log.New(os.Stdout, "[testmcpserver] ", 0)

func main() {
	srv := doMain()
	defer func() {
		_ = srv.Close()
	}()
	// Block until a terminate signal is received (SIGINT or SIGTERM).
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	s := <-sigCh
	logger.Printf("received signal %v, shutting down", s)
}

func doMain() *http.Server {
	portStr := os.Getenv("LISTENER_PORT")
	if portStr == "" {
		portStr = "1063"
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		logger.Fatalf("invalid port: %v", err)
	}

	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		logger.Fatalf("failed to listen on port %d: %v", port, err)
	}

	// When MODERN_MODE is set, start a modern (2026-07-28) stateless MCP server
	// instead of the legacy streamable HTTP server.
	if os.Getenv("MODERN_MODE") == "true" {
		dumb := os.Getenv("DUMB_ECHO_SERVER") == "true"
		return testmcp.NewModernServer(&testmcp.ModernOptions{
			Listener:       lis,
			WriteTimeout:   1200 * time.Second,
			DumbEchoServer: dumb,
		})
	}

	server, _ := testmcp.NewServer(&testmcp.Options{
		Listener:     lis,
		WriteTimeout: 1200 * time.Second,
	})
	return server
}
