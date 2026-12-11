// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package main

import (
	"fmt"
	"reflect"
	"strings"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller"
)

// Envoy Gateway's standalone mode, which `aigw run` uses, stores the resources it loads in a
// controller-runtime fake client. That client tracks managed fields with structured-merge-diff,
// which panics on uint64 fields. On Kubernetes, the API server stores the resources instead, so
// the same resources work there.
//
// A few Envoy Gateway API fields are uint64. One of them, the consistent hash load balancer's
// tableSize, has a CRD default that Envoy Gateway applies while loading, so any consistentHash
// fails to load even when it leaves tableSize out (https://github.com/theagentrouter/agent-router/issues/3015).
//
// Rather than letting Envoy Gateway crash, or in older versions never start Envoy, `aigw run`
// rejects these resources with an error that names the field.

// jsonMarshaler is encoding/json.Marshaler. structured-merge-diff treats types that implement it
// as opaque values, so their fields are not checked.
type jsonMarshaler interface {
	MarshalJSON() ([]byte, error)
}

var (
	jsonMarshalerType  = reflect.TypeFor[jsonMarshaler]()
	consistentHashType = reflect.TypeFor[egv1a1.ConsistentHash]()
)

// checkStandaloneSupported returns an error naming the first field in the Envoy Gateway resources
// YAML that Envoy Gateway's standalone mode cannot load.
func checkStandaloneSupported(resourcesYAML []byte) error {
	return forEachYAMLObject(resourcesYAML, func(obj *unstructured.Unstructured) error {
		if path := unsupportedStandaloneField(obj); path != "" {
			return fmt.Errorf("%s %s/%s: %s is not supported by aigw run: Envoy Gateway cannot load it in standalone mode, "+
				"so remove it or run Agent Router on Kubernetes", obj.GetKind(), obj.GetNamespace(), obj.GetName(), path)
		}
		return nil
	})
}

// unsupportedStandaloneField returns the JSON path of the first field in obj that Envoy Gateway's
// standalone mode cannot load, or an empty string if there is none.
//
// Only kinds that Envoy Gateway stores as typed objects are checked. AI Gateway resources are not
// stored by Envoy Gateway, and resources that fail to convert are left for Envoy Gateway to report.
func unsupportedStandaloneField(obj *unstructured.Unstructured) string {
	gvk := obj.GroupVersionKind()
	if gvk.Group == aigv1b1.GroupName {
		return ""
	}
	typed, err := controller.Scheme.New(gvk)
	if err != nil {
		return ""
	}
	if err = runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, typed); err != nil {
		return ""
	}
	return findUnsupportedStandaloneField(reflect.ValueOf(typed), "")
}

// findUnsupportedStandaloneField walks v the way structured-merge-diff does and returns the JSON
// path of the first uint64 value it finds, or of a ConsistentHash, whose tableSize Envoy Gateway
// defaults. path is the JSON path of v.
func findUnsupportedStandaloneField(v reflect.Value, path string) string {
	if !v.IsValid() || marshalsItself(v.Type()) {
		return ""
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return ""
		}
		return findUnsupportedStandaloneField(v.Elem(), path)
	case reflect.Uint64:
		return path
	case reflect.Struct:
		if v.Type() == consistentHashType {
			return path
		}
		t := v.Type()
		for i := range t.NumField() {
			f := t.Field(i)
			fieldPath, ok := jsonFieldPath(path, &f)
			if !ok {
				continue
			}
			if p := findUnsupportedStandaloneField(v.Field(i), fieldPath); p != "" {
				return p
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if p := findUnsupportedStandaloneField(v.Index(i), fmt.Sprintf("%s[%d]", path, i)); p != "" {
				return p
			}
		}
	case reflect.Map:
		for iter := v.MapRange(); iter.Next(); {
			if p := findUnsupportedStandaloneField(iter.Value(), fmt.Sprintf("%s[%v]", path, iter.Key())); p != "" {
				return p
			}
		}
	default:
	}
	return ""
}

func marshalsItself(t reflect.Type) bool {
	return t.Implements(jsonMarshalerType) ||
		(t.Kind() != reflect.Pointer && reflect.PointerTo(t).Implements(jsonMarshalerType))
}

// jsonFieldPath returns the JSON path of field f in a struct at path, and false if f is not
// marshaled. Inlined fields keep the struct's path.
func jsonFieldPath(path string, f *reflect.StructField) (string, bool) {
	if !f.IsExported() {
		return "", false
	}
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	switch {
	case name == "-":
		return "", false
	case name == "" && f.Anonymous:
		return path, true
	case name == "":
		name = f.Name
	}
	if path == "" {
		return name, true
	}
	return path + "." + name, true
}
