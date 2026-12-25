// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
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
	// expiry is when handshakes using config start failing. See credentialsExpiry.
	expiry time.Time
}

// newExtensionServerTLSConfig returns the TLS configuration for the extension server.
//
// certFile and keyFile are the server certificate and key. When clientCAFile is not empty, clients must
// present a certificate signed by one of the CAs in that file (mutual TLS).
//
// The files are loaded once here so that a misconfiguration fails at startup instead of at the first handshake.
//
// The expiry of the credentials is exposed as a metric in reg.
func newExtensionServerTLSConfig(certFile, keyFile, clientCAFile string, logger logr.Logger, reg prometheus.Registerer) (*tls.Config, error) {
	t := &extensionServerTLS{certFile: certFile, keyFile: keyFile, clientCAFile: clientCAFile, logger: logger}
	if _, err := t.load(); err != nil {
		return nil, err
	}
	if err := reg.Register(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "extension_server_certificate_expiry_timestamp_seconds",
		Help: "Unix time at which the extension server's TLS credentials expire: the earlier of the first certificate to expire in its chain and the last of its client CAs.",
	}, t.expirySeconds)); err != nil {
		return nil, fmt.Errorf("failed to register extension server certificate expiry metric: %w", err)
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

// expirySeconds returns the expiry of the credentials that a handshake would use now, as a Unix time.
func (t *extensionServerTLS) expirySeconds() float64 {
	// On error, handshakes keep using the last valid configuration, so report its expiry. The error is
	// logged by the handshakes.
	_, _ = t.load()
	t.mu.Lock()
	defer t.mu.Unlock()
	return float64(t.expiry.Unix())
}

// credentialsExpiry returns when handshakes start failing: once any certificate in the server's chain or, with
// mutual TLS, the last of the client CAs expires. An old CA kept in the bundle during a rotation is thus ignored.
//
// chain is the DER encoded server certificate followed by its intermediates, as in [tls.Certificate.Certificate].
func credentialsExpiry(chain [][]byte, caPEM []byte) time.Time {
	var expiry time.Time
	for _, der := range chain {
		if cert, err := x509.ParseCertificate(der); err == nil && (expiry.IsZero() || cert.NotAfter.Before(expiry)) {
			expiry = cert.NotAfter
		}
	}
	var caExpiry time.Time
	for block, rest := pem.Decode(caPEM); block != nil; block, rest = pem.Decode(rest) {
		// [x509.CertPool.AppendCertsFromPEM] ignores these blocks, so they are not trusted.
		if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			continue
		}
		if ca, err := x509.ParseCertificate(block.Bytes); err == nil && ca.NotAfter.After(caExpiry) {
			caExpiry = ca.NotAfter
		}
	}
	if !caExpiry.IsZero() && caExpiry.Before(expiry) {
		return caExpiry
	}
	return expiry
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
	t.expiry = credentialsExpiry(cert.Certificate, caPEM)
	return cfg, nil
}
