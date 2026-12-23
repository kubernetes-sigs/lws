/*
Copyright 2025 The Kubernetes Authors.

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
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	controller "sigs.k8s.io/lws/pkg/controllers/disaggregatedset"
	"sigs.k8s.io/lws/pkg/metrics"
	disaggregatedsetutils "sigs.k8s.io/lws/pkg/utils/disaggregatedset"
	"sigs.k8s.io/lws/test/wrappers"
)

// Test-local role names
const (
	testControllerRolePrefill = "prefill"
	testControllerRoleDecode  = "decode"
)

func markCurrentRevisionHash(disaggregatedSet *disaggregatedsetv1.DisaggregatedSet) {
	if disaggregatedSet.Annotations == nil {
		disaggregatedSet.Annotations = make(map[string]string, 1)
	}
	disaggregatedSet.Annotations[disaggregatedsetv1.RevisionHashVersionAnnotationKey] = disaggregatedsetv1.RevisionHashVersion
}

func revisionHashVersion(disaggregatedSet *disaggregatedsetv1.DisaggregatedSet) string {
	return disaggregatedSet.Annotations[disaggregatedsetv1.RevisionHashVersionAnnotationKey]
}

func newTestDisaggregatedSetReconciler(c client.Client, scheme *runtime.Scheme) *controller.DisaggregatedSetReconciler {
	recorder := events.NewFakeRecorder(100)
	return controller.NewDisaggregatedSetReconciler(c, scheme, recorder)
}

// createOldLeaderWorkerSet creates a LeaderWorkerSet representing an existing LWS with the given revision.
// Useful for simulating pre-existing LWS objects in rolling update tests.
func createOldLeaderWorkerSet(disaggregatedSet *disaggregatedsetv1.DisaggregatedSet, role, revision string, replicas int32) *leaderworkersetv1.LeaderWorkerSet {
	labels := map[string]string{
		disaggregatedsetv1.SetNameLabelKey:  disaggregatedSet.Name,
		disaggregatedsetv1.SliceLabelKey:    "0",
		disaggregatedsetv1.RoleLabelKey:     role,
		disaggregatedsetv1.RevisionLabelKey: revision,
	}

	return wrappers.BuildBasicLeaderWorkerSet(disaggregatedSet.Name+"-0-"+revision+"-"+role, disaggregatedSet.Namespace).
		Labels(labels).
		Replica(int(replicas)).
		Size(1).
		StatusReplicas(replicas).
		ReadyReplicas(replicas).
		OwnerReference(metav1.OwnerReference{
			APIVersion: disaggregatedsetv1.GroupVersion.String(),
			Kind:       "DisaggregatedSet",
			Name:       disaggregatedSet.Name,
			UID:        disaggregatedSet.UID,
			Controller: ptr.To(true),
		}).
		WorkerTemplateSpec(corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "nginx:1.0"}}}).
		Obj()
}

func TestFreshDeploymentNoRollingUpdate(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("fresh-deploy", "default").
		WithRole(testControllerRolePrefill, 3, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}}
	_, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err, "revision initialization should succeed")

	var initialLWSList leaderworkersetv1.LeaderWorkerSetList
	require.NoError(t, fakeClient.List(ctx, &initialLWSList))
	assert.Empty(t, initialLWSList.Items, "children must not be created before the revision marker is observed")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))
	assert.Equal(t, disaggregatedsetv1.RevisionHashVersion, revisionHashVersion(&got))

	result, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err, "child reconciliation should succeed")
	require.NotZero(t, result.RequeueAfter, "empty creations must request the pass that grows them")
	require.NoError(t, fakeClient.List(ctx, &initialLWSList))
	for _, lws := range initialLWSList.Items {
		assert.Zero(t, *lws.Spec.Replicas, "creation cannot start Pods from an unobserved request")
	}
	_, err = reconciler.Reconcile(ctx, request)
	require.NoError(t, err, "observed children can now scale to the current target")

	newRevision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	lwsManager := controller.NewLeaderWorkerSetManager(fakeClient)

	prefillInfo, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, newRevision, testControllerRolePrefill))
	require.NotNil(t, prefillInfo, "prefill LWS should exist")
	assert.Equal(t, 3, int(*prefillInfo.Spec.Replicas), "prefill replicas")

	decodeInfo, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, newRevision, testControllerRoleDecode))
	require.NotNil(t, decodeInfo, "decode LWS should exist")
	assert.Equal(t, 2, int(*decodeInfo.Spec.Replicas), "decode replicas")

	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))
	assert.Equal(t, disaggregatedsetv1.RevisionHashVersion, revisionHashVersion(&got))
}

func TestLegacyRevisionHashDoesNotTriggerRollout(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("legacy-hash", "default").
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	legacyRevision := disaggregatedsetutils.ComputeRevisionV1(disaggregatedSet.Spec.Roles)
	currentRevision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	require.NotEqual(t, legacyRevision, currentRevision, "the fixture must exercise a hash-generation change")

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		disaggregatedSet,
		createOldLeaderWorkerSet(disaggregatedSet, testControllerRolePrefill, legacyRevision, 2),
		createOldLeaderWorkerSet(disaggregatedSet, testControllerRoleDecode, legacyRevision, 2),
	).WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err)

	var lwsList leaderworkersetv1.LeaderWorkerSetList
	require.NoError(t, fakeClient.List(ctx, &lwsList))
	assert.Len(t, lwsList.Items, 2, "upgrading the controller must not create a new revision")
	for i := range lwsList.Items {
		assert.Equal(t, legacyRevision, lwsList.Items[i].Labels[disaggregatedsetv1.RevisionLabelKey])
	}

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))
	assert.Empty(t, revisionHashVersion(&got), "an existing unversioned set must remain on the legacy hash")
}

func TestLegacyRevisionHashRecreatesMissingLWSWithLegacyRevision(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("legacy-missing-lws", "default").
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	legacyRevision := disaggregatedsetutils.ComputeRevisionV1(disaggregatedSet.Spec.Roles)
	currentRevision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	require.NotEqual(t, legacyRevision, currentRevision, "the fixture must exercise a hash-generation change")

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		disaggregatedSet,
		createOldLeaderWorkerSet(disaggregatedSet, testControllerRolePrefill, legacyRevision, 2),
	).WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err)

	lwsManager := controller.NewLeaderWorkerSetManager(fakeClient)
	recreated, err := lwsManager.GetForRole(ctx, disaggregatedSet, 0, legacyRevision, testControllerRoleDecode)
	require.NoError(t, err)
	require.NotNil(t, recreated, "the missing role must be recreated under the resolved legacy revision")
	assert.Equal(t, legacyRevision, recreated.Labels[disaggregatedsetv1.RevisionLabelKey])

	incorrectlyVersioned, err := lwsManager.GetForRole(ctx, disaggregatedSet, 0, currentRevision, testControllerRoleDecode)
	require.NoError(t, err)
	assert.Nil(t, incorrectlyVersioned, "a legacy DisaggregatedSet must not create a current-version LWS")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))
	assert.Empty(t, revisionHashVersion(&got), "recreating a child must not migrate a legacy DisaggregatedSet")
}

func TestVersionedRevisionHashRoleReorderDoesNotTriggerRollout(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("role-reorder", "default").
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	revision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	prefill := createOldLeaderWorkerSet(disaggregatedSet, testControllerRolePrefill, revision, 2)
	decode := createOldLeaderWorkerSet(disaggregatedSet, testControllerRoleDecode, revision, 2)

	disaggregatedSet.Spec.Roles[0], disaggregatedSet.Spec.Roles[1] = disaggregatedSet.Spec.Roles[1], disaggregatedSet.Spec.Roles[0]

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet, prefill, decode).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err)

	var lwsList leaderworkersetv1.LeaderWorkerSetList
	require.NoError(t, fakeClient.List(ctx, &lwsList))
	require.Len(t, lwsList.Items, 2, "reordering map-style roles must not create a new revision")
	for i := range lwsList.Items {
		assert.Equal(t, revision, lwsList.Items[i].Labels[disaggregatedsetv1.RevisionLabelKey])
	}
}

func TestVersionedRevisionHashRollsOutStartupPolicyChange(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("versioned-hash", "default").
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	oldRevision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	oldPrefill := createOldLeaderWorkerSet(disaggregatedSet, testControllerRolePrefill, oldRevision, 2)
	oldDecode := createOldLeaderWorkerSet(disaggregatedSet, testControllerRoleDecode, oldRevision, 2)

	disaggregatedSet.Spec.Roles[0].Spec.StartupPolicy = leaderworkersetv1.LeaderReadyStartupPolicy
	newRevision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	require.NotEqual(t, oldRevision, newRevision)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet, oldPrefill, oldDecode).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err)

	lwsManager := controller.NewLeaderWorkerSetManager(fakeClient)
	for _, role := range []string{testControllerRolePrefill, testControllerRoleDecode} {
		created, getErr := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, newRevision, role))
		require.NoError(t, getErr)
		require.NotNil(t, created, "v2 should create the new revision for role %s", role)
	}
}

func TestScalingWithoutRollingUpdate(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("scale-test", "default").
		WithRole(testControllerRolePrefill, 5, "nginx:1.0").
		WithRole(testControllerRoleDecode, 4, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	revision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)

	prefillRS := createOldLeaderWorkerSet(disaggregatedSet, testControllerRolePrefill, revision, 3)
	decodeRS := createOldLeaderWorkerSet(disaggregatedSet, testControllerRoleDecode, revision, 2)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet, prefillRS, decodeRS).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "Reconcile should succeed")

	lwsManager := controller.NewLeaderWorkerSetManager(fakeClient)

	prefillInfo, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, revision, testControllerRolePrefill))
	require.NotNil(t, prefillInfo, "prefill LWS should exist")
	assert.Equal(t, 5, int(*prefillInfo.Spec.Replicas), "prefill replicas should be scaled to 5")
	prefillInitial, ok := disaggregatedsetutils.GetInitialReplicas(prefillInfo)
	require.True(t, ok)
	assert.EqualValues(t, 5, prefillInitial, "replica-only scaling must update the revision's initial replicas")

	decodeInfo, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, revision, testControllerRoleDecode))
	require.NotNil(t, decodeInfo, "decode LWS should exist")
	assert.Equal(t, 4, int(*decodeInfo.Spec.Replicas), "decode replicas should be scaled to 4")
	decodeInitial, ok := disaggregatedsetutils.GetInitialReplicas(decodeInfo)
	require.True(t, ok)
	assert.EqualValues(t, 4, decodeInitial, "replica-only scaling must update the revision's initial replicas")
}

// createSliceLWS builds an LWS for a specific slice using the real name/label
// helpers, so its name and slice label match what the controller generates.
func createSliceLWS(disaggregatedSet *disaggregatedsetv1.DisaggregatedSet, slice int, role, revision string) *leaderworkersetv1.LeaderWorkerSet {
	return wrappers.BuildBasicLeaderWorkerSet(disaggregatedsetutils.GenerateName(disaggregatedSet.Name, slice, revision, role), disaggregatedSet.Namespace).
		Labels(disaggregatedsetutils.GenerateLabels(disaggregatedSet.Name, slice, revision, role)).
		Replica(2).
		Size(1).
		StatusReplicas(2).
		ReadyReplicas(2).
		OwnerReference(metav1.OwnerReference{
			APIVersion: disaggregatedsetv1.GroupVersion.String(),
			Kind:       "DisaggregatedSet",
			Name:       disaggregatedSet.Name,
			UID:        disaggregatedSet.UID,
			Controller: ptr.To(true),
		}).
		WorkerTemplateSpec(corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "nginx:1.0"}}}).
		Obj()
}

func TestSlicesCreateOneSetPerSlice(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("multi-slice", "default").
		Slices(2).
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 3, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	for range 2 { // Create empty children, then scale from their observed state.
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
		require.NoError(t, err, "Reconcile should succeed")
	}

	revision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	lwsManager := controller.NewLeaderWorkerSetManager(fakeClient)

	for slice := range 2 {
		prefill, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, slice, revision, testControllerRolePrefill))
		require.NotNil(t, prefill, "prefill LWS should exist for slice %d", slice)
		assert.Equal(t, 2, int(*prefill.Spec.Replicas), "prefill replicas slice %d", slice)
		assert.Equal(t, strconv.Itoa(slice), prefill.Labels[disaggregatedsetv1.SliceLabelKey], "slice label slice %d", slice)

		decode, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, slice, revision, testControllerRoleDecode))
		require.NotNil(t, decode, "decode LWS should exist for slice %d", slice)
		assert.Equal(t, 3, int(*decode.Spec.Replicas), "decode replicas slice %d", slice)
	}

	var all leaderworkersetv1.LeaderWorkerSetList
	require.NoError(t, fakeClient.List(ctx, &all))
	assert.Len(t, all.Items, 4, "should create slices*roles LWS")
}

func TestSlicesScaleDownDeletesRemovedSlice(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	// Desired slices = 1, but slice 1's LWS already exist (as if slices was 2).
	disaggregatedSet := wrappers.BuildDisaggregatedSet("scale-slice", "default").
		Slices(1).
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	revision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		disaggregatedSet,
		createSliceLWS(disaggregatedSet, 0, testControllerRolePrefill, revision),
		createSliceLWS(disaggregatedSet, 0, testControllerRoleDecode, revision),
		createSliceLWS(disaggregatedSet, 1, testControllerRolePrefill, revision),
		createSliceLWS(disaggregatedSet, 1, testControllerRoleDecode, revision),
	).WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "Reconcile should succeed")

	lwsManager := controller.NewLeaderWorkerSetManager(fakeClient)

	// Slice 0 is kept.
	s0, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, revision, testControllerRolePrefill))
	require.NotNil(t, s0, "slice 0 prefill should be kept")

	// Slice 1 (>= desired) is deleted.
	s1p, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 1, revision, testControllerRolePrefill))
	assert.Nil(t, s1p, "slice 1 prefill should be deleted")
	s1d, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 1, revision, testControllerRoleDecode))
	assert.Nil(t, s1d, "slice 1 decode should be deleted")
}

// TestStatusPopulatedOnFreshDeployment: a fresh DisaggregatedSet has just created its
// LWS objects, which have not yet reported any ready/updated replicas. Status should
// reflect that with zero counts per role, not stay empty (#868).
func TestStatusPopulatedOnFreshDeployment(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("fresh-status", "default").
		WithRole(testControllerRolePrefill, 3, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "revision initialization should succeed")
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "child reconciliation should succeed")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))

	require.Len(t, got.Status.RoleStatuses, 2, "one RoleStatus per role")
	assert.Equal(t, testControllerRolePrefill, got.Status.RoleStatuses[0].Name, "RoleStatuses order matches spec.roles")
	assert.Equal(t, testControllerRoleDecode, got.Status.RoleStatuses[1].Name, "RoleStatuses order matches spec.roles")
	for _, rs := range got.Status.RoleStatuses {
		assert.Zero(t, rs.Replicas, "freshly created LWS has not reported replicas yet")
		assert.Zero(t, rs.ReadyReplicas)
		assert.Zero(t, rs.UpdatedReplicas)
	}

	assert.Equal(t, got.Generation, got.Status.ObservedGeneration, "observedGeneration should track .metadata.generation")

	cond := meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing))
	require.NotNil(t, cond, "Progressing condition should be set")
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetAvailable)), "Available should not be set yet")
}

// TestStatusRoleCountsAggregateFromOwnedLWS: roleStatuses sums replicas/ready/updated
// from the LWS objects each role owns (#868).
func TestStatusRoleCountsAggregateFromOwnedLWS(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("ready-status", "default").
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	revision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)

	readyLWS := func(role string) *leaderworkersetv1.LeaderWorkerSet {
		return wrappers.BuildBasicLeaderWorkerSet(disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, revision, role), disaggregatedSet.Namespace).
			Labels(disaggregatedsetutils.GenerateLabels(disaggregatedSet.Name, 0, revision, role)).
			Replica(2).
			Size(1).
			StatusReplicas(2).
			ReadyReplicas(2).
			UpdatedReplicas(2).
			OwnerReference(metav1.OwnerReference{
				APIVersion: disaggregatedsetv1.GroupVersion.String(),
				Kind:       "DisaggregatedSet",
				Name:       disaggregatedSet.Name,
				UID:        disaggregatedSet.UID,
				Controller: ptr.To(true),
			}).
			WorkerTemplateSpec(corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "nginx:1.0"}}}).
			Obj()
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		disaggregatedSet,
		readyLWS(testControllerRolePrefill),
		readyLWS(testControllerRoleDecode),
	).WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "Reconcile should succeed")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))

	require.Len(t, got.Status.RoleStatuses, 2)
	for _, rs := range got.Status.RoleStatuses {
		assert.EqualValues(t, 2, rs.Replicas, "role %s replicas", rs.Name)
		assert.EqualValues(t, 2, rs.ReadyReplicas, "role %s readyReplicas", rs.Name)
		assert.EqualValues(t, 2, rs.UpdatedReplicas, "role %s updatedReplicas", rs.Name)
	}

	cond := meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetAvailable))
	require.NotNil(t, cond, "Available condition should be set once every role is at its desired count, ready and updated")
	assert.Equal(t, metav1.ConditionTrue, cond.Status)

	progressing := meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing))
	if progressing != nil {
		assert.Equal(t, metav1.ConditionFalse, progressing.Status, "Progressing must not also be true once Available")
	}
}

// TestStatusProgressingWhenUnderDesiredCount: a role whose running replicas are all
// ready and updated is still Progressing if it hasn't reached its *desired* replica
// count yet — internal consistency alone isn't enough to call it Available.
func TestStatusProgressingWhenUnderDesiredCount(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("under-scaled", "default").
		WithRole(testControllerRolePrefill, 3, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	revision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)

	// prefill wants 3 but only 1 has come up so far; decode is fully at its desired 2.
	partialLWS := func(role string, replicas int32) *leaderworkersetv1.LeaderWorkerSet {
		return wrappers.BuildBasicLeaderWorkerSet(disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, revision, role), disaggregatedSet.Namespace).
			Labels(disaggregatedsetutils.GenerateLabels(disaggregatedSet.Name, 0, revision, role)).
			Replica(int(replicas)).
			Size(1).
			StatusReplicas(replicas).
			ReadyReplicas(replicas).
			UpdatedReplicas(replicas).
			OwnerReference(metav1.OwnerReference{
				APIVersion: disaggregatedsetv1.GroupVersion.String(),
				Kind:       "DisaggregatedSet",
				Name:       disaggregatedSet.Name,
				UID:        disaggregatedSet.UID,
				Controller: ptr.To(true),
			}).
			WorkerTemplateSpec(corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "nginx:1.0"}}}).
			Obj()
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		disaggregatedSet,
		partialLWS(testControllerRolePrefill, 1),
		partialLWS(testControllerRoleDecode, 2),
	).WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "Reconcile should succeed")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))

	progressing := meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing))
	require.NotNil(t, progressing, "under-desired-count role should keep the set Progressing")
	assert.Equal(t, metav1.ConditionTrue, progressing.Status)
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetAvailable)), "Available must not be set while prefill is under its desired count")
}

// TestStatusAvailableWhenPausedAtZero: the documented all-roles-zero pause state
// (XValidation on DisaggregatedSetSpec) should read as Available once fully
// drained, not stuck Progressing forever just because desired is 0.
func TestStatusAvailableWhenPausedAtZero(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("paused", "default").
		WithRole(testControllerRolePrefill, 0, "nginx:1.0").
		WithRole(testControllerRoleDecode, 0, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "Reconcile should succeed")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))

	cond := meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetAvailable))
	require.NotNil(t, cond, "a fully-drained, all-roles-zero DisaggregatedSet should be Available, not stuck Progressing")
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
}

// TestStatusUsesScalerTargetForExternalRoles: for a role with scaling.mode:
// External, the effective desired count comes from its DisaggregatedSetRoleScaler,
// not the role's inline spec.replicas (which is documented as ignored in that
// mode). Comparing against the ignored inline value would leave the role stuck
// Progressing forever even once it's fully satisfied at its real, scaler-driven
// target (Copilot review on #980).
func TestStatusUsesScalerTargetForExternalRoles(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("external-scaling", "default").
		WithRole(testControllerRolePrefill, 5, "nginx:1.0"). // inline 5 must be ignored: External mode.
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	disaggregatedSet.Spec.Roles[0].Scaling = &disaggregatedsetv1.RoleScaling{Mode: disaggregatedsetv1.RoleScalingExternal}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}, &disaggregatedsetv1.DisaggregatedSetRoleScaler{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "first reconcile should succeed")

	revision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	lwsManager := controller.NewLeaderWorkerSetManager(fakeClient)

	prefillLWS, err := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, revision, testControllerRolePrefill))
	require.NoError(t, err)
	require.NotNil(t, prefillLWS)
	require.Zero(t, *prefillLWS.Spec.Replicas)
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(disaggregatedSet)})
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(prefillLWS), prefillLWS))
	require.EqualValues(t, 1, *prefillLWS.Spec.Replicas, "a fresh External role must scale to the scaler-seeded target (1), not the ignored inline replicas (5)")

	// Simulate the LWS reporting itself fully ready/updated at that scaler-driven target.
	prefillLWS.Status.Replicas, prefillLWS.Status.ReadyReplicas, prefillLWS.Status.UpdatedReplicas = 1, 1, 1
	require.NoError(t, fakeClient.Status().Update(ctx, prefillLWS))

	decodeLWS, err := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, revision, testControllerRoleDecode))
	require.NoError(t, err)
	require.NotNil(t, decodeLWS)
	decodeLWS.Status.Replicas, decodeLWS.Status.ReadyReplicas, decodeLWS.Status.UpdatedReplicas = 2, 2, 2
	require.NoError(t, fakeClient.Status().Update(ctx, decodeLWS))

	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "second reconcile should succeed")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))

	cond := meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetAvailable))
	require.NotNil(t, cond, "Available should be set once the External role is ready at its scaler-driven target (1), not stuck Progressing by comparing against the ignored inline replicas (5)")
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
}

// TestStatusProgressingWhenExternalRoleScalerMissing: an External role whose
// generated scaler name collides with a foreign, non-owned
// DisaggregatedSetRoleScaler is left out of the scalers map entirely (the
// ScalerManager declines to adopt it — same class of name-collision issue as
// #981 for LWS). Its target is then genuinely unknown, so status must read
// Progressing rather than falling back to a literal 0 that could spuriously
// match a role that also happens to have 0 actual replicas (Copilot review
// on #980).
func TestStatusProgressingWhenExternalRoleScalerMissing(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("scaler-collision", "default").
		WithRole(testControllerRolePrefill, 1, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	disaggregatedSet.Spec.Roles[0].Scaling = &disaggregatedsetv1.RoleScaling{Mode: disaggregatedsetv1.RoleScalingExternal}

	// A scaler already occupies the name this role would generate, but it's
	// owned by a different DisaggregatedSet UID — ScalerManager won't adopt it.
	foreignScaler := &disaggregatedsetv1.DisaggregatedSetRoleScaler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      controller.ScalerName(disaggregatedSet.Name, testControllerRolePrefill),
			Namespace: disaggregatedSet.Namespace,
			Labels: map[string]string{
				disaggregatedsetv1.SetNameLabelKey: disaggregatedSet.Name,
				disaggregatedsetv1.RoleLabelKey:    testControllerRolePrefill,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: disaggregatedsetv1.GroupVersion.String(),
				Kind:       "DisaggregatedSet",
				Name:       "some-other-ds",
				UID:        "some-other-uid",
				Controller: ptr.To(true),
			}},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet, foreignScaler).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}, &disaggregatedsetv1.DisaggregatedSetRoleScaler{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "Reconcile should succeed even though the scaler couldn't be created")
	assert.NotZero(t, result.RequeueAfter, "the controller must retry until every role target is known")

	revision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	desiredLWSName := disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, revision, testControllerRolePrefill)
	var desiredLWS leaderworkersetv1.LeaderWorkerSet
	err = fakeClient.Get(ctx, types.NamespacedName{Name: desiredLWSName, Namespace: disaggregatedSet.Namespace}, &desiredLWS)
	require.True(t, apierrors.IsNotFound(err), "an unknown target must prevent creation of the desired-revision LWS")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))

	progressing := meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing))
	require.NotNil(t, progressing, "a role with an unknown (missing/uncreatable) scaler target must read Progressing")
	assert.Equal(t, metav1.ConditionTrue, progressing.Status)
	assert.Equal(t, "ReplicaTargetsUnresolved", progressing.Reason)
	assert.Equal(t, "DisaggregatedSetRoleScaler could not be created or adopted for roles: prefill", progressing.Message)
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetAvailable)), "must not read Available just because the role also has 0 actual replicas")

	// An existing old revision must also remain untouched while the target is
	// unknown: in particular, it must not be prepared for or advanced through a rollout.
	oldLWS := createOldLeaderWorkerSet(disaggregatedSet, testControllerRolePrefill, "old12345", 3)
	require.NoError(t, fakeClient.Create(ctx, oldLWS))

	result, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	var storedOld leaderworkersetv1.LeaderWorkerSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: oldLWS.Name, Namespace: oldLWS.Namespace}, &storedOld))
	require.NotNil(t, storedOld.Spec.Replicas)
	assert.EqualValues(t, 3, *storedOld.Spec.Replicas, "the old revision must not be drained")
	_, hasInitialReplicas := storedOld.Annotations[disaggregatedsetv1.InitialReplicasAnnotationKey]
	assert.False(t, hasInitialReplicas, "the old revision must not be mutated while its replacement target is unknown")

	err = fakeClient.Get(ctx, types.NamespacedName{Name: desiredLWSName, Namespace: disaggregatedSet.Namespace}, &desiredLWS)
	require.True(t, apierrors.IsNotFound(err), "the desired-revision LWS must remain absent")
}

// TestStatusDropsRemovedRoleEvenWhileItsLWSStillDrains: roleStatuses mirrors the
// current spec.roles contract (RoleStatuses doc, #868 review). Removing a role
// from spec.roles must drop it from status.roleStatuses on the very next reconcile,
// even though its old LWS is not itself deleted by this reconcile (nothing currently
// scales down or removes a removed role's leftover LWS; that lifecycle gap is
// pre-existing and out of scope here) — status must not keep reporting a role the
// user no longer asked for.
func TestStatusDropsRemovedRoleEvenWhileItsLWSStillDrains(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("role-removal", "default").
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		WithRole("extra", 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "Reconcile should succeed")

	var got disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))
	require.Len(t, got.Status.RoleStatuses, 3, "all three roles should be reported before removal")

	oldRevision := disaggregatedsetutils.ComputeRevision(got.Spec.Roles)
	extraLWSName := disaggregatedsetutils.GenerateName(got.Name, 0, oldRevision, "extra")

	// Remove "extra" from spec.roles, simulating a user edit.
	got.Spec.Roles = got.Spec.Roles[:2]
	require.NoError(t, fakeClient.Update(ctx, &got))

	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "Reconcile should succeed")

	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &got))
	require.Len(t, got.Status.RoleStatuses, 2, "removed role must disappear from roleStatuses")
	for _, rs := range got.Status.RoleStatuses {
		assert.NotEqual(t, "extra", rs.Name, "removed role must not reappear in roleStatuses")
	}

	// The old role's LWS is still there — status dropping it is a status-contract
	// choice, not a side effect of the LWS actually being gone.
	extraLWS, _ := controller.NewLeaderWorkerSetManager(fakeClient).Get(ctx, &got, extraLWSName)
	assert.NotNil(t, extraLWS, "removed role's old LWS is expected to still exist; this test pins the status contract, not cleanup")
}

func TestSlicesIncreaseWithRolloutNotBlocked(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("slice-rollout", "default").
		Slices(2).
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	targetRevision := disaggregatedsetutils.ComputeRevision(disaggregatedSet.Spec.Roles)
	oldRevision := "oldrev01"
	require.NotEqual(t, oldRevision, targetRevision)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		disaggregatedSet,
		createOldLeaderWorkerSet(disaggregatedSet, testControllerRolePrefill, oldRevision, 2),
		createOldLeaderWorkerSet(disaggregatedSet, testControllerRoleDecode, oldRevision, 2),
	).WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "Reconcile should succeed")

	lwsManager := controller.NewLeaderWorkerSetManager(fakeClient)

	// Slice 0 rolls toward the new revision.
	s0, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 0, targetRevision, testControllerRolePrefill))
	require.NotNil(t, s0, "slice 0 should start rolling to the new revision")

	// The sibling slice is reconciled independently while slice 0 is rolling.
	s1, _ := lwsManager.Get(ctx, disaggregatedSet, disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 1, targetRevision, testControllerRolePrefill))
	require.NotNil(t, s1, "slice 1 should be created at the new revision without blocking")
}

func TestDisaggregatedSetDeletingDoesNotReconcile(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("deleting-ds", "default").
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)
	disaggregatedSet.Spec.Roles[0].Scaling = &disaggregatedsetv1.RoleScaling{Mode: disaggregatedsetv1.RoleScalingExternal}
	disaggregatedSet.Finalizers = []string{"test/hold"}
	now := metav1.Now()
	disaggregatedSet.DeletionTimestamp = &now

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}, &disaggregatedsetv1.DisaggregatedSetRoleScaler{}).Build()
	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	res, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, res)

	var lwsList leaderworkersetv1.LeaderWorkerSetList
	require.NoError(t, fakeClient.List(ctx, &lwsList, client.InNamespace(disaggregatedSet.Namespace)))
	require.Empty(t, lwsList.Items, "no LWS objects should be created for deleting DisaggregatedSet")

	var scalers disaggregatedsetv1.DisaggregatedSetRoleScalerList
	require.NoError(t, fakeClient.List(ctx, &scalers, client.InNamespace(disaggregatedSet.Namespace)))
	require.Empty(t, scalers.Items, "no scalers should be created for deleting DisaggregatedSet")

	var stored disaggregatedsetv1.DisaggregatedSet
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}, &stored))
	assert.Empty(t, stored.Status.RoleStatuses)
	assert.Empty(t, stored.Status.Conditions)
}

func TestDisaggregatedSetReconcilerInitializesMetrics(t *testing.T) {
	scheme := wrappers.DisaggregatedSetTestScheme()
	ds := wrappers.BuildDisaggregatedSet("metrics-init", "default").
		WithRole(testControllerRolePrefill, 1, "nginx:1.0").
		Obj()
	metrics.ClearDisaggregatedSet(ds.Namespace, ds.Name)
	t.Cleanup(func() { metrics.ClearDisaggregatedSet(ds.Namespace, ds.Name) })
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ds).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()

	_, err := newTestDisaggregatedSetReconciler(fakeClient, scheme).Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)})
	require.NoError(t, err)

	// DeleteLabelValues reports whether the series existed.
	for name, existed := range map[string]bool{
		"slice_rollouts_started_total":                      metrics.DisaggregatedSetSliceRolloutsStartedTotal.DeleteLabelValues(ds.Namespace, ds.Name),
		"slice_rollouts_completed_total":                    metrics.DisaggregatedSetSliceRolloutsCompletedTotal.DeleteLabelValues(ds.Namespace, ds.Name),
		"rollout_recovery_steps_total BootstrapSurge":       metrics.DisaggregatedSetRolloutRecoveryStepsTotal.DeleteLabelValues(ds.Namespace, ds.Name, metrics.RecoveryStepReasonBootstrapSurge),
		"rollout_recovery_steps_total AvailabilityFallback": metrics.DisaggregatedSetRolloutRecoveryStepsTotal.DeleteLabelValues(ds.Namespace, ds.Name, metrics.RecoveryStepReasonAvailabilityFallback),
		"rollout_recovery_steps_total ZeroTargetRelease":    metrics.DisaggregatedSetRolloutRecoveryStepsTotal.DeleteLabelValues(ds.Namespace, ds.Name, metrics.RecoveryStepReasonZeroTargetRelease),
	} {
		assert.True(t, existed, "the DisaggregatedSet has no %s series", name)
	}
}

func TestCleanupRemovedSlicesSkipsDeletingLWS(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("scale-down-slice", "default").
		Slices(1).
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		WithRole(testControllerRoleDecode, 2, "nginx:1.0").
		Obj()
	markCurrentRevisionHash(disaggregatedSet)

	oldRevision := "testrev1"
	lwsSlice1 := createOldLeaderWorkerSet(disaggregatedSet, testControllerRolePrefill, oldRevision, 2)
	lwsSlice1.Name = disaggregatedsetutils.GenerateName(disaggregatedSet.Name, 1, oldRevision, testControllerRolePrefill)
	lwsSlice1.Labels[disaggregatedsetv1.SliceLabelKey] = "1"
	lwsSlice1.Finalizers = []string{"test/hold"}
	now := metav1.Now()
	lwsSlice1.DeletionTimestamp = &now

	deleteCalls := 0
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(disaggregatedSet, lwsSlice1).
		WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteCalls++
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	recorder := events.NewFakeRecorder(100)
	reconciler := controller.NewDisaggregatedSetReconciler(fakeClient, scheme, recorder)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err)

	assert.Zero(t, deleteCalls)
	for len(recorder.Events) > 0 {
		event := <-recorder.Events
		assert.NotContains(t, event, controller.EventReasonLWSDeleted)
	}
}

func TestReconcileUpdateStatusPendingReplicaGroupsRequeues(t *testing.T) {
	ctx := context.Background()
	scheme := wrappers.DisaggregatedSetTestScheme()

	disaggregatedSet := wrappers.BuildDisaggregatedSet("pending-requeue-ds", "default").
		WithRole(testControllerRolePrefill, 2, "nginx:1.0").
		Obj()
	disaggregatedSet.Spec.Slices = ptr.To[int32](0)
	markCurrentRevisionHash(disaggregatedSet)
	disaggregatedSet.Spec.Roles[0].SubRoles = []disaggregatedsetv1.DisaggregatedSubRoleSpec{
		{Name: "a", Replicas: ptr.To[int32](1)},
		{Name: "b", Replicas: ptr.To[int32](1)},
	}

	oldRevision := "testrev"
	lws := createOldLeaderWorkerSet(disaggregatedSet, testControllerRolePrefill, oldRevision, 2)
	lws.UID = "test-lws-uid"
	lws.Finalizers = []string{"test-finalizer"}
	if lws.Annotations == nil {
		lws.Annotations = make(map[string]string)
	}
	lws.Annotations["disaggregatedset.x-k8s.io/subrole-replicas"] = `{"a":1,"b":1}`

	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		disaggregatedSet,
		lws,
	).WithStatusSubresource(&disaggregatedsetv1.DisaggregatedSet{}, &leaderworkersetv1.LeaderWorkerSet{}).Build()
	require.NoError(t, base.Delete(ctx, lws))

	// Intercept Get on LeaderWorkerSet to simulate informer delay where the replica group observer
	// cannot read the LWS, causing errReplicaGroupsPending during updateStatus.
	fakeClient := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*leaderworkersetv1.LeaderWorkerSet); ok {
				return apierrors.NewNotFound(leaderworkersetv1.GroupVersion.WithResource("leaderworkersets").GroupResource(), key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	reconciler := newTestDisaggregatedSetReconciler(fakeClient, scheme)

	res, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: disaggregatedSet.Name, Namespace: disaggregatedSet.Namespace}})
	require.NoError(t, err, "replica groups pending during status observation must requeue without controller error")
	assert.Equal(t, ctrl.Result{RequeueAfter: time.Second}, res)
}
