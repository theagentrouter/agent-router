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
	"os"
	"runtime"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// systemTrustStorePath is where Envoy Gateway points Envoy for the system trust store. It mirrors
// SystemCertPath in github.com/envoyproxy/gateway/internal/utils/cert, which cannot be imported.
func systemTrustStorePath() string {
	if runtime.GOOS == "darwin" {
		return "/opt/homebrew/etc/ca-certificates/cert.pem"
	}
	return "/etc/ssl/certs/ca-certificates.crt"
}

// systemTrustStoreUsers lists where the Envoy Gateway resources ask for wellKnownCACertificates: System, as
// "Kind namespace/name" entries.
var systemTrustStoreUsers = []struct {
	kind string
	path []string
}{
	{kind: "Backend", path: []string{"spec", "tls", "wellKnownCACertificates"}},
	{kind: "BackendTLSPolicy", path: []string{"spec", "validation", "wellKnownCACertificates"}},
}

// checkSystemTrustStore returns an error naming the trust store file when the Envoy Gateway resources use the
// system trust store and the file does not exist. Envoy would otherwise fail every such upstream at request time
// with "Secret is not supplied by SDS", with nothing pointing at the missing file.
func checkSystemTrustStore(resources []byte, trustStorePath string) error {
	users, err := resourcesUsingSystemTrustStore(resources)
	if err != nil || len(users) == 0 {
		return err
	}
	if _, err = os.Stat(trustStorePath); err == nil {
		return nil
	}
	return fmt.Errorf("%s use the system trust store (wellKnownCACertificates: System), but Envoy reads it from %s: %w. "+
		"Install the system CA certificates bundle at that path", strings.Join(users, ", "), trustStorePath, err)
}

func resourcesUsingSystemTrustStore(resources []byte) ([]string, error) {
	var users []string
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(resources), 4096)
	for {
		var obj unstructured.Unstructured
		if err := decoder.Decode(&obj.Object); errors.Is(err, io.EOF) {
			return users, nil
		} else if err != nil {
			return nil, fmt.Errorf("error decoding the Envoy Gateway resources: %w", err)
		}
		for _, user := range systemTrustStoreUsers {
			if obj.GetKind() != user.kind {
				continue
			}
			if value, _, _ := unstructured.NestedString(obj.Object, user.path...); value == "System" {
				users = append(users, fmt.Sprintf("%s %s/%s", user.kind, obj.GetNamespace(), obj.GetName()))
			}
		}
	}
}
