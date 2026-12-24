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
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsapplyv1 "k8s.io/client-go/applyconfigurations/apps/v1"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	metaapplyv1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/computedomain"
	"sigs.k8s.io/lws/pkg/features"
	podutils "sigs.k8s.io/lws/pkg/utils/pod"
	revisionutils "sigs.k8s.io/lws/pkg/utils/revision"
)

// reconcileHash reconciles a LeaderWorkerSet with GroupIdentity=Hash. Leaders are
// managed through a Deployment instead of a StatefulSet: the ReplicaSet picks
// scale-down victims (unscheduled and not-ready groups before healthy ones) and the
// Deployment paces rollouts, throttled by the group-ready readiness gate that the
// pod controller maintains on leader pods.
func (r *LeaderWorkerSetReconciler) reconcileHash(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	deploy, err := r.getLeaderDeployment(ctx, lws)
	if err != nil {
		log.Error(err, "Fetching leader deployment")
		return ctrl.Result{}, err
	}
	if deploy != nil && deploy.DeletionTimestamp != nil {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	revisionKey := ""
	if deploy != nil {
		revisionKey = revisionutils.GetRevisionKey(deploy)
	}
	revision, err := r.getOrCreateRevision(ctx, revisionKey, lws)
	if err != nil {
		log.Error(err, "Creating controller revision")
		return ctrl.Result{}, err
	}
	if deploy != nil {
		revision, err = r.recordPlacementInRevision(ctx, lws, revision, deploy.Spec.Template.Annotations)
		if err != nil {
			log.Error(err, "Recording placement in controller revision")
			return ctrl.Result{}, err
		}
	}

	var updatedRevision *appsv1.ControllerRevision
	var restoredTemplate *leaderworkerset.LeaderWorkerTemplate
	if deploy != nil {
		updatedRevision, restoredTemplate, err = r.getUpdatedRevision(ctx, lws, revision)
		if err != nil {
			log.Error(err, "Validating if LWS has been updated")
			return ctrl.Result{}, err
		}
	}
	if updatedRevision != nil {
		revision, err = r.createUpdatedRevision(ctx, lws, updatedRevision)
		if err != nil {
			log.Error(err, "Creating revision for updated LWS")
			return ctrl.Result{}, err
		}
	}

	targetRevisionKey := revisionutils.GetRevisionKey(revision)
	if err := r.pruneHashGroupRestartCounts(ctx, lws, targetRevisionKey); err != nil {
		return ctrl.Result{}, err
	}

	var (
		rolloutBaseline *int32
		converged       bool
	)
	if deploy != nil {
		lwsReplicas := *lws.Spec.Replicas
		if deploy.Annotations[rolloutBaselineAnnotationKey] == "" {
			if updatedRevision != nil {
				rolloutBaseline = ptr.To(currentDeploymentRolloutBaseline(deploy, lwsReplicas))
			}
		} else {
			// A recorded baseline belongs to the rollout of the Deployment's
			// current revision. A new revision inherits it only while that
			// rollout is still in progress.
			var err error
			converged, err = r.isHashRolloutConverged(ctx, lws, deploy, revisionKey)
			if err != nil {
				return ctrl.Result{}, err
			}
			switch {
			case !converged && updatedRevision != nil:
				rolloutBaseline = ptr.To(supersedingDeploymentRolloutBaseline(deploy, lwsReplicas))
			case !converged:
				rolloutBaseline = ptr.To(resolveDeploymentRolloutBaseline(deploy, lwsReplicas))
			case updatedRevision != nil:
				rolloutBaseline = ptr.To(currentDeploymentRolloutBaseline(deploy, lwsReplicas))
			}
		}
	}

	// Scheduling prerequisites come before the leader Deployment so a leader pod
	// is never created before its Workload exists. Per-replica PodGroups cannot
	// be enumerated here because admission draws the group key of every leader
	// pod; the pod controller materializes them while the leader is still
	// scheduling gated.
	if err := r.reconcileWorkloadScheduling(ctx, lws, *lws.Spec.Replicas, targetRevisionKey); err != nil {
		var scaleDown func() error
		var updateStatus func() (bool, error)
		if deploy != nil {
			// The Deployment controller adds the surge pods of a rollout itself.
			scaleDown = func() error { return r.scaleDownLeaderDeployment(ctx, lws, deploy, converged) }
			updateStatus = func() (bool, error) { return r.updateStatusHash(ctx, lws, targetRevisionKey, rolloutBaseline != nil) }
		}
		return r.handleWorkloadSchedulingError(ctx, err, scaleDown, updateStatus)
	}

	// The leader Deployment apply below renders the leader template only.
	// Probe the worker template BEFORE it stamps the new revision onto the
	// Deployment: once stamped, the Deployment starts recreating leader pods
	// with the broken revision, and the next reconcile's gate (deploy == nil
	// || updatedRevision != nil) reads false — the probe would be skipped and
	// Progressing=True would overwrite InvalidTemplate. Only for new or
	// updated revisions, so steady-state reconciles add no API calls.
	if needsWorkerTemplateProbe(lws) && (deploy == nil || updatedRevision != nil) {
		if err := r.dryRunWorkerTemplate(ctx, lws, targetRevisionKey); err != nil {
			r.Record.Eventf(lws, nil, corev1.EventTypeWarning, FailedCreate, Create, "Failed to validate worker statefulset template for %s: %v", lws.Name, err)
			if apierrors.IsInvalid(err) {
				r.recordInvalidTemplate(ctx, lws, err)
			}
			return ctrl.Result{}, err
		}
	}

	leaderLws := withRevisionPodTemplates(lws, restoredTemplate)

	if err := r.applyLeaderDeployment(ctx, leaderLws, rolloutBaseline, targetRevisionKey); err != nil {
		if deploy == nil {
			r.Record.Eventf(lws, nil, corev1.EventTypeWarning, FailedCreate, Create, "Failed to create leader deployment %s: %v", lws.Name, err)
		} else {
			r.Record.Eventf(lws, nil, corev1.EventTypeWarning, FailedUpdate, Update, "Failed to update leader deployment %s: %v", lws.Name, err)
		}
		if apierrors.IsInvalid(err) {
			r.recordInvalidTemplate(ctx, lws, err)
		}
		return ctrl.Result{}, err
	}

	if deploy == nil {
		r.Record.Eventf(lws, revision, corev1.EventTypeNormal, GroupsProgressing, Create, "Created leader deployment %s", lws.Name)
	}

	if err := r.reconcileHeadlessServices(ctx, lws); err != nil {
		log.Error(err, "Creating headless service.")
		r.Record.Eventf(lws, nil, corev1.EventTypeWarning, FailedCreate, Create, "Failed to create headless service for error: %v", err)
		return ctrl.Result{}, err
	}

	updateDone, err := r.updateStatusHash(ctx, lws, targetRevisionKey, rolloutBaseline != nil)
	if err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	if updateDone {
		if err := revisionutils.TruncateRevisions(ctx, r.Client, lws, targetRevisionKey); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.cleanupObsoleteGroupRestartCounts(ctx, lws, targetRevisionKey); err != nil {
			return ctrl.Result{}, err
		}
	}
	if features.Enabled(features.AutoComputeDomain) {
		if err := computedomain.CleanupLWSComputeDomains(ctx, r.Client, lws); err != nil {
			return ctrl.Result{}, err
		}
	}
	log.V(2).Info("Leader Reconcile (hash identity) completed.")
	return ctrl.Result{}, nil
}

// pruneHashGroupRestartCounts removes stale unclaimed restart counters for the
// current revision that exceed active replica slots (e.g., following scale-down).
// Counters remain owned while their leader is alive or retained in the budget-exhausted
// state. For unclaimed counters left by terminated leaders awaiting replacement, it
// preserves enough entries to cover pending gated replacements up to replicas + maxSurge,
// keeping the highest counts and pruning any excess.
func (r *LeaderWorkerSetReconciler) pruneHashGroupRestartCounts(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, currentRevisionKey string) error {
	if lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey] == "" && lws.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey] == "" {
		return nil
	}
	return mutateGroupRestartCounts(ctx, r.Client, client.ObjectKeyFromObject(lws), func(latest *leaderworkerset.LeaderWorkerSet, counts map[string]int32, _ map[string]string) (bool, error) {
		var leaderPods corev1.PodList
		if err := r.List(ctx, &leaderPods, client.InNamespace(lws.Namespace), client.MatchingLabels{
			leaderworkerset.SetNameLabelKey:     lws.Name,
			leaderworkerset.WorkerIndexLabelKey: "0",
		}); err != nil {
			return false, err
		}
		ownedKeys := make(map[string]struct{}, len(leaderPods.Items))
		occupiedSlots := 0
		currentRevisionExhausted := 0
		currentRevisionGated := 0
		for i := range leaderPods.Items {
			p := &leaderPods.Items[i]
			exhausted := p.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true"
			if p.DeletionTimestamp == nil || exhausted {
				ownedKeys[groupRestartCountKey(p)] = struct{}{}
			}
			if revisionutils.GetRevisionKey(p) != currentRevisionKey {
				continue
			}
			if exhausted {
				occupiedSlots++
				currentRevisionExhausted++
				continue
			}
			if p.DeletionTimestamp != nil {
				continue
			}
			if podutils.HasSchedulingGate(p, leaderworkerset.GroupReplacementSchedulingGate) {
				currentRevisionGated++
			} else {
				occupiedSlots++
			}
		}
		replicas := int(*latest.Spec.Replicas)
		maxSurge := 0
		if latest.Spec.RolloutStrategy.RollingUpdateConfiguration != nil {
			if surge, err := intstr.GetScaledValueFromIntOrPercent(&latest.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxSurge, replicas, true); err == nil && surge > 0 {
				maxSurge = min(surge, replicas)
			}
		}
		pendingReplacements := max(0, currentRevisionGated-currentRevisionExhausted)
		activeSlotLimit := max(replicas, min(replicas+maxSurge, occupiedSlots+pendingReplacements))
		maxUnclaimed := max(0, activeSlotLimit-occupiedSlots)
		prefix := currentRevisionKey + "/"
		var unclaimedKeys []string
		for k := range counts {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			if _, owned := ownedKeys[k]; !owned {
				unclaimedKeys = append(unclaimedKeys, k)
			}
		}
		if len(unclaimedKeys) <= maxUnclaimed {
			return false, nil
		}
		sort.Slice(unclaimedKeys, func(i, j int) bool {
			if counts[unclaimedKeys[i]] != counts[unclaimedKeys[j]] {
				return counts[unclaimedKeys[i]] > counts[unclaimedKeys[j]]
			}
			return unclaimedKeys[i] < unclaimedKeys[j]
		})
		for _, k := range unclaimedKeys[maxUnclaimed:] {
			delete(counts, k)
		}
		return true, nil
	})
}

func (r *LeaderWorkerSetReconciler) getLeaderDeployment(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet) (*appsv1.Deployment, error) {
	deploy := &appsv1.Deployment{}
	if err := r.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return deploy, nil
}

func (r *LeaderWorkerSetReconciler) scaleDownLeaderDeployment(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, deploy *appsv1.Deployment, converged bool) error {
	desiredReplicas := *lws.Spec.Replicas
	if deploy.Spec.Replicas == nil || desiredReplicas >= *deploy.Spec.Replicas {
		return nil
	}
	var baseline *int32
	if deploy.Annotations[rolloutBaselineAnnotationKey] != "" {
		if converged {
			delete(deploy.Annotations, rolloutBaselineAnnotationKey)
		} else {
			clamped := resolveDeploymentRolloutBaseline(deploy, desiredReplicas)
			baseline = &clamped
			deploy.Annotations[rolloutBaselineAnnotationKey] = strconv.Itoa(int(clamped))
		}
	}
	maxUnavailable, err := leaderDeploymentMaxUnavailable(lws, baseline)
	if err != nil {
		return err
	}
	deploy.Spec.Replicas = ptr.To(desiredReplicas)
	if deploy.Spec.Strategy.RollingUpdate != nil {
		if deploy.Spec.Strategy.RollingUpdate.MaxSurge != nil {
			surge, surgeErr := intstr.GetScaledValueFromIntOrPercent(deploy.Spec.Strategy.RollingUpdate.MaxSurge, 100, true)
			unavailable, unavailableErr := intstr.GetScaledValueFromIntOrPercent(&maxUnavailable, 100, false)
			if surgeErr == nil && unavailableErr == nil && surge == 0 && unavailable == 0 {
				maxUnavailable = intstr.FromInt32(1)
			}
		}
		deploy.Spec.Strategy.RollingUpdate.MaxUnavailable = &maxUnavailable
	}
	return r.Update(ctx, deploy)
}

func resolveDeploymentRolloutBaseline(deploy *appsv1.Deployment, lwsReplicas int32) int32 {
	if raw := deploy.Annotations[rolloutBaselineAnnotationKey]; raw != "" {
		if baseline, err := parseNonNegativeInt32(raw); err == nil {
			return min(baseline, lwsReplicas)
		}
	}
	return currentDeploymentRolloutBaseline(deploy, lwsReplicas)
}

// supersedingDeploymentRolloutBaseline returns the baseline that a new revision
// inherits from an active rollout, raised to the leader pods the Deployment
// reports available and capped at lwsReplicas. The readiness gate keeps a
// leader unavailable until its workers are Ready, so available leaders are
// whole Ready groups. Pending additions do not count. Additions that became
// Ready during the superseded rollout do, so the new revision (or a rollback)
// cannot disrupt them all at once.
func supersedingDeploymentRolloutBaseline(deploy *appsv1.Deployment, lwsReplicas int32) int32 {
	baseline := resolveDeploymentRolloutBaseline(deploy, lwsReplicas)
	return min(lwsReplicas, max(baseline, deploy.Status.AvailableReplicas))
}

// currentDeploymentRolloutBaseline returns the baseline for a rollout that
// starts from the Deployment's current size, ignoring any recorded baseline.
func currentDeploymentRolloutBaseline(deploy *appsv1.Deployment, lwsReplicas int32) int32 {
	deployReplicas := ptr.Deref(deploy.Spec.Replicas, 0)
	if rawOriginal := deploy.Annotations[leaderworkerset.ReplicasAnnotationKey]; rawOriginal != "" {
		if originalLwsReplicas, err := parseNonNegativeInt32(rawOriginal); err == nil {
			return min(originalLwsReplicas, min(deployReplicas, lwsReplicas))
		}
	}
	return min(deployReplicas, lwsReplicas)
}

// isHashRolloutConverged reports whether the Deployment's rollout of revisionKey
// reached the Deployment's own desired count, with every leader on that
// revision. It uses the Deployment's count, not the LWS's, so a scale request
// or a new template that arrives after completion does not hide it. Readiness
// is not required: an unready or budget-exhausted group must not leave a
// baseline behind that relaxes the floor of the next rollout.
func (r *LeaderWorkerSetReconciler) isHashRolloutConverged(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, deploy *appsv1.Deployment, revisionKey string) (bool, error) {
	desiredReplicas := ptr.Deref(deploy.Spec.Replicas, 0)
	if deploy.Status.ObservedGeneration < deploy.Generation ||
		deploy.Status.Replicas != desiredReplicas ||
		deploy.Status.UpdatedReplicas != desiredReplicas {
		return false, nil
	}
	var leaderPodList corev1.PodList
	if err := r.List(ctx, &leaderPodList, client.InNamespace(lws.Namespace), client.MatchingLabels{
		leaderworkerset.SetNameLabelKey:     lws.Name,
		leaderworkerset.WorkerIndexLabelKey: "0",
	}); err != nil {
		return false, err
	}
	currentRevisionPods := 0
	for i := range leaderPodList.Items {
		pod := &leaderPodList.Items[i]
		if revisionutils.GetRevisionKey(pod) == revisionKey {
			currentRevisionPods++
		} else if pod.DeletionTimestamp == nil {
			return false, nil
		}
	}
	return len(leaderPodList.Items) == 0 || currentRevisionPods >= int(desiredReplicas), nil
}

func (r *LeaderWorkerSetReconciler) applyLeaderDeployment(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, rolloutBaseline *int32, revisionKey string) error {
	log := ctrl.LoggerFrom(ctx)

	deploymentApplyConfig, err := constructLeaderDeploymentApplyConfiguration(lws, rolloutBaseline, revisionKey)
	if err != nil {
		log.Error(err, "Constructing Deployment apply configuration.")
		return err
	}
	ownerRef, err := controllerOwnerReference(lws, r.Scheme)
	if err != nil {
		log.Error(err, "Setting controller reference.")
		return err
	}
	deploymentApplyConfig.WithOwnerReferences(ownerRef)
	if err := r.serverSideApply(ctx, deploymentApplyConfig); err != nil {
		log.Error(err, "Using server side apply to update leader deployment")
		return err
	}
	return nil
}

// constructLeaderDeploymentApplyConfiguration is the hash-identity analog of
// constructLeaderStatefulSetApplyConfigurationWithBaseline. Rollout pacing (maxSurge and
// maxUnavailable) maps onto the Deployment strategy; when an active rollout
// scales above its pre-rollout baseline, maxUnavailable is widened so the
// Deployment enforces the availability floor max(0, baseline - maxUnavailable).
func constructLeaderDeploymentApplyConfiguration(lws *leaderworkerset.LeaderWorkerSet, rolloutBaseline *int32, revisionKey string) (*appsapplyv1.DeploymentApplyConfiguration, error) {
	podTemplateApplyConfiguration, err := buildLeaderPodTemplateApplyConfiguration(lws, revisionKey)
	if err != nil {
		return nil, err
	}
	podTemplateApplyConfiguration.WithAnnotations(map[string]string{
		leaderworkerset.GroupIdentityAnnotationKey: string(leaderworkerset.GroupIdentityHash),
	})

	// Deployments do not propagate a service name into pod subdomains the way
	// statefulsets do, so the template carries the shared headless service as the
	// default. Admission overrides it when subdomainPolicy is UniquePerReplica.
	if podTemplateApplyConfiguration.Spec == nil {
		podTemplateApplyConfiguration.Spec = coreapplyv1.PodSpec()
	}
	podTemplateApplyConfiguration.Spec.WithSubdomain(lws.Name)

	// The gate keeps a leader pod not-ready until its worker statefulset is ready,
	// so the Deployment's maxUnavailable budget counts whole groups.
	if ptr.Deref(lws.Spec.LeaderWorkerTemplate.Size, 1) > 1 {
		podTemplateApplyConfiguration.Spec.WithReadinessGates(
			coreapplyv1.PodReadinessGate().WithConditionType(leaderworkerset.GroupReadyConditionType))
	}

	deploymentLabels, deploymentAnnotations := leaderMetadata(lws, revisionKey)
	if rolloutBaseline != nil {
		deploymentAnnotations[rolloutBaselineAnnotationKey] = strconv.Itoa(int(*rolloutBaseline))
	}
	maxUnavailable, err := leaderDeploymentMaxUnavailable(lws, rolloutBaseline)
	if err != nil {
		return nil, err
	}
	maxSurge := rollingUpdateConfigOrDefault(lws).MaxSurge

	deploymentConfig := appsapplyv1.Deployment(lws.Name, lws.Namespace).
		WithSpec(appsapplyv1.DeploymentSpec().
			WithReplicas(*lws.Spec.Replicas).
			WithTemplate(podTemplateApplyConfiguration).
			WithStrategy(appsapplyv1.DeploymentStrategy().
				WithType(appsv1.RollingUpdateDeploymentStrategyType).
				WithRollingUpdate(appsapplyv1.RollingUpdateDeployment().
					WithMaxUnavailable(maxUnavailable).
					WithMaxSurge(maxSurge))).
			WithSelector(metaapplyv1.LabelSelector().
				WithMatchLabels(map[string]string{
					leaderworkerset.SetNameLabelKey:     lws.Name,
					leaderworkerset.WorkerIndexLabelKey: "0",
				}))).
		WithLabels(deploymentLabels).
		WithAnnotations(deploymentAnnotations)

	return deploymentConfig, nil
}

func leaderDeploymentMaxUnavailable(lws *leaderworkerset.LeaderWorkerSet, rolloutBaseline *int32) (intstr.IntOrString, error) {
	rollingUpdate := rollingUpdateConfigOrDefault(lws)
	maxUnavailable := rollingUpdate.MaxUnavailable
	if *lws.Spec.Replicas == 0 {
		// LWS permits two zero budgets at zero replicas; Deployments do not.
		// Resolve at 100 to distinguish zero from positive percentages. Only
		// the empty Deployment gets a fallback, never the LWS's own settings.
		surge, surgeErr := intstr.GetScaledValueFromIntOrPercent(&rollingUpdate.MaxSurge, 100, true)
		unavailable, unavailableErr := intstr.GetScaledValueFromIntOrPercent(&maxUnavailable, 100, false)
		if surgeErr == nil && unavailableErr == nil && surge == 0 && unavailable == 0 {
			maxUnavailable = intstr.FromInt32(1)
		}
	}
	if rolloutBaseline != nil && *lws.Spec.Replicas > *rolloutBaseline {
		floor, err := rolloutFloor(lws, *rolloutBaseline, *lws.Spec.Replicas)
		if err != nil {
			return intstr.IntOrString{}, err
		}
		maxUnavailable = intstr.FromInt32(*lws.Spec.Replicas - floor)
	}
	return maxUnavailable, nil
}

// deploymentBudgetExhausted reports whether the Deployment controller has
// observed the current spec and has no rolling update step left while old
// leaders remain: maxSurge allows no new leader, and every available leader is
// needed for maxUnavailable. It reads the budgets from the Deployment because
// they include the rollout baseline.
func deploymentBudgetExhausted(deploy *appsv1.Deployment) (bool, error) {
	status := deploy.Status
	if status.ObservedGeneration < deploy.Generation || status.UpdatedReplicas >= status.Replicas {
		return false, nil
	}
	var config *leaderworkerset.RollingUpdateConfiguration
	if rollingUpdate := deploy.Spec.Strategy.RollingUpdate; rollingUpdate != nil && rollingUpdate.MaxSurge != nil && rollingUpdate.MaxUnavailable != nil {
		config = &leaderworkerset.RollingUpdateConfiguration{MaxSurge: *rollingUpdate.MaxSurge, MaxUnavailable: *rollingUpdate.MaxUnavailable}
	}
	replicas := ptr.Deref(deploy.Spec.Replicas, 1)
	maxSurge, maxUnavailable, err := resolveRollingUpdateBudget(config, int(replicas))
	if err != nil {
		return false, err
	}
	canSurge := status.UpdatedReplicas < replicas && status.Replicas < replicas+int32(maxSurge)
	canRetire := status.ReadyReplicas > replicas-int32(maxUnavailable)
	return !canSurge && !canRetire, nil
}

// updateStatusHash computes LWS status and conditions from the leader Deployment and
// its leader pods. Because leader pod readiness includes the group-ready gate, the
// Deployment's readyReplicas already counts fully ready groups. Retained budget-exhausted
// groups are discounted from ready counts and reported via the Degraded condition.
// To prevent premature Available status during rollouts, the function verifies that the
// Deployment carries revisionKey and observed the current generation, all old-revision
// pods have terminated, and all desired replicas are ready and non-degraded. Returns
// true (updateDone) once the desired revision is fully rolled out and Available.
// rolloutActive reports whether a rollout of revisionKey has not converged yet.
func (r *LeaderWorkerSetReconciler) updateStatusHash(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, revisionKey string, rolloutActive bool) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	updateStatus := false

	deploy := &appsv1.Deployment{}
	if err := r.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, deploy); err != nil {
		log.Error(err, "Error retrieving leader Deployment")
		return false, err
	}

	leaderPodList := &corev1.PodList{}
	if err := r.List(ctx, leaderPodList, client.InNamespace(lws.Namespace), client.MatchingLabels{
		leaderworkerset.SetNameLabelKey:     lws.Name,
		leaderworkerset.WorkerIndexLabelKey: "0",
	}); err != nil {
		log.Error(err, "Fetching leaderPods")
		return false, err
	}

	deployRevision := revisionutils.GetRevisionKey(deploy)
	degradedGroupCount := 0
	degradedReadyCount := int32(0)
	staleDegraded := false
	currentRevisionPodCount := 0
	oldRevisionPodCount := 0
	terminatingOldRevisionPodCount := 0
	unschedulableGroupCount := 0
	updatedReplicas := deploy.Status.UpdatedReplicas
	// A stale Deployment count describes its previous template, not necessarily
	// the LWS revision we are reporting. Use the already listed active leaders.
	countUpdatedLeaders := revisionKey != "" && (deployRevision != revisionKey || deploy.Status.ObservedGeneration < deploy.Generation)
	if countUpdatedLeaders {
		updatedReplicas = 0
	}
	for i := range leaderPodList.Items {
		pod := &leaderPodList.Items[i]
		if countUpdatedLeaders && pod.DeletionTimestamp == nil && !podutils.PodTerminal(*pod) && revisionutils.GetRevisionKey(pod) == revisionKey {
			updatedReplicas++
		}
		if pod.DeletionTimestamp == nil && podutils.PodUnschedulable(*pod) {
			unschedulableGroupCount++
		}
		if deployRevision != "" {
			if revisionutils.GetRevisionKey(pod) == deployRevision {
				currentRevisionPodCount++
			} else if pod.DeletionTimestamp == nil {
				oldRevisionPodCount++
			} else {
				terminatingOldRevisionPodCount++
			}
		}
		if pod.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
			degradedGroupCount++
			staleDegraded = staleDegraded || revisionutils.GetRevisionKey(pod) != revisionKey
			if pod.DeletionTimestamp == nil && podutils.IsPodReady(pod) {
				degradedReadyCount++
			}
		}
	}

	if lws.Status.Replicas != deploy.Status.Replicas {
		lws.Status.Replicas = deploy.Status.Replicas
		updateStatus = true
	}
	if lws.Status.ReadyReplicas != deploy.Status.ReadyReplicas {
		lws.Status.ReadyReplicas = deploy.Status.ReadyReplicas
		updateStatus = true
	}
	if lws.Status.UpdatedReplicas != updatedReplicas {
		lws.Status.UpdatedReplicas = updatedReplicas
		updateStatus = true
	}
	if lws.Status.ObservedGeneration != lws.Generation {
		lws.Status.ObservedGeneration = lws.Generation
		updateStatus = true
	}
	selectorUpdated, err := ensureHPAPodSelector(lws)
	if err != nil {
		log.Error(err, "Converting label selector to selector")
		return false, err
	}
	updateStatus = updateStatus || selectorUpdated

	var conditions []metav1.Condition
	lwsReplicas := *lws.Spec.Replicas
	readyNonDegradedCount := max(int32(0), deploy.Status.ReadyReplicas-degradedReadyCount)
	degraded := degradedGroupCount > 0
	// The Deployment is read from the cache, which can still hold the object from
	// before this reconcile applied revisionKey, with a status that looks done.
	deploymentCurrent := deploy.Status.ObservedGeneration >= deploy.Generation &&
		(deployRevision == "" || (deployRevision == revisionKey && oldRevisionPodCount == 0 && (len(leaderPodList.Items) == 0 || currentRevisionPodCount >= int(lwsReplicas))))
	// A rolling update is under way while the Deployment does not carry
	// revisionKey yet or leader pods of an older revision remain. A replicas-only
	// change keeps the revision, so missing new leader pods alone are not an update.
	// Terminating old leaders keep an active rollout pending; after it has
	// converged they are leftovers, not a new rollout.
	rolloutPending := !deploymentCurrent
	if deployRevision != "" {
		rolloutPending = deployRevision != revisionKey || oldRevisionPodCount > 0 ||
			(rolloutActive && terminatingOldRevisionPodCount > 0 && currentRevisionPodCount < int(lwsReplicas))
	}
	updateInProgress := rolloutPending || deploy.Status.UpdatedReplicas < deploy.Status.Replicas
	available := deploymentCurrent && !degraded &&
		deploy.Status.Replicas == lwsReplicas &&
		readyNonDegradedCount == lwsReplicas &&
		deploy.Status.UpdatedReplicas == lwsReplicas
	targetReplicas := max(int(lwsReplicas), int(deploy.Status.Replicas))
	settled := int(readyNonDegradedCount)+degradedGroupCount >= targetReplicas
	stalled := false
	if updateInProgress && degraded && settled && !staleDegraded && deployRevision == revisionKey {
		exhausted, err := deploymentBudgetExhausted(deploy)
		if err != nil {
			return false, err
		}
		stalled = exhausted
	}
	if updateInProgress {
		if degraded {
			conditions = append(conditions, makeFalseCondition(leaderworkerset.LeaderWorkerSetAvailable, lws, "ReplicaRestartBudgetExceeded", "Not all replicas are ready"))
		}
		conditions = append(conditions, makeCondition(leaderworkerset.LeaderWorkerSetUpdateInProgress, lws))
		if stalled {
			// Degraded reports the exhausted budget. Progressing reports that
			// the rollout it blocks cannot finish, as for Ordinal groups.
			conditions = append(conditions, makeFalseCondition(leaderworkerset.LeaderWorkerSetProgressing, lws, RolloutStalled, "Rolling update cannot progress: every group is Ready or has exhausted its restart budget, and no step fits maxSurge and maxUnavailable"))
		} else {
			conditions = append(conditions, makeCondition(leaderworkerset.LeaderWorkerSetProgressing, lws))
		}
	} else if available {
		conditions = append(conditions, makeCondition(leaderworkerset.LeaderWorkerSetAvailable, lws))
	} else if degraded {
		conditions = append(conditions,
			makeFalseCondition(leaderworkerset.LeaderWorkerSetAvailable, lws, "ReplicaRestartBudgetExceeded", "Not all replicas are ready"),
			makeFalseCondition(leaderworkerset.LeaderWorkerSetProgressing, lws, "ReplicaRestartBudgetExceeded", "Automatic recovery is stopped for one or more replicas"),
			makeFalseCondition(leaderworkerset.LeaderWorkerSetUpdateInProgress, lws, "ReplicaRestartBudgetExceeded", "No rolling update is in progress"),
		)
		if !settled {
			conditions[len(conditions)-2] = makeCondition(leaderworkerset.LeaderWorkerSetProgressing, lws)
		}
	} else {
		conditions = append(conditions, makeCondition(leaderworkerset.LeaderWorkerSetProgressing, lws))
		conditions = endUpdateInProgress(conditions, lws)
	}
	if degraded {
		conditions = append(conditions, makeCondition(leaderworkerset.LeaderWorkerSetDegraded, lws))
	} else {
		conditions = append(conditions, makeFalseCondition(leaderworkerset.LeaderWorkerSetDegraded, lws, "AsExpected", "No replica has exhausted its restart budget"))
	}
	explainUnschedulableGroups(conditions, unschedulableGroupCount)

	previousConditions := slices.Clone(lws.Status.Conditions)
	updateCondition := setConditions(lws, conditions)
	if updateCondition {
		r.recordConditionEvents(lws, previousConditions, conditions, degraded, fmt.Sprintf(", with %d groups ready of total %d groups", deploy.Status.ReadyReplicas, lwsReplicas))
	}
	if updateStatus || updateCondition {
		if err := r.Status().Update(ctx, lws); err != nil {
			if !apierrors.IsConflict(err) {
				log.Error(err, "Updating LeaderWorkerSet status and/or condition.")
			}
			return false, err
		}
	}
	return available, nil
}
