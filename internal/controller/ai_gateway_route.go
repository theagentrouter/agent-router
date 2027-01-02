// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json" //nolint: depguard // byte-stable hashing; sonic does not guarantee stable field order.
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwapiv1a2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	aigv1a1 "github.com/envoyproxy/ai-gateway/api/v1alpha1"
	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
	"github.com/envoyproxy/ai-gateway/internal/ratelimit/translator"
)

const (
	managedByLabel = "app.kubernetes.io/managed-by"
	// managedByValue is the value stamped on the managedByLabel of resources created by this operator.
	managedByValue                      = "envoy-ai-gateway"
	hostRewriteHTTPFilterName           = "ai-eg-host-rewrite"
	routeNotFoundResponseHTTPFilterName = "ai-eg-route-not-found-response"
	aigatewayUUIDAnnotationKey          = "aigateway.envoyproxy.io/uuid"
	egAnnotationPrefix                  = "gateway.envoyproxy.io/"
	// backendPriorityHTTPFilterNamePrefix is the name prefix of the HTTPRouteFilters that carry
	// spec.backendPriority. One such filter exists per distinct priority value in a namespace, shared by
	// every AIGatewayRoute in that namespace, and named "<prefix><priority>".
	backendPriorityHTTPFilterNamePrefix = "ai-eg-backend-priority-"
	// backendPriorityHTTPFilterLabelKey is set on the shared backendPriority HTTPRouteFilters. Its value
	// is the priority.
	backendPriorityHTTPFilterLabelKey = "aigateway.envoyproxy.io/backend-priority"
	// legacyHTTPRouteBackendRefPriorityAnnotationKey is the annotation that older versions stamped on the
	// generated HTTPRoute to force Envoy Gateway to re-translate on a priority-only change, while the
	// extension server applied the priority. Priority is now part of the HTTPRoute spec via backendPriority
	// HTTPRouteFilters, so the annotation is removed from existing HTTPRoutes on reconcile.
	legacyHTTPRouteBackendRefPriorityAnnotationKey     = egAnnotationPrefix + "backend-ref-priority"
	httpRouteAnnotationForAIGatewayGeneratedIndication = egAnnotationPrefix + internalapi.AIGatewayGeneratedHTTPRouteAnnotation
	// httpRouteQuotaPolicyHashAnnotationKey hashes the route's model bindings and the QuotaPolicies
	// attached to its AIServiceBackends. QuotaPolicy is an AI Gateway CRD that Envoy Gateway
	// does not watch, so a QuotaPolicy change would otherwise regenerate a byte-identical HTTPRoute
	// (a no-op update) and never force Envoy Gateway to re-translate. Stamping the hash makes the
	// HTTPRoute genuinely change on a QuotaPolicy update, which triggers Envoy Gateway to re-translate
	// and re-run the extension server's PostTranslateModify hook (which injects the quota rate limit
	// filter, cluster, and per-route descriptors). Mirrors stampGatewayConfigHash in gateway.go.
	httpRouteQuotaPolicyHashAnnotationKey = egAnnotationPrefix + "quota-policy-hash"
	egOwningGatewayNameLabel              = egAnnotationPrefix + "owning-gateway-name"
	egOwningGatewayNamespaceLabel         = egAnnotationPrefix + "owning-gateway-namespace"
	// apiKeyInSecret is the key to store OpenAI API key.
	apiKeyInSecret = "apiKey"
	// GatewayConfigAnnotationKey is the annotation key used on Gateway objects to reference a GatewayConfig.
	// The value should be the name of the GatewayConfig resource in the same namespace as the Gateway.
	GatewayConfigAnnotationKey = "aigateway.envoyproxy.io/gateway-config"
)

// AIGatewayRouteController implements [reconcile.TypedReconciler].
//
// This handles the AIGatewayRoute resource and creates the necessary resources for the external process.
//
// Exported for testing purposes.
type AIGatewayRouteController struct {
	client client.Client
	kube   kubernetes.Interface
	logger logr.Logger
	// gatewayEventChan is a channel to send events to the gateway controller.
	gatewayEventChan chan event.GenericEvent
	// rootPrefix is the prefix for the root path of the AI Gateway.
	rootPrefix string
	// referenceGrantValidator validates cross-namespace references using ReferenceGrant.
	referenceGrantValidator *referenceGrantValidator
}

// NewAIGatewayRouteController creates a new reconcile.TypedReconciler[reconcile.Request] for the AIGatewayRoute resource.
func NewAIGatewayRouteController(
	client client.Client, kube kubernetes.Interface, logger logr.Logger,
	gatewayEventChan chan event.GenericEvent,
	rootPrefix string,
) *AIGatewayRouteController {
	return &AIGatewayRouteController{
		client:                  client,
		kube:                    kube,
		logger:                  logger,
		gatewayEventChan:        gatewayEventChan,
		rootPrefix:              rootPrefix,
		referenceGrantValidator: newReferenceGrantValidator(client),
	}
}

// Reconcile implements [reconcile.TypedReconciler].
func (c *AIGatewayRouteController) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	c.logger.Info("Reconciling AIGatewayRoute", "namespace", req.Namespace, "name", req.Name)

	var aiGatewayRoute aigv1b1.AIGatewayRoute
	if err := c.client.Get(ctx, req.NamespacedName, &aiGatewayRoute); err != nil {
		if client.IgnoreNotFound(err) == nil {
			c.logger.Info("Deleting AIGatewayRoute",
				"namespace", req.Namespace, "name", req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if err := c.syncAIGatewayRoute(ctx, &aiGatewayRoute); err != nil {
		c.logger.Error(err, "failed to sync AIGatewayRoute")
		c.updateAIGatewayRouteStatus(ctx, &aiGatewayRoute, aigv1b1.ConditionTypeNotAccepted, err.Error())
		return ctrl.Result{}, err
	}
	c.updateAIGatewayRouteStatus(ctx, &aiGatewayRoute, aigv1b1.ConditionTypeAccepted, "AI Gateway Route reconciled successfully")
	return reconcile.Result{}, nil
}

func getHostRewriteFilterName(baseName string) string {
	return fmt.Sprintf("%s-%s", hostRewriteHTTPFilterName, baseName)
}

func getRouteNotFoundFilterName(baseName string) string {
	return fmt.Sprintf("%s-%s", routeNotFoundResponseHTTPFilterName, baseName)
}

// getBackendPriorityFilterName returns the name of the shared HTTPRouteFilter that sets the given
// backendPriority.
func getBackendPriorityFilterName(priority int32) string {
	return backendPriorityHTTPFilterNamePrefix + strconv.Itoa(int(priority))
}

// backendPriorityFilterRef returns the backendRef filter that references the shared backendPriority
// HTTPRouteFilter for the given priority.
func backendPriorityFilterRef(priority int32) gwapiv1.HTTPRouteFilter {
	return gwapiv1.HTTPRouteFilter{
		Type: gwapiv1.HTTPRouteFilterExtensionRef,
		ExtensionRef: &gwapiv1.LocalObjectReference{
			Group: gwapiv1.Group(egv1a1.GroupVersion.Group),
			Kind:  gwapiv1.Kind(egv1a1.KindHTTPRouteFilter),
			Name:  gwapiv1.ObjectName(getBackendPriorityFilterName(priority)),
		},
	}
}

// generateBackendPriorityHTTPRouteFilter returns the shared HTTPRouteFilter that sets the given
// backendPriority in the given namespace.
//
// The filter is not owned by any AIGatewayRoute since it is shared by every AIGatewayRoute in the namespace
// that uses the same priority; it is tagged with the managed-by label instead, so that it can be told apart
// from a user-provided HTTPRouteFilter that happens to have the same name.
func generateBackendPriorityHTTPRouteFilter(namespace string, priority int32) *egv1a1.HTTPRouteFilter {
	return &egv1a1.HTTPRouteFilter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      getBackendPriorityFilterName(priority),
			Namespace: namespace,
			Labels: map[string]string{
				managedByLabel:                    managedByValue,
				backendPriorityHTTPFilterLabelKey: strconv.Itoa(int(priority)),
			},
		},
		Spec: egv1a1.HTTPRouteFilterSpec{BackendPriority: ptr.To(priority)},
	}
}

func backendPriorityFromFilterName(name string) (int32, bool) {
	v, ok := strings.CutPrefix(name, backendPriorityHTTPFilterNamePrefix)
	if !ok {
		return 0, false
	}
	p, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return 0, false
	}
	return int32(p), true
}

// HTTPBackendRefPriority returns the backendPriority that the given generated HTTPRoute backendRef sets
// through its backendPriority HTTPRouteFilter, which Envoy Gateway applies to the backendRef's endpoints,
// and 0 when it sets none. It is exported for the extension server.
func HTTPBackendRefPriority(ref *gwapiv1.HTTPBackendRef) uint32 {
	for _, f := range ref.Filters {
		if f.ExtensionRef == nil || string(f.ExtensionRef.Kind) != egv1a1.KindHTTPRouteFilter {
			continue
		}
		if p, ok := backendPriorityFromFilterName(string(f.ExtensionRef.Name)); ok && p >= 0 {
			return uint32(p)
		}
	}
	return 0
}

// referencedBackendPriorities returns the backendPriority values referenced by the backendRef filters of
// the given HTTPRoute, in ascending order.
func referencedBackendPriorities(httpRoute *gwapiv1.HTTPRoute) []int32 {
	priorities := sets.New[int32]()
	for i := range httpRoute.Spec.Rules {
		for j := range httpRoute.Spec.Rules[i].BackendRefs {
			for _, f := range httpRoute.Spec.Rules[i].BackendRefs[j].Filters {
				if f.ExtensionRef == nil || string(f.ExtensionRef.Kind) != egv1a1.KindHTTPRouteFilter {
					continue
				}
				if p, ok := backendPriorityFromFilterName(string(f.ExtensionRef.Name)); ok {
					priorities.Insert(p)
				}
			}
		}
	}
	return sets.List(priorities)
}

// ensureBackendPriorityHTTPRouteFilters creates the shared backendPriority HTTPRouteFilters referenced by
// the given HTTPRoute if they do not exist yet, and restores a managed one whose spec was edited out of band.
// This must run before the HTTPRoute is written so that Envoy Gateway never sees a reference to a missing
// filter, which would invalidate the backendRef.
func (c *AIGatewayRouteController) ensureBackendPriorityHTTPRouteFilters(ctx context.Context, httpRoute *gwapiv1.HTTPRoute) error {
	for _, priority := range referencedBackendPriorities(httpRoute) {
		base := generateBackendPriorityHTTPRouteFilter(httpRoute.Namespace, priority)
		var f egv1a1.HTTPRouteFilter
		err := c.client.Get(ctx, client.ObjectKey{Name: base.Name, Namespace: base.Namespace}, &f)
		switch {
		case err == nil:
			if !isManagedBackendPriorityFilter(&f) {
				return fmt.Errorf("HTTPRouteFilter %s/%s exists but is not managed by the AI Gateway controller",
					base.Namespace, base.Name)
			}
			if !equality.Semantic.DeepEqual(f.Spec, base.Spec) ||
				f.Labels[backendPriorityHTTPFilterLabelKey] != base.Labels[backendPriorityHTTPFilterLabelKey] {
				// Every AIGatewayRoute using this priority shares the filter, so an edit changes their failover order.
				f.Spec = base.Spec
				f.Labels[backendPriorityHTTPFilterLabelKey] = base.Labels[backendPriorityHTTPFilterLabelKey]
				if err = c.client.Update(ctx, &f); err != nil {
					return fmt.Errorf("failed to restore HTTPRouteFilter %s: %w", base.Name, err)
				}
				c.logger.Info("Restored HTTPRouteFilter edited out of band", "name", base.Name, "namespace", base.Namespace)
			}
		case apierrors.IsNotFound(err):
			if err = c.client.Create(ctx, base); err != nil && !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("failed to create HTTPRouteFilter %s: %w", base.Name, err)
			}
			c.logger.Info("Created HTTPRouteFilter", "name", base.Name, "namespace", base.Namespace)
		default:
			return fmt.Errorf("failed to get HTTPRouteFilter %s: %w", base.Name, err)
		}
	}
	return nil
}

// backendPriorityFilterChangedPredicate passes deletions and updates of the shared backendPriority
// HTTPRouteFilters, which need the AIGatewayRoutes using them to recreate or restore them.
func backendPriorityFilterChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			// Also pass an update that dropped the managed labels, so that the reconcile reports the filter.
			return isManagedBackendPriorityFilter(e.ObjectOld) || isManagedBackendPriorityFilter(e.ObjectNew)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(e event.DeleteEvent) bool { return isManagedBackendPriorityFilter(e.Object) },
	}
}

// isManagedBackendPriorityFilter reports whether obj is a shared backendPriority HTTPRouteFilter created by
// the controller, as opposed to a user-provided one that happens to share the name.
func isManagedBackendPriorityFilter(obj client.Object) bool {
	labels := obj.GetLabels()
	_, ok := labels[backendPriorityHTTPFilterLabelKey]
	return ok && labels[managedByLabel] == managedByValue
}

// backendPriorityFilterToAIGatewayRoutes maps a deleted or edited shared backendPriority HTTPRouteFilter to
// the AIGatewayRoutes in its namespace that use its priority, so that they recreate or restore it.
func (c *AIGatewayRouteController) backendPriorityFilterToAIGatewayRoutes(ctx context.Context, obj client.Object) []reconcile.Request {
	priority, ok := backendPriorityFromFilterName(obj.GetName())
	if !ok {
		return nil
	}
	routes, err := c.aiGatewayRoutesUsingBackendPriority(ctx, obj.GetNamespace(), strconv.Itoa(int(priority)))
	if err != nil {
		c.logger.Error(err, "failed to list AIGatewayRoutes using backend priority",
			"namespace", obj.GetNamespace(), "name", obj.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(routes))
	for i := range routes {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&routes[i])})
	}
	return reqs
}

// aiGatewayRoutesUsingBackendPriority returns the AIGatewayRoutes in the namespace, other than those being
// deleted, that have a backendRef with the given priority.
//
// This reads the AIGatewayRoutes rather than the generated HTTPRoutes on purpose. An AIGatewayRoute is in
// the informer cache before it is reconciled, so by the time its reconcile has checked that a filter exists
// (or created it), any later lookup here sees it. The HTTPRoute that reconcile writes, in contrast, may not
// have reached the cache yet, and relying on it could delete a filter that has just started being used.
func (c *AIGatewayRouteController) aiGatewayRoutesUsingBackendPriority(ctx context.Context, namespace, priority string) ([]aigv1b1.AIGatewayRoute, error) {
	var list aigv1b1.AIGatewayRouteList
	if err := c.client.List(ctx, &list, client.InNamespace(namespace),
		client.MatchingFields{k8sClientIndexAIGatewayRouteToBackendPriority: priority}); err != nil {
		return nil, err
	}
	routes := list.Items[:0]
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp.IsZero() {
			routes = append(routes, list.Items[i])
		}
	}
	return routes, nil
}

// deleteUnusedBackendPriorityHTTPRouteFilters deletes the shared backendPriority HTTPRouteFilters in the
// namespace whose priority no AIGatewayRoute uses any more.
func (c *AIGatewayRouteController) deleteUnusedBackendPriorityHTTPRouteFilters(ctx context.Context, namespace string) error {
	var filters egv1a1.HTTPRouteFilterList
	if err := c.client.List(ctx, &filters, client.InNamespace(namespace),
		client.MatchingLabels{managedByLabel: managedByValue}, client.HasLabels{backendPriorityHTTPFilterLabelKey}); err != nil {
		return fmt.Errorf("failed to list backendPriority HTTPRouteFilters: %w", err)
	}
	for i := range filters.Items {
		f := &filters.Items[i]
		priority, ok := backendPriorityFromFilterName(f.Name)
		if !ok {
			continue
		}
		routes, err := c.aiGatewayRoutesUsingBackendPriority(ctx, namespace, strconv.Itoa(int(priority)))
		if err != nil {
			return fmt.Errorf("failed to list AIGatewayRoutes using HTTPRouteFilter %s: %w", f.Name, err)
		}
		if len(routes) > 0 {
			continue
		}
		if err = c.client.Delete(ctx, f); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to delete HTTPRouteFilter %s: %w", f.Name, err)
		}
		if err == nil {
			c.logger.Info("Deleted unused HTTPRouteFilter", "name", f.Name, "namespace", namespace)
		}
	}
	return nil
}

// backendFallbackChangedPredicate passes the Envoy Gateway Backend events that can change whether
// keepRuleOutOfMergeBackends attaches a filter: a Backend created or deleted, or its
// spec.fallback changed.
func backendFallbackChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return isFallbackBackendObject(e.ObjectOld) != isFallbackBackendObject(e.ObjectNew)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
	}
}

func isFallbackBackendObject(obj client.Object) bool {
	backend, ok := obj.(*egv1a1.Backend)
	return ok && ptr.Deref(backend.Spec.Fallback, false)
}

// backendToAIGatewayRoutes maps an Envoy Gateway Backend to the AIGatewayRoutes that reference it through
// an AIServiceBackend and have a rule with more than one backendRef, the only ones that can be kept out of
// MergeBackends.
func (c *AIGatewayRouteController) backendToAIGatewayRoutes(ctx context.Context, obj client.Object) []reconcile.Request {
	var aiServiceBackends aigv1b1.AIServiceBackendList
	if err := c.client.List(ctx, &aiServiceBackends, client.MatchingFields{
		k8sClientIndexEnvoyGatewayBackendToReferencingAIServiceBackend: namespacedNameIndexKey(obj.GetName(), obj.GetNamespace()),
	}); err != nil {
		c.logger.Error(err, "failed to list AIServiceBackends referencing Backend",
			"namespace", obj.GetNamespace(), "name", obj.GetName())
		return nil
	}
	seen := make(map[client.ObjectKey]struct{})
	var reqs []reconcile.Request
	for i := range aiServiceBackends.Items {
		asb := &aiServiceBackends.Items[i]
		var routes aigv1b1.AIGatewayRouteList
		if err := c.client.List(ctx, &routes, client.MatchingFields{
			k8sClientIndexBackendToReferencingAIGatewayRoute: namespacedNameIndexKey(asb.Name, asb.Namespace),
		}); err != nil {
			c.logger.Error(err, "failed to list AIGatewayRoutes referencing AIServiceBackend",
				"namespace", asb.Namespace, "name", asb.Name)
			continue
		}
		for j := range routes.Items {
			route := &routes.Items[j]
			key := client.ObjectKeyFromObject(route)
			if _, ok := seen[key]; ok || !hasRuleWithSeveralBackendRefs(route) {
				continue
			}
			seen[key] = struct{}{}
			reqs = append(reqs, reconcile.Request{NamespacedName: key})
		}
	}
	return reqs
}

// hasRuleWithSeveralBackendRefs reports whether a rule of the AIGatewayRoute has more than one backendRef
// other than InferencePools.
func hasRuleWithSeveralBackendRefs(route *aigv1b1.AIGatewayRoute) bool {
	for _, rule := range route.Spec.Rules {
		var n int
		for i := range rule.BackendRefs {
			if !rule.BackendRefs[i].IsInferencePool() {
				n++
			}
		}
		if n > 1 {
			return true
		}
	}
	return false
}

// keepRuleOutOfMergeBackends attaches a priority 0 backendPriority filter to every Envoy Gateway Backend
// backendRef without a filter, so that Envoy Gateway keeps the rule out of MergeBackends and gives it its
// own clusters, as without MergeBackends. This is done for a rule with two or more Backend backendRefs when:
//
//   - two reference the same Backend and port: they would share one merged cluster, and the upstream
//     external processor could not tell which one was picked.
//   - one references an AIServiceBackend targeted by a QuotaPolicy: quota failover relies on the
//     host_allowlist policy, which only picks another host of the same cluster.
//
// Only Backend refs get the filter: other refs, such as InferencePools, are never merged, and the priority
// index (aiGatewayRouteToBackendPriorityIndexFunc) does not count them.
//
// No filter is attached to a rule that references a fallback Backend: Envoy Gateway already keeps it out of
// merging, and priority 0 would override the fallback's lower priority. So the filter does not change
// routing when MergeBackends is off. Changes to Backends (backendToAIGatewayRoutes) and QuotaPolicies
// re-run this.
func (c *AIGatewayRouteController) keepRuleOutOfMergeBackends(ctx context.Context, backendRefs []gwapiv1.HTTPBackendRef, routeNamespace string, hasQuotaBackend bool) error {
	if !ruleNeedsOwnCluster(backendRefs, routeNamespace, hasQuotaBackend) {
		return nil
	}
	for i := range backendRefs {
		fallback, err := c.isFallbackBackend(ctx, &backendRefs[i].BackendObjectReference, routeNamespace)
		if err != nil {
			return err
		}
		if fallback {
			return nil
		}
	}
	for i := range backendRefs {
		if isEnvoyGatewayBackendRef(&backendRefs[i].BackendObjectReference) && len(backendRefs[i].Filters) == 0 {
			backendRefs[i].Filters = []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(0)}
		}
	}
	return nil
}

// ruleNeedsOwnCluster reports whether a rule with the backendRefs has to keep its own cluster under Envoy
// Gateway MergeBackends.
func ruleNeedsOwnCluster(backendRefs []gwapiv1.HTTPBackendRef, routeNamespace string, hasQuotaBackend bool) bool {
	type backendKey struct {
		kind, namespace, name string
		port                  gwapiv1.PortNumber
	}
	seen := make(map[backendKey]struct{}, len(backendRefs))
	for i := range backendRefs {
		ref := &backendRefs[i].BackendObjectReference
		if !isEnvoyGatewayBackendRef(ref) {
			continue
		}
		key := backendKey{
			kind:      string(ptr.Deref(ref.Kind, "Service")),
			namespace: string(ptr.Deref(ref.Namespace, gwapiv1.Namespace(routeNamespace))),
			name:      string(ref.Name),
			port:      ptr.Deref(ref.Port, 0),
		}
		if _, ok := seen[key]; ok {
			return true
		}
		seen[key] = struct{}{}
	}
	return hasQuotaBackend && len(seen) > 1
}

// isEnvoyGatewayBackendRef reports whether ref references an Envoy Gateway Backend.
func isEnvoyGatewayBackendRef(ref *gwapiv1.BackendObjectReference) bool {
	return string(ptr.Deref(ref.Group, "")) == egv1a1.GroupName && string(ptr.Deref(ref.Kind, "")) == egv1a1.KindBackend
}

func (c *AIGatewayRouteController) isFallbackBackend(ctx context.Context, ref *gwapiv1.BackendObjectReference, routeNamespace string) (bool, error) {
	if !isEnvoyGatewayBackendRef(ref) {
		return false, nil
	}
	var backend egv1a1.Backend
	key := client.ObjectKey{Namespace: string(ptr.Deref(ref.Namespace, gwapiv1.Namespace(routeNamespace))), Name: string(ref.Name)}
	if err := c.client.Get(ctx, key, &backend); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get Backend %s: %w", key, err)
	}
	return ptr.Deref(backend.Spec.Fallback, false), nil
}

// generateHTTPRouteFilters returns two HTTPRouteFilter with the given AIGatewayRoute.
func generateHTTPRouteFilters(aiGatewayRoute *aigv1b1.AIGatewayRoute) []*egv1a1.HTTPRouteFilter {
	ns := aiGatewayRoute.Namespace
	baseName := aiGatewayRoute.Name

	hostRewriteName := getHostRewriteFilterName(baseName)
	notFoundName := getRouteNotFoundFilterName(baseName)

	return []*egv1a1.HTTPRouteFilter{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hostRewriteName,
				Namespace: ns,
			},
			Spec: egv1a1.HTTPRouteFilterSpec{
				URLRewrite: &egv1a1.HTTPURLRewriteFilter{
					Hostname: &egv1a1.HTTPHostnameModifier{
						Type: egv1a1.BackendHTTPHostnameModifier,
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      notFoundName,
				Namespace: ns,
			},
			Spec: egv1a1.HTTPRouteFilterSpec{
				DirectResponse: &egv1a1.HTTPDirectResponseFilter{
					StatusCode: ptr.To(404),
					Body: &egv1a1.CustomResponseBody{
						Inline: ptr.To(
							// "Likely" since the matching rule can be arbitrary, not necessarily matching on the model name.
							`No matching route found. It is likely because the model specified in your request is not configured in the Gateway.`,
						),
					},
				},
			},
		},
	}
}

// syncAIGatewayRoute is the main logic for reconciling the AIGatewayRoute resource.
// This is decoupled from the Reconcile method to centralize the error handling and status updates.
func (c *AIGatewayRouteController) syncAIGatewayRoute(ctx context.Context, aiGatewayRoute *aigv1b1.AIGatewayRoute) error {
	// Delete the shared backendPriority HTTPRouteFilters that no other AIGatewayRoute uses before the finalizer
	// is removed. They have no owner, and once this AIGatewayRoute is gone nothing guarantees another reconcile
	// in the namespace, so a failure is returned here to keep the finalizer and retry.
	if !aiGatewayRoute.DeletionTimestamp.IsZero() && ctrlutil.ContainsFinalizer(aiGatewayRoute, aiGatewayControllerFinalizer) {
		if err := c.deleteUnusedBackendPriorityHTTPRouteFilters(ctx, aiGatewayRoute.Namespace); err != nil {
			return err
		}
	}
	// Propagate the AIGatewayRoute deletion all the way up to relevant Gateways.
	onDelete, err := handleFinalizer(ctx, c.client, c.logger, aiGatewayRoute, c.syncGateways)
	if err != nil {
		return err
	}
	if onDelete {
		return nil
	}

	// Check if the static default HTTPRouteFilters exist per AIGatewayRoute.
	filters := generateHTTPRouteFilters(aiGatewayRoute)
	for _, base := range filters {
		var f egv1a1.HTTPRouteFilter
		if err = c.client.Get(ctx, client.ObjectKey{Name: base.Name, Namespace: base.Namespace}, &f); err != nil {
			if apierrors.IsNotFound(err) {
				if err = ctrlutil.SetControllerReference(aiGatewayRoute, base, c.client.Scheme()); err != nil {
					panic(fmt.Errorf("BUG: failed to set controller reference for HTTPRouteFilter: %w", err))
				}
				// Create the filter if it does not exist.
				if err = c.client.Create(ctx, base); err != nil {
					return fmt.Errorf("failed to create HTTPRouteFilter %s: %w", base.Name, err)
				}
				c.logger.Info("Created HTTPRouteFilter", "name", base.Name, "namespace", base.Namespace)
			} else {
				return fmt.Errorf("failed to get HTTPRouteFilter %s: %w", base.Name, err)
			}
		}
	}

	// Check if the HTTPRoute exists.
	c.logger.Info("syncing AIGatewayRoute", "namespace", aiGatewayRoute.Namespace, "name", aiGatewayRoute.Name)
	var httpRoute gwapiv1.HTTPRoute
	err = c.client.Get(ctx, client.ObjectKey{Name: aiGatewayRoute.Name, Namespace: aiGatewayRoute.Namespace}, &httpRoute)
	existingRoute := err == nil
	if apierrors.IsNotFound(err) {
		// This means that this AIGatewayRoute is a new one.
		httpRoute = gwapiv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{
				Name:        aiGatewayRoute.Name,
				Namespace:   aiGatewayRoute.Namespace,
				Labels:      make(map[string]string),
				Annotations: make(map[string]string),
			},
			Spec: gwapiv1.HTTPRouteSpec{},
		}

		// Copy labels from AIGatewayRoute to HTTPRoute.
		for k, v := range aiGatewayRoute.Labels {
			httpRoute.Labels[k] = v
		}

		// Copy non-controller annotations from AIGatewayRoute to HTTPRoute.
		for k, v := range aiGatewayRoute.Annotations {
			httpRoute.Annotations[k] = v
		}
		if err = ctrlutil.SetControllerReference(aiGatewayRoute, &httpRoute, c.client.Scheme()); err != nil {
			panic(fmt.Errorf("BUG: failed to set controller reference for HTTPRoute: %w", err))
		}
	} else if err != nil {
		return fmt.Errorf("failed to get HTTPRoute: %w", err)
	}

	// Update the HTTPRoute with the new AIGatewayRoute. A backendRef that fails validation (e.g. a
	// missing or revoked ReferenceGrant) is dropped from the generated rule rather than aborting the
	// whole sync, so the HTTPRoute and the Gateways below still get updated to reflect the now-reduced
	// set of authorized backends instead of staying frozen at their last-good state. The error, if any,
	// is still returned at the end so the caller marks the AIGatewayRoute NotAccepted as before.
	newHTTPRouteErr := c.newHTTPRoute(ctx, &httpRoute, aiGatewayRoute)

	if err = c.ensureBackendPriorityHTTPRouteFilters(ctx, &httpRoute); err != nil {
		return err
	}

	if existingRoute {
		c.logger.Info("updating HTTPRoute", "namespace", httpRoute.Namespace, "name", httpRoute.Name)
		if err = c.client.Update(ctx, &httpRoute); err != nil {
			return fmt.Errorf("failed to update HTTPRoute: %w", err)
		}
	} else {
		c.logger.Info("creating HTTPRoute", "namespace", httpRoute.Namespace, "name", httpRoute.Name)
		if err = c.client.Create(ctx, &httpRoute); err != nil {
			return fmt.Errorf("failed to create HTTPRoute: %w", err)
		}
	}

	// Delete the shared backendPriority HTTPRouteFilters that no AIGatewayRoute in the namespace uses any more.
	// This runs after the HTTPRoute is written so that it never references a deleted filter.
	if err = c.deleteUnusedBackendPriorityHTTPRouteFilters(ctx, aiGatewayRoute.Namespace); err != nil {
		return err
	}

	if err = c.syncGateways(ctx, aiGatewayRoute); err != nil {
		return fmt.Errorf("failed to sync gw pods: %w", err)
	}

	if newHTTPRouteErr != nil {
		return fmt.Errorf("failed to construct a new HTTPRoute: %w", newHTTPRouteErr)
	}
	return nil
}

// newHTTPRoute updates the HTTPRoute with the new AIGatewayRoute.
//
// A backendRef that fails validation (e.g. a missing or revoked ReferenceGrant for a cross-namespace
// reference) is skipped rather than aborting the whole HTTPRoute construction: dst is still populated
// with every other authorized backendRef, and the validation errors are joined and returned so the
// caller can still surface them (e.g. to mark the AIGatewayRoute NotAccepted) without leaving dst stale.
func (c *AIGatewayRouteController) newHTTPRoute(ctx context.Context, dst *gwapiv1.HTTPRoute, aiGatewayRoute *aigv1b1.AIGatewayRoute) error {
	rewriteFilters := []gwapiv1.HTTPRouteFilter{{
		Type: gwapiv1.HTTPRouteFilterExtensionRef,
		ExtensionRef: &gwapiv1.LocalObjectReference{
			Group: "gateway.envoyproxy.io",
			Kind:  "HTTPRouteFilter",
			Name:  gwapiv1.ObjectName(getHostRewriteFilterName(aiGatewayRoute.Name)),
		},
	}}
	// Fetched once, so that keeping rules out of MergeBackends and the hash below agree.
	quotaPolicies, quotaErr := c.fetchEffectiveQuotaPoliciesForRoute(ctx, aiGatewayRoute)
	if quotaErr != nil {
		return fmt.Errorf("failed to fetch effective QuotaPolicies for route %s/%s: %w", aiGatewayRoute.Namespace, aiGatewayRoute.Name, quotaErr)
	}
	quotaBackends := quotaTargetedBackends(quotaPolicies)
	var modelBindings []quotaModelBinding
	rules := make([]gwapiv1.HTTPRouteRule, 0, len(aiGatewayRoute.Spec.Rules)+1) // +1 for the default rule.
	var errs []error
	for i := range aiGatewayRoute.Spec.Rules {
		rule := &aiGatewayRoute.Spec.Rules[i]
		var backendRefs []gwapiv1.HTTPBackendRef
		hasQuotaBackend := false
		for j := range rule.BackendRefs {
			br := &rule.BackendRefs[j]
			backendNamespace := br.GetNamespace(aiGatewayRoute.Namespace)
			dstName := namespacedNameIndexKey(br.Name, backendNamespace)

			if br.IsInferencePool() {
				// Handle InferencePool backend reference, honoring the (optionally cross-namespace)
				// namespace specified on the backendRef.
				if br.IsCrossNamespace(aiGatewayRoute.Namespace) {
					if err := c.referenceGrantValidator.validateInferencePoolReference(
						ctx,
						aiGatewayRoute.Namespace,
						backendNamespace,
						br.Name,
					); err != nil {
						c.logger.Error(err, "skipping InferencePool backendRef that failed ReferenceGrant validation",
							"namespace", aiGatewayRoute.Namespace, "name", aiGatewayRoute.Name, "backend", dstName)
						errs = append(errs, err)
						continue
					}
				}
				ns := gwapiv1.Namespace(backendNamespace)
				backendRefs = append(backendRefs,
					gwapiv1.HTTPBackendRef{BackendRef: gwapiv1.BackendRef{
						BackendObjectReference: gwapiv1.BackendObjectReference{
							Group:     (*gwapiv1.Group)(br.Group),
							Kind:      (*gwapiv1.Kind)(br.Kind),
							Name:      gwapiv1.ObjectName(br.Name),
							Namespace: &ns,
						},
						Weight: br.Weight,
					}},
				)
			} else {
				// Handle AIServiceBackend reference with cross-namespace validation.
				backend, err := ValidateAndGetAIServiceBackend(ctx, c.client, aiGatewayRoute.Namespace, br)
				if err != nil {
					c.logger.Error(err, "skipping AIServiceBackend backendRef that failed validation",
						"namespace", aiGatewayRoute.Namespace, "name", aiGatewayRoute.Name, "backend", dstName)
					errs = append(errs, fmt.Errorf("failed to get AIServiceBackend %s: %w", dstName, err))
					continue
				}

				// Copy the BackendObjectReference from the AIServiceBackend.
				backendObjRef := backend.Spec.BackendRef

				// Ensure the namespace is explicitly set in the BackendObjectReference
				// only for cross-namespace references.
				// If the AIServiceBackend is in a different namespace than the AIGatewayRoute,
				// the Backend it references is also in that namespace, and we need to set
				// the namespace explicitly in the HTTPRoute's backendRef.
				if backendObjRef.Namespace == nil && backend.Namespace != "" && backend.Namespace != aiGatewayRoute.Namespace {
					ns := gwapiv1.Namespace(backend.Namespace)
					backendObjRef.Namespace = &ns
				}

				httpBackendRef := gwapiv1.HTTPBackendRef{BackendRef: gwapiv1.BackendRef{
					BackendObjectReference: backendObjRef,
					Weight:                 br.Weight,
				}}
				// Set the priority through Envoy Gateway's backendPriority HTTPRouteFilter, so that Envoy
				// Gateway sets the locality priority of this backendRef's endpoints during its own
				// translation (and keeps the rule out of MergeBackends). A priority change changes the
				// referenced filter, so it also changes the HTTPRoute and triggers a re-translation.
				//
				// Priority 0 is Envoy Gateway's default, so it gets no filter. That leaves the priority derived
				// from the referenced Backend's spec.fallback in effect, which only a non-zero priority
				// overrides. It also keeps rules without priorities eligible for MergeBackends, which Envoy
				// Gateway disables for any rule with a backendPriority filter.
				if p := ptr.Deref(br.Priority, 0); p != 0 {
					// #nosec G115 -- bounded by the CRD maximum of 128.
					httpBackendRef.Filters = []gwapiv1.HTTPRouteFilter{backendPriorityFilterRef(int32(p))}
				}
				backendRefs = append(backendRefs, httpBackendRef)
				backendKey := NamespacedNameKey(backendNamespace, br.Name)
				if _, ok := quotaBackends[backendKey]; ok {
					hasQuotaBackend = true
				}
				// HTTPRoute omits ModelNameOverride, but quota descriptors depend on it.
				if len(quotaPolicies) > 0 && br.ModelNameOverride != "" {
					modelBindings = append(modelBindings, quotaModelBinding{Rule: i, Backend: backendKey, Model: br.ModelNameOverride})
				}
			}
		}
		if err := c.keepRuleOutOfMergeBackends(ctx, backendRefs, aiGatewayRoute.Namespace, hasQuotaBackend); err != nil {
			errs = append(errs, err)
		}
		var matches []gwapiv1.HTTPRouteMatch
		for j := range rule.Matches {
			matches = append(matches, gwapiv1.HTTPRouteMatch{
				Headers: rule.Matches[j].Headers,
				Path:    &gwapiv1.HTTPPathMatch{Value: &c.rootPrefix},
			})
		}
		rules = append(rules, gwapiv1.HTTPRouteRule{
			Name:        rule.Name,
			BackendRefs: backendRefs,
			Matches:     matches,
			Filters:     rewriteFilters,
			Timeouts:    rule.GetTimeoutsOrDefault(),
		})
	}

	rules = append(rules, gwapiv1.HTTPRouteRule{
		Name:    ptr.To[gwapiv1.SectionName]("route-not-found"),
		Matches: []gwapiv1.HTTPRouteMatch{{Path: &gwapiv1.HTTPPathMatch{Value: &c.rootPrefix}}},
		Filters: []gwapiv1.HTTPRouteFilter{{
			Type: gwapiv1.HTTPRouteFilterExtensionRef,
			ExtensionRef: &gwapiv1.LocalObjectReference{
				Group: "gateway.envoyproxy.io",
				Kind:  "HTTPRouteFilter",
				Name:  gwapiv1.ObjectName(getRouteNotFoundFilterName(aiGatewayRoute.Name)),
			},
		}},
	})

	dst.Spec.Rules = rules

	// Initialize labels and annotations maps if they don't exist.
	if dst.Labels == nil {
		dst.Labels = make(map[string]string)
	}
	if dst.Annotations == nil {
		dst.Annotations = make(map[string]string)
	}

	// Copy labels from AIGatewayRoute to HTTPRoute.
	for k, v := range aiGatewayRoute.Labels {
		dst.Labels[k] = v
	}

	// Copy non-controller annotations from AIGatewayRoute to HTTPRoute.
	for k, v := range aiGatewayRoute.Annotations {
		dst.Annotations[k] = v
	}

	// Drop the annotation stamped by older versions. See legacyHTTPRouteBackendRefPriorityAnnotationKey.
	//
	// TODO: remove this, along with legacyHTTPRouteBackendRefPriorityAnnotationKey, one release after the
	// backendPriority HTTPRouteFilter migration ships, together with applyLegacyBackendRefPriority in the
	// extension server, e.g. keep it in v1.4 (which introduces the migration) and remove it in v1.5.
	delete(dst.Annotations, legacyHTTPRouteBackendRefPriorityAnnotationKey)
	dst.Annotations[httpRouteAnnotationForAIGatewayGeneratedIndication] = "true"
	// HACK: Stamp a hash of the QuotaPolicies affecting this route's backends so that a QuotaPolicy
	// change (which Envoy Gateway does not watch) actually mutates the HTTPRoute, forcing Envoy Gateway
	// to re-translate and re-run PostTranslateModify. See httpRouteQuotaPolicyHashAnnotationKey.
	quotaHash, err := hashQuotaPolicies(quotaPolicies, modelBindings)
	if err != nil {
		return fmt.Errorf("failed to compute QuotaPolicy hash for route %s/%s: %w", aiGatewayRoute.Namespace, aiGatewayRoute.Name, err)
	}
	if quotaHash == "" {
		delete(dst.Annotations, httpRouteQuotaPolicyHashAnnotationKey)
	} else {
		dst.Annotations[httpRouteQuotaPolicyHashAnnotationKey] = quotaHash
	}

	dst.Spec.ParentRefs = aiGatewayRoute.Spec.ParentRefs

	dst.Spec.Hostnames = aiGatewayRoute.Spec.Hostnames
	return errors.Join(errs...)
}

// syncGateways synchronizes the gateways referenced by the AIGatewayRoute by sending events to the gateway controller.
func (c *AIGatewayRouteController) syncGateways(ctx context.Context, aiGatewayRoute *aigv1b1.AIGatewayRoute) error {
	for _, p := range aiGatewayRoute.Spec.ParentRefs {
		gwNamespace := aiGatewayRoute.Namespace
		if p.Namespace != nil {
			gwNamespace = string(*p.Namespace)
		}
		if err := c.syncGateway(ctx, gwNamespace, string(p.Name)); err != nil {
			if aiGatewayRoute.DeletionTimestamp != nil && apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
	}
	return nil
}

// syncGateway is a helper function for syncGateways that sends one GenericEvent to the gateway controller.
func (c *AIGatewayRouteController) syncGateway(ctx context.Context, namespace, name string) error {
	var gw gwapiv1.Gateway
	if err := c.client.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			c.logger.Info("Gateway not found", "namespace", namespace, "name", name)
			return fmt.Errorf("gateway %s/%s not found: %w", namespace, name, err)
		}
		c.logger.Error(err, "failed to get Gateway", "namespace", namespace, "name", name)
		return fmt.Errorf("failed to get Gateway %s/%s: %w", namespace, name, err)
	}
	c.logger.Info("syncing Gateway", "namespace", gw.Namespace, "name", gw.Name)
	c.gatewayEventChan <- event.GenericEvent{Object: &gw}
	return nil
}

// ValidateAndGetAIServiceBackend validates a backendRef of an AIGatewayRoute, including the cross-namespace
// ReferenceGrant check, and returns the AIServiceBackend if valid. A backendRef that fails is left out of the
// HTTPRoute, and the extension server uses this to leave it out as well.
func ValidateAndGetAIServiceBackend(
	ctx context.Context,
	c client.Client,
	routeNamespace string,
	backendRef *aigv1b1.AIGatewayRouteRuleBackendRef,
) (*aigv1b1.AIServiceBackend, error) {
	backendNamespace := backendRef.GetNamespace(routeNamespace)
	if backendRef.IsCrossNamespace(routeNamespace) {
		if err := newReferenceGrantValidator(c).validateAIServiceBackendReference(
			ctx, routeNamespace, backendNamespace, backendRef.Name,
		); err != nil {
			return nil, err
		}
	}
	backend := &aigv1b1.AIServiceBackend{}
	if err := c.Get(ctx, client.ObjectKey{Name: backendRef.Name, Namespace: backendNamespace}, backend); err != nil {
		return nil, fmt.Errorf("AIServiceBackend %s.%s not found", backendRef.Name, backendNamespace)
	}
	return backend, nil
}

// updateAIGatewayRouteStatus updates the status of the AIGatewayRoute.
func (c *AIGatewayRouteController) updateAIGatewayRouteStatus(ctx context.Context, route *aigv1b1.AIGatewayRoute, conditionType string, message string) {
	// The retry re-reads the object, so record the generation that this reconcile processed
	// before it, not one edited in the meantime.
	observedGeneration := route.Generation
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.client.Get(ctx, client.ObjectKey{Name: route.Name, Namespace: route.Namespace}, route); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		route.Status.Conditions = newConditions(observedGeneration, conditionType, message)
		return c.client.Status().Update(ctx, route)
	})
	if err != nil {
		c.logger.Error(err, "failed to update AIGatewayRoute status")
	}
}

// quotaTargetedBackends returns the "namespace/name" keys of the AIServiceBackends that the effective
// QuotaPolicies of a route target.
func quotaTargetedBackends(policies []*aigv1a1.QuotaPolicy) map[string]struct{} {
	backends := make(map[string]struct{})
	for _, policy := range policies {
		for _, target := range policy.Spec.TargetRefs {
			backends[NamespacedNameKey(TargetNamespace(target, policy.Namespace), string(target.Name))] = struct{}{}
		}
	}
	return backends
}

// fetchEffectiveQuotaPoliciesForRoute returns the non-deleting QuotaPolicies
// targeting the AIServiceBackends referenced by route. Each policy contains
// only the target references that are valid for the policy's namespace.
func (c *AIGatewayRouteController) fetchEffectiveQuotaPoliciesForRoute(
	ctx context.Context,
	route *aigv1b1.AIGatewayRoute,
) ([]*aigv1a1.QuotaPolicy, error) {
	seenPolicies := make(map[string]*aigv1a1.QuotaPolicy)
	processedPolicies := make(map[string]struct{})
	seenBackendKeys := make(map[string]bool)
	grantCache := make(map[string]bool)
	for i := range route.Spec.Rules {
		for j := range route.Spec.Rules[i].BackendRefs {
			ref := &route.Spec.Rules[i].BackendRefs[j]
			if ref.IsInferencePool() {
				continue
			}
			backendNamespace := ref.GetNamespace(route.Namespace)
			key := namespacedNameIndexKey(ref.Name, backendNamespace)
			if seenBackendKeys[key] {
				continue
			}
			seenBackendKeys[key] = true

			var policies aigv1a1.QuotaPolicyList
			if err := c.client.List(ctx, &policies,
				client.MatchingFields{k8sClientIndexAIServiceBackendToTargetingQuotaPolicy: key}); err != nil {
				return nil, fmt.Errorf("failed to list QuotaPolicies for backend %s: %w", key, err)
			}
			for k := range policies.Items {
				policy := &policies.Items[k]
				if !policy.DeletionTimestamp.IsZero() {
					continue
				}
				policyKey := NamespacedNameKey(policy.Namespace, policy.Name)
				if _, processed := processedPolicies[policyKey]; processed {
					continue
				}
				processedPolicies[policyKey] = struct{}{}
				effective := policy.DeepCopy()
				effective.Spec.TargetRefs = make([]gwapiv1a2.NamespacedPolicyTargetReference, 0, len(policy.Spec.TargetRefs))
				for _, target := range policy.Spec.TargetRefs {
					targetNamespace := TargetNamespace(target, policy.Namespace)
					grantKey := policy.Namespace + "\x00" + targetNamespace + "\x00" + string(target.Name)
					allowed, ok := grantCache[grantKey]
					if !ok {
						allowed = c.referenceGrantValidator.validateQuotaPolicyAIServiceBackendReference(
							ctx, policy.Namespace, targetNamespace, string(target.Name)) == nil
						grantCache[grantKey] = allowed
					}
					if !allowed {
						continue
					}
					effective.Spec.TargetRefs = append(effective.Spec.TargetRefs, target)
				}
				if len(effective.Spec.TargetRefs) > 0 {
					seenPolicies[policyKey] = effective
				}
			}
		}
	}
	policies := make([]*aigv1a1.QuotaPolicy, 0, len(seenPolicies))
	for _, policy := range seenPolicies {
		policies = append(policies, policy)
	}
	return policies, nil
}

type quotaModelBinding struct {
	Rule    int
	Backend string
	Model   string
}

// hashQuotaPolicies hashes sorted policies and model bindings in route order.
// The input policies are not modified.
func hashQuotaPolicies(policies []*aigv1a1.QuotaPolicy, bindings []quotaModelBinding) (string, error) {
	if len(policies) == 0 {
		return "", nil
	}
	ordered := append([]*aigv1a1.QuotaPolicy(nil), policies...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Namespace != ordered[j].Namespace {
			return ordered[i].Namespace < ordered[j].Namespace
		}
		return ordered[i].Name < ordered[j].Name
	})
	// Hashing the default bucket descriptor key forces a one-time HTTPRoute re-translation on upgrade even when policies are unchanged.
	type hashedPolicy struct {
		Namespace                  string                  `json:"namespace"`
		Name                       string                  `json:"name"`
		Spec                       aigv1a1.QuotaPolicySpec `json:"spec"`
		DefaultBucketDescriptorKey string                  `json:"defaultBucketDescriptorKey"`
	}
	hashed := make([]hashedPolicy, 0, len(ordered))
	for _, policy := range ordered {
		hashed = append(hashed, hashedPolicy{
			Namespace:                  policy.Namespace,
			Name:                       policy.Name,
			Spec:                       policy.Spec,
			DefaultBucketDescriptorKey: translator.DefaultBucketDescriptorKey,
		})
	}
	data, err := stdjson.Marshal(hashed)
	if err != nil {
		return "", fmt.Errorf("failed to marshal QuotaPolicies for hashing: %w", err)
	}
	if len(bindings) > 0 {
		models, err := stdjson.Marshal(bindings)
		if err != nil {
			return "", fmt.Errorf("failed to marshal quota model bindings for hashing: %w", err)
		}
		data = append(data, models...)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8]), nil
}
