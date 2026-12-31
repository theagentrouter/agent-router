// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestMCPSessionSources(t *testing.T) {
	uid := uuid.NewString()
	valid := "ns/gw=ops/approved@" + uid
	for _, value := range []string{
		"", "ns/gw", "ns/gw=ops/approved", "gw=ops/approved@" + uid,
		"ns/gw=approved@" + uid, "ns/../gw=ops/approved@" + uid,
		"other/gw=ops/approved@" + uid, "ns/gw=other/approved@" + uid,
		"ns/gw=ops/approved@" + uuid.Nil.String(), valid + "@duplicate",
	} {
		sources, err := ParseMCPSessionSources([]string{valid, value}, []string{"ns", "ops"})
		require.Error(t, err)
		require.Nil(t, sources)
	}
	_, err := ParseMCPSessionSources([]string{valid, valid}, nil)
	require.Error(t, err)
	sources, err := ParseMCPSessionSources([]string{valid}, []string{"ns", "ops"})
	require.NoError(t, err)
	other, err := sources.Resolve(t.Context(), nil, client.ObjectKey{Namespace: "ns", Name: "other"})
	require.NoError(t, err)
	require.Empty(t, other)
	_, err = sources.Resolve(t.Context(), nil, client.ObjectKey{Namespace: "ns", Name: "gw"})
	require.Error(t, err)
}

func TestMCPSessionApprovals(t *testing.T) {
	uid := types.UID(uuid.NewString())
	key := client.ObjectKey{Namespace: "ns", Name: "gw"}
	id := uuid.NewString()
	valid := "v1@" + id
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{UID: uid}, Type: approvalType,
		Data: map[string][]byte{"gateway": []byte(key.String()), "revisions": []byte(valid + "\n")},
	}
	refs, err := approvedRefs(s, uid, key)
	require.NoError(t, err)
	require.Equal(t, []MCPSessionRef{{Name: "v1", UID: types.UID(id)}}, refs)
	for _, mutate := range []func(*corev1.Secret){
		func(a *corev1.Secret) { a.UID = types.UID(uuid.NewString()) },
		func(a *corev1.Secret) { a.Type = corev1.SecretTypeOpaque },
		func(a *corev1.Secret) { a.DeletionTimestamp = &metav1.Time{} },
		func(a *corev1.Secret) { a.Data["gateway"] = []byte("other/gw") },
		func(a *corev1.Secret) { delete(a.Data, "revisions") },
		func(a *corev1.Secret) { a.Data["another"] = []byte("unexpected") },
	} {
		bad := s.DeepCopy()
		mutate(bad)
		_, err = approvedRefs(bad, uid, key)
		require.Error(t, err)
	}
	for _, line := range []string{
		"v1@" + uuid.NewString(), "v2@" + id, "ns/v2@" + uuid.NewString(),
		"v2", " v2@" + uuid.NewString(), "v2@private-data",
	} {
		s.Data["revisions"] = []byte(valid + "\n" + line)
		refs, err = approvedRefs(s, uid, key)
		require.Error(t, err)
		require.NotContains(t, err.Error(), line)
		require.Nil(t, refs)
	}
	var list strings.Builder
	for i := range maxSessionRefs + 1 {
		fmt.Fprintf(&list, "release-%d@%s\n", i, uuid.NewString())
	}
	s.Data["revisions"] = []byte(list.String())
	_, err = approvedRefs(s, uid, key)
	require.Error(t, err)
	s.Data["revisions"] = []byte{}
	refs, err = approvedRefs(s, uid, key)
	require.NoError(t, err)
	require.Empty(t, refs)
}
