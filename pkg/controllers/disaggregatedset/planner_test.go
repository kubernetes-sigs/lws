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

package disaggregatedset

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

func configs(surge, unavailable []int) []RollingUpdateConfig {
	result := make([]RollingUpdateConfig, len(surge))
	for i := range surge {
		result[i] = RollingUpdateConfig{MaxSurge: surge[i], MaxUnavailable: unavailable[i]}
	}
	return result
}

func requiredRoles(replicas RoleReplicaState) []bool {
	required := make([]bool, len(replicas))
	for i, count := range replicas {
		required[i] = count > 0
	}
	return required
}

func rolloutState(
	initial, activeSpec, activeReady, parkedSpec, parkedReady,
	newSpec, newReady, target RoleReplicaState,
	config []RollingUpdateConfig,
) RolloutState {
	state := RolloutState{
		ActiveOld: ActiveRevisionState{RevisionState: testRevisionState(initial, activeSpec, activeReady), InitialReplicas: slicesClone(initial)},
		Target: TargetRevisionState{
			RevisionState: testRevisionState(target, newSpec, newReady), DesiredReplicas: slicesClone(target),
			UnschedulableRoles: make([]bool, len(target)),
		},
		AvailabilityBaseline: testAvailabilityBaseline(initial, activeSpec, parkedSpec, target),
		Config:               append([]RollingUpdateConfig(nil), config...),
	}
	if parkedSpec != nil {
		state.ParkedOld = []ParkedRevisionState{testRevisionState(parkedSpec, parkedSpec, parkedReady)}
	}
	return state
}

func testRevisionState(initial, spec, ready RoleReplicaState) RevisionState {
	return RevisionState{
		RequiredRoles: requiredRoles(initial), SpecReplicas: slicesClone(spec),
		RawReadyReplicas: slicesClone(ready), ReadyReplicas: slicesClone(ready),
	}
}

func testAvailabilityBaseline(initial, activeSpec, parkedSpec, target RoleReplicaState) RoleReplicaState {
	availabilityBaseline := make(RoleReplicaState, len(initial))
	includeBaseline := func(initial, spec RoleReplicaState) {
		if replicaSum(spec) == 0 {
			return
		}
		overlapsTarget := false
		for i, replicas := range initial {
			overlapsTarget = overlapsTarget || replicas > 0 && target[i] > 0
		}
		for i, replicas := range initial {
			if target[i] > 0 || !overlapsTarget {
				availabilityBaseline[i] = max(availabilityBaseline[i], replicas)
			}
		}
	}
	includeBaseline(initial, activeSpec)
	// Tests with a larger parked initial count set AvailabilityBaseline explicitly.
	includeBaseline(parkedSpec, parkedSpec)
	return availabilityBaseline
}

func TestZeroFloorRolloutCompletesWithoutSpareCapacity(t *testing.T) {
	for _, desired := range [][]int{{1, 2}, {2, 1}, {1, 5}, {1, 2, 4}} {
		t.Run(fmt.Sprint(desired), func(t *testing.T) {
			zero, unavailable := make([]int, len(desired)), make([]int, len(desired))
			for i := range unavailable {
				unavailable[i] = 1
			}
			state := rolloutState(desired, desired, desired, nil, nil, zero, zero, desired, configs(zero, unavailable))
			capacity, complete := replicaSum(desired), false
			for range 4 * capacity {
				step := ComputeNextStep(state)
				require.NotNil(t, step, "the rollout must progress without extra capacity")
				require.Equal(t, OrdinaryStep, step.Kind)
				require.NoError(t, validateUpdateStep(state, step))
				state.ActiveOld.observeFullyReady(step.Past)
				state.Target.SpecReplicas = slices.Clone(step.New)
				for i := range desired {
					// Check the budget before any new group becomes Ready.
					require.GreaterOrEqual(t, step.Past[i]+state.Target.ReadyReplicas[i], desired[i]-1)
				}
				free := capacity - replicaSum(step.Past) - replicaSum(state.Target.ReadyReplicas)
				require.GreaterOrEqual(t, free, 0)
				for i, spec := range step.New {
					added := min(free, spec-state.Target.ReadyReplicas[i])
					require.GreaterOrEqual(t, added, 0)
					state.Target.ReadyReplicas[i] += added
					free -= added
				}
				state.Target.RawReadyReplicas = slices.Clone(state.Target.ReadyReplicas)
				if replicaSum(step.Past) == 0 && slices.Equal(state.Target.ReadyReplicas, desired) {
					complete = true
					break
				}
			}
			require.True(t, complete)
		})
	}
}

func TestPartialRevisionKeepsPeerReadyBudget(t *testing.T) {
	for _, tightened := range []bool{false, true} {
		t.Run(fmt.Sprint("policy tightened=", tightened), func(t *testing.T) {
			state := rolloutState([]int{1, 2}, []int{0, 1}, []int{0, 1}, nil, nil,
				[]int{1, 1}, []int{0, 0}, []int{1, 2}, configs([]int{0, 0}, []int{1, 1}))
			if tightened {
				state.Config[0] = RollingUpdateConfig{MaxSurge: 1}
			}
			require.Nil(t, ComputeNextStep(state), "old Decode must remain until a replacement is Ready")
			require.Error(t, validateUpdateStep(state, &UpdateStep{Past: []int{0, 0}, New: []int{1, 1}}))
			state.Target.RawReadyReplicas, state.Target.ReadyReplicas = []int{0, 1}, []int{0, 1}
			step := ComputeNextStep(state)
			require.NotNil(t, step)
			require.Equal(t, []int{0, 0}, step.Past)
			require.NoError(t, validateUpdateStep(state, step))
		})
	}
}

func TestRevisionOutageRequiresLiveRoleBudget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		desired     []int
		unavailable []int
		allowed     bool
	}{
		{"live zero floor", []int{1, 2}, []int{1, 1}, true},
		{"positive floors despite readiness loss", []int{1, 2}, []int{0, 1}, false},
		{"removed role is not permission", []int{0, 2}, []int{1, 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := rolloutState([]int{1, 2}, []int{1, 2}, []int{0, 2}, nil, nil,
				[]int{0, 0}, []int{0, 0}, tc.desired, configs([]int{1, 1}, tc.unavailable))
			require.Equal(t, tc.allowed, state.allowsRevisionOutage(state.ActiveOld.RevisionState))
			require.False(t, snapshotForRolloutState(state).oldDrain().preserves([]int{0, 0}),
				"an unready peer must not erase Decode's individual Ready budget")
		})
	}
}

func TestComputeNextStepIntersectsConstraints(t *testing.T) {
	tests := []struct {
		name               string
		state              RolloutState
		wantPast, wantNew  RoleReplicaState
		expectNoTransition bool
		wantBootstrap      bool
	}{
		{"complete rollout has no step", rolloutState(
			[]int{3, 6}, []int{0, 0}, []int{0, 0}, nil, nil, []int{4, 7}, []int{4, 7}, []int{3, 6},
			configs([]int{1, 1}, []int{0, 0})), nil, nil, true, false},
		{"fresh rollout grows within surge and pending bounds", rolloutState(
			[]int{4, 4}, []int{4, 4}, []int{4, 4}, nil, nil, []int{0, 0}, []int{0, 0}, []int{4, 4},
			configs([]int{1, 1}, []int{0, 0})), RoleReplicaState{4, 4}, RoleReplicaState{1, 1}, false, false},
		{"slow pods do not prevent another bounded batch", rolloutState(
			[]int{20, 20}, []int{18, 18}, []int{18, 18}, nil, nil, []int{2, 2}, []int{0, 0}, []int{20, 20},
			configs([]int{2, 2}, []int{2, 2})), RoleReplicaState{18, 18}, RoleReplicaState{4, 4}, false, false},
		{"fractional window holds a faster role", rolloutState(
			[]int{8, 4}, []int{8, 4}, []int{8, 4}, nil, nil, []int{0, 1}, []int{0, 1}, []int{8, 4},
			configs([]int{8, 0}, []int{0, 0})), nil, RoleReplicaState{4, 1}, false, false},
		{"complete parked capacity reduces this phase target", rolloutState(
			[]int{1, 1}, []int{1, 1}, []int{1, 1}, []int{1, 1}, []int{1, 1}, []int{0, 0}, []int{0, 0}, []int{2, 2},
			configs([]int{1, 1}, []int{0, 0})), nil, RoleReplicaState{1, 1}, false, false},
		{"zero budgets are genuinely blocked", rolloutState(
			[]int{1, 1}, []int{1, 1}, []int{1, 1}, nil, nil, []int{0, 0}, []int{0, 0}, []int{1, 1},
			configs([]int{0, 0}, []int{0, 0})), nil, nil, true, false},
		{"positive floors bootstrap when old unready groups occupy capacity", rolloutState(
			[]int{2, 5}, []int{2, 4}, []int{1, 4}, nil, nil, []int{0, 1}, []int{0, 1}, []int{2, 5},
			configs([]int{0, 0}, []int{1, 1})), RoleReplicaState{2, 4}, RoleReplicaState{1, 1}, false, true},
		{"interrupted rollout bootstraps a surge slot occupied by old revisions", rolloutState(
			[]int{1, 4}, []int{1, 1}, []int{1, 1}, []int{1, 3}, []int{1, 3}, []int{0, 1}, []int{0, 1}, []int{1, 4},
			configs([]int{1, 1}, []int{0, 0})), RoleReplicaState{1, 1}, RoleReplicaState{1, 1}, false, true},
		{"does not add replicas while the bootstrap replica is unready", rolloutState(
			[]int{2, 5}, []int{2, 4}, []int{1, 4}, nil, nil, []int{1, 1}, []int{0, 1}, []int{2, 5},
			configs([]int{0, 0}, []int{1, 1})), nil, nil, true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			step := ComputeNextStep(tc.state)
			if tc.expectNoTransition {
				assert.Nil(t, step)
				return
			}
			require.NotNil(t, step)
			assert.Equal(t, tc.wantBootstrap, step.Kind == BootstrapSurgeStep)
			if tc.wantPast != nil {
				assert.Equal(t, tc.wantPast, step.Past)
			}
			if tc.wantNew != nil {
				assert.Equal(t, tc.wantNew, step.New)
			}
		})
	}
}

func TestPhaseTargetSeedsEveryRequiredTargetRole(t *testing.T) {
	state := rolloutState(
		[]int{1, 4}, []int{1, 1}, []int{1, 1}, []int{1, 3}, []int{1, 3},
		[]int{0, 0}, []int{0, 0}, []int{1, 4},
		configs([]int{2, 2}, []int{0, 0}),
	)
	snapshot := snapshotForRolloutState(state)
	assert.Equal(t, RoleReplicaState{1, 1}, targetReplicasForActiveRevision(snapshot),
		"parked Prefill cannot replace the target revision's own Prefill")

	state = rolloutState(
		[]int{1, 4}, []int{1, 3}, []int{1, 3}, []int{1, 1}, []int{1, 1},
		[]int{0, 0}, []int{0, 0}, []int{1, 4},
		configs([]int{2, 2}, []int{0, 0}),
	)
	snapshot = snapshotForRolloutState(state)
	assert.Equal(t, RoleReplicaState{1, 3}, targetReplicasForActiveRevision(snapshot))
}

func TestComputeNextStepReplacesDisjointRolesFractionally(t *testing.T) {
	// The index-aligned dimensions are A, B, C: ordinary A is replaced by
	// ordinary B and C. Issued replicas alone cannot replace serving capacity.
	for _, tc := range []struct {
		name                       string
		old, oldReady, targetCount int
		targetSpec, targetReady    RoleReplicaState
		wantOld                    int
	}{
		{"target absent", 4, 4, 2, []int{0, 0}, []int{0, 0}, 4},
		{"target issued but unready", 4, 4, 2, []int{2, 2}, []int{0, 0}, 4},
		{"one target role absent", 4, 4, 2, []int{2, 0}, []int{2, 0}, 4},
		{"one target role unready", 4, 4, 2, []int{2, 2}, []int{2, 0}, 4},
		{"half replacement permits partial drain", 4, 4, 2, []int{2, 2}, []int{1, 1}, 2},
		{"least ready role bounds replacement", 4, 4, 2, []int{2, 2}, []int{2, 1}, 2},
		{"fractional replacement credit rounds down", 3, 3, 2, []int{2, 2}, []int{1, 1}, 2},
		{"API-sized baseline does not overflow replacement credit", 2147483647, 2147483647, 3, []int{3, 3}, []int{2, 2}, 715827883},
		{"complete replacement retires old", 4, 4, 2, []int{2, 2}, []int{2, 2}, 0},
		{"singleton targets unready", 2, 2, 1, []int{1, 1}, []int{0, 0}, 2},
		{"singleton target missing", 2, 2, 1, []int{1, 0}, []int{1, 0}, 2},
		{"singleton targets ready", 2, 2, 1, []int{1, 1}, []int{1, 1}, 0},
		{"one unready old pod is not free drain credit", 4, 3, 2, []int{2, 2}, []int{1, 1}, 3},
		{"two unready old pods leave no drain credit", 4, 2, 2, []int{2, 2}, []int{1, 1}, 4},
		{"fully unready old revision has no capacity to preserve", 4, 0, 2, []int{2, 2}, []int{0, 0}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := RoleReplicaState{tc.old, 0, 0}
			state := rolloutState(initial, initial, []int{tc.oldReady, 0, 0}, nil, nil,
				append([]int{0}, tc.targetSpec...), append([]int{0}, tc.targetReady...),
				[]int{0, tc.targetCount, tc.targetCount}, configs([]int{1, 1, 1}, []int{0, 0, 0}))
			past := initial
			if step := ComputeNextStep(state); step != nil {
				past = step.Past
				require.NoError(t, validateUpdateStep(state, step))
			}
			assert.Equal(t, tc.wantOld, past[0], "a drain may delete Ready old pods first")
		})
	}
}

func TestDisjointRoleReplacementLeavesOtherTransitionsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		initial, newSpec, newReady, target RoleReplicaState
		wantPast, wantNew                  RoleReplicaState
	}{
		{"same roles", []int{4, 4}, []int{1, 1}, []int{1, 1}, []int{4, 4}, []int{3, 3}, []int{1, 1}},
		{"remove one role", []int{4, 4}, []int{0, 1}, []int{0, 1}, []int{0, 4}, []int{2, 3}, []int{0, 1}},
		{"cold start", []int{0, 0}, []int{0, 0}, []int{0, 0}, []int{2, 2}, []int{0, 0}, []int{2, 2}},
		{"scale to zero", []int{4, 4}, []int{0, 0}, []int{0, 0}, []int{0, 0}, []int{0, 0}, []int{0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := rolloutState(tc.initial, tc.initial, tc.initial, nil, nil,
				tc.newSpec, tc.newReady, tc.target, configs([]int{1, 1}, []int{0, 0}))
			step := ComputeNextStep(state)
			require.NotNil(t, step)
			assert.Equal(t, tc.wantPast, step.Past)
			assert.Equal(t, tc.wantNew, step.New)
			require.NoError(t, validateUpdateStep(state, step))
		})
	}
}

func TestRemovedRoleBaselineDistinguishesRemovalFromReplacement(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		initial, spec, parked, floor RoleReplicaState
	}{
		{"ordinary removal", []int{4, 4}, []int{4, 4}, nil, []int{0, 4}},
		{"disjoint replacement", []int{4, 0}, []int{4, 0}, nil, []int{4, 0}},
		{"overlapping parked revision", []int{4, 0}, []int{4, 0}, []int{8, 1}, []int{4, 1}},
		{"overlapping active revision", []int{8, 1}, []int{8, 1}, []int{4, 0}, []int{4, 1}},
		{"drained disjoint history", []int{4, 0}, []int{0, 0}, []int{8, 1}, []int{0, 1}},
		{"all old revisions drained", []int{4, 0}, []int{0, 0}, nil, []int{0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := rolloutState(tc.initial, tc.spec, tc.spec, tc.parked, tc.parked,
				[]int{0, 1}, []int{0, 0}, []int{0, 4}, configs([]int{1, 1}, []int{0, 0}))
			assert.Equal(t, tc.floor, state.AvailabilityBaseline)
			for i := range state.Config {
				assert.Equal(t, max(tc.floor[i], state.Target.DesiredReplicas[i]), snapshotForRolloutState(state).availabilityFloor(i), "role %d", i)
			}
		})
	}
}

func TestScaleUpCoordinationBootstrapPreservesDesiredFloor(t *testing.T) {
	for _, immediate := range []bool{false, true} {
		state := rolloutState([]int{2, 3}, []int{2, 2}, []int{2, 2}, nil, nil,
			[]int{2, 1}, []int{2, 1}, []int{4, 3}, configs([]int{2, 0}, []int{0, 1}))
		state.ScaleDownDuringRollout = immediate
		step := ComputeNextStep(state)
		require.Equal(t, &UpdateStep{Past: []int{2, 2}, New: []int{4, 2}, Kind: BootstrapSurgeStep}, step)
		require.NoError(t, validateUpdateStep(state, step))
		assertScalingSafety(t, state, step)
		state.Target.SpecReplicas = step.New
		if pending := ComputeNextStep(state); pending != nil {
			require.False(t, pending.Kind == BootstrapSurgeStep, "do not stack another slot while the first one is unready")
			require.Equal(t, step.New, pending.New)
			require.NoError(t, validateUpdateStep(state, pending))
			assertScalingSafety(t, state, pending)
		}
		// Once observed Ready, that extra group unblocks ordinary coordinated
		// progress. Neither policy needs to relax the desired availability floor.
		for range 20 {
			state.Target.RawReadyReplicas, state.Target.ReadyReplicas = state.Target.SpecReplicas, state.Target.SpecReplicas
			step = ComputeNextStep(state)
			if step == nil {
				break
			}
			require.NoError(t, validateUpdateStep(state, step))
			assertScalingSafety(t, state, step)
			state.ActiveOld.SpecReplicas, state.ActiveOld.RawReadyReplicas, state.ActiveOld.ReadyReplicas = step.Past, step.Past, step.Past
			state.Target.SpecReplicas = step.New
		}
		require.Equal(t, []int{0, 0}, state.ActiveOld.SpecReplicas)
		require.Equal(t, state.Target.DesiredReplicas, state.Target.SpecReplicas)
	}
}

func TestScaleUpRetiresBootstrapExcessBeforeContinuing(t *testing.T) {
	for _, immediate := range []bool{false, true} {
		state := rolloutState([]int{2, 7}, []int{2, 7}, []int{2, 7}, nil, nil,
			[]int{0, 0}, []int{0, 0}, []int{8, 7}, configs([]int{1, 1}, []int{0, 1}))
		state.ScaleDownDuringRollout = immediate
		bootstraps := 0
		for range 20 {
			step := ComputeNextStep(state)
			if step == nil {
				break
			}
			require.NoError(t, validateUpdateStep(state, step))
			assertScalingSafety(t, state, step)
			state.ActiveOld.SpecReplicas, state.ActiveOld.RawReadyReplicas, state.ActiveOld.ReadyReplicas = step.Past, step.Past, step.Past
			state.Target.SpecReplicas = step.New
			if step.Kind == BootstrapSurgeStep {
				bootstraps++
				// Leave this growth unready for another observation. A safe old
				// correction may proceed, but another surge slot cannot stack.
				if pending := ComputeNextStep(state); pending != nil {
					require.False(t, pending.Kind == BootstrapSurgeStep)
					require.Equal(t, step.New, pending.New)
					require.NoError(t, validateUpdateStep(state, pending))
					assertScalingSafety(t, state, pending)
				}
			}
			state.Target.RawReadyReplicas, state.Target.ReadyReplicas = step.New, step.New
		}
		// Previously Deferred stopped at old [2,4], new [6,5], all Ready.
		require.Positive(t, bootstraps)
		require.Equal(t, []int{0, 0}, state.ActiveOld.SpecReplicas, "immediate=%v", immediate)
		require.Equal(t, state.Target.DesiredReplicas, state.Target.SpecReplicas)
	}
}

func TestScaleUpExcessDrainStaysWithinCapacityAndAvailability(t *testing.T) {
	for _, immediate := range []bool{false, true} {
		for _, tc := range []struct {
			name                               string
			targetSpec, targetRaw, targetReady int
			oldRaw, wantOld                    int
		}{
			{"one excess group", 5, 5, 5, 4, 3},
			{"already at the ceiling", 4, 4, 4, 4, 4},
			{"already at the availability floor", 5, 2, 2, 4, 4},
			{"pending target deletion", 5, 3, 2, 4, 4},
			{"pending old deletion", 5, 2, 2, 5, 4},
		} {
			t.Run(tc.name, func(t *testing.T) {
				state := rolloutState([]int{2, 7}, []int{2, 4}, []int{2, 4}, nil, nil,
					[]int{6, tc.targetSpec}, []int{6, tc.targetReady}, []int{8, 7}, configs([]int{1, 1}, []int{0, 1}))
				state.ScaleDownDuringRollout = immediate
				state.ActiveOld.RawReadyReplicas[1] = tc.oldRaw
				state.Target.RawReadyReplicas[1] = tc.targetRaw
				past := state.ActiveOld.SpecReplicas
				if step := ComputeNextStep(state); step != nil {
					require.NoError(t, validateUpdateStep(state, step))
					assertScalingSafety(t, state, step)
					past = step.Past
				}
				require.Equal(t, []int{2, tc.wantOld}, past)
			})
		}
	}
	// The exception does not change Deferred retirement pacing without
	// increased demand, or for a removed role even when another role grows.
	for _, desired := range [][]int{{2, 7}, {1, 7}, {8, 0}} {
		state := rolloutState([]int{2, 7}, []int{2, 4}, []int{2, 4}, nil, nil,
			[]int{6, 5}, []int{6, 5}, desired, configs([]int{1, 1}, []int{0, 1}))
		bounded := boundDrainingSnapshotTargets(snapshotForRolloutState(state), []int{2, 0})
		require.Equal(t, []int{2, 4}, bounded, "desired=%v", desired)
	}
}

func TestDisjointGrowthCountsHistoricalRevisionLayouts(t *testing.T) {
	initial := []RoleReplicaState{{6, 6, 0, 0}, {4, 0, 2, 2}}
	for _, sharedSpec := range []int{0, 2} {
		old := []RoleReplicaState{{1, 1, 0, 0}, {2, 0, sharedSpec, sharedSpec}}
		for active := range 2 {
			for _, advance := range []bool{false, true} {
				parked := 1 - active
				state := rolloutState(initial[active], old[active], old[active], old[parked], old[parked],
					[]int{0, 0, 4, 4}, []int{0, 0, 4, 4}, []int{0, 0, 6, 6}, configs([]int{0, 0, 1, 1}, []int{1, 1, 0, 0}))
				// Preserve both revisions' history even after shared Specs reach zero.
				state.ParkedOld[0].RequiredRoles = requiredRoles(initial[parked])
				state.AvailabilityBaseline = []int{6, 6, 2, 2}
				state.ScaleDownDuringRollout = advance
				snapshot := snapshotForRolloutState(state)
				for i := range snapshot.Config {
					assert.Equal(t, old[0][i]+old[1][i], snapshot.old.spec[i], "all old replicas still count against surge")
					assert.Equal(t, old[0][i], snapshot.old.disjointSpec[i], "active=%d sharedSpec=%d role=%d", active, sharedSpec, i)
				}
				assert.Equal(t, RoleReplicaState{0, 0, 6, 6}, disjointGrowthLimits(snapshot), "only the disjoint revision counts against its baseline")
			}
		}
	}
}

func TestRemovedRoleReadinessUsesItsHistoricalRevisions(t *testing.T) {
	initial := []RoleReplicaState{{1, 0, 1}, {0, 0, 4}}
	current := []RoleReplicaState{{1, 0, 1}, {0, 0, 1}}
	for active := range 2 {
		state := rolloutState(initial[active], current[active], current[active], current[1-active], current[1-active],
			[]int{5, 5, 0}, []int{2, 2, 0}, []int{4, 4, 0}, configs([]int{0, 0, 0}, []int{0, 4, 1}))
		state.AvailabilityBaseline = []int{1, 0, 4}
		snapshot := snapshotForRolloutState(state)
		require.Equal(t, 1, snapshot.oldDrain().roles[2].observed.serving, "A/W does not contribute to the disjoint W baseline")
		require.Equal(t, 1, snapshot.oldDrain().roles[2].observed.individual)
		require.Equal(t, active == 0, snapshot.excludesActive(2))
		require.Equal(t, 1, snapshot.activeReady[2].usable, "physical W readiness still controls revision completeness")
		if active == 0 {
			state.ParkedOld[0].ReadyReplicas[2] = 0 // Disjoint W is already committed to deletion.
			require.Nil(t, ComputeNextStep(state), "target A2 cannot replace old A1 below the desired A4 floor")
			state.Target.RawReadyReplicas[0], state.Target.ReadyReplicas[0] = 4, 4
			step := ComputeNextStep(state)
			require.NotNil(t, step)
			require.Equal(t, []int{0, 0, 0}, step.Past, "unrelated pending W loss must not prevent retiring A/W")
			require.NoError(t, validateUpdateStep(state, step))
			state.Target.RawReadyReplicas, state.Target.ReadyReplicas = []int{0, 2, 0}, []int{0, 2, 0}
			require.Equal(t, current[active], snapshotForRolloutState(state).oldDrain().minimumTargets(),
				"when old A must serve, its physical W must remain Ready too")
		}
	}
}

func TestDisjointGrowthPastLastOldGroupsUsesSharedReadiness(t *testing.T) {
	// A needs its last a/c groups to stay complete. B still supplies the last
	// b replica below the target floor. All-Ready target b2/d4 must be able to
	// grow, without deleting either old revision to manufacture headroom.
	initial := []RoleReplicaState{{2, 4, 0, 0}, {5, 0, 8, 2}}
	old := []RoleReplicaState{{1, 1, 0, 0}, {1, 0, 1, 1}}
	for active := range 2 {
		for _, immediate := range []bool{false, true} {
			for _, tc := range []struct {
				spec, ready, want RoleReplicaState
			}{
				{[]int{0, 0, 2, 4}, []int{0, 0, 2, 4}, []int{0, 0, 3, 5}},
				// P's third group is still loading; D can use the existing shared Ready credit.
				{[]int{0, 0, 3, 4}, []int{0, 0, 2, 4}, []int{0, 0, 3, 5}},
				{[]int{0, 0, 2, 4}, []int{0, 0, 2, 3}, nil},
				{[]int{0, 0, 2, 4}, []int{0, 0, 0, 4}, nil},
				{[]int{0, 0, 2, 4}, []int{0, 0, 2, 0}, nil},
			} {
				state := rolloutState(initial[active], old[active], old[active], old[1-active], old[1-active],
					tc.spec, tc.ready, []int{0, 0, 3, 7}, configs([]int{1, 1, 2, 0}, []int{1, 1, 0, 2}))
				state.ParkedOld[0].RequiredRoles = requiredRoles(initial[1-active])
				state.AvailabilityBaseline = []int{2, 4, 8, 2}
				state.ScaleDownDuringRollout = immediate
				step := ComputeNextStep(state)
				if tc.want == nil {
					require.Nil(t, step, "no new shared Ready credit: ready=%v", tc.ready)
					continue
				}
				require.NotNil(t, step, "shared Ready credit must make progress: active=%d immediate=%v", active, immediate)
				require.Equal(t, old[active], step.Past, "old completeness and availability still protect the last groups")
				want := slices.Clone(tc.want)
				if active == 0 {
					// A permits ceil(3*2/7)=1 pending b; B's larger saved b
					// count permits ceil(8*2/8)=2. Both can advance d.
					want[2] = max(tc.spec[2], 2)
				}
				require.Equal(t, want, step.New)
				require.NoError(t, validateUpdateStep(state, step))
				state.Target.SpecReplicas = slices.Clone(step.New)
				if next := ComputeNextStep(state); next != nil {
					require.Equal(t, step.New, next.New, "do not stack another batch before the issued groups become Ready")
				}
			}
		}
	}
}

func TestDisjointGrowthDoesNotSubtractParkedCapacityFromItsTarget(t *testing.T) {
	state := rolloutState([]int{4, 0, 0}, []int{1, 0, 0}, []int{1, 0, 0}, []int{0, 1, 3}, []int{0, 1, 3},
		[]int{0, 2, 4}, []int{0, 2, 4}, []int{0, 3, 7}, configs([]int{1, 1, 1}, []int{1, 0, 0}))
	// Parked P1/D3 cannot turn the target into P2/D4: old W retirement
	// measures replacement readiness against the full target P3/D7.
	require.Equal(t, RoleReplicaState{0, 3, 7}, targetReplicasForActiveRevision(snapshotForRolloutState(state)))
	step := ComputeNextStep(state)
	require.Equal(t, &UpdateStep{Past: []int{1, 0, 0}, New: []int{0, 2, 5}}, step)
	require.NoError(t, validateUpdateStep(state, step))
}

func TestDisjointBootstrapOnlyBorrowsForSharedRoles(t *testing.T) {
	for _, shared := range []bool{false, true} {
		var parked RoleReplicaState
		if shared {
			parked = []int{0, 2, 0}
		}
		state := rolloutState([]int{4, 0, 0}, []int{1, 0, 0}, []int{1, 0, 0}, parked, parked,
			[]int{0, 0, 1}, []int{0, 0, 1}, []int{0, 2, 2}, configs([]int{1, 0, 0}, []int{1, 1, 1}))
		snapshot := snapshotForRolloutState(state)
		_, bootstrap := snapshotWithBootstrapSurge(snapshot, targetReplicasForActiveRevision(snapshot), hardNewReplicaLimits(snapshot))
		require.Equal(t, shared, bootstrap, "only a role with old replicas can borrow a same-role surge slot")
		step := ComputeNextStep(state)
		expected := &UpdateStep{Past: []int{1, 0, 0}, New: []int{0, 1, 1}}
		if shared {
			expected.Kind = BootstrapSurgeStep
		}
		require.Equal(t, expected, step)
		require.NoError(t, validateUpdateStep(state, step))
	}
}

func TestDisjointRoleReplacementPreservesParkedCapacityAccounting(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		old, baseline                        int
		parkedSpec, parkedReady, targetReady RoleReplicaState
		wantOld                              int
	}{
		{"parked half replacement is not cross-role credit", 4, 4, []int{0, 1, 1}, []int{0, 1, 1}, []int{0, 0, 0}, 4},
		{"parked full replacement is not cross-role credit", 4, 4, []int{0, 2, 2}, []int{0, 2, 2}, []int{0, 0, 0}, 4},
		{"parked capacity cannot augment target progress", 4, 4, []int{0, 1, 1}, []int{0, 1, 1}, []int{0, 1, 1}, 2},
		{"overlapping parked role cannot fund the disjoint drain", 4, 4, []int{2, 1, 1}, []int{2, 1, 1}, []int{0, 0, 0}, 4},
		{"interrupted baseline survives restart", 2, 4, []int{2, 0, 0}, []int{2, 0, 0}, []int{0, 0, 0}, 2},
		{"interrupted revision can retire with replacement", 2, 4, []int{2, 0, 0}, []int{2, 0, 0}, []int{0, 1, 1}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := RoleReplicaState{tc.old, 0, 0}
			state := rolloutState(initial, initial, initial, tc.parkedSpec, tc.parkedReady,
				tc.targetReady, tc.targetReady, []int{0, 2, 2}, configs([]int{1, 1, 1}, []int{0, 0, 0}))
			state.AvailabilityBaseline = RoleReplicaState{tc.baseline, tc.parkedSpec[1], tc.parkedSpec[2]}
			past := initial
			if step := ComputeNextStep(state); step != nil {
				past = step.Past
				require.NoError(t, validateUpdateStep(state, step))
			}
			assert.Equal(t, tc.wantOld, past[0])
		})
	}
}

func TestDisjointRoleReplacementDoesNotSpendParkedCreditAcrossCandidates(t *testing.T) {
	// Older Y1 and newer X4 are replaced by target Y4. Y1 may retire on
	// another candidate's turn, so it cannot also authorize draining X.
	state := rolloutState([]int{4, 0}, []int{4, 0}, []int{4, 0}, []int{0, 1}, []int{0, 1},
		[]int{0, 1}, []int{0, 1}, []int{0, 4}, configs([]int{1, 1}, []int{0, 0}))
	first := ComputeNextStep(state)
	require.NotNil(t, first)
	assert.Equal(t, RoleReplicaState{3, 0}, first.Past)
	require.NoError(t, validateUpdateStep(state, first))
	// Observe the first drain, keep its new batch unready, then select Y1.
	next := rolloutState([]int{0, 1}, []int{0, 1}, []int{0, 1}, first.Past, first.Past,
		first.New, state.Target.ReadyReplicas, state.Target.DesiredReplicas, state.Config)
	next.AvailabilityBaseline = state.AvailabilityBaseline // X4/Y1 remains the shared baseline.
	require.Nil(t, ComputeNextStep(next), "Y1 remains needed while target Y is below its desired floor")
	next.Target.SpecReplicas, next.Target.RawReadyReplicas, next.Target.ReadyReplicas = []int{0, 4}, []int{0, 4}, []int{0, 4}
	second := ComputeNextStep(next)
	require.NotNil(t, second)
	assert.Equal(t, RoleReplicaState{0, 0}, second.Past)
	require.NoError(t, validateUpdateStep(next, second))
	assert.GreaterOrEqual(t, first.Past[0]+next.Target.ReadyReplicas[1], 4,
		"retiring parked Y must preserve a full X4/Y4 serving fraction")
}

func TestDisjointRoleReplacementKeepsFloorWhenOverlappingCandidateSelected(t *testing.T) {
	state := rolloutState([]int{4, 0}, []int{4, 0}, []int{4, 0}, []int{2, 1}, []int{2, 1},
		[]int{0, 1}, []int{0, 1}, []int{0, 4}, configs([]int{1, 1}, []int{0, 0}))
	first := ComputeNextStep(state)
	require.NotNil(t, first)
	assert.Equal(t, RoleReplicaState{3, 0}, first.Past, "only standalone X contributes to its disjoint baseline")
	require.NoError(t, validateUpdateStep(state, first))
	// The overlapping X2/Y1 may shed excess X, but must keep Y1 while target
	// Y is below its desired floor. Standalone X3 still has its separate floor.
	next := rolloutState([]int{2, 1}, []int{2, 1}, []int{2, 1}, first.Past, first.Past,
		first.New, state.Target.ReadyReplicas, state.Target.DesiredReplicas, state.Config)
	next.AvailabilityBaseline = state.AvailabilityBaseline
	past := next.ActiveOld.SpecReplicas
	if second := ComputeNextStep(next); second != nil {
		past = second.Past
		require.NoError(t, validateUpdateStep(next, second))
	}
	assert.Equal(t, RoleReplicaState{1, 1}, past, "shared Y1 and its same-revision X must remain together")
	assert.GreaterOrEqual(t, first.Past[0]+next.Target.ReadyReplicas[1], 4)
	assert.Equal(t, 2, past[1]+next.Target.ReadyReplicas[1], "do not worsen Y's existing readiness shortfall")
}

func TestDisjointRoleReplacementBoundsIntroducedRoleWhenOverlappingCandidateSelected(t *testing.T) {
	// Y overlaps the target, Z is new, and parked X keeps the disjoint phase
	// active. Neither target role may issue a second unready batch.
	state := rolloutState([]int{0, 1, 0}, []int{0, 1, 0}, []int{0, 1, 0}, []int{4, 0, 0}, []int{4, 0, 0},
		[]int{0, 1, 1}, []int{0, 0, 0}, []int{0, 4, 4}, configs([]int{1, 1, 1}, []int{0, 0, 0}))
	assert.Nil(t, ComputeNextStep(state))
}

func TestDisjointRoleReplacementDoesNotSpendPendingDeletionCredit(t *testing.T) {
	for _, revision := range []string{"target", "active"} {
		t.Run(revision, func(t *testing.T) {
			state := rolloutState([]int{4, 0, 0}, []int{4, 0, 0}, []int{4, 0, 0}, nil, nil,
				[]int{0, 2, 2}, []int{0, 1, 1}, []int{0, 2, 2}, configs([]int{1, 1, 1}, []int{0, 0, 0}))
			wantOld := 2
			switch revision {
			case "target":
				state.Target.RawReadyReplicas = RoleReplicaState{0, 2, 2}
				wantOld = 4 // Wait for the target's pending loss to settle below its desired floor.
			case "active":
				state.ActiveOld.SpecReplicas, state.ActiveOld.RawReadyReplicas = []int{3, 0, 0}, []int{3, 0, 0}
				state.ActiveOld.ReadyReplicas = RoleReplicaState{2, 0, 0}
				wantOld = 3
			}
			past := state.ActiveOld.SpecReplicas
			if step := ComputeNextStep(state); step != nil {
				past = step.Past
				require.NoError(t, validateUpdateStep(state, step))
			}
			assert.Equal(t, wantOld, past[0])
		})
	}
}

func TestDisjointRoleReplacementAppliesMaxUnavailableAfterReplacementCredit(t *testing.T) {
	for _, ready := range []int{0, 1} {
		for _, unavailable := range []int{0, 1, 4} {
			state := rolloutState([]int{4, 0, 0}, []int{4, 0, 0}, []int{4, 0, 0}, nil, nil,
				[]int{0, 2, 2}, []int{0, ready, ready}, []int{0, 2, 2}, configs([]int{1, 1, 1}, []int{unavailable, 0, 0}))
			past := state.ActiveOld.SpecReplicas
			if step := ComputeNextStep(state); step != nil {
				past = step.Past
				require.NoError(t, validateUpdateStep(state, step))
			}
			assert.Equal(t, max(0, 4-2*ready-unavailable), past[0], "ready=%d unavailable=%d", ready, unavailable)
		}
	}
}

func TestDisjointRoleReplacementBoundsPendingGrowth(t *testing.T) {
	state := rolloutState([]int{4, 0, 0}, []int{4, 0, 0}, []int{4, 0, 0}, nil, nil,
		[]int{0, 0, 0}, []int{0, 0, 0}, []int{0, 2, 2}, configs([]int{1, 1, 1}, []int{0, 0, 0}))
	step := ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{4, 0, 0}, step.Past)
	assert.Equal(t, RoleReplicaState{0, 1, 1}, step.New, "disjoint roles share the normal pending-replica budget")
	state.Target.SpecReplicas = step.New
	assert.Nil(t, ComputeNextStep(state), "an unready first batch cannot authorize another batch")
	state.Target.ReadyReplicas, state.Target.RawReadyReplicas = step.New, step.New
	step = ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{0, 2, 2}, step.New, "the Ready pair funds one further pending batch")
	assert.Equal(t, RoleReplicaState{2, 0, 0}, step.Past)
	require.NoError(t, validateUpdateStep(state, step))
	state.ActiveOld.SpecReplicas, state.ActiveOld.RawReadyReplicas, state.ActiveOld.ReadyReplicas = step.Past, step.Past, step.Past
	state.Target.SpecReplicas = step.New
	assert.Nil(t, ComputeNextStep(state), "the second batch also waits for replacement readiness")
	state.Target.ReadyReplicas, state.Target.RawReadyReplicas = step.New, step.New
	step = ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{0, 0, 0}, step.Past)
	require.NoError(t, validateUpdateStep(state, step))
	state.ActiveOld.SpecReplicas, state.ActiveOld.RawReadyReplicas, state.ActiveOld.ReadyReplicas = step.Past, step.Past, step.Past
	assert.Nil(t, ComputeNextStep(state), "the rollout converges after the replacement becomes Ready")
}

func TestComputeNextStepUsesRevisionAwareReadiness(t *testing.T) {
	// This is the corrected slide-7 state. Decode in C is Ready, but C has no
	// Ready Prefill, so none of C's readiness can authorize B's retirement.
	state := rolloutState(
		[]int{1, 1}, []int{1, 1}, []int{1, 1}, nil, nil,
		[]int{0, 2}, []int{0, 2}, []int{1, 2},
		configs([]int{1, 1}, []int{0, 0}),
	)
	step := ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{1, 1}, step.Past, "B must remain complete")
	assert.Equal(t, RoleReplicaState{1, 2}, step.New, "ordinary growth creates C Prefill")

	state.Target.SpecReplicas = RoleReplicaState{1, 2}
	state.Target.RawReadyReplicas = RoleReplicaState{1, 2}
	state.Target.ReadyReplicas = RoleReplicaState{1, 2}
	step = ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{0, 0}, step.Past, "B retires once C is complete and Ready")
	assert.Equal(t, RoleReplicaState{1, 2}, step.New)
}

func TestComputeNextStepReleasesCapacityForUnschedulableTargetRole(t *testing.T) {
	// A and B together provide exactly the 1P/4D availability floor. C's
	// bootstrap Prefill exists but cannot be scheduled. Retiring B releases a
	// Prefill slot and temporarily lowers usable Decode capacity from four to
	// three, which is the single unavailable replica permitted by the fallback.
	state := rolloutState(
		[]int{1, 4}, []int{1, 1}, []int{1, 1}, []int{1, 3}, []int{1, 3},
		[]int{1, 1}, []int{0, 1}, []int{1, 4},
		configs([]int{1, 1}, []int{0, 0}),
	)
	beforeBootstrap := state
	beforeBootstrap.Target.SpecReplicas = RoleReplicaState{0, 1}
	beforeBootstrap.Target.UnschedulableRoles = []bool{true, false}
	step := ComputeNextStep(beforeBootstrap)
	require.NotNil(t, step)
	assert.True(t, step.Kind == BootstrapSurgeStep,
		"bootstrap surge must be tried before relaxing availability")
	assert.False(t, step.Kind == UnavailableFallbackStep)

	assert.Nil(t, ComputeNextStep(state),
		"an unready target role alone must not relax availability")

	state.Target.UnschedulableRoles = []bool{true, false}
	step = ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{0, 0}, step.Past)
	assert.Equal(t, RoleReplicaState{1, 1}, step.New)
	assert.True(t, step.Kind == UnavailableFallbackStep)
	assert.False(t, step.Kind == BootstrapSurgeStep)
	require.NoError(t, validateUpdateStep(state, step))

	// After B retires, the remaining A revision already holds the relaxed
	// availability floor. Ordinary target growth may continue, but the same
	// unschedulable Pod cannot cascade into another old-revision drain.
	state.ActiveOld.SpecReplicas = RoleReplicaState{1, 3}
	state.ActiveOld.RawReadyReplicas = RoleReplicaState{1, 3}
	state.ActiveOld.ReadyReplicas = RoleReplicaState{1, 3}
	state.ParkedOld = nil
	step = ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{1, 3}, step.Past)
	assert.False(t, step.Kind == UnavailableFallbackStep)
}

func TestUnavailableFallbackRequiresExcessBootstrapCapacity(t *testing.T) {
	tests := []struct {
		name  string
		state RolloutState
	}{
		{
			name: "ordinary singleton rollout keeps its serving revision",
			state: rolloutState(
				[]int{1, 1}, []int{1, 1}, []int{1, 1}, nil, nil,
				[]int{1, 1}, []int{0, 0}, []int{1, 1},
				configs([]int{1, 1}, []int{0, 0}),
			),
		},
		{
			name: "ordinary rollout at its surge ceiling",
			state: rolloutState(
				[]int{4, 4}, []int{4, 4}, []int{4, 4}, nil, nil,
				[]int{1, 1}, []int{0, 0}, []int{4, 4},
				configs([]int{1, 1}, []int{0, 0}),
			),
		},
		{
			name: "excess surge cannot lower a positive floor to zero",
			state: rolloutState(
				[]int{1, 1}, []int{1, 1}, []int{1, 1}, []int{1, 1}, []int{0, 0},
				[]int{1, 1}, []int{0, 0}, []int{1, 1},
				configs([]int{1, 1}, []int{0, 0}),
			),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.state.Target.UnschedulableRoles = []bool{true, false}
			assert.Nil(t, ComputeNextStep(tc.state))
		})
	}
}

func TestReadinessSummaryDistinguishesUsableAndPerRoleCapacity(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		required             []bool
		spec, raw, committed RoleReplicaState
		want                 []roleReadiness
	}{
		{"unready required role", []bool{true, true}, []int{1, 2}, []int{0, 2}, []int{0, 2},
			[]roleReadiness{{}, {perRole: 2, rawPerRole: 2}}},
		{"all required roles ready", []bool{true, true}, []int{1, 2}, []int{1, 2}, []int{1, 2},
			[]roleReadiness{{usable: 1, rawUsable: 1, perRole: 1, rawPerRole: 1}, {usable: 2, rawUsable: 2, perRole: 2, rawPerRole: 2}}},
		{"optional absent role", []bool{true, false}, []int{1, 0}, []int{1, 0}, []int{1, 0},
			[]roleReadiness{{usable: 1, rawUsable: 1, perRole: 1, rawPerRole: 1}, {}}},
		{"pending deletion", []bool{true, true}, []int{1, 2}, []int{1, 2}, []int{0, 1},
			[]roleReadiness{{rawUsable: 1, rawPerRole: 1}, {rawUsable: 2, perRole: 1, rawPerRole: 2}}},
		{"structurally incomplete retains individual Ready groups", []bool{true, true}, []int{0, 2}, []int{0, 2}, []int{0, 2}, []roleReadiness{{}, {perRole: 2, rawPerRole: 2}}},
		{"raw ready after zero spec", []bool{true, true}, []int{0, 2}, []int{1, 2}, []int{0, 2},
			[]roleReadiness{{rawUsable: 1, rawPerRole: 1}, {rawUsable: 2, perRole: 2, rawPerRole: 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, summarizeReadiness(tc.required, tc.spec, tc.raw, tc.committed))
		})
	}
}

func TestPlannerViewsKeepTheirObservationsIndependent(t *testing.T) {
	state := rolloutState([]int{4}, []int{4}, []int{3}, nil, nil,
		[]int{2}, []int{1}, []int{8}, configs([]int{2}, []int{1}))
	snapshot := snapshotForRolloutState(state)
	oldView, targetView := snapshot.oldDrain(), snapshot.targetDrain()
	require.Equal(t, []int{4}, oldView.SpecReplicas)
	require.Equal(t, []int{2}, targetView.SpecReplicas)
	require.Equal(t, oldView.roles[0].floor, targetView.roles[0].floor)
	oldView.roles[0].serving = 99
	targetView.roles[0].observed.serving = 99
	fallback := snapshotWithUnavailableFallback(snapshot, nil)
	fallback.Config[0].MaxSurge = 99
	require.Equal(t, 3, snapshot.oldDrain().roles[0].serving)
	require.Equal(t, 4, snapshot.targetDrain().roles[0].observed.serving)
	require.Equal(t, configs([]int{2}, []int{1}), state.Config)
	require.Equal(t, []int{4}, state.ActiveOld.SpecReplicas)
	require.Equal(t, []int{2}, state.Target.SpecReplicas)
}

func TestTargetStateConstructorOwnsItsSlices(t *testing.T) {
	desired := []int{4, 0}
	target := newTargetRevisionState(desired)
	desired[0] = 99
	target.SpecReplicas[0] = 2
	require.Equal(t, []int{4, 0}, target.DesiredReplicas)
	require.Equal(t, []bool{true, false}, target.RequiredRoles)
	require.Equal(t, []int{0, 0}, target.RawReadyReplicas)
	require.Equal(t, []int{0, 0}, target.ReadyReplicas)
	require.Equal(t, []bool{false, false}, target.AllUnscheduled, "unknown placement must protect startup work")
}

func TestIncompleteOldRevisionCanRetire(t *testing.T) {
	// Broken old revisions must not strand Decode replicas. A missing Prefill
	// cannot recover; an unready one still requires per-role availability checks.
	for _, tc := range []struct {
		name                     string
		spec, surge, unavailable []int
	}{
		{"missing Prefill", []int{0, 1}, []int{0, 1}, []int{1, 0}},
		{"unready Prefill", []int{1, 1}, []int{1, 1}, []int{0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := rolloutState(
				[]int{1, 2}, tc.spec, []int{0, 1}, tc.spec, []int{0, 1},
				[]int{1, 1}, []int{1, 1}, []int{1, 2}, configs(tc.surge, tc.unavailable),
			)
			state.ParkedOld[0].RequiredRoles = []bool{true, true}
			step := ComputeNextStep(state)
			require.NotNil(t, step)
			assert.Equal(t, RoleReplicaState{0, 0}, step.Past)
			assert.Equal(t, RoleReplicaState{1, 1}, step.New)
			require.NoError(t, validateUpdateStep(state, step))
		})
	}
}

func TestAvailabilityFloorDoesNotChangeWithDrainCandidate(t *testing.T) {
	// A was created for 2P/2D but is now parked at 1P/1D. The newer B
	// candidate has a 1P/1D baseline. Selecting B must not lower the rollout's
	// zero-unavailability floor from 2P/2D to B's local 1P/1D baseline.
	state := rolloutState(
		[]int{1, 1}, []int{1, 1}, []int{1, 1}, []int{1, 1}, []int{1, 1},
		[]int{0, 0}, []int{0, 0}, []int{2, 2},
		configs([]int{1, 1}, []int{0, 0}),
	)
	state.AvailabilityBaseline = RoleReplicaState{2, 2}

	step := ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{1, 1}, step.Past,
		"B must remain until target growth replaces its Ready capacity")
	assert.Equal(t, RoleReplicaState{1, 1}, step.New)
	require.NoError(t, validateUpdateStep(state, step))
}

func TestRevisionCompletenessIsAPlannerBound(t *testing.T) {
	state := rolloutState(
		[]int{2, 1}, []int{2, 1}, []int{2, 1}, nil, nil,
		[]int{1, 1}, []int{1, 1}, []int{2, 1},
		configs([]int{1, 1}, []int{0, 0}),
	)
	step := ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{1, 1}, step.Past,
		"the planner must not return the otherwise-valid 1P/0D target")
}

func TestAvailabilityAccountsForCrossRoleReadyLoss(t *testing.T) {
	state := rolloutState(
		[]int{2, 2}, []int{2, 2}, []int{2, 1}, nil, nil,
		[]int{0, 0}, []int{0, 0}, []int{2, 2},
		configs([]int{1, 1}, []int{0, 1}),
	)
	snapshot := snapshotForRolloutState(state)
	assert.False(t, snapshot.oldDrain().preserves(RoleReplicaState{2, 1}),
		"losing Decode's last Ready replica would also invalidate Prefill readiness")
	assert.True(t, snapshot.oldDrain().preserves(RoleReplicaState{2, 2}))
}

func TestIncompleteRevisionsPreservePerRoleReadiness(t *testing.T) {
	state := rolloutState(
		[]int{2, 2}, []int{2, 2}, []int{0, 1}, nil, nil,
		[]int{1, 1}, []int{0, 1}, []int{2, 2},
		configs([]int{1, 1}, []int{0, 0}),
	)
	step := ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, RoleReplicaState{1, 2}, step.Past,
		"the unready replica may drain, but the other role's Ready replica must remain")
	require.NoError(t, validateUpdateStep(state, step))
}

func TestReadinessDipPreservesOldRevisionUntilReplacementIsReady(t *testing.T) {
	tests := []struct {
		name        string
		activeReady RoleReplicaState
		newSpec     RoleReplicaState
		newReady    RoleReplicaState
		wantPast    RoleReplicaState
		wantNew     RoleReplicaState
	}{
		{
			name:        "single-role dip does not retire the old revision",
			activeReady: RoleReplicaState{0, 8},
			newSpec:     RoleReplicaState{0, 0},
			newReady:    RoleReplicaState{0, 0},
			wantPast:    RoleReplicaState{1, 8},
			wantNew:     RoleReplicaState{1, 4},
		},
		{
			name:        "recovered old role and partial replacement allow a bounded drain",
			activeReady: RoleReplicaState{1, 8},
			newSpec:     RoleReplicaState{1, 4},
			newReady:    RoleReplicaState{1, 4},
			wantPast:    RoleReplicaState{1, 4},
			wantNew:     RoleReplicaState{1, 4},
		},
		{
			name:        "complete replacement readiness allows retirement",
			activeReady: RoleReplicaState{0, 8},
			newSpec:     RoleReplicaState{1, 8},
			newReady:    RoleReplicaState{1, 8},
			wantPast:    RoleReplicaState{0, 0},
			wantNew:     RoleReplicaState{1, 8},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := rolloutState(
				[]int{1, 8}, []int{1, 8}, tc.activeReady, nil, nil,
				tc.newSpec, tc.newReady, []int{1, 8},
				configs([]int{1, 4}, []int{0, 0}),
			)
			step := ComputeNextStep(state)
			require.NotNil(t, step)
			assert.Equal(t, tc.wantPast, step.Past)
			assert.Equal(t, tc.wantNew, step.New)
			require.NoError(t, validateUpdateStep(state, step))
		})
	}
}

func TestPendingDrainDoesNotDiscardObservedCapacityBelowFloor(t *testing.T) {
	// This is the state observed in scenario 15 before B was retired. B's raw
	// Ready replicas still keep Prefill above its floor, but a pending drain
	// leaves B with no committed Decode and therefore no committed usable
	// capacity. Retiring B would make the raw Ready drop visible to users.
	state := rolloutState(
		[]int{50, 25}, []int{7, 3}, []int{1, 0}, []int{37, 18}, []int{36, 18},
		[]int{11, 7}, []int{7, 5}, []int{50, 25},
		configs([]int{5, 5}, []int{5, 5}),
	)
	state.ActiveOld.RawReadyReplicas = RoleReplicaState{10, 5}
	state.ParkedOld[0].RawReadyReplicas = RoleReplicaState{37, 19}
	state.Target.RawReadyReplicas = RoleReplicaState{7, 5}

	snapshot := snapshotForRolloutState(state)
	assert.False(t, snapshot.oldDrain().preserves(RoleReplicaState{0, 0}),
		"B's observed Ready capacity is still needed to preserve the Prefill floor")
	assert.Nil(t, ComputeNextStep(state), "the planner must wait for pending drains or replacement readiness")
}

func TestPendingDrainOnOneRoleDoesNotRejectSafeDrainOfAnother(t *testing.T) {
	tests := []struct {
		name     string
		state    RolloutState
		rawReady RoleReplicaState
		wantPast RoleReplicaState
	}{
		{
			name: "usable readiness gap",
			state: rolloutState(
				[]int{4, 4}, []int{3, 4}, []int{2, 4}, nil, nil,
				[]int{1, 1}, []int{0, 0}, []int{4, 4},
				configs([]int{1, 1}, []int{1, 1}),
			),
			rawReady: RoleReplicaState{3, 4},
			wantPast: RoleReplicaState{3, 3},
		},
		{
			name: "per-role readiness gap",
			state: rolloutState(
				[]int{2, 2}, []int{2, 1}, []int{0, 0}, nil, nil,
				[]int{1, 1}, []int{0, 0}, []int{2, 2},
				configs([]int{1, 1}, []int{0, 0}),
			),
			rawReady: RoleReplicaState{0, 1},
			wantPast: RoleReplicaState{1, 1},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.state.ActiveOld.RawReadyReplicas = tc.rawReady
			step := ComputeNextStep(tc.state)
			require.NotNil(t, step)
			assert.Equal(t, tc.wantPast, step.Past)
			require.NoError(t, validateUpdateStep(tc.state, step))
		})
	}
}

func TestFractionalWindowBounds(t *testing.T) {
	counts := RoleReplicaState{8, 4}
	assert.Equal(t, RoleReplicaState{4, 1},
		boundGrowingRoleTargetsToWindow(RoleReplicaState{0, 1}, counts, RoleReplicaState{8, 1}))
	assert.Equal(t, RoleReplicaState{8, 3},
		boundDrainingRoleTargetsToWindow(counts, counts, RoleReplicaState{8, 2}))
	assert.Equal(t, RoleReplicaState{6, 1},
		boundGrowingRoleTargetsToWindow(RoleReplicaState{6, 1}, counts, RoleReplicaState{8, 1}),
		"the bound must not reverse existing growth")
	assert.Equal(t, RoleReplicaState{2, 3},
		boundDrainingRoleTargetsToWindow(RoleReplicaState{2, 3}, counts, RoleReplicaState{0, 3}),
		"the bound must not reverse an existing drain")
}

func TestHardNewReplicaLimits(t *testing.T) {
	state := rolloutState([]int{8, 4}, []int{6, 3}, []int{0, 0}, nil, nil,
		[]int{3, 2}, []int{0, 0}, []int{8, 4}, configs([]int{2, 2}, []int{2, 2}))
	assert.Equal(t, RoleReplicaState{4, 2}, hardNewReplicaLimits(snapshotForRolloutState(state)))
	state.ActiveOld.SpecReplicas = []int{5, 2}
	state.Target.ReadyReplicas = []int{1, 1}
	assert.Equal(t, RoleReplicaState{5, 3}, hardNewReplicaLimits(snapshotForRolloutState(state)))

	// Once old Spec is zero, waiting for target readiness cannot protect old
	// availability. The rest of the target may grow within the surge ceiling.
	state.ActiveOld.SpecReplicas[0] = 0
	state.Target.ReadyReplicas[0] = 0
	assert.Equal(t, 8, hardNewReplicaLimits(snapshotForRolloutState(state))[0])
}

func TestImmediateScaleUpPlannerTargets(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		initial, old, parked, issued, ready, target []int
		want                                        []int
	}{
		{"loading groups count", []int{4}, []int{4}, nil, []int{2}, []int{0}, []int{10}, []int{6}},
		{"parked revisions count", []int{2}, []int{2}, []int{3}, []int{2}, []int{0}, []int{10}, []int{5}},
		{"candidate ordering does not change top-up", []int{3}, []int{3}, []int{2}, []int{2}, []int{0}, []int{10}, []int{5}},
		{"asymmetric request bypasses only growth pacing", []int{4, 4}, []int{4, 4}, nil, []int{2, 2}, []int{0, 0}, []int{20, 6}, []int{16, 2}},
		{"one old role already drained", []int{4, 4}, []int{0, 4}, nil, []int{2, 2}, []int{0, 0}, []int{10, 10}, []int{10, 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := make([]RollingUpdateConfig, len(tc.target))
			for i := range cfg {
				cfg[i].MaxSurge = 1
			}
			for _, downImmediately := range []bool{false, true} {
				state := rolloutState(tc.initial, tc.old, tc.old, tc.parked, tc.parked, tc.issued, tc.ready, tc.target, cfg)
				state.ScaleUpDuringRollout, state.ScaleDownDuringRollout = true, downImmediately
				step := ComputeNextStep(state)
				require.NotNil(t, step)
				require.Equal(t, tc.want, step.New)
				require.Equal(t, tc.old, step.Past, "requesting groups cannot pay for deleting Ready groups")
				require.Equal(t, OrdinaryStep, step.Kind)
				require.NoError(t, validateUpdateStep(state, step))
				assertScalingSafety(t, state, step)

				// A duplicate observation or a restart cannot spend the top-up twice.
				state.Target.SpecReplicas = slices.Clone(step.New)
				for range 3 {
					require.Nil(t, ComputeNextStep(state))
				}
				// Still inside surge, but outside the requested-count top-up and
				// ordinary readiness allowance: the executor must reject this.
				forged := &UpdateStep{Past: slices.Clone(tc.old), New: slices.Clone(tc.want)}
				forged.New[len(forged.New)-1]++
				require.Error(t, validateUpdateStep(state, forged))
			}
		})
	}
}

func TestImmediateScaleUpDoesNotCreditPlannedDrains(t *testing.T) {
	state := rolloutState([]int{5, 5}, []int{5, 5}, []int{5, 5}, nil, nil,
		[]int{2, 2}, []int{2, 2}, []int{6, 6}, configs([]int{0, 0}, []int{2, 2}))
	state.ScaleUpDuringRollout = true
	step := ComputeNextStep(state)
	require.NotNil(t, step)
	require.Less(t, step.Past[0], 5)
	require.Equal(t, []int{2, 2}, step.New)
	require.NoError(t, validateUpdateStep(state, step))
	step.New = []int{3, 3}
	require.Error(t, validateUpdateStep(state, step), "old Spec has not actually decreased yet")
}

func TestImmediateScaleUpPreservesRenamedRolePacing(t *testing.T) {
	for _, ready := range [][]int{{0, 0, 1, 0}, {0, 0, 1, 1}} {
		state := rolloutState([]int{4, 4, 0, 0}, []int{4, 4, 0, 0}, []int{4, 4, 0, 0}, nil, nil,
			[]int{0, 0, 1, 1}, ready, []int{0, 0, 20, 20}, configs([]int{0, 0, 20, 1}, []int{1, 1, 0, 0}))
		ordinary := ComputeNextStep(state)
		state.ScaleUpDuringRollout = true
		step := ComputeNextStep(state)
		require.Equal(t, ordinary, step, "a renamed role's absent history is not fresh scale-up demand")
		if step != nil {
			require.NoError(t, validateUpdateStep(state, step))
		}
		forged := &UpdateStep{Past: slices.Clone(state.ActiveOld.SpecReplicas), New: []int{0, 0, 20, 1}}
		require.Error(t, validateUpdateStep(state, forged), "larger surge must not bypass renamed-role coordination")
	}
}

func TestComputeAllStepsCompletes(t *testing.T) {
	for _, tc := range []struct {
		name               string
		initial, target    []int
		surge, unavailable []int
	}{
		{"asymmetric", []int{10, 2}, []int{6, 8}, []int{2, 2}, []int{0, 0}},
		{"zero surge", []int{4, 4}, []int{4, 4}, []int{0, 0}, []int{1, 1}},
		{"singleton role bootstrap", []int{1, 5}, []int{1, 5}, []int{0, 0}, []int{1, 1}},
		{"three roles", []int{6, 3, 2}, []int{6, 3, 2}, []int{1, 1, 1}, []int{0, 0, 0}},
		{"add role", []int{4, 4, 0}, []int{4, 4, 4}, []int{1, 1, 1}, []int{0, 0, 0}},
		{"remove role", []int{4, 4, 4}, []int{4, 4, 0}, []int{1, 1, 1}, []int{0, 0, 0}},
		{"disjoint roles", []int{4, 0, 0}, []int{0, 2, 2}, []int{1, 1, 1}, []int{0, 0, 0}},
		{"disjoint singleton targets", []int{2, 0, 0}, []int{0, 1, 1}, []int{1, 1, 1}, []int{0, 0, 0}},
		{"extreme imbalance", []int{1, 2, 10, 50}, []int{1, 2, 10, 50}, []int{1, 1, 1, 1}, []int{0, 0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertPlannerRolloutInvariants(t, tc.initial, tc.target, configs(tc.surge, tc.unavailable))
		})
	}
}

func TestComputeAllStepsDropsDrainedDisjointBaseline(t *testing.T) {
	steps := ComputeAllSteps([]int{0, 1}, []int{4, 0}, configs([]int{1, 1}, []int{0, 2}))
	assert.Equal(t, []UpdateStep{
		{Past: []int{0, 1}, New: []int{0, 0}},
		{Past: []int{0, 0}, New: []int{1, 0}},
		{Past: []int{0, 0}, New: []int{4, 0}},
	}, steps, "once old capacity is gone, its baseline must not throttle target growth")
}

func assertPlannerRolloutInvariants(
	t *testing.T,
	initial, target []int,
	config []RollingUpdateConfig,
) {
	t.Helper()
	steps := ComputeAllSteps(initial, target, config)
	require.NotEmpty(t, steps)
	last := steps[len(steps)-1]
	assert.Equal(t, make(RoleReplicaState, len(initial)), last.Past)
	assert.Equal(t, RoleReplicaState(target), last.New)

	bootstrapActive := make([]bool, len(initial))
	for stepIndex, current := range steps {
		for role := range initial {
			total := current.Past[role] + current.New[role]
			ceiling := max(initial[role], target[role]) + config[role].MaxSurge
			if current.Kind == BootstrapSurgeStep && total > ceiling {
				bootstrapActive[role] = true
			}
			if total <= ceiling {
				bootstrapActive[role] = false
			}
			if bootstrapActive[role] {
				ceiling++
			}
			beforeReady, targetReady := initial[role], 0
			if stepIndex > 0 {
				previous := steps[stepIndex-1]
				beforeReady = previous.Past[role] + previous.New[role]
				targetReady = min(previous.New[role], current.New[role])
			}
			floor := min(beforeReady, max(0, target[role]-config[role].MaxUnavailable))
			assert.LessOrEqual(t, total, ceiling, "step %d role %d exceeds surge", stepIndex, role)
			assert.GreaterOrEqual(t, current.Past[role]+targetReady, floor, "step %d role %d crosses availability", stepIndex, role)
			if stepIndex > 0 {
				previous := steps[stepIndex-1]
				assert.LessOrEqual(t, current.Past[role], previous.Past[role])
				assert.GreaterOrEqual(t, current.New[role], previous.New[role])
			}
		}
		oldProgress := make(RoleReplicaState, len(initial))
		for role := range initial {
			oldProgress[role] = initial[role] - current.Past[role]
		}
		assertProgressWithinFractionalWindow(t, initial, oldProgress, stepIndex, "old")
		assertProgressWithinFractionalWindow(t, target, current.New, stepIndex, "new")
	}
}

func assertProgressWithinFractionalWindow(
	t *testing.T,
	roleReplicaCounts, progress RoleReplicaState,
	stepIndex int,
	side string,
) {
	t.Helper()
	minProgress, maxProgress := 1.0, 0.0
	minPositiveRoleReplicaCount := 0
	for i, roleReplicaCount := range roleReplicaCounts {
		if roleReplicaCount <= 0 {
			continue
		}
		roleProgress := float64(progress[i]) / float64(roleReplicaCount)
		minProgress = min(minProgress, roleProgress)
		maxProgress = max(maxProgress, roleProgress)
		if minPositiveRoleReplicaCount == 0 || roleReplicaCount < minPositiveRoleReplicaCount {
			minPositiveRoleReplicaCount = roleReplicaCount
		}
	}
	if minPositiveRoleReplicaCount == 0 {
		return
	}
	assert.LessOrEqual(t,
		maxProgress-minProgress,
		1.0/float64(minPositiveRoleReplicaCount)+1e-9,
		"step %d exceeds the %s-side fractional window", stepIndex, side,
	)
}

func TestRevisionAwarePlannerFeasibilityOracle(t *testing.T) {
	t.Parallel() // The seeded corpus and planner state are local to this test.
	// Pin the kubernetes-sigs/lws#1292 shape: y bootstraps while x keeps
	// serving, grows ordinarily once its group is Ready, and waits before that.
	// The oracle models no scheduler rejection, so the rejected case pins only
	// the step kind.
	for name, tc := range map[string]struct {
		newSpec, newReady RoleReplicaState
		rejected          bool
		want              *StepKind
	}{
		"no target group":           {RoleReplicaState{0, 0}, RoleReplicaState{0, 0}, false, ptr.To(BootstrapSurgeStep)},
		"ready target group":        {RoleReplicaState{0, 1}, RoleReplicaState{0, 1}, false, ptr.To(OrdinaryStep)},
		"target group is not Ready": {RoleReplicaState{0, 1}, RoleReplicaState{0, 0}, false, nil},
		"target group is rejected":  {RoleReplicaState{0, 1}, RoleReplicaState{0, 0}, true, ptr.To(UnavailableFallbackStep)},
	} {
		state := rolloutState(RoleReplicaState{1, 0}, RoleReplicaState{1, 0}, RoleReplicaState{1, 0}, RoleReplicaState{0, 0}, RoleReplicaState{0, 0},
			tc.newSpec, tc.newReady, RoleReplicaState{0, 2}, configs([]int{1, 0}, []int{0, 1}))
		state.Target.UnschedulableRoles[1] = tc.rejected
		step := ComputeNextStep(state)
		if !tc.rejected {
			require.Equal(t, hasFeasibleMutation(state), step != nil, "%s: step=%v", name, step)
		}
		var kind *StepKind
		if step != nil {
			kind = &step.Kind
		}
		require.Equal(t, tc.want, kind, "%s: step=%v", name, step)
	}
	rng := rand.New(rand.NewSource(907))
	rawReadyRNG := rand.New(rand.NewSource(908))
	rejectedRNG := rand.New(rand.NewSource(1292))
	for scenario := range 20000 {
		initial, activeSpec, activeReady := make(RoleReplicaState, 2), make(RoleReplicaState, 2), make(RoleReplicaState, 2)
		parkedSpec, parkedReady := make(RoleReplicaState, 2), make(RoleReplicaState, 2)
		newSpec, newReady, target := make(RoleReplicaState, 2), make(RoleReplicaState, 2), make(RoleReplicaState, 2)
		activeRawReady, parkedRawReady, newRawReady := make(RoleReplicaState, 2), make(RoleReplicaState, 2), make(RoleReplicaState, 2)
		config := make([]RollingUpdateConfig, 2)
		for role := range 2 {
			initial[role] = rng.Intn(5)
			current := 0
			if initial[role] > 0 {
				current = rng.Intn(initial[role] + 1)
			}
			activeSpec[role] = current
			activeReady[role] = rng.Intn(current + 1)
			parkedSpec[role] = rng.Intn(3)
			parkedReady[role] = rng.Intn(parkedSpec[role] + 1)
			target[role] = rng.Intn(5)
			if target[role] > 0 {
				newSpec[role] = rng.Intn(target[role] + 1)
			}
			newReady[role] = rng.Intn(newSpec[role] + 1)
			config[role] = RollingUpdateConfig{MaxSurge: rng.Intn(3), MaxUnavailable: rng.Intn(3)}
		}
		// Preserve the original corpus and add a disjoint A-to-B population,
		// including random parked revisions and interrupted availability baselines.
		if scenario >= 15000 {
			initial[1], activeSpec[1], activeReady[1] = 0, 0, 0
			target[0], newSpec[0], newReady[0] = 0, 0, 0
		}
		for role := range 2 {
			activeRawReady[role] = activeReady[role] + rawReadyRNG.Intn(activeSpec[role]-activeReady[role]+1)
			parkedRawReady[role] = parkedReady[role] + rawReadyRNG.Intn(parkedSpec[role]-parkedReady[role]+1)
			newRawReady[role] = newReady[role] + rawReadyRNG.Intn(newSpec[role]-newReady[role]+1)
		}
		state := rolloutState(initial, activeSpec, activeReady, parkedSpec, parkedReady, newSpec, newReady, target, config)
		state.ActiveOld.RawReadyReplicas = activeRawReady
		state.ParkedOld[0].RawReadyReplicas = parkedRawReady
		state.Target.RawReadyReplicas = newRawReady

		step := ComputeNextStep(state)
		feasible := hasFeasibleMutation(state)
		require.Equal(t, feasible, step != nil, "scenario %d: step=%v state=%+v", scenario, step, state)
		if step != nil {
			require.NoError(t, validateUpdateStep(state, step), "scenario %d: step=%v state=%+v", scenario, step, state)
		}

		// Scheduler rejection is outside the oracle. It may only add a bounded
		// fallback when nothing else is feasible, and a retry with the Pod still
		// Unschedulable must not drain a zero-target role again.
		rejected := rolloutState(initial, activeSpec, activeReady, parkedSpec, parkedReady, newSpec, newReady, target, config)
		rejected.ActiveOld.RawReadyReplicas = slices.Clone(activeRawReady)
		rejected.ParkedOld[0].RawReadyReplicas = slices.Clone(parkedRawReady)
		rejected.Target.RawReadyReplicas = slices.Clone(newRawReady)
		for role := range 2 {
			rejected.Target.UnschedulableRoles[role] = newSpec[role] > newRawReady[role] && rejectedRNG.Intn(2) == 0
		}
		fallback := ComputeNextStep(rejected)
		if fallback != nil {
			require.NoError(t, validateUpdateStep(rejected, fallback), "scenario %d: step=%v state=%+v", scenario, fallback, rejected)
		}
		if fallback != nil && fallback.Kind == UnavailableFallbackStep {
			require.False(t, feasible, "scenario %d: fallback %v while an ordinary mutation exists: %+v", scenario, fallback, rejected)
			// Retry with the replacement still Unschedulable. The fallback grants
			// one extra unavailable group per role, not one per retry: once a drain
			// has cost a role committed Ready capacity, no retry drains it again.
			// A drain that removed only uncounted capacity spent nothing, so a
			// later retry may still spend the extra group.
			snapshot := snapshotForRolloutState(rejected)
			spent := make([]bool, len(target))
			var trace []RoleReplicaState
			for retry := fallback; retry != nil && retry.Kind == UnavailableFallbackStep; retry = ComputeNextStep(rejected) {
				require.Less(t, len(trace), 8, "scenario %d: fallback keeps draining: %v", scenario, trace)
				before := slices.Clone(rejected.ActiveOld.ReadyReplicas)
				for role := range target {
					require.False(t, spent[role] && retry.Past[role] < rejected.ActiveOld.SpecReplicas[role],
						"scenario %d: retry %v drains role %d again after %v: initial=%v active=%v/%v raw=%v parked=%v/%v new=%v/%v target=%v config=%v flags=%v",
						scenario, retry.Past, role, trace, initial, activeSpec, activeReady, activeRawReady, parkedSpec, parkedReady, newSpec, newReady, target, config, rejected.Target.UnschedulableRoles)
				}
				applyOldDrain(&rejected, retry)
				trace = append(trace, retry.Past)
				for role := range target {
					spent[role] = spent[role] || rejected.ActiveOld.ReadyReplicas[role] < before[role]
				}
			}
			for role, desired := range target {
				if desired != 0 {
					continue
				}
				ready := rejected.ActiveOld.ReadyReplicas[role] + parkedReady[role]
				bound := min(activeReady[role]+parkedReady[role], max(0, snapshot.availabilityFloor(role)-1))
				require.GreaterOrEqual(t, ready, bound, "scenario %d: role %d drained below its relaxed floor by %v", scenario, role, trace)
			}
		}

		if config[0].MaxSurge+config[0].MaxUnavailable > 0 && config[1].MaxSurge+config[1].MaxUnavailable > 0 {
			// The executor grants removed roles their minimum one-group budget.
			// Keep the raw-state safety corpus above, including explicit zero.
			rolloutConfig := slices.Clone(config)
			for role := range initial {
				if initial[role] > 0 && target[role] == 0 {
					rolloutConfig[role].MaxUnavailable = max(1, rolloutConfig[role].MaxUnavailable)
				}
			}
			steps := ComputeAllSteps(initial, target, rolloutConfig)
			last := steps[len(steps)-1]
			require.Equal(t, make(RoleReplicaState, len(initial)), last.Past,
				"scenario %d did not drain: initial=%v target=%v config=%v", scenario, initial, target, config)
			require.Equal(t, target, last.New,
				"scenario %d did not reach its target: initial=%v target=%v config=%v", scenario, initial, target, config)
		}
	}
}

// applyOldDrain records a step's old-side drain as observed, with the target
// unchanged and still not Ready.
func applyOldDrain(state *RolloutState, step *UpdateStep) {
	old := &state.ActiveOld
	old.SpecReplicas = slices.Clone(step.Past)
	for i, replicas := range step.Past {
		old.ReadyReplicas[i] = min(old.ReadyReplicas[i], replicas)
		old.RawReadyReplicas[i] = min(old.RawReadyReplicas[i], replicas)
	}
	state.Target.SpecReplicas = slices.Clone(step.New)
}

func hasFeasibleMutation(state RolloutState) bool {
	snapshot := snapshotForRolloutState(state)
	oldBudget := snapshot.oldDrain()
	phaseTargets := targetReplicasForActiveRevision(snapshot)
	allowExcess := state.ScaleDownDuringRollout
	for i, desired := range state.Target.DesiredReplicas {
		allowExcess = allowExcess || desired > state.AvailabilityBaseline[i]
	}
	excessOldMinimum := slices.Clone(state.ActiveOld.SpecReplicas)
	for i, desired := range state.Target.DesiredReplicas {
		if !allowExcess || desired == 0 {
			continue
		}
		physical := state.ActiveOld.SpecReplicas[i] + state.Target.SpecReplicas[i]
		for _, parked := range state.ParkedOld {
			physical += parked.SpecReplicas[i]
		}
		baseline := max(state.ActiveOld.InitialReplicas[i], desired)
		if state.ScaleDownDuringRollout {
			baseline = desired
		}
		excessOldMinimum[i] -= max(0, physical-baseline-state.Config[i].MaxSurge)
	}
	for old0 := 0; old0 <= state.ActiveOld.SpecReplicas[0]; old0++ {
		for old1 := 0; old1 <= state.ActiveOld.SpecReplicas[1]; old1++ {
			old := RoleReplicaState{old0, old1}
			window := boundDrainingRoleTargetsToWindow(state.ActiveOld.SpecReplicas, state.ActiveOld.InitialReplicas, old)
			withinWindow := true
			for i := range old {
				withinWindow = withinWindow && old[i] >= min(window[i], excessOldMinimum[i])
			}
			if (!state.allowsRevisionOutage(state.ActiveOld.RevisionState) &&
				!slices.Equal(boundOldTargetsByRevisionCompleteness(state.ActiveOld.SpecReplicas, old, state.ActiveOld.RequiredRoles), old)) ||
				!oldBudget.preserves(old) ||
				!withinWindow {
				continue
			}
			if !slices.Equal(old, state.ActiveOld.SpecReplicas) {
				return true
			}
		}
	}
	if hasFeasibleTargetGrowth(state.Target.SpecReplicas, phaseTargets, hardNewReplicaLimits(snapshot)) {
		return true
	}
	// Independently enumerate whether even one surplus target replica can be
	// removed without touching old service, needed startup work, or readiness.
	limits := disjointGrowthLimits(snapshot)
	if limits != nil && !allRequiredRolesPresent(state.Target.RequiredRoles, state.Target.ReadyReplicas) {
		sharedOld := false
		for i := range snapshot.Config {
			sharedOld = sharedOld || snapshot.Target.DesiredReplicas[i] > 0 && snapshot.AvailabilityBaseline[i] > 0
		}
		for i := range snapshot.Config {
			candidate := slices.Clone(state.Target.SpecReplicas)
			candidate[i]--
			if !sharedOld && snapshot.Target.SpecReplicas[i] > max(1, limits[i]) && snapshot.Target.ReadyReplicas[i] != 1 &&
				targetScaleDownPreservesAvailability(snapshotForRolloutState(state), candidate) {
				return true
			}
		}
	}
	bootstrap, ok := snapshotWithBootstrapSurge(snapshot, phaseTargets, hardNewReplicaLimits(snapshot))
	return ok && hasFeasibleTargetGrowth(state.Target.SpecReplicas, phaseTargets, hardNewReplicaLimits(bootstrap)) ||
		hasFeasibleZeroTargetRelease(state)
}

func hasFeasibleTargetGrowth(current, phaseTargets, newLimits RoleReplicaState) bool {
	for new0 := current[0]; new0 <= min(phaseTargets[0], newLimits[0]); new0++ {
		for new1 := current[1]; new1 <= min(phaseTargets[1], newLimits[1]); new1++ {
			newTarget := RoleReplicaState{new0, new1}
			if slices.Equal(boundGrowingRoleTargetsToWindow(current, phaseTargets, newTarget), newTarget) &&
				!slices.Equal(newTarget, current) {
				return true
			}
		}
	}
	return false
}

// Independently enumerate whether a zero-target role can release a group with
// maxUnavailable raised to 1: only while every target group is Ready, draining
// only zero-target roles, and only if the drained state lets a target role grow.
func hasFeasibleZeroTargetRelease(state RolloutState) bool {
	for i, spec := range state.Target.SpecReplicas {
		if state.Target.ReadyReplicas[i] < spec {
			return false
		}
	}
	relaxed := state
	relaxed.Config = slices.Clone(state.Config)
	for i, desired := range state.Target.DesiredReplicas {
		if desired == 0 {
			relaxed.Config[i].MaxUnavailable = max(relaxed.Config[i].MaxUnavailable, 1)
		}
	}
	budget := snapshotForRolloutState(relaxed).oldDrain()
	spec := state.ActiveOld.SpecReplicas
	for old0 := 0; old0 <= spec[0]; old0++ {
		for old1 := 0; old1 <= spec[1]; old1++ {
			old := RoleReplicaState{old0, old1}
			if slices.Equal(old, spec) || !budget.preserves(old) {
				continue
			}
			valid := state.allowsRevisionOutage(state.ActiveOld.RevisionState) ||
				slices.Equal(boundOldTargetsByRevisionCompleteness(spec, old, state.ActiveOld.RequiredRoles), old)
			window := boundDrainingRoleTargetsToWindow(spec, state.ActiveOld.InitialReplicas, old)
			for i := range old {
				valid = valid && old[i] >= window[i] && (old[i] == spec[i] || state.Target.DesiredReplicas[i] == 0)
			}
			if !valid {
				continue
			}
			drained := state
			drained.ActiveOld.SpecReplicas = old
			drained.ActiveOld.ReadyReplicas = slices.Clone(state.ActiveOld.ReadyReplicas)
			drained.ActiveOld.RawReadyReplicas = slices.Clone(state.ActiveOld.RawReadyReplicas)
			for i := range old {
				drained.ActiveOld.ReadyReplicas[i] = min(drained.ActiveOld.ReadyReplicas[i], old[i])
				drained.ActiveOld.RawReadyReplicas[i] = min(drained.ActiveOld.RawReadyReplicas[i], old[i])
			}
			snapshot := snapshotForRolloutState(drained)
			if hasFeasibleTargetGrowth(state.Target.SpecReplicas, targetReplicasForActiveRevision(snapshot), hardNewReplicaLimits(snapshot)) {
				return true
			}
		}
	}
	return false
}

func TestComputeNextStepDisjointGrowthUsesSharedReadyFraction(t *testing.T) {
	// Dimensions are W, P, D. New-role budgets are S=0/U=1; W's remembered
	// unavailable budget is separate. Specs alone cannot advance the next batch.
	for _, tc := range []struct {
		name                       string
		baseline, old, unavailable int
		spec, ready, target        RoleReplicaState
		want                       *UpdateStep
	}{
		{"release old budget before creating the first pair", 4, 4, 2,
			[]int{0, 0}, []int{0, 0}, []int{2, 2},
			&UpdateStep{Past: []int{2, 0, 0}, New: []int{0, 0, 0}}},
		{"observed drain permits the first pair", 4, 2, 2,
			[]int{0, 0}, []int{0, 0}, []int{2, 2},
			&UpdateStep{Past: []int{2, 0, 0}, New: []int{0, 1, 1}}},
		{"ready Prefill waits for first Decode", 4, 2, 2,
			[]int{1, 1}, []int{1, 0}, []int{2, 2}, nil},
		{"ready Decode waits for first Prefill", 4, 2, 2,
			[]int{1, 1}, []int{0, 1}, []int{2, 2}, nil},
		{"first ready pair releases the next pair", 4, 2, 2,
			[]int{1, 1}, []int{1, 1}, []int{2, 2},
			&UpdateStep{Past: []int{0, 0, 0}, New: []int{0, 2, 2}}},
		{"larger rollout advances after first ready pair", 8, 6, 2,
			[]int{1, 1}, []int{1, 1}, []int{4, 4},
			&UpdateStep{Past: []int{4, 0, 0}, New: []int{0, 2, 2}}},
		{"observed second drain permits the second pair", 8, 4, 2,
			[]int{1, 1}, []int{1, 1}, []int{4, 4},
			&UpdateStep{Past: []int{4, 0, 0}, New: []int{0, 2, 2}}},
		{"second ready Prefill waits for second Decode", 8, 4, 2,
			[]int{2, 2}, []int{2, 1}, []int{4, 4}, nil},
		{"second ready pair releases the third pair", 8, 4, 2,
			[]int{2, 2}, []int{2, 2}, []int{4, 4},
			&UpdateStep{Past: []int{2, 0, 0}, New: []int{0, 3, 3}}},
		{"old U1 still releases only one slot", 4, 4, 1,
			[]int{0, 0}, []int{0, 0}, []int{2, 2},
			&UpdateStep{Past: []int{3, 0, 0}, New: []int{0, 0, 0}}},
		{"old U1 cannot complete a half-ready pair", 4, 3, 1,
			[]int{1, 1}, []int{1, 0}, []int{2, 2}, nil},
		{"unequal targets round shared ready credit down", 8, 4, 2,
			[]int{1, 2}, []int{1, 2}, []int{3, 5},
			&UpdateStep{Past: []int{4, 0, 0}, New: []int{0, 2, 2}}},
		{"API-sized targets preserve precise shared fractions", 2147483647, 715827883, 2,
			[]int{1431655764, 2}, []int{1431655764, 2}, []int{2147483647, 3},
			&UpdateStep{Past: []int{715827881, 0, 0}, New: []int{0, 1431655765, 2}}},
		{"already issued surplus is not retracted", 8, 4, 2,
			[]int{3, 2}, []int{2, 1}, []int{4, 4}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := rolloutState(
				[]int{tc.baseline, 0, 0}, []int{tc.old, 0, 0}, []int{tc.old, 0, 0}, nil, nil,
				append([]int{0}, tc.spec...), append([]int{0}, tc.ready...), append([]int{0}, tc.target...),
				configs([]int{0, 0, 0}, []int{tc.unavailable, 1, 1}),
			)
			step := ComputeNextStep(state)
			require.Equal(t, tc.want, step)
			if step != nil {
				require.NoError(t, validateUpdateStep(state, step))
			}
		})
	}
}

func TestComputeNextStepDisjointGrowthUsesCommittedTargetReadiness(t *testing.T) {
	state := rolloutState(
		[]int{8, 0, 0}, []int{4, 0, 0}, []int{4, 0, 0}, nil, nil,
		[]int{0, 2, 2}, []int{0, 2, 1}, []int{0, 4, 4},
		configs([]int{0, 0, 0}, []int{2, 1, 1}),
	)
	state.Target.RawReadyReplicas = RoleReplicaState{0, 2, 2}
	assert.Nil(t, ComputeNextStep(state), "Decode reserved for deletion cannot release a third Prefill")
}

func TestComputeNextStepDisjointGrowthRelaxesOldBudgetOnceForUnschedulablePair(t *testing.T) {
	state := rolloutState(
		[]int{4, 0, 0}, []int{3, 0, 0}, []int{3, 0, 0}, nil, nil,
		[]int{0, 1, 1}, []int{0, 1, 0}, []int{0, 2, 2},
		configs([]int{0, 0, 0}, []int{1, 1, 1}),
	)
	assert.Nil(t, ComputeNextStep(state), "the growth cap does not make old U1 sufficient for a two-role pair")
	state.Target.UnschedulableRoles[2] = true
	step := ComputeNextStep(state)
	require.Equal(t, &UpdateStep{Past: []int{2, 0, 0}, New: []int{0, 1, 1}, Kind: UnavailableFallbackStep}, step)
	require.NoError(t, validateUpdateStep(state, step))
	applyOldDrain(&state, step)
	assert.Nil(t, ComputeNextStep(state), "a still-rejected pair cannot spend a second old group")
}

func TestComputeNextStepDisjointGrowthKeepsSharedFractionForOverlappingCandidate(t *testing.T) {
	// The active revision shares P with the target, but parked W still makes
	// this a disjoint replacement. Target D readiness must also bound P growth.
	state := rolloutState(
		[]int{0, 1, 0}, []int{0, 1, 0}, []int{0, 1, 0}, []int{4, 0, 0}, []int{4, 0, 0},
		[]int{0, 1, 1}, []int{0, 1, 0}, []int{0, 4, 4},
		configs([]int{1, 1, 1}, []int{0, 0, 0}),
	)
	assert.Nil(t, ComputeNextStep(state))
}

func TestComputeNextStepDisjointGrowthDoesNotUseParkedTargetReadiness(t *testing.T) {
	state := rolloutState(
		[]int{8, 0, 0}, []int{4, 0, 0}, []int{4, 0, 0}, []int{0, 1, 1}, []int{0, 1, 1},
		[]int{0, 2, 2}, []int{0, 2, 1}, []int{0, 4, 4},
		configs([]int{0, 0, 0}, []int{2, 1, 1}),
	)
	assert.Nil(t, ComputeNextStep(state), "parked Decode cannot release a third target Prefill")
}

func TestComputeNextStepSameRoleGrowthKeepsPerRoleReadyCredit(t *testing.T) {
	state := rolloutState(
		[]int{4, 4}, []int{3, 3}, []int{3, 3}, nil, nil,
		[]int{1, 1}, []int{1, 0}, []int{4, 4},
		configs([]int{1, 1}, []int{0, 0}),
	)
	step := ComputeNextStep(state)
	require.Equal(t, &UpdateStep{Past: []int{3, 3}, New: []int{2, 1}}, step)
	require.NoError(t, validateUpdateStep(state, step))
}

func TestRolloutSwapsRoleResourceCosts(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		for _, replicas := range []int{2, 5} {
			initial, target := []int{replicas, replicas}, []int{replicas, replicas}
			oldCost, newCost := []int{2, 4}, []int{4, 2}
			unavailable := []int{1, 1}
			if renamed {
				initial, target = []int{replicas, replicas, 0, 0}, []int{0, 0, replicas, replicas}
				oldCost, newCost = []int{2, 4, 0, 0}, []int{0, 0, 4, 2}
				unavailable = []int{1, 1, 2, 1} // Independent target budgets.
			}
			zero := make([]int, len(initial))
			state := rolloutState(initial, initial, initial, nil, nil, zero, zero, target, configs(zero, unavailable))
			for attempt := range 40 {
				step := ComputeNextStep(state)
				if step == nil {
					break
				}
				require.NoError(t, validateUpdateStep(state, step))
				require.Equal(t, OrdinaryStep, step.Kind)
				resources := 0
				for role := range initial {
					resources += step.Past[role]*oldCost[role] + step.New[role]*newCost[role]
				}
				// Every requested group fits, even if either role schedules first.
				require.LessOrEqual(t, resources, 6*replicas, "renamed=%v step=%d: %+v", renamed, attempt, step)
				state.ActiveOld.SpecReplicas, state.ActiveOld.RawReadyReplicas, state.ActiveOld.ReadyReplicas = step.Past, step.Past, step.Past
				state.Target.SpecReplicas, state.Target.RawReadyReplicas, state.Target.ReadyReplicas = step.New, step.New, step.New
			}
			require.Equal(t, zero, state.ActiveOld.SpecReplicas, "renamed=%v replicas=%d", renamed, replicas)
			require.Equal(t, target, state.Target.SpecReplicas)
		}
	}
}

func TestDisjointGrowthStartsMissingRoleBeforeRepeatingAnother(t *testing.T) {
	state := rolloutState([]int{4, 4, 0, 0}, []int{2, 2, 0, 0}, []int{2, 2, 0, 0}, nil, nil,
		[]int{0, 0, 1, 0}, []int{0, 0, 1, 0}, []int{0, 0, 4, 4},
		configs([]int{0, 0, 0, 0}, []int{2, 2, 4, 1}))
	step := ComputeNextStep(state)
	require.NotNil(t, step)
	require.Equal(t, RoleReplicaState{0, 0, 1, 1}, step.New, "P's larger budget must not consume D's startup capacity")
	require.Equal(t, state.ActiveOld.SpecReplicas, step.Past)
	state.Target.SpecReplicas = step.New
	require.Nil(t, ComputeNextStep(state), "slow startup cannot spend another old replica")
	state.Target.UnschedulableRoles[3] = true
	step = ComputeNextStep(state)
	require.Equal(t, &UpdateStep{Past: []int{1, 1, 0, 0}, New: []int{0, 0, 1, 1}, Kind: UnavailableFallbackStep}, step)
	require.NoError(t, validateUpdateStep(state, step))
	applyOldDrain(&state, step)
	for range 100 {
		require.Nil(t, ComputeNextStep(state), "a broken placement configuration spends one old group per role, not one per retry")
	}
	for _, tc := range []struct{ oldP, wantD int }{{1, 1}, {2, 0}} {
		// The singleton old role must stay for completeness. A drain observed
		// in the other role can start missing D; a merely planned drain cannot.
		state := rolloutState([]int{2, 1, 0, 0}, []int{tc.oldP, 1, 0, 0}, []int{tc.oldP, 1, 0, 0}, nil, nil,
			[]int{0, 0, 1, 0}, []int{0, 0, 1, 0}, []int{0, 0, 2, 2},
			configs([]int{0, 0, 0, 0}, []int{1, 1, 1, 1}))
		step := ComputeNextStep(state)
		require.Equal(t, &UpdateStep{Past: []int{1, 1, 0, 0}, New: []int{0, 0, 1, tc.wantD}}, step)
		require.NoError(t, validateUpdateStep(state, step))
		state.ActiveOld.SpecReplicas, state.ActiveOld.RawReadyReplicas, state.ActiveOld.ReadyReplicas = step.Past, step.Past, step.Past
		state.Target.SpecReplicas = step.New
		if next := ComputeNextStep(state); next != nil {
			require.Equal(t, step.Past, next.Past, "the last old groups stay while D is unready")
			require.Equal(t, 1, next.New[2], "start D before issuing a second P")
			require.NoError(t, validateUpdateStep(state, next))
		}
	}
}

func TestDisjointSurplusDoesNotRetractOnReadinessFlaps(t *testing.T) {
	// P3 is legitimate: ceil(8 * min(3/8, 1/3)) = 3. Losing D readiness
	// may block more growth, but must not turn the startup cap into deletion.
	state := rolloutState([]int{8, 3, 0, 0}, []int{5, 2, 0, 0}, []int{5, 2, 0, 0}, nil, nil,
		[]int{0, 0, 3, 1}, []int{0, 0, 3, 0}, []int{0, 0, 8, 3},
		configs([]int{0, 0, 0, 0}, []int{1, 1, 1, 1}))
	for pass := range 20 {
		state.Target.ReadyReplicas[3] = pass % 2
		require.Nil(t, disjointSurplusStep(snapshotForRolloutState(state)))
		if step := ComputeNextStep(state); step != nil {
			require.False(t, step.Kind == TargetRebalanceStep)
			require.GreaterOrEqual(t, step.New[2], 3)
		}
	}
}

func TestDisjointReadyGrowthSurvivesReadinessLoss(t *testing.T) {
	for _, immediate := range []bool{false, true} {
		state := rolloutState([]int{15, 1, 4, 0, 0}, []int{11, 1, 3, 0, 0}, []int{11, 1, 3, 0, 0}, nil, nil,
			[]int{0, 0, 0, 2, 3}, []int{0, 0, 0, 2, 3}, []int{0, 0, 0, 10, 15},
			configs([]int{0, 0, 0, 2, 3}, []int{1, 1, 1, 0, 3}))
		state.ScaleDownDuringRollout = immediate
		step := ComputeNextStep(state)
		require.Equal(t, &UpdateStep{Past: []int{11, 1, 3, 0, 0}, New: []int{0, 0, 0, 3, 4}}, step)
		require.NoError(t, validateUpdateStep(state, step))
		state.Target.SpecReplicas = slices.Clone(step.New)
		state.Target.RawReadyReplicas, state.Target.ReadyReplicas = []int{0, 0, 0, 3, 0}, []int{0, 0, 0, 3, 0}
		// Losing D readiness blocks further progress, but cannot retract needed
		// P readiness or scheduled/unknown D startup work.
		require.Nil(t, ComputeNextStep(state))
		unsafe := &UpdateStep{Past: slices.Clone(state.ActiveOld.SpecReplicas), New: []int{0, 0, 0, 2, 3}, Kind: TargetRebalanceStep}
		require.Error(t, validateUpdateStep(state, unsafe))
	}
}

func TestDisjointRolloutKeepsReadyGrowthWhenAnotherRoleFails(t *testing.T) {
	for _, immediate := range []bool{false, true} {
		state := rolloutState([]int{4, 1, 0, 0}, []int{4, 1, 0, 0}, []int{4, 1, 0, 0}, nil, nil,
			[]int{0, 0, 0, 0}, []int{0, 0, 0, 0}, []int{0, 0, 4, 4},
			configs([]int{0, 0, 1, 1}, []int{1, 1, 0, 0}))
		state.ScaleDownDuringRollout = immediate
		for range 2 {
			step := ComputeNextStep(state)
			require.NotNil(t, step)
			require.NoError(t, validateUpdateStep(state, step))
			state.ActiveOld.SpecReplicas, state.ActiveOld.RawReadyReplicas, state.ActiveOld.ReadyReplicas = step.Past, step.Past, step.Past
			state.Target.SpecReplicas, state.Target.RawReadyReplicas, state.Target.ReadyReplicas = step.New, slices.Clone(step.New), slices.Clone(step.New)
		}
		require.Equal(t, []int{2, 1, 0, 0}, state.ActiveOld.SpecReplicas)
		require.Equal(t, []int{0, 0, 2, 2}, state.Target.SpecReplicas)
		state.Target.RawReadyReplicas[3], state.Target.ReadyReplicas[3] = 0, 0
		require.Nil(t, ComputeNextStep(state), "D's readiness loss must not delete Ready P or restart needed D")
		// If D's failed groups have been recreated and all are unassigned,
		// recovery can cancel D surplus without touching Ready P.
		state.Target.AllUnscheduled = []bool{false, false, false, true}
		step := ComputeNextStep(state)
		require.Equal(t, &UpdateStep{Past: []int{2, 1, 0, 0}, New: []int{0, 0, 2, 1}, Kind: TargetRebalanceStep}, step)
		require.NoError(t, validateUpdateStep(state, step))
		assertScalingSafety(t, state, step)
	}
}

func TestDisjointSurplusSafety(t *testing.T) {
	rng := rand.New(rand.NewSource(1105))
	checked := 0
	for range 10000 {
		old := 1 + rng.Intn(4)
		desired := []int{0, 2 + rng.Intn(6), 2 + rng.Intn(6)}
		spec := []int{0, 1 + rng.Intn(desired[1]), 1 + rng.Intn(desired[2])}
		ready := []int{0, rng.Intn(spec[1] + 1), 0}
		state := rolloutState([]int{4, 0, 0}, []int{old, 0, 0}, []int{old, 0, 0}, nil, nil,
			spec, ready, desired, configs([]int{0, rng.Intn(2), 0}, []int{4 - old, 2, 2}))
		state.Target.AllUnscheduled = []bool{false, ready[1] == 0, true}
		step := ComputeNextStep(state)
		if step == nil || step.Kind != TargetRebalanceStep {
			continue
		}
		checked++
		require.NoError(t, validateUpdateStep(state, step))
		assertScalingSafety(t, state, step)
		require.Equal(t, state.ActiveOld.SpecReplicas, step.Past)
		for role := range spec {
			removed := spec[role] - step.New[role]
			require.GreaterOrEqual(t, removed, 0)
			if !state.Target.AllUnscheduled[role] {
				require.GreaterOrEqual(t, step.New[role], min(spec[role], desired[role]), "keep needed scheduled or Ready groups")
			}
			// A native controller may delete Ready groups before unready ones.
			require.GreaterOrEqual(t, max(0, ready[role]-removed), min(1, ready[role]))
			if spec[role] > 0 {
				require.Positive(t, step.New[role])
			}
			state.Target.ReadyReplicas[role] = max(0, ready[role]-removed)
		}
		state.Target.SpecReplicas = step.New
		state.Target.RawReadyReplicas = slices.Clone(state.Target.ReadyReplicas)
		require.Nil(t, disjointSurplusStep(snapshotForRolloutState(state)), "the same fixed budget cannot reclaim repeatedly")
		for range 3 {
			if next := ComputeNextStep(state); next != nil {
				require.Equal(t, step.Past, next.Past)
				for role := range step.New {
					require.LessOrEqual(t, next.New[role], step.New[role], "a restart must not regrow the surplus")
				}
			}
		}
	}
	require.Greater(t, checked, 100)
}

// kubernetes-sigs/lws#1292: moving every group of role x (target 0, no spare
// maxUnavailable) onto role y (no spare maxSurge) deadlocks. A bootstrap surge
// starts y's first group while x keeps serving, and only a persistently
// unschedulable replacement authorizes draining x.
func TestZeroTargetDeadlockSteps(t *testing.T) {
	const x, y = 0, 1
	// x retires with surge but no unavailable budget; y grows with neither.
	config := configs([]int{1, 0}, []int{0, 1})
	base := func(newSpec, newReady RoleReplicaState) RolloutState {
		return rolloutState(
			RoleReplicaState{1, 0}, RoleReplicaState{1, 0}, RoleReplicaState{1, 0},
			RoleReplicaState{0, 0}, RoleReplicaState{0, 0},
			newSpec, newReady, RoleReplicaState{0, 2}, config)
	}
	for name, tc := range map[string]struct {
		newSpec, newReady RoleReplicaState
		rejected          bool
		wantKind          *StepKind
		wantXDrained      bool
	}{
		"first step surges y and keeps x": {
			newSpec: RoleReplicaState{0, 0}, newReady: RoleReplicaState{0, 0},
			wantKind: ptr.To(BootstrapSurgeStep), wantXDrained: false,
		},
		"slow startup keeps x while y schedules": {
			newSpec: RoleReplicaState{0, 1}, newReady: RoleReplicaState{0, 0},
			wantKind: nil, wantXDrained: false,
		},
		"a ready replacement lets y grow ordinarily": {
			newSpec: RoleReplicaState{0, 1}, newReady: RoleReplicaState{0, 1},
			wantKind: ptr.To(OrdinaryStep), wantXDrained: false,
		},
		"persistent rejection releases x": {
			newSpec: RoleReplicaState{0, 1}, newReady: RoleReplicaState{0, 0}, rejected: true,
			wantKind: ptr.To(UnavailableFallbackStep), wantXDrained: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := base(tc.newSpec, tc.newReady)
			if tc.rejected {
				state.Target.UnschedulableRoles[y] = true
			}
			step := ComputeNextStep(state)
			var kind *StepKind
			if step != nil {
				kind = &step.Kind
				require.NoError(t, validateUpdateStep(state, step))
				assert.Equal(t, tc.wantXDrained, step.Past[x] < state.ActiveOld.SpecReplicas[x], "x drained")
			}
			assert.Equal(t, tc.wantKind, kind)
		})
	}
}

// A rejected replacement drains each retiring zero-target role by one group.
// Retrying with the replacement still Unschedulable drains nothing more.
func TestZeroTargetReleaseIsNonCumulative(t *testing.T) {
	for name, tc := range map[string]struct {
		initial, old, issued, target RoleReplicaState
		config                       []RollingUpdateConfig
		rejected                     int
		advance                      bool
		wantOld                      RoleReplicaState
	}{
		"two retiring roles feed one rejected role": {
			initial: RoleReplicaState{1, 1, 0}, old: RoleReplicaState{1, 1, 0}, issued: RoleReplicaState{0, 0, 1}, target: RoleReplicaState{0, 0, 3},
			config: configs([]int{1, 1, 0}, []int{0, 0, 1}), rejected: 2, wantOld: RoleReplicaState{0, 0, 0},
		},
		"renamed pair with only P rejected": {
			initial: RoleReplicaState{4, 4, 0, 0}, old: RoleReplicaState{3, 3, 0, 0}, issued: RoleReplicaState{0, 0, 3, 1}, target: RoleReplicaState{0, 0, 4, 4},
			config: configs([]int{0, 0, 0, 0}, []int{1, 1, 1, 1}), rejected: 2, advance: true, wantOld: RoleReplicaState{2, 2, 0, 0},
		},
		"renamed pair with its ordinary budget spent": {
			initial: RoleReplicaState{3, 3, 0, 0}, old: RoleReplicaState{2, 2, 0, 0}, issued: RoleReplicaState{0, 0, 3, 1}, target: RoleReplicaState{0, 0, 3, 3},
			config: configs([]int{0, 0, 0, 0}, []int{1, 1, 1, 1}), rejected: 2, wantOld: RoleReplicaState{1, 1, 0, 0},
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := rolloutState(tc.initial, tc.old, tc.old, nil, nil, tc.issued, make(RoleReplicaState, len(tc.old)), tc.target, tc.config)
			state.ScaleDownDuringRollout = tc.advance
			state.Target.UnschedulableRoles[tc.rejected] = true
			step := ComputeNextStep(state)
			require.Equal(t, &UpdateStep{Past: tc.wantOld, New: tc.issued, Kind: UnavailableFallbackStep}, step)
			require.NoError(t, validateUpdateStep(state, step))
			applyOldDrain(&state, step)
			for range 3 {
				require.Nil(t, ComputeNextStep(state), "the replacement is still Unschedulable and old stays at %v", tc.wantOld)
			}
		})
	}
}

// A retiring role at a floor of 1 still gets the extra group when its own
// maxUnavailable is already positive.
func TestUnavailableFallbackRelaxesFloorOfOne(t *testing.T) {
	state := rolloutState(RoleReplicaState{2, 0}, RoleReplicaState{2, 0}, RoleReplicaState{1, 0}, nil, nil,
		RoleReplicaState{0, 1}, RoleReplicaState{0, 0}, RoleReplicaState{0, 2}, configs([]int{0, 0}, []int{1, 1}))
	require.Equal(t, 1, snapshotForRolloutState(state).availabilityFloor(0))
	require.Nil(t, ComputeNextStep(state), "slow startup keeps the old groups")

	state.Target.UnschedulableRoles[1] = true
	step := ComputeNextStep(state)
	require.NotNil(t, step)
	assert.Equal(t, UnavailableFallbackStep, step.Kind)
	assert.Equal(t, RoleReplicaState{0, 0}, step.Past, "the uncounted group leaves with the one Ready group")
	assert.Equal(t, RoleReplicaState{0, 1}, step.New)
	require.NoError(t, validateUpdateStep(state, step))
}

// A drain removes the highest groups, so the planner assumes it may take a
// Ready one. When it removes a group that was not counted Ready, no extra
// availability was spent and the retry may spend it once. Committed Ready ends
// one group below the floor either way.
func TestUnavailableFallbackSpendsUncountedCapacityFirst(t *testing.T) {
	state := rolloutState(RoleReplicaState{3, 0}, RoleReplicaState{3, 0}, RoleReplicaState{2, 0}, RoleReplicaState{0, 1}, RoleReplicaState{0, 1},
		RoleReplicaState{0, 1}, RoleReplicaState{0, 0}, RoleReplicaState{0, 1}, configs([]int{2, 0}, []int{1, 0}))
	state.ActiveOld.RawReadyReplicas = RoleReplicaState{3, 0}
	state.Target.UnschedulableRoles[1] = true
	require.Equal(t, 2, snapshotForRolloutState(state).availabilityFloor(0))
	for _, want := range []RoleReplicaState{{2, 0}, {1, 0}} {
		step := ComputeNextStep(state)
		require.NotNil(t, step)
		require.Equal(t, UnavailableFallbackStep, step.Kind)
		require.Equal(t, want, step.Past)
		require.NoError(t, validateUpdateStep(state, step))
		applyOldDrain(&state, step)
	}
	assert.Equal(t, 1, state.ActiveOld.ReadyReplicas[0], "one group below the floor of 2")
	assert.Nil(t, ComputeNextStep(state), "the extra group is spent")
}

func TestUnavailableFallbackIsRejectedWhenProgressExists(t *testing.T) {
	// y can surge, so bootstrap can still make progress and a fabricated
	// availability fallback must be refused.
	state := newSimulationState(RoleReplicaState{1, 0}, RoleReplicaState{0, 2}, configs([]int{1, 1}, []int{0, 0}))
	step := &UpdateStep{Past: RoleReplicaState{0, 0}, New: RoleReplicaState{0, 0}, Kind: UnavailableFallbackStep}
	require.Error(t, validateUpdateStep(state, step))
}
