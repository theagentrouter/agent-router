// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
)

// secretController implements reconcile.TypedReconciler for corev1.Secret.
type secretController struct {
	client                                            client.Client
	kubeClient                                        kubernetes.Interface
	logger                                            logr.Logger
	backendSecurityPolicyEventChan, mcpRouteEventChan chan event.GenericEvent
	targetNotifier                                    *backendSecurityPolicyTargetNotifier
}

// NewSecretController creates a new reconcile.TypedReconciler[reconcile.Request] for corev1.Secret.
func NewSecretController(client client.Client, kubeClient kubernetes.Interface,
	logger logr.Logger,
	backendSecurityPolicyEventChan chan event.GenericEvent,
	aiServiceBackendEventChan chan event.GenericEvent,
	inferencePoolEventChan chan event.GenericEvent,
	mcpRouteEventChan chan event.GenericEvent,
) reconcile.TypedReconciler[reconcile.Request] {
	return &secretController{
		client:                         client,
		kubeClient:                     kubeClient,
		logger:                         logger,
		backendSecurityPolicyEventChan: backendSecurityPolicyEventChan,
		mcpRouteEventChan:              mcpRouteEventChan,
		targetNotifier: &backendSecurityPolicyTargetNotifier{
			client:                    client,
			logger:                    logger,
			aiServiceBackendEventChan: aiServiceBackendEventChan,
			inferencePoolEventChan:    inferencePoolEventChan,
		},
	}
}

// Reconcile implements the reconcile.Reconciler for corev1.Secret.
func (c *secretController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var secret corev1.Secret
	if err := c.client.Get(ctx, req.NamespacedName, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	c.logger.Info("Reconciling Secret", "namespace", req.Namespace, "name", req.Name)
	if err := c.syncSecret(ctx, req.Namespace, req.Name); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// syncSecret syncs the state of all resource referencing the given secret.
//
// A failure to sync one resource does not stop the others from being synced.
func (c *secretController) syncSecret(ctx context.Context, namespace, name string) error {
	key := namespacedNameIndexKey(name, namespace)
	return errors.Join(
		c.syncReferencingBackendSecurityPolicies(ctx, key),
		c.syncGeneratedSecretTargets(ctx, key),
		c.syncReferencingMCPRoutes(ctx, key),
	)
}

// syncReferencingBackendSecurityPolicies notifies the BackendSecurityPolicy controller about a change of a user-provided
// secret, which may require a new credential to be issued.
func (c *secretController) syncReferencingBackendSecurityPolicies(ctx context.Context, key string) error {
	var backendSecurityPolicies aigv1b1.BackendSecurityPolicyList
	if err := c.client.List(ctx, &backendSecurityPolicies,
		client.MatchingFields{k8sClientIndexSecretToReferencingBackendSecurityPolicy: key},
	); err != nil {
		return fmt.Errorf("failed to list BackendSecurityPolicyList: %w", err)
	}
	for i := range backendSecurityPolicies.Items {
		backendSecurityPolicy := &backendSecurityPolicies.Items[i]
		c.logger.Info("Syncing BackendSecurityPolicy",
			"namespace", backendSecurityPolicy.Namespace, "name", backendSecurityPolicy.Name)
		c.backendSecurityPolicyEventChan <- event.GenericEvent{Object: backendSecurityPolicy}
	}
	return nil
}

// syncGeneratedSecretTargets notifies the targets of the BackendSecurityPolicy that the secret was generated for, so that
// the filter config is rebuilt with the rotated credential.
//
// This bypasses the BackendSecurityPolicy controller on purpose. The credential has already been issued, and sending the
// event there would rotate it again whenever its lifetime is shorter than the pre-rotation window: each rotation would
// trigger the next one without any backoff.
func (c *secretController) syncGeneratedSecretTargets(ctx context.Context, key string) error {
	var backendSecurityPolicies aigv1b1.BackendSecurityPolicyList
	if err := c.client.List(ctx, &backendSecurityPolicies,
		client.MatchingFields{k8sClientIndexGeneratedSecretToBackendSecurityPolicy: key},
	); err != nil {
		return fmt.Errorf("failed to list BackendSecurityPolicyList for generated secret: %w", err)
	}
	var errs []error
	for i := range backendSecurityPolicies.Items {
		errs = append(errs, c.targetNotifier.notify(ctx, &backendSecurityPolicies.Items[i]))
	}
	return errors.Join(errs...)
}

// syncReferencingMCPRoutes notifies the MCPRoute controller about a change of a secret holding an API key.
func (c *secretController) syncReferencingMCPRoutes(ctx context.Context, key string) error {
	var mcpRoutes aigv1b1.MCPRouteList
	if err := c.client.List(ctx, &mcpRoutes,
		client.MatchingFields{k8sClientIndexSecretToReferencingMCPRoute: key},
	); err != nil {
		return fmt.Errorf("failed to list MCPRouteList: %w", err)
	}
	for i := range mcpRoutes.Items {
		mcpRoute := &mcpRoutes.Items[i]
		c.logger.Info("Syncing MCPRoute",
			"namespace", mcpRoute.Namespace, "name", mcpRoute.Name)
		c.mcpRouteEventChan <- event.GenericEvent{Object: mcpRoute}
	}
	return nil
}
