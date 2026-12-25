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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	appsapplyv1 "k8s.io/client-go/applyconfigurations/apps/v1"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	metaapplyv1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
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
	acceleratorutils "sigs.k8s.io/lws/pkg/utils/accelerators"
	controllerutils "sigs.k8s.io/lws/pkg/utils/controller"
	podutils "sigs.k8s.io/lws/pkg/utils/pod"
	revisionutils "sigs.k8s.io/lws/pkg/utils/revision"
	statefulsetutils "sigs.k8s.io/lws/pkg/utils/statefulset"
)

// PodReconciler reconciles a LeaderWorkerSet object
type PodReconciler struct {
	client.Client
	apiReader         client.Reader // live LWS read after a restart-budget conflict, and the live leader check
	Scheme            *runtime.Scheme
	Record            events.EventRecorder
	SchedulerProvider schedulerprovider.SchedulerProvider
	counted           countedLeaders
}

// countedLeaders remembers the leader pods each metric has counted. A
// reconcile working from a lagging cache can act on a leader again, for
// example delete a leader that is already terminating: the event repeats, the
// count must not. Entries only need to outlive the cache lag. Each one follows
// a write to the leader pod, so the client rate limit caps how fast they are
// added: 4096 entries last at least 7s at the default QPS and burst of 500.
type countedLeaders struct {
	mu   sync.Mutex
	seen *lru.Cache
}

// first reports whether metric has not counted the leader pod uid yet, and
// records it.
func (c *countedLeaders) first(metric string, uid types.UID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = lru.New(4096)
	}
	key := metric + "/" + string(uid)
	if _, found := c.seen.Get(key); found {
		return false
	}
	c.seen.Add(key, nil)
	return true
}

// podReconcileRequest keeps the identity and snapshot of a deleted Pod in the
// workqueue. A StatefulSet can create a replacement with the same namespace
// and name before reconciliation starts, so a namespaced name alone is
// insufficient.
type podReconcileRequest struct {
	types.NamespacedName
	UID        types.UID
	DeletedPod *corev1.Pod
}

func podReconcileRequestForPod(pod *corev1.Pod, deleted bool) podReconcileRequest {
	request := podReconcileRequest{
		NamespacedName: client.ObjectKeyFromObject(pod),
		UID:            pod.UID,
	}
	if deleted {
		request.DeletedPod = pod.DeepCopy()
		if request.DeletedPod.DeletionTimestamp == nil {
			deletionTimestamp := metav1.Now()
			request.DeletedPod.DeletionTimestamp = &deletionTimestamp
		}
	}
	return request
}

func NewPodReconciler(client client.Client, schema *runtime.Scheme, record events.EventRecorder, sp schedulerprovider.SchedulerProvider) *PodReconciler {
	return &PodReconciler{Client: client, Scheme: schema, Record: record, SchedulerProvider: sp}
}

//+kubebuilder:rbac:groups="",resources=events,verbs=create;watch;update;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
//+kubebuilder:rbac:groups=core,resources=pods,verbs=delete;get;list;patch;update;watch
//+kubebuilder:rbac:groups=core,resources=pods/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=core,resources=pods/finalizers,verbs=update
//+kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch;update;patch

func mergeResult(r1, r2 ctrl.Result) ctrl.Result {
	res := ctrl.Result{
		Requeue: r1.Requeue || r2.Requeue,
	}
	if r1.RequeueAfter > 0 && r2.RequeueAfter > 0 {
		if r1.RequeueAfter < r2.RequeueAfter {
			res.RequeueAfter = r1.RequeueAfter
		} else {
			res.RequeueAfter = r2.RequeueAfter
		}
	} else if r1.RequeueAfter > 0 {
		res.RequeueAfter = r1.RequeueAfter
	} else {
		res.RequeueAfter = r2.RequeueAfter
	}
	return res
}

func (r *PodReconciler) reconcilePod(ctx context.Context, req podReconcileRequest) (ctrl.Result, error) {
	var pod corev1.Pod
	if req.DeletedPod != nil {
		// A leader delete event arrives after its finalizers have been released.
		// Replaying recovery from that snapshot could reset the budget or release
		// worker finalizers for a replacement group with the same name/revision.
		// Deleted workers still need restart-policy handling below.
		if podutils.LeaderPod(*req.DeletedPod) {
			return ctrl.Result{}, nil
		}
		pod = *req.DeletedPod.DeepCopy()
	} else if err := r.Get(ctx, req.NamespacedName, &pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	log := ctrl.LoggerFrom(ctx).WithValues("pod", klog.KObj(&pod))
	ctx = ctrl.LoggerInto(ctx, log)

	// get the leaderWorkerSet name
	lwsName := pod.Labels[leaderworkerset.SetNameLabelKey]
	if lwsName == "" {
		return ctrl.Result{}, errors.New("leaderworkerset.sigs.k8s.io/name label is unexpected missing")
	}
	if _, exist := pod.Labels[leaderworkerset.WorkerIndexLabelKey]; !exist {
		return ctrl.Result{}, errors.New("leaderworkerset.sigs.k8s.io/worker-index label is unexpected missing")
	}
	// get the leaderWorkerSet object
	var leaderWorkerSet leaderworkerset.LeaderWorkerSet
	if err := r.Get(ctx, types.NamespacedName{Name: lwsName, Namespace: pod.Namespace}, &leaderWorkerSet); err != nil {
		if apierrors.IsNotFound(err) {
			// The LWS may disappear before its terminating Pods. Release our
			// finalizers so garbage collection can finish without the LWS.
			if podutils.LeaderPod(pod) {
				if r.isParallelPodTermination(&pod, nil) && pod.DeletionTimestamp != nil {
					if err := r.deleteWorkerStatefulSetIfExists(ctx, &pod); err != nil {
						return ctrl.Result{}, err
					}
				}
				return ctrl.Result{}, r.removeGroupRestartBudgetFinalizersForGroup(ctx, &pod)
			}
			return ctrl.Result{}, r.removePodGroupRestartBudgetFinalizer(ctx, &pod)
		}
		return ctrl.Result{}, err
	}
	// LWS deletion is workload teardown, not a restart-policy event or recovery
	// of an exhausted group. Release budget finalizers before handleRestartPolicy,
	// without clearing restart accounting or creating a replacement group.
	if leaderWorkerSet.DeletionTimestamp != nil {
		if podutils.LeaderPod(pod) {
			if r.isParallelPodTermination(&pod, &leaderWorkerSet) && pod.DeletionTimestamp != nil {
				if err := r.deleteWorkerStatefulSetIfExists(ctx, &pod); err != nil {
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{}, r.removeGroupRestartBudgetFinalizersForGroup(ctx, &pod)
		}
		return ctrl.Result{}, r.removePodGroupRestartBudgetFinalizer(ctx, &pod)
	}
	if podutils.LeaderPod(pod) && pod.DeletionTimestamp != nil && r.isParallelPodTermination(&pod, &leaderWorkerSet) {
		if err := r.deleteWorkerStatefulSetIfExists(ctx, &pod); err != nil {
			return ctrl.Result{}, err
		}
	}
	if podutils.LeaderPod(pod) && pod.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
		teardown, err := r.groupLifecycleTeardownRequested(ctx, &leaderWorkerSet, &pod)
		if err != nil {
			return ctrl.Result{}, err
		}
		if teardown {
			return ctrl.Result{}, r.removeGroupRestartBudgetFinalizersForGroup(ctx, &pod)
		}
		if pod.DeletionTimestamp != nil && pod.Annotations[leaderworkerset.GroupRestartBudgetRecoverAnnotationKey] == "true" {
			if err := r.clearGroupRestartCount(ctx, &leaderWorkerSet, &pod); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, r.removeGroupRestartBudgetFinalizersForGroup(ctx, &pod)
		}
		if pod.DeletionTimestamp != nil {
			return ctrl.Result{}, nil
		}
		_, err = r.terminateExhaustedGroup(ctx, &leaderWorkerSet, &pod)
		return ctrl.Result{}, err
	}
	if podutils.LeaderPod(pod) && pod.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	// Worker Pods need no reconciliation unless they triggered restart-policy
	// handling or their group has a pending recreation. Avoid looking up a
	// ControllerRevision on routine worker updates.
	if !podutils.LeaderPod(pod) && !podutils.ContainerRestarted(pod) && !podutils.PodDeleted(pod) {
		leaderPodName := pod.Annotations[leaderworkerset.LeaderPodNameAnnotationKey]
		if leaderPodName == "" {
			leaderPodName, _ = statefulsetutils.GetParentNameAndOrdinal(pod.Name)
		}
		if leaderPodName == "" {
			return ctrl.Result{}, nil
		}
		var leader corev1.Pod
		if err := r.Get(ctx, types.NamespacedName{Name: leaderPodName, Namespace: pod.Namespace}, &leader); err != nil {
			// A missing leader means the group this worker belonged to is gone,
			// so there is nothing to drive. Any other error is transient and
			// must be retried rather than reported as a successful reconcile,
			// matching how handleRestartPolicy reads the leader.
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if leader.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] == "" {
			return ctrl.Result{}, nil
		}
	}

	// RestartPolicy is part of the revisioned LeaderWorkerTemplate. Resolve the
	// Pod's revision before handling failures so an old group keeps its original
	// restart behavior until its rolling-update turn. ApplyRevision preserves
	// live-only fields such as maxGroupRestarts.
	revision, err := revisionutils.GetRevision(ctx, r.Client, &leaderWorkerSet, revisionutils.GetRevisionKey(&pod))
	if err != nil {
		log.Error(err, "Getting lws revisions")
		return ctrl.Result{}, err
	}
	groupLws := &leaderWorkerSet
	if revision != nil {
		if groupLws, err = revisionutils.ApplyRevision(&leaderWorkerSet, revision); err != nil {
			return ctrl.Result{}, err
		}
	}

	leaderDeleted, policyResult, err := r.handleRestartPolicy(ctx, pod, *groupLws)
	backoffResult := policyResult.Result
	if err != nil {
		return ctrl.Result{}, err
	}
	if leaderDeleted {
		return ctrl.Result{}, nil
	}

	// worker pods' reconciliation is only done to handle restart policy
	if !podutils.LeaderPod(pod) {
		return backoffResult, nil
	}

	// validate leader's annotations to prevent infinite StatefulSet creation loops
	// see issue: https://github.com/kubernetes-sigs/lws/issues/391
	if pod.Annotations[leaderworkerset.LeaderPodNameAnnotationKey] != "" {
		errMsg := fmt.Sprintf("leader pod %s/%s contains mistake annotation '%s': requires Kubernetes ≥v1.27 or v1.26 with StatefulSetStartOrdinal feature",
			pod.Namespace,
			pod.Name,
			leaderworkerset.LeaderPodNameAnnotationKey)
		log.Error(errors.New(errMsg), "validate leader's annotations")
		r.Record.Eventf(&leaderWorkerSet, &pod, corev1.EventTypeWarning, FailedCreate, Create, "%s", errMsg)
		return ctrl.Result{}, nil
	}

	// if it's not leader pod or leader pod is being deleted, we should not create the worker statefulset or headless service
	// this is critical to avoid race condition in all-or-nothing restart where resources may be created
	// when the leader pod is being deleted
	if pod.DeletionTimestamp != nil {
		log.V(2).Info("skip creating worker sts and headless service since the leader pod is being deleted")
		return ctrl.Result{}, nil
	}
	if podutils.PodTerminal(pod) {
		// Never provision group resources for a terminal leader. In Hash mode,
		// the Deployment's ReplicaSet treats Failed/Succeeded leaders as inactive
		// and spawns a gated replacement without deleting the terminal Pod.
		// Unless restartBackoff is deferring recreation, delete the terminal Hash
		// leader so its workers are torn down and the replacement can be admitted
		// (matching how a StatefulSet deletes a terminal Ordinal leader when
		// handleRestartPolicy does not act, e.g., under None or before a
		// RecreateGroupAfterStart group has started).
		if leaderWorkerSet.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash && backoffResult.IsZero() &&
			!policyResult.frozen && pod.Annotations[leaderworkerset.GroupFreezeAnnotationKey] != "true" {
			if err := r.deleteTerminalHashLeader(ctx, &leaderWorkerSet, &pod); err != nil {
				return ctrl.Result{}, err
			}
		}
		return backoffResult, nil
	}

	// Existing groups can record their workers even if the leader is
	// currently unready. Worker creation and startup events enqueue this
	// leader when a newly created group is ready to record.
	if revision != nil && backoffResult.IsZero() {
		if err := r.recordWorkerUIDs(ctx, &pod, groupLws); err != nil {
			return ctrl.Result{}, err
		}
	}

	if podutils.HasSchedulingGate(&pod, leaderworkerset.GroupReplacementSchedulingGate) {
		outdated, err := r.isOutdatedGatedHashLeader(ctx, &pod, &leaderWorkerSet)
		if err != nil {
			return ctrl.Result{}, err
		}
		if outdated {
			log.V(2).Info("Deferring gated leader from outdated revision before creating group resources")
			return mergeResult(ctrl.Result{RequeueAfter: groupReplacementRequeueDelay}, backoffResult), nil
		}
	}

	if groupLws.Spec.NetworkConfig != nil && *groupLws.Spec.NetworkConfig.SubdomainPolicy == leaderworkerset.SubdomainUniquePerReplica {
		// The per-replica service is named after the leader's subdomain: the pod
		// name in ordinal mode, a group key derived name in hash mode. A stale or
		// terminating service short-circuits the rest of the reconcile, so no
		// group resources are created until the network identity is usable.
		if err := controllerutils.CreateHeadlessServiceIfNotExists(ctx, r.Client, r.Scheme, &leaderWorkerSet, pod.Spec.Subdomain, map[string]string{leaderworkerset.SetNameLabelKey: leaderWorkerSet.Name, leaderworkerset.GroupIndexLabelKey: pod.Labels[leaderworkerset.GroupIndexLabelKey]}, &pod); err != nil {
			return ctrl.Result{}, err
		}
	}

	// The leaf PodGroup has to exist before any member pod can be scheduled.
	// With groupIdentity Hash the group key is only known once admission has
	// stamped this leader pod, so its PodGroups are created here, ahead of the
	// gate that keeps the leader unschedulable.
	if r.SchedulerProvider != nil {
		err = r.SchedulerProvider.CreatePodGroupIfNotExists(ctx, groupLws, &pod)
		if err != nil {
			if errors.Is(err, schedulerprovider.ErrUnexpectedPodGroupOwner) {
				r.Record.Eventf(&pod, &leaderWorkerSet, corev1.EventTypeWarning, UnexpectedPodGroupOwner, Create, "%s", err.Error())
			}
			// Return transient errors too, so controller-runtime retries with backoff
			// if garbage collection is delayed or blocked by a finalizer.
			return ctrl.Result{}, err
		}
	} else if groupLws.Spec.Scheduling != nil {
		// The scheduler provider is loaded from config at startup, so retrying
		// cannot succeed until the manager restarts, which re-queues every pod.
		// Surface the problem and stop; the LWS controller drains the object.
		r.Record.Eventf(&pod, &leaderWorkerSet, corev1.EventTypeWarning, schedulerprovider.ReasonUnsupportedProviderCapability, Create,
			"spec.scheduling requires a configured scheduler provider")
		return ctrl.Result{}, nil
	}

	if features.Enabled(features.AutoComputeDomain) && computedomain.LWSNeedsReplicaDomain(groupLws) {
		if err := computedomain.EnsureReplicaComputeDomain(ctx, r.Client, groupLws, &pod); err != nil {
			reason := FailedCreate
			if errors.Is(err, computedomain.ErrUnexpectedComputeDomainOwner) {
				reason = UnexpectedComputeDomainOwner
			}
			r.Record.Eventf(&pod, &leaderWorkerSet, corev1.EventTypeWarning, reason, Create, "%s", err.Error())
			return ctrl.Result{}, err
		}
	}

	// While the leader is gated, only the group's scheduling prerequisites exist:
	// the per-replica service and the leaf PodGroup are in place before the gate
	// is lifted, but the worker statefulset waits for the group to be admitted.
	// The requeue is a fallback for the leader deletion watch in SetupWithManager.
	if podutils.HasSchedulingGate(&pod, leaderworkerset.GroupReplacementSchedulingGate) {
		admitted, err := r.reconcileGroupReplacementGate(ctx, &pod, &leaderWorkerSet)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !admitted {
			return mergeResult(ctrl.Result{RequeueAfter: groupReplacementRequeueDelay}, backoffResult), nil
		}
	}

	// Once size = 1, no need to create worker statefulSets. Honor the leader's
	// stamped size when its ControllerRevision has not been observed yet.
	groupSize := int(ptr.Deref(groupLws.Spec.LeaderWorkerTemplate.Size, 1))
	if revision == nil {
		groupSize = podGroupSize(&pod, ptr.Deref(groupLws.Spec.LeaderWorkerTemplate.Size, 1))
	}
	if groupSize == 1 {
		return backoffResult, nil
	}

	hashIdentity := leaderWorkerSet.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash

	// logic for handling leader pod
	if leaderWorkerSet.Spec.StartupPolicy == leaderworkerset.LeaderReadyStartupPolicy {
		leaderStarted := podutils.IsPodReady(&pod)
		if hashIdentity {
			// With hash identity, full pod readiness includes the group-ready gate,
			// which in turn waits for the workers. Gate worker creation on container
			// readiness instead to avoid a deadlock.
			leaderStarted = podutils.ContainersReady(&pod)
		}
		if !leaderStarted {
			log.V(2).Info("defer the creation of the worker statefulset because leader pod is not ready.")
			return backoffResult, nil
		}
	}
	if revision == nil {
		log.V(2).Info(fmt.Sprintf("Revision has not been created yet, requeing reconciler for pod %s", pod.Name))
		return mergeResult(ctrl.Result{Requeue: true, RequeueAfter: time.Second}, backoffResult), nil
	}
	// Leader pods always have a DNS identity: the statefulset controller
	// assigns it in ordinal mode, admission in hash mode. The worker statefulset
	// service name and the leader address stamped on its template derive from it.
	if pod.Spec.Hostname == "" || pod.Spec.Subdomain == "" {
		return ctrl.Result{}, fmt.Errorf("leader pod %s/%s has no hostname or subdomain", pod.Namespace, pod.Name)
	}
	statefulSet, err := constructWorkerStatefulSetApplyConfiguration(pod, *groupLws)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Workers reach the leader through its DNS name, stamped on the worker
	// statefulset template so pod admission can inject LWS_LEADER_ADDRESS
	// without recomputing it.
	templateAnnotations := map[string]string{
		leaderworkerset.LeaderAddressAnnotationKey: fmt.Sprintf("%s.%s.%s", pod.Spec.Hostname, pod.Spec.Subdomain, pod.Namespace),
	}
	if hashIdentity {
		templateAnnotations[leaderworkerset.GroupIdentityAnnotationKey] = string(leaderworkerset.GroupIdentityHash)
	}
	statefulSet.Spec.Template.WithAnnotations(templateAnnotations)

	// if exclusive placement is enabled but leader pod is not scheduled, don't create the worker sts
	// The key comes from the leader pod, not the LeaderWorkerSet: a group on an
	// old revision keeps the placement it started with while a rollout moves the
	// value between the annotation and the placementPolicy field.
	if topologyKey := pod.Annotations[leaderworkerset.ExclusiveKeyAnnotationKey]; topologyKey != "" {
		// check if the leader pod is scheduled.
		if pod.Spec.NodeName == "" {
			log.V(2).Info(fmt.Sprintf("Pod %q is not scheduled yet", pod.Name))
			return backoffResult, nil
		}
		if err := r.setNodeSelectorForWorkerPods(ctx, &pod, statefulSet, topologyKey); err != nil {
			log.Error(err, "setting node selector for worker pods")
			return ctrl.Result{}, err
		}
	}

	if err := setControllerReferenceWithStatefulSet(&pod, statefulSet, r.Scheme); err != nil {
		log.Error(err, "Setting controller reference.")
		return ctrl.Result{}, err
	}

	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(statefulSet)
	if err != nil {
		return ctrl.Result{}, err
	}
	workerStatefulSet := &unstructured.Unstructured{
		Object: obj,
	}

	workerStsReady := false
	var workerSts appsv1.StatefulSet
	err = r.Get(ctx, types.NamespacedName{Name: workerStatefulSetName(&pod), Namespace: leaderWorkerSet.Namespace}, &workerSts)
	if err == nil && workerSts.DeletionTimestamp != nil && !metav1.IsControlledBy(&workerSts, &pod) {
		log.V(2).Info("waiting for old worker statefulset to be completely deleted before creating a new one", "workerSts", workerSts.Name)
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if err == nil && hashIdentity && !metav1.IsControlledBy(&workerSts, &pod) {
		// Two groups whose keys share an 8 character prefix get the same host name.
		err = fmt.Errorf("worker statefulset %s/%s is not controlled by leader pod %s", workerSts.Namespace, workerSts.Name, pod.Name)
		r.Record.Eventf(&leaderWorkerSet, &pod, corev1.EventTypeWarning, FailedCreate, Create, "%s", err.Error())
		return ctrl.Result{}, err
	}
	if err != nil {
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		if err = r.Create(ctx, workerStatefulSet); err != nil {
			if client.IgnoreAlreadyExists(err) != nil {
				r.Record.Eventf(&leaderWorkerSet, &pod, corev1.EventTypeWarning, FailedCreate, Create, "Failed to create worker statefulset for leader pod %s: %v", pod.Name, err)
				return ctrl.Result{}, err
			}
			return backoffResult, nil
		}
		r.Record.Eventf(&leaderWorkerSet, &pod, corev1.EventTypeNormal, GroupsProgressing, Create, "Created worker statefulset for leader pod %s", pod.Name)
	} else {
		recreated, err := r.recreateGroupSplitByUpgrade(ctx, &leaderWorkerSet, &pod, &workerSts)
		if err != nil || recreated {
			return ctrl.Result{}, err
		}
		workerStsReady = statefulsetutils.StatefulsetReady(workerSts)
	}

	if hashIdentity {
		// Maintain the group-ready readiness gate so Deployment rollout pacing
		// counts whole groups instead of bare leader pods.
		if err := r.syncGroupReadyCondition(ctx, &pod, workerStsReady); err != nil {
			return ctrl.Result{}, err
		}
	}
	log.V(2).Info("Worker Reconcile completed.")
	return backoffResult, nil
}

// recreateGroupSplitByUpgrade recreates the group of leader if an LWS upgrade
// split it across PodGroups, and reports whether it did.
//
// While an upgrade rolls out, the pod webhook of this version can admit a
// leader whose worker statefulset is then created by the controller of the
// previous version. The leader joins the PodGroups of its group incarnation,
// see schedulerprovider.GroupWorkloadName, but the previous version stamps the
// plain workload name on the worker template, so the workers join other
// PodGroups, which may not even exist. Under a replica level gang neither side
// can ever reach its minimum count. The group is recreated by deleting the
// leader, as handleRestartPolicy does, without counting against the restart
// budget since nothing failed. Once a worker is scheduled the group is left
// alone: its PodGroups admit the workers without the leader, and the workload
// may be running already.
func (r *PodReconciler) recreateGroupSplitByUpgrade(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod, workerSts *appsv1.StatefulSet) (bool, error) {
	workloadName := schedulerprovider.KubernetesWorkloadName(lws)
	if workerSts.DeletionTimestamp != nil || !metav1.IsControlledBy(workerSts, leader) ||
		workerSts.Spec.Template.Annotations[schedulerprovider.WorkloadNameAnnotationKey] != workloadName ||
		schedulerprovider.GroupWorkloadName(lws, leader) == workloadName {
		return false, nil
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(leader.Namespace), client.MatchingLabels{
		leaderworkerset.SetNameLabelKey:    lws.Name,
		leaderworkerset.GroupIndexLabelKey: leader.Labels[leaderworkerset.GroupIndexLabelKey],
	}); err != nil {
		return false, err
	}
	for i := range pods.Items {
		if metav1.IsControlledBy(&pods.Items[i], workerSts) && pods.Items[i].Spec.NodeName != "" {
			return false, nil
		}
	}
	propagation := metav1.DeletePropagationForeground
	if err := r.Delete(ctx, leader, &client.DeleteOptions{
		PropagationPolicy: &propagation,
		Preconditions:     &metav1.Preconditions{UID: &leader.UID},
	}); err != nil {
		// The leader is gone or has been replaced already.
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			return true, nil
		}
		return false, err
	}
	r.Record.Eventf(lws, leader, corev1.EventTypeNormal, "RecreateGroup", Delete,
		"Worker statefulset %s was created by a previous LWS version and its workers do not join the PodGroups of leader pod %s, deleted the leader pod to recreate group %s",
		workerSts.Name, leader.Name, leader.Labels[leaderworkerset.GroupIndexLabelKey])
	if r.counted.first("recreation", leader.UID) {
		metrics.GroupRecreated(lws.Namespace, lws.Name, metrics.GroupRecreateReasonUpgradeSplit)
	}
	return true, nil
}

// syncGroupReadyCondition patches the leader pod's group-ready condition to match
// the readiness of its worker statefulset.
func (r *PodReconciler) syncGroupReadyCondition(ctx context.Context, pod *corev1.Pod, ready bool) error {
	status := corev1.ConditionFalse
	reason := "WorkerStatefulSetNotReady"
	if ready {
		status = corev1.ConditionTrue
		reason = "WorkerStatefulSetReady"
	}
	if _, existing := podutils.GetPodCondition(&pod.Status, leaderworkerset.GroupReadyConditionType); existing != nil && existing.Status == status {
		return nil
	}
	newPod := pod.DeepCopy()
	condition := corev1.PodCondition{
		Type:               leaderworkerset.GroupReadyConditionType,
		Status:             status,
		Reason:             reason,
		LastTransitionTime: metav1.Now(),
	}
	if idx, _ := podutils.GetPodCondition(&newPod.Status, leaderworkerset.GroupReadyConditionType); idx >= 0 {
		newPod.Status.Conditions[idx] = condition
	} else {
		newPod.Status.Conditions = append(newPod.Status.Conditions, condition)
	}
	// A strategic merge patch merges conditions by type. A JSON merge patch
	// would replace the whole list with this copy's, and remove conditions the
	// kubelet wrote since the copy was read, such as Ready.
	return r.Status().Patch(ctx, newPod, client.StrategicMergeFrom(pod))
}

type restartPolicyResult struct {
	ctrl.Result
	frozen bool
}

func (r *PodReconciler) handleRestartPolicy(ctx context.Context, pod corev1.Pod, leaderWorkerSet leaderworkerset.LeaderWorkerSet) (bool, restartPolicyResult, error) {
	log := ctrl.LoggerFrom(ctx)
	policy := leaderWorkerSet.Spec.LeaderWorkerTemplate.RestartPolicy
	if !restartPolicyTracksWorkerUIDs(policy) {
		return false, restartPolicyResult{}, nil
	}

	isLeader := podutils.LeaderPod(pod)
	var leader corev1.Pod
	if isLeader {
		// Re-read the leader pod to ensure we use the latest annotations/status.
		if err := r.Get(ctx, client.ObjectKeyFromObject(&pod), &leader); err != nil {
			// The leader is already gone, so the recreate it belonged to is done.
			return true, restartPolicyResult{}, client.IgnoreNotFound(err)
		}
		if leader.UID != pod.UID {
			// A same-name replacement leader already exists; do not act on it on
			// behalf of the previous group.
			return false, restartPolicyResult{}, nil
		}
	} else {
		// Prefer the annotation over name parsing: with hash identity the leader
		// name is not ordinal-derived.
		leaderPodName := pod.Annotations[leaderworkerset.LeaderPodNameAnnotationKey]
		if leaderPodName == "" {
			var ordinal int
			leaderPodName, ordinal = statefulsetutils.GetParentNameAndOrdinal(pod.Name)
			if ordinal == -1 {
				return false, restartPolicyResult{}, fmt.Errorf("parsing pod name for pod %s", pod.Name)
			}
		}
		if err := r.Get(ctx, types.NamespacedName{Name: leaderPodName, Namespace: pod.Namespace}, &leader); err != nil {
			// If the error is not found, it is likely caused by the fact that the leader was deleted but the worker statefulset
			// deletion hasn't deleted all the worker pods
			return false, restartPolicyResult{}, client.IgnoreNotFound(err)
		}
	}

	isRecreatePending := leader.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] != ""
	// A non-gated Hash leader in PodFailed has already been abandoned by its
	// ReplicaSet, which spawns a gated replacement waiting on this slot.
	hashFailedLeader := isLeader &&
		leaderWorkerSet.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash &&
		podutils.PodFailed(leader) &&
		!podutils.HasSchedulingGate(&leader, leaderworkerset.GroupReplacementSchedulingGate)

	var workerLoss *workerUIDLoss
	if !isRecreatePending && !hashFailedLeader && !podutils.ContainerRestarted(pod) && !podutils.PodDeleted(pod) {
		if !isLeader {
			return false, restartPolicyResult{}, nil
		}
		var err error
		workerLoss, err = r.detectWorkerUIDLoss(ctx, &leader)
		if err != nil || workerLoss == nil {
			return false, restartPolicyResult{}, err
		}
	}

	if !isLeader {
		// Different revision key means that this pod will be deleted soon and alternative will be created with the matching key
		if revisionutils.GetRevisionKey(&leader) != revisionutils.GetRevisionKey(&pod) {
			return false, restartPolicyResult{}, nil
		}
		// Ignore worker pods from a stale worker StatefulSet (or test-owned direct pod) so
		// background deletion of the previous group does not recreate the replacement leader again.
		currentGroupWorkerPod, err := r.workerPodBelongsToLeader(ctx, pod, leader)
		if err != nil {
			return false, restartPolicyResult{}, err
		}
		if !currentGroupWorkerPod {
			return false, restartPolicyResult{}, nil
		}
	}

	var freshLWS leaderworkerset.LeaderWorkerSet
	if err := r.Get(ctx, client.ObjectKeyFromObject(&leaderWorkerSet), &freshLWS); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, restartPolicyResult{}, err
		}
		// The LWS disappeared after the caller read it. Release any retained
		// Pods and stop here; the stale LWS must not trigger group recreation.
		return true, restartPolicyResult{}, r.releaseGroupRestartBudgetFinalizers(ctx, &pod, &leader)
	}
	leaderWorkerSet = freshLWS
	if leaderWorkerSet.DeletionTimestamp != nil {
		return true, restartPolicyResult{}, r.releaseGroupRestartBudgetFinalizers(ctx, &pod, &leader)
	}
	// if the leader pod is being deleted, we don't need to send deletion requests
	if leader.DeletionTimestamp != nil {
		return true, restartPolicyResult{}, nil
	}
	// An exhausted group is terminated once and then held by Pod finalizers until
	// explicit recovery or workload teardown.
	if leader.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
		deleted, err := r.terminateExhaustedGroup(ctx, &leaderWorkerSet, &leader)
		return deleted, restartPolicyResult{}, err
	}
	// A frozen group is left exactly as it is, so that its processes, devices
	// and network state survive for inspection: no recreation, no restart
	// budget charge, and no backoff timer. This runs after the checks above so
	// that freezing cannot hold back a teardown the user already asked for.
	if leader.Annotations[leaderworkerset.GroupFreezeAnnotationKey] == "true" {
		r.recordGroupFrozen(&leaderWorkerSet, &leader)
		return false, restartPolicyResult{frozen: true}, nil
	}
	maxGroupRestarts := leaderWorkerSet.Spec.LeaderWorkerTemplate.MaxGroupRestarts
	restartBackoff := leaderWorkerSet.Spec.LeaderWorkerTemplate.RestartBackoff
	alreadyCharged := false
	if maxGroupRestarts != nil || restartBackoff != nil {
		charged, err := parseGroupRestartChargedLeaders(leaderWorkerSet.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey])
		if err != nil {
			return false, restartPolicyResult{}, fmt.Errorf("reading charged leader for %s: %w", leader.Name, err)
		}
		uid, found := charged[groupRestartCountKey(&leader)]
		alreadyCharged = found && uid == chargedLeaderToken(leader.UID)
	}

	// RecreateGroupAfterStart only defers a new recreation, so it runs after the
	// checks above: a terminating or exhausted group must not be held by it. A
	// recreation that is already pending backoff passed this guard when it was
	// decided, so it is not checked again.
	if requiresStartedGroup(policy, &leaderWorkerSet) && !isRecreatePending && !alreadyCharged {
		if workerLoss != nil {
			// The record describes the original members. A replacement may
			// remain unschedulable until the group is recreated.
			if !workerLoss.record.started {
				return false, restartPolicyResult{}, nil
			}
		} else {
			// Old groups keep their original size during a rollout that changes it.
			groupSize := podGroupSize(&pod, int32(podGroupSize(&leader, ptr.Deref(leaderWorkerSet.Spec.LeaderWorkerTemplate.Size, 1))))
			startState, unschedulablePod, err := r.groupStartState(ctx, leader, pod, groupSize)
			if err != nil {
				return false, restartPolicyResult{}, err
			}
			switch startState {
			case groupStarting:
				log.V(2).Info(fmt.Sprintf("Skipping group recreation because there is a pod pending: %s", pod.Name))
				return false, restartPolicyResult{}, nil
			case groupUnschedulable:
				// Keep waiting rather than recreate a group that cannot be placed, but say
				// why so that a group waiting on the scheduler does not look idle. This
				// runs after the ownership checks so that pods of a replaced group do not
				// report on the group that replaced them.
				r.Record.Eventf(&leaderWorkerSet, &pod, corev1.EventTypeWarning, GroupUnschedulable, Update,
					"Skipped recreating group %s because pod %s cannot be scheduled", pod.Labels[leaderworkerset.GroupIndexLabelKey], unschedulablePod)
				return false, restartPolicyResult{}, nil
			}
		}
	}
	// A configured restart budget or backoff is evaluated and charged against
	// the LWS for this decision. The cached fields gate the call so a default
	// workload skips chargeGroupRestart and avoids a second cached
	// LeaderWorkerSet read and annotation parse. When the informer observes
	// that either field was enabled, the next reconcile enforces it. Any
	// recreate-triggering failure contributes to the same counter.
	// A previous reconcile may have persisted the charge but failed to delete
	// the leader. Retry that deletion without charging, exhausting, or backing
	// off this same failure again, even if the Pod cache still shows it alive.
	if (maxGroupRestarts != nil || restartBackoff != nil) && !alreadyCharged {
		charge, err := r.chargeGroupRestart(ctx, &leaderWorkerSet, &leader)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true, restartPolicyResult{}, r.releaseGroupRestartBudgetFinalizers(ctx, &pod, &leader)
			}
			return false, restartPolicyResult{}, fmt.Errorf("updating group restart count for %s: %w", leader.Name, err)
		}
		switch charge.action {
		case groupRestartActionDeleting:
			return true, restartPolicyResult{}, r.releaseGroupRestartBudgetFinalizers(ctx, &pod, &leader)
		case groupRestartActionStaleLeader:
			return true, restartPolicyResult{}, nil
		case groupRestartActionFrozen:
			r.recordGroupFrozen(&leaderWorkerSet, &leader)
			return false, restartPolicyResult{frozen: true}, nil
		case groupRestartActionExhausted:
			deleted, err := r.terminateExhaustedGroup(ctx, &leaderWorkerSet, &leader)
			return deleted, restartPolicyResult{}, err
		case groupRestartActionBackoff:
			log.V(2).Info("Backing off group recreation", "leader", leader.Name, "requeueAfter", charge.requeueAfter, "restartCount", charge.count)
			if leader.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] == "" {
				// Lock on resourceVersion so a same-name replacement Pod is never marked pending.
				patch := client.MergeFromWithOptions(leader.DeepCopy(), client.MergeFromWithOptimisticLock{})
				if leader.Annotations == nil {
					leader.Annotations = make(map[string]string)
				}
				leader.Annotations[leaderworkerset.GroupRecreatePendingAnnotationKey] = time.Now().Format(time.RFC3339)
				if err := r.Patch(ctx, &leader, patch); err != nil {
					return false, restartPolicyResult{}, err
				}
				r.Record.Eventf(&leaderWorkerSet, &leader, corev1.EventTypeNormal, GroupRestartBackoff, Update,
					"Backing off recreation of group %s for %v (restart count %d)",
					leader.Labels[leaderworkerset.GroupIndexLabelKey], charge.requeueAfter, charge.count)
				if r.counted.first("backoff", leader.UID) {
					metrics.GroupRestartBackedOff(leaderWorkerSet.Namespace, leaderWorkerSet.Name)
				}
			}
			return false, restartPolicyResult{Result: ctrl.Result{RequeueAfter: charge.requeueAfter}}, nil
		}
	}
	deletionOpt := metav1.DeletePropagationForeground
	if err := r.Delete(ctx, &leader, &client.DeleteOptions{
		PropagationPolicy: &deletionOpt,
		Preconditions:     &metav1.Preconditions{UID: &leader.UID},
	}); err != nil {
		// The cache can still show a leader that is gone or replaced. Never
		// delete a same-name replacement on behalf of the previous group, and
		// retain any charge just persisted so a concurrent restart is not under-counted.
		if !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return false, restartPolicyResult{}, err
		}
		return true, restartPolicyResult{}, nil
	}
	failedPodName := pod.Name
	if workerLoss != nil {
		failedPodName = workerLoss.missingWorkerName(&leader)
	}
	groupIndex := leader.Labels[leaderworkerset.GroupIndexLabelKey]
	if hashFailedLeader {
		r.Record.Eventf(&leaderWorkerSet, &leader, corev1.EventTypeNormal, "RecreateGroup", Delete,
			"Leader pod %s entered terminal phase %s, deleted leader pod to recreate group %s", leader.Name, leader.Status.Phase, groupIndex)
	} else if failedPodName != "" {
		r.Record.Eventf(&leaderWorkerSet, &leader, corev1.EventTypeNormal, "RecreateGroup", Delete,
			"Worker pod %s failed, deleted leader pod %s to recreate group %s", failedPodName, leader.Name, groupIndex)
	} else {
		r.Record.Eventf(&leaderWorkerSet, &leader, corev1.EventTypeNormal, "RecreateGroup", Delete,
			"Worker Pod UID record changed, deleted leader pod %s to recreate group %s", leader.Name, groupIndex)
	}
	if r.counted.first("recreation", leader.UID) {
		metrics.GroupRecreated(leaderWorkerSet.Namespace, leaderWorkerSet.Name, metrics.GroupRecreateReasonPodRestart)
	}
	return true, restartPolicyResult{}, nil
}

func (r *PodReconciler) recordGroupFrozen(lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod) {
	if r.counted.first("freeze", leader.UID) {
		r.Record.Eventf(lws, leader, corev1.EventTypeNormal, GroupFrozen, Update,
			"Skipped recreating group %s because leader pod %s is frozen",
			leader.Labels[leaderworkerset.GroupIndexLabelKey], leader.Name)
	}
}

// deleteTerminalHashLeader deletes a non-deleting terminal Hash leader Pod so
// its worker StatefulSet is torn down and the ReplicaSet's gated replacement
// leader can be admitted.
func (r *PodReconciler) deleteTerminalHashLeader(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod) error {
	propagation := metav1.DeletePropagationForeground
	if err := r.Delete(ctx, leader, &client.DeleteOptions{
		PropagationPolicy: &propagation,
		Preconditions:     &metav1.Preconditions{UID: &leader.UID},
	}); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			return nil
		}
		return err
	}
	r.Record.Eventf(lws, leader, corev1.EventTypeNormal, "RecreateGroup", Delete,
		"Leader pod %s entered terminal phase %s, deleted leader pod to clean up group %s",
		leader.Name, leader.Status.Phase, leader.Labels[leaderworkerset.GroupIndexLabelKey])
	return nil
}

// maxBackoffExponent prevents bit-shift overflow when computing base * (1 << count).
const maxBackoffExponent = 31

func computeBackoffDelay(backoff *leaderworkerset.RestartBackoff, count int32) time.Duration {
	baseSeconds := int64(leaderworkerset.DefaultRestartBackoffBaseSeconds)
	if backoff.BaseSeconds != nil && *backoff.BaseSeconds > 0 {
		baseSeconds = int64(*backoff.BaseSeconds)
	}
	capSeconds := int64(leaderworkerset.DefaultRestartBackoffCapSeconds)
	if backoff.CapSeconds != nil && *backoff.CapSeconds > 0 {
		capSeconds = int64(*backoff.CapSeconds)
	}
	if count < 0 {
		count = 0
	}
	if count >= maxBackoffExponent {
		return time.Duration(capSeconds) * time.Second
	}
	delaySeconds := baseSeconds * (int64(1) << count)
	if delaySeconds > capSeconds || delaySeconds <= 0 {
		return time.Duration(capSeconds) * time.Second
	}
	return time.Duration(delaySeconds) * time.Second
}

func parseGroupRestartCounts(raw string) (map[string]int32, error) {
	if raw == "" {
		return map[string]int32{}, nil
	}
	counts := map[string]int32{}
	if err := json.Unmarshal([]byte(raw), &counts); err != nil {
		return nil, err
	}
	if counts == nil {
		return nil, fmt.Errorf("invalid group restart counts: expected a JSON object")
	}
	for groupIndex, count := range counts {
		if count < 0 {
			return nil, fmt.Errorf("invalid group restart count for group %q: must be non-negative", groupIndex)
		}
	}
	return counts, nil
}

func groupRestartCountKey(leader *corev1.Pod) string {
	return fmt.Sprintf("%s/%s", revisionutils.GetRevisionKey(leader), leader.Labels[leaderworkerset.GroupIndexLabelKey])
}

// chargedLeaderToken retains 64 bits of a UID hash (16 hex characters).
// Tokens are compared only within the same revision/group; this keeps 4,000
// groups' count and token annotations around 221 KiB, with a collision
// probability of approximately 2^-64 per comparison between incarnations.
func chargedLeaderToken(uid types.UID) string {
	sum := sha256.Sum256([]byte(uid))
	return fmt.Sprintf("%x", sum[:8])
}

func parseGroupRestartChargedLeaders(raw string) (map[string]string, error) {
	if raw == "" {
		return map[string]string{}, nil
	}
	charged := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &charged); err != nil {
		return nil, err
	}
	if charged == nil {
		return nil, fmt.Errorf("invalid charged leaders: expected a JSON object")
	}
	return charged, nil
}

type groupRestartChargeAction int

const (
	groupRestartActionCharge groupRestartChargeAction = iota
	groupRestartActionExhausted
	groupRestartActionBackoff
	groupRestartActionDeleting
	groupRestartActionStaleLeader
	groupRestartActionFrozen
)

type groupRestartChargeResult struct {
	action       groupRestartChargeAction
	count        int32
	requeueAfter time.Duration
}

func (r *PodReconciler) liveReader() client.Reader {
	if r.apiReader != nil {
		return r.apiReader
	}
	return r.Client
}

// chargeGroupRestart evaluates maxGroupRestarts and restartBackoff inside the
// conflict-retry loop and records a new charge after liveReader confirms leader
// is still the live Pod. The LeaderWorkerSet is read from the cached client
// first; only a conflict retries through liveReader, so a group waiting in
// backoff does not GET the LWS from the API server on every worker update.
func (r *PodReconciler) chargeGroupRestart(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod) (groupRestartChargeResult, error) {
	key, countKey, token := client.ObjectKeyFromObject(lws), groupRestartCountKey(leader), chargedLeaderToken(leader.UID)
	var result groupRestartChargeResult
	err := mutateGroupRestartCountsWithReader(ctx, r.liveReader(), r.Client, key, func(latest *leaderworkerset.LeaderWorkerSet, counts map[string]int32, charged map[string]string) (bool, error) {
		result = groupRestartChargeResult{action: groupRestartActionCharge}
		if latest.DeletionTimestamp != nil {
			result = groupRestartChargeResult{action: groupRestartActionDeleting}
			return false, nil
		}
		maxGroupRestarts, restartBackoff := latest.Spec.LeaderWorkerTemplate.MaxGroupRestarts, latest.Spec.LeaderWorkerTemplate.RestartBackoff
		if (maxGroupRestarts == nil && restartBackoff == nil) || charged[countKey] == token {
			return false, nil
		}
		count := counts[countKey]
		if maxGroupRestarts != nil && count >= *maxGroupRestarts {
			result = groupRestartChargeResult{action: groupRestartActionExhausted}
			return false, nil
		}
		if restartBackoff != nil && !leader.CreationTimestamp.IsZero() {
			if rem := computeBackoffDelay(restartBackoff, count) - time.Since(leader.CreationTimestamp.Time); rem > 0 {
				result = groupRestartChargeResult{action: groupRestartActionBackoff, count: count, requeueAfter: rem}
				return false, nil
			}
		}
		var liveLeader corev1.Pod
		err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(leader), &liveLeader)
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
		if apierrors.IsNotFound(err) || liveLeader.UID != leader.UID || liveLeader.DeletionTimestamp != nil {
			result.action = groupRestartActionStaleLeader
			return false, nil
		}
		if liveLeader.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
			// The cached leader can still lack this annotation and carry an older
			// resourceVersion. terminateExhaustedGroup patches that object, so hand
			// it the live Pod and let the optimistic lock match.
			*leader = liveLeader
			result = groupRestartChargeResult{action: groupRestartActionExhausted}
			return false, nil
		}
		if liveLeader.Annotations[leaderworkerset.GroupFreezeAnnotationKey] == "true" {
			result.action = groupRestartActionFrozen
			return false, nil
		}
		// Note: When only restartBackoff is configured (without maxGroupRestarts),
		// this counter increases with each recreation without an upper bound.
		// This is expected; computeBackoffDelay caps exponentiation at maxBackoffExponent
		// and returns capSeconds for higher counts.
		counts[countKey], charged[countKey] = count+1, token
		result = groupRestartChargeResult{action: groupRestartActionCharge}
		return true, nil
	})
	return result, err
}

func (r *PodReconciler) markGroupRestartBudgetExhausted(ctx context.Context, leader *corev1.Pod) error {
	exhausted := leader.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true"
	if exhausted && controllerutil.ContainsFinalizer(leader, leaderworkerset.GroupRestartBudgetCleanupFinalizer) {
		return nil
	}
	// The leader comes from the cache, and an ordinal leader can already have
	// been replaced by a same-name Pod. Lock on the observed resourceVersion so
	// that a replacement, possibly on a newer revision with its own budget, is
	// never marked exhausted on behalf of the group it replaced.
	patch := client.MergeFromWithOptions(leader.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if leader.Annotations == nil {
		leader.Annotations = map[string]string{}
	}
	// Recovery must be an explicit action taken after exhaustion. Drop any stale
	// or pre-set signal when the group first enters the exhausted state.
	if !exhausted {
		delete(leader.Annotations, leaderworkerset.GroupRestartBudgetRecoverAnnotationKey)
	}
	leader.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] = "true"
	controllerutil.AddFinalizer(leader, leaderworkerset.GroupRestartBudgetCleanupFinalizer)
	return r.Patch(ctx, leader, patch)
}

func (r *PodReconciler) terminateExhaustedGroup(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod) (bool, error) {
	if err := r.markGroupRestartBudgetExhausted(ctx, leader); err != nil {
		return false, err
	}
	if err := r.addGroupRestartBudgetFinalizers(ctx, leader); err != nil {
		return false, err
	}
	if leader.DeletionTimestamp != nil {
		return true, nil
	}
	deletionOpt := metav1.DeletePropagationForeground
	if err := r.Delete(ctx, leader, &client.DeleteOptions{
		PropagationPolicy: &deletionOpt,
		Preconditions:     &metav1.Preconditions{UID: &leader.UID},
	}); err != nil {
		// The leader is gone or has been replaced already, which ends this
		// group either way. Never delete a same-name replacement on behalf of
		// the previous group.
		if !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return false, err
		}
		return true, nil
	}
	r.Record.Eventf(lws, leader, corev1.EventTypeWarning, "ReplicaRestartBudgetExceeded", Delete,
		"Restart budget exhausted; terminated group %s and stopped automatic recovery", leader.Labels[leaderworkerset.GroupIndexLabelKey])
	if r.counted.first("exhausted", leader.UID) {
		metrics.GroupRestartBudgetExhausted(lws.Namespace, lws.Name)
	}
	return true, nil
}

func (r *PodReconciler) groupPods(ctx context.Context, leader *corev1.Pod) ([]corev1.Pod, error) {
	selector := client.MatchingLabels{
		leaderworkerset.SetNameLabelKey:    leader.Labels[leaderworkerset.SetNameLabelKey],
		leaderworkerset.GroupIndexLabelKey: leader.Labels[leaderworkerset.GroupIndexLabelKey],
		leaderworkerset.RevisionKey:        revisionutils.GetRevisionKey(leader),
	}
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(leader.Namespace), selector); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

func (r *PodReconciler) addGroupRestartBudgetFinalizers(ctx context.Context, leader *corev1.Pod) error {
	pods, err := r.groupPods(ctx, leader)
	if err != nil {
		return err
	}
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil || controllerutil.ContainsFinalizer(pod, leaderworkerset.GroupRestartBudgetCleanupFinalizer) {
			continue
		}
		// markGroupRestartBudgetExhausted already finalizes the observed leader.
		// Any other leader listed here is a same-name, same-revision replacement
		// without the exhausted annotation, whose finalizer would never be released.
		if podutils.LeaderPod(*pod) {
			continue
		}
		belongs, err := r.workerPodBelongsToLeader(ctx, *pod, *leader)
		if err != nil {
			return err
		}
		if !belongs {
			continue
		}
		patch := client.MergeFrom(pod.DeepCopy())
		controllerutil.AddFinalizer(pod, leaderworkerset.GroupRestartBudgetCleanupFinalizer)
		if err := r.Patch(ctx, pod, patch); err != nil {
			return err
		}
	}
	return nil
}

func (r *PodReconciler) releaseGroupRestartBudgetFinalizers(ctx context.Context, pod, leader *corev1.Pod) error {
	if podutils.LeaderPod(*pod) {
		return r.removeGroupRestartBudgetFinalizersForGroup(ctx, leader)
	}
	return r.removePodGroupRestartBudgetFinalizer(ctx, pod)
}

// removeGroupRestartBudgetFinalizersForGroup releases the retained Pods of an
// exhausted group during explicit recovery or workload teardown (LWS deletion,
// scale-down, or rollout). It removes worker finalizers before the leader's so
// foreground deletion can finish before a replacement group is created. This
// function does not clear the restart count; explicit recovery does that first.
func (r *PodReconciler) removeGroupRestartBudgetFinalizersForGroup(ctx context.Context, leader *corev1.Pod) error {
	pods, err := r.groupPods(ctx, leader)
	if err != nil {
		return err
	}
	// Remove worker finalizers first so foreground garbage collection can finish
	// before the leader StatefulSet creates a replacement with the same name.
	for i := range pods {
		pod := &pods[i]
		if podutils.LeaderPod(*pod) {
			continue
		}
		if err := r.removePodGroupRestartBudgetFinalizer(ctx, pod); err != nil {
			return err
		}
	}
	return r.removePodGroupRestartBudgetFinalizer(ctx, leader)
}

// removePodGroupRestartBudgetFinalizer releases a single Pod, if held by the
// restart-budget finalizer. Worker events use this during LWS teardown.
func (r *PodReconciler) removePodGroupRestartBudgetFinalizer(ctx context.Context, pod *corev1.Pod) error {
	if !controllerutil.ContainsFinalizer(pod, leaderworkerset.GroupRestartBudgetCleanupFinalizer) {
		return nil
	}
	patch := client.MergeFrom(pod.DeepCopy())
	controllerutil.RemoveFinalizer(pod, leaderworkerset.GroupRestartBudgetCleanupFinalizer)
	delete(pod.Annotations, leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey)
	delete(pod.Annotations, leaderworkerset.GroupRestartBudgetRecoverAnnotationKey)
	return r.Patch(ctx, pod, patch)
}

func (r *PodReconciler) clearGroupRestartCount(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod) error {
	countKey := groupRestartCountKey(leader)
	return mutateGroupRestartCounts(ctx, r.Client, client.ObjectKeyFromObject(lws), func(_ *leaderworkerset.LeaderWorkerSet, counts map[string]int32, _ map[string]string) (bool, error) {
		if _, found := counts[countKey]; !found {
			return false, nil
		}
		delete(counts, countKey)
		return true, nil
	})
}

func (r *PodReconciler) groupLifecycleTeardownRequested(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod) (bool, error) {
	if lws.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash {
		return r.hashGroupLifecycleTeardownRequested(ctx, lws, leader)
	}
	groupIndex, err := strconv.ParseInt(leader.Labels[leaderworkerset.GroupIndexLabelKey], 10, 32)
	if err != nil {
		return false, fmt.Errorf("parsing group index for pod %s: %w", leader.Name, err)
	}

	var leaderSts appsv1.StatefulSet
	if err := r.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	// The StatefulSet replica count includes active MaxSurge ordinals. Only an
	// ordinal outside that range is actually being removed by scale-down.
	if groupIndex >= int64(*leaderSts.Spec.Replicas) {
		return true, nil
	}
	desiredRevision := revisionutils.GetRevisionKey(&leaderSts)
	if desiredRevision == "" || desiredRevision == revisionutils.GetRevisionKey(leader) {
		return false, nil
	}
	partition := int32(0)
	if leaderSts.Spec.UpdateStrategy.RollingUpdate != nil && leaderSts.Spec.UpdateStrategy.RollingUpdate.Partition != nil {
		partition = *leaderSts.Spec.UpdateStrategy.RollingUpdate.Partition
	}
	return groupIndex >= int64(partition), nil
}

// hashGroupLifecycleTeardownRequested determines whether a retained budget-exhausted
// leader should be torn down due to an active rollout or scale-down.
//
// For rollouts, if the leader Deployment's desired revision has advanced past the
// leader's revision, teardown is approved immediately so new-revision replicas can proceed.
// For scale-down, because hash-mode replicas lack ordinals, the function ranks exhausted
// groups (oldest first) against remaining replica slots: activeGroups counts both admitted
// leaders and in-flight non-exhausted gated replacements (preventing deadlock if a surviving
// group is still recreating). Any exhausted group beyond allowedExhausted (replicas - activeGroups)
// has its restart counter cleared and teardown approved.
func (r *PodReconciler) hashGroupLifecycleTeardownRequested(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod) (bool, error) {
	var deploy appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &deploy); err != nil {
		if !apierrors.IsNotFound(err) && !runtime.IsNotRegisteredError(err) {
			return false, err
		}
	} else {
		desiredRevision := revisionutils.GetRevisionKey(&deploy)
		if desiredRevision != "" && desiredRevision != revisionutils.GetRevisionKey(leader) {
			return true, nil
		}
	}

	var leaderPods corev1.PodList
	if err := r.List(ctx, &leaderPods, client.InNamespace(lws.Namespace), client.MatchingLabels{
		leaderworkerset.SetNameLabelKey:     lws.Name,
		leaderworkerset.WorkerIndexLabelKey: "0",
	}); err != nil {
		return false, err
	}

	leaderRevision := revisionutils.GetRevisionKey(leader)
	admittedActive := 0
	gatedCount := 0
	var exhausted []corev1.Pod
	for i := range leaderPods.Items {
		p := leaderPods.Items[i]
		if revisionutils.GetRevisionKey(&p) != leaderRevision {
			continue
		}
		if p.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
			exhausted = append(exhausted, p)
			continue
		}
		if p.DeletionTimestamp != nil {
			continue
		}
		if podutils.HasSchedulingGate(&p, leaderworkerset.GroupReplacementSchedulingGate) {
			gatedCount++
		} else {
			admittedActive++
		}
	}
	sort.Slice(exhausted, func(i, j int) bool {
		if !exhausted[i].CreationTimestamp.Equal(&exhausted[j].CreationTimestamp) {
			return exhausted[i].CreationTimestamp.Before(&exhausted[j].CreationTimestamp)
		}
		return exhausted[i].Name < exhausted[j].Name
	})

	// Each retained exhausted leader holds back at most one gated replacement in
	// the ReplicaSet. Any additional gated leaders belong to active groups that
	// are still waiting on GroupReplacementSchedulingGate (e.g. PostTermination).
	nonExhaustedGated := max(0, gatedCount-len(exhausted))
	activeGroups := admittedActive + nonExhaustedGated
	allowedExhausted := max(0, int(*lws.Spec.Replicas)-activeGroups)
	for i := range exhausted {
		if exhausted[i].Name == leader.Name {
			if i >= allowedExhausted {
				if err := r.clearGroupRestartCount(ctx, lws, leader); err != nil {
					return false, err
				}
				return true, nil
			}
			return false, nil
		}
	}
	return int(*lws.Spec.Replicas) <= activeGroups, nil
}

// mutateGroupRestartCounts performs a conflict-safe read-modify-write of the
// LWS restart-count and charged-leader annotations. The callback must return
// changed=true when mutating either map. Charged tokens are pruned with their
// counters, including on recovery, scale-down, and revision cleanup. Fetching
// the LWS on every retry prevents concurrent group updates from losing keys.
func mutateGroupRestartCounts(ctx context.Context, c client.Client, key client.ObjectKey, mutate func(*leaderworkerset.LeaderWorkerSet, map[string]int32, map[string]string) (changed bool, err error)) error {
	return mutateGroupRestartCountsWithReader(ctx, c, c, key, mutate)
}

// mutateGroupRestartCountsWithReader reads the LeaderWorkerSet through c on
// the first attempt and through retryReader after an optimistic-lock conflict.
// Callers that have no live client pass c as retryReader.
func mutateGroupRestartCountsWithReader(ctx context.Context, retryReader client.Reader, c client.Client, key client.ObjectKey, mutate func(*leaderworkerset.LeaderWorkerSet, map[string]int32, map[string]string) (changed bool, err error)) error {
	attempt := 0
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		reader := client.Reader(c)
		if attempt > 0 {
			reader = retryReader
		}
		attempt++
		latest := &leaderworkerset.LeaderWorkerSet{}
		if err := reader.Get(ctx, key, latest); err != nil {
			return err
		}

		var raw string
		if latest.Annotations != nil {
			raw = latest.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]
		}
		counts, err := parseGroupRestartCounts(raw)
		if err != nil {
			return err
		}
		charged, err := parseGroupRestartChargedLeaders(latest.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey])
		if err != nil {
			return err
		}
		changed, err := mutate(latest, counts, charged)
		if err != nil {
			return err
		}
		for countKey := range charged {
			if _, found := counts[countKey]; !found {
				delete(charged, countKey)
				changed = true
			}
		}
		if !changed {
			return nil
		}

		if latest.Annotations == nil {
			latest.Annotations = map[string]string{}
		}
		if len(counts) == 0 {
			delete(latest.Annotations, leaderworkerset.GroupRestartCountsAnnotationKey)
		} else {
			raw, err := json.Marshal(counts)
			if err != nil {
				return err
			}
			latest.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey] = string(raw)
		}
		if len(charged) == 0 {
			delete(latest.Annotations, leaderworkerset.GroupRestartChargedLeadersAnnotationKey)
		} else {
			raw, err := json.Marshal(charged)
			if err != nil {
				return err
			}
			latest.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey] = string(raw)
		}
		if err := apivalidation.ValidateAnnotationsSize(latest.Annotations); err != nil {
			return err
		}
		return c.Update(ctx, latest)
	})
}

const groupReplacementRequeueDelay = 10 * time.Second

// hashDesiredRevision returns the revision key of the leader Deployment of a
// groupIdentity Hash LWS, or "" if the Deployment does not exist yet.
func (r *PodReconciler) hashDesiredRevision(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet) (string, error) {
	var deploy appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &deploy); err != nil {
		if !apierrors.IsNotFound(err) && !runtime.IsNotRegisteredError(err) {
			return "", err
		}
		return "", nil
	}
	return revisionutils.GetRevisionKey(&deploy), nil
}

// outdatedRevision reports whether pod belongs to a revision other than the
// desired one. An unknown revision on either side is never outdated.
func outdatedRevision(pod *corev1.Pod, desiredRevision string) bool {
	podRevision := revisionutils.GetRevisionKey(pod)
	return desiredRevision != "" && podRevision != "" && podRevision != desiredRevision
}

// isOutdatedGatedHashLeader reports whether pod is a leader of a groupIdentity
// Hash LWS from a revision the leader Deployment has moved past. Such a leader
// is never admitted by reconcileGroupReplacementGate and is deleted by the
// rollout, so the caller must not create its PodGroups or headless service.
func (r *PodReconciler) isOutdatedGatedHashLeader(ctx context.Context, pod *corev1.Pod, lws *leaderworkerset.LeaderWorkerSet) (bool, error) {
	if lws.Spec.GroupIdentity != leaderworkerset.GroupIdentityHash {
		return false, nil
	}
	desiredRevision, err := r.hashDesiredRevision(ctx, lws)
	if err != nil {
		return false, err
	}
	return outdatedRevision(pod, desiredRevision), nil
}

// reconcileGroupReplacementGate decides whether a gated leader pod may start
// scheduling and lifts the gate if so. Under PostTermination every group that
// is still tearing down holds back one gated leader, oldest first, so a
// replacement group only competes for capacity once a previous group has been
// fully removed. Under Immediate, only budget-exhausted retained groups hold
// back their gated replacement leader. Returns true once the gate is gone.
func (r *PodReconciler) reconcileGroupReplacementGate(ctx context.Context, pod *corev1.Pod, lws *leaderworkerset.LeaderWorkerSet) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(pod.Namespace), client.MatchingLabels{
		leaderworkerset.SetNameLabelKey: lws.Name,
	}); err != nil {
		return false, err
	}
	var desiredRevision string
	if lws.Spec.GroupIdentity == leaderworkerset.GroupIdentityHash {
		var err error
		if desiredRevision, err = r.hashDesiredRevision(ctx, lws); err != nil {
			return false, err
		}
		podRevision := revisionutils.GetRevisionKey(pod)
		if outdatedRevision(pod, desiredRevision) {
			log.V(2).Info("Deferring gated leader from outdated revision", "podRevision", podRevision, "desiredRevision", desiredRevision)
			return false, nil
		}

		admittedOnRevision := 0
		exhaustedOnRevision := 0
		var gatedOnRevision []corev1.Pod
		for _, p := range pods.Items {
			if !podutils.LeaderPod(p) || revisionutils.GetRevisionKey(&p) != podRevision {
				continue
			}
			if p.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
				exhaustedOnRevision++
				continue
			}
			if p.DeletionTimestamp != nil {
				continue
			}
			if podutils.HasSchedulingGate(&p, leaderworkerset.GroupReplacementSchedulingGate) {
				gatedOnRevision = append(gatedOnRevision, p)
			} else {
				admittedOnRevision++
			}
		}
		sort.Slice(gatedOnRevision, func(i, j int) bool {
			if !gatedOnRevision[i].CreationTimestamp.Equal(&gatedOnRevision[j].CreationTimestamp) {
				return gatedOnRevision[i].CreationTimestamp.Before(&gatedOnRevision[j].CreationTimestamp)
			}
			return gatedOnRevision[i].Name < gatedOnRevision[j].Name
		})
		revisionRank := -1
		for i := range gatedOnRevision {
			if gatedOnRevision[i].Name == pod.Name {
				revisionRank = i
				break
			}
		}
		lwsReplicas := 1
		if lws.Spec.Replicas != nil {
			lwsReplicas = int(*lws.Spec.Replicas)
		}
		if revisionRank == -1 || admittedOnRevision+exhaustedOnRevision+revisionRank >= lwsReplicas {
			log.V(2).Info("Deferring gated leader exceeding desired replica slots", "admittedOnRevision", admittedOnRevision, "exhaustedOnRevision", exhaustedOnRevision, "revisionRank", revisionRank, "replicas", lwsReplicas)
			return false, nil
		}

		blockingGroups := countTearingDownGroups(pods.Items)
		if lws.Spec.GroupReplacementPolicy == leaderworkerset.GroupReplacementImmediate {
			blockingGroups = countExhaustedGroups(pods.Items)
		}
		if blockingGroups > 0 {
			var gated []corev1.Pod
			for _, p := range pods.Items {
				if podutils.LeaderPod(p) && p.DeletionTimestamp == nil && podutils.HasSchedulingGate(&p, leaderworkerset.GroupReplacementSchedulingGate) {
					gated = append(gated, p)
				}
			}
			sort.Slice(gated, func(i, j int) bool {
				if desiredRevision != "" {
					iDesired := revisionutils.GetRevisionKey(&gated[i]) == desiredRevision
					jDesired := revisionutils.GetRevisionKey(&gated[j]) == desiredRevision
					if iDesired != jDesired {
						return iDesired
					}
				}
				if !gated[i].CreationTimestamp.Equal(&gated[j].CreationTimestamp) {
					return gated[i].CreationTimestamp.Before(&gated[j].CreationTimestamp)
				}
				return gated[i].Name < gated[j].Name
			})
			rank := -1
			for i := range gated {
				if gated[i].Name == pod.Name {
					rank = i
					break
				}
			}
			if rank == -1 || rank >= len(gated)-blockingGroups {
				log.V(2).Info("Deferring group replacement until terminating groups are removed", "terminatingLeaders", blockingGroups, "gatedLeaders", len(gated))
				r.Record.Eventf(lws, pod, corev1.EventTypeNormal, GroupReplacementDeferred, Update, "Leader pod %s waits for %d terminating group(s) to be removed before scheduling", pod.Name, blockingGroups)
				return false, nil
			}
		}
		if lws.Spec.LeaderWorkerTemplate.MaxGroupRestarts != nil || lws.Spec.LeaderWorkerTemplate.RestartBackoff != nil {
			if err := r.claimGroupRestartCountForHashLeader(ctx, lws, pod); err != nil {
				return false, err
			}
		}
	} else {
		// In Ordinal mode, StatefulSet guarantees at most one leader pod per
		// ordinal at a time. Wait only if pods from a previous incarnation of
		// the same ordinal (e.g. terminating workers after background deletion)
		// are still present under PostTermination.
		if lws.Spec.GroupReplacementPolicy != leaderworkerset.GroupReplacementImmediate {
			groupIndex := pod.Labels[leaderworkerset.GroupIndexLabelKey]
			if groupIndex != "" {
				for _, p := range pods.Items {
					if p.UID != pod.UID && p.Labels[leaderworkerset.GroupIndexLabelKey] == groupIndex {
						log.V(2).Info("Deferring group replacement until previous ordinal pods are removed", "groupIndex", groupIndex, "blockingPod", p.Name)
						r.Record.Eventf(lws, pod, corev1.EventTypeNormal, GroupReplacementDeferred, Update, "Leader pod %s waits for previous group %s pods to be removed before scheduling", pod.Name, groupIndex)
						return false, nil
					}
				}
			}
		}
	}
	newPod := pod.DeepCopy()
	newPod.Spec.SchedulingGates = nil
	for _, gate := range pod.Spec.SchedulingGates {
		if gate.Name != leaderworkerset.GroupReplacementSchedulingGate {
			newPod.Spec.SchedulingGates = append(newPod.Spec.SchedulingGates, gate)
		}
	}
	if newPod.Annotations[corev1.PodDeletionCost] == "-100" {
		delete(newPod.Annotations, corev1.PodDeletionCost)
	}
	if err := r.Patch(ctx, newPod, client.MergeFrom(pod)); err != nil {
		return false, err
	}
	*pod = *newPod
	r.Record.Eventf(lws, pod, corev1.EventTypeNormal, GroupReplacementAdmitted, Update, "Leader pod %s admitted for scheduling", pod.Name)
	return true, nil
}

// claimGroupRestartCountForHashLeader transfers an existing restart counter to a
// newly admitted replacement leader in Hash mode.
//
// Because hash-mode leader pods receive a fresh random group-index on recreation,
// their restart history does not persist by ordinal. When a gated replacement leader
// is admitted for scheduling, this function performs a conflict-safe mutation of the
// LWS restart counts: it finds unclaimed counters on the same revision—excluding
// keys owned by live leaders or retained budget-exhausted groups—and assigns the
// highest counter (tie-broken lexicographically) to the new leader's key while
// deleting the old entry. If no unclaimed counter exists (e.g., initial creation or
// scale-up), the group starts with zero restarts.
func (r *PodReconciler) claimGroupRestartCountForHashLeader(ctx context.Context, lws *leaderworkerset.LeaderWorkerSet, leader *corev1.Pod) error {
	revisionKey := revisionutils.GetRevisionKey(leader)
	targetKey := groupRestartCountKey(leader)
	if revisionKey == "" || leader.Labels[leaderworkerset.GroupIndexLabelKey] == "" {
		return nil
	}
	return mutateGroupRestartCounts(ctx, r.Client, client.ObjectKeyFromObject(lws), func(_ *leaderworkerset.LeaderWorkerSet, counts map[string]int32, _ map[string]string) (bool, error) {
		if _, exists := counts[targetKey]; exists {
			return false, nil
		}
		var leaderPods corev1.PodList
		if err := r.List(ctx, &leaderPods, client.InNamespace(leader.Namespace), client.MatchingLabels{
			leaderworkerset.SetNameLabelKey:     lws.Name,
			leaderworkerset.WorkerIndexLabelKey: "0",
		}); err != nil {
			return false, err
		}
		ownedKeys := make(map[string]struct{}, len(leaderPods.Items))
		for i := range leaderPods.Items {
			p := &leaderPods.Items[i]
			// A counter key remains owned while its leader is alive or while its
			// group is retained in the budget-exhausted state.
			if p.DeletionTimestamp == nil || p.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
				ownedKeys[groupRestartCountKey(p)] = struct{}{}
			}
		}
		prefix := revisionKey + "/"
		bestKey := ""
		var bestCount int32
		for k, count := range counts {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			if _, owned := ownedKeys[k]; owned {
				continue
			}
			if bestKey == "" || count > bestCount || (count == bestCount && k < bestKey) {
				bestKey = k
				bestCount = count
			}
		}
		if bestKey == "" {
			return false, nil
		}
		counts[targetKey] = bestCount
		delete(counts, bestKey)
		return true, nil
	})
}

func countExhaustedGroups(pods []corev1.Pod) int {
	count := 0
	for i := range pods {
		p := &pods[i]
		if podutils.LeaderPod(*p) && p.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" {
			count++
		}
	}
	return count
}

// countTearingDownGroups returns the number of groups in pods whose leader is
// terminating or gone while at least one pod of the group still exists. Pods
// are grouped by the group index label, which leaders and workers share.
func countTearingDownGroups(pods []corev1.Pod) int {
	type groupState struct {
		leaderAlive bool
	}
	groups := map[string]*groupState{}
	for i := range pods {
		p := &pods[i]
		key := p.Labels[leaderworkerset.GroupIndexLabelKey]
		if key == "" {
			// Fall back to the leader name, which is also the worker statefulset name.
			key = p.Name
			if owner := metav1.GetControllerOf(p); owner != nil && !podutils.LeaderPod(*p) {
				key = owner.Name
			}
		}
		state, ok := groups[key]
		if !ok {
			state = &groupState{}
			groups[key] = state
		}
		if podutils.LeaderPod(*p) && p.DeletionTimestamp == nil && p.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "true" {
			state.leaderAlive = true
		}
	}
	count := 0
	for _, state := range groups {
		if !state.leaderAlive {
			count++
		}
	}
	return count
}

// enqueueGatedLeaders queues the gated leader pods of the LeaderWorkerSet that
// obj belongs to. It runs when any pod of the set is deleted, since the last
// pod of an old group leaving is what frees a slot, and when a gated leader is
// created, since that can change which gated leader is oldest.
func (r *PodReconciler) enqueueGatedLeaders(ctx context.Context, obj client.Object, q workqueue.TypedRateLimitingInterface[podReconcileRequest]) {
	changed, ok := obj.(*corev1.Pod)
	if !ok {
		return
	}
	var leaders corev1.PodList
	if err := r.List(ctx, &leaders, client.InNamespace(changed.Namespace), client.MatchingLabels{
		leaderworkerset.SetNameLabelKey:     changed.Labels[leaderworkerset.SetNameLabelKey],
		leaderworkerset.WorkerIndexLabelKey: "0",
	}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing leader pods for group replacement")
		return
	}
	for i := range leaders.Items {
		if podutils.HasSchedulingGate(&leaders.Items[i], leaderworkerset.GroupReplacementSchedulingGate) {
			q.Add(podReconcileRequestForPod(&leaders.Items[i], false))
		}
	}
}

func (r *PodReconciler) workerPodBelongsToLeader(ctx context.Context, pod corev1.Pod, leader corev1.Pod) (bool, error) {
	owner := metav1.GetControllerOf(&pod)
	if owner == nil {
		return false, nil
	}

	if owner.Kind == "Pod" {
		return owner.Name == leader.Name && owner.UID == leader.UID, nil
	}

	if owner.Kind != "StatefulSet" {
		return false, nil
	}

	var workerSts appsv1.StatefulSet
	if err := r.Get(ctx, types.NamespacedName{Name: owner.Name, Namespace: pod.Namespace}, &workerSts); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if workerSts.UID != owner.UID {
		return false, nil
	}

	stsOwner := metav1.GetControllerOf(&workerSts)
	if stsOwner == nil {
		return false, nil
	}
	return stsOwner.Kind == "Pod" && stsOwner.Name == leader.Name && stsOwner.UID == leader.UID, nil
}

func (r *PodReconciler) setNodeSelectorForWorkerPods(ctx context.Context, pod *corev1.Pod, sts *appsapplyv1.StatefulSetApplyConfiguration, topologyKey string) error {

	log := ctrl.LoggerFrom(ctx)
	topologyValue, err := r.topologyValueFromPod(ctx, pod, topologyKey)
	if err != nil {
		log.Error(err, "getting topology from leader pod")
		return err
	}

	// set node selector for worker pods, if worker pods already scheduled to different topology value
	// the following applying logic will automatically update it to match the leader pods, so we don't
	// need to verify if they have the same topology value
	sts.Spec.Template.Spec.WithNodeSelector(map[string]string{
		topologyKey: topologyValue,
	})
	return nil
}

func (r *PodReconciler) topologyValueFromPod(ctx context.Context, pod *corev1.Pod, topologyKey string) (string, error) {
	nodeName := pod.Spec.NodeName
	ns := pod.Namespace

	// Get node the leader pod is running on.
	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: nodeName, Namespace: ns}, &node); err != nil {
		return "", fmt.Errorf("getting node %q: %w", nodeName, err)
	}

	// Get topology (e.g. node pool name) from node labels.
	topology, exists := node.Labels[topologyKey]
	if !exists {
		return "", fmt.Errorf("node does not have topology label: %s", topologyKey)
	}
	return topology, nil
}

// groupStartState is how far a group got towards having every member started,
// which is when RecreateGroupAfterStart allows the group to be recreated.
type groupStartState int

const (
	// groupStarted means every member exists and has left phase Pending.
	groupStarted groupStartState = iota
	// groupStarting means members are still being created, are held by a
	// scheduling gate, or were placed and are starting up.
	groupStarting
	// groupUnschedulable means the scheduler tried and failed to place a
	// member, for example while a gang waits for capacity.
	groupUnschedulable
)

// groupStartState returns the start state of the leader's group and, for
// groupUnschedulable, the name of a member the scheduler could not place. pod
// is the member being reconciled.
func (r *PodReconciler) groupStartState(ctx context.Context, leader, pod corev1.Pod, groupSize int) (groupStartState, string, error) {
	groupIndex := leader.Labels[leaderworkerset.GroupIndexLabelKey]
	lwsName := leader.Labels[leaderworkerset.SetNameLabelKey]

	podSelector := client.MatchingLabels(map[string]string{
		leaderworkerset.SetNameLabelKey:    lwsName,
		leaderworkerset.GroupIndexLabelKey: groupIndex,
	})

	var podList corev1.PodList
	if err := r.List(ctx, &podList, podSelector, client.InNamespace(leader.Namespace)); err != nil {
		return groupStarted, "", err
	}

	// Every incarnation of a replica carries the same labels, so pods of a
	// previous leader or revision can still be listed while they terminate.
	// Only members of this leader's group say anything about its start.
	members := make([]corev1.Pod, 0, len(podList.Items))
	for _, groupPod := range podList.Items {
		if groupPod.UID == leader.UID {
			members = append(members, groupPod)
			continue
		}
		if podutils.LeaderPod(groupPod) || revisionutils.GetRevisionKey(&groupPod) != revisionutils.GetRevisionKey(&leader) {
			continue
		}
		belongs, err := r.workerPodBelongsToLeader(ctx, groupPod, leader)
		if err != nil {
			return groupStarted, "", err
		}
		if belongs {
			members = append(members, groupPod)
		}
	}
	// A deleted pod with no running containers is removed right away, so the
	// pod being reconciled may no longer be listed. The caller has checked that
	// it belongs to this group, so it still counts, unless a replacement with
	// the same name has already taken its place.
	listed := false
	for _, member := range members {
		if member.UID == pod.UID || member.Name == pod.Name {
			listed = true
			break
		}
	}
	if !listed {
		members = append(members, pod)
	}

	state, unschedulablePod := groupStartStateForPods(members, groupSize)
	return state, unschedulablePod, nil
}

func groupStartStateForPods(members []corev1.Pod, groupSize int) (groupStartState, string) {
	state := groupStarted
	// Missing members mean the group is still being created. That includes a
	// gated leader, whose worker StatefulSet does not exist until admission, so
	// keep inspecting the members that do exist instead of returning early.
	if groupSize != len(members) {
		state = groupStarting
	}
	for _, member := range members {
		if podutils.PodUnschedulable(member) {
			return groupUnschedulable, member.Name
		}
		if member.Status.Phase == corev1.PodPending {
			state = groupStarting
		}
	}
	return state, ""
}

// isParallelPodTermination checks if parallel pod termination is configured either
// on the LeaderWorkerSet spec or via the leader pod's annotation.
func (r *PodReconciler) isParallelPodTermination(leaderPod *corev1.Pod, lws *leaderworkerset.LeaderWorkerSet) bool {
	if lws != nil && lws.Spec.PodTerminationPolicy == leaderworkerset.ParallelPodTerminationPolicy {
		return true
	}
	if leaderPod != nil && leaderPod.Annotations[leaderworkerset.PodTerminationPolicyAnnotationKey] == string(leaderworkerset.ParallelPodTerminationPolicy) {
		return true
	}
	return false
}

// deleteWorkerStatefulSetIfExists deletes the worker StatefulSet corresponding to a leader pod
// with foreground deletion propagation so that leader and worker pods terminate concurrently.
func (r *PodReconciler) deleteWorkerStatefulSetIfExists(ctx context.Context, leaderPod *corev1.Pod) error {
	var workerSts appsv1.StatefulSet
	if err := r.Get(ctx, types.NamespacedName{Name: workerStatefulSetName(leaderPod), Namespace: leaderPod.Namespace}, &workerSts); err != nil {
		return client.IgnoreNotFound(err)
	}
	if workerSts.DeletionTimestamp != nil {
		return nil
	}
	if !metav1.IsControlledBy(&workerSts, leaderPod) {
		return nil
	}
	propagation := metav1.DeletePropagationForeground
	if err := r.Delete(ctx, &workerSts, &client.DeleteOptions{PropagationPolicy: &propagation}, client.Preconditions{UID: ptr.To(workerSts.UID)}); client.IgnoreNotFound(err) != nil {
		return err
	}
	return nil
}

// setControllerReferenceWithStatefulSet set controller reference for the StatefulSet
func setControllerReferenceWithStatefulSet(owner metav1.Object, sts *appsapplyv1.StatefulSetApplyConfiguration, scheme *runtime.Scheme) error {
	ownerRef, err := controllerOwnerReference(owner, scheme)
	if err != nil {
		return err
	}
	sts.WithOwnerReferences(ownerRef)
	return nil
}

// controllerOwnerReference builds the owner reference apply configuration that
// marks owner as the managing controller.
func controllerOwnerReference(owner metav1.Object, scheme *runtime.Scheme) (*metaapplyv1.OwnerReferenceApplyConfiguration, error) {
	ro, ok := owner.(runtime.Object)
	if !ok {
		return nil, fmt.Errorf("%T is not a runtime.Object, cannot call SetOwnerReference", owner)
	}
	gvk, err := apiutil.GVKForObject(ro, scheme)
	if err != nil {
		return nil, err
	}
	return metaapplyv1.OwnerReference().
		WithAPIVersion(gvk.GroupVersion().String()).
		WithKind(gvk.Kind).
		WithName(owner.GetName()).
		WithUID(owner.GetUID()).
		WithBlockOwnerDeletion(true).
		WithController(true), nil
}

// workerStatefulSetName is the leader's host name. It equals the pod name in
// ordinal mode, and in hash mode it is known at admission, before the pod name.
func workerStatefulSetName(leaderPod *corev1.Pod) string {
	if leaderPod.Spec.Hostname != "" {
		return leaderPod.Spec.Hostname
	}
	return leaderPod.Name
}

// constructWorkerStatefulSetApplyConfiguration constructs the applied configuration for the worker StatefulSet.
// lws must already have the group's revision applied.
func constructWorkerStatefulSetApplyConfiguration(leaderPod corev1.Pod, lws leaderworkerset.LeaderWorkerSet) (*appsapplyv1.StatefulSetApplyConfiguration, error) {
	currentLws := &lws
	podTemplateSpec := *currentLws.Spec.LeaderWorkerTemplate.WorkerTemplate.DeepCopy()
	// construct pod template spec configuration
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&podTemplateSpec)
	if err != nil {
		return nil, err
	}
	var podTemplateApplyConfiguration coreapplyv1.PodTemplateSpecApplyConfiguration
	err = runtime.DefaultUnstructuredConverter.FromUnstructured(obj, &podTemplateApplyConfiguration)
	if err != nil {
		return nil, err
	}
	selectorMap := map[string]string{
		leaderworkerset.GroupIndexLabelKey:      leaderPod.Labels[leaderworkerset.GroupIndexLabelKey],
		leaderworkerset.SetNameLabelKey:         lws.Name,
		leaderworkerset.GroupUniqueHashLabelKey: leaderPod.Labels[leaderworkerset.GroupUniqueHashLabelKey],
	}
	labelMap := map[string]string{
		leaderworkerset.GroupIndexLabelKey:      leaderPod.Labels[leaderworkerset.GroupIndexLabelKey],
		leaderworkerset.SetNameLabelKey:         lws.Name,
		leaderworkerset.GroupUniqueHashLabelKey: leaderPod.Labels[leaderworkerset.GroupUniqueHashLabelKey],
		leaderworkerset.RevisionKey:             revisionutils.GetRevisionKey(&leaderPod),
	}

	podTemplateApplyConfiguration.WithLabels(labelMap)
	podAnnotations := make(map[string]string)
	// Spec-derived values must come from the revision-applied spec (currentLws), not the
	// live one: when an old-revision group is rebuilt mid rolling update, mixing the old
	// pod template with live size/subGroupPolicy/networkConfig breaks the group.
	podAnnotations[leaderworkerset.SizeAnnotationKey] = strconv.Itoa(int(ptr.Deref(currentLws.Spec.LeaderWorkerTemplate.Size, 1)))
	podAnnotations[leaderworkerset.LeaderPodNameAnnotationKey] = leaderPod.Name
	// A worker template written before admission rejected the managed placement
	// annotations can still carry Own or Preferred values. They would survive
	// the conditional copy below and make recreated workers use a different
	// placement from their leader, so drop all four from the converted template
	// annotations (WithAnnotations below merges into that map) before copying
	// the leader's authoritative values.
	utils.ClearManagedPlacementAnnotations(podTemplateApplyConfiguration.Annotations)
	// Exclusive placement keys are copied from the leader pod so workers of an
	// old-revision group keep the placement their leader was created with. The
	// scope travels with the key: it decides how widely the pod webhook scopes
	// the injected anti-affinity.
	if topologyKey := leaderPod.Annotations[leaderworkerset.ExclusiveKeyAnnotationKey]; topologyKey != "" {
		podAnnotations[leaderworkerset.ExclusiveKeyAnnotationKey] = topologyKey
		if scope := leaderPod.Annotations[leaderworkerset.ExclusiveScopeAnnotationKey]; scope != "" {
			podAnnotations[leaderworkerset.ExclusiveScopeAnnotationKey] = scope
		}
		if enforcement := leaderPod.Annotations[leaderworkerset.ExclusiveEnforcementAnnotationKey]; enforcement != "" {
			podAnnotations[leaderworkerset.ExclusiveEnforcementAnnotationKey] = enforcement
		}
	}
	if currentLws.Spec.LeaderWorkerTemplate.SubGroupPolicy != nil {
		podAnnotations[leaderworkerset.SubGroupPolicyTypeAnnotationKey] = string(ptr.Deref(currentLws.Spec.LeaderWorkerTemplate.SubGroupPolicy.Type, leaderworkerset.SubGroupPolicyTypeLeaderWorker))
		podAnnotations[leaderworkerset.SubGroupSizeAnnotationKey] = strconv.Itoa(int(*currentLws.Spec.LeaderWorkerTemplate.SubGroupPolicy.SubGroupSize))
		if topologyKey := leaderPod.Annotations[leaderworkerset.SubGroupExclusiveKeyAnnotationKey]; topologyKey != "" {
			podAnnotations[leaderworkerset.SubGroupExclusiveKeyAnnotationKey] = topologyKey
			if scope := leaderPod.Annotations[leaderworkerset.SubGroupExclusiveScopeAnnotationKey]; scope != "" {
				podAnnotations[leaderworkerset.SubGroupExclusiveScopeAnnotationKey] = scope
			}
			if enforcement := leaderPod.Annotations[leaderworkerset.SubGroupExclusiveEnforcementAnnotationKey]; enforcement != "" {
				podAnnotations[leaderworkerset.SubGroupExclusiveEnforcementAnnotationKey] = enforcement
			}
		}
	}
	acceleratorutils.AddTPUAnnotations(leaderPod, podAnnotations)
	if currentLws.Spec.Scheduling != nil {
		podAnnotations[schedulerprovider.WorkloadSchedulingAnnotationKey] = schedulerprovider.WorkloadSchedulingValue(currentLws)
		// Workers join the PodGroups of their leader's group incarnation.
		podAnnotations[schedulerprovider.WorkloadNameAnnotationKey] = schedulerprovider.GroupWorkloadName(&lws, &leaderPod)
	}
	// Stamped whether or not the AutoComputeDomain gate is on, so toggling the
	// gate does not change the worker StatefulSet template and restart workers.
	// The annotation has no effect while the gate is off.
	if computedomain.LWSNeedsReplicaDomain(currentLws) {
		if cdName := computedomain.LeaderComputeDomainName(&leaderPod); cdName != "" {
			podAnnotations[leaderworkerset.ComputeDomainNameAnnotationKey] = cdName
		}
	}
	podTemplateApplyConfiguration.WithAnnotations(podAnnotations)
	// The service name always matches the leader's subdomain in every mode and
	// subdomain policy.
	serviceName := leaderPod.Spec.Subdomain
	// construct statefulset apply configuration
	statefulSetLabels := mergeMetadata(lws.Labels, labelMap)
	statefulSetLabels[leaderworkerset.RoleLabelKey] = leaderworkerset.RoleWorker
	statefulSetConfig := appsapplyv1.StatefulSet(workerStatefulSetName(&leaderPod), leaderPod.Namespace).
		WithSpec(appsapplyv1.StatefulSetSpec().
			WithServiceName(serviceName).
			WithReplicas(ptr.Deref(currentLws.Spec.LeaderWorkerTemplate.Size, 1) - 1).
			WithPodManagementPolicy(appsv1.ParallelPodManagement).
			WithTemplate(&podTemplateApplyConfiguration).
			WithOrdinals(appsapplyv1.StatefulSetOrdinals().WithStart(1)).
			WithSelector(metaapplyv1.LabelSelector().
				WithMatchLabels(selectorMap))).
		WithLabels(statefulSetLabels).
		WithAnnotations(lws.Annotations)

	pvcApplyConfiguration := controllerutils.GetPVCApplyConfiguration(currentLws)
	if len(pvcApplyConfiguration) > 0 {
		statefulSetConfig.Spec.WithVolumeClaimTemplates(pvcApplyConfiguration...)
	}

	if currentLws.Spec.LeaderWorkerTemplate.PersistentVolumeClaimRetentionPolicy != nil {
		pvcRetentionPolicy := &appsapplyv1.StatefulSetPersistentVolumeClaimRetentionPolicyApplyConfiguration{
			WhenDeleted: &currentLws.Spec.LeaderWorkerTemplate.PersistentVolumeClaimRetentionPolicy.WhenDeleted,
			WhenScaled:  &currentLws.Spec.LeaderWorkerTemplate.PersistentVolumeClaimRetentionPolicy.WhenScaled,
		}
		statefulSetConfig.Spec.WithPersistentVolumeClaimRetentionPolicy(pvcRetentionPolicy)
	}
	return statefulSetConfig, nil
}

func (r *PodReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.apiReader == nil {
		r.apiReader = mgr.GetAPIReader()
	}
	return builder.TypedControllerManagedBy[podReconcileRequest](mgr).
		Named("pod").
		Watches(&corev1.Pod{}, r.podEventHandler()).
		// A gated leader is admitted when the last pod of an old group in the
		// same LeaderWorkerSet disappears or a new gated leader is created.
		Watches(&corev1.Pod{}, handler.TypedFuncs[client.Object, podReconcileRequest]{
			DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[podReconcileRequest]) {
				r.enqueueGatedLeaders(ctx, e.Object, q)
			},
			CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[podReconcileRequest]) {
				if p, ok := e.Object.(*corev1.Pod); ok && podutils.HasSchedulingGate(p, leaderworkerset.GroupReplacementSchedulingGate) {
					r.enqueueGatedLeaders(ctx, e.Object, q)
				}
			},
		}).
		Watches(&appsv1.StatefulSet{}, r.statefulSetEventHandler()).
		Watches(&appsv1.Deployment{}, handler.TypedEnqueueRequestsFromMapFunc(r.budgetFinalizedPodRequests),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc: func(event.CreateEvent) bool { return true },
				DeleteFunc: func(event.DeleteEvent) bool { return true },
				UpdateFunc: func(e event.UpdateEvent) bool {
					return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
						(e.ObjectOld.GetDeletionTimestamp() == nil) != (e.ObjectNew.GetDeletionTimestamp() == nil) ||
						e.ObjectOld.GetLabels()[leaderworkerset.RevisionKey] != e.ObjectNew.GetLabels()[leaderworkerset.RevisionKey]
				},
				GenericFunc: func(event.GenericEvent) bool { return false },
			})).
		Watches(&leaderworkerset.LeaderWorkerSet{}, handler.TypedEnqueueRequestsFromMapFunc(r.budgetFinalizedPodRequests),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc: func(event.CreateEvent) bool { return true },
				DeleteFunc: func(event.DeleteEvent) bool { return true },
				UpdateFunc: func(e event.UpdateEvent) bool {
					return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
						(e.ObjectOld.GetDeletionTimestamp() == nil) != (e.ObjectNew.GetDeletionTimestamp() == nil)
				},
				GenericFunc: func(event.GenericEvent) bool { return false },
			})).
		WithEventFilter(predicate.NewPredicateFuncs(func(object client.Object) bool {
			if pod, ok := object.(*corev1.Pod); ok {
				_, exist := pod.Labels[leaderworkerset.SetNameLabelKey]
				return exist
			}
			if statefulSet, ok := object.(*appsv1.StatefulSet); ok {
				_, exist := statefulSet.Labels[leaderworkerset.SetNameLabelKey]
				return exist
			}
			if deployment, ok := object.(*appsv1.Deployment); ok {
				_, exist := deployment.Labels[leaderworkerset.SetNameLabelKey]
				return exist
			}
			if _, ok := object.(*leaderworkerset.LeaderWorkerSet); ok {
				return true
			}
			return false
		})).
		Complete(reconcile.TypedFunc[podReconcileRequest](r.reconcilePod))
}

func (r *PodReconciler) podEventHandler() handler.TypedEventHandler[client.Object, podReconcileRequest] {
	enqueue := func(object client.Object, deleted bool, queue workqueue.TypedRateLimitingInterface[podReconcileRequest]) {
		pod, ok := object.(*corev1.Pod)
		if !ok || pod == nil {
			return
		}
		queue.Add(podReconcileRequestForPod(pod, deleted))
	}
	// Worker events that can change membership or startup enqueue the
	// leader as well. Workqueue deduplication combines those events.
	enqueueLeader := func(object client.Object, queue workqueue.TypedRateLimitingInterface[podReconcileRequest]) {
		pod, ok := object.(*corev1.Pod)
		if !ok || pod == nil || podutils.LeaderPod(*pod) {
			return
		}
		name := pod.Annotations[leaderworkerset.LeaderPodNameAnnotationKey]
		if name == "" {
			name, _ = statefulsetutils.GetParentNameAndOrdinal(pod.Name)
		}
		if name != "" {
			queue.Add(podReconcileRequest{NamespacedName: types.NamespacedName{Namespace: pod.Namespace, Name: name}})
		}
	}
	return handler.TypedFuncs[client.Object, podReconcileRequest]{
		CreateFunc: func(_ context.Context, event event.TypedCreateEvent[client.Object], queue workqueue.TypedRateLimitingInterface[podReconcileRequest]) {
			enqueue(event.Object, false, queue)
			enqueueLeader(event.Object, queue)
		},
		UpdateFunc: func(ctx context.Context, event event.TypedUpdateEvent[client.Object], queue workqueue.TypedRateLimitingInterface[podReconcileRequest]) {
			enqueue(event.ObjectNew, false, queue)
			oldPod, oldOK := event.ObjectOld.(*corev1.Pod)
			newPod, newOK := event.ObjectNew.(*corev1.Pod)
			if !oldOK || !newOK || oldPod == nil || newPod == nil {
				return
			}
			if podutils.LeaderPod(*newPod) && oldPod.UID == newPod.UID &&
				oldPod.Annotations[leaderworkerset.GroupFreezeAnnotationKey] == "true" && newPod.Annotations[leaderworkerset.GroupFreezeAnnotationKey] != "true" {
				workers, err := r.workerUIDMembers(ctx, newPod)
				if err != nil {
					ctrl.LoggerFrom(ctx).Error(err, "listing workers on unfreeze", "leader", klog.KObj(newPod))
					return
				}
				for i := range workers {
					if podutils.ContainerRestarted(workers[i]) || podutils.PodDeleted(workers[i]) {
						enqueue(&workers[i], false, queue)
					}
				}
			}
			if (oldPod.Status.Phase == corev1.PodPending) != (newPod.Status.Phase == corev1.PodPending) ||
				podutils.PodUnschedulable(*oldPod) != podutils.PodUnschedulable(*newPod) {
				enqueueLeader(newPod, queue)
			}
		},
		DeleteFunc: func(_ context.Context, event event.TypedDeleteEvent[client.Object], queue workqueue.TypedRateLimitingInterface[podReconcileRequest]) {
			enqueue(event.Object, true, queue)
			enqueueLeader(event.Object, queue)
		},
		GenericFunc: func(_ context.Context, event event.TypedGenericEvent[client.Object], queue workqueue.TypedRateLimitingInterface[podReconcileRequest]) {
			enqueue(event.Object, false, queue)
		},
	}
}

func (r *PodReconciler) statefulSetEventHandler() handler.TypedEventHandler[client.Object, podReconcileRequest] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, object client.Object) []podReconcileRequest {
		statefulSet, ok := object.(*appsv1.StatefulSet)
		if !ok || statefulSet == nil {
			return nil
		}
		owner := metav1.GetControllerOf(statefulSet)
		if owner == nil {
			return nil
		}
		if owner.APIVersion == leaderworkerset.GroupVersion.String() && owner.Kind == "LeaderWorkerSet" {
			return r.budgetFinalizedPodRequests(ctx, statefulSet)
		}
		if owner.APIVersion != corev1.SchemeGroupVersion.String() || owner.Kind != "Pod" {
			return nil
		}
		return []podReconcileRequest{{
			NamespacedName: types.NamespacedName{Name: owner.Name, Namespace: statefulSet.Namespace},
			UID:            owner.UID,
		}}
	})
}

func (r *PodReconciler) budgetFinalizedPodRequests(ctx context.Context, object client.Object) []podReconcileRequest {
	lwsName := object.GetLabels()[leaderworkerset.SetNameLabelKey]
	if lws, ok := object.(*leaderworkerset.LeaderWorkerSet); ok {
		lwsName = lws.Name
	}
	if lwsName == "" {
		return nil
	}
	includeWorkers := object.GetDeletionTimestamp() != nil
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(object.GetNamespace()), client.MatchingLabels{leaderworkerset.SetNameLabelKey: lwsName}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing restart-budget finalized Pods", "leaderworkerset", lwsName)
		return nil
	}
	requests := make([]podReconcileRequest, 0)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if podutils.HasSchedulingGate(pod, leaderworkerset.GroupReplacementSchedulingGate) {
			requests = append(requests, podReconcileRequestForPod(pod, false))
			continue
		}
		if !controllerutil.ContainsFinalizer(pod, leaderworkerset.GroupRestartBudgetCleanupFinalizer) {
			continue
		}
		if !includeWorkers && !podutils.LeaderPod(*pod) {
			continue
		}
		requests = append(requests, podReconcileRequestForPod(pod, false))
	}
	return requests
}
