// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package helm

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

type rbacObject struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Rules             []rbacv1.PolicyRule `json:"rules"`
	RoleRef           rbacv1.RoleRef      `json:"roleRef"`
	Subjects          []rbacv1.Subject    `json:"subjects"`
}

func TestControllerRBAC(t *testing.T) {
	for _, tc := range []struct {
		name       string
		settings   []string
		namespaces []string
		account    string
		disabled   bool
	}{
		{name: "cluster-wide default", account: "ai-gateway-controller"},
		{name: "scoped", settings: []string{"controller.watch.namespaces={inference}"}, namespaces: []string{"inference", "router-system", "envoy-gateway-system"}, account: "ai-gateway-controller"},
		{name: "duplicates and overrides", settings: []string{"controller.watch.namespaces={inference,router-system,inference,custom-envoy}", "envoyGateway.namespace=custom-envoy", "controller.serviceAccount.name=custom-controller"}, namespaces: []string{"inference", "router-system", "custom-envoy"}, account: "custom-controller"},
		{name: "externally managed account", settings: []string{"controller.watch.namespaces={inference}", "controller.serviceAccount.create=false"}, account: "ai-gateway-controller", disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, file, _, ok := runtime.Caller(0)
			if !ok {
				t.Fatal("cannot locate chart")
			}
			root := filepath.Join(filepath.Dir(file), "../..")
			command := strings.Fields(os.Getenv("HELM"))
			if len(command) == 0 {
				command = []string{"go", "tool", "-modfile=tools/go.mod", "helm"}
			}
			args := append([]string{}, command[1:]...)
			args = append(args, "template", "rbac-test", "manifests/charts/ai-gateway-helm", "--namespace", "router-system")
			for _, setting := range tc.settings {
				args = append(args, "--set", setting)
			}
			cmd := exec.Command(command[0], args...) // #nosec G204 -- HELM selects a developer test tool; arguments are test fixtures.
			cmd.Dir = root
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("helm template: %v", err)
			}
			roles := map[string][]rbacv1.PolicyRule{}
			var bindings []rbacObject
			decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
			for {
				var obj rbacObject
				if err := decoder.Decode(&obj); err != nil {
					if errors.Is(err, io.EOF) {
						break
					}
					t.Fatal(err)
				}
				if obj.Kind == "ClusterRole" {
					roles[obj.Name] = obj.Rules
				}
				if obj.Kind == "RoleBinding" || obj.Kind == "ClusterRoleBinding" {
					for _, subject := range obj.Subjects {
						if subject.Kind == "ServiceAccount" && subject.Namespace == "router-system" && subject.Name == tc.account {
							bindings = append(bindings, obj)
						}
					}
				}
			}
			if tc.disabled {
				if len(bindings) != 0 {
					t.Fatal("created RBAC for externally managed service account")
				}
				return
			}
			var namespaces []string
			global := 0
			for _, binding := range bindings {
				rules, exists := roles[binding.RoleRef.Name]
				if !exists {
					t.Fatalf("missing bound role %s", binding.RoleRef.Name)
				}
				if binding.Kind == "ClusterRoleBinding" {
					global++
					if len(tc.namespaces) > 0 {
						if binding.Name == "ai-gateway-controller:router-system" {
							t.Fatal("old broad ClusterRoleBinding must be removed on upgrade")
						}
						for _, rule := range rules {
							for _, resource := range rule.Resources {
								if resource != "customresourcedefinitions" && resource != "mutatingwebhookconfigurations" {
									t.Fatalf("unexpected global permission: %+v", rule)
								}
							}
						}
					}
				} else {
					namespaces = append(namespaces, binding.Namespace)
				}
			}
			if global != 1 {
				t.Fatalf("want one cluster binding, got %d", global)
			}
			slices.Sort(namespaces)
			slices.Sort(tc.namespaces)
			if !slices.Equal(namespaces, tc.namespaces) {
				t.Fatalf("bound namespaces %v, want %v (without duplicates)", namespaces, tc.namespaces)
			}
			// Evaluate effective Secret permissions via bindings, not role names alone.
			for _, ns := range append(append([]string{}, tc.namespaces...), "unrelated") {
				allowed := false
				for _, binding := range bindings {
					if binding.Kind == "RoleBinding" && binding.Namespace != ns {
						continue
					}
					for _, rule := range roles[binding.RoleRef.Name] {
						if slices.Contains(rule.APIGroups, "") && slices.Contains(rule.Resources, "secrets") && slices.Contains(rule.Verbs, "*") {
							allowed = true
						}
					}
				}
				want := len(tc.namespaces) == 0 || ns != "unrelated"
				if allowed != want {
					t.Fatalf("Secret access in %s: got %v, want %v", ns, allowed, want)
				}
			}
		})
	}
}
