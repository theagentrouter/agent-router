// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
)

type MCPSessionRef struct {
	Name string
	UID  types.UID
}

// MCPSessionContract records the dependencies attested by the deployer.
// Capacity must be enforced at the shared backend across replicas and
// restarts. Lifetime includes refresh, maximum delivery delay and clock skew.
type MCPSessionContract struct {
	// Base64 SHA-256 of the backend's TLS SubjectPublicKeyInfo. A Service
	// IP and DNS name alone can be reused by a replacement deployment.
	ServerSPKI        string    `json:"serverSPKI"`
	GatewayUID        types.UID `json:"gatewayUID"`
	GatewayGeneration int64     `json:"gatewayGeneration"`
	Route             string    `json:"route"`
	RouteUID          types.UID `json:"routeUID"`
	RouteGeneration   int64     `json:"routeGeneration"`
	Service           string    `json:"service"`
	ServiceUID        types.UID `json:"serviceUID"`
	ServiceVersion    string    `json:"serviceVersion"`
	SharedStore       bool      `json:"sharedStore"`
	EnforcedQuota     int       `json:"enforcedQuota"`
	TrustedLoopback   bool      `json:"trustedLoopback"`
	Domain            string    `json:"domain"`
	RemoteTTLMillis   int64     `json:"remoteTtlMillis"`
}

// MCPSessionDestination is consumed only while building xDS. Never put the
// Secret or endpoint in a filter config, client response or log.
type MCPSessionDestination struct {
	Route, Backend, Path, ServerName, ServerSPKI string
	Endpoint                                     netip.AddrPort
	Binding                                      filterapi.MCPSessionBinding
	// Only an explicitly approved stream may use the call identity for GET.
	AllowListen      bool
	routeUID         types.UID
	routeGeneration  int64
	requiredBackends int
	credentials      *corev1.Secret
}

func (d *MCPSessionDestination) TLSMaterial(cleanup bool) (ca, cert, key []byte) {
	data := d.credentials.Data
	if cleanup {
		return data["ca.crt"], data["cleanup.crt"], data["cleanup.key"]
	}
	return data["ca.crt"], data["tls.crt"], data["tls.key"]
}

func resolveSessionRefs(ctx context.Context, reader client.Reader, gw *gwapiv1.Gateway, refs []MCPSessionRef) ([]MCPSessionDestination, error) {
	if gw.UID == "" || gw.Generation < 1 || gw.DeletionTimestamp != nil {
		return nil, errors.New("inactive MCP session gateway")
	}
	var out []MCPSessionDestination
	seen := map[[2]string]bool{}
	for _, ref := range refs {
		d, err := resolveSessionDestination(ctx, reader, gw, ref)
		if err != nil {
			return nil, fmt.Errorf("invalid MCP session profile for %s: %w", client.ObjectKeyFromObject(gw), err)
		}
		k := [2]string{d.Route, d.Backend}
		if seen[k] {
			return nil, errors.New("duplicate MCP session destination")
		}
		seen[k] = true
		out = append(out, *d)
	}
	return completeSessionDestinations(out)
}

// Filter before computing the Gateway stamp so the filter and xDS publish
// the same set. Each destination names a verified, distinct route backend.
func completeSessionDestinations(destinations []MCPSessionDestination) ([]MCPSessionDestination, error) {
	type approval struct {
		uid        types.UID
		generation int64
		count      int
	}
	approved := make(map[string]approval)
	for i := range destinations {
		d := &destinations[i]
		a := approved[d.Route]
		if a.count > 0 && (a.uid != d.routeUID || a.generation != d.routeGeneration) {
			return nil, errors.New("MCP session route changed during resolution")
		}
		approved[d.Route] = approval{d.routeUID, d.routeGeneration, a.count + 1}
	}
	kept := destinations[:0]
	for i := range destinations {
		d := &destinations[i]
		if d.requiredBackends == 0 || approved[d.Route].count == d.requiredBackends {
			kept = append(kept, *d)
		}
	}
	clear(destinations[len(kept):])
	return kept, nil
}

func resolveSessionDestination(ctx context.Context, reader client.Reader, gw *gwapiv1.Gateway, ref MCPSessionRef) (*MCPSessionDestination, error) {
	var secret corev1.Secret
	key := client.ObjectKey{Namespace: gw.Namespace, Name: ref.Name}
	if err := reader.Get(ctx, key, &secret); err != nil {
		return nil, err
	}
	owner := metav1.GetControllerOf(&secret)
	if !validSessionUID(string(ref.UID)) || secret.UID != ref.UID || secret.DeletionTimestamp != nil ||
		secret.Immutable == nil || !*secret.Immutable || owner == nil || owner.APIVersion != "gateway.networking.k8s.io/v1" || owner.Kind != "Gateway" || owner.UID != gw.UID || owner.Name != gw.Name {
		return nil, errors.New("untrusted MCP session revision")
	}
	var c MCPSessionContract
	if json.Unmarshal(secret.Data["binding.json"], &c) != nil || c.GatewayUID != gw.UID || c.GatewayGeneration != gw.Generation ||
		!c.SharedStore || !c.TrustedLoopback || c.EnforcedQuota <= 0 || c.RemoteTTLMillis <= 0 ||
		c.RemoteTTLMillis > int64((1<<63-1)/time.Millisecond) || strings.TrimSpace(c.Domain) == "" || c.Domain != strings.TrimSpace(c.Domain) || len(c.Domain) > 512 {
		return nil, errors.New("missing MCP session guarantees")
	}
	pin, err := base64.StdEncoding.DecodeString(c.ServerSPKI)
	if err != nil || len(pin) != sha256.Size || base64.StdEncoding.EncodeToString(pin) != c.ServerSPKI {
		return nil, errors.New("invalid MCP session backend identity")
	}
	var route aigv1b1.MCPRoute
	key.Name = c.Route
	if err = reader.Get(ctx, key, &route); err != nil {
		return nil, err
	}
	if route.UID == "" || route.UID != c.RouteUID || route.Generation < 1 || route.Generation != c.RouteGeneration || route.DeletionTimestamp != nil {
		return nil, errors.New("stale MCP session route")
	}
	parent := false
	for _, r := range route.Spec.ParentRefs {
		if string(r.Name) == gw.Name && (r.Namespace == nil || string(*r.Namespace) == gw.Namespace) &&
			(r.Kind == nil || *r.Kind == "Gateway") && (r.Group == nil || *r.Group == "gateway.networking.k8s.io") {
			parent = true
		}
	}
	if !parent {
		return nil, errors.New("foreign MCP session route")
	}
	var service corev1.Service
	key.Name = c.Service
	if err = reader.Get(ctx, key, &service); err != nil {
		return nil, err
	}
	ip, err := netip.ParseAddr(service.Spec.ClusterIP)
	if err != nil || ip.IsUnspecified() || ip.IsMulticast() || service.Spec.Type == corev1.ServiceTypeExternalName ||
		service.UID == "" || service.UID != c.ServiceUID || service.ResourceVersion == "" || service.ResourceVersion != c.ServiceVersion || service.DeletionTimestamp != nil {
		return nil, errors.New("stale MCP session service")
	}
	d := &MCPSessionDestination{
		Route: NamespacedNameKey(route.Namespace, route.Name), Backend: service.Name, Path: "/mcp", ServerSPKI: c.ServerSPKI,
		ServerName: service.Name + "." + service.Namespace + ".svc", credentials: &secret, routeUID: route.UID, routeGeneration: route.Generation,
		Binding: filterapi.MCPSessionBinding{Version: 1, Revision: string(ref.UID), Domain: c.Domain, RemoteTTLMillis: c.RemoteTTLMillis},
	}
	switch route.Spec.ProtocolTranslation {
	case aigv1b1.MCPProtocolTranslationAuto, aigv1b1.MCPProtocolTranslationModernToLegacy:
		d.requiredBackends = len(route.Spec.BackendRefs)
		d.AllowListen = route.Spec.ProtocolTranslation == aigv1b1.MCPProtocolTranslationModernToLegacy &&
			route.Spec.TranslationSubscriptions && route.Spec.SecurityPolicy != nil && route.Spec.SecurityPolicy.OAuth != nil
	}
	for i := range route.Spec.BackendRefs {
		b := &route.Spec.BackendRefs[i]
		if string(b.Name) != service.Name {
			continue
		}
		if d.Endpoint.IsValid() || b.Port == nil || *b.Port <= 0 || *b.Port > 65535 || b.SecurityPolicy != nil ||
			(b.Group != nil && *b.Group != "") || (b.Kind != nil && *b.Kind != "Service") || (b.Namespace != nil && string(*b.Namespace) != gw.Namespace) {
			return nil, errors.New("unsupported MCP session backend")
		}
		for _, port := range service.Spec.Ports {
			if port.Port == *b.Port && port.Protocol == corev1.ProtocolTCP {
				d.Endpoint = netip.AddrPortFrom(ip, uint16(*b.Port))
			}
		}
		if b.Path != nil {
			d.Path = *b.Path
		}
	}
	if !d.Endpoint.IsValid() || !strings.HasPrefix(d.Path, "/") || strings.ContainsAny(d.Path, "?#\\\r\n") {
		return nil, errors.New("invalid MCP session endpoint")
	}
	ca, cert, privateKey := d.TLSMaterial(false)
	_, cleanupCert, cleanupKey := d.TLSMaterial(true)
	call, err := tls.X509KeyPair(cert, privateKey)
	cleanup, cleanupErr := tls.X509KeyPair(cleanupCert, cleanupKey)
	if err != nil || cleanupErr != nil || call.Leaf == nil || cleanup.Leaf == nil || !x509.NewCertPool().AppendCertsFromPEM(ca) ||
		bytes.Equal(call.Leaf.RawSubjectPublicKeyInfo, cleanup.Leaf.RawSubjectPublicKeyInfo) {
		return nil, errors.New("MCP sessions require independent TLS credentials")
	}
	return d, nil
}

// ApplySessionDestinations projects only non-secret fields into the proxy configuration.
func ApplySessionDestinations(config *filterapi.MCPConfig, routes []aigv1b1.MCPRoute, destinations []MCPSessionDestination) error {
	for i := range destinations {
		d := &destinations[i]
		found := false
		for j := range routes {
			r := &routes[j]
			if r.UID == d.routeUID && r.Generation == d.routeGeneration && r.DeletionTimestamp == nil && NamespacedNameKey(r.Namespace, r.Name) == d.Route {
				found = true
			}
		}
		if !found {
			return errors.New("MCP session route changed during reconciliation")
		}
		found = false
		for j := range config.Routes {
			r := &config.Routes[j]
			if r.Name != d.Route {
				continue
			}
			if r.SessionBindings == nil {
				r.SessionBindings = make(map[string]filterapi.MCPSessionBinding)
			}
			// Only a modern client needs a dedicated GET to a legacy backend.
			if (r.ModernToLegacyUnavailable || r.ModernToLegacy) && r.TranslationSubscriptions && !d.AllowListen {
				return errors.New("missing MCP subscription approval")
			}
			r.SessionBindings[d.Backend] = d.Binding
			found = true
		}
		if !found {
			return errors.New("missing MCP session route")
		}
	}
	return nil
}

// enableBoundTranslations runs after projection, including on withdrawal.
// Publish an unavailable route without any old or partial session targets
// so the proxy can retire its previous generation while serving other routes.
func enableBoundTranslations(config *filterapi.MCPConfig) {
	for i := range config.Routes {
		r := &config.Routes[i]
		if !r.ModernToLegacyUnavailable && !r.AutoTranslation {
			continue
		}
		ready := len(r.Backends) > 0 && len(r.Backends) == len(r.SessionBindings)
		for _, b := range r.Backends {
			if _, ok := r.SessionBindings[b.Name]; !ok {
				ready = false
				break
			}
		}
		if !ready {
			r.SessionBindings = nil
			continue
		}
		if r.AutoTranslation {
			// An approval permits fallback. It does not select the backend era.
			continue
		}
		r.ModernToLegacyUnavailable = false
		r.ModernToLegacy = true
	}
}
