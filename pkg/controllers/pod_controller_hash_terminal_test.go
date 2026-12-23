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
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	podutils "sigs.k8s.io/lws/pkg/utils/pod"
	revisionutils "sigs.k8s.io/lws/pkg/utils/revision"
	"sigs.k8s.io/lws/test/wrappers"
)

func newHashTerminalTestEnv(t *testing.T, lws *leaderworkerset.LeaderWorkerSet) (client.Client, *runtime.Scheme, string) {
	t.Helper()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, leaderworkerset.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(lws).
		WithStatusSubresource(&corev1.Pod{}).
		WithIndex(&corev1.Pod{}, workerPodGroupIndex, indexWorkerPodGroup).
		Build()
	rev, err := revisionutils.NewRevision(ctx, k8sClient, lws, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(ctx, rev); err != nil {
		t.Fatal(err)
	}
	revKey := revisionutils.GetRevisionKey(rev)
	if lws.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash {
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name: lws.Name, Namespace: lws.Namespace,
				Labels: map[string]string{
					leaderworkerset.SetNameLabelKey: lws.Name,
					leaderworkerset.RevisionKey:     revKey,
				},
			},
			Spec: appsv1.DeploymentSpec{Replicas: lws.Spec.Replicas},
		}
		if err := k8sClient.Create(ctx, deploy); err != nil {
			t.Fatal(err)
		}
	}
	return k8sClient, scheme, revKey
}

func makeTerminalTestHashLeader(lws *leaderworkerset.LeaderWorkerSet, name, groupKey, revKey string, uid types.UID, phase corev1.PodPhase, gated bool) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: lws.Namespace, UID: uid,
			CreationTimestamp: metav1.Now(),
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey:         lws.Name,
				leaderworkerset.WorkerIndexLabelKey:     "0",
				leaderworkerset.GroupIndexLabelKey:      groupKey,
				leaderworkerset.GroupUniqueHashLabelKey: groupKey,
				leaderworkerset.RevisionKey:             revKey,
			},
		},
		Spec: corev1.PodSpec{Hostname: lws.Name + "-" + groupKey, Subdomain: lws.Name},
		Status: corev1.PodStatus{
			Phase: phase,
		},
	}
	if phase == corev1.PodFailed {
		pod.Status.Reason = "Evicted"
	}
	if gated {
		pod.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: leaderworkerset.GroupReplacementSchedulingGate}}
	}
	return pod
}

func TestReconcileTerminalHashLeaderUnblocksReplacement(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name       string
		restartPol leaderworkerset.RestartPolicyType
		replacePol leaderworkerset.GroupReplacementPolicyType
		phase      corev1.PodPhase
	}{
		{
			name:       "PodFailed with RecreateGroupOnPodRestart and PostTermination",
			restartPol: leaderworkerset.RecreateGroupOnPodRestart,
			replacePol: leaderworkerset.GroupReplacementPostTermination,
			phase:      corev1.PodFailed,
		},
		{
			name:       "PodFailed with RecreateGroupOnPodRestart and Immediate",
			restartPol: leaderworkerset.RecreateGroupOnPodRestart,
			replacePol: leaderworkerset.GroupReplacementImmediate,
			phase:      corev1.PodFailed,
		},
		{
			name:       "PodFailed with RecreateGroupAfterStart before workers start",
			restartPol: leaderworkerset.RecreateGroupAfterStart,
			replacePol: leaderworkerset.GroupReplacementPostTermination,
			phase:      corev1.PodFailed,
		},
		{
			name:       "PodFailed with None restartPolicy",
			restartPol: leaderworkerset.NoneRestartPolicy,
			replacePol: leaderworkerset.GroupReplacementPostTermination,
			phase:      corev1.PodFailed,
		},
		{
			name:       "PodSucceeded lifecycle cleanup",
			restartPol: leaderworkerset.RecreateGroupOnPodRestart,
			replacePol: leaderworkerset.GroupReplacementPostTermination,
			phase:      corev1.PodSucceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
				Size(2).RestartPolicy(tc.restartPol).Obj()
			lws.Spec.Replicas = ptr.To[int32](1)
			lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
			lws.Spec.GroupReplacementPolicy = tc.replacePol
			lws.UID = "lws-uid"

			k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
			terminalLeader := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", tc.phase, false)
			replacement := makeTerminalTestHashLeader(lws, "test-lws-def", "group-b", revKey, "leader-b-uid", corev1.PodPending, true)
			if err := k8sClient.Create(ctx, terminalLeader); err != nil {
				t.Fatal(err)
			}
			if err := k8sClient.Create(ctx, replacement); err != nil {
				t.Fatal(err)
			}

			r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: fakeEventRecorder{}}
			if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(terminalLeader, false)); err != nil {
				t.Fatalf("reconcilePod(terminalLeader) error = %v", err)
			}

			var gotOld corev1.Pod
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(terminalLeader), &gotOld); !apierrors.IsNotFound(err) {
				t.Fatalf("expected terminal Hash leader to be deleted, got err = %v", err)
			}
			var deadSts appsv1.StatefulSet
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: terminalLeader.Spec.Hostname}, &deadSts); !apierrors.IsNotFound(err) {
				t.Fatalf("worker statefulset should not be created for terminal leader, got err = %v", err)
			}

			if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(replacement, false)); err != nil {
				t.Fatalf("reconcilePod(replacement) error = %v", err)
			}
			var gotRepl corev1.Pod
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), &gotRepl); err != nil {
				t.Fatal(err)
			}
			if podutils.HasSchedulingGate(&gotRepl, leaderworkerset.GroupReplacementSchedulingGate) {
				t.Fatalf("expected replacement leader to be ungated after terminal leader deletion")
			}
		})
	}
}

func TestReconcileFrozenTerminalHashLeader(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		cachedFrozen, liveFrozen bool
	}{
		{"cached freeze", true, true},
		{"live freeze only", false, true},
		{"not frozen", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(1).Obj()
			lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
			lws.UID = "lws-uid"
			c, scheme, rev := newHashTerminalTestEnv(t, lws)
			leader := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", rev, "leader-a", corev1.PodFailed, false)
			if tc.cachedFrozen {
				leader.Annotations = map[string]string{leaderworkerset.GroupFreezeAnnotationKey: "true"}
			}
			if err := c.Create(ctx, leader); err != nil {
				t.Fatal(err)
			}
			r := PodReconciler{Client: c, Scheme: scheme, Record: fakeEventRecorder{}}
			if tc.liveFrozen && !tc.cachedFrozen {
				live := leader.DeepCopy()
				live.Annotations = map[string]string{leaderworkerset.GroupFreezeAnnotationKey: "true"}
				r.apiReader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws.DeepCopy(), live).Build()
			}
			if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(leader, false)); err != nil {
				t.Fatal(err)
			}
			if kept := leaderStillExists(t, c, leader); kept != tc.liveFrozen {
				t.Errorf("terminal leader kept = %t, want %t", kept, tc.liveFrozen)
			}
		})
	}
}

func TestReconcileTerminalHashLeaderRestartBudgetAndBackoff(t *testing.T) {
	ctx := context.Background()

	t.Run("exhausted maxGroupRestarts retains failed Hash leader and holds replacement", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(0).Obj()
		lws.Spec.Replicas = ptr.To[int32](1)
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.UID = "lws-uid"

		k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
		failedLeader := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", corev1.PodFailed, false)
		replacement := makeTerminalTestHashLeader(lws, "test-lws-def", "group-b", revKey, "leader-b-uid", corev1.PodPending, true)
		if err := k8sClient.Create(ctx, failedLeader); err != nil {
			t.Fatal(err)
		}
		if err := k8sClient.Create(ctx, replacement); err != nil {
			t.Fatal(err)
		}

		r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: fakeEventRecorder{}}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(failedLeader, false)); err != nil {
			t.Fatalf("reconcilePod(failedLeader) error = %v", err)
		}

		var retained corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(failedLeader), &retained); err != nil {
			t.Fatalf("expected exhausted leader to be retained by finalizer, err = %v", err)
		}
		if retained.DeletionTimestamp == nil {
			t.Fatalf("expected exhausted leader to have DeletionTimestamp set")
		}
		if retained.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "true" {
			t.Fatalf("expected exhausted annotation on failed leader")
		}
		if !slices.Contains(retained.Finalizers, leaderworkerset.GroupRestartBudgetCleanupFinalizer) {
			t.Fatalf("expected cleanup finalizer on exhausted leader")
		}

		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(replacement, false)); err != nil {
			t.Fatalf("reconcilePod(replacement) error = %v", err)
		}
		var gotRepl corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), &gotRepl); err != nil {
			t.Fatal(err)
		}
		if !podutils.HasSchedulingGate(&gotRepl, leaderworkerset.GroupReplacementSchedulingGate) {
			t.Fatalf("expected replacement leader to remain gated while failed leader is exhausted")
		}
	})

	t.Run("maxGroupRestarts charges failed Hash leader and hands off count to replacement", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(2).Obj()
		lws.Spec.Replicas = ptr.To[int32](1)
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.UID = "lws-uid"

		k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
		failedLeader := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", corev1.PodFailed, false)
		replacement := makeTerminalTestHashLeader(lws, "test-lws-def", "group-b", revKey, "leader-b-uid", corev1.PodPending, true)
		if err := k8sClient.Create(ctx, failedLeader); err != nil {
			t.Fatal(err)
		}
		if err := k8sClient.Create(ctx, replacement); err != nil {
			t.Fatal(err)
		}

		r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: fakeEventRecorder{}}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(failedLeader, false)); err != nil {
			t.Fatalf("reconcilePod(failedLeader) error = %v", err)
		}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(replacement, false)); err != nil {
			t.Fatalf("reconcilePod(replacement) error = %v", err)
		}

		var updatedLWS leaderworkerset.LeaderWorkerSet
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updatedLWS); err != nil {
			t.Fatal(err)
		}
		counts := map[string]int32{}
		if err := json.Unmarshal([]byte(updatedLWS.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]), &counts); err != nil {
			t.Fatalf("unmarshaling restart counts %q: %v", updatedLWS.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey], err)
		}
		targetKey := groupRestartCountKey(replacement)
		if counts[targetKey] != 1 {
			t.Fatalf("restart counts = %v, want %q: 1", counts, targetKey)
		}
	})

	t.Run("restartBackoff defers deletion of failed Hash leader and keeps replacement gated", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).
			RestartBackoff(ptr.To[int32](60), ptr.To[int32](300)).Obj()
		lws.Spec.Replicas = ptr.To[int32](1)
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.UID = "lws-uid"

		k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
		failedLeader := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", corev1.PodFailed, false)
		failedLeader.CreationTimestamp = metav1.NewTime(time.Now().Add(-5 * time.Second))
		replacement := makeTerminalTestHashLeader(lws, "test-lws-def", "group-b", revKey, "leader-b-uid", corev1.PodPending, true)
		if err := k8sClient.Create(ctx, failedLeader); err != nil {
			t.Fatal(err)
		}
		if err := k8sClient.Create(ctx, replacement); err != nil {
			t.Fatal(err)
		}

		r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: fakeEventRecorder{}}
		res, err := r.reconcilePod(ctx, podReconcileRequestForPod(failedLeader, false))
		if err != nil {
			t.Fatalf("reconcilePod(failedLeader) error = %v", err)
		}
		if res.RequeueAfter <= 0 {
			t.Fatalf("expected positive RequeueAfter during backoff, got %v", res.RequeueAfter)
		}
		var gotOld corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(failedLeader), &gotOld); err != nil {
			t.Fatalf("expected failed leader to remain deferred during backoff, err = %v", err)
		}
		if gotOld.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] == "" {
			t.Fatalf("expected GroupRecreatePendingAnnotationKey to be set during backoff")
		}
		var deadSts appsv1.StatefulSet
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: failedLeader.Spec.Hostname}, &deadSts); !apierrors.IsNotFound(err) {
			t.Fatalf("worker statefulset should not be created for backed-off terminal leader, err = %v", err)
		}

		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(replacement, false)); err != nil {
			t.Fatalf("reconcilePod(replacement) error = %v", err)
		}
		var gotRepl corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), &gotRepl); err != nil {
			t.Fatal(err)
		}
		if !podutils.HasSchedulingGate(&gotRepl, leaderworkerset.GroupReplacementSchedulingGate) {
			t.Fatalf("expected replacement leader to remain gated during backoff")
		}
	})

	t.Run("gated Hash leader in PodFailed is cleaned up without charging budget", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(0).Obj()
		lws.Spec.Replicas = ptr.To[int32](1)
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.UID = "lws-uid"

		k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
		gatedFailed := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", corev1.PodFailed, true)
		if err := k8sClient.Create(ctx, gatedFailed); err != nil {
			t.Fatal(err)
		}

		r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: fakeEventRecorder{}}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(gatedFailed, false)); err != nil {
			t.Fatalf("reconcilePod(gatedFailed) error = %v", err)
		}
		var got corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(gatedFailed), &got); !apierrors.IsNotFound(err) {
			t.Fatalf("expected gated terminal Hash leader to be deleted without exhaustion retention, err = %v", err)
		}
	})
}

func TestReconcileTerminalOrdinalLeaderSkipsResourceCreation(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name       string
		restartPol leaderworkerset.RestartPolicyType
		phase      corev1.PodPhase
	}{
		{
			name:       "PodFailed with None restartPolicy",
			restartPol: leaderworkerset.NoneRestartPolicy,
			phase:      corev1.PodFailed,
		},
		{
			name:       "PodSucceeded with RecreateGroupOnPodRestart",
			restartPol: leaderworkerset.RecreateGroupOnPodRestart,
			phase:      corev1.PodSucceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
				Size(2).RestartPolicy(tc.restartPol).Obj()
			lws.Spec.Replicas = ptr.To[int32](1)
			lws.UID = "lws-uid"

			k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
			terminalOrdinalLeader := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-lws-0", Namespace: "default", UID: "leader-0-uid",
					Labels: map[string]string{
						leaderworkerset.SetNameLabelKey:     lws.Name,
						leaderworkerset.WorkerIndexLabelKey: "0",
						leaderworkerset.GroupIndexLabelKey:  "0",
						leaderworkerset.RevisionKey:         revKey,
					},
				},
				Spec:   corev1.PodSpec{Hostname: "test-lws-0", Subdomain: lws.Name},
				Status: corev1.PodStatus{Phase: tc.phase},
			}
			if tc.phase == corev1.PodFailed {
				terminalOrdinalLeader.Status.Reason = "Evicted"
			}
			if err := k8sClient.Create(ctx, terminalOrdinalLeader); err != nil {
				t.Fatal(err)
			}

			r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: fakeEventRecorder{}}
			if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(terminalOrdinalLeader, false)); err != nil {
				t.Fatalf("reconcilePod() error = %v", err)
			}
			var sts appsv1.StatefulSet
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: terminalOrdinalLeader.Name}, &sts); !apierrors.IsNotFound(err) {
				t.Fatalf("worker statefulset should not be created for terminal ordinal leader, err = %v", err)
			}
			var gotLeader corev1.Pod
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(terminalOrdinalLeader), &gotLeader); err != nil {
				t.Fatalf("expected terminal ordinal leader to remain undeleted by direct Hash cleanup, err = %v", err)
			}
			if gotLeader.DeletionTimestamp != nil {
				t.Fatalf("expected terminal ordinal leader DeletionTimestamp to be nil, got %v", gotLeader.DeletionTimestamp)
			}
		})
	}
}

func TestReconcileTerminalHashLeaderRecreateGroupAfterStart(t *testing.T) {
	ctx := context.Background()

	makeWorkerGroup := func(t *testing.T, c client.Client, lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod, revKey string, workerStatus corev1.PodStatus) {
		t.Helper()
		workerSts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: leader.Spec.Hostname, Namespace: leader.Namespace, UID: "worker-sts-uid",
				Labels: map[string]string{
					leaderworkerset.SetNameLabelKey: lws.Name,
					leaderworkerset.RevisionKey:     revKey,
				},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(leader, corev1.SchemeGroupVersion.WithKind("Pod"))},
			},
			Spec: appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)},
		}
		workerPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: workerSts.Name + "-1", Namespace: leader.Namespace, UID: "worker-1-uid",
				Labels: map[string]string{
					leaderworkerset.SetNameLabelKey:         lws.Name,
					leaderworkerset.WorkerIndexLabelKey:     "1",
					leaderworkerset.GroupIndexLabelKey:      leader.Labels[leaderworkerset.GroupIndexLabelKey],
					leaderworkerset.GroupUniqueHashLabelKey: leader.Labels[leaderworkerset.GroupUniqueHashLabelKey],
					leaderworkerset.RevisionKey:             revKey,
				},
				Annotations: map[string]string{
					leaderworkerset.LeaderPodNameAnnotationKey: leader.Name,
				},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(workerSts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			},
			Status: workerStatus,
		}
		if err := c.Create(ctx, workerSts); err != nil {
			t.Fatal(err)
		}
		if err := c.Create(ctx, workerPod); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("pre-start failed Hash leader is cleaned up without charging maxGroupRestarts", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).MaxGroupRestarts(0).Obj()
		lws.Spec.Replicas = ptr.To[int32](1)
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.UID = "lws-uid"

		k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
		failedLeader := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", corev1.PodFailed, false)
		replacement := makeTerminalTestHashLeader(lws, "test-lws-def", "group-b", revKey, "leader-b-uid", corev1.PodPending, true)
		if err := k8sClient.Create(ctx, failedLeader); err != nil {
			t.Fatal(err)
		}
		if err := k8sClient.Create(ctx, replacement); err != nil {
			t.Fatal(err)
		}
		makeWorkerGroup(t, k8sClient, lws, failedLeader, revKey, corev1.PodStatus{Phase: corev1.PodPending})

		r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: fakeEventRecorder{}}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(failedLeader, false)); err != nil {
			t.Fatalf("reconcilePod(failedLeader) error = %v", err)
		}

		// Should be deleted directly as terminal cleanup, not retained as budget-exhausted.
		var gotOld corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(failedLeader), &gotOld); !apierrors.IsNotFound(err) {
			t.Fatalf("expected pre-start terminal Hash leader to be deleted without exhaustion retention, got err = %v", err)
		}
		var updatedLWS leaderworkerset.LeaderWorkerSet
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updatedLWS); err != nil {
			t.Fatal(err)
		}
		if raw := updatedLWS.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]; raw != "" {
			t.Fatalf("expected no restart budget charge before group start, got %q", raw)
		}

		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(replacement, false)); err != nil {
			t.Fatalf("reconcilePod(replacement) while old worker remains error = %v", err)
		}
		var gotRepl corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), &gotRepl); err != nil {
			t.Fatal(err)
		}
		if !podutils.HasSchedulingGate(&gotRepl, leaderworkerset.GroupReplacementSchedulingGate) {
			t.Fatalf("expected PostTermination to hold replacement while old group's worker pod still exists")
		}

		// Simulate foreground GC finishing teardown of the old group's worker pod.
		if err := k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: failedLeader.Spec.Hostname + "-1", Namespace: "default"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(replacement, false)); err != nil {
			t.Fatalf("reconcilePod(replacement) error = %v", err)
		}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), &gotRepl); err != nil {
			t.Fatal(err)
		}
		if podutils.HasSchedulingGate(&gotRepl, leaderworkerset.GroupReplacementSchedulingGate) {
			t.Fatalf("expected replacement leader to be ungated after pre-start terminal leader and worker cleanup")
		}
	})

	t.Run("unschedulable worker records GroupUnschedulable while still cleaning up terminal Hash leader", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).MaxGroupRestarts(0).Obj()
		lws.Spec.Replicas = ptr.To[int32](1)
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.UID = "lws-uid"

		k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
		failedLeader := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", corev1.PodFailed, false)
		if err := k8sClient.Create(ctx, failedLeader); err != nil {
			t.Fatal(err)
		}
		makeWorkerGroup(t, k8sClient, lws, failedLeader, revKey, corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodScheduled,
				Status: corev1.ConditionFalse,
				Reason: corev1.PodReasonUnschedulable,
			}},
		})

		recorder := events.NewFakeRecorder(10)
		r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: recorder}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(failedLeader, false)); err != nil {
			t.Fatalf("reconcilePod(failedLeader) error = %v", err)
		}

		var gotOld corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(failedLeader), &gotOld); !apierrors.IsNotFound(err) {
			t.Fatalf("expected unschedulable terminal Hash leader to be cleaned up, got err = %v", err)
		}
		sawUnschedulable := false
		for len(recorder.Events) > 0 {
			ev := <-recorder.Events
			if strings.Contains(ev, GroupUnschedulable) {
				sawUnschedulable = true
			}
		}
		if !sawUnschedulable {
			t.Fatalf("expected %s warning event when worker is unschedulable under RecreateGroupAfterStart", GroupUnschedulable)
		}
	})

	t.Run("unstarted group with failed Hash leader and running worker cleans up without charging maxGroupRestarts", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).MaxGroupRestarts(0).Obj()
		lws.Spec.Replicas = ptr.To[int32](1)
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.UID = "lws-uid"

		k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
		failedLeader := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", corev1.PodFailed, false)
		if err := k8sClient.Create(ctx, failedLeader); err != nil {
			t.Fatal(err)
		}
		makeWorkerGroup(t, k8sClient, lws, failedLeader, revKey, corev1.PodStatus{Phase: corev1.PodRunning})

		r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: fakeEventRecorder{}}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(failedLeader, false)); err != nil {
			t.Fatalf("reconcilePod(failedLeader) error = %v", err)
		}

		var gotOld corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(failedLeader), &gotOld); !apierrors.IsNotFound(err) {
			t.Fatalf("expected unstarted failed Hash leader to be cleaned up without exhaustion retention, got err = %v", err)
		}
		var updatedLWS leaderworkerset.LeaderWorkerSet
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &updatedLWS); err != nil {
			t.Fatal(err)
		}
		if raw := updatedLWS.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]; raw != "" {
			t.Fatalf("expected no restart budget charge when group was never started, got %q", raw)
		}
	})

	t.Run("started group failed Hash leader honors maxGroupRestarts under RecreateGroupAfterStart", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).MaxGroupRestarts(0).Obj()
		lws.Spec.Replicas = ptr.To[int32](1)
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.UID = "lws-uid"

		k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
		failedLeader := makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", corev1.PodFailed, false)
		failedLeader.Annotations = map[string]string{
			leaderworkerset.WorkerUIDsAnnotationKey: workerUIDRecord{
				revision: revKey,
				digest:   digestUIDs([]string{"worker-1-uid"}),
				count:    1,
				started:  true,
			}.String(),
		}
		replacement := makeTerminalTestHashLeader(lws, "test-lws-def", "group-b", revKey, "leader-b-uid", corev1.PodPending, true)
		if err := k8sClient.Create(ctx, failedLeader); err != nil {
			t.Fatal(err)
		}
		if err := k8sClient.Create(ctx, replacement); err != nil {
			t.Fatal(err)
		}
		makeWorkerGroup(t, k8sClient, lws, failedLeader, revKey, corev1.PodStatus{Phase: corev1.PodRunning})

		r := PodReconciler{Client: k8sClient, Scheme: scheme, Record: fakeEventRecorder{}}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(failedLeader, false)); err != nil {
			t.Fatalf("reconcilePod(failedLeader) error = %v", err)
		}

		var retained corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(failedLeader), &retained); err != nil {
			t.Fatalf("expected started exhausted leader to be retained, err = %v", err)
		}
		if retained.DeletionTimestamp == nil || retained.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "true" {
			t.Fatalf("expected started failed Hash leader to be marked exhausted and terminating")
		}
		if _, err := r.reconcilePod(ctx, podReconcileRequestForPod(replacement, false)); err != nil {
			t.Fatalf("reconcilePod(replacement) error = %v", err)
		}
		var gotRepl corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), &gotRepl); err != nil {
			t.Fatal(err)
		}
		if !podutils.HasSchedulingGate(&gotRepl, leaderworkerset.GroupReplacementSchedulingGate) {
			t.Fatalf("expected replacement leader to remain gated while started group is exhausted")
		}
	})
}
