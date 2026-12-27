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

package disaggregatedset

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
	disaggregatedsetutils "sigs.k8s.io/lws/pkg/utils/disaggregatedset"
)

func TestStalledRoles(t *testing.T) {
	// kubernetes-sigs/lws#1292: x cannot become unavailable and y cannot surge.
	stuck := func() RolloutState {
		return rolloutState(
			RoleReplicaState{1, 0}, RoleReplicaState{1, 0}, RoleReplicaState{1, 0}, nil, nil,
			RoleReplicaState{0, 0}, RoleReplicaState{0, 0}, RoleReplicaState{0, 2},
			configs([]int{1, 0}, []int{0, 1}),
		)
	}
	cases := map[string]struct {
		state    func() RolloutState
		rejected []bool
		want     []string
	}{
		"every group Ready": {state: stuck, want: []string{"x", "y"}},
		"target group rejected by the scheduler": {state: func() RolloutState {
			state := stuck()
			state.Target.SpecReplicas = RoleReplicaState{0, 1}
			return state
		}, rejected: []bool{false, true}, want: []string{"x", "y"}},
		"target group committing readiness": {state: func() RolloutState {
			state := stuck()
			state.Target.SpecReplicas, state.Target.RawReadyReplicas = RoleReplicaState{0, 1}, RoleReplicaState{0, 1}
			return state
		}, rejected: []bool{false, true}},
		"old group still starting": {state: func() RolloutState {
			state := stuck()
			state.ActiveOld.RawReadyReplicas, state.ActiveOld.ReadyReplicas = RoleReplicaState{0, 0}, RoleReplicaState{0, 0}
			return state
		}},
		"Ready group committed to removal": {state: func() RolloutState {
			state := stuck()
			state.ActiveOld.ReadyReplicas = RoleReplicaState{0, 0}
			return state
		}},
		"target group still starting": {state: func() RolloutState {
			state := stuck()
			state.Target.SpecReplicas = RoleReplicaState{0, 1}
			return state
		}},
		"parked group still starting": {state: func() RolloutState {
			state := stuck()
			state.ParkedOld = []ParkedRevisionState{testRevisionState(RoleReplicaState{1, 0}, RoleReplicaState{1, 0}, RoleReplicaState{0, 0})}
			return state
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rejected := tc.rejected
			if rejected == nil {
				rejected = make([]bool, 2)
			}
			assert.Equal(t, tc.want, stalledRoles(tc.state(), []string{"x", "y"}, rejected))
		})
	}
}

// The kubernetes-sigs/lws#1292 shape through the executor for both group
// identities. y bootstraps its first group, so the rollout progresses and is
// never reported as stalled, even while groups are slow to start.
func TestRolloutStalledSubRoleRollout(t *testing.T) {
	cases := map[string]struct {
		ySurge, yUnavailable int
		oldReady             bool
		waitsForStart        bool
	}{
		"peer without surge bootstraps": {ySurge: 0, yUnavailable: 1, oldReady: true, waitsForStart: true},
		// An unready old group does not serve, so maxUnavailable lets it drain.
		"old group not Ready": {ySurge: 0, yUnavailable: 1, oldReady: false},
		// x keeps its Ready group until y is Ready, which takes several passes.
		"slow peer with surge": {ySurge: 1, yUnavailable: 0, oldReady: true, waitsForStart: true},
	}
	for name, tc := range cases {
		for _, identity := range []leaderworkersetv1.GroupIdentityType{leaderworkersetv1.GroupIdentityOrdinal, leaderworkersetv1.GroupIdentityHash} {
			t.Run(name+"/"+string(identity), func(t *testing.T) {
				old := newSubRoleFixtureForIdentity(t, identity, 0, "x")
				target := old.withRevision("target")
				old.ds.Spec.Roles = []disaggregatedsetv1.DisaggregatedRoleSpec{{Name: "model", SubRoles: []disaggregatedsetv1.DisaggregatedSubRoleSpec{
					{Name: "x", Replicas: ptr.To[int32](0), MaxSurge: ptr.To(intstr.FromInt(1)), MaxUnavailable: ptr.To(intstr.FromInt(0))},
					{Name: "y", Replicas: ptr.To[int32](2), MaxSurge: ptr.To(intstr.FromInt(tc.ySurge)), MaxUnavailable: ptr.To(intstr.FromInt(tc.yUnavailable))},
				}}}
				old.ds.Spec.Roles[0].Spec.GroupIdentity = identity
				if !tc.oldReady {
					setSubRoleGroupsReady(t, old, false)
				}
				desired := resolveDesiredReplicasByRole(old.ds, nil)
				reconcile := func() (*RollingUpdateExecutor, ctrl.Result, bool, string) {
					executor := newTestExecutor(old.manager.client)
					executor.LWSManager = old.manager
					result, complete, err := executor.reconcileExistingRollout(t.Context(), old.ds, 0,
						disaggregatedsetutils.RevisionRolesList{old.revision("old")}, target.revision("target"), desired)
					require.NoError(t, err)
					emitted := ""
					for recorder := executor.Record.(*events.FakeRecorder); len(recorder.Events) > 0; {
						emitted += <-recorder.Events + "\n"
					}
					old.native()
					target.native()
					target.sync()
					return executor, result, complete, emitted
				}
				// The first passes record the target's sub-role assignment.
				for range 2 {
					_, result, _, emitted := reconcile()
					require.Equal(t, time.Second, result.RequeueAfter)
					require.Empty(t, emitted)
				}

				complete, waits := false, ""
				for i := 0; i < 24 && !complete; i++ {
					executor, _, done, emitted := reconcile()
					require.Empty(t, executor.stalledMessages, "tick %d: a rollout that can still progress is not stalled", i)
					complete, waits = done, waits+emitted
					if i >= 6 { // New groups start slowly.
						setSubRoleGroupsReady(t, target, true)
					}
				}
				require.True(t, complete)
				if tc.waitsForStart {
					assert.Contains(t, waits, EventReasonRevisionDrainBlocked, "groups still starting stay a wait")
				}
			})
		}
	}
}

func TestUpdateStatusReportsRolloutStalled(t *testing.T) {
	ds := newDSWithRoles("ds", staticRole("prefill"))
	ds.Generation = 2
	c := newTestClient(ds, servingLWS(ds, "prefill", "0", "old", 1, 1), servingLWS(ds, "prefill", "0", "current", 0, 0))
	r := newTestReconciler(c)
	recorder := r.Record.(*events.FakeRecorder)
	desired := map[string]int{"prefill": 1}
	message := "Rolling update cannot progress for slice 0: all groups are Ready and no replica change for roles prefill fits the rollout constraints"
	update := func(stalled ...string) *disaggregatedsetv1.DisaggregatedSet {
		t.Helper()
		latest := &disaggregatedsetv1.DisaggregatedSet{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), latest))
		require.NoError(t, r.updateStatus(t.Context(), latest, []string{"prefill"}, "current", desired, nil, ptr.To(false), "", stalled))
		return latest
	}
	warnings := func() []string {
		var seen []string
		for len(recorder.Events) > 0 {
			event := <-recorder.Events
			if strings.Contains(event, EventReasonRolloutStalled) {
				seen = append(seen, event)
			}
		}
		return seen
	}

	for range 2 {
		status := update(message)
		progressing := meta.FindStatusCondition(status.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing))
		require.NotNil(t, progressing)
		assert.Equal(t, metav1.ConditionFalse, progressing.Status)
		assert.Equal(t, reasonRolloutStalled, progressing.Reason)
		assert.Equal(t, message, progressing.Message)
		assert.False(t, meta.IsStatusConditionTrue(status.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetAvailable)))
	}
	assert.Equal(t, []string{corev1.EventTypeWarning + " " + EventReasonRolloutStalled + " " + message}, warnings(), "one Warning per stall")

	status := update()
	progressing := meta.FindStatusCondition(status.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing))
	assert.Equal(t, metav1.ConditionTrue, progressing.Status, "a rollout that can move again is progressing")
	assert.Equal(t, "RolloutInProgress", progressing.Reason)
	assert.Empty(t, warnings())

	two := []string{message, strings.Replace(message, "slice 0", "slice 1", 1)}
	status = update(two...)
	assert.Equal(t, two[0]+"; "+two[1], meta.FindStatusCondition(status.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing)).Message)
	assert.Len(t, warnings(), 1, "a new stall records a new Warning")

	many := make([]string, 5)
	for i := range many {
		many[i] = strings.Replace(message, "slice 0", fmt.Sprintf("slice %d", i), 1)
	}
	assert.Equal(t, strings.Join(many[:3], "; ")+"; and 2 more slices", joinStalledMessages(many))
}

func setSubRoleGroupsReady(t *testing.T, f *subRoleFixture, ready bool) {
	t.Helper()
	for _, group := range f.observe().Groups {
		for _, pod := range group.Pods {
			if pod.Spec.NodeName == "" {
				pod.Spec.NodeName = "node"
				require.NoError(t, f.manager.client.Update(t.Context(), pod))
			}
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
			if ready {
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			}
			require.NoError(t, f.manager.client.Status().Update(t.Context(), pod))
		}
	}
}

// The same deadlock with ordinary roles, through Reconcile: the status reports
// RolloutStalled and the controller records one Warning across retries.
// kubernetes-sigs/lws#1292 with two groups: y bootstraps one group that can
// never become Ready. A rejected group lets the fallback drain one x group
// first. An exhausted group does not. Either way no step remains afterwards.
func TestReconcileReportsRolloutStalled(t *testing.T) {
	for name, tc := range map[string]struct {
		hold    func(t *testing.T, c client.Client, pod *corev1.Pod)
		old     int32
		drained string
		cause   string
	}{
		"rejected by the scheduler": {
			hold: func(t *testing.T, c client.Client, pod *corev1.Pod) {
				pod.Status = podWithSchedulingCondition(corev1.PodPending, corev1.ConditionFalse,
					corev1.PodReasonUnschedulable, metav1.NewTime(time.Now().Add(-unschedulablePodGracePeriod-time.Second))).Status
				require.NoError(t, c.Create(t.Context(), pod))
			},
			old: 1, drained: EventReasonZeroTargetRelease, cause: "the scheduler keeps rejecting Pods of roles ",
		},
		"restart budget exhausted": {
			hold: func(t *testing.T, c client.Client, pod *corev1.Pod) {
				pod.Annotations = map[string]string{leaderworkersetv1.GroupRestartBudgetExhaustedAnnotationKey: "true"}
				pod.Finalizers = []string{leaderworkersetv1.GroupRestartBudgetCleanupFinalizer}
				pod.Status.Phase = corev1.PodRunning
				require.NoError(t, c.Create(t.Context(), pod))
				require.NoError(t, c.Delete(t.Context(), pod), "the exhausted group is held terminating")
			},
			old: 2, cause: "groups of roles ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ds := newTwoRoleTestDisaggregatedSet([2]int32{0, 2}, [2]int{1, 0}, [2]int{0, 1})
			ds.Annotations = map[string]string{disaggregatedsetv1.RevisionHashVersionAnnotationKey: disaggregatedsetv1.RevisionHashVersion}
			revision := disaggregatedsetutils.ComputeRevision(ds.Spec.Roles)
			createdAt := time.Now()
			objects := append([]client.Object{ds}, revisionLWSObjects("old", [2]int32{2, 0}, [2]int32{2, 0}, [2]int32{2, 0}, createdAt)...)
			objects = append(objects, revisionLWSObjects(revision, [2]int32{}, [2]int32{}, [2]int32{0, 2}, createdAt.Add(time.Hour))...)
			failPodLists := false
			c := interceptor.NewClient(newTestClient(objects...), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PodList); ok && failPodLists {
					return fmt.Errorf("pod list failed")
				}
				return c.List(ctx, list, opts...)
			}})
			r := newTestReconciler(c)
			recorder := r.Record.(*events.FakeRecorder)
			reconcile := func() (string, *metav1.Condition) {
				emitted := ""
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)})
				if failPodLists {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				for len(recorder.Events) > 0 {
					emitted += <-recorder.Events + "\n"
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
				return emitted, meta.FindStatusCondition(ds.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing))
			}
			roles := testRoleNames()
			target := fmt.Sprintf("test-0-%s-%s", revision, roles[1])

			emitted, _ := reconcile()
			assertRevisionReplicas(t, c, revision, [2]int32{0, 1})
			assert.Contains(t, emitted, EventReasonBootstrapSurge)
			emitted, progressing := reconcile()
			assert.Equal(t, "RolloutInProgress", progressing.Reason, "a group without Pods is still starting")
			assert.NotContains(t, emitted, EventReasonRolloutStalled)

			leader := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: target + "-0", Namespace: testNamespace, Labels: map[string]string{
				leaderworkersetv1.SetNameLabelKey: target, leaderworkersetv1.WorkerIndexLabelKey: "0", leaderworkersetv1.GroupIndexLabelKey: "0",
			}}}
			tc.hold(t, c, leader)
			held, _ := reconcile()
			assertRevisionReplicas(t, c, "old", [2]int32{tc.old, 0})
			emitted = held // An exhausted group stalls the rollout at once.
			if tc.drained != "" {
				emitted = ""
				assert.Contains(t, held, tc.drained)
				// The drained group is gone and the last old group is Ready.
				old := &leaderworkersetv1.LeaderWorkerSet{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: "test-0-old-" + roles[0]}, old))
				old.Status.Replicas, old.Status.ReadyReplicas = tc.old, tc.old
				require.NoError(t, c.Status().Update(t.Context(), old))
			}

			for range 3 {
				events, cond := reconcile()
				emitted, progressing = emitted+events, cond
			}
			assertRevisionReplicas(t, c, "old", [2]int32{tc.old, 0})
			require.NotNil(t, progressing)
			assert.Equal(t, metav1.ConditionFalse, progressing.Status)
			assert.Equal(t, reasonRolloutStalled, progressing.Reason)
			assert.Contains(t, progressing.Message, "Rolling update cannot progress for slice 0: "+tc.cause+roles[1])
			assert.Contains(t, progressing.Message, "no replica change for roles "+strings.Join(roles, ", ")+" fits the rollout constraints")
			assert.Equal(t, 1, strings.Count(emitted, corev1.EventTypeWarning+" "+EventReasonRolloutStalled+" "+progressing.Message), emitted)
			assert.NotContains(t, emitted, EventReasonRevisionDrainBlocked)

			// A slice that cannot be evaluated does not end the stall, so the
			// next successful pass does not report it again.
			message := progressing.Message
			failPodLists = true
			emitted, progressing = reconcile()
			assert.Equal(t, reasonRolloutStalled, progressing.Reason)
			assert.Equal(t, message, progressing.Message)
			failPodLists = false
			events, progressing := reconcile()
			assert.Equal(t, reasonRolloutStalled, progressing.Reason)
			assert.NotContains(t, emitted+events, EventReasonRolloutStalled)

			// The group recovers, so the rollout moves again.
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(leader), leader))
			leader.Finalizers = nil
			require.NoError(t, c.Update(t.Context(), leader))
			require.NoError(t, client.IgnoreNotFound(c.Delete(t.Context(), leader)))
			simulateAllReady(c)
			emitted, progressing = reconcile()
			assert.NotEqual(t, reasonRolloutStalled, progressing.Reason)
			assert.NotContains(t, emitted, EventReasonRolloutStalled)
		})
	}
}

// Progressing is already False while a rollout is stalled, so it must drop the
// RolloutStalled reason when the set becomes Available.
func TestStalledReasonIsClearedWhenAvailable(t *testing.T) {
	ds := newDSWithRoles("ds", staticRole("prefill"))
	stalled := metav1.Condition{Type: string(disaggregatedsetv1.DisaggregatedSetProgressing), Status: metav1.ConditionFalse, Reason: reasonRolloutStalled, Message: "stalled"}
	require.True(t, setDisaggregatedSetCondition(ds, stalled))
	available := metav1.Condition{Type: string(disaggregatedsetv1.DisaggregatedSetAvailable), Status: metav1.ConditionTrue, Reason: "AllRolesReady", Message: "ready"}
	require.True(t, setDisaggregatedSetCondition(ds, available))
	progressing := meta.FindStatusCondition(ds.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing))
	assert.Equal(t, metav1.ConditionFalse, progressing.Status)
	assert.Equal(t, "AllRolesReady", progressing.Reason)
	assert.False(t, rolloutStalled(ds))
}

// A set that was Available stalls. Repeating the same status must not write or
// move LastTransitionTime.
func TestStalledStatusIsStable(t *testing.T) {
	ds := newDSWithRoles("ds", staticRole("prefill"))
	past := metav1.NewTime(time.Now().Add(-time.Hour))
	require.True(t, setDisaggregatedSetCondition(ds, metav1.Condition{Type: string(disaggregatedsetv1.DisaggregatedSetAvailable), Status: metav1.ConditionTrue, Reason: "AllRolesReady"}))
	stalled := metav1.Condition{Type: string(disaggregatedsetv1.DisaggregatedSetProgressing), Status: metav1.ConditionFalse, Reason: reasonRolloutStalled, Message: "stalled"}
	require.True(t, setDisaggregatedSetCondition(ds, stalled))
	assert.True(t, meta.IsStatusConditionFalse(ds.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetAvailable)))
	for i := range ds.Status.Conditions {
		ds.Status.Conditions[i].LastTransitionTime = past
	}
	assert.False(t, setDisaggregatedSetCondition(ds, stalled), "an unchanged stall must not write the status")

	require.True(t, setDisaggregatedSetCondition(ds, metav1.Condition{Type: string(disaggregatedsetv1.DisaggregatedSetAvailable), Status: metav1.ConditionTrue, Reason: "AllRolesReady"}))
	progressing := meta.FindStatusCondition(ds.Status.Conditions, string(disaggregatedsetv1.DisaggregatedSetProgressing))
	assert.Equal(t, "AllRolesReady", progressing.Reason)
	assert.True(t, progressing.LastTransitionTime.Equal(&past), "Progressing stayed False")
}

func TestTargetHeldRoles(t *testing.T) {
	now := time.Now()
	lws := revisionLWS("target", testRoleDecode, 1, 0, now)
	pod := func(group, worker string, status corev1.PodStatus) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "target-" + group + "-" + worker, Namespace: testNamespace, Labels: map[string]string{
				leaderworkersetv1.SetNameLabelKey: lws.Name, leaderworkersetv1.GroupIndexLabelKey: group, leaderworkersetv1.WorkerIndexLabelKey: worker,
			}},
			Status: status,
		}
	}
	running := corev1.PodStatus{Phase: corev1.PodRunning}
	unschedulable := podWithSchedulingCondition(corev1.PodPending, corev1.ConditionFalse,
		corev1.PodReasonUnschedulable, metav1.NewTime(now.Add(-unschedulablePodGracePeriod-time.Second))).Status
	exhausted := func(group string) *corev1.Pod {
		p := pod(group, "0", running)
		p.Annotations = map[string]string{leaderworkersetv1.GroupRestartBudgetExhaustedAnnotationKey: "true"}
		return p
	}
	gated := func(group string) *corev1.Pod {
		p := pod(group, "0", corev1.PodStatus{Phase: corev1.PodPending})
		p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: leaderworkersetv1.GroupReplacementSchedulingGate}}
		return p
	}
	for name, tc := range map[string]struct {
		replicas            int32
		pods                []client.Object
		rejected, exhausted bool
	}{
		"NotReady siblings of a rejected worker":              {replicas: 1, pods: []client.Object{pod("0", "0", running), pod("0", "1", running), pod("0", "2", unschedulable)}, rejected: true},
		"another group is starting":                           {replicas: 2, pods: []client.Object{pod("0", "0", running), pod("0", "1", unschedulable), pod("1", "0", running)}},
		"a group has no Pods yet":                             {replicas: 2, pods: []client.Object{pod("0", "0", running), pod("0", "1", unschedulable)}},
		"a rejected worker of an exhausted group":             {replicas: 1, pods: []client.Object{exhausted("0"), pod("0", "1", unschedulable)}, exhausted: true},
		"an exhausted group holds back its gated replacement": {replicas: 1, pods: []client.Object{exhausted("a"), gated("b")}, exhausted: true},
		"a gated leader beyond the exhausted groups":          {replicas: 2, pods: []client.Object{exhausted("a"), gated("b"), gated("c")}},
	} {
		t.Run(name, func(t *testing.T) {
			lws := lws.DeepCopy()
			lws.Spec.Replicas = ptr.To(tc.replicas)
			target := disaggregatedsetutils.RevisionRoles{Roles: map[string]*leaderworkersetv1.LeaderWorkerSet{testRoleDecode: lws}}
			podLists := 0
			c := interceptor.NewClient(newTestClient(tc.pods...), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PodList); ok {
					podLists++
				}
				return c.List(ctx, list, opts...)
			}})
			pods, roles := newPodCache(newTestLWSManager(c)), []string{testRoleDecode}
			_, err := targetUnschedulableRoles(t.Context(), target, roles, rolloutReadiness{}, pods)
			require.NoError(t, err)
			_, err = targetPendingReplacements(t.Context(), target, roles, rolloutReadiness{}, pods)
			require.NoError(t, err)
			rejected, exhausted, err := targetHeldRoles(t.Context(), target, roles, rolloutReadiness{}, pods)
			require.NoError(t, err)
			assert.Equal(t, []bool{tc.rejected}, rejected, "rejected")
			assert.Equal(t, []bool{tc.exhausted}, exhausted, "exhausted")
			assert.Equal(t, 1, podLists, "one pass lists the Pods of a LWS once")
		})
	}
}
