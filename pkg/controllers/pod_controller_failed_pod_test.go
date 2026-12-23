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
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/test/wrappers"
)

type failedPodFixture struct {
	t        *testing.T
	ctx      context.Context
	lws      *leaderworkerset.LeaderWorkerSet
	client   client.Client
	r        PodReconciler
	recorder *events.FakeRecorder
	revKey   string
	leader   *corev1.Pod
	workers  []*corev1.Pod
}

func newFailedPodFixture(
	t *testing.T,
	lws *leaderworkerset.LeaderWorkerSet,
	leaderPhase corev1.PodPhase,
	gated bool,
	mutateLeader func(*corev1.Pod, string),
	workerPhases ...corev1.PodPhase,
) *failedPodFixture {
	t.Helper()
	ctx := context.Background()
	lws.Spec.Replicas = ptr.To[int32](1)
	lws.UID = "lws-uid"

	k8sClient, scheme, revKey := newHashTerminalTestEnv(t, lws)
	var leader *corev1.Pod
	if lws.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash {
		leader = makeTerminalTestHashLeader(lws, "test-lws-abc", "group-a", revKey, "leader-a-uid", leaderPhase, gated)
	} else {
		leader = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: lws.Name + "-0", Namespace: lws.Namespace, UID: "leader-0-uid",
				CreationTimestamp: metav1.Now(),
				Labels: map[string]string{
					leaderworkerset.SetNameLabelKey:         lws.Name,
					leaderworkerset.WorkerIndexLabelKey:     "0",
					leaderworkerset.GroupIndexLabelKey:      "0",
					leaderworkerset.GroupUniqueHashLabelKey: "hash-0",
					leaderworkerset.RevisionKey:             revKey,
				},
			},
			Spec:   corev1.PodSpec{Hostname: lws.Name + "-0", Subdomain: lws.Name},
			Status: corev1.PodStatus{Phase: leaderPhase},
		}
		if leaderPhase == corev1.PodFailed {
			leader.Status.Reason = "Evicted"
		}
		if gated {
			leader.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: leaderworkerset.GroupReplacementSchedulingGate}}
		}
	}
	if mutateLeader != nil {
		mutateLeader(leader, revKey)
	}
	if err := k8sClient.Create(ctx, leader); err != nil {
		t.Fatal(err)
	}

	var workers []*corev1.Pod
	if len(workerPhases) > 0 {
		workerSts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: workerStatefulSetName(leader), Namespace: leader.Namespace, UID: types.UID("worker-sts-" + leader.UID),
				Labels: map[string]string{
					leaderworkerset.SetNameLabelKey: lws.Name,
					leaderworkerset.RevisionKey:     revKey,
				},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(leader, corev1.SchemeGroupVersion.WithKind("Pod"))},
			},
			Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(len(workerPhases)))},
		}
		if err := k8sClient.Create(ctx, workerSts); err != nil {
			t.Fatal(err)
		}
		for i, phase := range workerPhases {
			ordinal := strconv.Itoa(i + 1)
			worker := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: workerSts.Name + "-" + ordinal, Namespace: leader.Namespace,
					UID: types.UID("worker-" + ordinal + "-" + string(leader.UID)),
					Labels: map[string]string{
						leaderworkerset.SetNameLabelKey:         lws.Name,
						leaderworkerset.WorkerIndexLabelKey:     ordinal,
						leaderworkerset.GroupIndexLabelKey:      leader.Labels[leaderworkerset.GroupIndexLabelKey],
						leaderworkerset.GroupUniqueHashLabelKey: leader.Labels[leaderworkerset.GroupUniqueHashLabelKey],
						leaderworkerset.RevisionKey:             revKey,
					},
					Annotations:     map[string]string{leaderworkerset.LeaderPodNameAnnotationKey: leader.Name},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(workerSts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
				},
				Status: corev1.PodStatus{Phase: phase},
			}
			if phase == corev1.PodFailed {
				worker.Status.Reason = "Evicted"
			}
			if err := k8sClient.Create(ctx, worker); err != nil {
				t.Fatal(err)
			}
			workers = append(workers, worker)
		}
	}

	recorder := events.NewFakeRecorder(10)
	return &failedPodFixture{
		t:        t,
		ctx:      ctx,
		lws:      lws,
		client:   k8sClient,
		r:        PodReconciler{Client: k8sClient, Scheme: scheme, Record: recorder},
		recorder: recorder,
		revKey:   revKey,
		leader:   leader,
		workers:  workers,
	}
}

func (f *failedPodFixture) reconcile(pod *corev1.Pod) ctrl.Result {
	f.t.Helper()
	res, err := f.r.reconcilePod(f.ctx, podReconcileRequestForPod(pod, false))
	if err != nil {
		f.t.Fatalf("reconcilePod(%s) error = %v", pod.Name, err)
	}
	return res
}

func (f *failedPodFixture) getLeader() *corev1.Pod {
	f.t.Helper()
	var got corev1.Pod
	if err := f.client.Get(f.ctx, client.ObjectKeyFromObject(f.leader), &got); err != nil {
		f.t.Fatalf("expected leader %s to exist, err = %v", f.leader.Name, err)
	}
	return &got
}

func (f *failedPodFixture) assertLeaderDeleted() {
	f.t.Helper()
	var got corev1.Pod
	if err := f.client.Get(f.ctx, client.ObjectKeyFromObject(f.leader), &got); !apierrors.IsNotFound(err) {
		f.t.Fatalf("expected leader %s to be deleted, err = %v", f.leader.Name, err)
	}
}

func (f *failedPodFixture) assertLeaderUntouched() {
	f.t.Helper()
	got := f.getLeader()
	if got.DeletionTimestamp != nil || got.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "" {
		f.t.Fatalf("expected leader %s untouched, got deletion=%v annotations=%v", got.Name, got.DeletionTimestamp, got.Annotations)
	}
}

func (f *failedPodFixture) assertLeaderExhausted() {
	f.t.Helper()
	got := f.getLeader()
	if got.DeletionTimestamp == nil || got.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "true" {
		f.t.Fatalf("expected exhausted deleting leader, got deletion=%v annotations=%v", got.DeletionTimestamp, got.Annotations)
	}
	if !slices.Contains(got.Finalizers, leaderworkerset.GroupRestartBudgetCleanupFinalizer) {
		f.t.Fatalf("expected cleanup finalizer on leader, got %v", got.Finalizers)
	}
}

func (f *failedPodFixture) assertEventContains(substrs ...string) {
	f.t.Helper()
	for len(f.recorder.Events) > 0 {
		ev := <-f.recorder.Events
		matched := true
		for _, sub := range substrs {
			if !strings.Contains(ev, sub) {
				matched = false
				break
			}
		}
		if matched {
			return
		}
	}
	f.t.Fatalf("expected event containing %v", substrs)
}

func (f *failedPodFixture) stampStarted() {
	f.t.Helper()
	uids := make([]string, len(f.workers))
	for i, w := range f.workers {
		uids[i] = string(w.UID)
	}
	patch := client.MergeFrom(f.leader.DeepCopy())
	if f.leader.Annotations == nil {
		f.leader.Annotations = map[string]string{}
	}
	f.leader.Annotations[leaderworkerset.WorkerUIDsAnnotationKey] = workerUIDRecord{
		revision: f.revKey,
		digest:   digestUIDs(uids),
		count:    len(f.workers),
		started:  true,
	}.String()
	if err := f.client.Patch(f.ctx, f.leader, patch); err != nil {
		f.t.Fatal(err)
	}
}

func TestReconcileFailedOrdinalLeaderRestartPolicy(t *testing.T) {
	t.Run("RecreateGroupOnPodRestart deletes failed Ordinal leader and records event", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
		f := newFailedPodFixture(t, lws, corev1.PodFailed, false, nil, corev1.PodRunning)
		f.reconcile(f.leader)
		f.assertLeaderDeleted()
		f.assertEventContains("RecreateGroup", "entered terminal phase Failed")
	})

	t.Run("charges maxGroupRestarts and deletes failed Ordinal leader when budget remains", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(2).Obj()
		f := newFailedPodFixture(t, lws, corev1.PodFailed, false, nil, corev1.PodRunning)
		f.reconcile(f.leader)
		f.assertLeaderDeleted()

		var updatedLWS leaderworkerset.LeaderWorkerSet
		if err := f.client.Get(f.ctx, client.ObjectKeyFromObject(lws), &updatedLWS); err != nil {
			t.Fatal(err)
		}
		var counts map[string]int32
		if err := json.Unmarshal([]byte(updatedLWS.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]), &counts); err != nil {
			t.Fatalf("unmarshaling restart counts: %v", err)
		}
		if gotCount := counts[f.revKey+"/0"]; gotCount != 1 {
			t.Fatalf("expected restart count 1 for %s/0, got %d (all: %v)", f.revKey, gotCount, counts)
		}
	})

	t.Run("exhausts maxGroupRestarts and retains both Ordinal leader and worker", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(0).Obj()
		f := newFailedPodFixture(t, lws, corev1.PodFailed, false, nil, corev1.PodRunning)
		f.reconcile(f.leader)
		f.assertLeaderExhausted()

		var retainedWorker corev1.Pod
		if err := f.client.Get(f.ctx, client.ObjectKeyFromObject(f.workers[0]), &retainedWorker); err != nil {
			t.Fatalf("expected exhausted worker to remain, err = %v", err)
		}
		if !slices.Contains(retainedWorker.Finalizers, leaderworkerset.GroupRestartBudgetCleanupFinalizer) {
			t.Fatalf("expected cleanup finalizer on worker, got %v", retainedWorker.Finalizers)
		}
	})

	t.Run("honors restartBackoff before deleting a failed Ordinal leader", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).RestartBackoff(ptr.To[int32](60), ptr.To[int32](300)).Obj()
		f := newFailedPodFixture(t, lws, corev1.PodFailed, false, func(p *corev1.Pod, _ string) {
			p.CreationTimestamp = metav1.NewTime(time.Now().Add(-5 * time.Second))
		})
		if res := f.reconcile(f.leader); res.RequeueAfter <= 0 {
			t.Fatalf("expected RequeueAfter > 0 during backoff, got %v", res.RequeueAfter)
		}
		if got := f.getLeader(); got.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] == "" {
			t.Fatalf("expected GroupRecreatePendingAnnotationKey during backoff")
		}
	})

	t.Run("gated failed Ordinal leader does not charge maxGroupRestarts", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(0).Obj()
		f := newFailedPodFixture(t, lws, corev1.PodFailed, true, nil)
		f.reconcile(f.leader)
		f.assertLeaderUntouched()
	})
}

func TestReconcileFailedWorkerPod(t *testing.T) {
	for _, identity := range []leaderworkerset.GroupIdentityType{
		leaderworkerset.GroupIdentityOrdinal,
		leaderworkerset.GroupIdentityHash,
	} {
		t.Run("recreates group on PodFailed worker in "+string(identity)+" mode", func(t *testing.T) {
			lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
				Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
			lws.Spec.GroupIdentity = identity
			f := newFailedPodFixture(t, lws, corev1.PodRunning, false, nil, corev1.PodFailed)
			f.reconcile(f.workers[0])
			f.assertLeaderDeleted()
			f.assertEventContains("RecreateGroup", "Worker pod "+f.workers[0].Name+" failed")
		})
	}

	t.Run("retains non-deleting PodFailed worker with cleanup finalizer when budget is exhausted", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(0).Obj()
		f := newFailedPodFixture(t, lws, corev1.PodRunning, false, nil, corev1.PodFailed)
		f.reconcile(f.workers[0])
		f.assertLeaderExhausted()

		var retainedWorker corev1.Pod
		if err := f.client.Get(f.ctx, client.ObjectKeyFromObject(f.workers[0]), &retainedWorker); err != nil {
			t.Fatalf("expected evicted PodFailed worker to be retained, err = %v", err)
		}
		if !slices.Contains(retainedWorker.Finalizers, leaderworkerset.GroupRestartBudgetCleanupFinalizer) {
			t.Fatalf("expected cleanup finalizer on evicted PodFailed worker, got %v", retainedWorker.Finalizers)
		}
		if retainedWorker.Status.Phase != corev1.PodFailed || retainedWorker.Status.Reason != "Evicted" {
			t.Fatalf("expected evicted worker status to be preserved, got %+v", retainedWorker.Status)
		}
	})

	t.Run("defers PodFailed worker recreation during restartBackoff", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).RestartBackoff(ptr.To[int32](60), ptr.To[int32](300)).Obj()
		f := newFailedPodFixture(t, lws, corev1.PodRunning, false, func(p *corev1.Pod, _ string) {
			p.CreationTimestamp = metav1.NewTime(time.Now().Add(-5 * time.Second))
		}, corev1.PodFailed)
		if res := f.reconcile(f.workers[0]); res.RequeueAfter <= 0 {
			t.Fatalf("expected RequeueAfter > 0 during backoff, got %v", res.RequeueAfter)
		}
		if got := f.getLeader(); got.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] == "" {
			t.Fatalf("expected GroupRecreatePendingAnnotationKey on leader during backoff")
		}
	})

	t.Run("ignores PodFailed worker under None and PodSucceeded worker under RecreateGroupOnPodRestart", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			policy leaderworkerset.RestartPolicyType
			phase  corev1.PodPhase
		}{
			{name: "PodFailed under None", policy: leaderworkerset.NoneRestartPolicy, phase: corev1.PodFailed},
			{name: "PodSucceeded under RecreateGroupOnPodRestart", policy: leaderworkerset.RecreateGroupOnPodRestart, phase: corev1.PodSucceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").Size(2).RestartPolicy(tc.policy).Obj()
				f := newFailedPodFixture(t, lws, corev1.PodRunning, false, nil, tc.phase)
				f.reconcile(f.workers[0])
				f.assertLeaderUntouched()
			})
		}
	})

	t.Run("PodFailed worker does not charge budget when leader is already deleting", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(2).Obj()
		f := newFailedPodFixture(t, lws, corev1.PodRunning, false, func(p *corev1.Pod, _ string) {
			p.Finalizers = []string{"lws.test/hold"}
		}, corev1.PodFailed)
		if err := f.client.Delete(f.ctx, f.leader); err != nil {
			t.Fatal(err)
		}
		f.reconcile(f.workers[0])

		var updatedLWS leaderworkerset.LeaderWorkerSet
		if err := f.client.Get(f.ctx, client.ObjectKeyFromObject(lws), &updatedLWS); err != nil {
			t.Fatal(err)
		}
		if raw := updatedLWS.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]; raw != "" {
			t.Fatalf("expected no restart charge when leader is already deleting, got %q", raw)
		}
	})

	t.Run("unfreezing a leader re-enqueues a PodFailed worker", func(t *testing.T) {
		lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
			Size(2).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
		f := newFailedPodFixture(t, lws, corev1.PodRunning, false, func(p *corev1.Pod, _ string) {
			p.Annotations = map[string]string{leaderworkerset.GroupFreezeAnnotationKey: "true"}
		}, corev1.PodFailed)

		unfrozen := f.leader.DeepCopy()
		delete(unfrozen.Annotations, leaderworkerset.GroupFreezeAnnotationKey)

		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[podReconcileRequest]())
		defer q.ShutDown()
		f.r.podEventHandler().Update(f.ctx, event.TypedUpdateEvent[client.Object]{ObjectOld: f.leader, ObjectNew: unfrozen}, q)

		seenWorker := false
		for q.Len() > 0 {
			req, _ := q.Get()
			if req.Name == f.workers[0].Name && req.Namespace == f.workers[0].Namespace {
				seenWorker = true
			}
			q.Done(req)
		}
		if !seenWorker {
			t.Fatalf("expected unfreezing leader to re-enqueue PodFailed worker %s", f.workers[0].Name)
		}
	})
}

func TestRecreateGroupAfterStartWithPodFailed(t *testing.T) {
	t.Run("groupStartStateForPods treats PodFailed as starting and preserves Unschedulable precedence", func(t *testing.T) {
		running := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "lws-0"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		failed := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "lws-0-1"}, Status: corev1.PodStatus{Phase: corev1.PodFailed}}
		if state, podName := groupStartStateForPods([]corev1.Pod{running, failed}, 2); state != groupStarting || podName != "" {
			t.Fatalf("groupStartStateForPods(running, failed) = (%v, %q), want (%v, \"\")", state, podName, groupStarting)
		}

		unschedulable := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "lws-0-2"},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{{
					Type:   corev1.PodScheduled,
					Status: corev1.ConditionFalse,
					Reason: corev1.PodReasonUnschedulable,
				}},
			},
		}
		if state, podName := groupStartStateForPods([]corev1.Pod{running, failed, unschedulable}, 3); state != groupUnschedulable || podName != "lws-0-2" {
			t.Fatalf("groupStartStateForPods(running, failed, unschedulable) = (%v, %q), want (%v, %q)", state, podName, groupUnschedulable, "lws-0-2")
		}
	})

	t.Run("recordWorkerUIDs does not record when leader or worker is terminal", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			leaderPhase corev1.PodPhase
			workerPhase corev1.PodPhase
		}{
			{name: "worker-Failed", leaderPhase: corev1.PodRunning, workerPhase: corev1.PodFailed},
			{name: "worker-Succeeded", leaderPhase: corev1.PodRunning, workerPhase: corev1.PodSucceeded},
			{name: "leader-Failed", leaderPhase: corev1.PodFailed, workerPhase: corev1.PodRunning},
			{name: "leader-Succeeded", leaderPhase: corev1.PodSucceeded, workerPhase: corev1.PodRunning},
		} {
			for _, policy := range []leaderworkerset.RestartPolicyType{
				leaderworkerset.RecreateGroupAfterStart,
				leaderworkerset.RecreateGroupOnPodRestart,
			} {
				t.Run(string(policy)+"/"+tc.name, func(t *testing.T) {
					lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").Size(2).RestartPolicy(policy).Obj()
					f := newFailedPodFixture(t, lws, tc.leaderPhase, false, nil, tc.workerPhase)
					if err := f.r.recordWorkerUIDs(f.ctx, f.leader, lws); err != nil {
						t.Fatalf("recordWorkerUIDs() error = %v", err)
					}
					if raw := f.getLeader().Annotations[leaderworkerset.WorkerUIDsAnnotationKey]; raw != "" {
						t.Fatalf("expected no worker-uids record for %s, got %q", tc.name, raw)
					}
				})
			}
		}
	})

	t.Run("leaderRecordedStarted requires matching revision and started suffix", func(t *testing.T) {
		digest := digestUIDs([]string{"worker-1-uid"})
		for _, tc := range []struct {
			name     string
			rev      string
			record   string
			expected bool
		}{
			{name: "empty annotation", rev: "rev-1", record: "", expected: false},
			{name: "missing leader revision", rev: "", record: workerUIDRecord{revision: "rev-1", digest: digest, count: 1, started: true}.String(), expected: false},
			{name: "matching revision unstarted", rev: "rev-1", record: workerUIDRecord{revision: "rev-1", digest: digest, count: 1, started: false}.String(), expected: false},
			{name: "stale revision started", rev: "rev-2", record: workerUIDRecord{revision: "rev-1", digest: digest, count: 1, started: true}.String(), expected: false},
			{name: "matching revision started size>1", rev: "rev-1", record: workerUIDRecord{revision: "rev-1", digest: digest, count: 1, started: true}.String(), expected: true},
			{name: "matching revision started size=1", rev: "rev-1", record: workerUIDRecord{revision: "rev-1", digest: workerUIDDigest(nil), count: 0, started: true}.String(), expected: true},
			{name: "count=0 without started is invalid", rev: "rev-1", record: workerUIDRecord{revision: "rev-1", digest: workerUIDDigest(nil), count: 0, started: false}.String(), expected: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				leader := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Labels:      map[string]string{leaderworkerset.RevisionKey: tc.rev},
						Annotations: map[string]string{leaderworkerset.WorkerUIDsAnnotationKey: tc.record},
					},
				}
				if got := leaderRecordedStarted(leader); got != tc.expected {
					t.Fatalf("leaderRecordedStarted() = %t, want %t", got, tc.expected)
				}
			})
		}
	})

	t.Run("pre-start, unstarted-record, and stale-record PodFailed do not recreate or charge budget", func(t *testing.T) {
		digest := digestUIDs([]string{"worker-1-leader-0-uid"})
		for _, tc := range []struct {
			name        string
			leaderPhase corev1.PodPhase
			workerPhase corev1.PodPhase
			failLeader  bool
			record      func(revKey string) string
		}{
			{name: "pre-start failed worker", leaderPhase: corev1.PodRunning, workerPhase: corev1.PodFailed},
			{name: "pre-start failed Ordinal leader", leaderPhase: corev1.PodFailed, workerPhase: corev1.PodRunning, failLeader: true},
			{
				name: "matching revision without started suffix", leaderPhase: corev1.PodRunning, workerPhase: corev1.PodFailed,
				record: func(revKey string) string {
					return workerUIDRecord{revision: revKey, digest: digest, count: 1, started: false}.String()
				},
			},
			{
				name: "stale revision with started suffix", leaderPhase: corev1.PodRunning, workerPhase: corev1.PodFailed,
				record: func(_ string) string {
					return workerUIDRecord{revision: "stale-rev", digest: digest, count: 1, started: true}.String()
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
					Size(2).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).MaxGroupRestarts(0).Obj()
				var mutate func(*corev1.Pod, string)
				if tc.record != nil {
					mutate = func(p *corev1.Pod, revKey string) {
						p.Annotations = map[string]string{leaderworkerset.WorkerUIDsAnnotationKey: tc.record(revKey)}
					}
				}
				f := newFailedPodFixture(t, lws, tc.leaderPhase, false, mutate, tc.workerPhase)
				target := f.workers[0]
				if tc.failLeader {
					target = f.leader
				}
				f.reconcile(target)
				f.assertLeaderUntouched()
			})
		}
	})

	t.Run("size=1 under RecreateGroupAfterStart records started state and enforces budget on later PodFailed", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			identity leaderworkerset.GroupIdentityType
			legacy   bool
		}{
			{name: "Ordinal RecreateGroupAfterStart", identity: leaderworkerset.GroupIdentityOrdinal},
			{name: "Hash RecreateGroupAfterStart", identity: leaderworkerset.GroupIdentityHash},
			{name: "Ordinal legacy after-start annotation", identity: leaderworkerset.GroupIdentityOrdinal, legacy: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				policy := leaderworkerset.RecreateGroupAfterStart
				if tc.legacy {
					policy = leaderworkerset.RecreateGroupOnPodRestart
				}
				lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
					Size(1).RestartPolicy(policy).MaxGroupRestarts(0).Obj()
				lws.Spec.GroupIdentity = tc.identity
				if tc.legacy {
					lws.Annotations = map[string]string{leaderworkerset.RecreateGroupAfterStartAnnotationKey: "true"}
				}
				f := newFailedPodFixture(t, lws, corev1.PodPending, false, nil)

				// Pending leader must not be recorded as started.
				f.reconcile(f.leader)
				if raw := f.getLeader().Annotations[leaderworkerset.WorkerUIDsAnnotationKey]; raw != "" {
					t.Fatalf("expected no started record while size=1 leader is Pending, got %q", raw)
				}

				// Once Running, recordWorkerUIDs stamps count=0 with :started, and detectWorkerUIDLoss ignores it.
				got := f.getLeader()
				got.Status.Phase = corev1.PodRunning
				if err := f.client.Status().Update(f.ctx, got); err != nil {
					t.Fatal(err)
				}
				f.reconcile(got)
				got = f.getLeader()
				if !leaderRecordedStarted(got) {
					t.Fatalf("expected size=1 Running leader to be recorded as started, annotations=%v", got.Annotations)
				}
				if loss, err := f.r.detectWorkerUIDLoss(f.ctx, got); err != nil || loss != nil {
					t.Fatalf("detectWorkerUIDLoss(size=1) = (%v, %v), want (nil, nil)", loss, err)
				}

				// After start, PodFailed must charge/exhaust maxGroupRestarts.
				got.Status.Phase = corev1.PodFailed
				got.Status.Reason = "Evicted"
				if err := f.client.Status().Update(f.ctx, got); err != nil {
					t.Fatal(err)
				}
				f.reconcile(got)
				f.assertLeaderExhausted()
			})
		}

		t.Run("size=1 under RecreateGroupOnPodRestart does not write worker-uids", func(t *testing.T) {
			lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
				Size(1).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Obj()
			f := newFailedPodFixture(t, lws, corev1.PodRunning, false, nil)
			if err := f.r.recordWorkerUIDs(f.ctx, f.leader, lws); err != nil {
				t.Fatalf("recordWorkerUIDs() error = %v", err)
			}
			if raw := f.getLeader().Annotations[leaderworkerset.WorkerUIDsAnnotationKey]; raw != "" {
				t.Fatalf("expected no worker-uids annotation for size=1 RecreateGroupOnPodRestart, got %q", raw)
			}
		})
	})

	t.Run("started group recreates and honors budget when worker or Ordinal leader enters PodFailed", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			failLeader   bool
			otherPending bool
			identity     leaderworkerset.GroupIdentityType
		}{
			{name: "Ordinal failed worker after start", identity: leaderworkerset.GroupIdentityOrdinal},
			{name: "Hash failed worker after start with another worker pending", otherPending: true, identity: leaderworkerset.GroupIdentityHash},
			{name: "Ordinal failed leader after start", failLeader: true, identity: leaderworkerset.GroupIdentityOrdinal},
		} {
			t.Run(tc.name, func(t *testing.T) {
				workerPhases := []corev1.PodPhase{corev1.PodFailed}
				leaderPhase := corev1.PodRunning
				if tc.failLeader {
					leaderPhase = corev1.PodFailed
					workerPhases[0] = corev1.PodRunning
				}
				if tc.otherPending {
					workerPhases = append(workerPhases, corev1.PodPending)
				}
				lws := wrappers.BuildBasicLeaderWorkerSet("test-lws", "default").
					Size(len(workerPhases) + 1).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).MaxGroupRestarts(0).Obj()
				lws.Spec.GroupIdentity = tc.identity

				f := newFailedPodFixture(t, lws, leaderPhase, false, nil, workerPhases...)
				f.stampStarted()
				target := f.workers[0]
				if tc.failLeader {
					target = f.leader
				}
				f.reconcile(target)
				f.assertLeaderExhausted()
			})
		}
	})
}
