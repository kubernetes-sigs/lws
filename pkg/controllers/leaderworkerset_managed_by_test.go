/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/test/wrappers"
)

func TestManagedByExternalController(t *testing.T) {
	tests := []struct {
		name      string
		managedBy *string
		want      *string
	}{
		{name: "unset"},
		{name: "built-in controller", managedBy: ptr.To(leaderworkerset.LeaderWorkerSetControllerName)},
		{name: "external controller", managedBy: ptr.To("kueue.x-k8s.io/multikueue"), want: ptr.To("kueue.x-k8s.io/multikueue")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Obj()
			lws.Spec.ManagedBy = tc.managedBy
			got := managedByExternalController(lws)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("managedByExternalController() = %v, want %v", ptr.Deref(got, "<nil>"), ptr.Deref(tc.want, "<nil>"))
			}
		})
	}
}

// A LeaderWorkerSet managed by another controller must not get any children
// or status from the built-in controller, in either group identity mode.
func TestReconcileSkipsExternallyManagedLeaderWorkerSet(t *testing.T) {
	for _, identity := range []leaderworkerset.GroupIdentityType{leaderworkerset.GroupIdentityOrdinal, leaderworkerset.GroupIdentityHash} {
		t.Run(string(identity), func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Size(2).Obj()
			lws.Spec.GroupIdentity = identity
			lws.Spec.ManagedBy = ptr.To("kueue.x-k8s.io/multikueue")
			c, r := newCombinedTestClient(t, lws)

			if err := reconcileLWS(t, r, lws); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			assertNoObjects(t, c, &appsv1.StatefulSetList{})
			assertNoObjects(t, c, &appsv1.DeploymentList{})
			assertNoObjects(t, c, &appsv1.ControllerRevisionList{})
			stored := getStoredLWS(t, c, lws)
			if len(stored.Status.Conditions) != 0 || stored.Status.Replicas != 0 || stored.Status.ObservedGeneration != 0 {
				t.Fatalf("status was written for an externally managed LeaderWorkerSet: %+v", stored.Status)
			}
		})
	}
}

// The reserved controller name keeps the LeaderWorkerSet with the built-in
// controller, same as leaving managedBy unset.
func TestReconcileManagesLeaderWorkerSetWithReservedManagedBy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		managedBy *string
	}{
		{name: "unset"},
		{name: "reserved name", managedBy: ptr.To(leaderworkerset.LeaderWorkerSetControllerName)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildLeaderWorkerSet("default").Size(2).Obj()
			lws.Spec.ManagedBy = tc.managedBy
			c, r := newCombinedTestClient(t, lws)

			if err := reconcileLWS(t, r, lws); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			var stsList appsv1.StatefulSetList
			if err := c.List(context.Background(), &stsList, client.InNamespace(lws.Namespace)); err != nil {
				t.Fatalf("list statefulsets: %v", err)
			}
			if len(stsList.Items) == 0 {
				t.Fatalf("expected the leader StatefulSet to be created")
			}
		})
	}
}

func assertNoObjects(t *testing.T, c client.Client, list client.ObjectList) {
	t.Helper()
	if err := c.List(context.Background(), list); err != nil {
		t.Fatalf("list %T: %v", list, err)
	}
	if n := apimeta.LenList(list); n != 0 {
		t.Fatalf("expected no objects in %T, got %d", list, n)
	}
}
