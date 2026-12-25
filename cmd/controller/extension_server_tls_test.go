// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

// testCA is a CA that issues certificates for the tests.
type testCA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	return newTestCAExpiring(t, time.Now().Add(time.Hour))
}

// newTestCAExpiring returns a CA that is valid until notAfter.
func newTestCAExpiring(t *testing.T, notAfter time.Time) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{cert: cert, key: key, certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue returns a PEM encoded certificate and key signed by the CA.
func (ca *testCA) issue(t *testing.T, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// clientCert returns a client certificate signed by the CA.
func (ca *testCA) clientCert(t *testing.T) tls.Certificate {
	t.Helper()
	certPEM, keyPEM := ca.issue(t, x509.ExtKeyUsageClientAuth)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return cert
}

// tlsFiles are the TLS files of the extension server.
type tlsFiles struct {
	cert, key, ca string
}

func newTLSFiles(t *testing.T) tlsFiles {
	dir := t.TempDir()
	return tlsFiles{cert: filepath.Join(dir, "tls.crt"), key: filepath.Join(dir, "tls.key"), ca: filepath.Join(dir, "ca.crt")}
}

// writeServerCert writes a server certificate signed by serverCA, and clientCA as the client CA bundle.
func (f tlsFiles) writeServerCert(t *testing.T, serverCA, clientCA *testCA) {
	t.Helper()
	certPEM, keyPEM := serverCA.issue(t, x509.ExtKeyUsageServerAuth)
	require.NoError(t, os.WriteFile(f.cert, certPEM, 0o600))
	require.NoError(t, os.WriteFile(f.key, keyPEM, 0o600))
	require.NoError(t, os.WriteFile(f.ca, clientCA.certPEM, 0o600))
}

// startTLSServer starts a gRPC health server using the given TLS configuration and returns its address.
func startTLSServer(t *testing.T, tlsConfig *tls.Config) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsConfig)))
	healthServer := health.NewServer()
	grpc_health_v1.RegisterHealthServer(s, healthServer)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return lis.Addr().String()
}

// checkHealth connects to addr with a new connection and runs a health check.
func checkHealth(t *testing.T, addr string, rootCA *testCA, clientCerts ...tls.Certificate) error {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(rootCA.cert)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs:      roots,
		ServerName:   "localhost",
		Certificates: clientCerts,
		MinVersion:   tls.VersionTLS12,
	})))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	return err
}

func TestExtensionServerTLS_mutualTLS(t *testing.T) {
	ca := newTestCA(t)
	files := newTLSFiles(t)
	files.writeServerCert(t, ca, ca)
	tlsConfig, err := newExtensionServerTLSConfig(files.cert, files.key, files.ca, logr.Discard(), prometheus.NewRegistry())
	require.NoError(t, err)
	addr := startTLSServer(t, tlsConfig)

	t.Run("valid client certificate", func(t *testing.T) {
		require.NoError(t, checkHealth(t, addr, ca, ca.clientCert(t)))
	})
	t.Run("no client certificate", func(t *testing.T) {
		require.Error(t, checkHealth(t, addr, ca))
	})
	t.Run("client certificate from another CA", func(t *testing.T) {
		require.Error(t, checkHealth(t, addr, ca, newTestCA(t).clientCert(t)))
	})
}

func TestExtensionServerTLS_serverOnly(t *testing.T) {
	ca := newTestCA(t)
	files := newTLSFiles(t)
	files.writeServerCert(t, ca, ca)
	tlsConfig, err := newExtensionServerTLSConfig(files.cert, files.key, "", logr.Discard(), prometheus.NewRegistry())
	require.NoError(t, err)
	addr := startTLSServer(t, tlsConfig)

	require.NoError(t, checkHealth(t, addr, ca))
}

func TestExtensionServerTLS_reload(t *testing.T) {
	oldCA, newCA := newTestCA(t), newTestCA(t)
	files := newTLSFiles(t)
	files.writeServerCert(t, oldCA, oldCA)
	tlsConfig, err := newExtensionServerTLSConfig(files.cert, files.key, files.ca, logr.Discard(), prometheus.NewRegistry())
	require.NoError(t, err)
	addr := startTLSServer(t, tlsConfig)
	require.NoError(t, checkHealth(t, addr, oldCA, oldCA.clientCert(t)))

	// Rotate both the server certificate and the client CA.
	files.writeServerCert(t, newCA, newCA)
	require.NoError(t, checkHealth(t, addr, newCA, newCA.clientCert(t)))
	// The old server certificate and the old client CA are no longer used.
	require.Error(t, checkHealth(t, addr, oldCA, newCA.clientCert(t)))
	require.Error(t, checkHealth(t, addr, newCA, oldCA.clientCert(t)))

	// When the files become invalid, e.g. while being replaced, the last valid configuration is used.
	require.NoError(t, os.WriteFile(files.key, []byte("invalid"), 0o600))
	require.NoError(t, checkHealth(t, addr, newCA, newCA.clientCert(t)))
	require.NoError(t, os.Remove(files.ca))
	require.NoError(t, checkHealth(t, addr, newCA, newCA.clientCert(t)))
}

func TestNewExtensionServerTLSConfig_errors(t *testing.T) {
	ca := newTestCA(t)
	files := newTLSFiles(t)
	files.writeServerCert(t, ca, ca)
	invalid := filepath.Join(t.TempDir(), "invalid")
	require.NoError(t, os.WriteFile(invalid, []byte("invalid"), 0o600))
	missing := filepath.Join(t.TempDir(), "missing")

	for _, tc := range []struct {
		name               string
		cert, key, ca      string
		expErrMsgSubstring string
	}{
		{name: "missing certificate", cert: missing, key: files.key, expErrMsgSubstring: "failed to read extension server TLS certificate"},
		{name: "missing key", cert: files.cert, key: missing, expErrMsgSubstring: "failed to read extension server TLS key"},
		{name: "missing client CA", cert: files.cert, key: files.key, ca: missing, expErrMsgSubstring: "failed to read extension server TLS client CA"},
		{name: "invalid key", cert: files.cert, key: invalid, expErrMsgSubstring: "failed to load extension server TLS key pair"},
		{name: "invalid client CA", cert: files.cert, key: files.key, ca: invalid, expErrMsgSubstring: "no valid PEM certificates found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newExtensionServerTLSConfig(tc.cert, tc.key, tc.ca, logr.Discard(), prometheus.NewRegistry())
			require.ErrorContains(t, err, tc.expErrMsgSubstring)
		})
	}
}

func TestExtensionServerTLS_alpn(t *testing.T) {
	ca := newTestCA(t)
	files := newTLSFiles(t)
	files.writeServerCert(t, ca, ca)
	tlsConfig, err := newExtensionServerTLSConfig(files.cert, files.key, files.ca, logr.Discard(), prometheus.NewRegistry())
	require.NoError(t, err)

	// The per-handshake config must advertise HTTP/2 on its own, without relying on gRPC to add it.
	cfg, err := tlsConfig.GetConfigForClient(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	require.Equal(t, []string{"h2"}, cfg.NextProtos)

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	conn, err := tls.Dial("tcp", startTLSServer(t, tlsConfig), &tls.Config{
		RootCAs:      roots,
		ServerName:   "localhost",
		Certificates: []tls.Certificate{ca.clientCert(t)},
		NextProtos:   []string{"h2"},
		MinVersion:   tls.VersionTLS12,
	})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.Equal(t, "h2", conn.ConnectionState().NegotiatedProtocol)
}

func TestExtensionServerTLS_expiryMetric(t *testing.T) {
	// Certificates issued by a testCA are valid for an hour.
	certExpiry := time.Now().Add(time.Hour)
	longCA := newTestCAExpiring(t, certExpiry.Add(24*time.Hour))
	shortCA := newTestCAExpiring(t, certExpiry.Add(-30*time.Minute))

	files := newTLSFiles(t)
	files.writeServerCert(t, longCA, longCA)
	reg := prometheus.NewRegistry()
	_, err := newExtensionServerTLSConfig(files.cert, files.key, files.ca, logr.Discard(), reg)
	require.NoError(t, err)
	requireExpiry := func(exp time.Time) {
		t.Helper()
		families, gatherErr := reg.Gather()
		require.NoError(t, gatherErr)
		require.Len(t, families, 1)
		require.Equal(t, "extension_server_certificate_expiry_timestamp_seconds", families[0].GetName())
		require.InDelta(t, exp.Unix(), families[0].GetMetric()[0].GetGauge().GetValue(), 60)
	}
	requireExpiry(certExpiry)

	// The client CA expires before the server certificate. No handshake is needed to notice the change.
	files.writeServerCert(t, longCA, shortCA)
	requireExpiry(shortCA.cert.NotAfter)

	// Invalid files keep the last valid configuration in use, so its expiry is still reported.
	require.NoError(t, os.WriteFile(files.ca, []byte("invalid"), 0o600))
	requireExpiry(shortCA.cert.NotAfter)

	// An old CA that is still in the bundle doesn't matter as long as another one is valid.
	require.NoError(t, os.WriteFile(files.ca, append(append([]byte{}, shortCA.certPEM...), longCA.certPEM...), 0o600))
	requireExpiry(certExpiry)

	// CAs that the trust pool ignores, because of their PEM type or headers, don't count.
	for _, ignored := range []*pem.Block{
		{Type: "TRUSTED CERTIFICATE", Bytes: longCA.cert.Raw},
		{Type: "CERTIFICATE", Headers: map[string]string{"key": "value"}, Bytes: longCA.cert.Raw},
	} {
		require.NoError(t, os.WriteFile(files.ca, append(pem.EncodeToMemory(ignored), shortCA.certPEM...), 0o600))
		requireExpiry(shortCA.cert.NotAfter)
	}

	// Without mutual TLS, only the server certificate counts.
	reg = prometheus.NewRegistry()
	_, err = newExtensionServerTLSConfig(files.cert, files.key, "", logr.Discard(), reg)
	require.NoError(t, err)
	requireExpiry(certExpiry)
}

func TestExtensionServerTLS_expiryMetricIntermediate(t *testing.T) {
	// The intermediate CA that is served along with the certificate expires before it.
	intermediate := newTestCAExpiring(t, time.Now().Add(30*time.Minute))
	files := newTLSFiles(t)
	files.writeServerCert(t, intermediate, intermediate)
	certPEM, err := os.ReadFile(files.cert)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(files.cert, append(certPEM, intermediate.certPEM...), 0o600))

	reg := prometheus.NewRegistry()
	_, err = newExtensionServerTLSConfig(files.cert, files.key, "", logr.Discard(), reg)
	require.NoError(t, err)
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	require.InDelta(t, intermediate.cert.NotAfter.Unix(), families[0].GetMetric()[0].GetGauge().GetValue(), 1)
}
