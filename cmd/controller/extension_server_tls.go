// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/go-logr/logr"
)

// extensionServerTLS serves the TLS configuration of the extension server.
//
// The certificate, key and client CA files are read again on every TLS handshake, so certificates rotated
// on disk (e.g. a Kubernetes Secret volume updated by cert-manager) take effect for new connections without
// restarting the controller. Files are only parsed again when their content changes. If the files cannot be
// loaded, e.g. while they are being replaced, the last valid configuration keeps being used.
type extensionServerTLS struct {
	certFile, keyFile, clientCAFile string
	logger                          logr.Logger

	mu sync.Mutex
	// certPEM, keyPEM and caPEM are the file contents the cached config was built from.
	certPEM, keyPEM, caPEM []byte
	config                 *tls.Config
}

// newExtensionServerTLSConfig returns the TLS configuration for the extension server.
//
// certFile and keyFile are the server certificate and key. When clientCAFile is not empty, clients must
// present a certificate signed by one of the CAs in that file (mutual TLS).
//
// The files are loaded once here so that a misconfiguration fails at startup instead of at the first handshake.
func newExtensionServerTLSConfig(certFile, keyFile, clientCAFile string, logger logr.Logger) (*tls.Config, error) {
	t := &extensionServerTLS{certFile: certFile, keyFile: keyFile, clientCAFile: clientCAFile, logger: logger}
	if _, err := t.load(); err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		GetConfigForClient: t.getConfigForClient,
	}, nil
}

// getConfigForClient implements [tls.Config.GetConfigForClient].
func (t *extensionServerTLS) getConfigForClient(*tls.ClientHelloInfo) (*tls.Config, error) {
	cfg, err := t.load()
	if err == nil {
		return cfg, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.config == nil {
		return nil, err
	}
	t.logger.Error(err, "failed to reload extension server TLS files, using the last valid configuration")
	return t.config, nil
}

// load reads the TLS files and returns the configuration built from them, reusing the cached configuration
// when the files have not changed.
func (t *extensionServerTLS) load() (*tls.Config, error) {
	certPEM, err := os.ReadFile(t.certFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read extension server TLS certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(t.keyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read extension server TLS key: %w", err)
	}
	var caPEM []byte
	if t.clientCAFile != "" {
		caPEM, err = os.ReadFile(t.clientCAFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read extension server TLS client CA: %w", err)
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.config != nil && bytes.Equal(certPEM, t.certPEM) && bytes.Equal(keyPEM, t.keyPEM) && bytes.Equal(caPEM, t.caPEM) {
		return t.config, nil
	}

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to load extension server TLS key pair: %w", err)
	}
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		// The config returned by GetConfigForClient replaces the outer config for the handshake, so it must
		// advertise HTTP/2 itself. Clients that enforce ALPN, like gRPC, reject connections without it.
		NextProtos: []string{"h2"},
	}
	if t.clientCAFile != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("failed to load extension server TLS client CA: no valid PEM certificates found")
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	if t.config != nil {
		t.logger.Info("reloaded extension server TLS configuration")
	}
	t.certPEM, t.keyPEM, t.caPEM, t.config = certPEM, keyPEM, caPEM, cfg
	return cfg, nil
}
