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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	revisionutils "sigs.k8s.io/lws/pkg/utils/revision"
	"sigs.k8s.io/lws/test/wrappers"
)

// lwsStatusHashGroupSize is the group size used by the hash-identity fixtures.
// It is greater than 1 so that leader pods carry the group-ready readiness gate.
const lwsStatusHashGroupSize = 2

// lwsStatusHashLWS builds a hash-identity LeaderWorkerSet.
func lwsStatusHashLWS(replicas int) *leaderworkerset.LeaderWorkerSet {
	lws := wrappers.BuildLeaderWorkerSet("default").Replica(replicas).Size(lwsStatusHashGroupSize).Obj()
	lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
	lws.UID = types.UID("lws-uid")
	return lws
}

func TestGetLeaderDeployment(t *testing.T) {
	lws := lwsStatusHashLWS(2)
	existing := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: lws.Name, Namespace: lws.Namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
	}

	tests := []struct {
		name    string
		objs    []client.Object
		funcs   interceptor.Funcs
		wantNil bool
		wantErr bool
	}{
		{
			name: "leader deployment exists, it is returned",
			objs: []client.Object{existing},
		},
		{
			name:    "leader deployment missing, nil is returned without an error",
			wantNil: true,
		},
		{
			name: "non NotFound errors are propagated",
			funcs: interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return apierrors.NewInternalError(errors.New("boom"))
				},
			},
			wantNil: true,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reconciler, _ := lwsStatusNewReconcilerWithInterceptor(t, tc.funcs, tc.objs...)
			deploy, err := reconciler.getLeaderDeployment(context.Background(), lws)
			if tc.wantErr != (err != nil) {
				t.Fatalf("getLeaderDeployment() error = %v, wantErr %t", err, tc.wantErr)
			}
			if tc.wantNil {
				if deploy != nil {
					t.Fatalf("getLeaderDeployment() = %v, want nil", deploy)
				}
				return
			}
			if deploy == nil {
				t.Fatal("getLeaderDeployment() = nil, want a deployment")
			}
			if *deploy.Spec.Replicas != 2 {
				t.Errorf("getLeaderDeployment() replicas = %d, want 2", *deploy.Spec.Replicas)
			}
		})
	}
}

func TestSSAWithDeployment(t *testing.T) {
	ctx := context.Background()
	lws := lwsStatusHashLWS(3)
	reconciler, k8sClient := lwsStatusNewReconciler(t, lws)

	if err := reconciler.SSAWithDeployment(ctx, lws, "rev-1"); err != nil {
		t.Fatalf("SSAWithDeployment() unexpected error: %v", err)
	}

	var deploy appsv1.Deployment
	key := types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}
	if err := k8sClient.Get(ctx, key, &deploy); err != nil {
		t.Fatalf("reading back the leader deployment: %v", err)
	}
	if *deploy.Spec.Replicas != 3 {
		t.Errorf("leader deployment replicas = %d, want 3", *deploy.Spec.Replicas)
	}
	if got := revisionutils.GetRevisionKey(&deploy); got != "rev-1" {
		t.Errorf("leader deployment revision key = %q, want %q", got, "rev-1")
	}
	if got := deploy.Spec.Template.Spec.Subdomain; got != lws.Name {
		t.Errorf("leader pod template subdomain = %q, want %q", got, lws.Name)
	}
	// Size > 1 means the group-ready gate paces the rollout.
	wantGates := []corev1.PodReadinessGate{{ConditionType: leaderworkerset.GroupReadyConditionType}}
	if diff := cmp.Diff(wantGates, deploy.Spec.Template.Spec.ReadinessGates); diff != "" {
		t.Errorf("unexpected readiness gates (-want +got):\n%s", diff)
	}
	if got := deploy.Spec.Template.Annotations[leaderworkerset.GroupIdentityAnnotationKey]; got != string(leaderworkerset.GroupIdentityHash) {
		t.Errorf("group identity annotation = %q, want %q", got, leaderworkerset.GroupIdentityHash)
	}
	owner := metav1.GetControllerOf(&deploy)
	if owner == nil || owner.Kind != "LeaderWorkerSet" || owner.Name != lws.Name {
		t.Errorf("leader deployment controller owner = %+v, want the leaderworkerset", owner)
	}

	// Re-applying converges the existing object.
	if err := reconciler.SSAWithDeployment(ctx, lws, "rev-2"); err != nil {
		t.Fatalf("SSAWithDeployment() second apply unexpected error: %v", err)
	}
	if err := k8sClient.Get(ctx, key, &deploy); err != nil {
		t.Fatalf("reading back the leader deployment: %v", err)
	}
	if got := revisionutils.GetRevisionKey(&deploy); got != "rev-2" {
		t.Errorf("leader deployment revision key after re-apply = %q, want %q", got, "rev-2")
	}
}

func TestSSAWithDeploymentOwnerReferenceError(t *testing.T) {
	// A scheme without the LWS types cannot resolve the owner GVK.
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("building scheme: %v", err)
	}
	reconciler := &LeaderWorkerSetReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme: scheme,
		Record: fakeEventRecorder{},
	}

	if err := reconciler.SSAWithDeployment(context.Background(), lwsStatusHashLWS(2), "rev-1"); err == nil {
		t.Fatal("SSAWithDeployment() error = nil, want an error for the unregistered owner type")
	}
}

func TestUpdateStatusHash(t *testing.T) {
	tests := []struct {
		name                string
		deployStatus        appsv1.DeploymentStatus
		wantAvailable       bool
		wantReadyReplicas   int32
		wantUpdatedReplicas int32
		wantConditions      []string
		// staleUpdateInProgress starts the set with UpdateInProgress=True.
		staleUpdateInProgress bool
	}{
		{
			name: "deployment fully rolled out, the set is Available",
			deployStatus: appsv1.DeploymentStatus{
				Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2,
			},
			wantAvailable:       true,
			wantReadyReplicas:   2,
			wantUpdatedReplicas: 2,
			wantConditions:      []string{string(leaderworkerset.LeaderWorkerSetAvailable)},
		},
		{
			name: "deployment still has old pods, the set is UpdateInProgress",
			deployStatus: appsv1.DeploymentStatus{
				Replicas: 3, ReadyReplicas: 2, UpdatedReplicas: 2,
			},
			wantAvailable:       false,
			wantReadyReplicas:   2,
			wantUpdatedReplicas: 2,
			// updateStatusHash asks for both UpdateInProgress and Progressing
			// here, and both land in the same reconcile.
			wantConditions: []string{
				string(leaderworkerset.LeaderWorkerSetProgressing),
				string(leaderworkerset.LeaderWorkerSetUpdateInProgress),
			},
		},
		{
			name: "deployment is scaling up, the set is only Progressing",
			deployStatus: appsv1.DeploymentStatus{
				Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1,
			},
			wantAvailable:       false,
			wantReadyReplicas:   1,
			wantUpdatedReplicas: 1,
			wantConditions:      []string{string(leaderworkerset.LeaderWorkerSetProgressing)},
		},
		{
			name: "all pods updated but not ready yet, the set is only Progressing",
			deployStatus: appsv1.DeploymentStatus{
				Replicas: 2, ReadyReplicas: 0, UpdatedReplicas: 2,
			},
			wantAvailable:       false,
			wantReadyReplicas:   0,
			wantUpdatedReplicas: 2,
			wantConditions:      []string{string(leaderworkerset.LeaderWorkerSetProgressing)},
		},
		{
			name: "a finished rollout clears UpdateInProgress while groups are not ready",
			deployStatus: appsv1.DeploymentStatus{
				Replicas: 2, ReadyReplicas: 0, UpdatedReplicas: 2,
			},
			staleUpdateInProgress: true,
			wantAvailable:         false,
			wantReadyReplicas:     0,
			wantUpdatedReplicas:   2,
			wantConditions:        []string{string(leaderworkerset.LeaderWorkerSetProgressing)},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lws := lwsStatusHashLWS(2)
			lws.Generation = 4
			if tc.staleUpdateInProgress {
				lws.Status.Conditions = []metav1.Condition{makeCondition(leaderworkerset.LeaderWorkerSetUpdateInProgress, lws)}
			}
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: lws.Name, Namespace: lws.Namespace},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
				Status:     tc.deployStatus,
			}
			reconciler, k8sClient := lwsStatusNewReconciler(t, lws, deploy)

			available, err := reconciler.updateStatusHash(context.Background(), lws, "", false)
			if err != nil {
				t.Fatalf("updateStatusHash() unexpected error: %v", err)
			}
			if available != tc.wantAvailable {
				t.Errorf("updateStatusHash() = %t, want %t", available, tc.wantAvailable)
			}

			var persisted leaderworkerset.LeaderWorkerSet
			if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &persisted); err != nil {
				t.Fatalf("reading back the leaderworkerset: %v", err)
			}
			if persisted.Status.Replicas != tc.deployStatus.Replicas {
				t.Errorf("persisted status.replicas = %d, want %d", persisted.Status.Replicas, tc.deployStatus.Replicas)
			}
			if persisted.Status.ReadyReplicas != tc.wantReadyReplicas {
				t.Errorf("persisted status.readyReplicas = %d, want %d", persisted.Status.ReadyReplicas, tc.wantReadyReplicas)
			}
			if persisted.Status.UpdatedReplicas != tc.wantUpdatedReplicas {
				t.Errorf("persisted status.updatedReplicas = %d, want %d", persisted.Status.UpdatedReplicas, tc.wantUpdatedReplicas)
			}
			if persisted.Status.ObservedGeneration != 4 {
				t.Errorf("persisted status.observedGeneration = %d, want 4", persisted.Status.ObservedGeneration)
			}
			if persisted.Status.HPAPodSelector == "" {
				t.Error("persisted status.hpaPodSelector is empty, want the leader pod selector")
			}
			if diff := cmp.Diff(tc.wantConditions, lwsStatusTrueConditionTypes(&persisted)); diff != "" {
				t.Errorf("unexpected persisted conditions (-want +got):\n%s", diff)
			}
		})
	}
}

func TestUpdateStatusHashDeploymentMissing(t *testing.T) {
	lws := lwsStatusHashLWS(2)
	reconciler, _ := lwsStatusNewReconciler(t, lws)

	if _, err := reconciler.updateStatusHash(context.Background(), lws, "", false); !apierrors.IsNotFound(err) {
		t.Fatalf("updateStatusHash() error = %v, want NotFound", err)
	}
}

func TestUpdateStatusHashNoWriteWhenUnchanged(t *testing.T) {
	lws := lwsStatusHashLWS(2)
	lws.Generation = 1
	lws.Status = leaderworkerset.LeaderWorkerSetStatus{
		Replicas:           2,
		ReadyReplicas:      2,
		UpdatedReplicas:    2,
		ObservedGeneration: 1,
		HPAPodSelector:     "leaderworkerset.sigs.k8s.io/name=test-sample,leaderworkerset.sigs.k8s.io/worker-index=0",
		Conditions: []metav1.Condition{{
			Type:               string(leaderworkerset.LeaderWorkerSetAvailable),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: 1,
			Reason:             "AllGroupsReady",
			Message:            "All replicas are ready",
			LastTransitionTime: metav1.Now(),
		}, {
			Type:               string(leaderworkerset.LeaderWorkerSetDegraded),
			Status:             metav1.ConditionFalse,
			ObservedGeneration: 1,
			Reason:             "AsExpected",
			Message:            "No replica has exhausted its restart budget",
			LastTransitionTime: metav1.Now(),
		}},
	}
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: lws.Name, Namespace: lws.Namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
		Status:     appsv1.DeploymentStatus{Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
	}

	statusWrites := 0
	reconciler, _ := lwsStatusNewReconcilerWithInterceptor(t, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			statusWrites++
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	}, lws, deploy)

	available, err := reconciler.updateStatusHash(context.Background(), lws, "", false)
	if err != nil {
		t.Fatalf("updateStatusHash() unexpected error: %v", err)
	}
	if !available {
		t.Error("updateStatusHash() = false, want true")
	}
	if statusWrites != 0 {
		t.Errorf("status was written %d times, want 0", statusWrites)
	}
}

func TestReconcileHash(t *testing.T) {
	ctx := context.Background()

	t.Run("first reconcile creates the revision, deployment and headless service", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		reconciler, k8sClient := lwsStatusNewReconciler(t, lws)

		result, err := reconciler.reconcileHash(ctx, lws)
		if err != nil {
			t.Fatalf("reconcileHash() unexpected error: %v", err)
		}
		if diff := cmp.Diff(time.Duration(0), result.RequeueAfter); diff != "" {
			t.Errorf("unexpected requeueAfter (-want +got):\n%s", diff)
		}

		key := types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}
		var deploy appsv1.Deployment
		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("leader deployment was not created: %v", err)
		}

		var revisions appsv1.ControllerRevisionList
		if err := k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace)); err != nil {
			t.Fatalf("listing revisions: %v", err)
		}
		if len(revisions.Items) != 1 {
			t.Fatalf("got %d controller revisions, want 1", len(revisions.Items))
		}
		if got, want := revisionutils.GetRevisionKey(&deploy), revisionutils.GetRevisionKey(&revisions.Items[0]); got != want {
			t.Errorf("leader deployment revision key = %q, want the created revision key %q", got, want)
		}

		var service corev1.Service
		if err := k8sClient.Get(ctx, key, &service); err != nil {
			t.Fatalf("headless service was not created: %v", err)
		}
		if service.Spec.ClusterIP != "None" {
			t.Errorf("service clusterIP = %q, want None", service.Spec.ClusterIP)
		}

		// The freshly created deployment reports an empty status, so the set is
		// still progressing.
		var persisted leaderworkerset.LeaderWorkerSet
		if err := k8sClient.Get(ctx, key, &persisted); err != nil {
			t.Fatalf("reading back the leaderworkerset: %v", err)
		}
		want := []string{string(leaderworkerset.LeaderWorkerSetProgressing)}
		if diff := cmp.Diff(want, lwsStatusTrueConditionTypes(&persisted)); diff != "" {
			t.Errorf("unexpected conditions (-want +got):\n%s", diff)
		}
	})

	t.Run("a second reconcile is idempotent and does not create another revision", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		reconciler, k8sClient := lwsStatusNewReconciler(t, lws)

		for i := range 2 {
			if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
				t.Fatalf("reconcileHash() call %d unexpected error: %v", i, err)
			}
		}

		var revisions appsv1.ControllerRevisionList
		if err := k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace)); err != nil {
			t.Fatalf("listing revisions: %v", err)
		}
		if len(revisions.Items) != 1 {
			t.Errorf("got %d controller revisions after two reconciles, want 1", len(revisions.Items))
		}
	})

	t.Run("leader deployment is being deleted, reconcile backs off", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		deletionTimestamp := metav1.NewTime(time.Unix(0, 0))
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:              lws.Name,
				Namespace:         lws.Namespace,
				DeletionTimestamp: &deletionTimestamp,
				Finalizers:        []string{"lws.sigs.k8s.io/test"},
			},
			Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
		}
		reconciler, _ := lwsStatusNewReconciler(t, lws, deploy)

		result, err := reconciler.reconcileHash(ctx, lws)
		if err != nil {
			t.Fatalf("reconcileHash() unexpected error: %v", err)
		}
		if result.RequeueAfter != 5*time.Second {
			t.Errorf("reconcileHash() requeueAfter = %v, want 5s", result.RequeueAfter)
		}
	})

	t.Run("template change creates a new revision and rolls it out to the deployment", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		reconciler, k8sClient := lwsStatusNewReconciler(t, lws)

		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() first call unexpected error: %v", err)
		}
		key := types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}
		var deploy appsv1.Deployment
		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("leader deployment was not created: %v", err)
		}
		firstRevisionKey := revisionutils.GetRevisionKey(&deploy)

		lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.Containers[0].Image = "nginx:updated"
		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() second call unexpected error: %v", err)
		}

		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("reading back the leader deployment: %v", err)
		}
		secondRevisionKey := revisionutils.GetRevisionKey(&deploy)
		if secondRevisionKey == firstRevisionKey {
			t.Errorf("leader deployment revision key = %q, want it to change after the template update", secondRevisionKey)
		}
		if got := deploy.Spec.Template.Spec.Containers[0].Image; got != "nginx:updated" {
			t.Errorf("leader pod template image = %q, want %q", got, "nginx:updated")
		}

		var revisions appsv1.ControllerRevisionList
		if err := k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace)); err != nil {
			t.Fatalf("listing revisions: %v", err)
		}
		if len(revisions.Items) != 2 {
			t.Errorf("got %d controller revisions, want 2 after a template update", len(revisions.Items))
		}
	})

	t.Run("rollback during an update reuses the revision of the previous template", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		reconciler, k8sClient := lwsStatusNewReconciler(t, lws)

		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() first call unexpected error: %v", err)
		}
		key := types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}
		var deploy appsv1.Deployment
		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("leader deployment was not created: %v", err)
		}
		firstRevisionKey := revisionutils.GetRevisionKey(&deploy)
		var revisions appsv1.ControllerRevisionList
		if err := k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace)); err != nil {
			t.Fatalf("listing revisions: %v", err)
		}
		if len(revisions.Items) != 1 {
			t.Fatalf("got %d controller revisions, want 1", len(revisions.Items))
		}
		firstRevisionName := revisions.Items[0].Name

		originalImage := lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.Containers[0].Image
		lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.Containers[0].Image = "nginx:updated"
		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() second call unexpected error: %v", err)
		}
		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("reading back the leader deployment: %v", err)
		}
		if got := revisionutils.GetRevisionKey(&deploy); got == firstRevisionKey {
			t.Fatalf("leader deployment revision key = %q, want it to change after the template update", got)
		}
		if err := k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace)); err != nil {
			t.Fatalf("listing revisions: %v", err)
		}
		if len(revisions.Items) != 2 {
			t.Fatalf("got %d controller revisions after the template update, want 2", len(revisions.Items))
		}
		// Revert before the deployment reports the update as done, so the first revision is still kept.
		lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.Containers[0].Image = originalImage
		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() third call unexpected error: %v", err)
		}

		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("reading back the leader deployment: %v", err)
		}
		if got := revisionutils.GetRevisionKey(&deploy); got != firstRevisionKey {
			t.Errorf("leader deployment revision key = %q, want the first revision key %q", got, firstRevisionKey)
		}
		if err := k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace), client.MatchingLabels{leaderworkerset.RevisionKey: firstRevisionKey}); err != nil {
			t.Fatalf("listing revisions: %v", err)
		}
		if len(revisions.Items) != 1 || revisions.Items[0].Name != firstRevisionName {
			names := make([]string, 0, len(revisions.Items))
			for _, revision := range revisions.Items {
				names = append(names, revision.Name)
			}
			t.Errorf("revisions under key %s = %v, want only the first revision %s", firstRevisionKey, names, firstRevisionName)
		}
	})

	t.Run("rollout completes, stale revisions are truncated", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		reconciler, k8sClient := lwsStatusNewReconciler(t, lws)

		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() first call unexpected error: %v", err)
		}
		lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.Containers[0].Image = "nginx:updated"
		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() second call unexpected error: %v", err)
		}

		// Report the deployment as fully rolled out so that the reconcile considers
		// the update done and garbage collects the superseded revision.
		key := types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}
		var deploy appsv1.Deployment
		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("reading back the leader deployment: %v", err)
		}
		deploy.Status = appsv1.DeploymentStatus{Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2}
		if err := k8sClient.Status().Update(ctx, &deploy); err != nil {
			t.Fatalf("updating the leader deployment status: %v", err)
		}

		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() third call unexpected error: %v", err)
		}

		var revisions appsv1.ControllerRevisionList
		if err := k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace)); err != nil {
			t.Fatalf("listing revisions: %v", err)
		}
		if len(revisions.Items) != 1 {
			t.Fatalf("got %d controller revisions, want only the current one", len(revisions.Items))
		}
		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("reading back the leader deployment: %v", err)
		}
		if got, want := revisionutils.GetRevisionKey(&revisions.Items[0]), revisionutils.GetRevisionKey(&deploy); got != want {
			t.Errorf("surviving revision key = %q, want the deployed one %q", got, want)
		}
	})

	// UpdateInProgress follows the recorded rollout baseline, not the last
	// written condition, which is missing after a failed status write and stale
	// when a scale-up arrives before the finished rollout is reported.
	for _, tc := range []struct {
		name           string
		newLeaders     int
		replicas       int32
		conditions     []leaderworkerset.LeaderWorkerSetConditionType
		wantConditions []string
	}{
		{
			name:     "lost UpdateInProgress is restored while the last old leader terminates",
			replicas: 2,
			wantConditions: []string{
				string(leaderworkerset.LeaderWorkerSetProgressing),
				string(leaderworkerset.LeaderWorkerSetUpdateInProgress),
			},
		},
		{
			name:           "stale UpdateInProgress is cleared by a scale-up after the rollout converged",
			newLeaders:     2,
			replicas:       4,
			conditions:     []leaderworkerset.LeaderWorkerSetConditionType{leaderworkerset.LeaderWorkerSetUpdateInProgress},
			wantConditions: []string{string(leaderworkerset.LeaderWorkerSetProgressing)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lws := lwsStatusHashLWS(2)
			reconciler, k8sClient := lwsStatusNewReconciler(t, lws)
			key := client.ObjectKeyFromObject(lws)

			var deploy appsv1.Deployment
			var revisionKeys []string
			for _, image := range []string{"nginx:old", "nginx:updated"} {
				lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.Containers[0].Image = image
				if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
					t.Fatalf("reconcileHash() with image %s unexpected error: %v", image, err)
				}
				if err := k8sClient.Get(ctx, key, &deploy); err != nil {
					t.Fatalf("reading back the leader deployment: %v", err)
				}
				revisionKeys = append(revisionKeys, revisionutils.GetRevisionKey(&deploy))
			}

			newLeaders := int32(tc.newLeaders)
			deploy.Status = appsv1.DeploymentStatus{Replicas: newLeaders, ReadyReplicas: newLeaders, UpdatedReplicas: newLeaders}
			if err := k8sClient.Status().Update(ctx, &deploy); err != nil {
				t.Fatalf("updating the leader deployment status: %v", err)
			}
			for i := range tc.newLeaders + 1 {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("leader-%d", i),
						Namespace: lws.Namespace,
						Labels: map[string]string{
							leaderworkerset.SetNameLabelKey:     lws.Name,
							leaderworkerset.WorkerIndexLabelKey: "0",
							leaderworkerset.RevisionKey:         revisionKeys[1],
						},
					},
				}
				terminating := i == tc.newLeaders
				if terminating {
					pod.Labels[leaderworkerset.RevisionKey] = revisionKeys[0]
					pod.Finalizers = []string{"leaderworkerset.sigs.k8s.io/test"}
				}
				if err := k8sClient.Create(ctx, pod); err != nil {
					t.Fatalf("creating leader pod: %v", err)
				}
				if terminating {
					if err := k8sClient.Delete(ctx, pod); err != nil {
						t.Fatalf("deleting the old leader pod: %v", err)
					}
				}
			}

			lws.Spec.Replicas = ptr.To(tc.replicas)
			lws.Status.Conditions = nil
			for _, conditionType := range tc.conditions {
				lws.Status.Conditions = append(lws.Status.Conditions, makeCondition(conditionType, lws))
			}
			if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
				t.Fatalf("reconcileHash() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.wantConditions, lwsStatusTrueConditionTypes(lws)); diff != "" {
				t.Errorf("unexpected conditions (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("template change read through a stale cache keeps the old revision", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		key := types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}
		// Once set, Deployment reads return this copy, like an informer cache that
		// has not seen the reconcile's own apply yet.
		var cached *appsv1.Deployment
		reconciler, k8sClient := lwsStatusNewReconcilerWithInterceptor(t, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if d, ok := obj.(*appsv1.Deployment); ok && cached != nil && k == key {
					cached.DeepCopyInto(d)
					return nil
				}
				return c.Get(ctx, k, obj, opts...)
			},
		}, lws)

		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() first call unexpected error: %v", err)
		}
		var deploy appsv1.Deployment
		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("leader deployment was not created: %v", err)
		}
		deploy.Status = appsv1.DeploymentStatus{ObservedGeneration: deploy.Generation, Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2}
		if err := k8sClient.Status().Update(ctx, &deploy); err != nil {
			t.Fatalf("updating the leader deployment status: %v", err)
		}
		if err := k8sClient.Get(ctx, key, &deploy); err != nil {
			t.Fatalf("reading back the leader deployment: %v", err)
		}
		cached = deploy.DeepCopy()

		lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.Containers[0].Image = "nginx:updated"
		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() second call unexpected error: %v", err)
		}

		var revisions appsv1.ControllerRevisionList
		if err := k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace)); err != nil {
			t.Fatalf("listing revisions: %v", err)
		}
		if len(revisions.Items) != 2 {
			t.Errorf("got %d controller revisions, want 2 while old groups still run the previous revision", len(revisions.Items))
		}
		var persisted leaderworkerset.LeaderWorkerSet
		if err := k8sClient.Get(ctx, key, &persisted); err != nil {
			t.Fatalf("reading back the leaderworkerset: %v", err)
		}
		want := []string{string(leaderworkerset.LeaderWorkerSetProgressing), string(leaderworkerset.LeaderWorkerSetUpdateInProgress)}
		if diff := cmp.Diff(want, lwsStatusTrueConditionTypes(&persisted)); diff != "" {
			t.Errorf("unexpected conditions (-want +got):\n%s", diff)
		}
	})

	t.Run("unique per replica subdomains skip the shared headless service", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		lws.Spec.NetworkConfig = &leaderworkerset.NetworkConfig{
			SubdomainPolicy: ptr.To(leaderworkerset.SubdomainUniquePerReplica),
		}
		reconciler, k8sClient := lwsStatusNewReconciler(t, lws)

		if _, err := reconciler.reconcileHash(ctx, lws); err != nil {
			t.Fatalf("reconcileHash() unexpected error: %v", err)
		}

		var service corev1.Service
		err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &service)
		if !apierrors.IsNotFound(err) {
			t.Errorf("getting the shared headless service returned %v, want NotFound", err)
		}
	})

	t.Run("fetching the leader deployment fails, the error is propagated", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		reconciler, _ := lwsStatusNewReconcilerWithInterceptor(t, interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}, lws)

		if _, err := reconciler.reconcileHash(ctx, lws); err == nil {
			t.Fatal("reconcileHash() error = nil, want the get error")
		}
	})

	t.Run("applying the leader deployment fails, the error is propagated", func(t *testing.T) {
		lws := lwsStatusHashLWS(2)
		reconciler, _ := lwsStatusNewReconcilerWithInterceptor(t, interceptor.Funcs{
			Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}, lws)

		if _, err := reconciler.reconcileHash(ctx, lws); err == nil {
			t.Fatal("reconcileHash() error = nil, want the apply error")
		}
	})
}

func TestUpdateStatusHashDegraded(t *testing.T) {
	ctx := context.Background()
	lws := lwsStatusHashLWS(2)
	lws.Generation = 1
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: lws.Name, Namespace: lws.Namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
		Status: appsv1.DeploymentStatus{
			Replicas: 2, ReadyReplicas: 1, UpdatedReplicas: 2,
		},
	}
	exhaustedLeader := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sample-exhausted",
			Namespace: lws.Namespace,
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey:     lws.Name,
				leaderworkerset.WorkerIndexLabelKey: "0",
				leaderworkerset.GroupIndexLabelKey:  "hash-1",
			},
			Annotations: map[string]string{
				leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey: "true",
			},
		},
	}

	reconciler, k8sClient := lwsStatusNewReconciler(t, lws, deploy, exhaustedLeader)
	available, err := reconciler.updateStatusHash(ctx, lws, "", false)
	if err != nil {
		t.Fatalf("updateStatusHash() unexpected error: %v", err)
	}
	if available {
		t.Fatal("updateStatusHash() = true, want false when degraded")
	}

	var updated leaderworkerset.LeaderWorkerSet
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updated); err != nil {
		t.Fatal(err)
	}
	wantConditions := map[string]metav1.ConditionStatus{
		string(leaderworkerset.LeaderWorkerSetAvailable):        metav1.ConditionFalse,
		string(leaderworkerset.LeaderWorkerSetProgressing):      metav1.ConditionFalse,
		string(leaderworkerset.LeaderWorkerSetUpdateInProgress): metav1.ConditionFalse,
		string(leaderworkerset.LeaderWorkerSetDegraded):         metav1.ConditionTrue,
	}
	for _, cond := range updated.Status.Conditions {
		if want, ok := wantConditions[cond.Type]; ok && cond.Status != want {
			t.Errorf("condition %s = %s, want %s", cond.Type, cond.Status, want)
		}
	}
}

func TestUpdateStatusHashReportsUnschedulableGroups(t *testing.T) {
	ctx := context.Background()
	lws := lwsStatusHashLWS(2)
	lws.Generation = 1
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: lws.Name, Namespace: lws.Namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
		Status: appsv1.DeploymentStatus{
			Replicas: 2, ReadyReplicas: 1, UpdatedReplicas: 2,
		},
	}
	leader := func(name string, reason string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: lws.Namespace,
				Labels: map[string]string{
					leaderworkerset.SetNameLabelKey:     lws.Name,
					leaderworkerset.WorkerIndexLabelKey: "0",
					leaderworkerset.GroupIndexLabelKey:  name,
				},
			},
			Status: corev1.PodStatus{
				Phase:      corev1.PodPending,
				Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: reason}},
			},
		}
	}
	terminating := leader("test-sample-terminating", corev1.PodReasonUnschedulable)
	terminating.DeletionTimestamp = ptr.To(metav1.Now())
	terminating.Finalizers = []string{"leaderworkerset.sigs.k8s.io/test"}

	reconciler, k8sClient := lwsStatusNewReconciler(t, lws, deploy,
		leader("test-sample-unschedulable", corev1.PodReasonUnschedulable),
		leader("test-sample-gated", corev1.PodReasonSchedulingGated),
		terminating,
	)
	if _, err := reconciler.updateStatusHash(ctx, lws, "", false); err != nil {
		t.Fatalf("updateStatusHash() unexpected error: %v", err)
	}

	var updated leaderworkerset.LeaderWorkerSet
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updated); err != nil {
		t.Fatal(err)
	}
	progressing := apimeta.FindStatusCondition(updated.Status.Conditions, string(leaderworkerset.LeaderWorkerSetProgressing))
	if progressing == nil || progressing.Status != metav1.ConditionTrue {
		t.Fatalf("Progressing condition = %#v, want True", progressing)
	}
	if progressing.Reason != GroupUnschedulable || progressing.Message != "1 replica(s) cannot be scheduled" {
		t.Errorf("Progressing reason, message = %q, %q, want %q, %q", progressing.Reason, progressing.Message, GroupUnschedulable, "1 replica(s) cannot be scheduled")
	}
}

func TestUpdateStatusHashStaleDeploymentStatusDuringRollout(t *testing.T) {
	ctx := context.Background()
	lws := lwsStatusHashLWS(2)
	lws.Generation = 2
	lws.Annotations = map[string]string{
		leaderworkerset.GroupRestartCountsAnnotationKey: `{"rev-1/hash-a":1}`,
	}
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       lws.Name,
			Namespace:  lws.Namespace,
			Generation: 2,
			Labels: map[string]string{
				leaderworkerset.RevisionKey: "rev-2",
			},
		},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			Replicas:           2,
			ReadyReplicas:      2,
			UpdatedReplicas:    2,
		},
	}
	rev1PodA := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "leader-a",
			Namespace: lws.Namespace,
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey:     lws.Name,
				leaderworkerset.WorkerIndexLabelKey: "0",
				leaderworkerset.GroupIndexLabelKey:  "hash-a",
				leaderworkerset.RevisionKey:         "rev-1",
			},
		},
	}
	rev1PodB := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "leader-b",
			Namespace: lws.Namespace,
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey:     lws.Name,
				leaderworkerset.WorkerIndexLabelKey: "0",
				leaderworkerset.GroupIndexLabelKey:  "hash-b",
				leaderworkerset.RevisionKey:         "rev-1",
			},
		},
	}

	reconciler, k8sClient := lwsStatusNewReconciler(t, lws, deploy, rev1PodA, rev1PodB)
	available, err := reconciler.updateStatusHash(ctx, lws, "rev-2", false)
	if err != nil {
		t.Fatalf("updateStatusHash() unexpected error: %v", err)
	}
	if available {
		t.Fatal("updateStatusHash() = true, want false while Deployment status is stale or old-revision pods remain")
	}

	var updated leaderworkerset.LeaderWorkerSet
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.UpdatedReplicas != 0 {
		t.Errorf("observedGeneration=%d updated=%d, want 0: both leaders still run rev-1", updated.Status.ObservedGeneration, updated.Status.UpdatedReplicas)
	}
	wantConditions := map[string]metav1.ConditionStatus{
		string(leaderworkerset.LeaderWorkerSetUpdateInProgress): metav1.ConditionTrue,
		string(leaderworkerset.LeaderWorkerSetProgressing):      metav1.ConditionTrue,
		string(leaderworkerset.LeaderWorkerSetDegraded):         metav1.ConditionFalse,
	}
	for _, cond := range updated.Status.Conditions {
		if want, ok := wantConditions[cond.Type]; ok && cond.Status != want {
			t.Errorf("condition %s = %s, want %s", cond.Type, cond.Status, want)
		}
	}
}

// The cache can return the Deployment from before the reconcile applied the new
// revision. Its status looks done, but only for the previous revision.
func TestUpdateStatusHashStaleDeploymentObject(t *testing.T) {
	tests := []struct {
		name           string
		revisionKey    string
		wantUpdated    int32
		wantAvailable  bool
		wantConditions []string
	}{
		{
			name:           "deployment carries the desired revision, the set is Available",
			revisionKey:    "rev-1",
			wantUpdated:    2,
			wantAvailable:  true,
			wantConditions: []string{string(leaderworkerset.LeaderWorkerSetAvailable)},
		},
		{
			name:          "deployment still carries the previous revision, the set is UpdateInProgress",
			revisionKey:   "rev-2",
			wantUpdated:   1,
			wantAvailable: false,
			wantConditions: []string{
				string(leaderworkerset.LeaderWorkerSetProgressing),
				string(leaderworkerset.LeaderWorkerSetUpdateInProgress),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			lws := lwsStatusHashLWS(2)
			lws.Generation = 2
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:       lws.Name,
					Namespace:  lws.Namespace,
					Generation: 1,
					Labels:     map[string]string{leaderworkerset.RevisionKey: "rev-1"},
				},
				Spec:   appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
				Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
			}
			objs := []client.Object{lws, deploy}
			for _, name := range []string{"leader-a", "leader-b"} {
				objs = append(objs, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: lws.Namespace,
						Labels: map[string]string{
							leaderworkerset.SetNameLabelKey:     lws.Name,
							leaderworkerset.WorkerIndexLabelKey: "0",
							leaderworkerset.RevisionKey:         "rev-1",
						},
					},
				})
			}

			if tc.revisionKey != "rev-1" {
				for _, name := range []string{"pending", "terminating", "failed"} {
					pod := objs[2].(*corev1.Pod).DeepCopy()
					pod.Name = name
					pod.Labels[leaderworkerset.RevisionKey] = tc.revisionKey
					switch name {
					case "terminating":
						pod.DeletionTimestamp = ptr.To(metav1.Now())
						pod.Finalizers = []string{"test"}
					case "failed":
						pod.Status.Phase = corev1.PodFailed
					default:
						pod.Status.Phase = corev1.PodPending
					}
					objs = append(objs, pod)
				}
			}
			reconciler, k8sClient := lwsStatusNewReconciler(t, objs...)
			available, err := reconciler.updateStatusHash(ctx, lws, tc.revisionKey, false)
			if err != nil {
				t.Fatalf("updateStatusHash() unexpected error: %v", err)
			}
			if available != tc.wantAvailable {
				t.Errorf("updateStatusHash() = %t, want %t", available, tc.wantAvailable)
			}
			var updated leaderworkerset.LeaderWorkerSet
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updated); err != nil {
				t.Fatal(err)
			}
			if got := updated.Status.UpdatedReplicas; got != tc.wantUpdated {
				t.Errorf("updated replicas = %d, want %d", got, tc.wantUpdated)
			}
			if diff := cmp.Diff(tc.wantConditions, lwsStatusTrueConditionTypes(&updated)); diff != "" {
				t.Errorf("unexpected conditions (-want +got):\n%s", diff)
			}
		})
	}
}

// Scaling up creates leader pods that are not in the cache yet. Only a
// template change makes that an update; a replicas-only change does not.
func TestUpdateStatusHashScaleUp(t *testing.T) {
	type leader struct {
		revision    string
		terminating bool
	}
	leaders := func(n int, revision string) []leader {
		out := make([]leader, n)
		for i := range out {
			out[i] = leader{revision: revision}
		}
		return out
	}
	oldTerminating := leader{revision: "rev-1", terminating: true}
	twoReady := appsv1.DeploymentStatus{Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2}

	tests := []struct {
		name string
		// revision is the current revision of the set and its leader deployment.
		revision     string
		deployStatus appsv1.DeploymentStatus
		// notObserved leaves the deployment one generation behind the set.
		notObserved bool
		leaders     []leader
		// updateInProgress starts the set with UpdateInProgress=True.
		updateInProgress bool
		// rolloutActive is set while the rollout of revision has not converged.
		rolloutActive        bool
		wantUpdateInProgress bool
	}{
		{
			name:         "replicas-only scale-up",
			revision:     "rev-1",
			deployStatus: twoReady,
			leaders:      leaders(2, "rev-1"),
		},
		{
			name:         "replicas-only scale-up not observed by the deployment yet",
			revision:     "rev-1",
			deployStatus: twoReady,
			notObserved:  true,
			leaders:      leaders(2, "rev-1"),
		},
		{
			name:             "replicas-only scale-up clears a stale UpdateInProgress",
			revision:         "rev-1",
			deployStatus:     twoReady,
			leaders:          leaders(2, "rev-1"),
			updateInProgress: true,
		},
		{
			name:                 "template change during a scale-up",
			revision:             "rev-2",
			deployStatus:         appsv1.DeploymentStatus{Replicas: 3, ReadyReplicas: 2, UpdatedReplicas: 1},
			leaders:              append(leaders(2, "rev-1"), leader{revision: "rev-2"}),
			rolloutActive:        true,
			wantUpdateInProgress: true,
		},
		{
			name:                 "template change during a scale-up not observed by the deployment yet",
			revision:             "rev-2",
			deployStatus:         twoReady,
			notObserved:          true,
			leaders:              leaders(2, "rev-1"),
			rolloutActive:        true,
			wantUpdateInProgress: true,
		},
		{
			name:                 "old leaders terminating before new leaders exist",
			revision:             "rev-2",
			leaders:              []leader{oldTerminating, oldTerminating},
			rolloutActive:        true,
			wantUpdateInProgress: true,
		},
		{
			name:         "rollout finished, then replicas-only scale-up while an old leader is still terminating",
			revision:     "rev-2",
			deployStatus: twoReady,
			leaders:      append(leaders(2, "rev-2"), oldTerminating),
		},
		{
			name:             "rollout finished with a stale UpdateInProgress, then replicas-only scale-up while an old leader is still terminating",
			revision:         "rev-2",
			deployStatus:     twoReady,
			leaders:          append(leaders(2, "rev-2"), oldTerminating),
			updateInProgress: true,
		},
		{
			name:                 "rollout still in progress during scale-up while an old leader is terminating",
			revision:             "rev-2",
			deployStatus:         twoReady,
			leaders:              append(leaders(2, "rev-2"), oldTerminating),
			rolloutActive:        true,
			wantUpdateInProgress: true,
		},
		{
			name:          "old leader terminating after every new leader exists",
			revision:      "rev-2",
			deployStatus:  appsv1.DeploymentStatus{Replicas: 4, ReadyReplicas: 3, UpdatedReplicas: 4},
			leaders:       append(leaders(4, "rev-2"), oldTerminating),
			rolloutActive: true,
		},
		{
			name:          "old leader terminating after every new leader exists but none yet ready",
			revision:      "rev-2",
			deployStatus:  appsv1.DeploymentStatus{Replicas: 4, ReadyReplicas: 0, UpdatedReplicas: 4},
			leaders:       append(leaders(4, "rev-2"), oldTerminating),
			rolloutActive: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			lws := lwsStatusHashLWS(4)
			lws.Generation = 3
			if tc.updateInProgress {
				lws.Status.Conditions = []metav1.Condition{makeCondition(leaderworkerset.LeaderWorkerSetUpdateInProgress, lws)}
			}
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:       lws.Name,
					Namespace:  lws.Namespace,
					Generation: 3,
					Labels:     map[string]string{leaderworkerset.RevisionKey: tc.revision},
				},
				Spec:   appsv1.DeploymentSpec{Replicas: ptr.To[int32](4)},
				Status: tc.deployStatus,
			}
			deploy.Status.ObservedGeneration = 3
			if tc.notObserved {
				deploy.Status.ObservedGeneration = 2
			}
			objs := []client.Object{lws, deploy}
			for i, l := range tc.leaders {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("leader-%d", i),
						Namespace: lws.Namespace,
						Labels: map[string]string{
							leaderworkerset.SetNameLabelKey:     lws.Name,
							leaderworkerset.WorkerIndexLabelKey: "0",
							leaderworkerset.RevisionKey:         l.revision,
						},
					},
				}
				if l.terminating {
					pod.DeletionTimestamp = ptr.To(metav1.Now())
					pod.Finalizers = []string{"leaderworkerset.sigs.k8s.io/test"}
				}
				objs = append(objs, pod)
			}

			reconciler, k8sClient := lwsStatusNewReconciler(t, objs...)
			available, err := reconciler.updateStatusHash(ctx, lws, tc.revision, tc.rolloutActive)
			if err != nil {
				t.Fatalf("updateStatusHash() unexpected error: %v", err)
			}
			if available {
				t.Error("updateStatusHash() = true, want false while scaling up")
			}
			var updated leaderworkerset.LeaderWorkerSet
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updated); err != nil {
				t.Fatal(err)
			}
			wantConditions := []string{string(leaderworkerset.LeaderWorkerSetProgressing)}
			if tc.wantUpdateInProgress {
				wantConditions = append(wantConditions, string(leaderworkerset.LeaderWorkerSetUpdateInProgress))
			}
			if diff := cmp.Diff(wantConditions, lwsStatusTrueConditionTypes(&updated)); diff != "" {
				t.Errorf("unexpected conditions (-want +got):\n%s", diff)
			}
		})
	}
}

// An exhausted group blocks a Hash rollout only when the Deployment observed the
// revision and has no maxSurge or maxUnavailable left to replace an old leader.
func TestUpdateStatusHashDegradedRolloutHalted(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		maxSurge, maxUnavailable int32
		status                   appsv1.DeploymentStatus
		deployRevision           string
		degradedRevision         string
		wantStalled              bool
	}{
		"the exhausted surge group holds the only surge slot": {
			maxSurge: 1, status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, ReadyReplicas: 2, UpdatedReplicas: 1}, wantStalled: true,
		},
		"the exhausted group uses the only unavailable slot": {
			maxUnavailable: 1, status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, ReadyReplicas: 1, UpdatedReplicas: 1}, wantStalled: true,
		},
		"maxSurge has room": {
			maxSurge: 2, status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, ReadyReplicas: 2, UpdatedReplicas: 1},
		},
		"maxUnavailable has room": {
			maxSurge: 1, maxUnavailable: 1, status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, ReadyReplicas: 2, UpdatedReplicas: 1},
		},
		"another group is starting": {
			maxSurge: 1, status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, ReadyReplicas: 1, UpdatedReplicas: 1},
		},
		"the Deployment has not observed the revision": {
			maxSurge: 1, status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 3, ReadyReplicas: 2, UpdatedReplicas: 1},
		},
		"the Deployment still carries the previous revision": {
			maxSurge: 1, status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, ReadyReplicas: 2, UpdatedReplicas: 1}, deployRevision: "rev-1",
		},
		"the exhausted group runs the old revision": {
			maxSurge: 1, status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, ReadyReplicas: 2, UpdatedReplicas: 1}, degradedRevision: "rev-1",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			lws := lwsStatusHashLWS(2)
			lws.Generation = 2
			deployRevision, degradedRevision := "rev-2", "rev-2"
			if tc.deployRevision != "" {
				deployRevision = tc.deployRevision
			}
			if tc.degradedRevision != "" {
				degradedRevision = tc.degradedRevision
			}
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name: lws.Name, Namespace: lws.Namespace, Generation: 2,
					Labels: map[string]string{leaderworkerset.RevisionKey: deployRevision},
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: ptr.To[int32](2),
					Strategy: appsv1.DeploymentStrategy{RollingUpdate: &appsv1.RollingUpdateDeployment{
						MaxSurge: ptr.To(intstr.FromInt32(tc.maxSurge)), MaxUnavailable: ptr.To(intstr.FromInt32(tc.maxUnavailable)),
					}},
				},
				Status: tc.status,
			}
			exhausted := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "test-sample-exhausted", Namespace: lws.Namespace,
				Labels: map[string]string{
					leaderworkerset.SetNameLabelKey:     lws.Name,
					leaderworkerset.WorkerIndexLabelKey: "0",
					leaderworkerset.GroupIndexLabelKey:  "hash-exhausted",
					leaderworkerset.RevisionKey:         degradedRevision,
				},
				Annotations: map[string]string{leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey: "true"},
			}}

			reconciler, k8sClient := lwsStatusNewReconciler(t, lws, deploy, exhausted)
			available, err := reconciler.updateStatusHash(ctx, lws, "rev-2", false)
			if err != nil {
				t.Fatalf("updateStatusHash() unexpected error: %v", err)
			}
			if available {
				t.Fatal("updateStatusHash() = true, want false when degraded during rollout")
			}
			var updated leaderworkerset.LeaderWorkerSet
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updated); err != nil {
				t.Fatal(err)
			}
			wantProgressing, wantReason := metav1.ConditionTrue, GroupsProgressing
			if tc.wantStalled {
				wantProgressing, wantReason = metav1.ConditionFalse, RolloutStalled
			}
			for conditionType, want := range map[leaderworkerset.LeaderWorkerSetConditionType]metav1.ConditionStatus{
				leaderworkerset.LeaderWorkerSetAvailable:        metav1.ConditionFalse,
				leaderworkerset.LeaderWorkerSetProgressing:      wantProgressing,
				leaderworkerset.LeaderWorkerSetUpdateInProgress: metav1.ConditionTrue,
				leaderworkerset.LeaderWorkerSetDegraded:         metav1.ConditionTrue,
			} {
				if c := apimeta.FindStatusCondition(updated.Status.Conditions, string(conditionType)); c == nil || c.Status != want {
					t.Errorf("%s = %#v, want %s", conditionType, c, want)
				}
			}
			if c := apimeta.FindStatusCondition(updated.Status.Conditions, string(leaderworkerset.LeaderWorkerSetProgressing)); c != nil && c.Reason != wantReason {
				t.Errorf("Progressing reason = %s, want %s", c.Reason, wantReason)
			}
		})
	}
}

func TestPruneHashGroupRestartCounts(t *testing.T) {
	ctx := context.Background()
	lws := lwsStatusHashLWS(1)
	lws.Annotations = map[string]string{
		leaderworkerset.GroupRestartCountsAnnotationKey: `{"rev-a/hash-active":1,"rev-a/hash-stale-1":1,"rev-a/hash-stale-2":2}`,
	}
	activeLeader := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "leader-active",
			Namespace: lws.Namespace,
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey:     lws.Name,
				leaderworkerset.WorkerIndexLabelKey: "0",
				leaderworkerset.GroupIndexLabelKey:  "hash-active",
				leaderworkerset.RevisionKey:         "rev-a",
			},
		},
	}

	reconciler, k8sClient := lwsStatusNewReconciler(t, lws, activeLeader)
	if err := reconciler.pruneHashGroupRestartCounts(ctx, lws, "rev-a"); err != nil {
		t.Fatalf("pruneHashGroupRestartCounts() unexpected error: %v", err)
	}

	var updated leaderworkerset.LeaderWorkerSet
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updated); err != nil {
		t.Fatal(err)
	}
	counts, err := parseGroupRestartCounts(updated.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey])
	if err != nil {
		t.Fatal(err)
	}
	// With Replicas=1 and 1 active leader on rev-a, allowedUnclaimed is 0, so both stale entries are pruned.
	want := map[string]int32{"rev-a/hash-active": 1}
	if diff := cmp.Diff(want, counts); diff != "" {
		t.Errorf("counts after pruning (-want +got):\n%s", diff)
	}

	// During a MaxSurge=1 rollout, a gated surge replacement leader waiting to claim an unclaimed
	// counter must not have its counter pruned even when Replicas=1 is already occupied.
	lwsSurge := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(lwsStatusHashGroupSize).MaxSurge(1).MaxUnavailable(0).Obj()
	lwsSurge.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
	lwsSurge.Annotations = map[string]string{
		leaderworkerset.GroupRestartCountsAnnotationKey: `{"rev-a/hash-active":1,"rev-a/hash-surge-old":2,"rev-a/hash-extra-stale":1}`,
	}
	gatedSurgeReplacement := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "leader-surge-gated",
			Namespace: lwsSurge.Namespace,
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey:     lwsSurge.Name,
				leaderworkerset.WorkerIndexLabelKey: "0",
				leaderworkerset.GroupIndexLabelKey:  "hash-surge-new",
				leaderworkerset.RevisionKey:         "rev-a",
			},
		},
		Spec: corev1.PodSpec{
			SchedulingGates: []corev1.PodSchedulingGate{{Name: leaderworkerset.GroupReplacementSchedulingGate}},
		},
	}

	reconcilerSurge, k8sClientSurge := lwsStatusNewReconciler(t, lwsSurge, activeLeader, gatedSurgeReplacement)
	if err := reconcilerSurge.pruneHashGroupRestartCounts(ctx, lwsSurge, "rev-a"); err != nil {
		t.Fatalf("pruneHashGroupRestartCounts(surge) unexpected error: %v", err)
	}
	if err := k8sClientSurge.Get(ctx, client.ObjectKeyFromObject(lwsSurge), &updated); err != nil {
		t.Fatal(err)
	}
	counts, err = parseGroupRestartCounts(updated.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey])
	if err != nil {
		t.Fatal(err)
	}
	wantSurge := map[string]int32{
		"rev-a/hash-active":    1,
		"rev-a/hash-surge-old": 2,
	}
	if diff := cmp.Diff(wantSurge, counts); diff != "" {
		t.Errorf("counts after surge pruning (-want +got):\n%s", diff)
	}
}

func TestConstructLeaderDeploymentNilTemplateSize(t *testing.T) {
	lws := lwsStatusHashLWS(2)
	lws.Spec.LeaderWorkerTemplate.Size = nil

	deployConfig, err := constructLeaderDeploymentApplyConfiguration(lws, nil, "rev-1")
	if err != nil {
		t.Fatalf("constructLeaderDeploymentApplyConfiguration() unexpected error: %v", err)
	}
	if got := deployConfig.Spec.Template.Annotations[leaderworkerset.SizeAnnotationKey]; got != "1" {
		t.Errorf("leader size annotation = %q, want %q", got, "1")
	}
	if len(deployConfig.Spec.Template.Spec.ReadinessGates) != 0 {
		t.Errorf("expected no readiness gates when size defaults to 1, got %+v", deployConfig.Spec.Template.Spec.ReadinessGates)
	}
}

func TestConstructLeaderDeploymentNilRollingUpdateConfig(t *testing.T) {
	tests := []struct {
		name               string
		replicas           int
		rolloutBaseline    *int32
		wantMaxUnavailable intstr.IntOrString
		wantMaxSurge       intstr.IntOrString
	}{
		{
			name:               "without rollout baseline",
			replicas:           2,
			wantMaxUnavailable: intstr.FromInt32(1),
			wantMaxSurge:       intstr.FromInt32(0),
		},
		{
			name:               "with active scale-up baseline",
			replicas:           6,
			rolloutBaseline:    ptr.To[int32](4),
			wantMaxUnavailable: intstr.FromInt32(3),
			wantMaxSurge:       intstr.FromInt32(0),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lws := lwsStatusHashLWS(tc.replicas)
			lws.Spec.RolloutStrategy.RollingUpdateConfiguration = nil

			deployConfig, err := constructLeaderDeploymentApplyConfiguration(lws, tc.rolloutBaseline, "rev-1")
			if err != nil {
				t.Fatalf("constructLeaderDeploymentApplyConfiguration() unexpected error: %v", err)
			}
			if diff := cmp.Diff(ptr.To(tc.wantMaxUnavailable), deployConfig.Spec.Strategy.RollingUpdate.MaxUnavailable); diff != "" {
				t.Errorf("unexpected MaxUnavailable (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(ptr.To(tc.wantMaxSurge), deployConfig.Spec.Strategy.RollingUpdate.MaxSurge); diff != "" {
				t.Errorf("unexpected MaxSurge (-want +got):\n%s", diff)
			}
		})
	}
}
