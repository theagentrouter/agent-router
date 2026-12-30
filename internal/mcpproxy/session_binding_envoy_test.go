// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

//go:build test_mcp_session_envoy

package mcpproxy

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	bootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1a1 "github.com/envoyproxy/ai-gateway/api/v1alpha1"
	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller"
	"github.com/envoyproxy/ai-gateway/internal/extensionserver"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

// Install a fresh, test-only trust domain per destination.
func bindingTLS(t *testing.T) (*tls.Config, map[string][]byte) {
	t.Helper()
	issuer, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	ca, err := x509.CreateCertificate(rand.Reader, root, root, &issuer.PublicKey, issuer)
	require.NoError(t, err)
	data := map[string][]byte{"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca})}
	for i, name := range []string{"server", "tls", "cleanup"} {
		key, genErr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, genErr)
		cert := &x509.Certificate{
			SerialNumber: big.NewInt(int64(i + 2)), Subject: pkix.Name{CommonName: name}, NotBefore: root.NotBefore, NotAfter: root.NotAfter,
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}
		if name == "server" {
			cert.DNSNames = []string{"b.team.svc"}
			cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		}
		der, certErr := x509.CreateCertificate(rand.Reader, cert, root, &key.PublicKey, issuer)
		require.NoError(t, certErr)
		keyBytes, keyErr := x509.MarshalECPrivateKey(key)
		require.NoError(t, keyErr)
		data[name+".crt"] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		data[name+".key"] = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	}
	pair, err := tls.X509KeyPair(data["server.crt"], data["server.key"])
	require.NoError(t, err)
	delete(data, "server.crt")
	delete(data, "server.key")
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(data["ca.crt"]))
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}, data
}

type bindingPeer struct {
	mu        sync.Mutex
	calls     []string
	config    *filterapi.Config
	bootstrap []byte
	target    sessionTarget
}

func (p *bindingPeer) methods() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

func bindingFixture(t *testing.T, name string) *bindingPeer {
	t.Helper()
	p := &bindingPeer{}
	active := map[string]bool{}
	path := "/mcp/" + name
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, path, r.URL.RequestURI())
		assert.Equal(t, "b.team.svc", r.Host)
		for _, h := range []string{internalapi.MCPSessionRevisionHeader, internalapi.MCPSessionPurposeHeader, internalapi.MCPRouteHeader, internalapi.MCPBackendHeader, "X-Envoy-Retry-On"} {
			assert.Empty(t, r.Header.Get(h))
		}
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if r.Method == http.MethodDelete {
			assert.Equal(t, "cleanup", r.TLS.PeerCertificates[0].Subject.CommonName)
			assert.Empty(t, r.Header.Get("Cookie"))
			assert.Empty(t, r.Header.Get("Authorization"))
			msg.Method = "DELETE"
		} else {
			assert.Equal(t, "tls", r.TLS.PeerCertificates[0].Subject.CommonName)
			assert.Equal(t, "Bearer private", r.Header.Get("Authorization"))
			body, err := io.ReadAll(r.Body)
			if !assert.NoError(t, err) || !assert.NoError(t, json.Unmarshal(body, &msg)) {
				return
			}
		}
		p.mu.Lock()
		p.calls = append(p.calls, msg.Method)
		defer p.mu.Unlock()
		if msg.Method == "server/discover" && name == "tools" {
			assert.Empty(t, r.Header.Get(sessionIDHeader))
			assert.Equal(t, protocolVersion20260728, r.Header.Get(protocolVersionHeader))
			assert.Equal(t, msg.Method, r.Header.Get(mcpMethodHeader))
			http.Error(w, "not initialized", http.StatusBadRequest)
			return
		}
		if msg.Method != "initialize" {
			assert.True(t, active[r.Header.Get(sessionIDHeader)], "unexpected session ID")
		}
		w.Header().Set("Content-Type", "application/json")
		switch msg.Method {
		case "initialize":
			assert.Empty(t, r.Header.Get(sessionIDHeader))
			// Simulate the declared hard limit across all gateway processes.
			if len(active) >= 4 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			id := name + "-" + uuid.NewString()
			active[id] = true
			w.Header().Set(sessionIDHeader, id)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"protocolVersion":"2025-11-25","serverInfo":{"name":"test","version":"1"},"capabilities":{"tools":{},"resources":{},"prompts":{},"completions":{}}}}`, msg.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			assert.Equal(t, "tools", name)
			assert.Empty(t, r.Header.Get(mcpMethodHeader))
			assert.Equal(t, protocolVersion20251125, r.Header.Get(protocolVersionHeader))
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"tools":[{"name":"run","inputSchema":{"type":"object"}}]}}`, msg.ID)
		case "resources/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"resources":[{"name":"doc","uri":"file:///doc"}]}}`, msg.ID)
		case "resources/templates/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"resourceTemplates":[{"name":"doc","uriTemplate":"file:///{id}"}]}}`, msg.ID)
		case "resources/read":
			assert.Empty(t, r.Header.Get(mcpNameHeader))
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"contents":[{"uri":"file:///doc","text":"ok"}]}}`, msg.ID)
		case "prompts/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"prompts":[{"name":"review"}]}}`, msg.ID)
		case "prompts/get":
			assert.Empty(t, r.Header.Get(mcpNameHeader))
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"messages":[{"role":"user","content":{"type":"text","text":"review"}}]}}`, msg.ID)
		case "completion/complete":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"completion":{"values":["sample"]}}}`, msg.ID)
		case "tools/call":
			if name == "tools" {
				assert.Empty(t, r.Header.Get(mcpNameHeader))
				assert.Empty(t, r.Header.Get("Mcp-Param-Forged"))
				assert.Equal(t, protocolVersion20251125, r.Header.Get(protocolVersionHeader))
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":{"content":[{"type":"text","text":"envoy-ok"}]}}`, msg.ID)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		case "DELETE":
			if name == "quota" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			delete(active, r.Header.Get(sessionIDHeader))
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected backend method %q", msg.Method)
		}
	}))
	tlsConfig, data := bindingTLS(t)
	srv.TLS = tlsConfig
	srv.StartTLS()
	t.Cleanup(srv.Close)
	port := srv.Listener.Addr().(*net.TCPAddr).AddrPort().Port()
	meta := func(n string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: n, Namespace: "team", UID: types.UID(uuid.NewString()), Generation: 1, ResourceVersion: "1"}
	}
	gw := &gwapiv1.Gateway{ObjectMeta: meta("gateway")}
	svc := &corev1.Service{ObjectMeta: meta("b"), Spec: corev1.ServiceSpec{ClusterIP: "127.0.0.1", Ports: []corev1.ServicePort{{Port: int32(port), Protocol: corev1.ProtocolTCP}}}}
	route := &aigv1b1.MCPRoute{ObjectMeta: meta("r"), Spec: aigv1b1.MCPRouteSpec{
		ParentRefs: []gwapiv1.ParentReference{{Name: "gateway"}}, BackendRefs: []aigv1b1.MCPRouteBackendRef{{
			BackendObjectReference: gwapiv1.BackendObjectReference{Name: "b", Port: ptr.To(gwapiv1.PortNumber(port))}, Path: &path,
		}},
	}}
	leaf, err := x509.ParseCertificate(tlsConfig.Certificates[0].Certificate[0])
	require.NoError(t, err)
	pin := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	contract := controller.MCPSessionContract{
		ServerSPKI: base64.StdEncoding.EncodeToString(pin[:]),
		GatewayUID: gw.UID, GatewayGeneration: 1, Route: route.Name, RouteUID: route.UID, RouteGeneration: 1,
		Service: svc.Name, ServiceUID: svc.UID, ServiceVersion: svc.ResourceVersion, SharedStore: true, TrustedLoopback: true, Domain: "stable", EnforcedQuota: 4, RemoteTTLMillis: 60000,
	}
	data["binding.json"], err = json.Marshal(contract)
	require.NoError(t, err)
	secret := &corev1.Secret{ObjectMeta: meta("release-" + name), Immutable: ptr.To(true), Data: data}
	secret.OwnerReferences = []metav1.OwnerReference{{APIVersion: "gateway.networking.k8s.io/v1", Kind: "Gateway", Name: gw.Name, UID: gw.UID, Controller: ptr.To(true)}}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, gwapiv1.AddToScheme, aigv1a1.AddToScheme, aigv1b1.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	gwKey := client.ObjectKeyFromObject(gw)
	approval := &corev1.Secret{
		ObjectMeta: meta("approval"), Type: "aigateway.envoyproxy.io/mcp-session-approvals",
		Data: map[string][]byte{"gateway": []byte(gwKey.String()), "revisions": []byte(secret.Name + "@" + string(secret.UID))},
	}
	gw.Annotations = map[string]string{"gateway.envoyproxy.io/aigateway-mcp-session-revisions": fmt.Sprintf("%x", sha256.Sum256([]byte(secret.UID)))}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gw, route, svc, secret, approval).Build()
	profiles, err := controller.ParseMCPSessionSources([]string{gwKey.String() + "=team/approval@" + string(approval.UID)}, nil)
	require.NoError(t, err)
	dest, err := profiles.Resolve(t.Context(), kube, gwKey)
	require.NoError(t, err)
	p.config = &filterapi.Config{MCPConfig: &filterapi.MCPConfig{Routes: []filterapi.MCPRoute{{Name: "team/r", Backends: []filterapi.MCPBackend{{Name: "b"}}}}}}
	require.NoError(t, controller.ApplySessionDestinations(p.config.MCPConfig, []aigv1b1.MCPRoute{*route}, dest))
	wire, err := json.Marshal(p.config)
	require.NoError(t, err)
	require.False(t, bytes.Contains(wire, []byte("PRIVATE KEY")))
	p.config = nil
	require.NoError(t, json.Unmarshal(wire, &p.config))
	p.target = sessionTarget{route: "team/r", backend: "b", domain: "stable", revision: string(secret.UID), remoteTTL: time.Minute}
	s, err := extensionserver.New(kube, kube, logr.Discard(), "/test.sock", false, nil, nil, "127.0.0.1:8081", 0, false)
	require.NoError(t, err)
	s.MCPSessionProfiles = profiles
	md, err := structpb.NewStruct(map[string]any{"resources": []any{map[string]any{"kind": "Gateway", "name": "gateway", "namespace": "team"}}})
	require.NoError(t, err)
	req := &egextension.PostTranslateModifyRequest{Routes: []*routev3.RouteConfiguration{{VirtualHosts: []*routev3.VirtualHost{{Metadata: &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{"envoy-gateway": md}}}}}}}
	out, err := s.PostTranslateModify(t.Context(), proto.CloneOf(req))
	require.NoError(t, err)
	require.Len(t, out.Listeners, 1)
	resources := &bootstrapv3.Bootstrap_StaticResources{Listeners: out.Listeners}
	for _, cluster := range out.Clusters {
		if strings.Contains(cluster.Name, string(secret.UID)) {
			resources.Clusters = append(resources.Clusters, cluster)
		}
	}
	require.Len(t, resources.Clusters, 2)
	p.bootstrap, err = protojson.Marshal(&bootstrapv3.Bootstrap{StaticResources: resources})
	require.NoError(t, err)

	// Even before the next Gateway stamp, a new snapshot must omit both
	// the listener and its credential-bearing clusters after withdrawal.
	approval.Data["revisions"] = []byte{}
	require.NoError(t, kube.Update(t.Context(), approval))
	withdrawn, err := s.PostTranslateModify(t.Context(), req)
	require.NoError(t, err)
	require.Empty(t, withdrawn.Listeners)
	for _, cluster := range withdrawn.Clusters {
		require.NotContains(t, cluster.Name, string(secret.UID))
	}
	return p
}

func (p *bindingPeer) start(t *testing.T) func() {
	t.Helper()
	binary := os.Getenv("ENVOY_BIN")
	if binary == "" {
		t.Fatal("set ENVOY_BIN to a local Envoy binary")
	}
	address := fmt.Sprintf("127.0.0.1:%d", internalapi.MCPSessionListenerPort)
	preflight, err := net.Listen("tcp", address)
	require.NoError(t, err)
	require.NoError(t, preflight.Close())
	path := filepath.Join(t.TempDir(), "bootstrap.json")
	require.NoError(t, os.WriteFile(path, p.bootstrap, 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, binary, "-c", path, "--disable-hot-restart", "--concurrency", "1", "-l", "error")
	var log bytes.Buffer
	cmd.Stdout = &log
	cmd.Stderr = &log
	require.NoError(t, cmd.Start())
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); _ = cmd.Wait() }) }
	t.Cleanup(stop)
	for range 150 {
		conn, dialErr := net.DialTimeout("tcp", address, 20*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return stop
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	// Avoid logging the generated bootstrap and private keys.
	t.Fatalf("Envoy failed to start (%d diagnostic bytes)", log.Len())
	return stop
}

func TestBoundSessionEnvoy(t *testing.T) {
	ctx := t.Context()
	a, b := bindingFixture(t, "a"), bindingFixture(t, "b")
	stopA := a.start(t)
	for _, bad := range []string{"missing", "duplicate", "wrong-purpose", "wrong-route", "wrong-backend", "wrong-revision"} {
		t.Run(bad, func(t *testing.T) {
			req, buildErr := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:10089/", nil)
			require.NoError(t, buildErr)
			req.Header.Set(internalapi.MCPRouteHeader, a.target.route)
			req.Header.Set(internalapi.MCPBackendHeader, a.target.backend)
			req.Header.Set(internalapi.MCPSessionRevisionHeader, a.target.revision)
			req.Header.Set(internalapi.MCPSessionPurposeHeader, internalapi.MCPSessionCall)
			switch bad {
			case "missing":
				req.Header.Del(internalapi.MCPSessionRevisionHeader)
			case "duplicate":
				req.Header.Add(internalapi.MCPSessionRevisionHeader, a.target.revision)
			case "wrong-purpose":
				req.Header.Set(internalapi.MCPSessionPurposeHeader, internalapi.MCPSessionCleanup)
			case "wrong-route":
				req.Header.Set(internalapi.MCPRouteHeader, "other")
			case "wrong-backend":
				req.Header.Set(internalapi.MCPBackendHeader, "other")
			case "wrong-revision":
				req.Header.Set(internalapi.MCPSessionRevisionHeader, b.target.revision)
			}
			resp, sendErr := sessionHTTP.RoundTrip(req)
			require.NoError(t, sendErr)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			require.Empty(t, a.methods())
		})
	}
	p, _, err := NewMCPProxy(slog.Default(), stubMetrics{}, noopTracer, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { p.BeginSessionShutdown(); _ = p.ShutdownSessions(context.Background()) })
	require.NoError(t, p.LoadConfig(ctx, a.config))
	caller := sessionCaller()
	caller.target = a.target
	caller.headers.Set(internalapi.MCPSessionRevisionHeader, b.target.revision)
	caller.headers.Set("x-envoy-retry-on", "5xx")
	call := func(lease *upstreamLease, access *sessionAccess, expected int) {
		req, rt, callErr := lease.prepare(ctx, access, []byte(`{"id":1,"method":"tools/call","jsonrpc":"2.0"}`))
		require.NoError(t, callErr)
		r, callErr := rt.RoundTrip(req)
		require.NoError(t, callErr)
		require.NoError(t, r.Body.Close())
		require.Equal(t, expected, r.StatusCode)
		lease.invalidate()
		lease.release()
	}
	// Matching revision, one delivery even on a 502, independent cleanup.
	first, err := p.forRequest().acquireUpstream(ctx, &caller)
	require.NoError(t, err)
	call(first, &caller, http.StatusBadGateway)
	require.Eventually(t, func() bool { return p.sessions.snapshot().terminated == 1 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"initialize", "notifications/initialized", "tools/call", "DELETE"}, a.methods())
	// The proxy moves first. B's initialize must not be routed to A.
	require.NoError(t, p.LoadConfig(ctx, b.config))
	caller.target = b.target
	_, err = p.forRequest().acquireUpstream(ctx, &caller)
	require.Error(t, err)
	require.Len(t, a.methods(), 4)
	require.Empty(t, b.methods())
	require.Eventually(t, func() bool { return p.sessions.snapshot().debt >= 1 }, time.Second, 10*time.Millisecond)
	// Envoy moves first. Neither the A call nor its DELETE may reach B.
	require.NoError(t, p.LoadConfig(ctx, a.config))
	caller.target = a.target
	held, err := p.forRequest().acquireUpstream(ctx, &caller)
	require.NoError(t, err)
	stopA()
	stopB := b.start(t)
	defer stopB()
	call(held, &caller, http.StatusServiceUnavailable)
	require.Eventually(t, func() bool { return p.sessions.snapshot().debt >= 2 }, 3*time.Second, 10*time.Millisecond)
	require.Empty(t, b.methods())
	require.Len(t, a.methods(), 6)
	require.NoError(t, p.LoadConfig(ctx, b.config))
	caller.target = b.target
	last, err := p.forRequest().acquireUpstream(ctx, &caller)
	require.NoError(t, err)
	call(last, &caller, http.StatusBadGateway)
	require.Eventually(t, func() bool { return p.sessions.snapshot().terminated == 2 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"initialize", "notifications/initialized", "tools/call", "DELETE"}, b.methods())
}

// Each proxy starts with an empty local budget. Even after failed DELETEs
// and restarts, the backend enforces one shared limit on active sessions.
func TestBoundSessionEnvoyQuota(t *testing.T) {
	peer := bindingFixture(t, "quota")
	stop := peer.start(t)
	defer stop()
	access := sessionCaller()
	access.target = peer.target
	for i := range 6 {
		p, _, err := NewMCPProxy(slog.Default(), stubMetrics{}, noopTracer, nil, nil)
		require.NoError(t, err)
		require.NoError(t, p.LoadConfig(t.Context(), peer.config))
		lease, openErr := p.forRequest().acquireUpstream(t.Context(), &access)
		if i < 4 {
			require.NoError(t, openErr)
			lease.release()
		} else {
			require.Error(t, openErr)
			require.Nil(t, lease)
		}
		p.BeginSessionShutdown()
		require.NoError(t, p.ShutdownSessions(t.Context()))
		require.Equal(t, 1, p.sessions.snapshot().debt)
	}
	counts := make(map[string]int)
	for _, method := range peer.methods() {
		counts[method]++
	}
	require.Equal(t, map[string]int{"initialize": 6, "notifications/initialized": 4, "DELETE": 4}, counts)
}

func TestModernToLegacyEnvoy(t *testing.T) {
	peer := bindingFixture(t, "tools")
	peer.start(t)
	enableLegacyTools(&peer.config.MCPConfig.Routes[0])
	p, h := modernToolGateway(t, peer.config, nil)
	for _, tc := range []struct{ method, name, extra, want string }{
		{"server/discover", "", "", protocolVersion20260728},
		{"tools/list", "", "", "b__run"},
		{"tools/call", "b__run", "", "envoy-ok"},
		{"resources/list", "", "", "b+file:///doc"},
		{"resources/templates/list", "", "", "b+file:///{id}"},
		{"resources/read", "b+file:///doc", "", "b+file:///doc"},
		{"prompts/list", "", "", "b__review"},
		{"prompts/get", "b__review", "", "review"},
		{"completion/complete", "", `,"ref":{"type":"ref/prompt","name":"b__review"},"argument":{"name":"id","value":""}`, "sample"},
	} {
		w := modernToolRequest(t, h, "team/r", tc.method, tc.name, tc.extra, "alice")
		require.Equal(t, 200, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), tc.want)
	}
	require.NoError(t, p.ShutdownSessions(t.Context()))
	require.Equal(t, []string{
		"initialize", "notifications/initialized", "tools/list", "tools/call",
		"resources/list", "resources/templates/list", "resources/read", "prompts/list", "prompts/get", "completion/complete", "DELETE",
	}, peer.methods())
}

func TestAutoBoundSessionEnvoy(t *testing.T) {
	peer := bindingFixture(t, "tools")
	peer.start(t)
	route := &peer.config.MCPConfig.Routes[0]
	enableLegacyTools(route)
	route.AutoTranslation, route.ModernToLegacy = true, false
	route.DiscoveryProtocols["b"] = discoveryAuto
	p, h := modernToolGateway(t, peer.config, nil)
	w := modernToolRequest(t, h, "team/r", "tools/call", "b__run", "", "alice")
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "envoy-ok")
	require.NoError(t, p.ShutdownSessions(t.Context()))
	require.Equal(t, []string{"server/discover", "initialize", "notifications/initialized", "tools/call", "DELETE"}, peer.methods())
}
