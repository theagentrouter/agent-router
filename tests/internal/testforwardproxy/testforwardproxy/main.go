// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"log"
	"net"
	"os"

	"github.com/envoyproxy/ai-gateway/tests/internal/testforwardproxy"
)

var logger = log.New(os.Stdout, "[testforwardproxy] ", 0)

// main starts the forward proxy on LISTENER_PORT (3128 by default), forwarding every connection to
// FORWARD_PROXY_TARGET.
func main() {
	target := os.Getenv(testforwardproxy.TargetEnvVar)
	if target == "" {
		logger.Fatalf("%s must be set", testforwardproxy.TargetEnvVar)
	}
	port := os.Getenv("LISTENER_PORT")
	if port == "" {
		port = "3128"
	}
	l, err := net.Listen("tcp", ":"+port) // nolint: gosec
	if err != nil {
		logger.Fatalf("failed to listen: %v", err)
	}
	logger.Printf("listening on :%s, forwarding to %s", port, target)
	p := &testforwardproxy.Proxy{Target: target, Logger: logger}
	if err := p.Serve(l); err != nil {
		logger.Fatalf("failed to serve: %v", err)
	}
}
