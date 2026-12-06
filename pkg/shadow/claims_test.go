// Copyright 2026 Red Hat, LLC. and/or its affiliates
// SPDX-License-Identifier: Apache-2.0

package shadow

import (
	"context"
	"fmt"
	"testing"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openshift-psap/composite-dra-driver/pkg/store"
)

func TestGetPreservesParameterNumbers(t *testing.T) {
	for _, tt := range []struct {
		name, stored, expected string
		match                  bool
	}{
		{"different large integers", `{"id":9007199254740992}`, `{"id":9007199254740993}`, false},
		{"equal large integers", `{"id":9007199254740993}`, `{"id":9007199254740993}`, true},
		{"reordered keys", `{"id":9007199254740993,"name":"nic"}`, `{"name":"nic", "id":9007199254740993}`, true},
		{"expected trailing data", `{"id":1}`, `{"id":1} {}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			client := fake.NewClientset()
			mgr := NewClaimManager(client.ResourceV1(), "composite.test")
			claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "test", UID: "parent-uid"}}
			member := &store.DeviceMember{SourceName: "nic", Driver: "nic.test", Pool: "node", Device: "nic", DeviceClassName: "nic"}
			if _, err := mgr.Create(ctx, claim, member, "pair", []byte(tt.stored)); err != nil {
				t.Fatal(err)
			}
			info, err := mgr.Get(ctx, claim, member, "pair", []byte(tt.expected))
			if (err == nil) != tt.match || info == nil {
				t.Fatalf("match=%t: info=%v, err=%v", tt.match, info, err)
			}
		})
	}
}

func TestDecodeParametersRejectsTrailingData(t *testing.T) {
	for _, data := range []string{`{"id":1} {}`, `{"id":1} trailing`} {
		var value interface{}
		if err := decodeParameters([]byte(data), &value); err == nil {
			t.Fatalf("accepted trailing data: %s", data)
		}
	}
}

func TestDeleteShadowUIDPrecondition(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		t.Run(fmt.Sprintf("replacement=%t", replacement), func(t *testing.T) {
			uid := types.UID("old-uid")
			if replacement {
				uid = "replacement-uid"
			}
			claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "shadow", Namespace: "test", UID: uid}}
			client := fake.NewClientset(claim)
			// The fake tracker does not enforce preconditions; emulate the API
			// server's UID check and reject same-name replacement deletion.
			client.PrependReactor("delete", "resourceclaims", func(action clienttesting.Action) (bool, runtime.Object, error) {
				opts := action.(clienttesting.DeleteAction).GetDeleteOptions()
				if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != "old-uid" {
					t.Error("delete did not carry the recorded UID")
					return true, nil, fmt.Errorf("missing recorded UID precondition")
				}
				if *opts.Preconditions.UID != uid {
					return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "resource.k8s.io", Resource: "resourceclaims"}, claim.Name, fmt.Errorf("UID changed"))
				}
				return false, nil, nil
			})
			ctx := context.Background()
			mgr := NewClaimManager(client.ResourceV1(), "composite.test")
			info := &ShadowClaimInfo{Name: claim.Name, Namespace: claim.Namespace, UID: "old-uid"}
			err := mgr.DeleteShadow(ctx, info)
			if replacement {
				if !apierrors.IsConflict(err) {
					t.Fatalf("expected UID conflict: %v", err)
				}
				got, err := client.ResourceV1().ResourceClaims(claim.Namespace).Get(ctx, claim.Name, metav1.GetOptions{})
				if err != nil || got.UID != uid {
					t.Fatalf("replacement deleted: %v, %v", got, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if err := mgr.DeleteShadow(ctx, info); err != nil {
					t.Fatalf("already deleted shadow must be idempotent: %v", err)
				}
			}
		})
	}
}
