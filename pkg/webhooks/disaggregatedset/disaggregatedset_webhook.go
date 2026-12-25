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
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	meta "k8s.io/apimachinery/pkg/api/meta"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	disaggv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/computedomain"
	"sigs.k8s.io/lws/pkg/features"
	"sigs.k8s.io/lws/pkg/schedulerprovider"
	"sigs.k8s.io/lws/pkg/utils"
	disaggregatedsetutils "sigs.k8s.io/lws/pkg/utils/disaggregatedset"
	"sigs.k8s.io/lws/pkg/webhooks"
)

// DisaggregatedSetWebhook handles validation for DisaggregatedSet resources.
type DisaggregatedSetWebhook struct {
	// SchedulerProvider must match the LeaderWorkerSet webhook's, which admits
	// the child LeaderWorkerSets that carry roles[].spec.scheduling.
	SchedulerProvider schedulerprovider.ProviderType
	RESTMapper        meta.RESTMapper
}

// SetupDisaggregatedSetWebhook registers the webhook with the manager.
func SetupDisaggregatedSetWebhook(mgr ctrl.Manager, options ...DisaggregatedSetWebhook) error {
	hook := &DisaggregatedSetWebhook{}
	if len(options) > 0 {
		hook = &options[0]
	}
	if hook.RESTMapper == nil {
		hook.RESTMapper = mgr.GetRESTMapper()
	}
	return ctrl.NewWebhookManagedBy(mgr, &disaggv1.DisaggregatedSet{}).
		WithValidator(hook).
		Complete()
}

//+kubebuilder:webhook:path=/validate-disaggregatedset-x-k8s-io-v1-disaggregatedset,mutating=false,failurePolicy=fail,sideEffects=None,groups=disaggregatedset.x-k8s.io,resources=disaggregatedsets,verbs=create;update,versions=v1,name=vdisaggregatedset.kb.io,admissionReviewVersions=v1

var _ admission.Validator[*disaggv1.DisaggregatedSet] = &DisaggregatedSetWebhook{}

// ValidateCreate implements admission.Validator for create operations.
func (w *DisaggregatedSetWebhook) ValidateCreate(ctx context.Context, disagg *disaggv1.DisaggregatedSet) (admission.Warnings, error) {
	warnings, allErrs := w.validate(disagg, nil)
	allErrs = append(allErrs, w.validatePlacement(disagg, nil)...)
	allErrs = append(allErrs, w.validateRoleScheduling(ctx, disagg, nil)...)
	return warnings, allErrs.ToAggregate()
}

// ValidateUpdate implements admission.Validator for update operations.
func (w *DisaggregatedSetWebhook) ValidateUpdate(ctx context.Context, oldDisagg, newDisagg *disaggv1.DisaggregatedSet) (admission.Warnings, error) {
	warnings, allErrs := w.validate(newDisagg, oldDisagg)
	allErrs = append(allErrs, w.validatePlacement(newDisagg, oldDisagg)...)
	allErrs = append(allErrs, w.validateRoleScheduling(ctx, newDisagg, oldDisagg)...)
	return warnings, allErrs.ToAggregate()
}

// ValidateDelete implements admission.Validator for delete operations.
func (w *DisaggregatedSetWebhook) ValidateDelete(ctx context.Context, disagg *disaggv1.DisaggregatedSet) (admission.Warnings, error) {
	return nil, nil
}

func (w *DisaggregatedSetWebhook) validate(obj, oldObj *disaggv1.DisaggregatedSet) (admission.Warnings, field.ErrorList) {
	var allErrs field.ErrorList
	var warnings admission.Warnings
	rolesPath := field.NewPath("spec", "roles")
	allErrs = append(allErrs, validateCanaryUpdate(obj, oldObj)...)
	allErrs = append(allErrs, validateMaxConcurrentSlices(obj)...)

	// Roles are a map-style list; reordering must preserve legacy templates.
	oldRoles := make(map[string]*disaggv1.DisaggregatedRoleSpec)
	if oldObj != nil {
		for i := range oldObj.Spec.Roles {
			role := &oldObj.Spec.Roles[i]
			oldRoles[role.Name] = role
		}
	}

	hasExternal := false
	generatedScalerNames := make(map[string]*field.Path)
	for i, role := range obj.Spec.Roles {
		rolePath := rolesPath.Index(i)
		metadataPath := rolePath.Child("metadata")
		oldRole := oldRoles[role.Name]
		unchanged := unchangedRoleTemplate(&role, oldRole)
		if oldRole == nil || !apiequality.Semantic.DeepEqual(role.Labels, oldRole.Labels) {
			allErrs = append(allErrs, metav1validation.ValidateLabels(role.Labels, metadataPath.Child("labels"))...)
		}
		if oldRole == nil || !apiequality.Semantic.DeepEqual(role.Annotations, oldRole.Annotations) {
			allErrs = append(allErrs, apivalidation.ValidateAnnotations(role.Annotations, metadataPath.Child("annotations"))...)
		}
		if !unchanged || !apiequality.Semantic.DeepEqual(role.Labels, oldRole.Labels) {
			allErrs = append(allErrs, validateReservedSubRoleLabel(role, rolePath)...)
		}
		if !unchanged {
			allErrs = append(allErrs, w.validateRoleRolloutStrategy(role, rolePath)...)
			lws := &leaderworkerset.LeaderWorkerSet{ObjectMeta: role.ObjectMeta, Spec: role.Spec}
			allErrs = append(allErrs, webhooks.ValidateLeaderWorkerSetTemplate(rolePath.Child("spec"), metadataPath, lws)...)
			var oldSpec *leaderworkerset.LeaderWorkerSetSpec
			if oldRole != nil {
				oldSpec = &oldRole.Spec
			}
			allErrs = append(allErrs, webhooks.ValidateTPUSubGroupOnWrite(rolePath.Child("spec"), oldSpec, &role.Spec)...)
		}
		if len(role.SubRoles) > 0 {
			if role.Scaling != nil && !unchanged {
				allErrs = append(allErrs, field.Forbidden(rolePath.Child("scaling"), "parent scaling must be omitted when subRoles is present"))
			}
			if role.Spec.Replicas != nil && *role.Spec.Replicas > 1 {
				warnings = append(warnings, fmt.Sprintf("role %q defines subRoles: parent spec.replicas is ignored; replicas are the sum of sub-role targets", role.Name))
			}
			var staticReplicas int64
			for j, child := range role.SubRoles {
				childPath := rolePath.Child("subRoles").Index(j)
				if !unchanged {
					allErrs = append(allErrs, validateSubRoleRolloutStrategy(&role, &child, childPath)...)
				}
				if child.Scaling == nil || child.Scaling.Mode != disaggv1.RoleScalingExternal {
					staticReplicas += int64(ptr.Deref(child.Replicas, 1))
					continue
				}
				hasExternal = true
				allErrs = append(allErrs, validateScalerName(obj.Name+"-"+role.Name+"-"+child.Name, child.Name, childPath.Child("name"), generatedScalerNames)...)
			}
			if !unchanged {
				allErrs = append(allErrs, webhooks.ValidateReplicaCount(rolePath.Child("subRoles"), staticReplicas, ptr.Deref(role.Spec.LeaderWorkerTemplate.Size, 1))...)
			}
			continue
		}

		if role.Scaling == nil || role.Scaling.Mode != disaggv1.RoleScalingExternal {
			if !unchanged {
				allErrs = append(allErrs, webhooks.ValidateReplicaCount(rolePath.Child("spec", "replicas"), int64(ptr.Deref(role.Spec.Replicas, 1)), ptr.Deref(role.Spec.LeaderWorkerTemplate.Size, 1))...)
			}
			continue
		}
		hasExternal = true

		// Scaler name is "<ds>-<role>" and must fit within the Kubernetes 253-character limit.
		allErrs = append(allErrs, validateScalerName(obj.Name+"-"+role.Name, role.Name, rolePath.Child("name"), generatedScalerNames)...)

		// spec.replicas is ignored for External roles; explicit values > 1
		// almost certainly indicate confusion about which knob takes effect.
		if role.Spec.Replicas != nil && *role.Spec.Replicas > 1 {
			warnings = append(warnings, fmt.Sprintf(
				"role %q sets scaling.mode: External and spec.replicas: %d — spec.replicas is ignored; drive replicas via DisaggregatedSetRoleScaler %q instead",
				role.Name, *role.Spec.Replicas, obj.Name+"-"+role.Name))
		}
	}

	// Alpha: External scaling and slices > 1 are incompatible. The scaler
	// design for multi-slice is deferred to a follow-up KEP.
	if hasExternal && obj.Spec.Slices != nil && *obj.Spec.Slices > 1 {
		allErrs = append(allErrs, field.Forbidden(
			field.NewPath("spec", "slices"),
			"spec.slices > 1 is not supported while any role has scaling.mode: External (alpha restriction)"))
	}

	// Names are immutable. Rechecking a legacy name would prevent cleanup.
	if obj.Name != "" && (oldObj == nil || obj.Name != oldObj.Name) {
		if errs := utilvalidation.IsDNS1035Label(obj.Name); len(errs) > 0 {
			allErrs = append(allErrs, field.Invalid(field.NewPath("metadata", "name"), obj.Name,
				"name is used as a prefix for generated LeaderWorkerSets: "+strings.Join(errs, "; ")))
		}
	}
	nameWarnings, nameErrs := w.validateGeneratedNames(obj, oldRoles)
	warnings = append(warnings, nameWarnings...)
	allErrs = append(allErrs, nameErrs...)
	cdWarnings, cdErrs := w.validateComputeDomain(obj, oldObj, oldRoles)
	warnings = append(warnings, cdWarnings...)
	allErrs = append(allErrs, cdErrs...)
	allErrs = append(allErrs, validateTemplateInternalPlacements(obj, oldRoles)...)

	return warnings, allErrs
}

// validateTemplateInternalPlacements rejects the controller-managed
// exclusive-scope and exclusive-enforcement annotations on a role's pod
// templates, mirroring what the LeaderWorkerSet webhook does for a standalone
// LeaderWorkerSet. Without this the DisaggregatedSet is admitted and its child
// LeaderWorkerSets are then rejected by that webhook, leaving the
// DisaggregatedSet unable to create any child.
func validateTemplateInternalPlacements(obj *disaggv1.DisaggregatedSet, oldRoles map[string]*disaggv1.DisaggregatedRoleSpec) field.ErrorList {
	var allErrs field.ErrorList
	rolesPath := field.NewPath("spec", "roles")
	for i := range obj.Spec.Roles {
		role := &obj.Spec.Roles[i]
		templatePath := rolesPath.Index(i).Child("spec", "leaderWorkerTemplate")
		var oldLeaderTemplate, oldWorkerTemplate *corev1.PodTemplateSpec
		if oldRole := oldRoles[role.Name]; oldRole != nil {
			oldLeaderTemplate = oldRole.Spec.LeaderWorkerTemplate.LeaderTemplate
			oldWorkerTemplate = &oldRole.Spec.LeaderWorkerTemplate.WorkerTemplate
		}
		allErrs = append(allErrs, webhooks.ValidateTemplateInternalPlacementAnnotations(templatePath.Child("leaderTemplate"), role.Spec.LeaderWorkerTemplate.LeaderTemplate, oldLeaderTemplate)...)
		allErrs = append(allErrs, webhooks.ValidateTemplateInternalPlacementAnnotations(templatePath.Child("workerTemplate"), &role.Spec.LeaderWorkerTemplate.WorkerTemplate, oldWorkerTemplate)...)
	}
	return allErrs
}

func validateCanaryUpdate(obj, old *disaggv1.DisaggregatedSet) field.ErrorList {
	strategy := obj.Spec.RolloutStrategy
	if strategy == nil || strategy.Canary == nil {
		return nil
	}
	if percent := ptr.Deref(strategy.Canary.Percent, 100); percent < 0 || percent > 100 {
		return field.ErrorList{field.Invalid(field.NewPath("spec", "rolloutStrategy", "canary", "percent"), percent, "must be between 0 and 100")}
	}
	path := field.NewPath("spec", "rolloutStrategy", "canary", "dimension")
	dimension := func(ds *disaggv1.DisaggregatedSet) disaggv1.CanaryDimension {
		if ds.Spec.RolloutStrategy == nil || ds.Spec.RolloutStrategy.Canary == nil || ds.Spec.RolloutStrategy.Canary.Dimension == "" {
			return disaggv1.CanaryDimensionGroups
		}
		return ds.Spec.RolloutStrategy.Canary.Dimension
	}
	mode := dimension(obj)
	if mode != disaggv1.CanaryDimensionGroups && mode != disaggv1.CanaryDimensionSlices {
		return field.ErrorList{field.NotSupported(path, mode, []string{"Groups", "Slices"})}
	}
	if old == nil || ptr.Deref(strategy.Canary.Percent, 100) == 100 {
		return nil
	}
	if mode == disaggv1.CanaryDimensionSlices && ptr.Deref(old.Spec.Slices, 1) != ptr.Deref(obj.Spec.Slices, 1) {
		return field.ErrorList{field.Forbidden(field.NewPath("spec", "slices"), "slice-count changes are not supported when starting or continuing a partial Slices canary; finish at 100 or remove canary.percent first")}
	}
	if old.Spec.RolloutStrategy == nil || old.Spec.RolloutStrategy.Canary == nil || ptr.Deref(old.Spec.RolloutStrategy.Canary.Percent, 100) == 100 {
		// Finalization is asynchronous: 50 -> 100 -> 25 must not restore A
		// merely because the informer never observed the intermediate 100.
		// Readiness is separate: a single-revision scale-up or Pod failure must
		// not prevent an operator from deploying a canary fix.
		finished := old.Status.ObservedGeneration == old.Generation && old.Status.Canary == nil
		for _, role := range old.Spec.Roles {
			observed := false
			for _, status := range old.Status.RoleStatuses {
				if status.Name == role.Name {
					observed = status.UpdatedReplicas == status.Replicas
					break
				}
			}
			finished = finished && observed
		}
		if !finished {
			return field.ErrorList{field.Forbidden(field.NewPath("spec", "rolloutStrategy", "canary", "percent"), "wait for the current rollout and baseline cleanup to finish before starting a partial canary")}
		}
		return nil
	}
	if *strategy.Canary.Percent < *old.Spec.RolloutStrategy.Canary.Percent {
		return field.ErrorList{field.Forbidden(field.NewPath("spec", "rolloutStrategy", "canary", "percent"), "cannot decrease percent during a partial canary; to roll back, restore the previous templates and remove canary.percent")}
	}
	if dimension(old) != mode {
		return field.ErrorList{field.Forbidden(path, "cannot change dimension during a partial canary; finish at 100 or remove canary.percent first")}
	}
	return nil
}

func validateMaxConcurrentSlices(obj *disaggv1.DisaggregatedSet) field.ErrorList {
	if obj.Spec.RolloutStrategy == nil || obj.Spec.RolloutStrategy.MaxConcurrentSlices == nil {
		return nil
	}
	value := *obj.Spec.RolloutStrategy.MaxConcurrentSlices
	path := field.NewPath("spec", "rolloutStrategy", "maxConcurrentSlices")
	var allErrs field.ErrorList
	allErrs = append(allErrs, webhooks.ValidatePositiveIntOrPercent(value, path)...)
	allErrs = append(allErrs, webhooks.IsNotMoreThan100Percent(value, path)...)
	if len(allErrs) > 0 {
		return allErrs
	}
	switch value.Type {
	case intstr.Int:
		if value.IntVal <= 0 {
			allErrs = append(allErrs, field.Invalid(path, value, "must be greater than 0"))
		}
	case intstr.String:
		percent, err := strconv.Atoi(value.StrVal[:len(value.StrVal)-1])
		if err != nil || percent <= 0 {
			allErrs = append(allErrs, field.Invalid(path, value, "must be greater than 0%"))
		}
	}
	return allErrs
}

func isExternal(scaling *disaggv1.RoleScaling) bool {
	return scaling != nil && scaling.Mode == disaggv1.RoleScalingExternal
}

// externalLeaves returns the role's External leaves: "" for an ordinary
// role, or the names of its External sub-roles.
func externalLeaves(role *disaggv1.DisaggregatedRoleSpec) map[string]bool {
	leaves := map[string]bool{}
	if role == nil {
		return leaves
	}
	if len(role.SubRoles) == 0 {
		if isExternal(role.Scaling) {
			leaves[""] = true
		}
		return leaves
	}
	for _, child := range role.SubRoles {
		if isExternal(child.Scaling) {
			leaves[child.Name] = true
		}
	}
	return leaves
}

// needsExternalIndexBudget reports whether the role's names must reserve room
// for a group index whose size admission cannot bound: the role has an External
// leaf that was not External before, or that gains a group index in its names by
// leaving groupIdentity Hash. Hash names contain no group index. Existing External
// leaves keep their earlier budget so unrelated updates of stored
// DisaggregatedSets are not rejected.
func needsExternalIndexBudget(role, oldRole *disaggv1.DisaggregatedRoleSpec) bool {
	if role.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash {
		return false
	}
	old := externalLeaves(oldRole)
	if oldRole != nil && oldRole.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash {
		old = nil // leaving Hash adds a group index to the names
	}
	for leaf := range externalLeaves(role) {
		if !old[leaf] {
			return true
		}
	}
	return false
}

func (w *DisaggregatedSetWebhook) validateComputeDomain(
	obj, oldObj *disaggv1.DisaggregatedSet,
	oldRoles map[string]*disaggv1.DisaggregatedRoleSpec,
) (admission.Warnings, field.ErrorList) {
	var allErrs field.ErrorList
	var warnings admission.Warnings

	dsAnnPath := field.NewPath("metadata", "annotations").Key(disaggv1.AutoComputeDomainAnnotationKey)
	dsVal, dsSet := obj.Annotations[disaggv1.AutoComputeDomainAnnotationKey]
	if dsSet && dsVal != leaderworkerset.AutoComputeDomainEnabled && dsVal != leaderworkerset.AutoComputeDomainDisabled {
		allErrs = append(allErrs, field.NotSupported(dsAnnPath, dsVal, []string{leaderworkerset.AutoComputeDomainEnabled, leaderworkerset.AutoComputeDomainDisabled}))
	}

	sliceEnabled := dsVal == leaderworkerset.AutoComputeDomainEnabled
	oldSliceEnabled := oldObj != nil && oldObj.Annotations[disaggv1.AutoComputeDomainAnnotationKey] == leaderworkerset.AutoComputeDomainEnabled
	if sliceEnabled && !oldSliceEnabled {
		allErrs = append(allErrs, w.validateComputeDomainSupport(dsAnnPath)...)
	}

	rolesPath := field.NewPath("spec", "roles")
	for i := range obj.Spec.Roles {
		role := &obj.Spec.Roles[i]
		rolePath := rolesPath.Index(i)
		roleAnnPath := rolePath.Child("metadata", "annotations")
		tplPath := rolePath.Child("spec", "leaderWorkerTemplate")
		oldRole := oldRoles[role.Name]

		allErrs = append(allErrs, webhooks.ValidateTemplateComputeDomainContainers(tplPath.Child("leaderTemplate"), role.Spec.LeaderWorkerTemplate.LeaderTemplate)...)
		allErrs = append(allErrs, webhooks.ValidateTemplateComputeDomainContainers(tplPath.Child("workerTemplate"), &role.Spec.LeaderWorkerTemplate.WorkerTemplate)...)
		var oldLeaderTpl, oldWorkerTpl *corev1.PodTemplateSpec
		if oldRole != nil {
			oldLeaderTpl = oldRole.Spec.LeaderWorkerTemplate.LeaderTemplate
			oldWorkerTpl = &oldRole.Spec.LeaderWorkerTemplate.WorkerTemplate
		}
		allErrs = append(allErrs, webhooks.ValidateTemplateInternalComputeDomainAnnotations(tplPath.Child("leaderTemplate"), role.Spec.LeaderWorkerTemplate.LeaderTemplate, oldLeaderTpl)...)
		allErrs = append(allErrs, webhooks.ValidateTemplateInternalComputeDomainAnnotations(tplPath.Child("workerTemplate"), &role.Spec.LeaderWorkerTemplate.WorkerTemplate, oldWorkerTpl)...)

		roleSliceVal, roleSliceSet := role.Annotations[disaggv1.AutoComputeDomainAnnotationKey]
		if roleSliceSet && roleSliceVal != leaderworkerset.AutoComputeDomainEnabled && roleSliceVal != leaderworkerset.AutoComputeDomainDisabled {
			allErrs = append(allErrs, field.NotSupported(roleAnnPath.Key(disaggv1.AutoComputeDomainAnnotationKey), roleSliceVal, []string{leaderworkerset.AutoComputeDomainEnabled, leaderworkerset.AutoComputeDomainDisabled}))
		}
		if roleSliceVal == leaderworkerset.AutoComputeDomainEnabled && !sliceEnabled {
			allErrs = append(allErrs, field.Forbidden(
				roleAnnPath.Key(disaggv1.AutoComputeDomainAnnotationKey),
				fmt.Sprintf("requires %s=%q on DisaggregatedSet metadata.annotations", disaggv1.AutoComputeDomainAnnotationKey, leaderworkerset.AutoComputeDomainEnabled),
			))
		}

		roleReplicaVal, roleReplicaSet := role.Annotations[leaderworkerset.AutoComputeDomainAnnotationKey]
		if roleReplicaSet && roleReplicaVal != leaderworkerset.AutoComputeDomainEnabled && roleReplicaVal != leaderworkerset.AutoComputeDomainDisabled {
			allErrs = append(allErrs, field.NotSupported(roleAnnPath.Key(leaderworkerset.AutoComputeDomainAnnotationKey), roleReplicaVal, []string{leaderworkerset.AutoComputeDomainEnabled, leaderworkerset.AutoComputeDomainDisabled}))
		}

		roleUsesSlice := sliceEnabled && roleSliceVal != leaderworkerset.AutoComputeDomainDisabled
		roleUsesReplica := roleReplicaVal == leaderworkerset.AutoComputeDomainEnabled
		if roleUsesSlice && roleUsesReplica {
			allErrs = append(allErrs, field.Forbidden(
				roleAnnPath.Key(leaderworkerset.AutoComputeDomainAnnotationKey),
				fmt.Sprintf("cannot enable replica-scoped ComputeDomain on role %q while enrolled in slice-scoped ComputeDomain; set %s=%q on the role to opt out of the slice domain", role.Name, disaggv1.AutoComputeDomainAnnotationKey, leaderworkerset.AutoComputeDomainDisabled),
			))
		}

		if roleUsesReplica && (oldRole == nil || oldRole.Annotations[leaderworkerset.AutoComputeDomainAnnotationKey] != leaderworkerset.AutoComputeDomainEnabled) {
			allErrs = append(allErrs, w.validateComputeDomainSupport(roleAnnPath.Key(leaderworkerset.AutoComputeDomainAnnotationKey))...)
		} else if roleUsesSlice && oldSliceEnabled && (oldRole == nil || oldRole.Annotations[disaggv1.AutoComputeDomainAnnotationKey] == leaderworkerset.AutoComputeDomainDisabled) {
			allErrs = append(allErrs, w.validateComputeDomainSupport(roleAnnPath.Key(disaggv1.AutoComputeDomainAnnotationKey))...)
		}

		if roleUsesSlice || roleUsesReplica {
			allErrs = append(allErrs, webhooks.ValidateReservedComputeDomainClaim(tplPath.Child("leaderTemplate"), role.Spec.LeaderWorkerTemplate.LeaderTemplate)...)
			allErrs = append(allErrs, webhooks.ValidateReservedComputeDomainClaim(tplPath.Child("workerTemplate"), &role.Spec.LeaderWorkerTemplate.WorkerTemplate)...)
		}

		if roleUsesReplica && !computedomain.TemplateHasTargetedContainers(role.Spec.LeaderWorkerTemplate.LeaderTemplate) && !computedomain.TemplateHasTargetedContainers(&role.Spec.LeaderWorkerTemplate.WorkerTemplate) {
			warnings = append(warnings, fmt.Sprintf(
				"role %q enables %s, but neither leaderTemplate nor workerTemplate has containers requesting %s or listed in %s",
				role.Name,
				leaderworkerset.AutoComputeDomainAnnotationKey,
				computedomain.NvidiaGPUResourceName,
				leaderworkerset.ComputeDomainContainersAnnotationKey,
			))
		}
	}

	if sliceEnabled && len(allErrs) == 0 && !computedomain.DisaggregatedSetNeedsSliceDomain(obj) {
		warnings = append(warnings, fmt.Sprintf(
			"%s is enabled, but no enrolled role has containers requesting %s or listed in %s",
			disaggv1.AutoComputeDomainAnnotationKey,
			computedomain.NvidiaGPUResourceName,
			leaderworkerset.ComputeDomainContainersAnnotationKey,
		))
	}

	return warnings, allErrs
}

func (w *DisaggregatedSetWebhook) validateComputeDomainSupport(path *field.Path) field.ErrorList {
	if !features.Enabled(features.AutoComputeDomain) {
		return field.ErrorList{field.Forbidden(path, "requires the AutoComputeDomain feature gate")}
	}
	if err := computedomain.VerifyAPI(w.RESTMapper); err != nil {
		return field.ErrorList{field.Forbidden(path, err.Error())}
	}
	return nil
}

// validateRoleScheduling runs the LeaderWorkerSet create checks for
// spec.scheduling on each role, because the controller copies the role into
// new child LeaderWorkerSets. The revision is set-wide, so a template change in
// any role, like a higher spec.slices, creates new children for every role.
// Other updates are reconciled in place and are skipped, so, as for a
// LeaderWorkerSet, they stay possible after the feature gate or the scheduler
// provider is turned off.
func (w *DisaggregatedSetWebhook) validateRoleScheduling(ctx context.Context, obj, oldObj *disaggv1.DisaggregatedSet) field.ErrorList {
	hasScheduling := slices.ContainsFunc(obj.Spec.Roles, func(role disaggv1.DisaggregatedRoleSpec) bool {
		return role.Spec.Scheduling != nil
	})
	if !hasScheduling {
		return nil
	}
	if oldObj != nil &&
		disaggregatedsetutils.GetSlices(obj) <= disaggregatedsetutils.GetSlices(oldObj) &&
		disaggregatedsetutils.ComputeDisaggregatedSetRevision(obj) == disaggregatedsetutils.ComputeDisaggregatedSetRevision(oldObj) {
		return nil
	}
	var allErrs field.ErrorList
	for i := range obj.Spec.Roles {
		role := &obj.Spec.Roles[i]
		if role.Spec.Scheduling == nil {
			continue
		}
		allErrs = append(allErrs, webhooks.ValidateSchedulingOnCreate(ctx, field.NewPath("spec", "roles").Index(i), w.SchedulerProvider, w.RESTMapper, schedulingChild(obj, role))...)
	}
	return allErrs
}

// schedulingChild returns the parts of a child LeaderWorkerSet that the
// scheduling checks read, as LeaderWorkerSetManager.Create builds it: the role
// annotations, the DisaggregatedSet as controller owner, and the role spec with
// no replicas.
func schedulingChild(obj *disaggv1.DisaggregatedSet, role *disaggv1.DisaggregatedRoleSpec) *leaderworkerset.LeaderWorkerSet {
	child := &leaderworkerset.LeaderWorkerSet{
		ObjectMeta: metav1.ObjectMeta{
			Annotations:     role.Annotations,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(obj, disaggv1.GroupVersion.WithKind("DisaggregatedSet"))},
		},
		Spec: role.Spec,
	}
	child.Spec.Replicas = ptr.To[int32](0)
	return child
}

// unchangedRoleTemplate preserves legacy templates during unrelated updates and
// scale-to-zero. Positive replica changes, new roles, and changed cross-field
// inputs still require validation. Comparisons never default the stored template.
func unchangedRoleTemplate(role, oldRole *disaggv1.DisaggregatedRoleSpec) bool {
	if oldRole == nil {
		return false
	}
	// The template rules read both exclusive-topology annotations: the subgroup
	// one needs subGroupPolicy, and either one must agree with placementPolicy.
	for _, key := range exclusiveTopologyAnnotationKeys {
		value, found := role.Annotations[key]
		oldValue, oldFound := oldRole.Annotations[key]
		if found != oldFound || value != oldValue {
			return false
		}
	}
	external := role.Scaling != nil && role.Scaling.Mode == disaggv1.RoleScalingExternal
	oldExternal := oldRole.Scaling != nil && oldRole.Scaling.Mode == disaggv1.RoleScalingExternal
	if external != oldExternal || len(role.SubRoles) != len(oldRole.SubRoles) {
		return false
	}
	spec, oldSpec := role.Spec, oldRole.Spec
	if len(role.SubRoles) == 0 {
		replicas, oldReplicas := ptr.Deref(spec.Replicas, 1), ptr.Deref(oldSpec.Replicas, 1)
		if !external && replicas != oldReplicas && replicas != 0 {
			return false
		}
	} else {
		if !apiequality.Semantic.DeepEqual(role.Scaling, oldRole.Scaling) {
			return false
		}
		totalReplicas := *validationReplicasForRole(*role)
		oldTotalReplicas := *validationReplicasForRole(*oldRole)
		if totalReplicas != oldTotalReplicas && totalReplicas != 0 {
			return false
		}
		// Parent replicas are ignored for partitioned roles. Match children by
		// name so reordering and stopping existing pools can preserve legacy data.
		oldChildren := make(map[string]disaggv1.DisaggregatedSubRoleSpec, len(oldRole.SubRoles))
		for _, child := range oldRole.SubRoles {
			oldChildren[child.Name] = child
		}
		for _, child := range role.SubRoles {
			oldChild, found := oldChildren[child.Name]
			if !found {
				return false
			}
			if replicas := ptr.Deref(child.Replicas, 1); replicas != ptr.Deref(oldChild.Replicas, 1) && replicas != 0 {
				return false
			}
			if child.Scaling != nil && (child.Scaling.Mode == "" || child.Scaling.Mode == disaggv1.RoleScalingStatic) {
				child.Scaling = nil
			}
			if oldChild.Scaling != nil && (oldChild.Scaling.Mode == "" || oldChild.Scaling.Mode == disaggv1.RoleScalingStatic) {
				oldChild.Scaling = nil
			}
			child.Replicas, oldChild.Replicas = nil, nil
			if !apiequality.Semantic.DeepEqual(child, oldChild) {
				return false
			}
		}
	}
	spec.Replicas, oldSpec.Replicas = nil, nil
	return apiequality.Semantic.DeepEqual(spec, oldSpec)
}

func validateScalerName(name, value string, path *field.Path, generated map[string]*field.Path) field.ErrorList {
	var errs field.ErrorList
	if len(name) > 253 {
		errs = append(errs, field.Invalid(path, value, fmt.Sprintf("would produce scaler name %q exceeding 253 characters", name)))
	}
	if previous := generated[name]; previous != nil {
		errs = append(errs, field.Invalid(path, value, fmt.Sprintf("generated scaler name collides with %s", previous)))
	}
	generated[name] = path
	return errs
}

func validateReservedSubRoleLabel(role disaggv1.DisaggregatedRoleSpec, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	check := func(labels map[string]string, path *field.Path) {
		if _, exists := labels[disaggv1.SubRoleLabelKey]; exists {
			errs = append(errs, field.Forbidden(path.Key(disaggv1.SubRoleLabelKey), "label is reserved for controller-managed sub-role assignment"))
		}
	}
	check(role.Labels, path.Child("metadata", "labels"))
	templates := path.Child("spec", "leaderWorkerTemplate")
	check(role.Spec.LeaderWorkerTemplate.WorkerTemplate.Labels, templates.Child("workerTemplate", "metadata", "labels"))
	if leader := role.Spec.LeaderWorkerTemplate.LeaderTemplate; leader != nil {
		check(leader.Labels, templates.Child("leaderTemplate", "metadata", "labels"))
	}
	return errs
}

// Validate the physical sum rather than the ignored parent target. The schema
// forbids replicas for External children, so they use one until resolved.
func validationReplicasForRole(role disaggv1.DisaggregatedRoleSpec) *int32 {
	if len(role.SubRoles) == 0 {
		return role.Spec.Replicas
	}
	var total int64
	for _, child := range role.SubRoles {
		total += int64(ptr.Deref(child.Replicas, 1))
	}
	return ptr.To(int32(min(total, int64(math.MaxInt32))))
}

// validateGeneratedNames checks the length of generated LWS names and their
// derived names. The generated name format is:
//
//	<dsName>-<sliceIndex>-<revision 8 chars>-<roleName>
//
// A new External role or sub-role reserves room for a group index as long as a
// hash group key, since its replicas are not known at admission. An existing one
// that keeps a smaller budget gets a warning with the group count its names allow.
func (w *DisaggregatedSetWebhook) validateGeneratedNames(obj *disaggv1.DisaggregatedSet, oldRoles map[string]*disaggv1.DisaggregatedRoleSpec) (admission.Warnings, field.ErrorList) {
	var allErrs field.ErrorList
	var warnings admission.Warnings
	// Worst-case slice index string length: slices can be 1-100 → index 0-99 → up to 2 digits.
	slices := int32(1)
	if obj.Spec.Slices != nil {
		slices = *obj.Spec.Slices
	}
	maxSliceIndex := slices - 1
	sliceDigits := len(strconv.Itoa(int(maxSliceIndex)))

	const (
		dns1035MaxLen                     = 63
		revisionLen                       = 8  // hex characters in the revision hash
		separators                        = 3  // three "-" between dsName, slice, revision, roleName
		statefulSetRevisionLabelSuffixLen = 11 // len("-<10-char-hash>")
	)

	rolesPath := field.NewPath("spec", "roles")
	for i, role := range obj.Spec.Roles {
		lwsNameLen := len(obj.Name) + separators + sliceDigits + revisionLen + len(role.Name)

		groupIndexDigits := 1
		if replicas := validationReplicasForRole(role); replicas != nil && *replicas > 0 {
			groupIndexDigits = len(strconv.Itoa(int(*replicas - 1)))
		}
		needsBudget := needsExternalIndexBudget(&role, oldRoles[role.Name])
		if needsBudget {
			groupIndexDigits = max(groupIndexDigits, webhooks.HashDNSPrefixLength)
		}

		// The worker StatefulSet pods get a label "controller-revision-hash" with value:
		// <lwsName>-<groupIndex>-<hash>
		// Which translates to: lwsNameLen + 1 (dash) + groupIndexDigits + statefulSetRevisionLabelSuffixLen
		maxSuffixLen := 1 + groupIndexDigits + statefulSetRevisionLabelSuffixLen
		if role.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash {
			// Hash roles derive names from the leader host name instead.
			maxSuffixLen = webhooks.HashNameSuffixLen(&role.Spec)
		}

		maxNameLen := lwsNameLen + maxSuffixLen

		if maxNameLen > dns1035MaxLen {
			combinedLimit := dns1035MaxLen - separators - sliceDigits - revisionLen - maxSuffixLen
			msg := fmt.Sprintf(
				"the generated names (%d chars) would exceed the DNS-1035 limit of %d characters (accounting for StatefulSet revision hash labels); "+
					"reduce the DisaggregatedSet name and/or role name (combined limit: %d characters)",
				maxNameLen, dns1035MaxLen, combinedLimit,
			)
			if needsBudget {
				msg += fmt.Sprintf("; scaling.mode External reserves %d characters for the group index", groupIndexDigits)
			}
			allErrs = append(allErrs, field.Invalid(rolesPath.Index(i).Child("name"), role.Name, msg))
			continue
		}

		// Names within the limit leave room for at least one digit, so digits >= 1.
		if !needsBudget && role.Spec.GroupIdentity != leaderworkerset.GroupIdentityHash && len(externalLeaves(&role)) > 0 {
			if digits := dns1035MaxLen - lwsNameLen - 1 - statefulSetRevisionLabelSuffixLen; digits < webhooks.HashDNSPrefixLength {
				warnings = append(warnings, fmt.Sprintf(
					"role %q: scaling.mode External with these names supports at most %d groups; Pods of further groups cannot be created. Shorten the DisaggregatedSet or role name",
					role.Name, int(math.Pow10(digits))))
			}
		}
	}
	return warnings, allErrs
}

// validatePlacement validates the DisaggregatedSet PlacementPolicy. A non-None policy
// needs a topology key, and conflicts with any LWS exclusive placement on a role, set
// by the exclusive-topology annotations or by the role's spec.placementPolicy, on any
// topology key. The slice affinity and the group or subgroup affinity are both
// required terms: once the first group of a slice is placed, kube-scheduler cannot
// place later groups so that both hold, and the slice is split across domains.
func (w *DisaggregatedSetWebhook) validatePlacement(obj, oldObj *disaggv1.DisaggregatedSet) field.ErrorList {
	var allErrs field.ErrorList

	policy := obj.Spec.PlacementPolicy
	if policy == nil || policy.Type == disaggv1.PlacementNone || policy.Type == "" {
		return allErrs
	}
	policyPath := field.NewPath("spec", "placementPolicy")

	if policy.Topology == "" {
		allErrs = append(allErrs, field.Required(policyPath.Child("topology"),
			"topology is required when type is not None"))
		return allErrs
	}
	if oldObj == nil || oldObj.Spec.PlacementPolicy == nil || policy.Topology != oldObj.Spec.PlacementPolicy.Topology {
		for _, msg := range utilvalidation.IsQualifiedName(policy.Topology) {
			allErrs = append(allErrs, field.Invalid(policyPath.Child("topology"), policy.Topology, msg))
		}
	}

	rolesPath := field.NewPath("spec", "roles")
	for i, role := range obj.Spec.Roles {
		if key, found := roleExclusiveTopologyAnnotation(role); found {
			allErrs = append(allErrs, field.Forbidden(
				rolesPath.Index(i),
				fmt.Sprintf("the %q annotation must not be combined with a non-None spec.placementPolicy.type (%s)",
					key, policy.Type)))
		}
		if path, found := rolePlacementPolicy(role, rolesPath.Index(i)); found {
			allErrs = append(allErrs, field.Forbidden(path,
				fmt.Sprintf("exclusive placement must not be combined with a non-None spec.placementPolicy.type (%s)", policy.Type)))
		}
	}

	return allErrs
}

// rolePlacementPolicy returns the path of the first exclusive placement in a role's
// spec.placementPolicy, at the group or subgroup level, for either exclusive type.
func rolePlacementPolicy(role disaggv1.DisaggregatedRoleSpec, rolePath *field.Path) (*field.Path, bool) {
	policy := role.Spec.PlacementPolicy
	if policy == nil {
		return nil, false
	}
	policyPath := rolePath.Child("spec", "placementPolicy")
	if utils.IsExclusivePlacement(policy.Type) {
		return policyPath.Child("type"), true
	}
	if policy.SubGroup != nil && utils.IsExclusivePlacement(policy.SubGroup.Type) {
		return policyPath.Child("subGroup", "type"), true
	}
	return nil, false
}

// exclusiveTopologyAnnotationKeys are the LWS annotations that make the LWS pod
// webhook inject its own exclusive-placement affinity, at the group and subgroup
// level respectively. Either one conflicts with a DisaggregatedSet placement policy.
var exclusiveTopologyAnnotationKeys = []string{
	leaderworkerset.ExclusiveKeyAnnotationKey,
	leaderworkerset.SubGroupExclusiveKeyAnnotationKey,
}

// roleExclusiveTopologyAnnotation returns the first LWS exclusive-topology annotation
// (group or subgroup level) a role carries anywhere it takes effect: the LWS metadata,
// or the leader/worker pod templates (the LWS pod webhook reads these from the pod, so
// a template-level annotation would enable LWS exclusive placement too).
func roleExclusiveTopologyAnnotation(role disaggv1.DisaggregatedRoleSpec) (string, bool) {
	template := role.Spec.LeaderWorkerTemplate
	sources := []map[string]string{role.ObjectMeta.Annotations, template.WorkerTemplate.Annotations}
	if template.LeaderTemplate != nil {
		sources = append(sources, template.LeaderTemplate.Annotations)
	}
	for _, key := range exclusiveTopologyAnnotationKeys {
		for _, annotations := range sources {
			if _, ok := annotations[key]; ok {
				return key, true
			}
		}
	}
	return "", false
}

// validateRoleRolloutStrategy validates the RolloutStrategy fields for a role.
// DisaggregatedSet handles rolling updates differently from LWS and does not support:
// - RolloutStrategy.Type other than RollingUpdate (or empty, which defaults to RollingUpdate)
// - RolloutStrategy.RollingUpdateConfiguration.Partition
func (w *DisaggregatedSetWebhook) validateRoleRolloutStrategy(role disaggv1.DisaggregatedRoleSpec, rolePath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	rolloutPath := rolePath.Child("spec", "rolloutStrategy")

	// Validate Type - must be empty or RollingUpdate
	if role.Spec.RolloutStrategy.Type != "" && role.Spec.RolloutStrategy.Type != leaderworkerset.RollingUpdateStrategyType {
		allErrs = append(allErrs, field.NotSupported(
			rolloutPath.Child("type"),
			role.Spec.RolloutStrategy.Type,
			[]string{string(leaderworkerset.RollingUpdateStrategyType), ""},
		))
	}

	if role.Spec.RolloutStrategy.RollingUpdateConfiguration != nil {
		rucPath := rolloutPath.Child("rollingUpdateConfiguration")
		ruc := role.Spec.RolloutStrategy.RollingUpdateConfiguration

		// Validate Partition - must not be set (DisaggregatedSet manages rollouts across roles)
		if ruc.Partition != nil && *ruc.Partition != 0 {
			allErrs = append(allErrs, field.Forbidden(
				rucPath.Child("partition"),
				"partition is not supported by DisaggregatedSet; rolling updates are managed across roles by the DisaggregatedSet controller",
			))
		}

		replicas := ptr.Deref(validationReplicasForRole(role), 0)
		allErrs = append(allErrs, webhooks.ValidateRollingUpdateBudget(ruc, replicas, rucPath)...)
	}

	return allErrs
}

func validateSubRoleRolloutStrategy(role *disaggv1.DisaggregatedRoleSpec, child *disaggv1.DisaggregatedSubRoleSpec, path *field.Path) field.ErrorList {
	if child.MaxSurge == nil && child.MaxUnavailable == nil {
		// Preserve inherited budgets, including the existing runtime fallback
		// when both resolved budgets are zero for a small child.
		return nil
	}
	config := disaggregatedsetutils.SubRoleRolloutConfig(role, child)
	if child.Scaling != nil && child.Scaling.Mode == disaggv1.RoleScalingExternal {
		return webhooks.ValidateUnknownTargetRollingUpdateBudget(&config, path)
	}
	return webhooks.ValidateRollingUpdateBudget(&config, ptr.Deref(child.Replicas, 1), path)
}
