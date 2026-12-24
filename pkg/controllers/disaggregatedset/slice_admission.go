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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"

	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
	disaggregatedsetutils "sigs.k8s.io/lws/pkg/utils/disaggregatedset"
)

type sliceAdmissionState uint8

const (
	// sliceAdmittedNoSlot needs no rollout concurrency slot: steady state,
	// fresh slice, settled canary hold, unselected canary slice, or cleanup of
	// drained canary-stable LWS objects.
	sliceAdmittedNoSlot sliceAdmissionState = iota
	// sliceRolling is already mid-rollout and retains its concurrency slot.
	sliceRolling
	// sliceWaiting needs to roll and waits for a free slot in ascending index order.
	sliceWaiting
)

type sliceWorkloads struct {
	old disaggregatedsetutils.RevisionRolesList
	new *disaggregatedsetutils.RevisionRoles
}

func (w sliceWorkloads) hashIdentityLWS() []*leaderworkersetv1.LeaderWorkerSet {
	var out []*leaderworkersetv1.LeaderWorkerSet
	for _, rev := range w.old {
		for _, lws := range rev.Roles {
			if lws.Spec.GroupIdentity == leaderworkersetv1.GroupIdentityHash {
				out = append(out, lws)
			}
		}
	}
	if w.new != nil {
		for _, lws := range w.new.Roles {
			if lws.Spec.GroupIdentity == leaderworkersetv1.GroupIdentityHash {
				out = append(out, lws)
			}
		}
	}
	return out
}

// resolveMaxConcurrentSlices resolves spec.rolloutStrategy.maxConcurrentSlices
// against sliceCount, rounding percentages down with a minimum of 1. The boolean
// reports whether maxConcurrentSlices is configured.
func resolveMaxConcurrentSlices(ds *disaggregatedsetv1.DisaggregatedSet, sliceCount int) (int, bool) {
	if ds.Spec.RolloutStrategy == nil || ds.Spec.RolloutStrategy.MaxConcurrentSlices == nil {
		return sliceCount, false
	}
	limit, err := intstr.GetScaledValueFromIntOrPercent(ds.Spec.RolloutStrategy.MaxConcurrentSlices, sliceCount, false)
	if err != nil {
		return 1, true
	}
	return max(1, limit), true
}

// shouldRecordRolloutCreate reports whether creating an LWS for slice needs a
// pending-create ledger entry for slice concurrency admission. Leaving creates
// untracked when maxConcurrentSlices does not constrain the set avoids storing
// entries that would never be drained by admitSlices.
func shouldRecordRolloutCreate(ds *disaggregatedsetv1.DisaggregatedSet, slice int) bool {
	sliceCount := int(disaggregatedsetutils.GetSlices(ds))
	limit, limited := resolveMaxConcurrentSlices(ds, sliceCount)
	return limited && limit < sliceCount && !isUnselectedCanarySlice(ds, slice)
}

// isUnselectedCanarySlice reports whether a slice targets 0% new replicas under
// an active partial canary (either percent == 0 or an unselected slice index in
// Slices dimension).
func isUnselectedCanarySlice(ds *disaggregatedsetv1.DisaggregatedSet, slice int) bool {
	percent, partial := canaryPercent(ds)
	if !partial {
		return false
	}
	if percent == 0 {
		return true
	}
	if canaryDimension(ds) != disaggregatedsetv1.CanaryDimensionSlices {
		return false
	}
	sliceCount := int(disaggregatedsetutils.GetSlices(ds))
	selected := sliceCount - canaryOldReplicas(sliceCount, percent)
	return slice >= selected
}

func groupLWSBySlice(allLWS []*leaderworkersetv1.LeaderWorkerSet, sliceCount int, revision string) []sliceWorkloads {
	oldBySlice := make([][]*leaderworkersetv1.LeaderWorkerSet, sliceCount)
	newBySlice := make([][]*leaderworkersetv1.LeaderWorkerSet, sliceCount)
	for _, lws := range allLWS {
		if !lws.DeletionTimestamp.IsZero() {
			continue
		}
		sliceIdx, err := strconv.Atoi(lws.Labels[disaggregatedsetv1.SliceLabelKey])
		if err != nil || sliceIdx < 0 || sliceIdx >= sliceCount {
			continue
		}
		if lws.Labels[disaggregatedsetv1.RevisionLabelKey] == revision {
			newBySlice[sliceIdx] = append(newBySlice[sliceIdx], lws)
		} else {
			oldBySlice[sliceIdx] = append(oldBySlice[sliceIdx], lws)
		}
	}
	result := make([]sliceWorkloads, sliceCount)
	for s := range sliceCount {
		result[s].old = disaggregatedsetutils.GroupByRevision(oldBySlice[s])
		if grouped := disaggregatedsetutils.GroupByRevision(newBySlice[s]); len(grouped) > 0 {
			result[s].new = &grouped[0]
		}
	}
	return result
}

// admitSlices derives per-slice rollout admission statelessly from observed
// cluster state and in-flight rollout writes. Slices already rolling keep their
// slots; waiting slices are admitted in ascending slice index order while active
// rolling slices remain below the resolved limit.
func (r *DisaggregatedSetReconciler) admitSlices(
	ctx context.Context,
	executor *RollingUpdateExecutor,
	ds *disaggregatedsetv1.DisaggregatedSet,
	sliceCount int,
	revision string,
	desiredReplicasByRole map[string]int,
) ([]bool, bool, []sliceAdmissionState, []sliceWorkloads, error) {
	admitted := make([]bool, sliceCount)
	limit, limited := resolveMaxConcurrentSlices(ds, sliceCount)
	if !limited || limit >= sliceCount {
		for i := range admitted {
			admitted[i] = true
		}
		return admitted, false, nil, nil, nil
	}

	// Resolve pending ledger entries before taking the cached LWS snapshot so
	// any creation or rollout-write receipt cleared earlier in this reconcile
	// (for example via syncMaxUnavailable -> pending.observed) or during
	// pendingRolloutSlices is guaranteed to appear in currentLWS.
	var pendingSlices sets.Set[string]
	if r.LWSManager.pending != nil {
		pendingSlices = r.LWSManager.pending.pendingRolloutSlices(ctx, ds.UID)
	}
	currentLWS, err := r.LWSManager.ListAll(ctx, ds, "")
	if err != nil {
		return nil, false, nil, nil, fmt.Errorf("failed to list LWS for slice admission: %w", err)
	}
	bySlice := groupLWSBySlice(currentLWS, sliceCount, revision)
	states := make([]sliceAdmissionState, sliceCount)
	active := 0
	for s := range sliceCount {
		states[s] = r.classifySlice(ctx, executor, ds, s, bySlice[s], desiredReplicasByRole, pendingSlices)
		if states[s] == sliceRolling {
			active++
		}
	}

	hasWaiting := false
	for s := range sliceCount {
		switch states[s] {
		case sliceAdmittedNoSlot, sliceRolling:
			admitted[s] = true
		case sliceWaiting:
			if active < limit {
				admitted[s] = true
				states[s] = sliceRolling
				active++
			} else {
				hasWaiting = true
			}
		}
	}
	return admitted, hasWaiting, states, bySlice, nil
}

func (r *DisaggregatedSetReconciler) classifySlice(
	ctx context.Context,
	executor *RollingUpdateExecutor,
	ds *disaggregatedsetv1.DisaggregatedSet,
	slice int,
	workloads sliceWorkloads,
	desired map[string]int,
	pendingSlices sets.Set[string],
) sliceAdmissionState {
	if len(workloads.old) == 0 {
		return sliceAdmittedNoSlot
	}

	_, partialCanary := canaryPercent(ds)
	revertingToBaseline := workloads.new != nil && isCanaryStable(*workloads.new)
	hasCanaryMarker := slices.ContainsFunc(workloads.old, isCanaryStable) || revertingToBaseline
	noBaseline := !hasCanaryMarker && !anyRevisionHasPositiveSpec(workloads.old)
	activePartialCanary := partialCanary && !revertingToBaseline && !noBaseline
	unselected := activePartialCanary && isUnselectedCanarySlice(ds, slice)

	// Fresh unselected slices (no canary rollout marker yet and no positive
	// target replicas) only create zero-replica target shells and hold no slot.
	// Previously selected slices returning to baseline after canary.percent
	// decreases fall through so their restoration is paced by maxConcurrentSlices.
	if unselected && !hasCanaryMarker && len(workloads.old) == 1 &&
		(workloads.new == nil || !revisionHasPositiveSpec(*workloads.new)) {
		return sliceAdmittedNoSlot
	}

	if pendingSlices.Has(strconv.Itoa(slice)) {
		return sliceRolling
	}

	// Fast path for normal (non-canary) rollouts: no Pod/ReplicaSet inspection needed.
	if !activePartialCanary && !hasCanaryMarker {
		if workloads.new != nil || len(workloads.old) > 1 {
			return sliceRolling
		}
		return sliceWaiting
	}

	return r.classifyCanarySlice(ctx, executor, ds, workloads, desired, hasCanaryMarker, unselected)
}

func (r *DisaggregatedSetReconciler) classifyCanarySlice(
	ctx context.Context,
	executor *RollingUpdateExecutor,
	ds *disaggregatedsetv1.DisaggregatedSet,
	workloads sliceWorkloads,
	desired map[string]int,
	hasCanaryMarker bool,
	unselected bool,
) sliceAdmissionState {
	nonStableOld := 0
	hasPositiveNonStableOld := false
	var markedStable disaggregatedsetutils.RevisionRoles
	for _, rev := range workloads.old {
		if isCanaryStable(rev) {
			markedStable = rev
		} else {
			nonStableOld++
			if revisionHasPositiveSpec(rev) {
				hasPositiveNonStableOld = true
			}
		}
	}
	if workloads.new != nil && isCanaryStable(*workloads.new) {
		markedStable = *workloads.new
	}

	if workloads.new == nil {
		if !hasCanaryMarker {
			if len(workloads.old) > 1 {
				return sliceRolling
			}
			return sliceWaiting
		}
		// With only the baseline present, its local resize (including a sub-role
		// plan) is not a rollout step toward the next Groups canary revision.
		if _, partial := canaryPercent(ds); partial && !unselected && len(workloads.old) == 1 && nonStableOld == 0 && canaryDimension(ds) == disaggregatedsetv1.CanaryDimensionGroups {
			return sliceWaiting
		}
		// Multiple non-stable old revisions (e.g. A(stable)+B+C targeting D)
		// means this slice was already mid-rollout.
		if nonStableOld > 1 {
			return sliceRolling
		}
		readiness, oldPlan, _, err := r.LWSManager.observeSliceReadinessReadOnly(ctx, workloads.old, nil)
		if err != nil {
			return sliceRolling
		}
		if executor.prefetchedReadiness == nil {
			executor.prefetchedReadiness = make(cachedReadiness)
		}
		executor.prefetchedReadiness.record(workloads.old, nil, readiness)
		if oldPlan && canaryDimension(ds) != disaggregatedsetv1.CanaryDimensionSlices {
			return sliceRolling
		}
		targetRoleNames := rolloutRoleNames(ds)
		desiredRoles, oldRoles := collectDesiredAndOldRoles(targetRoleNames, workloads.old, readiness)
		removedRoleNames := sets.List(oldRoles.Difference(desiredRoles))
		allRoleNames := append(slices.Clone(targetRoleNames), removedRoleNames...)
		if sliceCanaryInTransition(ds, workloads, markedStable, readiness, allRoleNames, nil, unselected) {
			return sliceRolling
		}
		if unselected && !hasPositiveNonStableOld {
			return sliceAdmittedNoSlot
		}
		return sliceWaiting
	}

	// Partial creation of target-revision roles means this slice is already rolling.
	for _, role := range ds.Spec.Roles {
		if workloads.new.Roles[role.Name] == nil {
			return sliceRolling
		}
	}

	readiness, oldPlan, newPlan, err := r.LWSManager.observeSliceReadinessReadOnly(ctx, workloads.old, workloads.new)
	if err != nil {
		return sliceRolling
	}
	if executor.prefetchedReadiness == nil {
		executor.prefetchedReadiness = make(cachedReadiness)
	}
	executor.prefetchedReadiness.record(workloads.old, workloads.new, readiness)
	inputs := buildRolloutInputs(ds, workloads.old, *workloads.new, desired, readiness)
	if inputs.proportionalCanary {
		stable := canaryStableRevision(append(slices.Clone(workloads.old), *workloads.new), inputs.allRoleNames, readiness)
		if stable.Revision == "" || !compatibleCanaryRevision(stable, inputs.allRoleNames, desired) {
			// Ambiguous or incompatible baseline: let reconcileSlice publish the
			// blocking status message without scaling workloads or holding a slot.
			return sliceAdmittedNoSlot
		}
		admittedDemand, _, err := canaryDemandForRoles(ds, stable, desired)
		if err != nil {
			return sliceAdmittedNoSlot
		}
		inputs = buildRolloutInputs(ds, workloads.old, *workloads.new, admittedDemand, readiness)
		if !oldPlan && !newPlan {
			state := inputs.stateForRevision(workloads.old, stable, *workloads.new)
			if heldAtCanary(state) {
				return sliceAdmittedNoSlot
			}
		}
		stableQuotas := make(map[string]int, len(inputs.allRoleNames))
		for i, name := range inputs.allRoleNames {
			stableQuotas[name] = inputs.config[i].CanaryOldReplicas
		}
		return canarySliceRollingOrWaiting(ds, workloads, stable, readiness, inputs.allRoleNames, stableQuotas, hasCanaryMarker, oldPlan, newPlan, nonStableOld > 0, unselected)
	}

	// Canary finalization (50 -> 100 or omitted) or Git rollback to baseline.
	if !oldPlan && !newPlan {
		specComplete, targetReady := rolloutCompletionStatus(workloads.old, *workloads.new, inputs.allRoleNames, inputs.targetReplicas, readiness, inputs.scaleDownDuringRollout)
		if specComplete && targetReady {
			// Old revisions are already at 0 replicas and target is Ready: clean up
			// drained baseline LWS objects without holding a rollout slot.
			return sliceAdmittedNoSlot
		}
	}
	extraOldRevisions := nonStableOld > 0
	if isCanaryStable(*workloads.new) {
		extraOldRevisions = len(workloads.old) > 1
	}
	return canarySliceRollingOrWaiting(ds, workloads, markedStable, readiness, inputs.allRoleNames, nil, hasCanaryMarker, oldPlan, newPlan, extraOldRevisions, false)
}

func canarySliceRollingOrWaiting(
	ds *disaggregatedsetv1.DisaggregatedSet,
	workloads sliceWorkloads,
	stable disaggregatedsetutils.RevisionRoles,
	readiness rolloutReadiness,
	allRoleNames []string,
	stableQuotas map[string]int,
	hasCanaryMarker, oldPlan, newPlan, extraOldRevisions, unselected bool,
) sliceAdmissionState {
	if newPlan || !hasCanaryMarker || extraOldRevisions {
		return sliceRolling
	}
	// A settled Slices canary slice runs entirely on either stable or target.
	// Only a slice currently split across both revisions is mid-transition; a
	// previously selected slice resting fully on target must wait for a slot
	// when canary.percent decreases and restores it to baseline.
	if canaryDimension(ds) == disaggregatedsetv1.CanaryDimensionSlices &&
		revisionHasPositiveSpec(stable) && revisionHasPositiveSpec(*workloads.new) {
		return sliceRolling
	}
	if oldPlan && canaryDimension(ds) != disaggregatedsetv1.CanaryDimensionSlices {
		return sliceRolling
	}
	if sliceCanaryInTransition(ds, workloads, stable, readiness, allRoleNames, stableQuotas, unselected) {
		return sliceRolling
	}
	return sliceWaiting
}

func recordedCanaryDemand(ds *disaggregatedsetv1.DisaggregatedSet, stable disaggregatedsetutils.RevisionRoles) (map[string]int, error) {
	recorded := make(map[string]int, len(ds.Spec.Roles))
	for _, role := range ds.Spec.Roles {
		counts, err := readCanaryDemandCounts(&role, stable)
		if err != nil {
			return nil, err
		}
		for _, leaf := range roleLeaves(&role) {
			if previous, known := counts[leaf.Name]; known {
				recorded[childRoleKey(role.Name, leaf.Name)] = previous
			}
		}
	}
	return recorded, nil
}

// sliceCanaryInTransition reports whether a slice with a canary-stable baseline
// is actively mid-step (surging, draining, or waiting for new-revision groups to
// become Ready) rather than resting at a previous settled hold.
func sliceCanaryInTransition(
	ds *disaggregatedsetv1.DisaggregatedSet,
	workloads sliceWorkloads,
	stable disaggregatedsetutils.RevisionRoles,
	readiness rolloutReadiness,
	allRoleNames []string,
	stableQuotas map[string]int,
	unselected bool,
) bool {
	if stable.Revision == "" {
		return true
	}
	recorded, err := recordedCanaryDemand(ds, stable)
	if err != nil {
		return true
	}
	revisions := slices.Clone(workloads.old)
	if workloads.new != nil {
		revisions = append(revisions, *workloads.new)
	}
	for _, name := range allRoleNames {
		totalSpec := readiness.totalReplicas(revisions, name)
		expected, known := recorded[name]
		if !known {
			if totalSpec > 0 {
				return true
			}
			continue
		}
		stableObs := readiness.role(stable, name)
		stableSpec := stableObs.spec
		otherSpec := totalSpec - stableSpec
		holdTotal := expected
		if expected == 1 && stableSpec == 1 && otherSpec == 1 {
			// KEP-1264 singleton retention keeps one baseline and one canary group.
			holdTotal = 2
		}
		if totalSpec != holdTotal {
			return true
		}
		quota := stableQuotas[name]
		if stableQuotas == nil && unselected {
			quota = expected
		}
		if quota > 0 && stableObs.committed < min(stableSpec, quota) {
			return true
		}
		if workloads.new != nil {
			targetObs := readiness.role(*workloads.new, name)
			if targetObs.committed < targetObs.spec {
				return true
			}
		} else {
			for _, rev := range workloads.old {
				if rev.Revision == stable.Revision {
					continue
				}
				obs := readiness.role(rev, name)
				if obs.committed < obs.spec {
					return true
				}
			}
		}
	}
	return false
}

func revisionHasPositiveSpec(rev disaggregatedsetutils.RevisionRoles) bool {
	for _, lws := range rev.Roles {
		if getLWSReplicas(lws) > 0 {
			return true
		}
	}
	return false
}

func anyRevisionHasPositiveSpec(revisions disaggregatedsetutils.RevisionRolesList) bool {
	for _, rev := range revisions {
		if revisionHasPositiveSpec(rev) {
			return true
		}
	}
	return false
}

// reconcileWaitingSlice holds a non-admitted slice on its existing revision. It
// does not create target-revision LWS objects or ComputeDomains. When the slice
// has a single active old revision, it finishes any already-accepted sub-role
// reassignment plan, applies replica demand changes only in directions allowed
// by spec.scalingPolicy, and freezes any role whose subRoles layout changed in
// the new revision.
func (r *DisaggregatedSetReconciler) reconcileWaitingSlice(
	ctx context.Context,
	executor *RollingUpdateExecutor,
	ds *disaggregatedsetv1.DisaggregatedSet,
	slice int,
	revision string,
	workloads sliceWorkloads,
	desiredReplicasByRole map[string]int,
) (ctrl.Result, error) {
	// Mark this slice as still rolling so set-wide CanaryHeld stays false until
	// every waiting slice has been admitted and settled.
	executor.rollingSlices++

	if hashLWS := workloads.hashIdentityLWS(); len(hashLWS) > 0 {
		if err := r.syncGroupReplacementPoliciesForLWS(ctx, ds, hashLWS); err != nil {
			return ctrl.Result{}, err
		}
	}

	scaleUpAllowed := scaleUpDuringRolloutEnabled(ds)
	scaleDownAllowed := scaleDownDuringRolloutEnabled(ds)

	activeOld, ok := singleActiveWaitingRevision(workloads.old, workloads.new)
	if !ok {
		return ctrl.Result{}, nil
	}

	needsMutation := false
	for i := range ds.Spec.Roles {
		role := &ds.Spec.Roles[i]
		lws := activeOld.Roles[role.Name]
		if lws == nil {
			continue
		}
		if lws.Annotations[subRolePlanAnnotation] != "" {
			needsMutation = true
			break
		}
		if !scaleUpAllowed && !scaleDownAllowed {
			continue
		}
		need, err := waitingRoleNeedsScale(role, lws, desiredReplicasByRole, scaleUpAllowed, scaleDownAllowed)
		if err != nil {
			return ctrl.Result{}, err
		}
		if need {
			needsMutation = true
			break
		}
	}
	if !needsMutation {
		return ctrl.Result{}, nil
	}

	if err := r.LWSManager.prepareSlice(ctx, ds, slice); err != nil {
		return ctrl.Result{}, err
	}
	if r.LWSManager.pending != nil {
		if err := r.LWSManager.pending.observed(ctx, ds.UID, strconv.Itoa(slice)); err != nil {
			return ctrl.Result{}, err
		}
	}

	oldRevisions, newRevision, err := r.LWSManager.GetRevisionRolesList(ctx, ds, slice, revision)
	if err != nil {
		return ctrl.Result{}, err
	}
	activeOld, ok = singleActiveWaitingRevision(oldRevisions, newRevision)
	if !ok {
		return ctrl.Result{}, nil
	}
	// Before first admission the executor has not recorded a baseline. Preserve
	// the live revision before scaling it to zero, not an already drained history.
	_, partial := canaryPercent(ds)
	if partial && canaryDimension(ds) == disaggregatedsetv1.CanaryDimensionGroups && scaleDownAllowed &&
		newRevision == nil && len(oldRevisions) == 1 && revisionHasPositiveSpec(activeOld) && allRolesRequestedZero(ds, desiredReplicasByRole) {
		if err := executor.recordCanaryStable(ctx, ds, activeOld, true, nil); err != nil {
			return ctrl.Result{}, err
		}
	}

	result := ctrl.Result{}
	for i := range ds.Spec.Roles {
		role := &ds.Spec.Roles[i]
		lws := activeOld.Roles[role.Name]
		if lws == nil {
			continue
		}
		roleResult, err := r.scaleWaitingRole(ctx, ds, lws, role, desiredReplicasByRole, scaleUpAllowed, scaleDownAllowed)
		if errors.Is(err, errReplicaGroupsPending) {
			roleResult, err = ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to scale waiting role %s: %w", role.Name, err)
		}
		result = earliestRequeue(result, roleResult)
	}
	return result, nil
}

func allRolesRequestedZero(ds *disaggregatedsetv1.DisaggregatedSet, desired map[string]int) bool {
	for i := range ds.Spec.Roles {
		if count, known := desired[ds.Spec.Roles[i].Name]; !known || count != 0 {
			return false
		}
	}
	return true
}

// singleActiveWaitingRevision returns the single old revision carrying replicas
// on a waiting slice. A slice already split across multiple active revisions
// (such as a Groups canary hold) is left untouched until admission.
func singleActiveWaitingRevision(
	oldRevisions disaggregatedsetutils.RevisionRolesList,
	newRevision *disaggregatedsetutils.RevisionRoles,
) (disaggregatedsetutils.RevisionRoles, bool) {
	if newRevision != nil && revisionHasPositiveSpec(*newRevision) {
		return disaggregatedsetutils.RevisionRoles{}, false
	}
	if len(oldRevisions) == 1 {
		return oldRevisions[0], true
	}
	var active disaggregatedsetutils.RevisionRoles
	activeCount := 0
	for _, rev := range oldRevisions {
		if revisionHasPositiveSpec(rev) {
			active = rev
			activeCount++
		}
	}
	if activeCount == 1 {
		return active, true
	}
	return disaggregatedsetutils.RevisionRoles{}, false
}

// waitingRoleLayoutMatches reports whether the old LWS has the exact same
// subRoles layout (either both unpartitioned, or the exact same set of sub-role
// names) as role. When layouts differ, the waiting role stays frozen until
// admission so running old-revision Pods are not relabeled.
func waitingRoleLayoutMatches(
	role *disaggregatedsetv1.DisaggregatedRoleSpec,
	lws *leaderworkersetv1.LeaderWorkerSet,
) (bool, map[string]int, error) {
	hasSubRoleAnnotations := lws.Annotations[subRoleReplicasAnnotation] != "" ||
		lws.Annotations[disaggregatedsetv1.InitialSubRoleReplicasAnnotationKey] != "" ||
		lws.Annotations[subRolePlanAnnotation] != ""
	if len(role.SubRoles) == 0 {
		return !hasSubRoleAnnotations, nil, nil
	}
	if !hasSubRoleAnnotations {
		return false, nil, nil
	}
	issued, err := readSubRoleCounts(lws, subRoleReplicasAnnotation)
	if err != nil {
		return false, nil, err
	}
	if issued == nil {
		issued, err = subRoleCounts(lws, disaggregatedsetv1.InitialSubRoleReplicasAnnotationKey)
		if err != nil || len(issued) == 0 {
			return false, nil, err
		}
	}
	if len(issued) != len(role.SubRoles) {
		return false, nil, nil
	}
	for _, child := range role.SubRoles {
		if _, exists := issued[child.Name]; !exists {
			return false, nil, nil
		}
	}
	return true, issued, nil
}

func waitingRoleNeedsScale(
	role *disaggregatedsetv1.DisaggregatedRoleSpec,
	lws *leaderworkersetv1.LeaderWorkerSet,
	desired map[string]int,
	scaleUpAllowed, scaleDownAllowed bool,
) (bool, error) {
	matched, issued, err := waitingRoleLayoutMatches(role, lws)
	if err != nil || !matched {
		return false, err
	}
	if len(role.SubRoles) == 0 {
		current := int(getLWSReplicas(lws))
		want := desired[role.Name]
		return (want > current && scaleUpAllowed) || (want < current && scaleDownAllowed), nil
	}
	if lws.Annotations[subRolePlanAnnotation] != "" {
		return true, nil
	}
	if countSubRoles(issued) != int(getLWSReplicas(lws)) {
		return true, nil // syncSubRoles restores the issued sum.
	}
	for _, child := range role.SubRoles {
		current := issued[child.Name]
		want := desired[childRoleKey(role.Name, child.Name)]
		if (want > current && scaleUpAllowed) || (want < current && scaleDownAllowed) {
			return true, nil
		}
	}
	return false, nil
}

func (r *DisaggregatedSetReconciler) scaleWaitingRole(
	ctx context.Context,
	ds *disaggregatedsetv1.DisaggregatedSet,
	lws *leaderworkersetv1.LeaderWorkerSet,
	role *disaggregatedsetv1.DisaggregatedRoleSpec,
	desired map[string]int,
	scaleUpAllowed, scaleDownAllowed bool,
) (ctrl.Result, error) {
	// Finish any already-accepted sub-role reassignment plan on the old LWS
	// regardless of spec.scalingPolicy or new-revision layout changes.
	if lws.Annotations[subRolePlanAnnotation] != "" {
		state, err := r.LWSManager.syncSubRoles(ctx, ds, lws, subRoleUpdate{syncCanaryDemand: true})
		if err != nil {
			return ctrl.Result{}, err
		}
		if state != nil {
			return ctrl.Result{RequeueAfter: state.requeueAfter}, nil
		}
		return ctrl.Result{}, nil
	}
	if !scaleUpAllowed && !scaleDownAllowed {
		return ctrl.Result{}, nil
	}

	matched, issued, err := waitingRoleLayoutMatches(role, lws)
	if err != nil || !matched {
		return ctrl.Result{}, err
	}
	if len(role.SubRoles) == 0 {
		current := int(getLWSReplicas(lws))
		want := desired[role.Name]
		next := current
		if want > current && scaleUpAllowed {
			next = want
		} else if want < current && scaleDownAllowed {
			next = want
		}
		if next == current {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.LWSManager.scaleWaitingUnpartitioned(ctx, ds, lws, next)
	}

	nextCounts := maps.Clone(issued)
	// Undo a foreign spec.replicas write even when no child target changed.
	changed := countSubRoles(issued) != int(getLWSReplicas(lws))
	for _, child := range role.SubRoles {
		current := issued[child.Name]
		want := desired[childRoleKey(role.Name, child.Name)]
		if (want > current && scaleUpAllowed) || (want < current && scaleDownAllowed) {
			nextCounts[child.Name] = want
			changed = true
		}
	}
	if !changed {
		return ctrl.Result{}, nil
	}
	state, err := r.LWSManager.syncSubRoles(ctx, ds, lws, subRoleUpdate{
		target:           nextCounts,
		initial:          nextCounts,
		syncCanaryDemand: true,
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if state != nil {
		return ctrl.Result{RequeueAfter: state.requeueAfter}, nil
	}
	return ctrl.Result{}, nil
}
