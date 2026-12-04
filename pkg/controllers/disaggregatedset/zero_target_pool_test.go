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
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
	disaggregatedsetutils "sigs.k8s.io/lws/pkg/utils/disaggregatedset"
)

func TestZeroTargetReleaseStep(t *testing.T) {
	cases := map[string]struct {
		initial, target RoleReplicaState
		config          []RollingUpdateConfig
		wantKind        StepKind
		wantPast        RoleReplicaState
		wantNew         RoleReplicaState
	}{
		// kubernetes-sigs/lws#1292: y cannot surge and x cannot become
		// unavailable, so neither moves without the release.
		"peer without surge releases the zero-target role": {
			initial: RoleReplicaState{1, 0}, target: RoleReplicaState{0, 2},
			config:   []RollingUpdateConfig{{MaxSurge: 1}, {MaxUnavailable: 1}},
			wantKind: ZeroTargetReleaseStep, wantPast: RoleReplicaState{0, 0}, wantNew: RoleReplicaState{0, 0},
		},
		"peer with surge grows first and the zero-target role stays": {
			initial: RoleReplicaState{1, 0}, target: RoleReplicaState{0, 2},
			config:   []RollingUpdateConfig{{MaxSurge: 1}, {MaxSurge: 1}},
			wantKind: OrdinaryStep, wantPast: RoleReplicaState{1, 0}, wantNew: RoleReplicaState{0, 1},
		},
		// An External role under Deferred scale-down keeps a positive target.
		"a role that keeps a target keeps its budget": {
			initial: RoleReplicaState{1, 0}, target: RoleReplicaState{1, 2},
			config:   []RollingUpdateConfig{{MaxSurge: 1}, {MaxUnavailable: 1}},
			wantKind: OrdinaryStep, wantPast: RoleReplicaState{1, 0}, wantNew: RoleReplicaState{1, 2},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			state := newSimulationState(tc.initial, tc.target, tc.config)
			step := ComputeNextStep(state)
			require.NotNil(t, step)
			assert.Equal(t, tc.wantKind, step.Kind)
			assert.Equal(t, tc.wantPast, step.Past)
			assert.Equal(t, tc.wantNew, step.New)
			require.NoError(t, validateUpdateStep(state, step))
		})
	}
}

func TestPrefersEmergencyStep(t *testing.T) {
	bootstrap := &UpdateStep{Kind: BootstrapSurgeStep}
	release := &UpdateStep{Kind: ZeroTargetReleaseStep}
	assert.True(t, prefersEmergencyStep(nil, release), "the first emergency step is kept")
	assert.True(t, prefersEmergencyStep(release, bootstrap), "a later bootstrap beats an earlier release")
	assert.False(t, prefersEmergencyStep(bootstrap, release), "a later release never replaces a bootstrap")
	assert.False(t, prefersEmergencyStep(bootstrap, bootstrap), "the first bootstrap is kept")
	assert.False(t, prefersEmergencyStep(release, release), "the first release is kept")
}

func TestZeroTargetReleaseStepIsRejectedWhenOrdinaryProgressExists(t *testing.T) {
	state := newSimulationState(RoleReplicaState{1, 0}, RoleReplicaState{0, 2}, []RollingUpdateConfig{{MaxSurge: 1}, {MaxSurge: 1}})
	step := &UpdateStep{Past: RoleReplicaState{0, 0}, New: RoleReplicaState{0, 0}, Kind: ZeroTargetReleaseStep}
	require.Error(t, validateUpdateStep(state, step))
}

// The reproducer from kubernetes-sigs/lws#1292 through the executor, with
// native StatefulSet/ReplicaSet simulation and subrole assignment.
func TestZeroTargetSubRoleRollout(t *testing.T) {
	cases := map[string]struct {
		ySurge, yUnavailable int
		wantRelease          bool
	}{
		// y cannot surge, so x is released first with a Warning event.
		"peer without surge": {ySurge: 0, yUnavailable: 1, wantRelease: true},
		// y can surge, so x keeps serving until y is Ready.
		"peer with surge": {ySurge: 1, yUnavailable: 0, wantRelease: false},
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
				executor := newTestExecutor(old.manager.client)
				executor.LWSManager = old.manager
				recorder := executor.Record.(*events.FakeRecorder)
				desired := resolveDesiredReplicasByRole(old.ds, nil)
				groups := func(f *subRoleFixture) int { return len(f.observe().Groups) }
				complete, drainedBeforeGrowth, outage, targetReady := false, false, false, 0
				for i := 0; i < 24 && !complete; i++ {
					var err error
					_, complete, err = executor.reconcileExistingRollout(t.Context(), old.ds, 0,
						disaggregatedsetutils.RevisionRolesList{old.revision("old")}, target.revision("target"), desired)
					require.NoError(t, err)
					old.native()
					target.native()
					drainedBeforeGrowth = drainedBeforeGrowth || groups(old)+groups(target) == 0
					outage = outage || groups(old) == 0 && targetReady == 0
					if i >= 6 { // New groups start slowly, so an early drain shows as an outage.
						markZeroTargetGroupsReady(t, target)
						targetReady = groups(target)
					}
					target.sync()
				}
				require.True(t, complete)
				assert.Equal(t, tc.wantRelease, outage, "the parent loses its last Ready group only when y cannot surge")
				assert.Equal(t, tc.wantRelease, drainedBeforeGrowth, "x drains before y has a group only when y cannot surge")
				require.JSONEq(t, `{"x":0,"y":2}`, target.observe().LWS.Annotations[subRoleReplicasAnnotation])

				emitted := ""
				for len(recorder.Events) > 0 {
					emitted += <-recorder.Events
				}
				assert.Equal(t, tc.wantRelease, strings.Contains(emitted, EventReasonZeroTargetRelease), emitted)
				if tc.wantRelease {
					assert.Contains(t, emitted, "model/x")
				}
			})
		}
	}
}

// Ordinary roles are planner leaves like sub-roles, so moving all groups from
// one role to another without surge uses the same release.
func TestZeroTargetOrdinaryRoleRollout(t *testing.T) {
	createdAt := time.Now()
	objects := revisionLWSObjects("old", [2]int32{1, 0}, [2]int32{1, 0}, [2]int32{1, 0}, createdAt)
	objects = append(objects, revisionLWSObjects("new", [2]int32{}, [2]int32{}, [2]int32{0, 2}, createdAt.Add(time.Hour))...)
	fakeClient := newTestClient(objects...)
	executor := newTestExecutor(fakeClient)
	recorder := executor.Record.(*events.FakeRecorder)
	ds := newTwoRoleTestDisaggregatedSet([2]int32{0, 2}, [2]int{1, 0}, [2]int{0, 1})

	_, complete := reconcileExistingForTest(t, executor, ds, "new")
	require.False(t, complete)
	assertRevisionReplicas(t, fakeClient, "old", [2]int32{})
	assertRevisionReplicas(t, fakeClient, "new", [2]int32{})
	emitted := ""
	for len(recorder.Events) > 0 {
		emitted += <-recorder.Events
	}
	assert.Contains(t, emitted, EventReasonZeroTargetRelease)
	assert.Contains(t, emitted, testRoleNames()[0])

	for tick := 0; tick < 12 && !complete; tick++ {
		simulateAllReady(fakeClient)
		_, complete = reconcileExistingForTest(t, executor, ds, "new")
	}
	require.True(t, complete)
	assertRevisionReplicas(t, fakeClient, "new", [2]int32{0, 2})
}

// Under Deferred scale-down an External sub-role keeps its target Spec while
// old capacity overlaps it. Its rollout target is then 1 although the desired
// count is 0, so maxUnavailable: 0 still protects the old Ready group.
func TestDeferredExternalSubRoleIsNotReleased(t *testing.T) {
	old := newSubRoleFixture(t, 0, "x")
	target := old.withRevision("target", "x")
	old.ds.Spec.Roles = []disaggregatedsetv1.DisaggregatedRoleSpec{{Name: "model", SubRoles: []disaggregatedsetv1.DisaggregatedSubRoleSpec{
		{Name: "x", Replicas: ptr.To[int32](0), MaxSurge: ptr.To(intstr.FromInt(1)), MaxUnavailable: ptr.To(intstr.FromInt(0)),
			Scaling: &disaggregatedsetv1.RoleScaling{Mode: disaggregatedsetv1.RoleScalingExternal}},
		{Name: "y", Replicas: ptr.To[int32](2), MaxSurge: ptr.To(intstr.FromInt(0)), MaxUnavailable: ptr.To(intstr.FromInt(1))},
	}}}
	executor := newTestExecutor(old.manager.client)
	executor.LWSManager = old.manager
	desired := map[string]int{"model/x": 0, "model/y": 2}

	encoded, err := maxUnavailableAnnotation(old.ds, []string{"model/x", "model/y"}, desired)
	require.NoError(t, err)
	assert.JSONEq(t, `{"model/x":0,"model/y":1}`, encoded)

	for range 6 {
		_, complete, err := executor.reconcileExistingRollout(t.Context(), old.ds, 0,
			disaggregatedsetutils.RevisionRolesList{old.revision("old")}, target.revision("target"), desired)
		require.NoError(t, err)
		require.False(t, complete)
		old.native()
		target.native()
		require.Len(t, old.observe().Groups, 1, "x keeps its old Ready group while its rollout target is 1")
	}
}

func markZeroTargetGroupsReady(t *testing.T, f *subRoleFixture) {
	t.Helper()
	for _, group := range f.observe().Groups {
		for _, pod := range group.Pods {
			if pod.Spec.NodeName == "" {
				pod.Spec.NodeName = "node"
				require.NoError(t, f.manager.client.Update(t.Context(), pod))
			}
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			require.NoError(t, f.manager.client.Status().Update(t.Context(), pod))
		}
	}
}

// The release Warning is recorded before any drain write. If draining the
// second zero-target role fails, the retry no longer sees the first one as
// released, so an event recorded afterwards would never name it.
func TestZeroTargetReleaseEventSurvivesPartialDrain(t *testing.T) {
	createdAt := time.Now()
	roles := []string{"x", "w", "y"}
	objects := []client.Object{
		revisionLWS("old", "x", 1, 1, createdAt, 1),
		revisionLWS("old", "w", 1, 1, createdAt, 1),
		revisionLWS("old", "y", 0, 0, createdAt, 0),
	}
	for _, role := range roles {
		objects = append(objects, revisionLWS("new", role, 0, 0, createdAt.Add(time.Hour), 0))
	}
	writes := 0
	fakeClient := interceptor.NewClient(newTestClient(objects...), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if writes++; writes == 2 {
				return fmt.Errorf("injected write failure for %s", obj.GetName())
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	executor := newTestExecutor(fakeClient)
	recorder := executor.Record.(*events.FakeRecorder)
	ds := newTestDisaggregatedSet(
		makeRoleSpec("x", 0, corev1.PodSpec{}, intstr.FromInt(1), intstr.FromInt(0)),
		makeRoleSpec("w", 0, corev1.PodSpec{}, intstr.FromInt(1), intstr.FromInt(0)),
		makeRoleSpec("y", 2, corev1.PodSpec{}, intstr.FromInt(0), intstr.FromInt(1)),
	)
	old, target, err := executor.LWSManager.GetRevisionRolesList(t.Context(), ds, 0, "new")
	require.NoError(t, err)
	_, _, err = executor.reconcileExistingRollout(t.Context(), ds, 0, old, *target, resolveDesiredReplicasByRole(ds, nil))
	require.ErrorContains(t, err, "injected write failure")
	require.Equal(t, 2, writes, "the first zero-target role is drained before the second write fails")

	emitted := ""
	for len(recorder.Events) > 0 {
		emitted += <-recorder.Events
	}
	assert.Contains(t, emitted, EventReasonZeroTargetRelease)
	assert.Contains(t, emitted, "[x w]")
}
