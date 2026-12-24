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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/test/wrappers"
)

func TestRolloutSettled(t *testing.T) {
	ready, updated := replicaState{ready: true}, replicaState{ready: true, updated: true}
	degraded, staleDegraded := replicaState{degraded: true}, replicaState{degraded: true, staleRevision: true}
	cases := map[string]struct {
		states            []replicaState
		stsMaxUnavailable int32
		want              bool
	}{
		"Ready below, Degraded on the target revision above": {states: []replicaState{ready, ready, updated, degraded}, stsMaxUnavailable: 1, want: true},
		"a group is starting":                                {states: []replicaState{ready, {}, updated, degraded}, stsMaxUnavailable: 1},
		"the Degraded group uses the StatefulSet budget":     {states: []replicaState{ready, ready, ready, degraded}, stsMaxUnavailable: 1, want: true},
		"the StatefulSet can still replace a group":          {states: []replicaState{ready, ready, ready, degraded}, stsMaxUnavailable: 2},
		"a Degraded group on the old revision above":         {states: []replicaState{ready, ready, updated, staleDegraded}, stsMaxUnavailable: 1},
		"a Degraded group on the old revision below":         {states: []replicaState{ready, staleDegraded, updated, degraded}, stsMaxUnavailable: 2, want: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got, _ := rolloutSettled(tc.states, 2, tc.stsMaxUnavailable); got != tc.want {
				t.Errorf("rolloutSettled() = %t, want %t", got, tc.want)
			}
		})
	}
}

// kubernetes-sigs/lws#1423: group 3 was updated and then exhausted its restart
// budget. It never becomes Ready, so with maxSurge 0 and maxUnavailable 1 the
// partition cannot step below 2.
func TestPlanRollingUpdateReportsStalledRollout(t *testing.T) {
	cases := map[string]struct {
		maxSurge, maxUnavailable int32
		groups                   func(lws *leaderworkerset.LeaderWorkerSet) []client.Object
		wantStalled              bool
		wantPartition            int32
	}{
		"Degraded updated group pins the partition": {
			maxUnavailable: 1,
			groups: func(lws *leaderworkerset.LeaderWorkerSet) []client.Object {
				return stalledRolloutGroups(lws, true, "rev-2")
			},
			wantStalled: true, wantPartition: 2,
		},
		"group 2 waits on the StatefulSet budget": {
			maxUnavailable: 1,
			groups: func(lws *leaderworkerset.LeaderWorkerSet) []client.Object {
				groups := stalledRolloutGroups(lws, true, "rev-2")
				groups[2] = lwsStatusLeaderPod(lws, 2, "rev-1", true)
				return groups
			},
			wantStalled: true, wantPartition: 2,
		},
		"a group below the partition is starting": {
			maxUnavailable: 1,
			groups: func(lws *leaderworkerset.LeaderWorkerSet) []client.Object {
				return stalledRolloutGroups(lws, false, "rev-2")
			},
			wantPartition: 2,
		},
		"the Degraded group runs the old revision": {
			maxUnavailable: 1,
			groups: func(lws *leaderworkerset.LeaderWorkerSet) []client.Object {
				return stalledRolloutGroups(lws, true, "rev-1")
			},
			wantPartition: 2,
		},
		"maxUnavailable covers the Degraded group": {
			maxUnavailable: 2,
			groups: func(lws *leaderworkerset.LeaderWorkerSet) []client.Object {
				return stalledRolloutGroups(lws, true, "rev-2")
			},
			wantPartition: 1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			lws := stalledRolloutLWS(tc.maxSurge, tc.maxUnavailable)
			r, _ := lwsStatusNewReconciler(t, tc.groups(lws)...)
			plan, err := r.planRollingUpdate(context.Background(), lws, stalledRolloutLeaderSts(lws), "rev-2", false)
			if err != nil {
				t.Fatalf("planRollingUpdate() error = %v", err)
			}
			if plan.partition != tc.wantPartition {
				t.Errorf("partition = %d, want %d", plan.partition, tc.wantPartition)
			}
			if got := plan.stalled != ""; got != tc.wantStalled {
				t.Errorf("stalled = %q, want stalled %t", plan.stalled, tc.wantStalled)
			}
		})
	}

	// With a surge slot the plan adds an ordinal instead.
	lws := stalledRolloutLWS(1, 0)
	r, _ := lwsStatusNewReconciler(t, stalledRolloutGroups(lws, true, "rev-2")...)
	plan, err := r.planRollingUpdate(context.Background(), lws, stalledRolloutLeaderSts(lws), "rev-2", false)
	if err != nil {
		t.Fatalf("planRollingUpdate() error = %v", err)
	}
	if plan.replicas != 5 || plan.stalled != "" {
		t.Errorf("plan with maxSurge 1 = replicas %d stalled %q, want 5 and not stalled", plan.replicas, plan.stalled)
	}
}

// The partition already reached the user partition, but the Degraded group uses
// the budget the StatefulSet needs to replace group 0.
func TestPlanRollingUpdateReportsStallAtUserPartition(t *testing.T) {
	degraded := func(lws *leaderworkerset.LeaderWorkerSet, index int) *corev1.Pod {
		pod := lwsStatusLeaderPod(lws, index, "rev-2", true)
		pod.Annotations = map[string]string{leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey: "true"}
		return pod
	}
	cases := map[string]struct {
		maxSurge, maxUnavailable, stsReplicas int32
		group0Revision                        string
		wantStalled                           bool
	}{
		"group 0 waits behind a Degraded group":         {maxUnavailable: 1, stsReplicas: 2, group0Revision: "rev-1", wantStalled: true},
		"group 0 waits behind a Degraded surge group":   {maxSurge: 1, stsReplicas: 3, group0Revision: "rev-1", wantStalled: true},
		"the StatefulSet can still replace group 0":     {maxUnavailable: 2, stsReplicas: 2, group0Revision: "rev-1"},
		"every group at or above the partition updated": {maxUnavailable: 1, stsReplicas: 2, group0Revision: "rev-2"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			lws := stalledRolloutLWS(tc.maxSurge, tc.maxUnavailable)
			lws.Spec.Replicas = ptr.To[int32](2)
			groups := []client.Object{lwsStatusLeaderPod(lws, 0, tc.group0Revision, true)}
			for i := 1; i < int(tc.stsReplicas)-1; i++ {
				groups = append(groups, lwsStatusLeaderPod(lws, i, "rev-2", true))
			}
			groups = append(groups, degraded(lws, int(tc.stsReplicas)-1))
			r, _ := lwsStatusNewReconciler(t, groups...)

			sts := stalledRolloutLeaderSts(lws)
			sts.Annotations[leaderworkerset.ReplicasAnnotationKey] = "2"
			sts.Annotations[rolloutBaselineAnnotationKey] = "2"
			sts.Spec.Replicas = ptr.To(tc.stsReplicas)
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To[int32](0)
			plan, err := r.planRollingUpdate(context.Background(), lws, sts, "rev-2", false)
			if err != nil {
				t.Fatalf("planRollingUpdate() error = %v", err)
			}
			if plan.partition != 0 || plan.replicas != tc.stsReplicas {
				t.Errorf("partition, replicas = %d, %d, want 0, %d", plan.partition, plan.replicas, tc.stsReplicas)
			}
			if got := plan.stalled != ""; got != tc.wantStalled {
				t.Errorf("stalled = %q, want stalled %t", plan.stalled, tc.wantStalled)
			}
			if !tc.wantStalled {
				return
			}
			if _, _, err := r.updateConditions(context.Background(), lws, "rev-2", int(plan.replicas), plan.stalled); err != nil {
				t.Fatal(err)
			}
			if c := apimeta.FindStatusCondition(lws.Status.Conditions, string(leaderworkerset.LeaderWorkerSetProgressing)); c == nil || c.Status != metav1.ConditionFalse || c.Reason != RolloutStalled {
				t.Errorf("Progressing = %#v, want False %s", c, RolloutStalled)
			}
		})
	}
}

func TestUpdateConditionsReportsStalledRollout(t *testing.T) {
	lws := stalledRolloutLWS(0, 1)
	r, _ := lwsStatusNewReconciler(t, stalledRolloutGroups(lws, true, "rev-2")...)
	recorder := events.NewFakeRecorder(20)
	r.Record = recorder
	message := "Rolling update cannot progress at partition 2: every group is Ready or has exhausted its restart budget, and no step fits maxSurge and maxUnavailable"
	for range 2 {
		if _, _, err := r.updateConditions(context.Background(), lws, "rev-2", 4, message); err != nil {
			t.Fatal(err)
		}
	}
	want := map[leaderworkerset.LeaderWorkerSetConditionType]struct {
		status metav1.ConditionStatus
		reason string
	}{
		leaderworkerset.LeaderWorkerSetProgressing:      {metav1.ConditionFalse, RolloutStalled},
		leaderworkerset.LeaderWorkerSetUpdateInProgress: {metav1.ConditionTrue, GroupsUpdating},
		leaderworkerset.LeaderWorkerSetDegraded:         {metav1.ConditionTrue, "ReplicaRestartBudgetExceeded"},
	}
	for conditionType, w := range want {
		c := apimeta.FindStatusCondition(lws.Status.Conditions, string(conditionType))
		if c == nil || c.Status != w.status || c.Reason != w.reason {
			t.Errorf("%s = %#v, want %s %s", conditionType, c, w.status, w.reason)
		}
	}
	if c := apimeta.FindStatusCondition(lws.Status.Conditions, string(leaderworkerset.LeaderWorkerSetProgressing)); c != nil && c.Message != message {
		t.Errorf("Progressing message = %q, want %q", c.Message, message)
	}
	var stalledWarnings int
	for len(recorder.Events) > 0 {
		if event := <-recorder.Events; strings.HasPrefix(event, corev1.EventTypeWarning+" "+RolloutStalled) {
			stalledWarnings++
		}
	}
	if stalledWarnings != 1 {
		t.Errorf("RolloutStalled warnings = %d, want 1", stalledWarnings)
	}

	// Once the rollout can move again, Progressing is True.
	if _, _, err := r.updateConditions(context.Background(), lws, "rev-2", 4, ""); err != nil {
		t.Fatal(err)
	}
	if c := apimeta.FindStatusCondition(lws.Status.Conditions, string(leaderworkerset.LeaderWorkerSetProgressing)); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Progressing after the stall = %#v, want True", c)
	}
}

// A rollback of a stalled rollout, or a scale-down that removes the exhausted
// group, emits Available only. Progressing is already False, so it must drop the
// failure reason and message.
func TestFailureReasonIsClearedWhenAvailable(t *testing.T) {
	for _, reason := range []string{RolloutStalled, "ReplicaRestartBudgetExceeded"} {
		t.Run(reason, func(t *testing.T) {
			lws := stalledRolloutLWS(1, 0)
			setCondition(lws, makeFalseCondition(leaderworkerset.LeaderWorkerSetProgressing, lws, reason, "failed"))
			transition := metav1.NewTime(time.Now().Add(-time.Hour))
			lws.Status.Conditions[0].LastTransitionTime = transition
			if !setCondition(lws, makeCondition(leaderworkerset.LeaderWorkerSetAvailable, lws)) {
				t.Fatal("setCondition() = false, want true")
			}
			want := makeCondition(leaderworkerset.LeaderWorkerSetProgressing, lws)
			c := apimeta.FindStatusCondition(lws.Status.Conditions, string(leaderworkerset.LeaderWorkerSetProgressing))
			if c.Status != metav1.ConditionFalse || c.Reason != want.Reason || c.Message != want.Message || !c.LastTransitionTime.Equal(&transition) {
				t.Errorf("Progressing = %#v, want False with the default reason and message and no transition", c)
			}
		})
	}
}

func stalledRolloutLWS(maxSurge, maxUnavailable int32) *leaderworkerset.LeaderWorkerSet {
	return wrappers.BuildBasicLeaderWorkerSet("test-sample", "default").
		Replica(4).
		Size(1).
		RolloutStrategy(leaderworkerset.RolloutStrategy{
			Type: leaderworkerset.RollingUpdateStrategyType,
			RollingUpdateConfiguration: &leaderworkerset.RollingUpdateConfiguration{
				Partition:      ptr.To[int32](0),
				MaxUnavailable: intstr.FromInt32(maxUnavailable),
				MaxSurge:       intstr.FromInt32(maxSurge),
			},
		}).Obj()
}

// stalledRolloutGroups returns groups 0 and 1 on rev-1, group 2 on rev-2, and
// a Degraded group 3 on degradedRevision.
func stalledRolloutGroups(lws *leaderworkerset.LeaderWorkerSet, belowReady bool, degradedRevision string) []client.Object {
	degraded := lwsStatusLeaderPod(lws, 3, degradedRevision, true)
	degraded.Annotations = map[string]string{leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey: "true"}
	return []client.Object{
		lwsStatusLeaderPod(lws, 0, "rev-1", true),
		lwsStatusLeaderPod(lws, 1, "rev-1", belowReady),
		lwsStatusLeaderPod(lws, 2, "rev-2", true),
		degraded,
	}
}

func stalledRolloutLeaderSts(lws *leaderworkerset.LeaderWorkerSet) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      lws.Name,
			Namespace: lws.Namespace,
			Annotations: map[string]string{
				leaderworkerset.ReplicasAnnotationKey: "4",
				rolloutBaselineAnnotationKey:          "4",
			},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To[int32](4),
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To[int32](2)},
			},
		},
	}
}
