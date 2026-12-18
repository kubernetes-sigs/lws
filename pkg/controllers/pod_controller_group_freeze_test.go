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

package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/test/wrappers"
)

func freezeTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := leaderworkerset.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

// failedLeader returns a leader pod of group 0 whose container restarted, which
// is what makes RecreateGroupOnPodRestart want to recreate the group.
func failedLeader(lws *leaderworkerset.LeaderWorkerSet) *corev1.Pod {
	leader := wrappers.MakePodWithLabels(lws.Name, "0", "0", lws.Namespace, 1)
	leader.UID = "leader-uid"
	leader.Labels[leaderworkerset.RevisionKey] = "revision-a"
	leader.Status.Phase = corev1.PodRunning
	leader.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}}
	return leader
}

func leaderStillExists(t *testing.T, c client.Client, leader *corev1.Pod) bool {
	t.Helper()
	var current corev1.Pod
	err := c.Get(context.Background(), client.ObjectKeyFromObject(leader), &current)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return current.DeletionTimestamp == nil
}

func TestHandleRestartPolicyFrozenGroup(t *testing.T) {
	t.Run("keeps a failed group running instead of recreating it", func(t *testing.T) {
		scheme := freezeTestScheme(t)
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
		leader := failedLeader(lws)
		leader.Annotations[leaderworkerset.GroupFreezeAnnotationKey] = "true"

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, leader).Build()
		recorder := events.NewFakeRecorder(10)
		r := &PodReconciler{Client: fakeClient, Record: recorder}

		deleted, res, err := r.handleRestartPolicy(context.Background(), *leader, *lws.DeepCopy())
		if err != nil {
			t.Fatalf("handleRestartPolicy() error = %v", err)
		}
		if deleted {
			t.Fatal("expected a frozen group to be left alone, but the leader was deleted")
		}
		if res.RequeueAfter != 0 {
			t.Fatalf("RequeueAfter = %v, want 0: freezing must not schedule a retry", res.RequeueAfter)
		}
		if !leaderStillExists(t, fakeClient, leader) {
			t.Fatal("frozen leader pod is gone")
		}

		select {
		case ev := <-recorder.Events:
			if !strings.Contains(ev, GroupFrozen) {
				t.Fatalf("expected a %s event, got %q", GroupFrozen, ev)
			}
		default:
			t.Fatalf("expected a %s event to be emitted", GroupFrozen)
		}
	})

	t.Run("does not charge the restart budget", func(t *testing.T) {
		scheme := freezeTestScheme(t)
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
		lws.Spec.LeaderWorkerTemplate.MaxGroupRestarts = ptr.To[int32](1)
		leader := failedLeader(lws)
		leader.Annotations[leaderworkerset.GroupFreezeAnnotationKey] = "true"

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, leader).Build()
		r := &PodReconciler{Client: fakeClient, Record: events.NewFakeRecorder(10)}

		if _, _, err := r.handleRestartPolicy(context.Background(), *leader, *lws.DeepCopy()); err != nil {
			t.Fatalf("handleRestartPolicy() error = %v", err)
		}

		var updatedLWS leaderworkerset.LeaderWorkerSet
		if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(lws), &updatedLWS); err != nil {
			t.Fatal(err)
		}
		counts, err := parseGroupRestartCounts(updatedLWS.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey])
		if err != nil {
			t.Fatal(err)
		}
		if got := counts["revision-a/0"]; got != 0 {
			t.Fatalf("restart count = %d, want 0: a frozen group must not consume its budget", got)
		}

		var current corev1.Pod
		if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leader), &current); err != nil {
			t.Fatal(err)
		}
		if current.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "" {
			t.Fatal("a frozen group must not be marked as having exhausted its budget")
		}
	})

	t.Run("a live freeze prevents charging and deleting a cached unfrozen leader", func(t *testing.T) {
		ctx := context.Background()
		scheme := freezeTestScheme(t)
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(1).Obj()
		cached := failedLeader(lws)
		live := cached.DeepCopy()
		live.Annotations[leaderworkerset.GroupFreezeAnnotationKey] = "true"
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, cached).Build()
		r := &PodReconciler{Client: c, apiReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build(), Record: events.NewFakeRecorder(10)}

		deleted, result, err := r.handleRestartPolicy(ctx, *cached, *lws)
		if err != nil {
			t.Fatal(err)
		}
		if deleted || result.RequeueAfter != 0 || !leaderStillExists(t, c, cached) {
			t.Errorf("live leader is frozen, got deleted=%t, requeueAfter=%v", deleted, result.RequeueAfter)
		}
		var updated leaderworkerset.LeaderWorkerSet
		if err := c.Get(ctx, client.ObjectKeyFromObject(lws), &updated); err != nil {
			t.Fatal(err)
		}
		if count := updated.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]; count != "" {
			t.Errorf("live leader is frozen, unexpected budget charge: %s", count)
		}
	})

	t.Run("does not start a backoff timer", func(t *testing.T) {
		scheme := freezeTestScheme(t)
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).
			RestartBackoff(ptr.To(int32(10)), ptr.To(int32(300))).Obj()
		leader := failedLeader(lws)
		leader.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Second))
		leader.Annotations[leaderworkerset.GroupFreezeAnnotationKey] = "true"

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, leader).Build()
		r := &PodReconciler{Client: fakeClient, Record: events.NewFakeRecorder(10)}

		_, res, err := r.handleRestartPolicy(context.Background(), *leader, *lws.DeepCopy())
		if err != nil {
			t.Fatalf("handleRestartPolicy() error = %v", err)
		}
		if res.RequeueAfter != 0 {
			t.Fatalf("RequeueAfter = %v, want 0", res.RequeueAfter)
		}

		var current corev1.Pod
		if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leader), &current); err != nil {
			t.Fatal(err)
		}
		if current.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] != "" {
			t.Fatal("a frozen group must not be marked as pending recreation")
		}
	})

	t.Run("a value other than true does not freeze", func(t *testing.T) {
		scheme := freezeTestScheme(t)
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
		leader := failedLeader(lws)
		leader.Annotations[leaderworkerset.GroupFreezeAnnotationKey] = "false"

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, leader).Build()
		r := &PodReconciler{Client: fakeClient, Record: events.NewFakeRecorder(10)}

		deleted, _, err := r.handleRestartPolicy(context.Background(), *leader, *lws.DeepCopy())
		if err != nil {
			t.Fatalf("handleRestartPolicy() error = %v", err)
		}
		if !deleted {
			t.Fatal("expected normal recreation when the annotation is not \"true\"")
		}
	})

	t.Run("does not hold back a group that already exhausted its budget", func(t *testing.T) {
		scheme := freezeTestScheme(t)
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
		lws.Spec.LeaderWorkerTemplate.MaxGroupRestarts = ptr.To[int32](1)
		leader := failedLeader(lws)
		leader.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] = "true"
		leader.Annotations[leaderworkerset.GroupFreezeAnnotationKey] = "true"
		leader.Finalizers = []string{leaderworkerset.GroupRestartBudgetCleanupFinalizer}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, leader).Build()
		r := &PodReconciler{Client: fakeClient, Record: events.NewFakeRecorder(10)}

		deleted, _, err := r.handleRestartPolicy(context.Background(), *leader, *lws.DeepCopy())
		if err != nil {
			t.Fatalf("handleRestartPolicy() error = %v", err)
		}
		// Budget exhaustion already terminates the group and retains its Pod
		// objects, so freezing on top of it must not leave the group half torn down.
		if !deleted {
			t.Fatal("expected an exhausted group to keep terminating even when frozen")
		}
	})

	t.Run("unfreezing restores recreation", func(t *testing.T) {
		scheme := freezeTestScheme(t)
		lws := wrappers.BuildLeaderWorkerSet("default").Replica(1).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
		leader := failedLeader(lws)
		leader.Annotations[leaderworkerset.GroupFreezeAnnotationKey] = "true"

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, leader).Build()
		r := &PodReconciler{Client: fakeClient, Record: events.NewFakeRecorder(10)}

		deleted, _, err := r.handleRestartPolicy(context.Background(), *leader, *lws.DeepCopy())
		if err != nil {
			t.Fatalf("handleRestartPolicy() error = %v", err)
		}
		if deleted {
			t.Fatal("expected the frozen group to survive the first reconcile")
		}

		var frozen corev1.Pod
		if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leader), &frozen); err != nil {
			t.Fatal(err)
		}
		delete(frozen.Annotations, leaderworkerset.GroupFreezeAnnotationKey)
		if err := fakeClient.Update(context.Background(), &frozen); err != nil {
			t.Fatal(err)
		}

		deleted, _, err = r.handleRestartPolicy(context.Background(), *leader, *lws.DeepCopy())
		if err != nil {
			t.Fatalf("handleRestartPolicy() error = %v", err)
		}
		if !deleted {
			t.Fatal("expected recreation to resume once the group is unfrozen")
		}
	})
}
