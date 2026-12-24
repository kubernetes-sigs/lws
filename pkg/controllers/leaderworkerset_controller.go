/*
Copyright 2023.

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
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/util/sets"
	appsapplyv1 "k8s.io/client-go/applyconfigurations/apps/v1"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	metaapplyv1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/computedomain"
	"sigs.k8s.io/lws/pkg/features"
	"sigs.k8s.io/lws/pkg/metrics"
	"sigs.k8s.io/lws/pkg/schedulerprovider"
	"sigs.k8s.io/lws/pkg/utils"
	controllerutils "sigs.k8s.io/lws/pkg/utils/controller"
	disaggregatedsetutils "sigs.k8s.io/lws/pkg/utils/disaggregatedset"
	podutils "sigs.k8s.io/lws/pkg/utils/pod"
	revisionutils "sigs.k8s.io/lws/pkg/utils/revision"
	statefulsetutils "sigs.k8s.io/lws/pkg/utils/statefulset"
)

// LeaderWorkerSetReconciler reconciles a LeaderWorkerSet object
type LeaderWorkerSetReconciler struct {
	client.Client
	Scheme            *runtime.Scheme
	Record            events.EventRecorder
	SchedulerProvider schedulerprovider.SchedulerProvider

	revisionEqualityCache *lru.Cache
	pendingDeletes        pendingLeaderDeletes
	// apiReader reads leader pods from the API server, bypassing the informer
	// cache, for the takeover observation barrier. Nil disables the barrier.
	apiReader client.Reader
}

var (
	apiGVStr = leaderworkerset.GroupVersion.String()
)

const (
	lwsOwnerKey  = ".metadata.controller"
	fieldManager = "lws"

	// rolloutBaselineAnnotationKey records the non-surge replica baseline of an
	// active rolling update so concurrent or subsequent scale-ups do not consume
	// the maxUnavailable budget of existing groups.
	rolloutBaselineAnnotationKey = "leaderworkerset.sigs.k8s.io/rollout-baseline-replicas"

	pendingDeleteRequeueDelay = 100 * time.Millisecond
)

const (
	// FailedCreate Event reason used when a resource creation fails.
	// The event uses the error(s) as the reason.
	FailedCreate      = "FailedCreate"
	GroupsProgressing = "GroupsProgressing"
	GroupsUpdating    = "GroupsUpdating"
	CreatingRevision  = "CreatingRevision"
	FailedUpdate      = "FailedUpdate"
	// Group replacement event reasons, emitted by the pod controller when a
	// gated hash-identity leader is held back or admitted for scheduling.
	GroupReplacementDeferred = "GroupReplacementDeferred"
	GroupReplacementAdmitted = "GroupReplacementAdmitted"
	// GroupUnschedulable reports a group with a member the scheduler could not
	// place, for example a gang waiting for capacity.
	GroupUnschedulable = "GroupUnschedulable"

	// GroupRestartBackoff indicates that group recreation is delayed by restart backoff.
	GroupRestartBackoff = "GroupRestartBackoff"

	// RolloutStalled is the Progressing=False reason for a rolling update that
	// cannot take another step: every group is Ready or has exhausted its restart
	// budget, and maxSurge and maxUnavailable allow no further change.
	// DisaggregatedSet reports a stalled rollout with the same reason.
	RolloutStalled = "RolloutStalled"

	// GroupFrozen indicates that group recreation was skipped because the group
	// is frozen for inspection.
	GroupFrozen = "GroupFrozen"

	// InvalidTemplate is the condition reason recorded when the API server
	// permanently rejects the rendered workload template, so retries can never
	// succeed without a spec change.
	InvalidTemplate = "InvalidTemplate"

	// UnexpectedPodGroupOwner indicates that PodGroup ownership prevents reconciliation.
	UnexpectedPodGroupOwner = "UnexpectedPodGroupOwner"

	// UnexpectedComputeDomainOwner indicates that ComputeDomain ownership prevents reconciliation.
	UnexpectedComputeDomainOwner = "UnexpectedComputeDomainOwner"

	// Event actions
	Create = "Create"
	Update = "Update"
	Delete = "Delete"
)

// maxRevisionEqualityCacheEntries is the cache size for semantic revision equality results.
const maxRevisionEqualityCacheEntries = 10_000

func NewLeaderWorkerSetReconciler(client client.Client, scheme *runtime.Scheme, record events.EventRecorder, providers ...schedulerprovider.SchedulerProvider) *LeaderWorkerSetReconciler {
	var provider schedulerprovider.SchedulerProvider
	if len(providers) > 0 {
		provider = providers[0]
	}
	return &LeaderWorkerSetReconciler{
		Client:                client,
		Scheme:                scheme,
		Record:                record,
		SchedulerProvider:     provider,
		revisionEqualityCache: lru.New(maxRevisionEqualityCacheEntries),
	}
}

//+kubebuilder:rbac:groups="",resources=events,verbs=create;watch;update;patch;get;list
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch;get;list
//+kubebuilder:rbac:groups=leaderworkerset.x-k8s.io,resources=leaderworkersets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=leaderworkerset.x-k8s.io,resources=leaderworkersets/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=leaderworkerset.x-k8s.io,resources=leaderworkersets/finalizers,verbs=update
//+kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=statefulsets/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=apps,resources=statefulsets/finalizers,verbs=update
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=deployments/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=controllerrevisions/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=apps,resources=controllerrevisions/finalizers,verbs=update
//+kubebuilder:rbac:groups=scheduling.k8s.io,resources=workloads;podgroups,verbs=get;list;watch;create;update;patch;delete

func (r *LeaderWorkerSetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Get leaderworkerset object
	lws := &leaderworkerset.LeaderWorkerSet{}
	if err := r.Get(ctx, types.NamespacedName{Name: req.Name, Namespace: req.Namespace}, lws); err != nil {
		if apierrors.IsNotFound(err) {
			r.pendingDeletes.forgetParent(req.NamespacedName)
			// The LeaderWorkerSet is gone: drop its metric series. A pod
			// controller increment from a lagging cache can still recreate one
			// afterwards; that series stays until the manager restarts.
			metrics.ClearLeaderWorkerSet(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	metrics.InitLeaderWorkerSet(lws.Namespace, lws.Name)

	if lws.DeletionTimestamp != nil {
		r.pendingDeletes.forgetParent(req.NamespacedName)
		if lws.Spec.PodTerminationPolicy == leaderworkerset.ParallelPodTerminationPolicy {
			if err := r.deleteWorkerStatefulSets(ctx, lws); err != nil {
				return ctrl.Result{}, err
			}
		}
		if features.Enabled(features.AutoComputeDomain) {
			if err := computedomain.CleanupLWSComputeDomains(ctx, r.Client, lws); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	log := ctrl.LoggerFrom(ctx).WithValues("leaderworkerset", klog.KObj(lws))
	ctx = ctrl.LoggerInto(ctx, log)

	if lws.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash {
		r.pendingDeletes.forgetParent(req.NamespacedName)
		return r.reconcileHash(ctx, lws)
	}

	leaderSts, err := r.getLeaderStatefulSet(ctx, lws)
	if err != nil {
		log.Error(err, "Fetching leader statefulset")
		return ctrl.Result{}, err
	}

	if leaderSts != nil && leaderSts.DeletionTimestamp != nil {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Handles two cases:
	// Case 1: Upgrading the LWS controller from a version that doesn't support controller revision
	// Case 2: Creating the controller revision for a newly created LWS object
	revisionKey := ""
	if leaderSts != nil {
		// Uses the hash in the leader sts to avoid detecting update in the case where LWS controller is upgraded from a version where
		// the revisionKey was used to detect update instead of controller revision.
		revisionKey = revisionutils.GetRevisionKey(leaderSts)
	}
	revision, err := r.getOrCreateRevision(ctx, revisionKey, lws)
	if err != nil {
		log.Error(err, "Creating controller revision")
		return ctrl.Result{}, err
	}
	if leaderSts != nil {
		revision, err = r.recordPlacementInRevision(ctx, lws, revision, leaderSts.Spec.Template.Annotations)
		if err != nil {
			log.Error(err, "Recording placement in controller revision")
			return ctrl.Result{}, err
		}
	}

	var updatedRevision *appsv1.ControllerRevision
	var restoredTemplate *leaderworkerset.LeaderWorkerTemplate
	if leaderSts != nil {
		updatedRevision, restoredTemplate, err = r.getUpdatedRevision(ctx, lws, revision)
		if err != nil {
			log.Error(err, "Validating if LWS has been updated")
			return ctrl.Result{}, err
		}
	}
	lwsUpdated := updatedRevision != nil
	if lwsUpdated {
		revision, err = r.createUpdatedRevision(ctx, lws, updatedRevision)
		if err != nil {
			log.Error(err, "Creating revision for updated LWS")
			return ctrl.Result{}, err
		}
	}

	targetRevisionKey := revisionutils.GetRevisionKey(revision)
	plan, err := r.planRollingUpdate(ctx, lws, leaderSts, targetRevisionKey, lwsUpdated)
	if err != nil {
		log.Error(err, "Rolling partition error")
		return ctrl.Result{}, err
	}
	partition, replicas := plan.partition, plan.replicas
	if err := r.pruneScaledDownGroupRestartCounts(ctx, lws, replicas); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.reconcileWorkloadScheduling(ctx, lws, replicas, targetRevisionKey); err != nil {
		var scaleDown func() error
		var updateStatus func() (bool, error)
		if leaderSts != nil {
			// replicas is the target of the rollout, which includes the surge
			// replicas, so a scheduling error during a rollout keeps them.
			scaleDown = func() error { return r.scaleDownLeaderStatefulSet(ctx, leaderSts, replicas, partition) }
			updateStatus = func() (bool, error) { return r.updateStatus(ctx, lws, targetRevisionKey, plan.stalled) }
		}
		return r.handleWorkloadSchedulingError(ctx, err, scaleDown, updateStatus)
	}

	// With a dedicated leader template the leader apply below never sees the
	// worker template. Probe it BEFORE the leader apply stamps the new
	// revision onto the leader StatefulSet: once stamped, the StatefulSet
	// starts recreating leader pods with the broken revision, and the next
	// reconcile's gate (leaderSts == nil || lwsUpdated) reads false — the probe
	// would be skipped and a healthy-looking Progressing=True would overwrite
	// InvalidTemplate. Only for new or updated revisions, so steady-state
	// reconciles add no API calls.
	if needsWorkerTemplateProbe(lws) && (leaderSts == nil || lwsUpdated) {
		if err := r.dryRunWorkerTemplate(ctx, lws, targetRevisionKey); err != nil {
			r.Record.Eventf(lws, nil, corev1.EventTypeWarning, FailedCreate, Create, "Failed to validate worker statefulset template for %s: %v", lws.Name, err)
			if apierrors.IsInvalid(err) {
				r.recordInvalidTemplate(ctx, lws, err)
			}
			return ctrl.Result{}, err
		}
	}

	leaderLws := withRevisionPodTemplates(lws, restoredTemplate)

	if err := r.applyLeaderStatefulSet(ctx, leaderLws, partition, replicas, plan.baseline, targetRevisionKey); err != nil {
		if leaderSts == nil {
			r.Record.Eventf(lws, nil, corev1.EventTypeWarning, FailedCreate, Create, "Failed to create leader statefulset %s: %v", lws.Name, err)
		} else {
			r.Record.Eventf(lws, nil, corev1.EventTypeWarning, FailedUpdate, Update, "Failed to update leader statefulset %s: %v", lws.Name, err)
		}
		if apierrors.IsInvalid(err) {
			r.recordInvalidTemplate(ctx, lws, err)
		}
		return ctrl.Result{}, err
	}

	var requeueDelete bool
	if leaderSts == nil {
		// An event is logged to track sts creation.
		r.Record.Eventf(lws, revision, corev1.EventTypeNormal, GroupsProgressing, Create, "Created leader statefulset %s", lws.Name)
	} else if !lwsUpdated && partition < statefulSetPartition(leaderSts) {
		// An event is logged to track update progress.
		oldPartition := statefulSetPartition(leaderSts)
		var updateMsg string
		if oldPartition-1 == partition {
			updateMsg = fmt.Sprintf("Updating replica %d", partition)
		} else {
			updateMsg = fmt.Sprintf("Updating replicas %d to %d (inclusive)", partition, oldPartition-1)
		}
		// Pass leaderSts as the related object: client-go/tools/events keys
		// EventSeries without Note, so an immutable ControllerRevision collapses
		// consecutive partition drops whenever lws.ResourceVersion is unchanged.
		// leaderSts.ResourceVersion advances on every partition drop.
		r.Record.Eventf(lws, leaderSts, corev1.EventTypeNormal, GroupsUpdating, Update, "%s", updateMsg)
	} else if !lwsUpdated && plan.baseline != nil {
		var err error
		requeueDelete, err = r.deleteStaleOrdinalLeaders(ctx, lws, leaderSts, targetRevisionKey, partition, replicas, plan.floor)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.reconcileHeadlessServices(ctx, lws); err != nil {
		log.Error(err, "Creating headless service.")
		r.Record.Eventf(lws, nil, corev1.EventTypeWarning, FailedCreate, Create, "Failed to create headless service for error: %v", err)
		return ctrl.Result{}, err
	}

	updateDone, err := r.updateStatus(ctx, lws, revisionutils.GetRevisionKey(revision), plan.stalled)
	if err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	if updateDone {
		if err := revisionutils.TruncateRevisions(ctx, r.Client, lws, revisionutils.GetRevisionKey(revision)); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.cleanupObsoleteGroupRestartCounts(ctx, lws, revisionutils.GetRevisionKey(revision)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if features.Enabled(features.AutoComputeDomain) {
		if err := computedomain.CleanupLWSComputeDomains(ctx, r.Client, lws); err != nil {
			return ctrl.Result{}, err
		}
	}
	log.V(2).Info("Leader Reconcile completed.")
	if plan.requeue || r.pendingDeletes.hasUncertain(client.ObjectKeyFromObject(lws)) {
		return ctrl.Result{RequeueAfter: pendingDeleteRequeueDelay}, nil
	}
	if requeueDelete {
		return ctrl.Result{Requeue: true}, nil
	}
	return ctrl.Result{}, nil
}

func (r *LeaderWorkerSetReconciler) pruneScaledDownGroupRestartCounts(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, activeReplicas int32) error {
	if lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey] == "" && lws.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey] == "" {
		return nil
	}
	return mutateGroupRestartCounts(ctx, r.Client, client.ObjectKeyFromObject(lws), func(latest *leaderworkerset.LeaderWorkerSet, counts map[string]int32, _ map[string]string) (bool, error) {
		changed := false
		// activeReplicas includes temporary MaxSurge ordinals. Do not discard
		// their counters while those groups are still part of the StatefulSet.
		replicaLimit := max(int64(activeReplicas), int64(*latest.Spec.Replicas))
		for key := range counts {
			separator := strings.LastIndexByte(key, '/')
			if separator < 0 {
				return false, fmt.Errorf("invalid group restart count key %q", key)
			}
			groupIndex, err := strconv.ParseInt(key[separator+1:], 10, 32)
			if err != nil {
				return false, fmt.Errorf("invalid group restart count key %q: %w", key, err)
			}
			if groupIndex >= replicaLimit {
				delete(counts, key)
				changed = true
			}
		}
		return changed, nil
	})
}

func (r *LeaderWorkerSetReconciler) cleanupObsoleteGroupRestartCounts(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, revisionKey string) error {
	return mutateGroupRestartCounts(ctx, r.Client, client.ObjectKeyFromObject(lws), func(_ *leaderworkerset.LeaderWorkerSet, counts map[string]int32, _ map[string]string) (bool, error) {
		changed := false
		for key := range counts {
			separator := strings.LastIndexByte(key, '/')
			if separator < 0 {
				return false, fmt.Errorf("invalid group restart count key %q", key)
			}
			if key[:separator] != revisionKey {
				delete(counts, key)
				changed = true
			}
		}
		return changed, nil
	})
}

func (r *LeaderWorkerSetReconciler) reconcileHeadlessServices(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet) error {
	if lws.Spec.NetworkConfig == nil || *lws.Spec.NetworkConfig.SubdomainPolicy == leaderworkerset.SubdomainShared {
		if err := controllerutils.CreateHeadlessServiceIfNotExists(ctx, r.Client, r.Scheme, lws, lws.Name, map[string]string{leaderworkerset.SetNameLabelKey: lws.Name}, lws); err != nil {
			return err
		}
	}
	return nil
}

// reconcileWorkloadScheduling creates the workload-aware scheduling
// prerequisites of an opted-in LeaderWorkerSet and records the outcome on the
// WorkloadSchedulingCreated condition. Both group identity modes run it before
// the leader workload is applied, so no member pod is created before its
// Workload and, for the levels the controller can enumerate, its PodGroups.
func (r *LeaderWorkerSetReconciler) reconcileWorkloadScheduling(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, replicas int32, revisionKey string) error {
	if lws.Spec.Scheduling == nil {
		return nil
	}
	if r.SchedulerProvider == nil {
		return r.failWorkloadScheduling(ctx, lws, schedulerprovider.ReasonUnsupportedProviderCapability,
			schedulerprovider.NewReconcileError(schedulerprovider.ReasonUnsupportedProviderCapability,
				fmt.Errorf("spec.scheduling requires a configured scheduler provider")))
	}
	if err := r.SchedulerProvider.ReconcileScheduling(ctx, lws, replicas, revisionKey); err != nil {
		return r.failWorkloadScheduling(ctx, lws, schedulerprovider.ReconcileErrorReason(err), err)
	}
	uid, generation, resourceVersion := lws.UID, lws.Generation, lws.ResourceVersion
	if err := r.updateWorkloadSchedulingCondition(ctx, lws, metav1.ConditionTrue, "SchedulingPrerequisitesCreated", "scheduling prerequisites created"); err != nil {
		if !apierrors.IsConflict(err) {
			return err
		}
		return r.refreshAfterSchedulingConditionConflict(ctx, lws, uid, generation, resourceVersion, err)
	}
	return nil
}

// errLeaderWorkerSetChanged is returned by reconcileWorkloadScheduling when the
// LeaderWorkerSet changed after the reconcile read it and the spec cannot be
// verified as unchanged. The rest of the reconcile must not act on the stale
// object, since it could, for example, create pods at an old replica count.
var errLeaderWorkerSetChanged = errors.New("LeaderWorkerSet changed during reconcile")

// refreshAfterSchedulingConditionConflict handles a conflict on the
// WorkloadSchedulingCreated=True write, which means the LWS changed since it
// was read as uid at generation and resourceVersion, possibly its spec. The LWS
// is read again: when the read observes the change and it is the same object
// at the same generation, lws is replaced by the latest object, which the rest
// of the reconcile uses, and the condition write is retried once. Otherwise,
// including when the retry conflicts again, errLeaderWorkerSetChanged is
// returned.
func (r *LeaderWorkerSetReconciler) refreshAfterSchedulingConditionConflict(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, uid types.UID, generation int64, resourceVersion string, conflictErr error) error {
	log := ctrl.LoggerFrom(ctx)
	latest := &leaderworkerset.LeaderWorkerSet{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(lws), latest); err != nil {
		return errors.Join(conflictErr, err)
	}
	// An unchanged resource version means the cache has not observed the
	// change yet, so the spec cannot be verified. A different UID means the
	// LWS was recreated, so the prerequisites belong to the old object.
	if latest.UID != uid || latest.Generation != generation || latest.ResourceVersion == resourceVersion {
		log.V(2).Info("Stopping the reconcile after a WorkloadSchedulingCreated condition conflict", "error", conflictErr)
		return errLeaderWorkerSetChanged
	}
	// The scheduling prerequisites were created for this generation.
	*lws = *latest
	if err := r.updateWorkloadSchedulingCondition(ctx, lws, metav1.ConditionTrue, "SchedulingPrerequisitesCreated", "scheduling prerequisites created"); err != nil {
		if !apierrors.IsConflict(err) {
			return err
		}
		// The LWS changed again, possibly its spec, since it was read.
		log.V(2).Info("Stopping the reconcile after a repeated WorkloadSchedulingCreated condition conflict", "error", err)
		return errLeaderWorkerSetChanged
	}
	return nil
}

func (r *LeaderWorkerSetReconciler) failWorkloadScheduling(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, reason string, reconcileErr error) error {
	if r.Record != nil {
		r.Record.Eventf(lws, nil, corev1.EventTypeWarning, reason, "Reconcile", "%s", reconcileErr.Error())
	}
	statusErr := r.updateWorkloadSchedulingCondition(ctx, lws, metav1.ConditionFalse, reason, reconcileErr.Error())
	return errors.Join(reconcileErr, statusErr)
}

func (r *LeaderWorkerSetReconciler) updateWorkloadSchedulingCondition(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, status metav1.ConditionStatus, reason, message string) error {
	changed := apimeta.SetStatusCondition(&lws.Status.Conditions, metav1.Condition{
		Type:               string(leaderworkerset.LeaderWorkerSetWorkloadSchedulingCreated),
		Status:             status,
		ObservedGeneration: lws.Generation,
		Reason:             reason,
		Message:            message,
	})
	if !changed {
		return nil
	}
	if err := r.Status().Update(ctx, lws); err != nil {
		return fmt.Errorf("update WorkloadSchedulingCreated condition: %w", err)
	}
	return nil
}

// handleWorkloadSchedulingError handles an error of reconcileWorkloadScheduling.
// Scale-up and rollouts stay blocked, since new leader pods need the scheduling
// prerequisites, whether the error is retryable or not. Scale-down and status
// updates need none of them, so they still run: scaleDown and updateStatus are
// nil when the leader workload does not exist yet. The error is returned so
// the reconcile is retried. errLeaderWorkerSetChanged instead stops the
// reconcile without acting on the stale object, and requeues it.
func (r *LeaderWorkerSetReconciler) handleWorkloadSchedulingError(
	ctx context.Context,
	err error,
	scaleDown func() error,
	updateStatus func() (bool, error),
) (ctrl.Result, error) {
	if errors.Is(err, errLeaderWorkerSetChanged) {
		// The watch event of the spec change triggers another reconcile.
		return ctrl.Result{Requeue: true}, nil
	}
	ctrl.LoggerFrom(ctx).Error(err, "Reconciling workload-aware scheduling prerequisites")
	if scaleDown != nil {
		if scaleErr := scaleDown(); scaleErr != nil {
			return ctrl.Result{}, errors.Join(err, scaleErr)
		}
	}
	if updateStatus != nil {
		if _, statusErr := updateStatus(); statusErr != nil && !apierrors.IsConflict(statusErr) {
			return ctrl.Result{}, errors.Join(err, statusErr)
		}
	}
	return ctrl.Result{}, err
}

func (r *LeaderWorkerSetReconciler) scaleDownLeaderStatefulSet(ctx context.Context, leaderSts *appsv1.StatefulSet, desiredReplicas, partition int32) error {
	if leaderSts.Spec.Replicas == nil || desiredReplicas >= *leaderSts.Spec.Replicas {
		return nil
	}
	leaderSts.Spec.Replicas = ptr.To(desiredReplicas)
	if leaderSts.Spec.UpdateStrategy.RollingUpdate != nil &&
		partition > ptr.Deref(leaderSts.Spec.UpdateStrategy.RollingUpdate.Partition, 0) {
		leaderSts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(partition)
	}
	return r.Update(ctx, leaderSts)
}

// SetupWithManager sets up the controller with the Manager.
func (r *LeaderWorkerSetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.apiReader == nil {
		r.apiReader = mgr.GetAPIReader()
	}
	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&leaderworkerset.LeaderWorkerSet{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Watches(&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(enqueueLWSRequests),
			// Reconcile status when an exhausted group appears or is removed. Ignore
			// unrelated kubelet status updates on healthy leader pods. Member pod
			// deletions trigger reconciliation so obsolete PodGroups can be cleaned up.
			builder.WithPredicates(r.podWatchPredicate())).
		Watches(&appsv1.StatefulSet{},
			handler.EnqueueRequestsFromMapFunc(enqueueLWSRequests))
	// Avoid starting informers for APIs that do not exist on pre-1.37 clusters.
	// Upstream Workload resources are watched only when that provider is active.
	if _, ok := r.SchedulerProvider.(*schedulerprovider.KubernetesProvider); ok {
		ctrlBuilder = ctrlBuilder.
			Owns(&schedulingv1beta1.Workload{}).
			Owns(&schedulingv1beta1.PodGroup{})
	}
	if features.Enabled(features.AutoComputeDomain) {
		ctrlBuilder = ctrlBuilder.
			Watches(&computedomain.ComputeDomain{},
				handler.EnqueueRequestsFromMapFunc(computedomain.MapComputeDomainToOwner(leaderworkerset.SetNameLabelKey)),
				builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			Watches(&corev1.Pod{}, handler.Funcs{
				DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					computedomain.EnqueueOwnerForDeletedPod(ctx, r.Client, leaderworkerset.SetNameLabelKey, e.Object, q)
				},
			})
	}
	return ctrlBuilder.Complete(r)
}

func (r *LeaderWorkerSetReconciler) podWatchPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			if e.Object == nil || e.Object.GetLabels()[leaderworkerset.SetNameLabelKey] == "" {
				return false
			}
			if e.Object.GetLabels()[leaderworkerset.WorkerIndexLabelKey] == "0" {
				return true
			}
			return e.Object.GetAnnotations()[leaderworkerset.GroupIdentityAnnotationKey] != string(leaderworkerset.GroupIdentityHash) &&
				e.Object.GetLabels()[leaderworkerset.WorkerIndexLabelKey] != ""
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			if e.Object == nil {
				return false
			}
			if e.Object.GetLabels()[leaderworkerset.WorkerIndexLabelKey] == "0" {
				return true
			}
			if _, ok := r.SchedulerProvider.(*schedulerprovider.KubernetesProvider); !ok {
				return false
			}
			pod, ok := e.Object.(*corev1.Pod)
			return (ok && pod.Spec.SchedulingGroup != nil && pod.Spec.SchedulingGroup.PodGroupName != nil) ||
				e.Object.GetAnnotations()[schedulerprovider.WorkloadSchedulingAnnotationKey] != ""
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectNew == nil || e.ObjectOld == nil {
				return false
			}
			oldPod, oldOK := e.ObjectOld.(*corev1.Pod)
			newPod, newOK := e.ObjectNew.(*corev1.Pod)
			if !oldOK || !newOK || newPod.Labels[leaderworkerset.SetNameLabelKey] == "" {
				return false
			}
			// Ordinal rollout pacing credits whole groups and stops crediting
			// terminating members immediately, so wake on readiness or termination
			// transitions of leader and worker pods without waking on routine
			// kubelet status updates.
			if newPod.Annotations[leaderworkerset.GroupIdentityAnnotationKey] != string(leaderworkerset.GroupIdentityHash) {
				if (oldPod.DeletionTimestamp == nil) != (newPod.DeletionTimestamp == nil) ||
					podutils.PodRunningAndReady(*oldPod) != podutils.PodRunningAndReady(*newPod) {
					return true
				}
			}
			if newPod.Labels[leaderworkerset.WorkerIndexLabelKey] != "0" {
				return false
			}
			// Only leader pods get this far. The Progressing reason reports
			// unschedulable leaders, and a scheduling result changes no StatefulSet
			// status that would otherwise requeue the LWS.
			if podutils.PodUnschedulable(*oldPod) != podutils.PodUnschedulable(*newPod) {
				return true
			}
			return oldPod.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] !=
				newPod.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey]
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
	}
}

func enqueueLWSRequests(ctx context.Context, a client.Object) []reconcile.Request {
	name := a.GetLabels()[leaderworkerset.SetNameLabelKey]
	if name == "" {
		return nil
	}
	return []reconcile.Request{
		{NamespacedName: types.NamespacedName{
			Name:      name,
			Namespace: a.GetNamespace(),
		}},
	}
}

// ConfigureCacheOptions scopes lazy controller-runtime informers to LWS-managed
// objects so on-demand cache reads (such as ReplicaSet during parallel Hash LWS
// deletion) do not list or watch unrelated cluster-wide workloads.
func ConfigureCacheOptions(opts *ctrlcache.Options) error {
	selector, err := labels.Parse(leaderworkerset.SetNameLabelKey)
	if err != nil {
		return err
	}
	if opts.ByObject == nil {
		opts.ByObject = make(map[client.Object]ctrlcache.ByObject)
	}
	opts.ByObject[&appsv1.ReplicaSet{}] = ctrlcache.ByObject{Label: selector}
	return nil
}

func SetupIndexes(indexer client.FieldIndexer) error {
	if err := indexer.IndexField(context.Background(), &corev1.Pod{}, workerPodGroupIndex, indexWorkerPodGroup); err != nil {
		return err
	}
	return indexer.IndexField(context.Background(), &appsv1.StatefulSet{}, lwsOwnerKey, func(rawObj client.Object) []string {
		// grab the statefulSet object, extract the owner...
		statefulSet := rawObj.(*appsv1.StatefulSet)
		owner := metav1.GetControllerOf(statefulSet)
		if owner == nil {
			return nil
		}
		// ...make sure it's a LeaderWorkerSet...
		if owner.APIVersion != apiGVStr || owner.Kind != "LeaderWorkerSet" {
			return nil
		}
		// ...and if so, return it
		return []string{owner.Name}
	})
}

type rollingUpdatePlan struct {
	partition int32
	replicas  int32
	// baseline is non-nil while an Ordinal rolling update is active and is
	// recorded on the leader StatefulSet via rolloutBaselineAnnotationKey.
	baseline *int32
	floor    int32
	requeue  bool
	// stalled explains an active rollout that this plan holds in place and
	// that nothing but a spec change or an intervention can move again.
	stalled string
}

func parseNonNegativeInt32(raw string) (int32, error) {
	val, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, err
	}
	if val < 0 {
		return 0, fmt.Errorf("negative value %d", val)
	}
	return int32(val), nil
}

// resolveRolloutBaseline returns the non-surge replica baseline for an active
// Ordinal rolling update. Once recorded in rolloutBaselineAnnotationKey, the
// baseline is preserved across scale-ups and superseding template updates (and
// clamped down if spec.replicas shrinks below it) until the rollout completes
// (see rolloutBaselineActive).
func resolveRolloutBaseline(sts *appsv1.StatefulSet, lwsReplicas int32) (int32, error) {
	if raw := sts.Annotations[rolloutBaselineAnnotationKey]; raw != "" {
		if baseline, err := parseNonNegativeInt32(raw); err == nil {
			return min(baseline, lwsReplicas), nil
		}
	}
	return currentRolloutBaseline(sts, lwsReplicas)
}

// currentRolloutBaseline returns the baseline for a rollout that starts from the
// StatefulSet's current size, ignoring any recorded baseline.
func currentRolloutBaseline(sts *appsv1.StatefulSet, lwsReplicas int32) (int32, error) {
	rawOriginal := sts.Annotations[leaderworkerset.ReplicasAnnotationKey]
	originalLwsReplicas, err := parseNonNegativeInt32(rawOriginal)
	if err != nil {
		return 0, fmt.Errorf("invalid %s annotation %q: %w", leaderworkerset.ReplicasAnnotationKey, rawOriginal, err)
	}
	stsReplicas := ptr.Deref(sts.Spec.Replicas, 0)
	return min(originalLwsReplicas, min(stsReplicas, lwsReplicas)), nil
}

// raiseBaselineToReady raises the baseline that a superseding revision inherits
// to the number of whole-group Ready groups, capped at lwsReplicas. The floor of
// the new rollout is the availability it starts from. Pending additions do not
// count. Additions that became Ready during the superseded rollout do, so the
// new revision (or a rollback) cannot disrupt them all at once.
func raiseBaselineToReady(baseline int32, states []replicaState, lwsReplicas int32) int32 {
	return min(lwsReplicas, max(baseline, countReadyStates(states)))
}

func rollingUpdateConfigOrDefault(lws *leaderworkerset.LeaderWorkerSet) *leaderworkerset.RollingUpdateConfiguration {
	if cfg := lws.Spec.RolloutStrategy.RollingUpdateConfiguration; cfg != nil {
		if cfg.Partition != nil {
			return cfg
		}
		copyCfg := *cfg
		copyCfg.Partition = ptr.To[int32](0)
		return &copyCfg
	}
	return &leaderworkerset.RollingUpdateConfiguration{
		MaxUnavailable: intstr.FromInt32(1),
		MaxSurge:       intstr.FromInt32(0),
		Partition:      ptr.To[int32](0),
	}
}

func desiredRollingUpdatePartition(lws *leaderworkerset.LeaderWorkerSet) int32 {
	if lws.Spec.RolloutStrategy.RollingUpdateConfiguration == nil {
		return 0
	}
	return ptr.Deref(lws.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition, 0)
}

func statefulSetPartition(sts *appsv1.StatefulSet) int32 {
	if sts.Spec.UpdateStrategy.RollingUpdate == nil {
		return 0
	}
	return ptr.Deref(sts.Spec.UpdateStrategy.RollingUpdate.Partition, 0)
}

// scaleRollingUpdateBudget resolves maxSurge (rounded up) and maxUnavailable
// (rounded down) against replicas, without the zero-budget fallback.
func scaleRollingUpdateBudget(config *leaderworkerset.RollingUpdateConfiguration, replicas int) (maxSurge, maxUnavailable int, err error) {
	if config == nil {
		return 0, 1, nil
	}
	maxSurge, err = intstr.GetScaledValueFromIntOrPercent(&config.MaxSurge, replicas, true)
	if err != nil {
		return 0, 0, err
	}
	maxUnavailable, err = intstr.GetScaledValueFromIntOrPercent(&config.MaxUnavailable, replicas, false)
	if err != nil {
		return 0, 0, err
	}
	return maxSurge, maxUnavailable, nil
}

// resolveRollingUpdateBudget is scaleRollingUpdateBudget with the Deployment
// fallback: when both budgets resolve to 0 for a nonzero replica count, e.g.
// maxUnavailable=20% with maxSurge=0 below 5 replicas, maxUnavailable is raised
// to 1 so the rollout can still make progress.
func resolveRollingUpdateBudget(config *leaderworkerset.RollingUpdateConfiguration, replicas int) (maxSurge, maxUnavailable int, err error) {
	maxSurge, maxUnavailable, err = scaleRollingUpdateBudget(config, replicas)
	if err != nil {
		return 0, 0, err
	}
	if replicas > 0 && maxSurge == 0 && maxUnavailable == 0 {
		maxUnavailable = 1
	}
	return maxSurge, maxUnavailable, nil
}

// rolloutFloor returns the number of Ready groups that controller-authorized
// disruption keeps during a rollout: max(0, min(baseline, lwsReplicas) -
// maxUnavailable). A percentage maxUnavailable resolves against the baseline
// here, not against desired spec.replicas, so a scale-up during the rollout
// does not widen the disruption of the existing groups. The zero-budget
// fallback applies only when both budgets are 0 at lwsReplicas (e.g. after a
// scale-down below the rounding threshold), so a scale-up does not disrupt the
// baseline while additions are still Pending.
func rolloutFloor(lws *leaderworkerset.LeaderWorkerSet, baseline, lwsReplicas int32) (int32, error) {
	effectiveBaseline := min(baseline, lwsReplicas)
	config := rollingUpdateConfigOrDefault(lws)
	maxUnavailable, err := intstr.GetScaledValueFromIntOrPercent(&config.MaxUnavailable, int(effectiveBaseline), false)
	if err != nil {
		return 0, err
	}
	desiredSurge, desiredUnavailable, err := scaleRollingUpdateBudget(config, int(lwsReplicas))
	if err != nil {
		return 0, err
	}
	if lwsReplicas > 0 && desiredSurge == 0 && desiredUnavailable == 0 {
		maxUnavailable = max(maxUnavailable, 1)
	}
	return utils.NonZeroValue(effectiveBaseline - int32(min(maxUnavailable, int(effectiveBaseline)))), nil
}

// supersedingRolloutBaseline returns the baseline for a new template revision.
// A recorded baseline belongs to the rollout of the StatefulSet's current
// revision. The new revision inherits it only while that rollout is still in
// progress, raised to the groups that are Ready now (see raiseBaselineToReady).
// Once every desired group runs the current revision, the recorded baseline is
// stale (the clearing pass has not run yet) and is ignored.
func (r *LeaderWorkerSetReconciler) supersedingRolloutBaseline(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, sts *appsv1.StatefulSet, userPartition int32) (int32, error) {
	lwsReplicas := *lws.Spec.Replicas
	if sts.Annotations[rolloutBaselineAnnotationKey] == "" || sts.Spec.UpdateStrategy.RollingUpdate == nil || sts.Spec.UpdateStrategy.RollingUpdate.Partition == nil {
		return resolveRolloutBaseline(sts, lwsReplicas)
	}
	previousReplicas, err := parseNonNegativeInt32(sts.Annotations[leaderworkerset.ReplicasAnnotationKey])
	if err != nil {
		return resolveRolloutBaseline(sts, lwsReplicas)
	}
	// Check the previous revision with its own group size. The StatefulSet
	// template still carries it, and it can differ from the spec.
	previousSize := ptr.Deref(lws.Spec.LeaderWorkerTemplate.Size, 1)
	if size, err := parseNonNegativeInt32(sts.Spec.Template.Annotations[leaderworkerset.SizeAnnotationKey]); err == nil && size > 0 {
		previousSize = size
	}
	states, _, _, err := r.readReplicaStatesAndLeaders(ctx, lws, sts, ptr.Deref(sts.Spec.Replicas, 0), revisionutils.GetRevisionKey(sts), previousSize, false)
	if err != nil {
		return 0, err
	}
	if rolloutBaselineActive(states, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, userPartition, previousReplicas) {
		baseline, err := resolveRolloutBaseline(sts, lwsReplicas)
		if err != nil {
			return 0, err
		}
		return raiseBaselineToReady(baseline, states, lwsReplicas), nil
	}
	return currentRolloutBaseline(sts, lwsReplicas)
}

// planRollingUpdate paces Ordinal rolling updates against the pre-rollout
// non-surge availability floor max(0, min(baseline, spec.replicas) - maxUnavailable)
// (see rolloutFloor) so Pending scale-up additions do not consume existing
// groups' disruption budget, while Ready additions or surge groups can offset
// replacements.
func (r *LeaderWorkerSetReconciler) planRollingUpdate(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, sts *appsv1.StatefulSet, revisionKey string, leaderWorkerSetUpdated bool) (plan rollingUpdatePlan, err error) {
	log := ctrl.LoggerFrom(ctx).WithValues("leaderworkerset", klog.KObj(lws))
	ctx = ctrl.LoggerInto(ctx, log)
	lwsReplicas := *lws.Spec.Replicas
	userPartition := desiredRollingUpdatePartition(lws)

	// readyGroups and updatedReadyGroups are filled by the cases that read
	// replica states and logged with the plan, so a rollout that the floor
	// holds in place leaves a trace of why.
	var readyGroups, updatedReadyGroups int32
	defer func() {
		plan.partition = max(plan.partition, userPartition)
		if err != nil || plan.baseline == nil {
			return
		}
		var currentPartition any
		if sts != nil && sts.Spec.UpdateStrategy.RollingUpdate != nil && sts.Spec.UpdateStrategy.RollingUpdate.Partition != nil {
			currentPartition = *sts.Spec.UpdateStrategy.RollingUpdate.Partition
		}
		log.V(2).Info("Planned Ordinal rolling update step",
			"baseline", *plan.baseline,
			"floor", plan.floor,
			"currentPartition", currentPartition,
			"nextPartition", plan.partition,
			"targetReplicas", plan.replicas,
			"readyGroups", readyGroups,
			"updatedReadyGroups", updatedReadyGroups,
			"requeue", plan.requeue)
	}()

	// Case 1: Initial StatefulSet creation creates all groups on the current revision.
	if sts == nil {
		return rollingUpdatePlan{partition: userPartition, replicas: lwsReplicas}, nil
	}

	stsReplicas := *sts.Spec.Replicas
	maxSurge, maxUnavailable, err := resolveRollingUpdateBudget(lws.Spec.RolloutStrategy.RollingUpdateConfiguration, int(lwsReplicas))
	if err != nil {
		return rollingUpdatePlan{}, err
	}
	if maxSurge > int(lwsReplicas) {
		maxSurge = int(lwsReplicas)
	}
	burstReplicas := lwsReplicas + int32(maxSurge)

	recordSurgeDeletionEvent := func(finalReplicas int32) {
		if finalReplicas == stsReplicas-1 {
			r.Record.Eventf(lws, nil, corev1.EventTypeNormal, GroupsProgressing, Delete, "deleting surge replica %s-%d", lws.Name, finalReplicas)
		} else if finalReplicas < stsReplicas {
			r.Record.Eventf(lws, nil, corev1.EventTypeNormal, GroupsProgressing, Delete, "deleting surge replicas from %s-%d to %s-%d", lws.Name, finalReplicas, lws.Name, stsReplicas-1)
		}
	}

	// Case 2: New or superseding template revision. Publish the new template and
	// record the pre-rollout baseline before stepping partition down on the
	// subsequent StatefulSet reconciliation.
	if leaderWorkerSetUpdated {
		baseline, err := r.supersedingRolloutBaseline(ctx, lws, sts, userPartition)
		if err != nil {
			return rollingUpdatePlan{}, err
		}
		floor, err := rolloutFloor(lws, baseline, lwsReplicas)
		if err != nil {
			return rollingUpdatePlan{}, err
		}
		if stsReplicas < lwsReplicas {
			return rollingUpdatePlan{
				partition: min(lwsReplicas, stsReplicas),
				replicas:  lwsReplicas,
				baseline:  ptr.To(baseline),
				floor:     floor,
			}, nil
		}
		targetReplicas := calculateRollingUpdateReplicas(lwsReplicas, int32(maxSurge), int32(maxUnavailable), lwsReplicas)
		var requeue bool
		if targetReplicas < stsReplicas && floor > 0 {
			states, _, hasUncertain, err := r.getReplicaStatesAndLeaders(ctx, lws, sts, stsReplicas, revisionKey)
			if err != nil {
				return rollingUpdatePlan{}, err
			}
			readyGroups, updatedReadyGroups = countReadyStates(states), countUpdatedReadyStates(states)
			if hasUncertain {
				targetReplicas = stsReplicas
				requeue = true
			} else {
				targetReplicas = preserveFloorDuringSurgeTrim(states, targetReplicas, stsReplicas, floor)
			}
		}
		recordSurgeDeletionEvent(targetReplicas)
		return rollingUpdatePlan{
			partition: min(targetReplicas, stsReplicas),
			replicas:  targetReplicas,
			baseline:  ptr.To(baseline),
			floor:     floor,
			requeue:   requeue,
		}, nil
	}

	partition := statefulSetPartition(sts)
	hasRolloutBaseline := sts.Annotations[rolloutBaselineAnnotationKey] != ""
	stsObserved := sts.Status.ObservedGeneration == 0 || sts.Status.ObservedGeneration >= sts.Generation
	var (
		states       []replicaState
		hasUncertain bool
		statesRead   bool
	)
	readStates := func() error {
		if statesRead {
			return nil
		}
		var err error
		states, _, hasUncertain, err = r.getReplicaStatesAndLeaders(ctx, lws, sts, stsReplicas, revisionKey)
		if err != nil {
			return err
		}
		statesRead = true
		readyGroups, updatedReadyGroups = countReadyStates(states), countUpdatedReadyStates(states)
		return nil
	}
	if hasRolloutBaseline && partition <= userPartition && stsObserved && stsReplicas != lwsReplicas {
		if prevReplicas, err := parseNonNegativeInt32(sts.Annotations[leaderworkerset.ReplicasAnnotationKey]); err == nil {
			if err := readStates(); err != nil {
				return rollingUpdatePlan{}, err
			}
			// On scale-up, no ordinals are retired, so a rollout whose [0, prevReplicas)
			// groups all run revisionKey can clear its baseline immediately. On
			// scale-down, keep the baseline unless [0, prevReplicas) are also Ready so
			// preserveFloorDuringSurgeTrim still protects the floor while groups start.
			convergedForScale := allUpdatedAndReadyFrom(states, 0, prevReplicas) ||
				(stsReplicas < lwsReplicas && !rolloutBaselineActive(states, partition, userPartition, prevReplicas))
			if !hasUncertain && convergedForScale {
				hasRolloutBaseline = false
			}
		}
	}
	// DisaggregatedSet approves child reductions using availability across revisions.
	// Do not invent native surge for its replica-only updates. The previous desired
	// count distinguishes a new scale request from existing native rollout surplus.
	dsScale := disaggregatedsetutils.IsOwnedByDisaggregatedSet(lws) &&
		sts.Annotations[leaderworkerset.ReplicasAnnotationKey] == strconv.Itoa(int(stsReplicas))
	rollingUpdateCompleted := !hasRolloutBaseline && partition <= userPartition && (stsReplicas == lwsReplicas || dsScale)
	// Case 3: Steady state or pure scale without an active rolling update.
	if rollingUpdateCompleted {
		return rollingUpdatePlan{partition: userPartition, replicas: lwsReplicas}, nil
	}
	if stsReplicas < lwsReplicas {
		if !hasRolloutBaseline && partition <= userPartition {
			return rollingUpdatePlan{partition: userPartition, replicas: lwsReplicas}, nil
		}
		baseline, err := resolveRolloutBaseline(sts, lwsReplicas)
		if err != nil {
			return rollingUpdatePlan{}, err
		}
		floor, err := rolloutFloor(lws, baseline, lwsReplicas)
		if err != nil {
			return rollingUpdatePlan{}, err
		}
		return rollingUpdatePlan{
			partition: partition,
			replicas:  lwsReplicas,
			baseline:  ptr.To(baseline),
			floor:     floor,
		}, nil
	}

	originalLwsReplicas, err := parseNonNegativeInt32(sts.Annotations[leaderworkerset.ReplicasAnnotationKey])
	if err != nil {
		return rollingUpdatePlan{}, err
	}
	baseline, err := resolveRolloutBaseline(sts, lwsReplicas)
	if err != nil {
		return rollingUpdatePlan{}, err
	}
	floor, err := rolloutFloor(lws, baseline, lwsReplicas)
	if err != nil {
		return rollingUpdatePlan{}, err
	}
	// A rollout is active when a baseline is recorded or the partition is above
	// the user partition. Replica states cannot tell this: a group with no
	// leader pod or no worker StatefulSet is not updated, but it is not on an
	// older revision. Without an active rollout, Cases 4 and 5 apply no floor
	// guard and record no baseline, so a plain scale-down retires the excess
	// ordinals as requested.
	rolloutActive := hasRolloutBaseline || partition > userPartition
	activeBaseline := func() *int32 {
		if rolloutActive {
			return ptr.To(baseline)
		}
		return nil
	}

	// Case 4: Desired replicas shrank during an active rolling update. Apply the
	// replica reduction first (even if StatefulSet status has not yet observed
	// the previous generation) so condemned ordinals are retired and
	// ReplicasAnnotationKey stays synchronized before advancing partition.
	if lwsReplicas < originalLwsReplicas {
		if err := readStates(); err != nil {
			return rollingUpdatePlan{}, err
		}
		lwsUnreadyReplicas := calculateLWSUnreadyReplicas(states, lwsReplicas, rolloutActive)
		targetReplicas := calculateRollingUpdateReplicas(lwsReplicas, int32(maxSurge), int32(maxUnavailable), lwsUnreadyReplicas)
		// The floor is a rollout guarantee. A plain scale-down with no active
		// rollout retires excess ordinals as requested, even while some of the
		// remaining groups are unready.
		nextPartition := min(partition, max(burstReplicas, targetReplicas))
		if hasUncertain {
			targetReplicas = max(targetReplicas, stsReplicas)
			nextPartition = min(partition, max(burstReplicas, targetReplicas))
		} else if rolloutActive {
			targetReplicas = preserveFloorDuringSurgeTrim(states, targetReplicas, stsReplicas, floor)
			activeStates := states[:min(len(states), int(targetReplicas))]
			nextPartition = max(min(partition, max(burstReplicas, targetReplicas)),
				protectFloorPartition(activeStates, floor, userPartition))
		}
		recordSurgeDeletionEvent(targetReplicas)
		return rollingUpdatePlan{
			// Keep Ready ordinals retained above the burst limit, and any older
			// Ready ordinals now needed for the floor, below the partition.
			partition: nextPartition,
			replicas:  targetReplicas,
			baseline:  activeBaseline(),
			floor:     floor,
			requeue:   hasUncertain,
		}, nil
	}

	// Wait for the StatefulSet controller to observe a published template/replica
	// update before advancing partition against its status. Unit/envtest suites
	// without a StatefulSet controller leave ObservedGeneration at 0.
	if !stsObserved {
		return rollingUpdatePlan{
			partition: partition,
			replicas:  stsReplicas,
			baseline:  activeBaseline(),
			floor:     floor,
		}, nil
	}

	if err := readStates(); err != nil {
		return rollingUpdatePlan{}, err
	}
	if hasUncertain {
		return rollingUpdatePlan{
			partition: partition,
			replicas:  stsReplicas,
			baseline:  activeBaseline(),
			floor:     floor,
			requeue:   true,
		}, nil
	}
	// A recorded baseline alone does not mean surge is still needed: once the
	// partition reached the user partition and the groups at or above it are
	// updated, surging for Degraded groups would add an ordinal on this pass
	// and retire it on the next, after the baseline is cleared.
	surgeActive := rolloutActive && (stsReplicas > lwsReplicas || rolloutBaselineActive(states, partition, userPartition, lwsReplicas))
	lwsUnreadyReplicas := calculateLWSUnreadyReplicas(states, lwsReplicas, surgeActive)

	// Case 5: Advance partition as far as the availability floor allows.
	rawTarget := calculateRollingUpdateReplicas(lwsReplicas, int32(maxSurge), int32(maxUnavailable), lwsUnreadyReplicas)
	targetReplicas := rawTarget
	// Surplus ordinals of a completed rollout are retired as computed. The
	// floor guard only delays that while a rollout is active.
	if rolloutActive {
		targetReplicas = preserveFloorDuringSurgeTrim(states, rawTarget, stsReplicas, floor)
	}
	recordSurgeDeletionEvent(targetReplicas)
	activeStates := states[:min(len(states), int(targetReplicas))]
	nextPartition := rollingUpdatePartitionWithFloor(activeStates, floor, min(partition, targetReplicas), userPartition)
	if rolloutActive && targetReplicas < stsReplicas {
		nextPartition = max(nextPartition, protectFloorPartition(activeStates, floor, userPartition))
	}

	var nextBaseline *int32
	if rolloutActive && (rolloutBaselineActive(states, nextPartition, userPartition, lwsReplicas) || targetReplicas > rawTarget) {
		nextBaseline = ptr.To(baseline)
	}
	var stalled string
	if rolloutActive && nextPartition == partition && targetReplicas == stsReplicas {
		settled, staleReady := rolloutSettled(states, partition, statefulSetMaxUnavailable(int32(maxSurge), int32(maxUnavailable), targetReplicas, nextBaseline))
		// At the user partition the rollout is unfinished only while a group at
		// or above it still runs an older revision.
		if settled && (partition > userPartition || staleReady) {
			stalled = fmt.Sprintf("Rolling update cannot progress at partition %d: every group is Ready or has exhausted its restart budget, and no step fits maxSurge and maxUnavailable", partition)
		}
	}
	return rollingUpdatePlan{
		partition: nextPartition,
		replicas:  targetReplicas,
		baseline:  nextBaseline,
		floor:     floor,
		stalled:   stalled,
	}, nil
}

// rolloutSettled reports whether no group of a rollout can still change on
// its own, so a plan that holds it in place would hold it on every later pass
// too. Every group must be Ready or have exhausted its restart budget. A group
// that is starting or terminating can unblock the rollout, and so can a
// degraded group on an older revision at or above the partition, which the
// pod controller tears down. A Ready group at or above the partition that
// still runs an older revision waits for the StatefulSet controller, which
// replaces it only while fewer than stsMaxUnavailable leaders are unavailable.
// staleReady reports whether such a group exists.
func rolloutSettled(states []replicaState, partition, stsMaxUnavailable int32) (settled, staleReady bool) {
	var degraded int32
	for idx, state := range states {
		switch {
		case state.degraded:
			if int32(idx) >= partition && state.staleRevision {
				return false, staleReady
			}
			degraded++
		case !state.ready:
			return false, staleReady
		case int32(idx) >= partition && !state.updated:
			staleReady = true
		}
	}
	return !staleReady || degraded >= stsMaxUnavailable, staleReady
}

func (r *LeaderWorkerSetReconciler) applyLeaderStatefulSet(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, partition, replicas int32, rolloutBaseline *int32, revisionKey string) error {
	log := ctrl.LoggerFrom(ctx)

	leaderStatefulSetApplyConfig, err := constructLeaderStatefulSetApplyConfigurationWithBaseline(lws, partition, replicas, rolloutBaseline, revisionKey)
	if err != nil {
		log.Error(err, "Constructing StatefulSet apply configuration.")
		return err
	}
	if err := setControllerReferenceWithStatefulSet(lws, leaderStatefulSetApplyConfig, r.Scheme); err != nil {
		log.Error(err, "Setting controller reference.")
		return err
	}
	if err := r.serverSideApply(ctx, leaderStatefulSetApplyConfig); err != nil {
		log.Error(err, "Using server side apply to update leader statefulset")
		return err
	}

	return nil
}

// deleteStaleOrdinalLeaders unblocks Ordinal rolling updates on clusters where
// Kubernetes StatefulSetController's descending update loop stops at an unready
// higher ordinal. That is its behavior with MaxUnavailableStatefulSet disabled,
// which is the default in Kubernetes 1.34, in 1.35.4 and later 1.35 patches,
// and in 1.36. The unready ordinal can be a Pending scale-up addition or a
// leader that is being replaced, so this applies to every rolling update.
// Once the leader StatefulSet has observed both the target revision and the
// lowered partition, stale non-terminating leader pods in [partition, replicas)
// that sit below an unready higher ordinal are foreground-deleted with UID and
// ResourceVersion preconditions and tracked in pendingDeletes until observed.
func (r *LeaderWorkerSetReconciler) deleteStaleOrdinalLeaders(
	ctx context.Context,
	lws *leaderworkerset.LeaderWorkerSet,
	leaderSts *appsv1.StatefulSet,
	revisionKey string,
	partition, replicas, floor int32,
) (bool, error) {
	if leaderSts == nil ||
		replicas <= 0 ||
		leaderSts.Status.ObservedGeneration == 0 ||
		leaderSts.Status.ObservedGeneration < leaderSts.Generation ||
		revisionutils.GetRevisionKey(leaderSts) != revisionKey ||
		leaderSts.Spec.Replicas == nil || *leaderSts.Spec.Replicas != replicas ||
		leaderSts.Spec.UpdateStrategy.RollingUpdate == nil ||
		leaderSts.Spec.UpdateStrategy.RollingUpdate.Partition == nil ||
		*leaderSts.Spec.UpdateStrategy.RollingUpdate.Partition != partition {
		return false, nil
	}

	states, leaders, hasUncertain, err := r.getReplicaStatesAndLeaders(ctx, lws, leaderSts, replicas, revisionKey)
	if err != nil {
		return false, err
	}
	if hasUncertain || len(states) == 0 {
		return hasUncertain, nil
	}

	activeLimit := min(len(states), int(replicas))
	survivingReady := countReadyStates(states[:activeLimit])

	highestUnready := int32(-1)
	for idx := replicas - 1; idx > partition; idx-- {
		if int(idx) >= len(states) || !states[idx].ready {
			highestUnready = idx
			break
		}
	}
	if highestUnready <= partition {
		return false, nil
	}

	for ord := highestUnready - 1; ord >= partition; ord-- {
		if int(ord) >= len(leaders) {
			continue
		}
		pod := leaders[ord]
		if pod == nil || pod.DeletionTimestamp != nil || r.pendingDeletes.isPending(client.ObjectKeyFromObject(pod), pod.UID) {
			continue
		}
		if leaderPodAtTargetRevision(pod, leaderSts, revisionKey) {
			continue
		}
		if states[ord].ready {
			if survivingReady <= floor {
				continue
			}
			survivingReady--
		}
		conflict, err := r.pendingDeletes.deleteLeaderPod(ctx, r.Client, lws, pod)
		if err != nil {
			return false, err
		}
		if conflict {
			return true, nil
		}
		r.Record.Eventf(lws, pod, corev1.EventTypeNormal, GroupsUpdating, Delete,
			"Deleted stale leader pod %s to continue the rolling update of group %s past Pending ordinal %d",
			pod.Name, pod.Labels[leaderworkerset.GroupIndexLabelKey], highestUnready)
	}
	return false, nil
}

// serverSideApply applies the configuration with the lws field manager. If there
// are conflicts in the fields owned by the lws controller, lws obtains the
// ownership and force overrides them to the desired values.
func (r *LeaderWorkerSetReconciler) serverSideApply(ctx context.Context, applyConfig runtime.ApplyConfiguration) error {
	return r.Apply(ctx, applyConfig, client.FieldOwner(fieldManager), client.ForceOwnership)
}

// recordInvalidTemplate surfaces a permanent API-server rejection of the
// rendered workload template on the LWS status. An invalid pod template (e.g.
// a container securityContext setting both privileged=true and
// allowPrivilegeEscalation=false) fails every StatefulSet/Deployment apply, so
// the rollout retries forever while the conditions keep reporting
// Progressing=True — neither kubectl nor watching controllers can tell why no
// replicas are coming up. The FailedCreate/FailedUpdate warning events are
// transient; these conditions make the root cause visible in the object
// itself:
//
//   - Progressing=False with reason InvalidTemplate and the API-server
//     message as the detail;
//   - Available=False, because a previously healthy generation must not keep
//     advertising readiness at the rejected generation — the top-level
//     status.observedGeneration is refreshed for the same reason, so
//     generation-aware callers see the rejected update as not ready;
//   - UpdateInProgress=False when a rollout was interrupted by the rejection.
//
// It self-heals: once the template is fixed (or rolled back), the next
// successful reconcile recomputes conditions from replica state, and
// setCondition resets a stale InvalidTemplate reason on Progressing when
// Available becomes True again.
func (r *LeaderWorkerSetReconciler) recordInvalidTemplate(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, applyErr error) {
	log := ctrl.LoggerFrom(ctx)
	updateStatus := lws.Status.ObservedGeneration != lws.Generation
	lws.Status.ObservedGeneration = lws.Generation
	conditions := []metav1.Condition{
		makeFalseCondition(leaderworkerset.LeaderWorkerSetAvailable, lws, InvalidTemplate, "Not all replicas are ready"),
		makeFalseCondition(leaderworkerset.LeaderWorkerSetProgressing, lws, InvalidTemplate, applyErr.Error()),
	}
	if c := apimeta.FindStatusCondition(lws.Status.Conditions, string(leaderworkerset.LeaderWorkerSetUpdateInProgress)); c != nil && c.Status == metav1.ConditionTrue {
		conditions = append(conditions, makeFalseCondition(leaderworkerset.LeaderWorkerSetUpdateInProgress, lws, InvalidTemplate, "No rolling update is in progress"))
	}
	if setConditions(lws, conditions) {
		updateStatus = true
	}
	if !updateStatus {
		return
	}
	if err := r.Status().Update(ctx, lws); err != nil {
		if !apierrors.IsConflict(err) {
			log.Error(err, "Updating LeaderWorkerSet status after invalid template error")
		}
	}
}

// workerTemplateProbeName is the synthetic object name used when dry-run
// validating the worker StatefulSet template; no object with this name is
// ever persisted.
const workerTemplateProbeName = "lws-worker-template-probe"

// needsWorkerTemplateProbe reports whether the leader workload apply leaves
// the worker template unvalidated: with a dedicated leaderTemplate set (or
// under hash identity) applyLeaderStatefulSet/applyLeaderDeployment render only the
// leader template, while PodReconciler submits the workerTemplate separately
// when it creates each group's worker StatefulSet. An invalid workerTemplate
// would pass the leader apply, replace healthy groups with leader pods that
// never get workers, and leave Progressing=True forever.
func needsWorkerTemplateProbe(lws *leaderworkerset.LeaderWorkerSet) bool {
	if ptr.Deref(lws.Spec.LeaderWorkerTemplate.Size, 1) <= 1 {
		return false
	}
	return lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil ||
		lws.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash
}

// dryRunWorkerTemplate validates the worker StatefulSet template with a
// DryRunAll server-side apply of a representative (group 0) worker
// StatefulSet. It runs the same API-server validation a real worker
// StatefulSet create would, persists nothing, and avoids waiting for
// cross-controller status writes from the pod controller. Callers invoke it
// only for new or updated revisions, so steady-state reconciles add zero API
// calls.
func (r *LeaderWorkerSetReconciler) dryRunWorkerTemplate(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, revisionKey string) error {
	probePod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workerTemplateProbeName,
			Namespace: lws.Namespace,
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey:         lws.Name,
				leaderworkerset.GroupIndexLabelKey:      "0",
				leaderworkerset.GroupUniqueHashLabelKey: revisionKey,
				leaderworkerset.RevisionKey:             revisionKey,
			},
		},
		// The worker StatefulSet serviceName always matches the leader's
		// subdomain in every mode and subdomain policy.
		Spec: corev1.PodSpec{Subdomain: lws.Name},
	}
	applyConfig, err := constructWorkerStatefulSetApplyConfiguration(probePod, *lws)
	if err != nil {
		return err
	}
	return r.Apply(ctx, applyConfig, client.FieldOwner(fieldManager), client.ForceOwnership, client.DryRunAll)
}

// updates the condition of the leaderworkerset to either Progressing or Available.
// leaderReplicas is the replica count of the leader StatefulSet, which exceeds
// spec.replicas while a rolling update surges. stalled is the rollout plan's
// explanation of a rolling update that cannot progress, or empty.
func (r *LeaderWorkerSetReconciler) updateConditions(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, revisionKey string, leaderReplicas int, stalled string) (bool, bool, error) {
	log := ctrl.LoggerFrom(ctx)
	podSelector := client.MatchingLabels(map[string]string{
		leaderworkerset.SetNameLabelKey:     lws.Name,
		leaderworkerset.WorkerIndexLabelKey: "0",
	})
	leaderPodList := &corev1.PodList{}
	if err := r.List(ctx, leaderPodList, podSelector, client.InNamespace(lws.Namespace)); err != nil {
		log.Error(err, "Fetching leaderPods")
		return false, false, err
	}

	updateStatus := false
	readyCount, updatedCount := 0, 0
	readyNonDegradedCount, degradedGroupCount, desiredDegradedGroupCount := 0, 0, 0
	unschedulableGroupCount := 0
	partitionedUpdatedNonBurstCount, partitionedCurrentNonBurstCount, partitionedUpdatedAndReadyCount := 0, 0, 0
	defaultSize := ptr.Deref(lws.Spec.LeaderWorkerTemplate.Size, 1)
	lwsPartition := desiredRollingUpdatePartition(lws)

	// Iterate through all leaderPods.
	for _, pod := range leaderPodList.Items {
		index, err := strconv.Atoi(pod.Labels[leaderworkerset.GroupIndexLabelKey])
		if err != nil {
			return false, false, err
		}
		podTerminating := pod.DeletionTimestamp != nil || r.pendingDeletes.isPending(client.ObjectKeyFromObject(&pod), pod.UID)
		// Surge leaders count too: one that cannot be scheduled stalls the rollout.
		if index < leaderReplicas && !podTerminating && podutils.PodUnschedulable(pod) {
			unschedulableGroupCount++
		}
		degraded := pod.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true"
		if degraded {
			// Exhaustion is a leader-Pod state and must remain visible even when
			// the worker StatefulSet was never created or is already gone.
			degradedGroupCount++
			if index < int(*lws.Spec.Replicas) {
				desiredDegradedGroupCount++
			}
		}

		podOnTargetRevision := revisionutils.GetRevisionKey(&pod) == revisionKey
		groupSize := int(defaultSize)
		if !podOnTargetRevision {
			groupSize = podGroupSize(&pod, defaultSize)
		}
		noWorkerSts := groupSize == 1
		var sts appsv1.StatefulSet
		if !noWorkerSts {
			if err := r.Get(ctx, client.ObjectKey{Namespace: lws.Namespace, Name: workerStatefulSetName(&pod)}, &sts); err != nil {
				if client.IgnoreNotFound(err) != nil {
					log.Error(err, "Fetching worker statefulSet")
					return false, false, err
				}
				// The worker StatefulSet is created from the leader's revision,
				// so until it exists the leader alone decides rollout progress.
				// Skipping the group outright would drop an old-revision group
				// from the rollout, e.g. a LeaderReady leader that never became
				// Ready, and end UpdateInProgress while it still runs the old
				// revision.
				if index < int(*lws.Spec.Replicas) && index >= int(lwsPartition) {
					partitionedCurrentNonBurstCount++
					if podOnTargetRevision {
						partitionedUpdatedNonBurstCount++
					}
				}
				continue
			}
		}

		if index < int(*lws.Spec.Replicas) && index >= int(lwsPartition) {
			partitionedCurrentNonBurstCount++
		}

		var ready, updated bool
		if !podTerminating && (noWorkerSts || (sts.DeletionTimestamp == nil && statefulsetutils.StatefulsetReady(sts))) && podutils.PodRunningAndReady(pod) {
			ready = true
			readyCount++
		}
		if (noWorkerSts || revisionutils.GetRevisionKey(&sts) == revisionKey) && revisionutils.GetRevisionKey(&pod) == revisionKey {
			updated = true
			updatedCount++
			if index < int(*lws.Spec.Replicas) && index >= int(lwsPartition) {
				// Bursted replicas do not count when determining if rollingUpdate has been completed.
				partitionedUpdatedNonBurstCount++
			}
		}

		if index < int(*lws.Spec.Replicas) {
			if ready {
				if !degraded {
					readyNonDegradedCount++
				}
			}
			if index >= int(lwsPartition) && ready && updated {
				partitionedUpdatedAndReadyCount++
			}
		}
	}

	if lws.Status.ReadyReplicas != int32(readyCount) {
		lws.Status.ReadyReplicas = int32(readyCount)
		updateStatus = true
	}

	if lws.Status.UpdatedReplicas != int32(updatedCount) {
		lws.Status.UpdatedReplicas = int32(updatedCount)
		updateStatus = true
	}

	var conditions []metav1.Condition
	degraded := degradedGroupCount > 0
	rolloutInProgress := partitionedUpdatedNonBurstCount < partitionedCurrentNonBurstCount
	// A replica whose restart budget is exhausted must not make the LWS
	// Available, even while its Pods are still Ready during termination.
	allReplicasReady := readyNonDegradedCount == int(*lws.Spec.Replicas) && partitionedUpdatedAndReadyCount == partitionedCurrentNonBurstCount
	// A degraded group is terminal only when all other desired groups are ready.
	// A missing or unready non-degraded group can still make progress, even
	// though Degraded remains true for the exhausted group.
	progressing := rolloutInProgress || readyNonDegradedCount+desiredDegradedGroupCount < int(*lws.Spec.Replicas)
	if rolloutInProgress && stalled != "" {
		// The rollout is unfinished, but it does not progress.
		conditions = append(conditions,
			makeFalseCondition(leaderworkerset.LeaderWorkerSetProgressing, lws, RolloutStalled, stalled),
			makeCondition(leaderworkerset.LeaderWorkerSetUpdateInProgress, lws),
		)
	} else if rolloutInProgress {
		// upgradeInProgress is true when the upgrade replicas is smaller than the expected
		// number of total replicas not including the burst replicas
		conditions = append(conditions, makeCondition(leaderworkerset.LeaderWorkerSetUpdateInProgress, lws))
		conditions = append(conditions, makeCondition(leaderworkerset.LeaderWorkerSetProgressing, lws))
	} else if allReplicasReady {
		conditions = append(conditions, makeCondition(leaderworkerset.LeaderWorkerSetAvailable, lws))
	} else if degraded {
		conditions = append(conditions,
			makeFalseCondition(leaderworkerset.LeaderWorkerSetAvailable, lws, "ReplicaRestartBudgetExceeded", "Not all replicas are ready"),
			makeFalseCondition(leaderworkerset.LeaderWorkerSetProgressing, lws, "ReplicaRestartBudgetExceeded", "Automatic recovery is stopped for one or more replicas"),
			makeFalseCondition(leaderworkerset.LeaderWorkerSetUpdateInProgress, lws, "ReplicaRestartBudgetExceeded", "No rolling update is in progress"),
		)
		if progressing {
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

	// updateDone is true when all replicas are updated and ready
	updateDone := (lwsPartition == 0) && partitionedUpdatedAndReadyCount == int(*lws.Spec.Replicas)

	previousConditions := slices.Clone(lws.Status.Conditions)
	updateCondition := setConditions(lws, conditions)
	// if condition changed, record events
	if updateCondition {
		r.recordConditionEvents(lws, previousConditions, conditions, degraded, fmt.Sprintf(", with %d groups ready of total %d groups", readyCount, int(*lws.Spec.Replicas)))
	}
	return updateStatus || updateCondition, updateDone, nil
}

// Updates status and condition of LeaderWorkerSet and returns whether or not an update actually occurred.
// stalled is passed to updateConditions.
func (r *LeaderWorkerSetReconciler) updateStatus(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, revisionKey string, stalled string) (bool, error) {
	updateStatus := false
	log := ctrl.LoggerFrom(ctx)

	// Retrieve the leader StatefulSet.
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, sts); err != nil {
		log.Error(err, "Error retrieving leader StatefulSet")
		return false, err
	}

	// retrieve the current number of replicas -- the number of leaders
	replicas := int(sts.Status.Replicas)
	if lws.Status.Replicas != int32(replicas) {
		lws.Status.Replicas = int32(replicas)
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

	// check if an update is needed
	updateConditions, updateDone, err := r.updateConditions(ctx, lws, revisionKey, int(ptr.Deref(sts.Spec.Replicas, 1)), stalled)
	if err != nil {
		return false, err
	}

	if updateStatus || updateConditions {
		if err := r.Status().Update(ctx, lws); err != nil {
			if !apierrors.IsConflict(err) {
				log.Error(err, "Updating LeaderWorkerSet status and/or condition.")
			}
			return false, err
		}
	}
	return updateDone, nil
}

// ensureHPAPodSelector sets the leader pod selector on the status once. Returns
// true when the status changed.
func ensureHPAPodSelector(lws *leaderworkerset.LeaderWorkerSet) (bool, error) {
	if lws.Status.HPAPodSelector != "" {
		return false, nil
	}
	labelSelector := &metav1.LabelSelector{
		MatchLabels: map[string]string{
			leaderworkerset.SetNameLabelKey:     lws.Name,
			leaderworkerset.WorkerIndexLabelKey: "0", // select leaders
		},
	}
	selector, err := metav1.LabelSelectorAsSelector(labelSelector)
	if err != nil {
		return false, err
	}
	lws.Status.HPAPodSelector = selector.String()
	return true, nil
}

type replicaState struct {
	// ready indicates whether both the leader pod and its worker statefulset (if any) are ready.
	ready bool
	// updated indicates whether both the leader pod and its worker statefulset (if any) are updated to the latest revision.
	updated bool
	// degraded indicates that the group exhausted its restart budget. It is
	// never ready, and stays that way until someone intervenes.
	degraded bool
	// staleRevision marks a degraded group whose leader runs an older revision.
	// The pod controller tears it down once the partition reaches it.
	staleRevision bool
}

func podGroupSize(pod *corev1.Pod, defaultSize int32) int {
	if raw := pod.Annotations[leaderworkerset.SizeAnnotationKey]; raw != "" {
		if size, err := strconv.Atoi(raw); err == nil && size > 0 {
			return size
		}
	}
	return int(defaultSize)
}

func isControlledByUID(obj metav1.Object, ownerUID types.UID) bool {
	if ownerUID == "" {
		return true
	}
	controller := metav1.GetControllerOf(obj)
	return controller != nil && controller.UID == ownerUID
}

func leaderPodAtTargetRevision(pod *corev1.Pod, sts *appsv1.StatefulSet, revisionKey string) bool {
	if revisionutils.GetRevisionKey(pod) != revisionKey {
		return false
	}
	if sts != nil && sts.Status.UpdateRevision != "" && pod.Labels[appsv1.ControllerRevisionHashLabelKey] != "" {
		return pod.Labels[appsv1.ControllerRevisionHashLabelKey] == sts.Status.UpdateRevision
	}
	return true
}

func (r *LeaderWorkerSetReconciler) getReplicaStatesAndLeaders(
	ctx context.Context,
	lws *leaderworkerset.LeaderWorkerSet,
	leaderSts *appsv1.StatefulSet,
	stsReplicas int32,
	revisionKey string,
) ([]replicaState, []*corev1.Pod, bool, error) {
	return r.readReplicaStatesAndLeaders(ctx, lws, leaderSts, stsReplicas, revisionKey, ptr.Deref(lws.Spec.LeaderWorkerTemplate.Size, 1), true)
}

// readReplicaStatesAndLeaders computes replica states from the informer cache.
// revisionSize is the group size of revisionKey. Groups at revisionKey are
// checked with it, and older groups with the size stamped on their leader pod.
// When replay is false, uncertain pending deletes are reported but not
// replayed, so the read issues no DELETE requests.
func (r *LeaderWorkerSetReconciler) readReplicaStatesAndLeaders(
	ctx context.Context,
	lws *leaderworkerset.LeaderWorkerSet,
	leaderSts *appsv1.StatefulSet,
	stsReplicas int32,
	revisionKey string,
	revisionSize int32,
	replay bool,
) ([]replicaState, []*corev1.Pod, bool, error) {
	parentKey := client.ObjectKeyFromObject(lws)
	if stsReplicas <= 0 && !r.pendingDeletes.hasEntriesFor(parentKey) {
		return nil, nil, false, nil
	}

	// Every pod of the LWS is listed so that an unready or terminating worker
	// withdraws its group's readiness before the worker StatefulSet status
	// catches up. This runs on every rollout pass, so read straight from the
	// informer cache without deep copies. Nothing downstream mutates these
	// objects: the states are derived values, and the returned leader pods are
	// only used for name, UID, and ResourceVersion in conditional Deletes.
	var podList corev1.PodList
	if err := r.List(ctx, &podList, client.InNamespace(lws.Namespace), client.MatchingLabels{
		leaderworkerset.SetNameLabelKey: lws.Name,
	}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, nil, false, err
	}

	if err := r.observeLeadersSinceTakeover(ctx, lws, podList.Items); err != nil {
		return nil, nil, false, err
	}
	pendingUIDs, hasUncertain, err := r.pendingDeletes.observeAndResolve(ctx, r.Client, lws, podList.Items, replay)
	if err != nil {
		return nil, nil, hasUncertain, err
	}
	if stsReplicas <= 0 {
		return make([]replicaState, 0), nil, hasUncertain, nil
	}

	states := make([]replicaState, stsReplicas)
	var leaderStsUID types.UID
	if leaderSts != nil {
		leaderStsUID = leaderSts.UID
	}
	leaders := make([]*corev1.Pod, stsReplicas)
	workersByGroup := make([][]*corev1.Pod, stsReplicas)
	for i := range podList.Items {
		pod := &podList.Items[i]
		ord, err := strconv.Atoi(pod.Labels[leaderworkerset.GroupIndexLabelKey])
		if err != nil || ord < 0 || int32(ord) >= stsReplicas {
			continue
		}
		if pod.Labels[leaderworkerset.WorkerIndexLabelKey] == "0" {
			if pod.Name == fmt.Sprintf("%s-%d", lws.Name, ord) && isControlledByUID(pod, leaderStsUID) {
				leaders[ord] = pod
			}
			continue
		}
		if pod.Labels[leaderworkerset.WorkerIndexLabelKey] != "" {
			workersByGroup[ord] = append(workersByGroup[ord], pod)
		}
	}

	var stsList appsv1.StatefulSetList
	if err := r.List(ctx, &stsList, client.InNamespace(lws.Namespace), client.MatchingLabels{
		leaderworkerset.SetNameLabelKey: lws.Name,
	}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, nil, hasUncertain, err
	}
	workerStsByGroup := make([]*appsv1.StatefulSet, stsReplicas)
	for i := range stsList.Items {
		sts := &stsList.Items[i]
		ord, err := strconv.Atoi(sts.Labels[leaderworkerset.GroupIndexLabelKey])
		if err != nil || ord < 0 || int32(ord) >= stsReplicas {
			continue
		}
		if sts.Name == fmt.Sprintf("%s-%d", lws.Name, ord) {
			workerStsByGroup[ord] = sts
		}
	}

	for idx := int32(0); idx < stsReplicas; idx++ {
		leaderPod := leaders[idx]
		if leaderPod == nil {
			continue
		}
		// An exhausted group is unready until it is recovered, and keeps its
		// terminated leader under the cleanup finalizer, so it is recorded as
		// Degraded before the terminating and worker checks. The retained leader
		// still shows the group's revision, so a finished rollout does not wait
		// for it.
		if leaderPod.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
			states[idx] = replicaState{
				degraded:      true,
				updated:       leaderPodAtTargetRevision(leaderPod, leaderSts, revisionKey),
				staleRevision: revisionutils.GetRevisionKey(leaderPod) != revisionKey,
			}
			continue
		}
		if leaderPod.DeletionTimestamp != nil {
			continue
		}
		if _, pending := pendingUIDs[leaderPod.UID]; pending {
			continue
		}
		leaderUpdated := leaderPodAtTargetRevision(leaderPod, leaderSts, revisionKey)
		groupSize := int(revisionSize)
		if !leaderUpdated {
			groupSize = podGroupSize(leaderPod, revisionSize)
		}
		leaderReady := podutils.PodRunningAndReady(*leaderPod)

		if groupSize == 1 {
			states[idx] = replicaState{
				ready:   leaderReady,
				updated: leaderUpdated,
			}
			continue
		}

		workerSts := workerStsByGroup[idx]
		if workerSts == nil || !isControlledByUID(workerSts, leaderPod.UID) {
			continue
		}

		workersUpdated := revisionutils.GetRevisionKey(workerSts) == revisionKey
		workersReady := workerSts.DeletionTimestamp == nil &&
			workerSts.Spec.Replicas != nil &&
			int(*workerSts.Spec.Replicas) == groupSize-1 &&
			(workerSts.Status.ObservedGeneration == 0 || workerSts.Status.ObservedGeneration >= workerSts.Generation) &&
			statefulsetutils.StatefulsetReady(*workerSts)

		if workersReady || workersUpdated {
			ownedWorkerPods := filterOwnedWorkerPods(workersByGroup[idx], workerSts)
			// Real clusters (and tests that create worker pods or populate
			// StatefulSet controller status) validate individual worker pods so
			// terminating or unready workers withdraw readiness immediately.
			if len(ownedWorkerPods) > 0 || (workerSts.Status.ObservedGeneration > 0 && workerSts.Status.UpdateRevision != "" && workerSts.UID != "") {
				nominatedName := fmt.Sprintf("%s-%d", lws.Name, idx)
				podReady, podUpdated := checkWorkerPods(ownedWorkerPods, workerSts, nominatedName, groupSize, revisionKey)
				workersReady = workersReady && podReady
				workersUpdated = workersUpdated && podUpdated
			}
		}

		states[idx] = replicaState{
			ready:   leaderReady && workersReady,
			updated: leaderUpdated && workersUpdated,
		}
	}

	return states, leaders, hasUncertain, nil
}

// pendingLeaderDelete tracks a conditional leader-pod DELETE issued by
// deleteStaleOrdinalLeaders until the Pod informer observes its outcome, so
// subsequent reconciles (including rollbacks or superseding updates) never
// credit a deleted or in-flight leader pod as Ready capacity.
type pendingLeaderDelete struct {
	owner           types.UID
	parent          client.ObjectKey
	uid             types.UID
	resourceVersion string
	// uncertain is true when Delete returned an ambiguous transport/timeout
	// error whose outcome on the API server has not yet been observed.
	uncertain    bool
	replayNeeded bool
}

type pendingLeaderDeletes struct {
	mu      sync.Mutex
	deletes map[client.ObjectKey]pendingLeaderDelete
	// observed records, per LeaderWorkerSet key, the live LIST of leader pods
	// that the takeover observation barrier read in this process.
	observed map[client.ObjectKey]*takeoverSnapshot
}

// takeoverSnapshot is the live LIST of leader pods that the takeover barrier
// read for one LeaderWorkerSet.
type takeoverSnapshot struct {
	owner types.UID
	// resourceVersion is the ResourceVersion of the LIST.
	resourceVersion string
	// live holds the UIDs of the leader pods that were live and not terminating.
	live sets.Set[types.UID]
}

func newTakeoverSnapshot(owner types.UID, livePods *corev1.PodList) *takeoverSnapshot {
	live := sets.New[types.UID]()
	for i := range livePods.Items {
		if livePods.Items[i].DeletionTimestamp == nil {
			live.Insert(livePods.Items[i].UID)
		}
	}
	return &takeoverSnapshot{owner: owner, resourceVersion: livePods.ResourceVersion, live: live}
}

// supersedes reports whether the LIST shows that a cached leader pod is gone,
// replaced, or terminating. Every pod that the cache held when the barrier ran
// is older than the LIST. A pod that the cache shows later is judged only if
// its ResourceVersion is not newer than the LIST: the informer can still
// deliver a leader pod that was created and deleted before the LIST.
func (s *takeoverSnapshot) supersedes(pod *corev1.Pod, cachedBeforeList bool) bool {
	if !cachedBeforeList {
		if cmp, err := resourceversion.CompareResourceVersion(pod.ResourceVersion, s.resourceVersion); err != nil || cmp > 0 {
			return false
		}
	}
	return !s.live.Has(pod.UID)
}

func (p *pendingLeaderDeletes) forgetParent(parent client.ObjectKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.observed, parent)
	for key, entry := range p.deletes {
		if entry.parent == parent {
			delete(p.deletes, key)
		}
	}
}

func (p *pendingLeaderDeletes) hasEntriesFor(parent client.ObjectKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, entry := range p.deletes {
		if entry.parent == parent {
			return true
		}
	}
	return false
}

func (p *pendingLeaderDeletes) hasUncertain(parent client.ObjectKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, entry := range p.deletes {
		if entry.parent == parent && entry.uncertain {
			return true
		}
	}
	return false
}

func (p *pendingLeaderDeletes) isPending(podKey client.ObjectKey, uid types.UID) bool {
	if uid == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.deletes[podKey]
	return ok && entry.uid == uid
}

// takeoverSnapshotFor returns the barrier LIST for the LeaderWorkerSet with
// key parent and UID uid, or nil if the barrier has not run for it.
func (p *pendingLeaderDeletes) takeoverSnapshotFor(parent client.ObjectKey, uid types.UID) *takeoverSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	if snapshot := p.observed[parent]; snapshot != nil && snapshot.owner == uid {
		return snapshot
	}
	return nil
}

// markTakeoverObserved tracks cached leader pods that the API server no longer
// serves as live pods, and records the barrier LIST for lws. The entries are
// not uncertain: they stay pending only until the informer observes that the
// pods are gone or terminating.
func (p *pendingLeaderDeletes) markTakeoverObserved(lws *leaderworkerset.LeaderWorkerSet, snapshot *takeoverSnapshot, stale []*corev1.Pod) {
	parentKey := client.ObjectKeyFromObject(lws)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.deletes == nil {
		p.deletes = make(map[client.ObjectKey]pendingLeaderDelete)
	}
	if p.observed == nil {
		p.observed = make(map[client.ObjectKey]*takeoverSnapshot)
	}
	for _, pod := range stale {
		podKey := client.ObjectKeyFromObject(pod)
		if entry, exists := p.deletes[podKey]; exists && entry.uid == pod.UID {
			continue
		}
		p.deletes[podKey] = pendingLeaderDelete{
			owner:           lws.UID,
			parent:          parentKey,
			uid:             pod.UID,
			resourceVersion: pod.ResourceVersion,
		}
	}
	p.observed[parentKey] = snapshot
}

// observeLeadersSinceTakeover withholds Ready credit from cached leader pods
// that the API server no longer serves as live pods. The Pod informer can start
// before leader election (for example, when Pod field indexes are registered
// before the manager starts). A new leader can then act on a stale cache that
// still shows leader pods its predecessor deleted, while pendingDeletes starts
// empty. Before the first rollout decision for each LeaderWorkerSet, a live
// LIST finds those pods. The LIST is kept, so that a leader pod that the
// informer delivers later, but that the LIST already showed as gone, is also
// withheld. pendingDeletes withholds the credit until the informer catches up.
func (r *LeaderWorkerSetReconciler) observeLeadersSinceTakeover(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, cachedPods []corev1.Pod) error {
	if r.apiReader == nil {
		return nil
	}
	snapshot := r.pendingDeletes.takeoverSnapshotFor(client.ObjectKeyFromObject(lws), lws.UID)
	cachedBeforeList := snapshot == nil
	if cachedBeforeList {
		var livePods corev1.PodList
		if err := r.apiReader.List(ctx, &livePods, client.InNamespace(lws.Namespace), client.MatchingLabels{
			leaderworkerset.SetNameLabelKey:     lws.Name,
			leaderworkerset.WorkerIndexLabelKey: "0",
		}); err != nil {
			return err
		}
		snapshot = newTakeoverSnapshot(lws.UID, &livePods)
	}
	var stale []*corev1.Pod
	for i := range cachedPods {
		pod := &cachedPods[i]
		if pod.Labels[leaderworkerset.WorkerIndexLabelKey] != "0" || pod.DeletionTimestamp != nil {
			continue
		}
		if snapshot.supersedes(pod, cachedBeforeList) {
			stale = append(stale, pod)
		}
	}
	if cachedBeforeList || len(stale) > 0 {
		r.pendingDeletes.markTakeoverObserved(lws, snapshot, stale)
	}
	return nil
}

func (p *pendingLeaderDeletes) deleteLeaderPod(
	ctx context.Context,
	c client.Client,
	lws *leaderworkerset.LeaderWorkerSet,
	pod *corev1.Pod,
) (conflict bool, err error) {
	podKey := client.ObjectKeyFromObject(pod)
	parentKey := client.ObjectKeyFromObject(lws)
	uid := pod.UID
	rv := pod.ResourceVersion

	p.mu.Lock()
	if p.deletes == nil {
		p.deletes = make(map[client.ObjectKey]pendingLeaderDelete)
	}
	p.deletes[podKey] = pendingLeaderDelete{
		owner:           lws.UID,
		parent:          parentKey,
		uid:             uid,
		resourceVersion: rv,
	}
	p.mu.Unlock()

	propagation := metav1.DeletePropagationForeground
	preconditions := &metav1.Preconditions{UID: &uid}
	if rv != "" {
		preconditions.ResourceVersion = &rv
	}
	delErr := c.Delete(ctx, pod, &client.DeleteOptions{
		PropagationPolicy: &propagation,
		Preconditions:     preconditions,
	})
	if delErr == nil || apierrors.IsNotFound(delErr) {
		return false, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	current, exists := p.deletes[podKey]
	if !exists || current.uid != uid || current.resourceVersion != rv {
		if apierrors.IsConflict(delErr) {
			return true, nil
		}
		return false, delErr
	}
	if apierrors.IsConflict(delErr) || apierrors.IsForbidden(delErr) || apierrors.IsInvalid(delErr) || apierrors.IsBadRequest(delErr) {
		delete(p.deletes, podKey)
		if apierrors.IsConflict(delErr) {
			return true, nil
		}
		return false, delErr
	}
	current.uncertain = true
	current.replayNeeded = true
	p.deletes[podKey] = current
	return false, delErr
}

func (p *pendingLeaderDeletes) observeAndResolve(
	ctx context.Context,
	c client.Client,
	lws *leaderworkerset.LeaderWorkerSet,
	pods []corev1.Pod,
	replay bool,
) (map[types.UID]struct{}, bool, error) {
	parentKey := client.ObjectKeyFromObject(lws)

	p.mu.Lock()
	if len(p.deletes) == 0 {
		p.mu.Unlock()
		return nil, false, nil
	}
	var snapshot map[client.ObjectKey]pendingLeaderDelete
	for key, entry := range p.deletes {
		if entry.parent == parentKey {
			if snapshot == nil {
				snapshot = make(map[client.ObjectKey]pendingLeaderDelete)
			}
			snapshot[key] = entry
		}
	}
	p.mu.Unlock()
	if len(snapshot) == 0 {
		return nil, false, nil
	}

	podByName := make(map[string]*corev1.Pod, len(pods))
	for i := range pods {
		if pods[i].Labels[leaderworkerset.WorkerIndexLabelKey] == "0" {
			podByName[pods[i].Name] = &pods[i]
		}
	}

	var pendingUIDs map[types.UID]struct{}
	hasUncertain := false
	for podKey, entry := range snapshot {
		if lws.UID != "" && entry.owner != "" && entry.owner != lws.UID {
			p.clearMatching(podKey, entry)
			continue
		}
		pod := podByName[podKey.Name]
		goneOrTerminating := pod == nil || pod.UID != entry.uid || pod.DeletionTimestamp != nil
		supersededWithoutDelete := entry.uncertain && entry.resourceVersion != "" &&
			pod != nil && pod.UID == entry.uid && pod.DeletionTimestamp == nil &&
			pod.ResourceVersion != entry.resourceVersion
		if goneOrTerminating || supersededWithoutDelete {
			p.clearMatching(podKey, entry)
			continue
		}

		if pendingUIDs == nil {
			pendingUIDs = make(map[types.UID]struct{})
		}
		pendingUIDs[entry.uid] = struct{}{}

		if !entry.uncertain {
			continue
		}
		if !entry.replayNeeded || !replay {
			hasUncertain = true
			continue
		}

		propagation := metav1.DeletePropagationForeground
		uid := entry.uid
		preconditions := &metav1.Preconditions{UID: &uid}
		if entry.resourceVersion != "" {
			rv := entry.resourceVersion
			preconditions.ResourceVersion = &rv
		}
		replayErr := c.Delete(ctx, pod, &client.DeleteOptions{
			PropagationPolicy: &propagation,
			Preconditions:     preconditions,
		})
		switch {
		case replayErr == nil || apierrors.IsNotFound(replayErr):
			p.markReplayConfirmed(podKey, entry)
		case apierrors.IsConflict(replayErr):
			// The API server already moved this pod past base ResourceVersion;
			// wait for the informer cache to observe that newer state.
			p.markReplayAwaitInformer(podKey, entry)
			hasUncertain = true
		default:
			// Any other error, including Forbidden, Invalid, or BadRequest, only
			// rejects this retry. The original timed-out DELETE can still run
			// with the same UID and ResourceVersion preconditions, so keep the
			// entry unresolved until the Pod informer observes the outcome.
			hasUncertain = true
			return pendingUIDs, true, replayErr
		}
	}
	return pendingUIDs, hasUncertain, nil
}

func (p *pendingLeaderDeletes) clearMatching(podKey client.ObjectKey, expected pendingLeaderDelete) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cur, ok := p.deletes[podKey]; ok && cur.uid == expected.uid && cur.resourceVersion == expected.resourceVersion {
		delete(p.deletes, podKey)
	}
}

func (p *pendingLeaderDeletes) markReplayConfirmed(podKey client.ObjectKey, expected pendingLeaderDelete) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cur, ok := p.deletes[podKey]; ok && cur.uid == expected.uid && cur.resourceVersion == expected.resourceVersion {
		cur.uncertain = false
		cur.replayNeeded = false
		p.deletes[podKey] = cur
	}
}

func (p *pendingLeaderDeletes) markReplayAwaitInformer(podKey client.ObjectKey, expected pendingLeaderDelete) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cur, ok := p.deletes[podKey]; ok && cur.uid == expected.uid && cur.resourceVersion == expected.resourceVersion {
		cur.replayNeeded = false
		p.deletes[podKey] = cur
	}
}

func filterOwnedWorkerPods(pods []*corev1.Pod, workerSts *appsv1.StatefulSet) []*corev1.Pod {
	if len(pods) == 0 {
		return nil
	}
	owned := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if isControlledByUID(pod, workerSts.UID) {
			owned = append(owned, pod)
		}
	}
	return owned
}

func checkWorkerPods(pods []*corev1.Pod, workerSts *appsv1.StatefulSet, leaderName string, groupSize int, targetRevision string) (workersReady, workersUpdated bool) {
	expectedRevision := revisionutils.GetRevisionKey(workerSts)
	readySeen := make([]bool, groupSize)
	updatedSeen := make([]bool, groupSize)
	readyCount := 0
	updatedCount := 0

	for _, pod := range pods {
		wIdx, err := strconv.Atoi(pod.Labels[leaderworkerset.WorkerIndexLabelKey])
		if err != nil || wIdx < 1 || wIdx >= groupSize || pod.Name != fmt.Sprintf("%s-%d", leaderName, wIdx) {
			continue
		}
		if pod.DeletionTimestamp != nil {
			continue
		}
		if workerSts.Status.UpdateRevision != "" && pod.Labels[appsv1.ControllerRevisionHashLabelKey] != "" &&
			pod.Labels[appsv1.ControllerRevisionHashLabelKey] != workerSts.Status.UpdateRevision {
			continue
		}
		podRev := revisionutils.GetRevisionKey(pod)
		if !updatedSeen[wIdx] && podRev == targetRevision {
			updatedSeen[wIdx] = true
			updatedCount++
		}
		if !readySeen[wIdx] && (expectedRevision == "" || podRev == expectedRevision) && podutils.PodRunningAndReady(*pod) {
			readySeen[wIdx] = true
			readyCount++
		}
	}
	return readyCount == groupSize-1, updatedCount == groupSize-1
}

// rollingUpdatePartitionWithFloor steps partition down from currentPartition
// toward userPartition while keeping total Ready groups at or above floor and
// bounding neutral repair of unready ordinals to rollingStepPartition.
func rollingUpdatePartitionWithFloor(states []replicaState, floor, currentPartition, userPartition int32) int32 {
	currentPartition = max(userPartition, min(currentPartition, int32(len(states))))

	// Count updated-and-ready groups in [currentPartition, len(states)) so Ready
	// scale-up or surge groups grant replacement credit even when other scale-up
	// ordinals remain Pending. When all groups in [currentPartition, len(states))
	// are updated and ready, extend contiguously below currentPartition as well.
	var updatedReady int32
	allUpdatedReadyAbove := true
	creditedFrom := currentPartition
	for idx := currentPartition; int(idx) < len(states); idx++ {
		if states[idx].ready && states[idx].updated {
			updatedReady++
		} else {
			allUpdatedReadyAbove = false
		}
	}
	if allUpdatedReadyAbove {
		for idx := currentPartition - 1; idx >= userPartition; idx-- {
			if int(idx) < len(states) && states[idx].ready && states[idx].updated {
				updatedReady++
				creditedFrom = idx
			} else {
				break
			}
		}
	}

	neededReadyBelow := utils.NonZeroValue(floor - updatedReady)
	rollingStepPartition := max(userPartition, neededReadyBelow)

	// Protect enough lower ordinals in [0, partition) to preserve at least
	// neededReadyBelow uncredited Ready groups despite any unready ordinals.
	var readyBelow, partition int32
	for int(partition) < len(states) && (partition < rollingStepPartition || readyBelow < neededReadyBelow) {
		if states[partition].ready && (partition < creditedFrom || !states[partition].updated) {
			readyBelow++
		}
		partition++
	}
	partition = max(partition, rollingStepPartition)

	for idx := min(partition, int32(len(states))) - 1; idx >= rollingStepPartition; idx-- {
		if idx < 0 {
			break
		}
		if !states[idx].ready || states[idx].updated {
			partition = idx
		} else {
			break
		}
	}
	return max(userPartition, min(partition, currentPartition))
}

// protectFloorPartition returns the smallest partition at or above
// userPartition that keeps min(floor, countReadyStates(states)) Ready groups
// available: every updated Ready group in states, plus enough older Ready
// groups below the partition. Shrinking the StatefulSet removes any updated
// Ready credit above targetReplicas, so the partition can rise to protect the
// remaining Ready groups.
func protectFloorPartition(states []replicaState, floor, userPartition int32) int32 {
	goalReady := min(floor, countReadyStates(states))
	neededOldReady := goalReady - countUpdatedReadyStates(states)
	if neededOldReady <= 0 {
		return userPartition
	}
	var seenOldReady int32
	for idx := range states {
		if states[idx].ready && !states[idx].updated {
			seenOldReady++
			if seenOldReady == neededOldReady {
				return max(userPartition, int32(idx)+1)
			}
		}
	}
	return userPartition
}

// rolloutBaselineActive reports whether an Ordinal rollout still needs its
// recorded baseline: while the partition is above the user partition or a
// desired group runs an older revision. Readiness does not extend it once every
// desired group runs the target revision, so an unhealthy group cannot leave a
// baseline behind that relaxes the floor of the next rollout. While a user
// partition holds older groups below it, the baseline is kept until the groups
// at or above it are updated and Ready, so additions that are still Pending do
// not count against the floor once the partition is lowered.
func rolloutBaselineActive(states []replicaState, partition, userPartition, lwsReplicas int32) bool {
	if partition > userPartition {
		return true
	}
	if allUpdatedFrom(states, 0, lwsReplicas) {
		return false
	}
	return !allUpdatedAndReadyFrom(states, userPartition, lwsReplicas)
}

func allUpdatedFrom(states []replicaState, from, to int32) bool {
	for idx := max(int32(0), from); idx < to; idx++ {
		if int(idx) >= len(states) || !states[idx].updated {
			return false
		}
	}
	return true
}

func allUpdatedAndReadyFrom(states []replicaState, from, to int32) bool {
	for idx := max(int32(0), from); idx < to; idx++ {
		if int(idx) >= len(states) || !states[idx].ready || !states[idx].updated {
			return false
		}
	}
	return true
}

// calculateLWSUnreadyReplicas returns the desired replicas that are not ready
// and updated, which surge replicas are kept for. Without an active rollout,
// Degraded groups are left out: surge kept for them would never be released,
// and a plain scale-down would stop above spec.replicas.
func calculateLWSUnreadyReplicas(states []replicaState, lwsReplicas int32, rolloutActive bool) int32 {
	var unreadyCount int32
	for idx := int32(0); idx < lwsReplicas; idx++ {
		if idx < int32(len(states)) && states[idx].degraded && !rolloutActive {
			continue
		}
		if idx >= int32(len(states)) || !states[idx].ready || !states[idx].updated {
			unreadyCount++
		}
	}
	return unreadyCount
}

func calculateRollingUpdateReplicas(lwsReplicas int32, maxSurge int32, maxUnavailable int32, unreadyReplicas int32) int32 {
	burstReplicas := lwsReplicas + maxSurge
	if unreadyReplicas <= maxSurge {
		// Keep enough surge replicas to cover any desired replicas that are still
		// unavailable beyond the configured maxUnavailable budget. Once the
		// remaining unready desired replicas fit inside the budget, we can reclaim
		// surge capacity gradually.
		requiredSurgeReplicas := utils.NonZeroValue(unreadyReplicas - maxUnavailable)
		return lwsReplicas + requiredSurgeReplicas
	}
	return burstReplicas
}

func countReadyStates(states []replicaState) int32 {
	var ready int32
	for i := range states {
		if states[i].ready {
			ready++
		}
	}
	return ready
}

func countUpdatedReadyStates(states []replicaState) int32 {
	var updatedReady int32
	for i := range states {
		if states[i].ready && states[i].updated {
			updatedReady++
		}
	}
	return updatedReady
}

// preserveFloorDuringSurgeTrim avoids reclaiming higher Ready ordinals within
// [rawTarget, stsReplicas) when lower ordinals are still unready and trimming
// from the tail would drop total Ready groups below floor. It considers every
// existing ordinal, not only those below the current burst limit: after maxSurge
// or replicas is lowered, ordinals above the new limit can still hold Ready
// capacity that the floor needs until lower ordinals become Ready.
func preserveFloorDuringSurgeTrim(states []replicaState, rawTarget, stsReplicas, floor int32) int32 {
	maxReplicas := min(stsReplicas, int32(len(states)))
	if rawTarget >= maxReplicas || floor <= 0 {
		return rawTarget
	}
	readyInPrefix := countReadyStates(states[:rawTarget])
	goalReady := min(floor, countReadyStates(states[:maxReplicas]))
	target := rawTarget
	for target < maxReplicas && readyInPrefix < goalReady {
		if states[target].ready {
			readyInPrefix++
		}
		target++
	}
	return target
}

func (r *LeaderWorkerSetReconciler) getLeaderStatefulSet(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	err := r.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, sts)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return sts, nil
}

// getOrCreateRevision returns the revision with the given key, creating it when
// none exists. revisionKey is empty when the leader workload does not exist yet;
// in that case, an existing revision with equal data that records placement
// under the computed key is reused so retries before leader workload creation
// do not accumulate duplicate revisions.
func (r *LeaderWorkerSetReconciler) getOrCreateRevision(ctx context.Context, revisionKey string, lws *leaderworkerset.LeaderWorkerSet) (*appsv1.ControllerRevision, error) {
	if revisionKey != "" {
		if existingRevision, err := revisionutils.GetRevision(ctx, r.Client, lws, revisionKey); existingRevision != nil || err != nil {
			return existingRevision, err
		}
	}
	revision, err := revisionutils.NewRevision(ctx, r.Client, lws, revisionKey)
	if err != nil {
		return nil, err
	}
	if revisionKey == "" {
		message := fmt.Sprintf("Creating revision with key %s for a newly created LeaderWorkerSet", revisionutils.GetRevisionKey(revision))
		return r.reuseOrCreateRevision(ctx, lws, revision, message)
	}
	newRevision, err := revisionutils.CreateRevision(ctx, r.Client, revision)
	if err == nil {
		r.Record.Eventf(lws, newRevision, corev1.EventTypeNormal, CreatingRevision, Create,
			"Creating missing revision with key %s for existing LeaderWorkerSet", revisionutils.GetRevisionKey(revision))
	}
	return newRevision, err
}

// createUpdatedRevision returns the revision for an updated LeaderWorkerSet.
// A rollback during a rolling update returns to a template whose revision is still kept, because revisions are only truncated once an update completes.
// That revision is reused, so that a revision key does not get a second revision.
// Only a revision with the same data that records placement is reused.
// A revision with the same data that does not record placement is replaced by a new one, as recordPlacementInRevision does.
// Any other revision under the key keeps the previous behavior, a new revision.
func (r *LeaderWorkerSetReconciler) createUpdatedRevision(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, updatedRevision *appsv1.ControllerRevision) (*appsv1.ControllerRevision, error) {
	message := fmt.Sprintf("Creating revision with key %s for updated LWS", revisionutils.GetRevisionKey(updatedRevision))
	return r.reuseOrCreateRevision(ctx, lws, updatedRevision, message)
}

func (r *LeaderWorkerSetReconciler) reuseOrCreateRevision(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, candidate *appsv1.ControllerRevision, eventMessage string) (*appsv1.ControllerRevision, error) {
	revisionKey := revisionutils.GetRevisionKey(candidate)
	existingRevision, err := revisionutils.GetRevision(ctx, r.Client, lws, revisionKey)
	if err != nil {
		return nil, err
	}
	var unmarkedRevision *appsv1.ControllerRevision
	if existingRevision != nil && revisionutils.EqualRevision(existingRevision, candidate) {
		recorded, err := revisionutils.RecordsPlacement(existingRevision)
		if err != nil {
			return nil, err
		}
		if recorded {
			ctrl.LoggerFrom(ctx).V(2).Info("Reusing the existing revision for the LWS", "revisionKey", revisionKey, "revision", klog.KObj(existingRevision))
			return existingRevision, nil
		}
		unmarkedRevision = existingRevision
	}
	revision, err := revisionutils.CreateRevision(ctx, r.Client, candidate)
	if err != nil {
		return nil, err
	}
	r.Record.Eventf(lws, revision, corev1.EventTypeNormal, CreatingRevision, Create, "%s", eventMessage)
	if unmarkedRevision != nil {
		// GetRevision returns the highest revision for a key, which is the new one.
		// Removing the old one only avoids keeping two revisions for one key.
		if err := r.Delete(ctx, unmarkedRevision); err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	return revision, nil
}

// recordPlacementInRevision replaces a revision created before revisions
// recorded placement with one that records it under the same revision key, and
// returns the revision to use. Such a revision keeps the live exclusive-topology
// annotations when it is applied, so it matches any annotation value. Without
// this, adding, changing or removing the annotation on a LeaderWorkerSet that
// existed before the upgrade would never create a revision: the leader workload
// template would change under the same revision key and every group would be
// replaced at once. leaderTemplateAnnotations are the pod template annotations
// of the leader workload, which hold the placement the groups run with.
func (r *LeaderWorkerSetReconciler) recordPlacementInRevision(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, revision *appsv1.ControllerRevision, leaderTemplateAnnotations map[string]string) (*appsv1.ControllerRevision, error) {
	recorded, err := revisionutils.RecordsPlacement(revision)
	if err != nil || recorded {
		return revision, err
	}
	migrated, err := revisionutils.NewRevisionRecordingPlacement(ctx, r.Client, lws, revision, leaderTemplateAnnotations)
	if err != nil {
		return nil, err
	}
	migrated, err = revisionutils.CreateRevision(ctx, r.Client, migrated)
	if err != nil {
		return nil, err
	}
	// GetRevision returns the highest revision for a key, which is the new one,
	// so removing the old one only avoids keeping two revisions for one key.
	if err := r.Delete(ctx, revision); err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	ctrl.LoggerFrom(ctx).V(2).Info("Recorded placement in controller revision", "revisionKey", revisionutils.GetRevisionKey(migrated), "revision", klog.KObj(migrated))
	return migrated, nil
}

func (r *LeaderWorkerSetReconciler) getUpdatedRevision(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, revision *appsv1.ControllerRevision) (*appsv1.ControllerRevision, *leaderworkerset.LeaderWorkerTemplate, error) {
	currentRevision, err := revisionutils.NewRevision(ctx, r.Client, lws, "")
	if err != nil {
		return nil, nil, err
	}
	if revisionutils.EqualRevision(currentRevision, revision) {
		return nil, nil, nil
	}
	if match, template := revisionutils.MatchRevision(lws, currentRevision, revision, r.revisionEqualityCache); match {
		return nil, template, nil
	}
	return currentRevision, nil, nil
}

// Preserve the recorded pod order without rolling back live metadata or recovery settings.
func withRevisionPodTemplates(lws *leaderworkerset.LeaderWorkerSet, template *leaderworkerset.LeaderWorkerTemplate) *leaderworkerset.LeaderWorkerSet {
	if template == nil {
		return lws
	}
	copied := *lws
	copied.Spec.LeaderWorkerTemplate.LeaderTemplate = template.LeaderTemplate
	copied.Spec.LeaderWorkerTemplate.WorkerTemplate = template.WorkerTemplate
	return &copied
}

// buildLeaderPodTemplateApplyConfiguration constructs the leader pod template
// shared by the leader statefulset and the leader deployment.
func buildLeaderPodTemplateApplyConfiguration(lws *leaderworkerset.LeaderWorkerSet, revisionKey string) (*coreapplyv1.PodTemplateSpecApplyConfiguration, error) {
	var podTemplateSpec corev1.PodTemplateSpec
	if lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil {
		podTemplateSpec = *lws.Spec.LeaderWorkerTemplate.LeaderTemplate.DeepCopy()
	} else {
		podTemplateSpec = *lws.Spec.LeaderWorkerTemplate.WorkerTemplate.DeepCopy()
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&podTemplateSpec)
	if err != nil {
		return nil, err
	}
	var podTemplateApplyConfiguration coreapplyv1.PodTemplateSpecApplyConfiguration
	err = runtime.DefaultUnstructuredConverter.FromUnstructured(obj, &podTemplateApplyConfiguration)
	if err != nil {
		return nil, err
	}

	podTemplateApplyConfiguration.WithLabels(map[string]string{
		leaderworkerset.WorkerIndexLabelKey: "0",
		leaderworkerset.SetNameLabelKey:     lws.Name,
		leaderworkerset.RevisionKey:         revisionKey,
	})
	podAnnotations := make(map[string]string)
	podAnnotations[leaderworkerset.SizeAnnotationKey] = strconv.Itoa(int(ptr.Deref(lws.Spec.LeaderWorkerTemplate.Size, 1)))
	if topologyKey, ok := utils.ExclusiveTopologyKey(lws); ok {
		podAnnotations[leaderworkerset.ExclusiveKeyAnnotationKey] = topologyKey
	}
	if lws.Spec.LeaderWorkerTemplate.SubGroupPolicy != nil {
		podAnnotations[leaderworkerset.SubGroupPolicyTypeAnnotationKey] = string(ptr.Deref(lws.Spec.LeaderWorkerTemplate.SubGroupPolicy.Type, leaderworkerset.SubGroupPolicyTypeLeaderWorker))
		podAnnotations[leaderworkerset.SubGroupSizeAnnotationKey] = strconv.Itoa(int(*lws.Spec.LeaderWorkerTemplate.SubGroupPolicy.SubGroupSize))
		if topologyKey, ok := utils.SubGroupExclusiveTopologyKey(lws); ok {
			podAnnotations[leaderworkerset.SubGroupExclusiveKeyAnnotationKey] = topologyKey
		}
	}

	if lws.Spec.NetworkConfig != nil && *lws.Spec.NetworkConfig.SubdomainPolicy == leaderworkerset.SubdomainUniquePerReplica {
		podAnnotations[leaderworkerset.SubdomainPolicyAnnotationKey] = string(leaderworkerset.SubdomainUniquePerReplica)
	}
	if lws.Spec.Scheduling != nil {
		podAnnotations[schedulerprovider.WorkloadSchedulingAnnotationKey] = schedulerprovider.WorkloadSchedulingValue(lws)
		podAnnotations[schedulerprovider.WorkloadNameAnnotationKey] = schedulerprovider.KubernetesWorkloadName(lws)
	}
	// Sequential is the historical sequential behavior. Stamping it onto the leader
	// pod template would change the StatefulSet and roll existing groups on upgrade.
	if lws.Spec.PodTerminationPolicy == leaderworkerset.ParallelPodTerminationPolicy {
		podAnnotations[leaderworkerset.PodTerminationPolicyAnnotationKey] = string(lws.Spec.PodTerminationPolicy)
	}
	// Stamped whether or not the AutoComputeDomain gate is on, so toggling the
	// gate does not change the StatefulSet template and roll existing groups.
	// The annotation has no effect while the gate is off.
	if computedomain.LWSNeedsReplicaDomain(lws) {
		podAnnotations[leaderworkerset.ComputeDomainPrefixAnnotationKey] = computedomain.UIDPrefix(lws.Name, lws.UID)
	}

	podTemplateApplyConfiguration.WithAnnotations(podAnnotations)

	return &podTemplateApplyConfiguration, nil
}

// leaderMetadata returns the labels and annotations for the leader workload
// object, shared by the leader statefulset and the leader deployment.
func leaderMetadata(lws *leaderworkerset.LeaderWorkerSet, revisionKey string) (map[string]string, map[string]string) {
	labels := mergeMetadata(lws.Labels, map[string]string{
		leaderworkerset.SetNameLabelKey: lws.Name,
		leaderworkerset.RevisionKey:     revisionKey,
		leaderworkerset.RoleLabelKey:    leaderworkerset.RoleLeader,
	})
	annotations := mergeMetadata(lws.Annotations, map[string]string{
		leaderworkerset.ReplicasAnnotationKey: strconv.Itoa(int(*lws.Spec.Replicas)),
	})
	delete(annotations, rolloutBaselineAnnotationKey)
	return labels, annotations
}

// leaderStatefulSetMaxUnavailable is statefulSetMaxUnavailable with the budgets
// resolved from lws.
func leaderStatefulSetMaxUnavailable(lws *leaderworkerset.LeaderWorkerSet, replicas int32, rolloutBaseline *int32) (int32, error) {
	lwsReplicas := int(*lws.Spec.Replicas)
	lwsMaxSurge, lwsMaxUnavailable, err := resolveRollingUpdateBudget(lws.Spec.RolloutStrategy.RollingUpdateConfiguration, lwsReplicas)
	if err != nil {
		return 0, err
	}
	if lwsMaxSurge > lwsReplicas {
		lwsMaxSurge = lwsReplicas
	}
	return statefulSetMaxUnavailable(int32(lwsMaxSurge), int32(lwsMaxUnavailable), replicas, rolloutBaseline), nil
}

// statefulSetMaxUnavailable returns how many leader Pods the StatefulSet
// controller may have unavailable while it updates them: maxUnavailable plus
// the slots above the rollout baseline.
func statefulSetMaxUnavailable(maxSurge, maxUnavailable, replicas int32, rolloutBaseline *int32) int32 {
	extraSlots := maxSurge
	if rolloutBaseline != nil {
		extraSlots = max(extraSlots, replicas-*rolloutBaseline)
	}
	// resolveRollingUpdateBudget keeps the budget nonzero; this clamp still covers
	// spec.replicas=0, where capping maxSurge at the replicas can drop it to 0.
	return max(1, maxUnavailable+extraSlots)
}

// constructLeaderStatefulSetApplyConfigurationWithBaseline constructs the
// applied configuration for the leader StatefulSet. A non-nil rolloutBaseline
// marks an active rollout: it is recorded in rolloutBaselineAnnotationKey, and
// maxUnavailable covers the replicas above it.
func constructLeaderStatefulSetApplyConfigurationWithBaseline(lws *leaderworkerset.LeaderWorkerSet, partition, replicas int32, rolloutBaseline *int32, revisionKey string) (*appsapplyv1.StatefulSetApplyConfiguration, error) {
	podTemplateApplyConfiguration, err := buildLeaderPodTemplateApplyConfiguration(lws, revisionKey)
	if err != nil {
		return nil, err
	}

	stsMaxUnavailableInt, err := leaderStatefulSetMaxUnavailable(lws, replicas, rolloutBaseline)
	if err != nil {
		return nil, err
	}
	stsMaxUnavailable := intstr.FromInt32(stsMaxUnavailableInt)

	// construct statefulset apply configuration
	statefulSetLabels, statefulSetAnnotations := leaderMetadata(lws, revisionKey)
	if rolloutBaseline != nil {
		statefulSetAnnotations[rolloutBaselineAnnotationKey] = strconv.Itoa(int(*rolloutBaseline))
	}
	statefulSetConfig := appsapplyv1.StatefulSet(lws.Name, lws.Namespace).
		WithSpec(appsapplyv1.StatefulSetSpec().
			WithServiceName(lws.Name).
			WithReplicas(replicas).
			WithPodManagementPolicy(appsv1.ParallelPodManagement).
			WithTemplate(podTemplateApplyConfiguration).
			WithUpdateStrategy(appsapplyv1.StatefulSetUpdateStrategy().WithType(appsv1.StatefulSetUpdateStrategyType(lws.Spec.RolloutStrategy.Type)).WithRollingUpdate(
				appsapplyv1.RollingUpdateStatefulSetStrategy().WithMaxUnavailable(stsMaxUnavailable).WithPartition(partition),
			)).
			WithSelector(metaapplyv1.LabelSelector().
				WithMatchLabels(map[string]string{
					leaderworkerset.SetNameLabelKey:     lws.Name,
					leaderworkerset.WorkerIndexLabelKey: "0",
				}))).
		WithLabels(statefulSetLabels).
		WithAnnotations(statefulSetAnnotations)

	pvcApplyConfiguration := controllerutils.GetPVCApplyConfiguration(lws)
	if len(pvcApplyConfiguration) > 0 {
		statefulSetConfig.Spec.WithVolumeClaimTemplates(pvcApplyConfiguration...)
	}

	if lws.Spec.LeaderWorkerTemplate.PersistentVolumeClaimRetentionPolicy != nil {
		pvcRetentionPolicy := &appsapplyv1.StatefulSetPersistentVolumeClaimRetentionPolicyApplyConfiguration{
			WhenDeleted: &lws.Spec.LeaderWorkerTemplate.PersistentVolumeClaimRetentionPolicy.WhenDeleted,
			WhenScaled:  &lws.Spec.LeaderWorkerTemplate.PersistentVolumeClaimRetentionPolicy.WhenScaled,
		}
		statefulSetConfig.Spec.WithPersistentVolumeClaimRetentionPolicy(pvcRetentionPolicy)
	}
	return statefulSetConfig, nil
}

// endUpdateInProgress clears UpdateInProgress once a rollout finishes while
// groups are still becoming ready. Otherwise only Available clears it, which
// flips the status the same way.
func endUpdateInProgress(conditions []metav1.Condition, lws *leaderworkerset.LeaderWorkerSet) []metav1.Condition {
	if c := apimeta.FindStatusCondition(lws.Status.Conditions, string(leaderworkerset.LeaderWorkerSetUpdateInProgress)); c != nil && c.Status == metav1.ConditionTrue {
		ended := *c
		ended.Status = metav1.ConditionFalse
		ended.ObservedGeneration = lws.Generation
		conditions = append(conditions, ended)
	}
	return conditions
}

func makeCondition(conditionType leaderworkerset.LeaderWorkerSetConditionType, lws *leaderworkerset.LeaderWorkerSet) metav1.Condition {
	var condtype, reason, message string
	switch conditionType {
	case leaderworkerset.LeaderWorkerSetAvailable:
		condtype = string(leaderworkerset.LeaderWorkerSetAvailable)
		reason = "AllGroupsReady"
		message = "All replicas are ready"
	case leaderworkerset.LeaderWorkerSetUpdateInProgress:
		condtype = string(leaderworkerset.LeaderWorkerSetUpdateInProgress)
		reason = GroupsUpdating
		message = "Rolling Upgrade is in progress"
	case leaderworkerset.LeaderWorkerSetDegraded:
		condtype = string(leaderworkerset.LeaderWorkerSetDegraded)
		reason = "ReplicaRestartBudgetExceeded"
		message = "Automatic recovery is stopped for one or more replicas"
	default:
		condtype = string(leaderworkerset.LeaderWorkerSetProgressing)
		reason = GroupsProgressing
		message = "Replicas are progressing"
	}

	condition := metav1.Condition{
		Type:               condtype,
		Status:             metav1.ConditionStatus(corev1.ConditionTrue),
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: lws.Generation,
		Reason:             reason,
		Message:            message,
	}
	return condition
}

// explainUnschedulableGroups gives a Progressing=True condition the reason
// GroupUnschedulable when the scheduler could not place some desired groups,
// so that a group waiting for capacity does not look like a normal startup.
func explainUnschedulableGroups(conditions []metav1.Condition, unschedulableGroups int) {
	if unschedulableGroups == 0 {
		return
	}
	for i := range conditions {
		if conditions[i].Type == string(leaderworkerset.LeaderWorkerSetProgressing) && conditions[i].Status == metav1.ConditionTrue {
			conditions[i].Reason = GroupUnschedulable
			conditions[i].Message = fmt.Sprintf("%d replica(s) cannot be scheduled", unschedulableGroups)
		}
	}
}

// conditionEvent is an event to record for a condition.
type conditionEvent struct {
	condition metav1.Condition
	eventType string
}

// conditionEvents returns the events to record after conditions changed from
// previous. The primary condition is reported as before, as a warning when it
// says that groups cannot be scheduled or that a rollout stalled. During a rolling update the primary
// condition is UpdateInProgress, so a Progressing condition that starts
// reporting unschedulable groups, or a different number of them, gets a warning
// of its own, and the primary condition is repeated only if it changed too.
func conditionEvents(previous, conditions []metav1.Condition, degraded bool) []conditionEvent {
	primary := conditions[0]
	if degraded {
		primary = conditions[len(conditions)-1]
	}
	if warningReason(primary.Reason) {
		return []conditionEvent{{condition: primary, eventType: corev1.EventTypeWarning}}
	}
	var warnings []conditionEvent
	for _, condition := range conditions {
		if warningReason(condition.Reason) && conditionChanged(previous, condition) {
			warnings = append(warnings, conditionEvent{condition: condition, eventType: corev1.EventTypeWarning})
		}
	}
	if len(warnings) > 0 && !conditionChanged(previous, primary) {
		return warnings
	}
	return append([]conditionEvent{{condition: primary, eventType: corev1.EventTypeNormal}}, warnings...)
}

func warningReason(reason string) bool {
	return reason == GroupUnschedulable || reason == RolloutStalled
}

// conditionChanged reports whether the condition differs from the one of its
// type in previous by more than its observed generation.
func conditionChanged(previous []metav1.Condition, condition metav1.Condition) bool {
	old := apimeta.FindStatusCondition(previous, condition.Type)
	return old == nil || old.Status != condition.Status || old.Reason != condition.Reason || old.Message != condition.Message
}

// recordConditionEvents records the events for a change in conditions, each
// with suffix appended to the condition's message.
func (r *LeaderWorkerSetReconciler) recordConditionEvents(lws *leaderworkerset.LeaderWorkerSet, previous, conditions []metav1.Condition, degraded bool, suffix string) {
	for _, e := range conditionEvents(previous, conditions, degraded) {
		r.Record.Eventf(lws, nil, e.eventType, e.condition.Reason, Update, "%s%s", e.condition.Message, suffix)
	}
}

func makeFalseCondition(conditionType leaderworkerset.LeaderWorkerSetConditionType, lws *leaderworkerset.LeaderWorkerSet, reason, message string) metav1.Condition {
	condition := makeCondition(conditionType, lws)
	condition.Status = metav1.ConditionFalse
	condition.Reason = reason
	condition.Message = message
	return condition
}

func setConditions(lws *leaderworkerset.LeaderWorkerSet, conditions []metav1.Condition) bool {
	shouldUpdate := false
	for _, condition := range conditions {
		// setCondition mutates the status, so it must run for every requested
		// condition. Accumulating with `shouldUpdate || setCondition(...)` would
		// short-circuit and silently drop every condition after the first one
		// that changed.
		if setCondition(lws, condition) {
			shouldUpdate = true
		}
	}

	for i := range lws.Status.Conditions {
		if lws.Status.Conditions[i].ObservedGeneration != lws.Generation {
			lws.Status.Conditions[i].ObservedGeneration = lws.Generation
			shouldUpdate = true
		}
	}

	return shouldUpdate
}

func setCondition(lws *leaderworkerset.LeaderWorkerSet, newCondition metav1.Condition) bool {
	now := metav1.Now()
	found := false
	shouldUpdate := false

	// Conditions are keyed by type and may be either True or False.
	for i, curCondition := range lws.Status.Conditions {
		if newCondition.Type == curCondition.Type {
			if newCondition.Status != curCondition.Status {
				newCondition.LastTransitionTime = now
				lws.Status.Conditions[i] = newCondition
				shouldUpdate = true
			} else if newCondition.ObservedGeneration != curCondition.ObservedGeneration ||
				newCondition.Reason != curCondition.Reason ||
				newCondition.Message != curCondition.Message {
				// Status did not transition, so preserve LastTransitionTime while
				// synchronizing the other user-visible condition fields.
				newCondition.LastTransitionTime = curCondition.LastTransitionTime
				lws.Status.Conditions[i] = newCondition
				shouldUpdate = true
			}
			found = true
		} else {
			// if the conditions are not of the same type, do nothing unless one is Progressing and one is
			// Available and both are true. Must be mutually exclusive.
			if exclusiveConditionTypes(curCondition, newCondition) &&
				(newCondition.Status == metav1.ConditionTrue) && (curCondition.Status == metav1.ConditionTrue) {
				lws.Status.Conditions[i].Status = metav1.ConditionFalse
				lws.Status.Conditions[i].LastTransitionTime = now
				lws.Status.Conditions[i].ObservedGeneration = newCondition.ObservedGeneration
				if lws.Status.Conditions[i].Reason == GroupUnschedulable {
					// The unschedulable count only describes a Progressing LWS; do not
					// leave it on the condition once the LWS is Available.
					defaults := makeCondition(leaderworkerset.LeaderWorkerSetProgressing, lws)
					lws.Status.Conditions[i].Reason = defaults.Reason
					lws.Status.Conditions[i].Message = defaults.Message
				}
				shouldUpdate = true
			}
			// Recovery from a failure: when Available becomes True (the operator
			// rolled back to the running revision, fixed a template at zero
			// replicas, or scaled down past an exhausted group), updateConditions
			// emits Available only, so a Progressing=False left behind by the
			// failure would keep the stale reason and message forever. Reset both
			// to the defaults, matching the normal steady state
			// (Progressing=False with the default text alongside Available=True).
			if newCondition.Type == string(leaderworkerset.LeaderWorkerSetAvailable) &&
				newCondition.Status == metav1.ConditionTrue &&
				curCondition.Type == string(leaderworkerset.LeaderWorkerSetProgressing) &&
				curCondition.Status == metav1.ConditionFalse &&
				slices.Contains([]string{InvalidTemplate, RolloutStalled, "ReplicaRestartBudgetExceeded"}, curCondition.Reason) {
				defaults := makeCondition(leaderworkerset.LeaderWorkerSetProgressing, lws)
				lws.Status.Conditions[i].Reason = defaults.Reason
				lws.Status.Conditions[i].Message = defaults.Message
				lws.Status.Conditions[i].ObservedGeneration = newCondition.ObservedGeneration
				shouldUpdate = true
			}
		}
	}
	if !found {
		newCondition.LastTransitionTime = now
		lws.Status.Conditions = append(lws.Status.Conditions, newCondition)
		shouldUpdate = true
	}
	return shouldUpdate
}

func exclusiveConditionTypes(condition1 metav1.Condition, condition2 metav1.Condition) bool {
	if (condition1.Type == string(leaderworkerset.LeaderWorkerSetAvailable) && condition2.Type == string(leaderworkerset.LeaderWorkerSetProgressing)) ||
		(condition1.Type == string(leaderworkerset.LeaderWorkerSetProgressing) && condition2.Type == string(leaderworkerset.LeaderWorkerSetAvailable)) {
		return true
	}

	if (condition1.Type == string(leaderworkerset.LeaderWorkerSetAvailable) && condition2.Type == string(leaderworkerset.LeaderWorkerSetUpdateInProgress)) ||
		(condition1.Type == string(leaderworkerset.LeaderWorkerSetUpdateInProgress) && condition2.Type == string(leaderworkerset.LeaderWorkerSetAvailable)) {
		return true
	}

	return false
}

// deleteWorkerStatefulSets proactively deletes all worker StatefulSets with foreground
// propagation when the LeaderWorkerSet is being deleted with foreground cascading deletion
// (where lws.DeletionTimestamp != nil is observed). Under standard background cascading
// deletion, the LWS object is removed immediately without a finalizer, and the worker
// StatefulSets are deleted by the pod controller's LWS-not-found path via the leader pod's
// pod-termination-policy annotation.
func (r *LeaderWorkerSetReconciler) deleteWorkerStatefulSets(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet) error {
	var workerStsList appsv1.StatefulSetList
	if err := r.List(ctx, &workerStsList, client.InNamespace(lws.Namespace), client.MatchingLabels{
		leaderworkerset.SetNameLabelKey: lws.Name,
		leaderworkerset.RoleLabelKey:    leaderworkerset.RoleWorker,
	}); err != nil {
		return err
	}
	propagation := metav1.DeletePropagationForeground
	// This list is namespace-scoped. Reuse owner lookups only for this cleanup pass.
	replicaSets := make(map[string]*appsv1.ReplicaSet)
	for i := range workerStsList.Items {
		sts := &workerStsList.Items[i]
		if sts.DeletionTimestamp != nil {
			continue
		}
		// Labels narrow the search; the owner chain determines what we may delete.
		owned, err := r.workerStatefulSetOwnedByLWS(ctx, sts, lws, replicaSets)
		if err != nil {
			return fmt.Errorf("checking owner of worker StatefulSet %s: %w", sts.Name, err)
		}
		if !owned {
			continue
		}
		if err := r.Delete(ctx, sts, &client.DeleteOptions{PropagationPolicy: &propagation}, client.Preconditions{UID: ptr.To(sts.UID)}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// Follow the native owner chain, checking UIDs as well as names. If an owner is
// already gone, leave its workers to garbage collection instead of guessing.
func (r *LeaderWorkerSetReconciler) workerStatefulSetOwnedByLWS(ctx context.Context, workers *appsv1.StatefulSet, lws *leaderworkerset.LeaderWorkerSet, replicaSets map[string]*appsv1.ReplicaSet) (bool, error) {
	parents := []client.Object{&corev1.Pod{}, &appsv1.StatefulSet{}}
	if lws.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash {
		parents = []client.Object{&corev1.Pod{}, &appsv1.ReplicaSet{}, &appsv1.Deployment{}}
	}
	var child client.Object = workers
	for _, parent := range parents {
		ref := metav1.GetControllerOf(child)
		if ref == nil || ref.UID == "" {
			return false, nil
		}
		gvk, err := apiutil.GVKForObject(parent, r.Scheme)
		if err != nil {
			return false, err
		}
		if ref.APIVersion != gvk.GroupVersion().String() || ref.Kind != gvk.Kind {
			return false, nil
		}
		key := client.ObjectKey{Namespace: workers.Namespace, Name: ref.Name}
		if rs, isReplicaSet := parent.(*appsv1.ReplicaSet); isReplicaSet {
			cached, found := replicaSets[ref.Name]
			if !found {
				if err := r.Get(ctx, key, rs); err != nil {
					if !apierrors.IsNotFound(err) {
						return false, err
					}
					rs = nil // Remember missing owners too, until the next cleanup pass.
				}
				cached = rs
				replicaSets[ref.Name] = cached
			}
			if cached == nil {
				return false, nil
			}
			parent = cached
		} else if err := r.Get(ctx, key, parent); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if parent.GetUID() != ref.UID {
			return false, nil
		}
		child = parent
	}
	ref := metav1.GetControllerOf(child)
	return ref != nil && ref.APIVersion == apiGVStr && ref.Kind == "LeaderWorkerSet" &&
		ref.Name == lws.Name && lws.UID != "" && ref.UID == lws.UID, nil
}
