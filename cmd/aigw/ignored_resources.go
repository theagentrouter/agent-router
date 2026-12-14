// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
)

// ignoredKinds are the kinds that Envoy Gateway accepts on Kubernetes but ignores in `aigw run`.
var ignoredKinds = []struct {
	kind   string
	reason string
}{
	{kind: "EnvoyPatchPolicy", reason: "aigw run does not enable the EnvoyPatchPolicy API of Envoy Gateway"},
}

// secretReferenceKeys are the fields whose objects reference a Secret when they don't name a kind, e.g. a
// Gateway listener's certificateRefs or a SecurityPolicy's oidc.clientSecret.
var secretReferenceKeys = []string{"certificateRefs", "clientSecret", "credentialRefs", "secretRef", "users"}

// ignoredResource is a resource that aigw run drops although Envoy Gateway would use it.
type ignoredResource struct {
	kind, namespace, name, reason string
}

func (r ignoredResource) String() string {
	return fmt.Sprintf("%s %s/%s: %s", r.kind, r.namespace, r.name, r.reason)
}

// findIgnoredResources returns the resources in the configuration that Envoy Gateway ignores in aigw run, and the
// user Secrets that are not passed to Envoy Gateway although a resource for Envoy Gateway references them. aigw run
// gives user Secrets to the AI Gateway only, e.g. for BackendSecurityPolicies.
func findIgnoredResources(config []byte, userSecrets []*corev1.Secret) ([]ignoredResource, error) {
	var ignored []ignoredResource
	var secretReferrers []secretReferrer
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(config), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("error decoding the configuration: %w", err)
		}
		if obj.Object == nil {
			continue
		}
		for _, k := range ignoredKinds {
			if obj.GetKind() == k.kind {
				ignored = append(ignored, ignoredResource{kind: k.kind, namespace: obj.GetNamespace(), name: obj.GetName(), reason: k.reason})
			}
		}
		// The AI Gateway resolves the Secrets its own resources reference.
		if obj.GroupVersionKind().Group != aigv1b1.GroupName {
			collectSecretReferences(obj.Object, "", obj, &secretReferrers)
		}
	}
	for _, secret := range userSecrets {
		for _, referrer := range secretReferrers {
			if referrer.namespace == secret.Namespace && referrer.name == secret.Name {
				ignored = append(ignored, ignoredResource{
					kind: "Secret", namespace: secret.Namespace, name: secret.Name,
					reason: fmt.Sprintf("referenced by %s %s/%s, but aigw run passes Secrets to the AI Gateway only, not to Envoy Gateway",
						referrer.by.GetKind(), referrer.by.GetNamespace(), referrer.by.GetName()),
				})
				break
			}
		}
	}
	return ignored, nil
}

type secretReferrer struct {
	namespace, name string
	by              *unstructured.Unstructured
}

// collectSecretReferences walks value, found under key in obj, and records the Secrets it references.
func collectSecretReferences(value any, key string, obj *unstructured.Unstructured, referrers *[]secretReferrer) {
	switch v := value.(type) {
	case map[string]any:
		if name, ok := v["name"].(string); ok && isSecretReference(v, key) {
			namespace, _ := v["namespace"].(string)
			if namespace == "" {
				namespace = obj.GetNamespace()
			}
			*referrers = append(*referrers, secretReferrer{namespace: namespace, name: name, by: obj})
		}
		for k, child := range v {
			collectSecretReferences(child, k, obj, referrers)
		}
	case []any:
		for _, child := range v {
			collectSecretReferences(child, key, obj, referrers)
		}
	}
}

func isSecretReference(ref map[string]any, key string) bool {
	if kind, ok := ref["kind"].(string); ok {
		return kind == "Secret"
	}
	return slices.Contains(secretReferenceKeys, key)
}

// warnIgnoredResources logs a warning for each resource in the configuration that Envoy Gateway would use but aigw
// run drops.
func (runCtx *runCmdContext) warnIgnoredResources(config string, userSecrets []*corev1.Secret) {
	ignored, err := findIgnoredResources([]byte(config), userSecrets)
	if err != nil {
		runCtx.stderrLogger.Warn("Failed to check for resources aigw run ignores", "error", err)
		return
	}
	for _, r := range ignored {
		runCtx.stderrLogger.Warn("Ignoring resource", "kind", r.kind, "namespace", r.namespace, "name", r.name, "reason", r.reason)
	}
}
