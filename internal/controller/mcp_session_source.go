// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	approvalType = "aigateway.envoyproxy.io/mcp-session-approvals"
	// Envoy Gateway only includes gateway.envoyproxy.io/ annotations in
	// listener metadata. Other prefixes disappear before xDS deduplication.
	sessionStamp     = "gateway.envoyproxy.io/aigateway-mcp-session-revisions"
	sessionRetry     = "gateway.envoyproxy.io/aigateway-mcp-session-retry"
	sessionWithdrawn = "withdrawn"
	profileRefresh   = 30 * time.Second
	maxSessionRefs   = 256
)

// MCPSessionSources is fixed at startup. Only operators who can update a
// pinned approval Secret can select immutable Gateway-local revisions.
type MCPSessionSources map[client.ObjectKey]*approvalSource

type approvalSource struct {
	key client.ObjectKey
	uid types.UID

	// A projection can fail independently after a successful stamp. Coalesce
	// those failures without retaining credentials or a previous snapshot.
	retryBundle atomic.Bool
	retryXDS    atomic.Bool
}

// ParseMCPSessionSources parses gateway-ns/gateway=admin-ns/approvals@uid.
// Nil is the disabled state. Never infer authority from a Gateway annotation.
func ParseMCPSessionSources(values, namespaces []string) (MCPSessionSources, error) {
	if len(values) == 0 {
		return nil, nil
	}
	parseKey := func(raw string) (client.ObjectKey, bool) {
		ns, name, ok := strings.Cut(raw, "/")
		return client.ObjectKey{Namespace: ns, Name: name}, ok &&
			len(validation.IsDNS1123Label(ns)) == 0 && len(validation.IsDNS1123Subdomain(name)) == 0 &&
			(len(namespaces) == 0 || slices.Contains(namespaces, ns))
	}
	sources := make(MCPSessionSources)
	for _, value := range values {
		raw, ref, _ := strings.Cut(value, "=")
		gateway, valid := parseKey(raw)
		name, uid, _ := strings.Cut(ref, "@")
		key, scoped := parseKey(name)
		if !valid || !scoped || !validSessionUID(uid) {
			return nil, errors.New("invalid or out-of-scope mcpSessionProfile, expected gateway-ns/gateway=admin-ns/approvals@uid")
		}
		if _, exists := sources[gateway]; exists {
			return nil, fmt.Errorf("duplicate mcpSessionProfile for %s", gateway)
		}
		sources[gateway] = &approvalSource{key: key, uid: types.UID(uid)}
	}
	return sources, nil
}

func validSessionUID(raw string) bool {
	id, err := uuid.Parse(raw)
	return err == nil && id.Version() == 4 && id.Variant() == uuid.RFC4122 && id.String() == raw
}

func approvedRefs(s *corev1.Secret, uid types.UID, gateway client.ObjectKey) ([]MCPSessionRef, error) {
	raw, ok := s.Data["revisions"]
	if !ok || len(s.Data) != 2 || s.UID != uid || s.Type != approvalType || s.DeletionTimestamp != nil ||
		string(s.Data["gateway"]) != gateway.String() || len(raw) > 80*1024 {
		return nil, errors.New("invalid MCP session approval")
	}
	seenNames := map[string]bool{}
	seenUIDs := map[string]bool{}
	var refs []MCPSessionRef
	for line := range strings.SplitSeq(string(raw), "\n") {
		if line == "" {
			continue
		}
		name, id, _ := strings.Cut(line, "@")
		if len(refs) == maxSessionRefs || len(validation.IsDNS1123Subdomain(name)) != 0 ||
			!validSessionUID(id) || seenNames[name] || seenUIDs[id] {
			return nil, errors.New("invalid or duplicate MCP session revision")
		}
		seenNames[name], seenUIDs[id] = true, true
		refs = append(refs, MCPSessionRef{Name: name, UID: types.UID(id)})
	}
	return refs, nil
}

// Reload the approval and its dependencies through the API reader for each
// projection. This never installs a cluster-wide Secret informer.
func (src *approvalSource) load(ctx context.Context, reader client.Reader, gw *gwapiv1.Gateway) ([]MCPSessionDestination, error) {
	var approval corev1.Secret
	if err := reader.Get(ctx, src.key, &approval); err != nil {
		return nil, err
	}
	refs, err := approvedRefs(&approval, src.uid, client.ObjectKeyFromObject(gw))
	if err != nil {
		return nil, err
	}
	destinations, err := resolveSessionRefs(ctx, reader, gw, refs)
	if err != nil || len(destinations) == 0 {
		return nil, err
	}
	// A long walk must not publish a revision withdrawn mid-read.
	var current corev1.Secret
	if err = reader.Get(ctx, src.key, &current); err != nil {
		return nil, err
	}
	if current.UID != src.uid || current.ResourceVersion != approval.ResourceVersion || current.DeletionTimestamp != nil {
		return nil, errors.New("MCP session approval changed during resolution")
	}
	return destinations, nil
}

func revisionStamp(destinations []MCPSessionDestination) string {
	if len(destinations) == 0 {
		return sessionWithdrawn
	}
	ids := make([]string, len(destinations))
	for i := range destinations {
		ids[i] = destinations[i].Binding.Revision
	}
	slices.Sort(ids)
	hash := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return hex.EncodeToString(hash[:])
}

// Resolve only publishes approved revisions after the Gateway update that
// triggers xDS translation. The stamp alone never grants access.
func (sources MCPSessionSources) Resolve(ctx context.Context, reader client.Reader, gateway client.ObjectKey) ([]MCPSessionDestination, error) {
	src, ok := sources[gateway]
	if !ok {
		return nil, nil
	}
	if reader == nil {
		return nil, errors.New("MCP session profiles require an API reader")
	}
	var gw gwapiv1.Gateway
	if err := reader.Get(ctx, gateway, &gw); err != nil {
		return nil, err
	}
	destinations, err := src.load(ctx, reader, &gw)
	if err != nil || gw.Annotations[sessionStamp] != revisionStamp(destinations) {
		return nil, err
	}
	return destinations, nil
}

// registerMCPSessionRefresh polls only explicitly enrolled Gateways. A
// Gateway metadata patch wakes Envoy Gateway. Our Gateway reconciler filters
// metadata-only changes, so separately enqueue the filter configuration.
func registerMCPSessionRefresh(mgr ctrl.Manager, sources MCPSessionSources, events chan<- event.GenericEvent, log logr.Logger, interval time.Duration) error {
	if len(sources) == 0 {
		return nil
	}
	if err := mgr.Add(&sessionTranslationRetries{sources, mgr.GetAPIReader(), mgr.GetClient(), interval, log}); err != nil {
		return err
	}
	enrolled := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		_, ok := sources[client.ObjectKeyFromObject(obj)]
		return ok
	})
	refresh := reconcile.Func(func(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
		return sources.refresh(ctx, mgr.GetAPIReader(), mgr.GetClient(), req.NamespacedName, events, log, interval)
	})
	return ctrl.NewControllerManagedBy(mgr).Named("mcp-session-profiles").
		For(&gwapiv1.Gateway{}).WithEventFilter(enrolled).Complete(refresh)
}

func (sources MCPSessionSources) refresh(ctx context.Context, reader client.Reader, writer client.Writer,
	key client.ObjectKey, events chan<- event.GenericEvent, log logr.Logger, interval time.Duration,
) (ctrl.Result, error) {
	src, ok := sources[key]
	if !ok {
		return ctrl.Result{}, nil
	}
	var gw gwapiv1.Gateway
	if err := reader.Get(ctx, key, &gw); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if gw.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	destinations, err := src.load(ctx, reader, &gw)
	if err != nil {
		log.Error(err, "Withdrawing unavailable MCP session revisions", "gateway", key)
		destinations = nil
	}
	next := ctrl.Result{RequeueAfter: interval}
	desired := revisionStamp(destinations)
	changed := gw.Annotations[sessionStamp] != desired
	if changed {
		patch := client.MergeFromWithOptions(gw.DeepCopy(), client.MergeFromWithOptimisticLock{})
		if gw.Annotations == nil {
			gw.Annotations = make(map[string]string)
		}
		gw.Annotations[sessionStamp] = desired
		delete(gw.Annotations, sessionRetry)
		if err := writer.Patch(ctx, &gw, patch); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("Updated MCP session revisions", "gateway", key, "count", len(destinations), "stamp", desired)
	}
	retry := src.retryBundle.Swap(false)
	if !changed && (!retry || len(destinations) == 0) {
		return next, nil
	}
	select {
	case events <- event.GenericEvent{Object: &gw}:
		return next, nil
	case <-ctx.Done():
		return ctrl.Result{}, ctx.Err()
	}
}

// ResolveForTranslation schedules a fresh extension call if this snapshot
// cannot include an enrolled Gateway's credentials. A normal withdrawal
// is filtered out by the retry worker using the latest Gateway state.
func (sources MCPSessionSources) ResolveForTranslation(ctx context.Context, reader client.Reader, key client.ObjectKey) ([]MCPSessionDestination, error) {
	destinations, err := sources.Resolve(ctx, reader, key)
	if src := sources[key]; src != nil && len(destinations) == 0 {
		src.retryXDS.Store(true)
	}
	return destinations, err
}

// Extension calls can reach a replica that does not hold the controller
// lease. Every replica can request retranslation, but only the leader owns
// the approval stamp. A retry never approves or restores any revision.
type sessionTranslationRetries struct {
	sources  MCPSessionSources
	reader   client.Reader
	writer   client.Writer
	interval time.Duration
	log      logr.Logger
}

func (*sessionTranslationRetries) NeedLeaderElection() bool { return false }

func (r *sessionTranslationRetries) Start(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	// Recover a lost retry if a replica restarted during withdrawal.
	for _, src := range r.sources {
		src.retryXDS.Store(true)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.retry(ctx)
		}
	}
}

func (r *sessionTranslationRetries) retry(ctx context.Context) {
	for key, src := range r.sources {
		if !src.retryXDS.Swap(false) {
			continue
		}
		if err := r.signal(ctx, key); err != nil {
			src.retryXDS.Store(true)
			r.log.Error(err, "Failed to request MCP session retranslation", "gateway", key)
		}
	}
}

func (r *sessionTranslationRetries) signal(ctx context.Context, key client.ObjectKey) error {
	var gw gwapiv1.Gateway
	if err := r.reader.Get(ctx, key, &gw); err != nil {
		return client.IgnoreNotFound(err)
	}
	stamp := gw.Annotations[sessionStamp]
	if gw.DeletionTimestamp != nil || stamp == "" || stamp == sessionWithdrawn {
		return nil
	}
	// A concurrent withdrawal wins. The next tick reads the Gateway again.
	patch := client.MergeFromWithOptions(gw.DeepCopy(), client.MergeFromWithOptimisticLock{})
	gw.Annotations[sessionRetry] = uuid.NewString()
	return r.writer.Patch(ctx, &gw, patch)
}
