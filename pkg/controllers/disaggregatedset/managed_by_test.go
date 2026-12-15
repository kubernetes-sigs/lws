/*
Copyright 2026 The Kubernetes Authors.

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

package disaggregatedset_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/test/wrappers"
)

func TestReconcileSkipsExternallyManagedDisaggregatedSet(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("external", "default").
		Slices(2).
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 3, "nginx:1.0").
		Obj()
	disaggregatedSet.Spec.ManagedBy = ptr.To("kueue.x-k8s.io/multikueue")

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	key := types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}
	for range 3 {
		result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
		assert.Zero(t, result.RequeueAfter, "an externally managed DisaggregatedSet must not be requeued")
	}

	var lwsList leaderworkersetv1.LeaderWorkerSetList
	require.NoError(t, fakeClient.List(ctx, &lwsList))
	assert.Empty(t, lwsList.Items, "no LeaderWorkerSets may be created for an externally managed DisaggregatedSet")

	var scalers disaggregatedsetv1.DisaggregatedSetRoleScalerList
	require.NoError(t, fakeClient.List(ctx, &scalers))
	assert.Empty(t, scalers.Items, "no role scalers may be created for an externally managed DisaggregatedSet")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, key, &got))
	assert.Empty(t, revisionHashVersion(&got), "the revision marker must not be written")
	assert.True(t, apiequality.Semantic.DeepEqual(disaggregatedsetv1.DisaggregatedSetStatus{}, got.Status), "status must be left to the managing controller, got %+v", got.Status)
}

func TestReconcileManagesDisaggregatedSetWithReservedManagedBy(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("reserved", "default").
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 3, "nginx:1.0").
		Obj()
	disaggregatedSet.Spec.ManagedBy = ptr.To(disaggregatedsetv1.DisaggregatedSetControllerName)
	markCurrentRevisionHash(disaggregatedSet)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err)

	var lwsList leaderworkersetv1.LeaderWorkerSetList
	require.NoError(t, fakeClient.List(ctx, &lwsList))
	assert.Len(t, lwsList.Items, 2, "the built-in controller must manage a DisaggregatedSet that names it in managedBy")
}
