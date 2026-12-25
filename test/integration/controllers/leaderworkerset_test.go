/*
Copyright 2023 The Kubernetes Authors.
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
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/controllers"
	"sigs.k8s.io/lws/pkg/metrics"
	"sigs.k8s.io/lws/pkg/schedulerprovider"
	revisionutils "sigs.k8s.io/lws/pkg/utils/revision"
	testing "sigs.k8s.io/lws/test/testutils"
	"sigs.k8s.io/lws/test/wrappers"
	volcanov1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
)

var _ = ginkgo.Describe("LeaderWorkerSet controller", func() {
	ginkgo.DescribeTable("Hash zero-budget scaling", func(start int32) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "hash-zero-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(int(start)).Size(2).Obj()
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxSurge = intstr.FromInt32(start)
		lws.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxUnavailable = intstr.FromInt32(0)
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())
		key := client.ObjectKeyFromObject(lws)
		var deployment appsv1.Deployment
		checkDeployment := func(replicas int32) {
			wantUnavailable := intstr.FromInt32(0)
			if replicas == 0 {
				wantUnavailable = intstr.FromInt32(1)
			}
			// A real API server validates the Deployment writes. Envtest does not
			// run its controller, so this checks the accepted target, not Pod deletion.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, key, &deployment)).To(gomega.Succeed())
				g.Expect(*deployment.Spec.Replicas).To(gomega.Equal(replicas))
				g.Expect(deployment.Spec.Strategy.RollingUpdate.MaxSurge).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(replicas))))
				g.Expect(deployment.Spec.Strategy.RollingUpdate.MaxUnavailable).To(gomega.HaveValue(gomega.Equal(wantUnavailable)))
				g.Expect(k8sClient.Get(ctx, key, lws)).To(gomega.Succeed())
				g.Expect(lws.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxUnavailable).To(gomega.Equal(intstr.FromInt32(0)))
			}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		}
		checkDeployment(start)
		template := deployment.Spec.Template.DeepCopy()
		for _, replicas := range []int32{0, 1, 0} {
			gomega.Eventually(func() error {
				if err := k8sClient.Get(ctx, key, lws); err != nil {
					return err
				}
				lws.Spec.Replicas = ptr.To(replicas)
				lws.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxSurge = intstr.FromInt32(replicas)
				return k8sClient.Update(ctx, lws)
			}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
			checkDeployment(replicas)
			gomega.Expect(deployment.Spec.Template).To(gomega.Equal(*template), "scaling must not change the Pod template")
		}
	},
		ginkgo.Entry("created at zero", int32(0)),
		ginkgo.Entry("scaled down to zero", int32(1)),
	)

	ginkgo.It("deletes owned worker StatefulSets during parallel Hash LWS deletion using a label-scoped ReplicaSet cache", func() {
		ctx := context.Background()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "hash-parallel-delete-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

		lws := wrappers.BuildLeaderWorkerSet(ns.Name).
			Replica(1).
			Size(2).
			PodTerminationPolicy(leaderworkerset.ParallelPodTerminationPolicy).
			Obj()
		lws.Spec.GroupIdentity = leaderworkerset.GroupIdentityHash
		lws.Finalizers = []string{"lws.test/hold"}
		workerSpec := *lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.DeepCopy()

		// Create an unrelated ReplicaSet without LWS labels and a worker-labeled
		// StatefulSet whose owner chain runs through it. The manager cache must
		// exclude unrelated ReplicaSets and leave unverified workers untouched.
		unrelatedLabels := map[string]string{"app": "unrelated"}
		unrelatedRS := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "unrelated-rs",
				Namespace: ns.Name,
				Labels:    unrelatedLabels,
			},
			Spec: appsv1.ReplicaSetSpec{
				Replicas: ptr.To(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: unrelatedLabels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: unrelatedLabels},
					Spec:       workerSpec,
				},
			},
		}
		gomega.Expect(k8sClient.Create(ctx, unrelatedRS)).To(gomega.Succeed())

		foreignLeader := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "foreign-leader",
				Namespace:       ns.Name,
				Labels:          unrelatedLabels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(unrelatedRS, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
			},
			Spec: workerSpec,
		}
		gomega.Expect(k8sClient.Create(ctx, foreignLeader)).To(gomega.Succeed())

		foreignWorkerLabels := map[string]string{"app": "foreign-worker"}
		unownedWorkers := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      foreignLeader.Name,
				Namespace: ns.Name,
				Labels: map[string]string{
					leaderworkerset.SetNameLabelKey: lws.Name,
					leaderworkerset.RoleLabelKey:    leaderworkerset.RoleWorker,
				},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(foreignLeader, corev1.SchemeGroupVersion.WithKind("Pod"))},
			},
			Spec: appsv1.StatefulSetSpec{
				ServiceName: "foreign-svc",
				Replicas:    ptr.To(int32(1)),
				Selector:    &metav1.LabelSelector{MatchLabels: foreignWorkerLabels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: foreignWorkerLabels},
					Spec:       workerSpec,
				},
			},
		}
		gomega.Expect(k8sClient.Create(ctx, unownedWorkers)).To(gomega.Succeed())

		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		var deploy appsv1.Deployment
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &deploy)).To(gomega.Succeed())
			g.Expect(deploy.Spec.Template.Labels).To(gomega.HaveKeyWithValue(leaderworkerset.SetNameLabelKey, lws.Name))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		// DeploymentController does not run in envtest; mirror how it stamps the
		// Deployment pod template labels onto the ReplicaSet.
		ownedRS := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:            lws.Name + "-rs",
				Namespace:       ns.Name,
				Labels:          deploy.Spec.Template.Labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&deploy, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
			},
			Spec: appsv1.ReplicaSetSpec{
				Replicas: ptr.To(int32(1)),
				Selector: deploy.Spec.Selector,
				Template: deploy.Spec.Template,
			},
		}
		gomega.Expect(k8sClient.Create(ctx, ownedRS)).To(gomega.Succeed())

		revisionKey := deploy.Labels[leaderworkerset.RevisionKey]
		ownedLeaderName := lws.Name + "-abcde"
		ownedLeader := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ownedLeaderName,
				Namespace: ns.Name,
				Labels: map[string]string{
					leaderworkerset.SetNameLabelKey:         lws.Name,
					leaderworkerset.WorkerIndexLabelKey:     "0",
					leaderworkerset.GroupIndexLabelKey:      ownedLeaderName,
					leaderworkerset.GroupUniqueHashLabelKey: ownedLeaderName,
					leaderworkerset.RevisionKey:             revisionKey,
				},
				Annotations: map[string]string{
					leaderworkerset.SizeAnnotationKey:                 "2",
					leaderworkerset.GroupIdentityAnnotationKey:        string(leaderworkerset.GroupIdentityHash),
					leaderworkerset.PodTerminationPolicyAnnotationKey: string(leaderworkerset.ParallelPodTerminationPolicy),
				},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ownedRS, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
			},
			Spec: workerSpec,
		}
		ownedLeader.Spec.Hostname = ownedLeaderName
		ownedLeader.Spec.Subdomain = lws.Name
		gomega.Expect(k8sClient.Create(ctx, ownedLeader)).To(gomega.Succeed())

		ownedWorkersKey := types.NamespacedName{Namespace: ns.Name, Name: ownedLeaderName}
		gomega.Eventually(func() error {
			var sts appsv1.StatefulSet
			return k8sClient.Get(ctx, ownedWorkersKey, &sts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		ginkgo.By("deleting the Hash LWS and verifying owned worker StatefulSet foreground deletion")
		gomega.Expect(k8sClient.Delete(ctx, lws)).To(gomega.Succeed())

		gomega.Eventually(func() bool {
			var sts appsv1.StatefulSet
			err := k8sClient.Get(ctx, ownedWorkersKey, &sts)
			return apierrors.IsNotFound(err) || (err == nil && sts.DeletionTimestamp != nil)
		}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())

		ginkgo.By("verifying the lazy ReplicaSet informer caches only LWS-labeled ReplicaSets and preserves unowned workers")
		var cachedOwnedRS appsv1.ReplicaSet
		gomega.Expect(k8sManager.GetCache().Get(ctx, client.ObjectKeyFromObject(ownedRS), &cachedOwnedRS)).To(gomega.Succeed())
		gomega.Expect(cachedOwnedRS.UID).To(gomega.Equal(ownedRS.UID))

		var cachedUnrelatedRS appsv1.ReplicaSet
		gomega.Expect(apierrors.IsNotFound(k8sManager.GetCache().Get(ctx, client.ObjectKeyFromObject(unrelatedRS), &cachedUnrelatedRS))).To(gomega.BeTrue())
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unrelatedRS), &cachedUnrelatedRS)).To(gomega.Succeed())

		var currentUnownedWorkers appsv1.StatefulSet
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unownedWorkers), &currentUnownedWorkers)).To(gomega.Succeed())
		gomega.Expect(currentUnownedWorkers.DeletionTimestamp).To(gomega.BeNil())

		// Clear test and foregroundDeletion finalizers since garbage collection does not run in envtest.
		gomega.Eventually(func() error {
			var sts appsv1.StatefulSet
			if err := k8sClient.Get(ctx, ownedWorkersKey, &sts); err != nil {
				return client.IgnoreNotFound(err)
			}
			sts.Finalizers = nil
			return k8sClient.Update(ctx, &sts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		gomega.Eventually(func() error {
			var currentLWS leaderworkerset.LeaderWorkerSet
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &currentLWS); err != nil {
				return client.IgnoreNotFound(err)
			}
			currentLWS.Finalizers = nil
			return k8sClient.Update(ctx, &currentLWS)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	})

	// class representing an update
	type update struct {
		lwsUpdateFn       func(*leaderworkerset.LeaderWorkerSet)
		checkLWSState     func(*leaderworkerset.LeaderWorkerSet)
		checkLWSCondition func(context.Context, client.Client, *leaderworkerset.LeaderWorkerSet, time.Duration)
	}
	// class representing a testCase
	type testCase struct {
		makeLeaderWorkerSet func(nsName string) *wrappers.LeaderWorkerSetWrapper
		updates             []*update
	}
	ginkgo.DescribeTable("leaderWorkerSet creating or updating",
		func(tc *testCase) {
			ctx := context.Background()
			// Create test namespace for each entry.
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "lws-ns-",
				},
			}
			gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
			// Create LeaderWorkerSet
			lws := tc.makeLeaderWorkerSet(ns.Name).Obj()
			// Verify LeaderWorkerSet created successfully.
			ginkgo.By(fmt.Sprintf("creating LeaderWorkerSet %s", lws.Name))
			gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())
			var leaderSts appsv1.StatefulSet
			testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
			// create leader pods for lws controller
			gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, int(*lws.Spec.Replicas))).To(gomega.Succeed())
			// Perform a series of updates to LeaderWorkerSet resources and check
			// resulting LeaderWorkerSet state after each update.
			for _, up := range tc.updates {
				var leaderWorkerSet leaderworkerset.LeaderWorkerSet
				gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderWorkerSet)).To(gomega.Succeed())
				if up.lwsUpdateFn != nil {
					up.lwsUpdateFn(&leaderWorkerSet)
				}

				// after update, get the latest lws
				gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderWorkerSet)).To(gomega.Succeed())
				if up.checkLWSState != nil {
					up.checkLWSState(&leaderWorkerSet)
				}
				if up.checkLWSCondition != nil {
					up.checkLWSCondition(ctx, k8sClient, &leaderWorkerSet, testing.Timeout)
				}
			}
		},
		ginkgo.Entry("scale up number of groups", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(2)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateReplicaCount(ctx, k8sClient, lws, int32(3))
						var leaderSts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)).To(gomega.Succeed())
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 2, 3)).To(gomega.Succeed())
					},
					checkLWSState: func(deployment *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, deployment, 3)
						testing.ExpectValidWorkerStatefulSets(ctx, deployment, k8sClient, true)
					},
				},
			},
		}),
		ginkgo.Entry("scale down number of groups", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateReplicaCount(ctx, k8sClient, lws, int32(3))
						var leaderSts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)).To(gomega.Succeed())
						testing.DeleteLeaderPods(ctx, k8sClient, lws)
					},
					checkLWSState: func(deployment *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, deployment, 3)
						testing.ExpectValidWorkerStatefulSets(ctx, deployment, k8sClient, true)
					},
				},
			},
		}),
		ginkgo.Entry("scale down to 0", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(2)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateReplicaCount(ctx, k8sClient, lws, int32(0))
						var leaderSts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)).To(gomega.Succeed())
						testing.DeleteLeaderPods(ctx, k8sClient, lws)
					},
					checkLWSState: func(deployment *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, deployment, 0)
						testing.ExpectValidWorkerStatefulSets(ctx, deployment, k8sClient, true)
					},
				},
			},
		}),
		ginkgo.Entry("scale up from 0", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(0)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateReplicaCount(ctx, k8sClient, lws, int32(3))
						var leaderSts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)).To(gomega.Succeed())
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 3)).To(gomega.Succeed())
					},
					checkLWSState: func(deployment *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, deployment, 3)
						testing.ExpectValidWorkerStatefulSets(ctx, deployment, k8sClient, true)
					},
				},
			},
		}),
		ginkgo.Entry("group size is 1", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Size(1)
			},
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetLeaderPodsToReady(ctx, k8sClient, lws, 0, int(*lws.Spec.Replicas))
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
					},
				},
			},
		}),
		ginkgo.Entry("zero replicas", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(0)
			},
			updates: []*update{
				{
					checkLWSState: func(deployment *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, deployment, 0)
						testing.ExpectValidWorkerStatefulSets(ctx, deployment, k8sClient, true)
					},
				},
			},
		}),
		ginkgo.Entry("Successfully create a leaderworkerset with 2 groups, size as 4.", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					checkLWSState: func(deployment *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderSetExist(ctx, deployment, k8sClient)
						testing.ValidateEvent(ctx, k8sClient, controllers.GroupsProgressing, corev1.EventTypeNormal, "Created leader statefulset test-sample", deployment.Namespace)
						testing.ValidateEvent(ctx, k8sClient, controllers.GroupsProgressing, corev1.EventTypeNormal, "Created worker statefulset for leader pod test-sample-0", deployment.Namespace)
						testing.ValidateEvent(ctx, k8sClient, controllers.GroupsProgressing, corev1.EventTypeNormal, "Created worker statefulset for leader pod test-sample-1", deployment.Namespace)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, deployment, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, deployment, k8sClient, true)
					},
				},
			},
		}),
		ginkgo.Entry("Deleted worker statefulSet will be recreated", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(2)
			},
			updates: []*update{
				{
					// First, wait for the worker StatefulSet to be created
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
					},
				},
				{
					// Delete one worker StatefulSet and verify it is recreated
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var statefulsetToDelete appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &statefulsetToDelete)).To(gomega.Succeed())
						gomega.Expect(k8sClient.Delete(ctx, &statefulsetToDelete)).To(gomega.Succeed())
					},
					checkLWSState: func(deployment *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, deployment, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, deployment, k8sClient, true)
					},
				},
			},
		}),
		ginkgo.Entry("headless service created", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidServices(ctx, k8sClient, lws, 1)
					},
				},
			},
		}),
		ginkgo.Entry("service deleted will be recreated", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidServices(ctx, k8sClient, lws, 1)
					},
				},
				{
					// Fetch the headless service and force delete it, so we can test if it is recreated.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var service corev1.Service
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &service)).To(gomega.Succeed())
						gomega.Expect(k8sClient.Delete(ctx, &service)).To(gomega.Succeed())
					},
					// Service should be recreated during reconciliation
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidServices(ctx, k8sClient, lws, 1)
					},
				},
			},
		}),
		ginkgo.Entry("subdomain policy LeadersSharedWorkersDedicated, more than one headless service created", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).SubdomainPolicy(leaderworkerset.SubdomainUniquePerReplica)
			},
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidServices(ctx, k8sClient, lws, 2)
					},
				},
			},
		}),
		ginkgo.Entry("leader pod template has pod termination policy annotation when Parallel", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).PodTerminationPolicy(leaderworkerset.ParallelPodTerminationPolicy)
			},
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						gomega.Expect(leaderSts.Spec.Template.Annotations[leaderworkerset.PodTerminationPolicyAnnotationKey]).To(gomega.Equal(string(leaderworkerset.ParallelPodTerminationPolicy)))
					},
				},
			},
		}),
		ginkgo.Entry("leader statefulset deleted will be recreated", func() *testCase {
			var deletedStsUID types.UID
			var originalRevisionName string
			return &testCase{
				makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
				updates: []*update{
					{
						// Fetch the leader StatefulSet and force delete it, so we can test if it is recreated.
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							var leaderSts appsv1.StatefulSet
							gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)).To(gomega.Succeed())
							deletedStsUID = leaderSts.UID

							var revisions appsv1.ControllerRevisionList
							gomega.Expect(k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace), client.MatchingLabels{
								leaderworkerset.SetNameLabelKey: lws.Name,
							})).To(gomega.Succeed())
							gomega.Expect(revisions.Items).To(gomega.HaveLen(1))
							originalRevisionName = revisions.Items[0].Name

							gomega.Expect(k8sClient.Delete(ctx, &leaderSts)).To(gomega.Succeed())
						},
						// Leader StatefulSet should be recreated during reconciliation while reusing the existing revision.
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							gomega.Eventually(func(g gomega.Gomega) {
								var leaderSts appsv1.StatefulSet
								g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)).To(gomega.Succeed())
								g.Expect(leaderSts.UID).NotTo(gomega.Equal(deletedStsUID))
							}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
							testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
							testing.ExpectRevisions(ctx, k8sClient, lws, 1)

							var revisions appsv1.ControllerRevisionList
							gomega.Expect(k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace), client.MatchingLabels{
								leaderworkerset.SetNameLabelKey: lws.Name,
							})).To(gomega.Succeed())
							gomega.Expect(revisions.Items).To(gomega.HaveLen(1))
							gomega.Expect(revisions.Items[0].Name).To(gomega.Equal(originalRevisionName))
						},
					},
				},
			}
		}()),
		ginkgo.Entry("Able to get scale subResource information", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var scale autoscalingv1.Scale
						gomega.Expect(k8sClient.SubResource("scale").Get(ctx, lws, &scale)).To(gomega.Succeed())
						gomega.Expect(int32(scale.Spec.Replicas)).To(gomega.Equal(*lws.Spec.Replicas))
						gomega.Expect(int32(scale.Status.Replicas)).To(gomega.Equal(lws.Status.Replicas))
						gomega.Expect(lws.Status.HPAPodSelector).To(gomega.Equal("leaderworkerset.sigs.k8s.io/name=test-sample,leaderworkerset.sigs.k8s.io/worker-index=0"))
					},
				},
			},
		}),
		ginkgo.Entry("HPA is able trigger scaling up/down through scale endpoint", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var scale autoscalingv1.Scale
						gomega.Expect(k8sClient.SubResource("scale").Get(ctx, lws, &scale)).To(gomega.Succeed())
						gomega.Expect(int32(scale.Spec.Replicas)).To(gomega.Equal(*lws.Spec.Replicas))
						gomega.Expect(int32(scale.Status.Replicas)).To(gomega.Equal(lws.Status.Replicas))
						gomega.Expect(lws.Status.HPAPodSelector).To(gomega.Equal("leaderworkerset.sigs.k8s.io/name=test-sample,leaderworkerset.sigs.k8s.io/worker-index=0"))
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						dep := &leaderworkerset.LeaderWorkerSet{ObjectMeta: metav1.ObjectMeta{Namespace: lws.Namespace, Name: lws.Name}}
						scale := &autoscalingv1.Scale{Spec: autoscalingv1.ScaleSpec{Replicas: 3}}
						gomega.Expect(k8sClient.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale))).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() (int32, error) {
							var leaderWorkerSet leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderWorkerSet); err != nil {
								return 0, err
							}
							return *leaderWorkerSet.Spec.Replicas, nil
						}, testing.Timeout, testing.Interval).Should(gomega.Equal(int32(3)))
					},
				},
			},
		}),
		ginkgo.Entry("Test available state", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
					},
				},
			},
		}),
		ginkgo.Entry("Testing condition switch from progressing to available to progressing", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ValidateEvent(ctx, k8sClient, controllers.GroupsProgressing, corev1.EventTypeNormal, "Replicas are progressing, with 0 groups ready of total 2 groups", lws.Namespace)
						// Force groups to ready.
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ValidateEvent(ctx, k8sClient, "AllGroupsReady", corev1.EventTypeNormal, "All replicas are ready, with 2 groups ready of total 2 groups", lws.Namespace)
						// Force a reconcile. Refetch most recent version of LWS, increase replicas.
						patch := client.MergeFrom(&leaderworkerset.LeaderWorkerSet{
							ObjectMeta: metav1.ObjectMeta{
								Namespace: lws.Namespace,
								Name:      lws.Name,
							},
						})
						gomega.Expect(k8sClient.Patch(ctx, &leaderworkerset.LeaderWorkerSet{
							ObjectMeta: metav1.ObjectMeta{
								Namespace: lws.Namespace,
								Name:      lws.Name,
							},
							Spec: leaderworkerset.LeaderWorkerSetSpec{
								Replicas: ptr.To[int32](3),
							},
						}, patch)).To(gomega.Succeed())
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						// Check most recent event.
						testing.ValidateEvent(ctx, k8sClient, controllers.GroupsProgressing, corev1.EventTypeNormal, "Replicas are progressing, with 2 groups ready of total 3 groups", lws.Namespace)
					},
				},
			},
		}),
		ginkgo.Entry("Leader/worker pods/Statefulset have required labels and annotations when exclusive placement enabled", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).ExclusivePlacement()
			},
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, false)
					},
				},
			},
		}),
		ginkgo.Entry("Leader/worker pods/Statefulset have required labels and annotations when exclusive placement is set by placementPolicy", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).ExclusivePlacementPolicy()
			},
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, false)
					},
				},
			},
		}),
		ginkgo.Entry("changing the exclusive-topology annotation rolls out under maxUnavailable", func() *testCase {
			var oldKey string
			return &testCase{
				makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
					return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxUnavailable(2).ExclusivePlacement()
				},
				updates: []*update{
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							scheduleLeaderPods(lws, 4)
							testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
							oldKey = leaderStatefulSetRevisionKey(lws)
						},
					},
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							updateLeaderWorkerSet(lws, func(lws *leaderworkerset.LeaderWorkerSet) { setExclusiveAnnotation(lws, "rack") })
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
							gomega.Expect(leaderStatefulSetRevisionKey(lws)).NotTo(gomega.Equal(oldKey))
						},
					},
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 1)
						},
					},
				},
			}
		}()),
		ginkgo.Entry("changing spec.placementPolicy rolls out under maxUnavailable", func() *testCase {
			var oldKey string
			return &testCase{
				makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
					return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxUnavailable(2).ExclusivePlacementPolicy()
				},
				updates: []*update{
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							scheduleLeaderPods(lws, 4)
							testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
							oldKey = leaderStatefulSetRevisionKey(lws)
						},
					},
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							updateLeaderWorkerSet(lws, func(lws *leaderworkerset.LeaderWorkerSet) { lws.Spec.PlacementPolicy.Topology = "rack" })
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
							gomega.Expect(leaderStatefulSetRevisionKey(lws)).NotTo(gomega.Equal(oldKey))
						},
					},
				},
			}
		}()),
		ginkgo.Entry("moving the exclusive-topology annotation to an equal spec.placementPolicy keeps the revision", func() *testCase {
			var oldKey string
			return &testCase{
				makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
					return wrappers.BuildLeaderWorkerSet(nsName).Replica(2).ExclusivePlacement()
				},
				updates: []*update{
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							scheduleLeaderPods(lws, 2)
							testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
							oldKey = leaderStatefulSetRevisionKey(lws)
						},
					},
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							updateLeaderWorkerSet(lws, func(lws *leaderworkerset.LeaderWorkerSet) {
								topology := lws.Annotations[leaderworkerset.ExclusiveKeyAnnotationKey]
								setExclusiveAnnotation(lws, "")
								lws.Spec.PlacementPolicy = &leaderworkerset.PlacementPolicy{Type: leaderworkerset.PlacementExclusiveTopology, Topology: topology}
							})
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							expectRevisionKeyStays(lws, oldKey)
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
						},
					},
				},
			}
		}()),
		ginkgo.Entry("after a controller upgrade, a revision without recorded placement is re-recorded and later annotation changes roll out", func() *testCase {
			var oldKey string
			var workerSpecs map[string]appsv1.StatefulSetSpec
			return &testCase{
				makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
					return wrappers.BuildLeaderWorkerSet(nsName).Replica(2).ExclusivePlacement()
				},
				updates: []*update{
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							scheduleLeaderPods(lws, 2)
							testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
							oldKey = leaderStatefulSetRevisionKey(lws)
							workerSpecs = workerStatefulSetSpecs(lws)
							gomega.Expect(workerSpecs).To(gomega.HaveLen(2))
						},
					},
					{
						// Simulate the upgrade: the revision is one an older
						// controller created, and the new controller reconciles it.
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							replaceWithLegacyRevision(lws)
							updateLeaderWorkerSet(lws, func(lws *leaderworkerset.LeaderWorkerSet) {
								if lws.Labels == nil {
									lws.Labels = map[string]string{}
								}
								lws.Labels["test.lws/reconcile"] = "upgrade"
							})
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							expectRevisionRecordsPlacement(lws, oldKey)
							expectRevisionKeyStays(lws, oldKey)
							gomega.Consistently(func(g gomega.Gomega) {
								got := workerStatefulSetSpecs(lws)
								g.Expect(got).To(gomega.HaveLen(len(workerSpecs)))
								for name, spec := range workerSpecs {
									g.Expect(apiequality.Semantic.DeepEqual(got[name], spec)).To(gomega.BeTrue(), "worker StatefulSet %s spec changed", name)
								}
							}, 3*time.Second, testing.Interval).Should(gomega.Succeed())
						},
					},
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							updateLeaderWorkerSet(lws, func(lws *leaderworkerset.LeaderWorkerSet) { setExclusiveAnnotation(lws, "rack") })
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 0)
							gomega.Expect(leaderStatefulSetRevisionKey(lws)).NotTo(gomega.Equal(oldKey))
						},
					},
				},
			}
		}()),
		ginkgo.Entry("after a controller upgrade, moving the annotation to an equal spec.placementPolicy in one update keeps the revision", func() *testCase {
			var oldKey string
			var workerSpecs map[string]appsv1.StatefulSetSpec
			return &testCase{
				makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
					return wrappers.BuildLeaderWorkerSet(nsName).Replica(2).ExclusivePlacement()
				},
				updates: []*update{
					{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							scheduleLeaderPods(lws, 2)
							testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
							testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
							oldKey = leaderStatefulSetRevisionKey(lws)
							workerSpecs = workerStatefulSetSpecs(lws)
							gomega.Expect(workerSpecs).To(gomega.HaveLen(2))
						},
					},
					{
						// The upgraded controller first reconciles the LeaderWorkerSet
						// after the annotation was already moved to the field.
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							replaceWithLegacyRevision(lws)
							updateLeaderWorkerSet(lws, func(lws *leaderworkerset.LeaderWorkerSet) {
								lws.Spec.PlacementPolicy = &leaderworkerset.PlacementPolicy{
									Type:     leaderworkerset.PlacementExclusiveTopology,
									Topology: lws.Annotations[leaderworkerset.ExclusiveKeyAnnotationKey],
								}
								setExclusiveAnnotation(lws, "")
							})
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							gomega.Expect(lws.Spec.PlacementPolicy).NotTo(gomega.BeNil())
							expectRevisionRecordsPlacement(lws, oldKey)
							expectRevisionKeyStays(lws, oldKey)
							testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
							gomega.Consistently(func(g gomega.Gomega) {
								got := workerStatefulSetSpecs(lws)
								g.Expect(got).To(gomega.HaveLen(len(workerSpecs)))
								for name, spec := range workerSpecs {
									g.Expect(apiequality.Semantic.DeepEqual(got[name], spec)).To(gomega.BeTrue(), "worker StatefulSet %s spec changed", name)
								}
							}, 3*time.Second, testing.Interval).Should(gomega.Succeed())
						},
					},
				},
			}
		}()),
		ginkgo.Entry("Pod restart will not recreate the pod group when restart policy is None", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).RestartPolicy(leaderworkerset.NoneRestartPolicy).Replica(1).Size(4)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
						// delete one worker pod
						var workers corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
						gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						gomega.Expect(leaderPod.DeletionTimestamp == nil).To(gomega.BeTrue())
						var leaders corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &leaders, client.InNamespace(lws.Namespace), &client.MatchingLabels{leaderworkerset.WorkerIndexLabelKey: "0"})).To(gomega.Succeed())
						gomega.Expect(len(leaders.Items)).To(gomega.Equal(1))
						var workers corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
						gomega.Expect(len(workers.Items)).To(gomega.Equal(2))
					},
				},
			},
		}),
		ginkgo.Entry("Pod restart will delete the pod group when restart policy is RecreateGroupOnPodRestart", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Replica(1).Size(4)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
						// delete one worker pod
						var workers corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
						gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						// we could only check the leader pod is marked for deletion since it will be pending on its dependents; and the dependents
						// won't be deleted automatically in integration test
						var leaderPod corev1.Pod
						// The controller deletes the leader pod asynchronously after
						// observing the worker pod deletion, so poll until it is marked
						// for deletion.
						gomega.Eventually(func() bool {
							gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
							return leaderPod.DeletionTimestamp != nil
						}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
						testing.ValidateEvent(ctx, k8sClient, "RecreateGroup", corev1.EventTypeNormal, "Worker pod test-sample-0-1 failed, deleted leader pod test-sample-0 to recreate group 0", lws.Namespace)
						gomega.Eventually(func() float64 {
							return testutil.ToFloat64(metrics.GroupRecreationsTotal.WithLabelValues(lws.Namespace, lws.Name, metrics.GroupRecreateReasonPodRestart))
						}, testing.Timeout, testing.Interval).Should(gomega.Equal(float64(1)))
					},
				},
			},
		}),
		ginkgo.Entry("maxGroupRestarts zero terminates the exhausted group and retains its Pods", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Replica(1).Size(4).MaxGroupRestarts(0)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
						var workers corev1.PodList
						gomega.Eventually(func() int {
							gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
							return len(workers.Items)
						}, testing.Timeout, testing.Interval).Should(gomega.Equal(3))
						gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Eventually(func() bool {
							gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
							return leaderPod.DeletionTimestamp != nil && leaderPod.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true"
						}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
						gomega.Expect(leaderPod.Finalizers).To(gomega.ContainElement(leaderworkerset.GroupRestartBudgetCleanupFinalizer))
						var workers corev1.PodList
						gomega.Eventually(func() bool {
							gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
							if len(workers.Items) == 0 {
								return false
							}
							for i := range workers.Items {
								found := false
								for _, finalizer := range workers.Items[i].Finalizers {
									if finalizer == leaderworkerset.GroupRestartBudgetCleanupFinalizer {
										found = true
										break
									}
								}
								if !found {
									return false
								}
							}
							return true
						}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
						// A zero budget suppresses the first recreation without consuming
						// or synthesizing a restart count.
						gomega.Expect(lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]).To(gomega.BeEmpty())
						testing.ExpectDegradedCondition(ctx, k8sClient, lws, "ReplicaRestartBudgetExceeded")
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						lws.Spec.LeaderWorkerTemplate.MaxGroupRestarts = ptr.To[int32](1)
						gomega.Expect(k8sClient.Update(ctx, lws)).To(gomega.Succeed())
						// Trigger another Pod reconcile after the spec edit. Changing the
						// limit must not recover an already terminating group.
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						if leaderPod.Annotations == nil {
							leaderPod.Annotations = map[string]string{}
						}
						leaderPod.Annotations["test.lws/reconcile"] = "after-limit-change"
						gomega.Expect(k8sClient.Update(ctx, &leaderPod)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Consistently(func() bool {
							gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
							if leaderPod.DeletionTimestamp == nil || leaderPod.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] != "true" {
								return false
							}
							for _, finalizer := range leaderPod.Finalizers {
								if finalizer == leaderworkerset.GroupRestartBudgetCleanupFinalizer {
									return true
								}
							}
							return false
						}, 2*time.Second, testing.Interval).Should(gomega.BeTrue())
						gomega.Expect(lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]).To(gomega.BeEmpty())
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						if leaderPod.Annotations == nil {
							leaderPod.Annotations = map[string]string{}
						}
						leaderPod.Annotations[leaderworkerset.GroupRestartBudgetRecoverAnnotationKey] = "true"
						gomega.Expect(k8sClient.Update(ctx, &leaderPod)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						// envtest does not run the garbage collector, so the foreground
						// deletion finalizer may keep the leader object present. Recovery
						// must still remove the budget finalizers and clear this group.
						gomega.Eventually(func() bool {
							var leaderPod corev1.Pod
							err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)
							if apierrors.IsNotFound(err) {
								return true
							}
							gomega.Expect(err).To(gomega.Succeed())
							for _, finalizer := range leaderPod.Finalizers {
								if finalizer == leaderworkerset.GroupRestartBudgetCleanupFinalizer {
									return false
								}
							}
							return true
						}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
						gomega.Eventually(func() bool {
							var workers corev1.PodList
							gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
							for i := range workers.Items {
								for _, finalizer := range workers.Items[i].Finalizers {
									if finalizer == leaderworkerset.GroupRestartBudgetCleanupFinalizer {
										return false
									}
								}
							}
							return true
						}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
						gomega.Expect(lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]).To(gomega.BeEmpty())
					},
				},
			},
		}),
		ginkgo.Entry("maxGroupRestarts one consumes the first restart", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Replica(1).Size(4).MaxGroupRestarts(1)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
						var workers corev1.PodList
						gomega.Eventually(func() int {
							gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
							return len(workers.Items)
						}, testing.Timeout, testing.Interval).Should(gomega.Equal(3))
						gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Eventually(func() bool {
							gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
							return leaderPod.DeletionTimestamp != nil
						}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
						var counts map[string]int32
						gomega.Expect(json.Unmarshal([]byte(lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]), &counts)).To(gomega.Succeed())
						countKey := fmt.Sprintf("%s/%s", leaderPod.Labels[leaderworkerset.RevisionKey], leaderPod.Labels[leaderworkerset.GroupIndexLabelKey])
						gomega.Expect(counts[countKey]).To(gomega.Equal(int32(1)))
					},
				},
			},
		}),
		ginkgo.Entry("Pod restart will not recreate the pod group when restart policy is RecreateGroupOnPodRestart, RecreateGroupAfterStart annotation is set, and a pod is pending", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).Replica(1).Size(4).RestartGroupAfterStartAnnotation()
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
						// delete one worker pod
						var workers corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
						testing.SetPodToPending(ctx, k8sClient, lws.Name+"-0-2", lws)
						gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						gomega.Expect(leaderPod.DeletionTimestamp == nil).To(gomega.BeTrue())
						var leaders corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &leaders, client.InNamespace(lws.Namespace), &client.MatchingLabels{leaderworkerset.WorkerIndexLabelKey: "0"})).To(gomega.Succeed())
						gomega.Expect(len(leaders.Items)).To(gomega.Equal(1))
						var workers corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
						gomega.Expect(len(workers.Items)).To(gomega.Equal(2))
					},
				},
			},
		}),
		ginkgo.Entry("Pod restart will not recreate the pod group when restart policy is RecreateGroupAfterStart, and a pod is pending", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).Replica(1).Size(4)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
						// delete one worker pod
						var workers corev1.PodList
						gomega.Eventually(func() int {
							gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
							return len(workers.Items)
						}, testing.Timeout, testing.Interval).Should(gomega.Equal(3))
						testing.SetPodToPending(ctx, k8sClient, lws.Name+"-0-2", lws)
						gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						gomega.Expect(leaderPod.DeletionTimestamp == nil).To(gomega.BeTrue())
						var leaders corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &leaders, client.InNamespace(lws.Namespace), &client.MatchingLabels{leaderworkerset.WorkerIndexLabelKey: "0"})).To(gomega.Succeed())
						gomega.Expect(len(leaders.Items)).To(gomega.Equal(1))
						var workers corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
						gomega.Expect(len(workers.Items)).To(gomega.Equal(2))
					},
				},
			},
		}),
		ginkgo.Entry("Pod restart will not recreate the pod group when restart policy is RecreateGroupAfterStart, and a pod cannot be scheduled", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).Replica(1).Size(4)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
						var workers corev1.PodList
						gomega.Eventually(func() int {
							gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
							return len(workers.Items)
						}, testing.Timeout, testing.Interval).Should(gomega.Equal(3))
						testing.SetPodScheduled(ctx, k8sClient, leaderPod.Name, lws, corev1.ConditionFalse, corev1.PodReasonUnschedulable)
						// delete one worker pod
						gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ValidateEvent(ctx, k8sClient, "GroupUnschedulable", corev1.EventTypeWarning, fmt.Sprintf("Skipped recreating group 0 because pod %s cannot be scheduled", lws.Name+"-0"), lws.Namespace)
						gomega.Eventually(func(g gomega.Gomega) {
							var current leaderworkerset.LeaderWorkerSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
							progressing := meta.FindStatusCondition(current.Status.Conditions, string(leaderworkerset.LeaderWorkerSetProgressing))
							g.Expect(progressing).NotTo(gomega.BeNil())
							g.Expect(progressing.Status).To(gomega.Equal(metav1.ConditionTrue))
							g.Expect(progressing.Reason).To(gomega.Equal("GroupUnschedulable"))
							g.Expect(progressing.Message).To(gomega.Equal("1 replica(s) cannot be scheduled"))
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						gomega.Expect(leaderPod.DeletionTimestamp).To(gomega.BeNil())
					},
				},
				{
					// The scheduler places the leader; the reason must follow without any StatefulSet change.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodScheduled(ctx, k8sClient, lws.Name+"-0", lws, corev1.ConditionTrue, "")
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
					},
				},
			},
		}),
		ginkgo.Entry("Pod restart will recreate the pod group when restart policy is RecreateGroupAfterStart, and no pod is pending", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).Replica(1).Size(4)
			},
			updates: []*update{
				func() *update {
					var deletedPodName string
					return &update{
						lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
							var leaderPod corev1.Pod
							gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
							testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
							var workers corev1.PodList
							gomega.Eventually(func() int {
								gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
								return len(workers.Items)
							}, testing.Timeout, testing.Interval).Should(gomega.Equal(3))
							// set all Pods status to running
							testing.SetPodToRunning(ctx, k8sClient, leaderPod.Name, lws)
							for _, worker := range workers.Items {
								testing.SetPodToRunning(ctx, k8sClient, worker.Name, lws)
							}
							deletedPodName = workers.Items[0].Name
							// delete one worker pod
							gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
						},
						checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
							var leaderPod corev1.Pod
							gomega.Eventually(func() bool {
								gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
								return leaderPod.DeletionTimestamp != nil
							}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
							expectedMessage := fmt.Sprintf("Worker pod %s failed, deleted leader pod %s to recreate group 0", deletedPodName, lws.Name+"-0")
							testing.ValidateEvent(ctx, k8sClient, "RecreateGroup", corev1.EventTypeNormal, expectedMessage, lws.Namespace)
						},
					}
				}(),
			},
		}),
		ginkgo.Entry("maxGroupRestarts is consumed by RecreateGroupAfterStart", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).RestartPolicy(leaderworkerset.RecreateGroupAfterStart).Replica(1).Size(4).MaxGroupRestarts(1)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
						var workers corev1.PodList
						gomega.Eventually(func() int {
							gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
							return len(workers.Items)
						}, testing.Timeout, testing.Interval).Should(gomega.Equal(3))
						for _, worker := range workers.Items {
							testing.SetPodToRunning(ctx, k8sClient, worker.Name, lws)
						}
						testing.SetPodToRunning(ctx, k8sClient, leaderPod.Name, lws)
						gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Eventually(func() bool {
							gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
							return leaderPod.DeletionTimestamp != nil
						}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
						var counts map[string]int32
						gomega.Expect(json.Unmarshal([]byte(lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]), &counts)).To(gomega.Succeed())
						countKey := fmt.Sprintf("%s/%s", leaderPod.Labels[leaderworkerset.RevisionKey], leaderPod.Labels[leaderworkerset.GroupIndexLabelKey])
						gomega.Expect(counts[countKey]).To(gomega.Equal(int32(1)))
					},
				},
			},
		}),
		ginkgo.Entry("Replicas are processing will set condition to progressing with correct message with correct event", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ValidateEvent(ctx, k8sClient, controllers.GroupsProgressing, corev1.EventTypeNormal, "Replicas are progressing, with 0 groups ready of total 2 groups", lws.Namespace)
					},
				},
			},
		}),
		ginkgo.Entry("Ensure UpdateInProgress condition is not set during LWS initialization", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxSurge(2)
			},
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						gomega.Expect(func() error {
							for _, c := range lws.Status.Conditions {
								if c.Type == string(leaderworkerset.LeaderWorkerSetUpdateInProgress) && c.Status == metav1.ConditionTrue {
									return fmt.Errorf("UpdateInProgress condition is not expected")
								}
							}
							return nil
						}()).To(gomega.Succeed())
					},
				},
			},
		}),
		ginkgo.Entry("Test default progressing state", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
							lws.Status.Conditions = []metav1.Condition{}
							g.Expect(k8sClient.Status().Update(ctx, lws)).To(gomega.Succeed())
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
					},
				},
			},
		}),
		ginkgo.Entry("Leaderworkerset has available state with correct event", &testCase{
			makeLeaderWorkerSet: wrappers.BuildLeaderWorkerSet,
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ValidateEvent(ctx, k8sClient, "AllGroupsReady", corev1.EventTypeNormal, "All replicas are ready, with 2 groups ready of total 2 groups", lws.Namespace)
					},
				},
			},
		}),

		// Rolling update test cases
		ginkgo.Entry("leaderTemplate changed with default strategy", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Check the rolling update initial state.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateLeaderTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						// This should be 4 at the first step, however, reconciliation syncs quickly and
						// soon updated to 3 (replicas-maxUnavailable), it's fine here.
						testing.ValidateEvent(ctx, k8sClient, controllers.GroupsUpdating, corev1.EventTypeNormal, "Updating replica 3", lws.Namespace)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// Rolling update 1 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ValidateEvent(ctx, k8sClient, controllers.GroupsUpdating, corev1.EventTypeNormal, "Updating replica 2", lws.Namespace)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 1)
					},
				},
				{
					// Update the 1-index replica will not change the partition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 2)
					},
				},
				{
					// Make the 3-index replica unready will not move the partition back.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var sts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-3", Namespace: lws.Namespace}, &sts)).To(gomega.Succeed())
						testing.SetStatefulsetToUnReady(ctx, k8sClient, &sts)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						// 3-index status is unready but template already updated.
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 2)
					},
				},
				{
					// Rolling update all the replicas will make the leader statefulset ready again.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
			},
		}),
		ginkgo.Entry("workerTemplate changed with maxUnavailable=2", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxUnavailable(2)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// Rolling update index-3 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 1)
					},
				},
				{
					// Rolling update index-2 replicas.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-2", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 2)
					},
				},
				{
					// Rolling update the rest 2 replicas.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-0", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
			},
		}),
		ginkgo.Entry("workerTemplate changed with maxUnavailable greater than replicas", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxUnavailable(10)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// Set all groups to ready.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with both worker template and number of replicas changed", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Update the worker template and the replicas.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderworkerset leaderworkerset.LeaderWorkerSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset)).To(gomega.Succeed())
						leaderworkerset.Spec.Replicas = ptr.To[int32](6)
						leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
						gomega.Expect(k8sClient.Update(ctx, &leaderworkerset)).To(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: leaderworkerset.Name, Namespace: leaderworkerset.Namespace}, &leaderSts)).To(gomega.Succeed())
						// Manually create leader pods here because we have no statefulset controller.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 4, 6)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						// With baseline=4 and default maxUnavailable=1 (floor=3), Pending scale-up
						// ordinals 4..5 do not consume baseline budget, so partition steps to 3.
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						// We haven't set the replica-4, replica-5 to ready, so the readyReplicas is 4, the updatedReplicas is 0.
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// Set all groups to ready.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 6)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 6)
					},
				},
			},
		}),
		ginkgo.Entry("combined template update and scale-up replaces baseline replica while addition stays Pending (#717)", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(1).Size(2)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 1)
						gomega.Eventually(func(g gomega.Gomega) {
							var sts appsv1.StatefulSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &sts)).To(gomega.Succeed())
							sts.Status.ObservedGeneration = sts.Generation
							sts.Status.Replicas = *sts.Spec.Replicas
							sts.Status.UpdateRevision = "sts-" + sts.Labels[leaderworkerset.RevisionKey]
							sts.Status.CurrentRevision = sts.Status.UpdateRevision
							g.Expect(k8sClient.Status().Update(ctx, &sts)).To(gomega.Succeed())
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
					},
				},
				{
					// Scale 1 -> 2 and update worker template while new ordinal 1 stays Pending;
					// simulate a StatefulSetController without native maxUnavailable that observes generations without deleting ordinal 0.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func(g gomega.Gomega) {
							var current leaderworkerset.LeaderWorkerSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
							current.Spec.Replicas = ptr.To[int32](2)
							current.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							g.Expect(k8sClient.Update(ctx, &current)).To(gomega.Succeed())
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						// Wait for leader StatefulSet to scale to 2 on the new revision, then create Pending ordinal 1.
						var leaderSts appsv1.StatefulSet
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)).To(gomega.Succeed())
							g.Expect(*leaderSts.Spec.Replicas).To(gomega.Equal(int32(2)))
							g.Expect(leaderSts.Annotations["leaderworkerset.sigs.k8s.io/rollout-baseline-replicas"]).To(gomega.Equal("1"))
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 1, 2)).To(gomega.Succeed())
						testing.SetPodToPending(ctx, k8sClient, lws.Name+"-1", lws)

						// Acknowledge each leader StatefulSet generation so partition drops to 0
						// and stale ordinal 0 is foreground-deleted despite Pending ordinal 1.
						gomega.Eventually(func(g gomega.Gomega) {
							var sts appsv1.StatefulSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &sts)).To(gomega.Succeed())
							if sts.Status.ObservedGeneration < sts.Generation {
								sts.Status.ObservedGeneration = sts.Generation
								sts.Status.Replicas = *sts.Spec.Replicas
								sts.Status.UpdateRevision = "sts-" + sts.Labels[leaderworkerset.RevisionKey]
								g.Expect(k8sClient.Status().Update(ctx, &sts)).To(gomega.Succeed())
							}
							g.Expect(*sts.Spec.UpdateStrategy.RollingUpdate.Partition).To(gomega.Equal(int32(0)))
							var pod0 corev1.Pod
							g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &pod0)).To(gomega.Succeed())
							g.Expect(pod0.DeletionTimestamp).NotTo(gomega.BeNil())
							g.Expect(pod0.Finalizers).To(gomega.ContainElement(metav1.FinalizerDeleteDependents))
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
					},
				},
				{
					// Simulate GC finishing foreground deletion and StatefulSetController recreating ordinal 0 on the new revision.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var oldWorkerSts appsv1.StatefulSet
						if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &oldWorkerSts); err == nil {
							gomega.Expect(k8sClient.Delete(ctx, &oldWorkerSts)).To(gomega.Succeed())
						}
						gomega.Eventually(func(g gomega.Gomega) {
							var pod0 corev1.Pod
							err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &pod0)
							if err == nil && len(pod0.Finalizers) > 0 {
								pod0.Finalizers = nil
								g.Expect(k8sClient.Update(ctx, &pod0)).To(gomega.Succeed())
							}
							g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &pod0)).NotTo(gomega.Succeed())
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 1)).To(gomega.Succeed())
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
						gomega.Eventually(func(g gomega.Gomega) {
							var sts appsv1.StatefulSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &sts)).To(gomega.Succeed())
							sts.Status.ObservedGeneration = sts.Generation
							sts.Status.Replicas = *sts.Spec.Replicas
							sts.Status.CurrentRevision = sts.Status.UpdateRevision
							g.Expect(k8sClient.Status().Update(ctx, &sts)).To(gomega.Succeed())
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						gomega.Eventually(func(g gomega.Gomega) {
							var sts appsv1.StatefulSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &sts)).To(gomega.Succeed())
							g.Expect(sts.Annotations).NotTo(gomega.HaveKey("leaderworkerset.sigs.k8s.io/rollout-baseline-replicas"))
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
				},
			},
		}),
		ginkgo.Entry("combined template update and scale-up with maxUnavailable=0 waits for whole-group ready addition", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(2).Size(2).MaxUnavailable(0).MaxSurge(1)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
					},
				},
				{
					// Scale 2 -> 4 and update worker template: with maxUnavailable=0 (floor=2),
					// partition stays at 2 even if ordinal 2's leader is Ready while its worker is not.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func(g gomega.Gomega) {
							var current leaderworkerset.LeaderWorkerSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
							current.Spec.Replicas = ptr.To[int32](4)
							current.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							g.Expect(k8sClient.Update(ctx, &current)).To(gomega.Succeed())
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)).To(gomega.Succeed())
							g.Expect(*leaderSts.Spec.Replicas).To(gomega.Equal(int32(5)))
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 2, 5)).To(gomega.Succeed())
						// Make ONLY leader pod of group 2 Ready (worker StatefulSet remains unready).
						testing.SetLeaderPodToReady(ctx, k8sClient, lws.Name+"-2", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
					},
				},
				{
					// Once group 2 is whole-group Ready, partition advances from 2 to 1.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-2", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 5)
						testing.DeleteLeaderPods(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
					},
				},
			},
		}),
		ginkgo.Entry("combined rollout handles growth beyond surge and subsequent scale-down", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(2).Size(2).MaxUnavailable(0).MaxSurge(1)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
					},
				},
				{
					// Start a pure template rollout at replicas=2 with maxSurge=1 (sts.Spec.Replicas=3, baseline="2"),
					// then grow desired replicas beyond active surge to 5 while baseline stays "2" (floor=2).
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.UpdateReplicaCount(ctx, k8sClient, lws, 5)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						// Pass 1 grows sts to 5, pass 2 expands surge to 6 while preserving partition=2 and baseline="2".
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						gomega.Eventually(func(g gomega.Gomega) {
							var sts appsv1.StatefulSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &sts)).To(gomega.Succeed())
							g.Expect(sts.Annotations["leaderworkerset.sigs.k8s.io/rollout-baseline-replicas"]).To(gomega.Equal("2"))
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
				},
				{
					// Scale down mid-rollout below baseline (5 -> 1): baseline clamps to "1" and sts shrinks to 2 (1 + 1 surge).
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateReplicaCount(ctx, k8sClient, lws, 1)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
						gomega.Eventually(func(g gomega.Gomega) {
							var sts appsv1.StatefulSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &sts)).To(gomega.Succeed())
							g.Expect(sts.Annotations["leaderworkerset.sigs.k8s.io/rollout-baseline-replicas"]).To(gomega.Equal("1"))
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
				},
				{
					// Once surge group 1 is whole-group Ready on the new revision, partition drops to 0;
					// once group 0 finishes updating, surge is reclaimed and baseline is cleared.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-0", lws)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 1)
						testing.DeleteLeaderPods(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 1)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						gomega.Eventually(func(g gomega.Gomega) {
							var sts appsv1.StatefulSet
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &sts)).To(gomega.Succeed())
							g.Expect(sts.Annotations).NotTo(gomega.HaveKey("leaderworkerset.sigs.k8s.io/rollout-baseline-replicas"))
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
				},
			},
		}),
		ginkgo.Entry("replicas increases during rolling update", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// Rolling update index-3 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 1)
					},
				},
				{
					// Update the replicas during rolling update.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderworkerset leaderworkerset.LeaderWorkerSet

						gomega.Eventually(func() error {
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.Replicas = ptr.To[int32](6)
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: leaderworkerset.Name, Namespace: leaderworkerset.Namespace}, &leaderSts)).To(gomega.Succeed())
						// Manually create leader pods here because we have no statefulset controller.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 4, 6)).To(gomega.Succeed())
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-4", lws)
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-5", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						// Baseline remains 4 (floor=3); with groups 3, 4, 5 Ready on the new revision,
						// surviving Ready updated groups already meet floor, so partition drops to 0.
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 3)
					},
				},
				{
					// Set all groups to ready.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 6)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 6)
					},
				},
			},
		}),
		ginkgo.Entry("replicas decreases during rolling update", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(6)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 6)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 6)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image = "docker.io/nginxinc/nginx-unprivileged:1.26"
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 0)
					},
				},
				{
					// Update the replicas during rolling update.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderworkerset leaderworkerset.LeaderWorkerSet

						gomega.Eventually(func() error {
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.Replicas = ptr.To[int32](3)
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
						// Manually delete leader pods here because we have no statefulset controller.
						testing.DeleteLeaderPods(ctx, k8sClient, &leaderworkerset)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 0)
					},
				},
				{
					// Set all groups to ready.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 3)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 3)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with maxUnavailable zero and maxSurge set", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxUnavailable(0).MaxSurge(1)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						// Create leader pod for maxSurge.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, int(*lws.Spec.Replicas), int(*lws.Spec.Replicas)+1)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// Rolling update index-4 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-4", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 5, 1)
					},
				},
				{
					// Rolling update index-3 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 5, 2)
					},
				},
				{
					// Rolling update index-2 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-2", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 5, 3)
					},
				},
				{
					// Rolling update index-1 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 5, 4)
					},
				},
				{
					// Rolling update index-0 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-0", lws)
						// Reclaim the replica.
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 4, 5)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with maxSurge set", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxSurge(1)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						// Create leader pod for maxSurge.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, int(*lws.Spec.Replicas), int(*lws.Spec.Replicas)+1)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// Rolling update index-4 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-4", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 5, 1)
					},
				},
				{
					// Rolling update index-3 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 5, 2)
					},
				},
				{
					// Rolling update index-2 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-2", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 5, 3)
					},
				},
				{
					// Rolling update index-1 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
						// Reclaim the replica.
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 4, 5)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 3)
					},
				},
				{
					// Rolling update index-0 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-0", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with maxUnavailable and maxSurge set", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxSurge(2).MaxUnavailable(2)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						// Create leader pods for maxSurge.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 4, 6)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						// partition drops to replicas - maxUnavailable = 4 - 2 = 2
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						// none of the new pods are updated and ready yet
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// the two old pods (index 2 and 3) update and become ready
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-2", lws)
						// Reclaim from 6 to 4 to match the 4 final replicas
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 4, 6)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 2)
					},
				},
				{
					// the remaining two old pods (index 0 and 1) update and become ready
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-0", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with replicas scaled up and maxSurge set", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).MaxSurge(2)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
					},
				},
				{
					// Update the worker template and replicas.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							leaderworkerset.Spec.Replicas = ptr.To[int32](4)
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						// Create leader pod for maxSurge.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 2, 6)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						// With baseline=2 and default maxUnavailable=1 (floor=1), partition advances to 1.
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
					},
				},
				{
					// Set all groups to ready.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 6)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.DeleteLeaderPods(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with replicas scaled down and maxSurge set", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(6).MaxSurge(2)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 6)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 6)
					},
				},
				{
					// Update the worker template and replicas.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							leaderworkerset.Spec.Replicas = ptr.To[int32](3)
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 5)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						// Partition is updated from 3 to 2.
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
					},
				},
				{
					// Set all groups to ready.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 5, 6)
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 5)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.DeleteLeaderPods(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 3)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with maxSurge greater than replicas", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).MaxSurge(4)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						// Create leader pod for maxSurge.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 2, 3)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
					},
				},
				{
					// Set all groups to ready.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 3)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.DeleteLeaderPods(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
					},
				},
			},
		}),
		ginkgo.Entry("scale up and down during rolling update with maxSurge set", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxSurge(2)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						// Create leader pod for maxSurge.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 4, 6)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// Scale up during rolling update.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.Replicas = ptr.To[int32](6)
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						// Create leader pod for maxSurge.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 6, 8)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 8)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						// The last 2 replicas are updated but not ready.
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 2)
					},
				},
				{
					// Rolling update last two replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-7", lws)
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-6", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 8)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						// Baseline=4 (floor=3): group 0 (Ready old) + groups 6, 7 (Ready updated) = 3 >= floor,
						// so partition advances to 1 despite Pending ordinals 4 and 5.
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 2)
					},
				},
				{
					// Scale down during rolling update.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.Replicas = ptr.To[int32](2)
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 4, 8)
						// Reclaim the last replica.
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 3, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 0)
					},
				},
				{
					// Rolling update index-2 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-2", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 1)
					},
				},
				{
					// Rolling update index-1 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
						// Reclaim the last replica.
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 2, 3)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 1)
					},
				},
				{
					// Rolling update index-0 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-0", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
					},
				},
			},
		}),
		ginkgo.Entry("multiple rolling update with maxSurge set", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxSurge(2)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
						testing.ExpectRevisions(ctx, k8sClient, lws, 1)
					},
				},
				{
					// Update the worker template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						// Create leader pod for maxSurge.
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 4, 6)).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
					},
				},
				{
					// Rolling update last two replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-5", lws)
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-4", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 2)
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
					},
				},
				{
					// Update the worker template again.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker-2"
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						// Partition will transit from 4 to 3.
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 0)
						testing.ExpectRevisions(ctx, k8sClient, lws, 3)
					},
				},
				{
					// Set all groups to ready.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						// We didn't delete the leader pod yet.
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 6)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.DeleteLeaderPods(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
						testing.ExpectRevisions(ctx, k8sClient, lws, 1)
					},
				},
			},
		}),
		ginkgo.Entry("rollback during a rolling update reuses the revision of the previous template", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4)
			},
			updates: []*update{
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectRevisions(ctx, k8sClient, lws, 1)
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
					},
				},
				{
					// Update group 3 to the new template.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-3")
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
					},
				},
				{
					// Roll back to the previous template before the update completes.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "worker"
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						// Group 3 still runs the new template, so the rollback is a rolling update.
						// The previous template still has its revision, which is reused rather than created a second time.
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						// Truncation leaves a single revision for the restored template.
						testing.ExpectRevisions(ctx, k8sClient, lws, 1)
					},
				},
			},
		}),
		ginkgo.Entry("Not updated worker gets recreated with old worker spec if restarted during update", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
						testing.ExpectRevisions(ctx, k8sClient, lws, 1)
					},
				},
				{
					// Check the rolling update initial state.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
					},
				},
				{
					// Rolling update 1 replica.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-3")
						testing.ExpectNotUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-2")
						testing.ExpectNotUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-1")
						testing.ExpectNotUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-0")
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 1)
					},
				},
				{
					// Delete the leaderPod and re-create it to force workerSts to be created
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 0, 1)
						var leaderSts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)).To(gomega.Succeed())
						testing.CreateLeaderPodsFromRevisionNumber(ctx, leaderSts, k8sClient, lws, 0, 1, 1)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-3")
						testing.ExpectNotUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-2")
						testing.ExpectNotUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-1")
						testing.ExpectNotUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-0")
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
					},
				},
				{
					// Rolling update all the replicas will make the leader statefulset ready again.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectRevisions(ctx, k8sClient, lws, 1)
					},
				},
			},
		}),
		ginkgo.Entry("Not updated worker gets recreated with old size if restarted during update that changes size", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).Size(4)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
						testing.ExpectRevisions(ctx, k8sClient, lws, 1)
					},
				},
				{
					// Trigger a rolling update that changes both the worker template and the size (4 -> 2).
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						gomega.Eventually(func() error {
							var leaderworkerset leaderworkerset.LeaderWorkerSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderworkerset); err != nil {
								return err
							}
							leaderworkerset.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker-name"
							leaderworkerset.Spec.LeaderWorkerTemplate.Size = ptr.To[int32](2)
							return k8sClient.Update(ctx, &leaderworkerset)
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
					},
				},
				{
					// Rolling update 1 replica so the partition keeps the 0-index group on the old revision.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-3")
						testing.ExpectNotUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-0")
						testing.ExpectRevisions(ctx, k8sClient, lws, 2)
					},
				},
				{
					// Delete the not-yet-updated 0-index leader pod and re-create it from the old
					// revision, like the statefulset controller would while the pod is still below
					// the partition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 0, 1)
						var leaderSts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)).To(gomega.Succeed())
						testing.CreateLeaderPodsFromRevisionNumber(ctx, leaderSts, k8sClient, lws, 0, 1, 1)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						// The worker statefulset must be recreated entirely from the old revision:
						// not only the old pod template, but also the old size, i.e. 4-1=3 worker
						// replicas and a size annotation of 4. Mixing the old template with the
						// live size breaks the still-not-updated group.
						testing.ExpectNotUpdatedWorkerStatefulSet(ctx, k8sClient, lws, lws.Name+"-0")
						gomega.Eventually(func() error {
							var sts appsv1.StatefulSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &sts); err != nil {
								return err
							}
							gotSize := sts.Spec.Template.Annotations[leaderworkerset.SizeAnnotationKey]
							if *sts.Spec.Replicas != 3 || gotSize != "4" {
								return fmt.Errorf("worker statefulset %s should be rebuilt entirely from the old revision: want replicas=3 (old size 4 - 1) and size annotation=4, got replicas=%d and size annotation=%s", sts.Name, *sts.Spec.Replicas, gotSize)
							}
							return nil
						}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
					},
				},
			},
		}),
		ginkgo.Entry("leader with RecreateGroupOnPodRestart only gets restarted once during rolling update", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-3", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Check the rolling update initial state.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 0)
					},
				},
				{
					// Update LeaderPod. Triggers the first restart
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 1)
					},
				},
				{ // The workerPods are deleted to update them. This should not delete the leaderPod
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.DeleteWorkerPods(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-3", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						gomega.Consistently(func(g gomega.Gomega) {
							var current corev1.Pod
							g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-3", Namespace: lws.Namespace}, &current)).To(gomega.Succeed())
							g.Expect(current.UID).To(gomega.Equal(leaderPod.UID))
							g.Expect(current.DeletionTimestamp).To(gomega.BeNil())
						}, 3*time.Second, testing.Interval).Should(gomega.Succeed())
					},
				},
				{
					// Rolling update all the replicas will make the leader statefulset ready again.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
						// Need to create the updated workerPods since the sts controller doesn't exist in integration tests
						var leaderPod corev1.Pod
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-3", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
						testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)

					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
					},
				},
				{ // Validate that RecreateGroupOnPodRestart works as intended after update
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var workers corev1.PodList
						gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), &client.MatchingLabels{"worker.pod": "workers", leaderworkerset.GroupIndexLabelKey: "3"})).To(gomega.Succeed())
						gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						// we could only check the leader pod is marked for deletion since it will be pending on its dependents; and the dependents
						// won't be deleted automatically in integration test
						var leaderPod corev1.Pod
						gomega.Eventually(func() bool {
							gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-3", Namespace: lws.Namespace}, &leaderPod)).To(gomega.Succeed())
							return leaderPod.DeletionTimestamp != nil
						}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
					},
				},
			},
		}),
		ginkgo.Entry("if a leaderSts exists, but a matching controllerRevision doesn't, it will create one that matches the leaderSts", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName)
			},
			updates: []*update{
				{
					// Update LeaderPod. Triggers the first restart
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectRevisions(ctx, k8sClient, lws, 1)
						// Special case we are trying to test by overwriting the revision key that the leaderSts has.
						gomega.Eventually(func() bool {
							var leaderSts appsv1.StatefulSet
							if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts); err != nil {
								return false
							}
							leaderSts.Labels[leaderworkerset.RevisionKey] = "template-hash"
							if err := k8sClient.Update(ctx, &leaderSts); err != nil {
								return false
							}
							revision, err := revisionutils.GetRevision(ctx, k8sClient, lws, "template-hash")
							gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
							return revision != nil
						}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectRevisions(ctx, k8sClient, lws, 1)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
					},
				},
			},
		}),
		ginkgo.Entry("create a leaderworkerset with spec.startupPolicy=LeaderReady", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).StartupPolicy(leaderworkerset.LeaderReadyStartupPolicy)
			},
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectWorkerStatefulSetsNotCreated(ctx, k8sClient, lws)
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetLeaderPodsToReady(ctx, k8sClient, lws, 0, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectSpecifiedWorkerStatefulSetsCreated(ctx, k8sClient, lws, 0, 2)
						testing.ExpectSpecifiedWorkerStatefulSetsNotCreated(ctx, k8sClient, lws, 2, 4)
					},
				},
				{
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetLeaderPodsToReady(ctx, k8sClient, lws, 2, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectSpecifiedWorkerStatefulSetsCreated(ctx, k8sClient, lws, 2, 4)
					},
				},
			},
		}),
		ginkgo.Entry("create a leaderworkerset with spec.startupPolicy=LeaderCreated", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).StartupPolicy(leaderworkerset.LeaderCreatedStartupPolicy)
			},
			updates: []*update{
				{
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectSpecifiedWorkerStatefulSetsCreated(ctx, k8sClient, lws, 0, 4)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with unhealthy pods below partition", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(4).MaxUnavailable(2)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// Make pod-1 not ready
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var sts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-1", Namespace: lws.Namespace}, &sts)).To(gomega.Succeed())
						testing.SetStatefulsetToUnReady(ctx, k8sClient, &sts)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 4)
					},
				},
				{
					// Update the worker template to trigger rolling update
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")

						// With MaxUnavailable=1 and one pod already not ready (pod-1),
						// the partition should be adjusted to 3 instead of 2. If partition was moved to 2 that would bring
						// the number of unavailable pods to 3 (while MaxUnavailable=2).
						// This is the key test for the bugfix.
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 0)
					},
				},
				{
					// Complete the rolling update
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with no ready replicas", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(2).MaxUnavailable(1)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
					},
				},
				{
					// Set replica 0 to not ready
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var sts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &sts)).To(gomega.Succeed())
						testing.SetStatefulsetToUnReady(ctx, k8sClient, &sts)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
					},
				},
				{
					// Set replica 1 to not ready
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var sts appsv1.StatefulSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-1", Namespace: lws.Namespace}, &sts)).To(gomega.Succeed())
						testing.SetStatefulsetToUnReady(ctx, k8sClient, &sts)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
					},
				},
				{
					// Trigger rolling update
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectLeaderWorkerSetUnavailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 0, 0)
					},
				},
				{
					// Make replica 1 ready
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						// Verify partition moves to 0 since replica 1 is now ready
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
					},
				},
				{
					// Make replica 0 ready
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-0", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						// Verify both replicas are ready and updated
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
					},
				},
			},
		}),
		ginkgo.Entry("resize should update the size of the replicas", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(2).Size(3)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
					},
				},
				{
					// Update size to 4.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateSize(ctx, k8sClient, lws, 4)
						// Wait for the resized template before simulating leader Pod updates;
						// otherwise the readiness helper can copy the previous revision.
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 2)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 2, 2)
						testing.ValidateEvent(ctx, k8sClient, controllers.GroupsUpdating, corev1.EventTypeNormal, "Rolling Upgrade is in progress, with 2 groups ready of total 2 groups", lws.Namespace)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with the partition setting", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(6).Partition(4)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 6)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 4)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 6)
					},
				},
				{
					// Trigger rolling update
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 5)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 0)
					},
				},
				{
					// Make group-5 ready, should update group 4
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-5", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 4)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 1)
					},
				},
				{
					// Make group-4 ready, partition update complete
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-4", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 4)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 2)
					},
				},
				{
					// Set lws partition to 2, rolling update start
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetLwsPartition(ctx, k8sClient, lws, 2)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 2)
					},
				},
				{
					// Make group-3 ready, should update group 2
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 3)
					},
				},
				{
					// Make group-2 ready, partition update complete
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-2", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 6)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 6, 4)
					},
				},
			},
		}),
		ginkgo.Entry("rolling update with the partition and maxSurge setting", &testCase{
			makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
				return wrappers.BuildLeaderWorkerSet(nsName).Replica(3).MaxSurge(1).Partition(2)
			},
			updates: []*update{
				{
					// Set lws to available condition.
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetSuperPodToReady(ctx, k8sClient, lws, 3)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.ExpectValidWorkerStatefulSets(ctx, lws, k8sClient, true)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 3)
					},
				},
				{
					// Trigger rolling update
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 0)
					},
				},
				{
					// create surge pod
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						var leaderSts appsv1.StatefulSet
						testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
						gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, int(*lws.Spec.Replicas), int(*leaderSts.Spec.Replicas))).To(gomega.Succeed())
					},
				},
				{
					// the new group-3 and group-2 ready, will keep partition to 2
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-2", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 2)
					},
				},
				{
					// Set lws partition to 0, rolling update start
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetLwsPartition(ctx, k8sClient, lws, 0)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
						testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 4)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 2)
					},
				},
				{
					// Make group-1,group-0 ready, update sts replicas to lws replicas
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
						testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-0", lws)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 4, 4)
					},
				},
				{
					// delete surge pod
					lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.DeleteLeaderPod(ctx, k8sClient, lws, 3, 4)
					},
					checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
						testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
						testing.ExpectValidLeaderStatefulSet(ctx, k8sClient, lws, 3)
						testing.ExpectLeaderWorkerSetStatusReplicas(ctx, k8sClient, lws, 3, 3)
					},
				},
			},
		}),
	) // end of DescribeTable

	ginkgo.It("releases restart-budget finalizers during LWS deletion without clearing the budget", func() {
		ctx := context.Background()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "lws-delete-ns-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(1).Size(4).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(1).Obj()
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())
		var leaderSts appsv1.StatefulSet
		testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 1)).To(gomega.Succeed())
		var leaderPod corev1.Pod
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: ns.Name}, &leaderPod)).To(gomega.Succeed())
		countKey := fmt.Sprintf("%s/%s", leaderPod.Labels[leaderworkerset.RevisionKey], leaderPod.Labels[leaderworkerset.GroupIndexLabelKey])
		gomega.Eventually(func() error {
			var current leaderworkerset.LeaderWorkerSet
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current); err != nil {
				return err
			}
			patch := client.MergeFrom(current.DeepCopy())
			if current.Annotations == nil {
				current.Annotations = map[string]string{}
			}
			current.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey] = fmt.Sprintf(`{"%s":1}`, countKey)
			return k8sClient.Patch(ctx, &current, patch)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		testing.CreateWorkerPodsForLeaderPod(ctx, leaderPod, k8sClient, *lws)
		var workers corev1.PodList
		gomega.Eventually(func() int {
			gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(ns.Name), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
			return len(workers.Items)
		}, testing.Timeout, testing.Interval).Should(gomega.Equal(3))
		gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
		gomega.Eventually(func() bool {
			return k8sClient.Get(ctx, types.NamespacedName{Name: leaderPod.Name, Namespace: ns.Name}, &leaderPod) == nil &&
				leaderPod.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey] == "true" &&
				len(leaderPod.Finalizers) > 0
		}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
		gomega.Eventually(func() bool {
			gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(ns.Name), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
			if len(workers.Items) == 0 {
				return false
			}
			for i := range workers.Items {
				found := false
				for _, finalizer := range workers.Items[i].Finalizers {
					if finalizer == leaderworkerset.GroupRestartBudgetCleanupFinalizer {
						found = true
						break
					}
				}
				if !found {
					return false
				}
			}
			return true
		}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
		countsBefore := lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]

		gomega.Expect(k8sClient.Delete(ctx, lws, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(gomega.Succeed())
		var deletingLWS leaderworkerset.LeaderWorkerSet
		gomega.Eventually(func() bool {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &deletingLWS); err != nil {
				return false
			}
			return deletingLWS.DeletionTimestamp != nil
		}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
		// envtest does not run the garbage collector. Delete the dependent Pod to
		// simulate foreground GC after the owner has entered deletion.
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&leaderPod), &leaderPod)).To(gomega.Succeed())
		gomega.Expect(k8sClient.Delete(ctx, &leaderPod)).To(gomega.Succeed())
		gomega.Eventually(func() bool {
			var current corev1.Pod
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&leaderPod), &current); apierrors.IsNotFound(err) {
				return true
			} else if err != nil {
				return false
			}
			for _, finalizer := range current.Finalizers {
				if finalizer == leaderworkerset.GroupRestartBudgetCleanupFinalizer {
					return false
				}
			}
			return true
		}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
		gomega.Eventually(func() bool {
			var currentWorkers corev1.PodList
			gomega.Expect(k8sClient.List(ctx, &currentWorkers, client.InNamespace(ns.Name), &client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
			for i := range currentWorkers.Items {
				for _, finalizer := range currentWorkers.Items[i].Finalizers {
					if finalizer == leaderworkerset.GroupRestartBudgetCleanupFinalizer {
						return false
					}
				}
			}
			return true
		}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
		gomega.Expect(deletingLWS.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]).To(gomega.Equal(countsBefore))
	})

	ginkgo.It("does not count a group as ready while another LeaderWorkerSet uses the name of its workers", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "worker-sts-conflict-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		ginkgo.DeferCleanup(func() {
			gomega.Expect(testing.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})
		createWithLeaders := func(name string, replicas int) *leaderworkerset.LeaderWorkerSet {
			lws := wrappers.BuildLeaderWorkerSet(ns.Name).Name(name).Replica(replicas).Size(2).Obj()
			gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())
			var leaderSts appsv1.StatefulSet
			testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
			gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, replicas)).To(gomega.Succeed())
			return lws
		}
		markStatefulSetReady := func(name string) {
			gomega.Eventually(func(g gomega.Gomega) {
				var sts appsv1.StatefulSet
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns.Name}, &sts)).To(gomega.Succeed())
				sts.Status.Replicas = *sts.Spec.Replicas
				sts.Status.ReadyReplicas = *sts.Spec.Replicas
				sts.Status.AvailableReplicas = *sts.Spec.Replicas
				g.Expect(k8sClient.Status().Update(ctx, &sts)).To(gomega.Succeed())
			}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		}
		// testing.SetLeaderPodToReady deletes the StatefulSet named after the
		// leader, which here belongs to the other LeaderWorkerSet.
		markLeaderReady := func(name string) {
			gomega.Eventually(func(g gomega.Gomega) {
				var pod corev1.Pod
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns.Name}, &pod)).To(gomega.Succeed())
				pod.Status.Phase = corev1.PodRunning
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				g.Expect(k8sClient.Status().Update(ctx, &pod)).To(gomega.Succeed())
			}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		}

		// The leader StatefulSet of "vllm-1" has the name that the workers of
		// group 1 of "vllm" need.
		other := createWithLeaders("vllm-1", 1)
		markStatefulSetReady("vllm-1")
		lws := createWithLeaders("vllm", 2)
		testing.ValidateEvent(ctx, k8sClient, "FailedCreate", corev1.EventTypeWarning,
			"worker statefulset "+ns.Name+"/vllm-1 is not controlled by leader pod vllm-1", ns.Name)

		markStatefulSetReady("vllm-0")
		markLeaderReady("vllm-1")
		markLeaderReady("vllm-0")
		oneGroupReady := func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
			g.Expect(lws.Status.ReadyReplicas).To(gomega.Equal(int32(1)))
			g.Expect(lws.Status.UpdatedReplicas).To(gomega.Equal(int32(1)))
			g.Expect(meta.IsStatusConditionTrue(lws.Status.Conditions, string(leaderworkerset.LeaderWorkerSetAvailable))).To(gomega.BeFalse())
		}
		gomega.Eventually(oneGroupReady, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Consistently(oneGroupReady, 3*time.Second, testing.Interval).Should(gomega.Succeed())

		// envtest does not run the garbage collector, so delete the StatefulSet too.
		gomega.Expect(k8sClient.Delete(ctx, other)).To(gomega.Succeed())
		gomega.Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other))
		}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
		gomega.Expect(k8sClient.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "vllm-1", Namespace: ns.Name}})).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			var workers appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "vllm-1", Namespace: ns.Name}, &workers)).To(gomega.Succeed())
			g.Expect(metav1.GetControllerOf(&workers)).To(gomega.HaveField("Kind", "Pod"))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		markStatefulSetReady("vllm-1")
		testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
	})

	ginkgo.Context("with gang scheduling enabled", ginkgo.Ordered, func() {
		ginkgo.Context("with volcano scheduler provider", ginkgo.Ordered, func() {
			var previousProvider schedulerprovider.SchedulerProvider

			ginkgo.BeforeAll(func() {
				previousProvider = podController.SchedulerProvider
				// Create Volcano provider for gang scheduling tests
				sp, err := schedulerprovider.NewSchedulerProvider(schedulerprovider.Volcano, k8sClient)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				podController.SchedulerProvider = sp
			})

			ginkgo.AfterAll(func() {
				podController.SchedulerProvider = previousProvider
			})

			ginkgo.DescribeTable("retries a stale PodGroup until it can be recreated",
				func(terminating bool) {
					ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "lws-stale-pg-"}}
					gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
					lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(1).Size(1).Obj()
					gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())
					ginkgo.DeferCleanup(func() {
						gomega.Expect(k8sClient.Delete(ctx, lws)).To(gomega.Succeed())
					})
					var leaderSts appsv1.StatefulSet
					testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)

					oldLeader := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
						Name: lws.Name + "-0", Namespace: ns.Name, UID: "previous-leader-uid",
					}}
					pg := &volcanov1beta1.PodGroup{
						ObjectMeta: metav1.ObjectMeta{
							Name:            schedulerprovider.GetPodGroupName(lws.Name, "0", revisionutils.GetRevisionKey(&leaderSts)),
							Namespace:       ns.Name,
							OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(oldLeader, corev1.SchemeGroupVersion.WithKind("Pod"))},
						},
						Spec: volcanov1beta1.PodGroupSpec{MinMember: 1},
					}
					if terminating {
						pg.Finalizers = []string{"test.lws.sigs.k8s.io/hold-podgroup"}
					}
					gomega.Expect(k8sClient.Create(ctx, pg)).To(gomega.Succeed())
					oldPGUID := pg.UID
					if terminating {
						gomega.Expect(k8sClient.Delete(ctx, pg)).To(gomega.Succeed())
					}

					ginkgo.By("creating the replacement leader while its old PodGroup still exists")
					gomega.Expect(testing.CreateLeaderPodsWithInjectFn(ctx, leaderSts, k8sClient, lws, 0, 1, func(pod *corev1.Pod) {
						gomega.Expect(podController.SchedulerProvider.InjectPodGroupMetadata(pod)).To(gomega.Succeed())
					})).To(gomega.Succeed())
					var leader corev1.Pod
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(oldLeader), &leader)).To(gomega.Succeed())
					gomega.Expect(leader.UID).NotTo(gomega.Equal(oldLeader.UID))
					gomega.Expect(leader.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey]).To(gomega.Equal(pg.Name))
					leaderVersion := leader.ResourceVersion

					// Size one avoids worker StatefulSet events triggering an unrelated retry.
					gomega.Consistently(func(g gomega.Gomega) {
						var current volcanov1beta1.PodGroup
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pg), &current)).To(gomega.Succeed())
						g.Expect(current.UID).To(gomega.Equal(oldPGUID))
						owner := metav1.GetControllerOf(&current)
						g.Expect(owner).NotTo(gomega.BeNil())
						g.Expect(owner.UID).To(gomega.Equal(oldLeader.UID))
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(oldLeader), &leader)).To(gomega.Succeed())
						g.Expect(leader.ResourceVersion).To(gomega.Equal(leaderVersion))
					}, 3*time.Second, testing.Interval).Should(gomega.Succeed())

					ginkgo.By("completing old PodGroup deletion without updating the replacement leader")
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pg), pg)).To(gomega.Succeed())
					if terminating {
						before := pg.DeepCopy()
						pg.Finalizers = nil
						gomega.Expect(k8sClient.Patch(ctx, pg, client.MergeFrom(before))).To(gomega.Succeed())
					} else {
						gomega.Expect(k8sClient.Delete(ctx, pg)).To(gomega.Succeed())
					}
					gomega.Eventually(func() bool {
						var current volcanov1beta1.PodGroup
						err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pg), &current)
						if apierrors.IsNotFound(err) {
							return false
						}
						gomega.Expect(err).To(gomega.Succeed())
						owner := metav1.GetControllerOf(&current)
						return current.UID != oldPGUID && current.DeletionTimestamp == nil &&
							owner != nil && owner.UID == leader.UID
					}, testing.Timeout, testing.Interval).Should(gomega.BeTrue())
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(oldLeader), &leader)).To(gomega.Succeed())
					gomega.Expect(leader.ResourceVersion).To(gomega.Equal(leaderVersion))
				},
				ginkgo.Entry("with an old owner UID before deletion starts", false),
				ginkgo.Entry("with a terminating PodGroup", true),
			)

			type gangTestCase struct {
				makeLeaderWorkerSet func(nsName string) *wrappers.LeaderWorkerSetWrapper
				updates             []*update
				checkPodGroups      func(context.Context, client.Client, *leaderworkerset.LeaderWorkerSet) // New function to check PodGroups
				expectedTopology    *volcanov1beta1.NetworkTopologySpec
			}

			ginkgo.DescribeTable("gang scheduling integration tests",
				func(tc *gangTestCase) {
					ctx := context.Background()
					// Create test namespace for each entry.
					ns := &corev1.Namespace{
						ObjectMeta: metav1.ObjectMeta{
							GenerateName: "lws-gang-ns-",
						},
					}
					gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

					// Create LeaderWorkerSet with volcano scheduler
					lws := tc.makeLeaderWorkerSet(ns.Name).Obj()
					if lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil {
						lws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.SchedulerName = "volcano"
					}
					lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.SchedulerName = "volcano"
					// Verify LeaderWorkerSet created successfully.
					ginkgo.By(fmt.Sprintf("creating LeaderWorkerSet %s", lws.Name))
					gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())
					var leaderSts appsv1.StatefulSet
					testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
					// create leader pods for lws controller
					injectFn := func(pod *corev1.Pod) {
						err := podController.SchedulerProvider.InjectPodGroupMetadata(pod)
						gomega.Expect(err).NotTo(gomega.HaveOccurred())
					}
					gomega.Expect(testing.CreateLeaderPodsWithInjectFn(ctx, leaderSts, k8sClient, lws, 0, int(*lws.Spec.Replicas), injectFn)).To(gomega.Succeed())

					// Check PodGroups are created correctly
					if tc.checkPodGroups != nil {
						tc.checkPodGroups(ctx, k8sClient, lws)
					}
					gomega.Eventually(func(g gomega.Gomega) {
						var groups volcanov1beta1.PodGroupList
						g.Expect(k8sClient.List(ctx, &groups, client.InNamespace(lws.Namespace), client.MatchingLabels{
							leaderworkerset.SetNameLabelKey: lws.Name,
						})).To(gomega.Succeed())
						g.Expect(groups.Items).To(gomega.HaveLen(int(*lws.Spec.Replicas)))
						for _, group := range groups.Items {
							g.Expect(group.Spec.NetworkTopology).To(gomega.Equal(tc.expectedTopology))
						}
					}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

					// Perform a series of updates to LeaderWorkerSet resources and check
					// resulting LeaderWorkerSet state after each update.
					for _, up := range tc.updates {
						var leaderWorkerSet leaderworkerset.LeaderWorkerSet
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderWorkerSet)).To(gomega.Succeed())
						if up.lwsUpdateFn != nil {
							up.lwsUpdateFn(&leaderWorkerSet)
						}

						// after update, get the latest lws
						gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderWorkerSet)).To(gomega.Succeed())
						if up.checkLWSState != nil {
							up.checkLWSState(&leaderWorkerSet)
						}
						if up.checkLWSCondition != nil {
							up.checkLWSCondition(ctx, k8sClient, &leaderWorkerSet, testing.Timeout)
						}
					}
				},
				ginkgo.Entry("PodGroup creation with correct owner references", &gangTestCase{
					makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
						return wrappers.BuildLeaderWorkerSet(nsName).Name("test-gang-basic").Replica(2)
					},
					checkPodGroups: func(ctx context.Context, c client.Client, lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidPodGroups(ctx, c, schedulerprovider.Volcano, lws, int(*lws.Spec.Replicas))
					},
				}),
				ginkgo.Entry("PodGroup persists hard topology from a tier annotation", &gangTestCase{
					makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
						return wrappers.BuildLeaderWorkerSet(nsName).Name("test-topology-hard").Replica(2).Size(2).Annotation(map[string]string{
							schedulerprovider.VolcanoNetworkTopologyTierAnnotationKey: "1",
						})
					},
					expectedTopology: &volcanov1beta1.NetworkTopologySpec{
						Mode: volcanov1beta1.HardNetworkTopologyMode, HighestTierAllowed: ptr.To(1),
					},
				}),
				ginkgo.Entry("PodGroup persists soft topology with a different tier", &gangTestCase{
					makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
						return wrappers.BuildLeaderWorkerSet(nsName).Name("test-topology-soft").Replica(1).Size(2).Annotation(map[string]string{
							schedulerprovider.VolcanoNetworkTopologyTierAnnotationKey: "2",
							schedulerprovider.VolcanoNetworkTopologyModeAnnotationKey: "soft",
						})
					},
					expectedTopology: &volcanov1beta1.NetworkTopologySpec{
						Mode: volcanov1beta1.SoftNetworkTopologyMode, HighestTierAllowed: ptr.To(2),
					},
				}),
				ginkgo.Entry("Rolling update with PodGroup recreation", &gangTestCase{
					makeLeaderWorkerSet: func(nsName string) *wrappers.LeaderWorkerSetWrapper {
						return wrappers.BuildLeaderWorkerSet(nsName).Name("test-gang-rolling").Replica(3)
					},
					checkPodGroups: func(ctx context.Context, c client.Client, lws *leaderworkerset.LeaderWorkerSet) {
						testing.ExpectValidPodGroups(ctx, c, schedulerprovider.Volcano, lws, int(*lws.Spec.Replicas))
					},
					updates: []*update{
						{
							// Set LWS to available condition first
							lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
								testing.SetSuperPodToReady(ctx, k8sClient, lws, 3)
							},
							checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
								testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
								testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
								// Verify initial PodGroups are created correctly
								testing.ExpectValidPodGroups(ctx, k8sClient, schedulerprovider.Volcano, lws, int(*lws.Spec.Replicas))
							},
						},
						{
							// Trigger rolling update by updating worker template
							lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
								testing.UpdateWorkerTemplate(ctx, k8sClient, lws)
							},
							checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
								// Verify rolling update has started
								testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")
								testing.ExpectLeaderWorkerSetUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
								// With 3 replicas and maxUnavailable=1, partition should start at 2 (updating replica 2 first)
								testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
							},
						},
						{
							// Simulate replica-2 update completion
							lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
								testing.UpdatePodGroupAtIndex(ctx, k8sClient, schedulerprovider.Volcano, podController.SchedulerProvider, lws, "2")
								// Set new replica-2 to ready
								testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-2", lws)
							},
							checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
								testing.ExpectValidPodGroupAtIndex(ctx, k8sClient, schedulerprovider.Volcano, lws, "2")
								// Partition should move to 1 (next replica to update)
								testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 1)
							},
						},
						{
							// Simulate replica-1 update completion
							lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
								testing.UpdatePodGroupAtIndex(ctx, k8sClient, schedulerprovider.Volcano, podController.SchedulerProvider, lws, "1")
								testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-1", lws)
							},
							checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
								testing.ExpectValidPodGroupAtIndex(ctx, k8sClient, schedulerprovider.Volcano, lws, "1")
								// Partition should move to 0 (last replica to update)
								testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)
							},
						},
						{
							// Simulate replica-0 update completion
							lwsUpdateFn: func(lws *leaderworkerset.LeaderWorkerSet) {
								testing.UpdatePodGroupAtIndex(ctx, k8sClient, schedulerprovider.Volcano, podController.SchedulerProvider, lws, "0")
								testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-0", lws)
							},
							checkLWSState: func(lws *leaderworkerset.LeaderWorkerSet) {
								testing.ExpectValidPodGroupAtIndex(ctx, k8sClient, schedulerprovider.Volcano, lws, "0")
								// Verify rolling update completion
								testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
								testing.ExpectLeaderWorkerSetNotProgressing(ctx, k8sClient, lws, "Replicas are progressing")
								testing.ExpectLeaderWorkerSetNoUpgradeInProgress(ctx, k8sClient, lws, "Rolling Upgrade is in progress")
							},
						},
					},
				}),
			)
		})
	}) // end of gang scheduling Context
}) // end of Describe

func ToUnstructured(o client.Object) (*unstructured.Unstructured, error) {
	serialized, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{}
	return u, json.Unmarshal(serialized, u)
}

// updateLeaderWorkerSet applies mutate to the latest LeaderWorkerSet, retrying
// on conflicts with the controller's status updates.
func updateLeaderWorkerSet(lws *leaderworkerset.LeaderWorkerSet, mutate func(*leaderworkerset.LeaderWorkerSet)) {
	gomega.Eventually(func() error {
		var latest leaderworkerset.LeaderWorkerSet
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &latest); err != nil {
			return err
		}
		mutate(&latest)
		return k8sClient.Update(ctx, &latest)
	}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
}

func setExclusiveAnnotation(lws *leaderworkerset.LeaderWorkerSet, topology string) {
	if topology == "" {
		delete(lws.Annotations, leaderworkerset.ExclusiveKeyAnnotationKey)
		return
	}
	if lws.Annotations == nil {
		lws.Annotations = map[string]string{}
	}
	lws.Annotations[leaderworkerset.ExclusiveKeyAnnotationKey] = topology
}

func leaderStatefulSetRevisionKey(lws *leaderworkerset.LeaderWorkerSet) string {
	var sts appsv1.StatefulSet
	gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &sts)).To(gomega.Succeed())
	return revisionutils.GetRevisionKey(&sts)
}

// expectRevisionKeyStays checks that the leader StatefulSet and every leader
// pod keep the given revision key and that no group is being replaced.
func expectRevisionKeyStays(lws *leaderworkerset.LeaderWorkerSet, revisionKey string) {
	gomega.Consistently(func(g gomega.Gomega) {
		var sts appsv1.StatefulSet
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &sts)).To(gomega.Succeed())
		g.Expect(revisionutils.GetRevisionKey(&sts)).To(gomega.Equal(revisionKey))
		g.Expect(*sts.Spec.UpdateStrategy.RollingUpdate.Partition).To(gomega.Equal(int32(0)))
		var leaders corev1.PodList
		g.Expect(k8sClient.List(ctx, &leaders, client.InNamespace(lws.Namespace), client.MatchingLabels{
			leaderworkerset.SetNameLabelKey:     lws.Name,
			leaderworkerset.WorkerIndexLabelKey: "0",
		})).To(gomega.Succeed())
		g.Expect(leaders.Items).NotTo(gomega.BeEmpty())
		for _, pod := range leaders.Items {
			g.Expect(pod.DeletionTimestamp).To(gomega.BeNil(), "leader pod %s is being replaced", pod.Name)
			g.Expect(revisionutils.GetRevisionKey(&pod)).To(gomega.Equal(revisionKey), "leader pod %s", pod.Name)
		}
	}, 3*time.Second, testing.Interval).Should(gomega.Succeed())
}

// replaceWithLegacyRevision replaces the LeaderWorkerSet's only revision with
// one a controller from before spec.placementPolicy would have created: same
// revision key, no placement-recorded marker and no placementPolicy in its data.
func replaceWithLegacyRevision(lws *leaderworkerset.LeaderWorkerSet) {
	var revisions appsv1.ControllerRevisionList
	gomega.Expect(k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace), client.MatchingLabels{leaderworkerset.SetNameLabelKey: lws.Name})).To(gomega.Succeed())
	gomega.Expect(revisions.Items).To(gomega.HaveLen(1))
	current := revisions.Items[0]

	var patch map[string]interface{}
	gomega.Expect(json.Unmarshal(current.Data.Raw, &patch)).To(gomega.Succeed())
	delete(patch["spec"].(map[string]interface{}), "placementPolicy")
	raw, err := json.Marshal(patch)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	legacy := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:            current.Name + "-legacy",
			Namespace:       current.Namespace,
			Labels:          current.Labels,
			OwnerReferences: current.OwnerReferences,
		},
		Data:     current.Data,
		Revision: current.Revision,
	}
	legacy.Data.Raw = raw
	gomega.Expect(k8sClient.Delete(ctx, &current)).To(gomega.Succeed())
	gomega.Expect(k8sClient.Create(ctx, legacy)).To(gomega.Succeed())
}

// expectRevisionRecordsPlacement waits for the LeaderWorkerSet to have exactly
// one revision, with the given key, that records placement.
func expectRevisionRecordsPlacement(lws *leaderworkerset.LeaderWorkerSet, revisionKey string) {
	gomega.Eventually(func(g gomega.Gomega) {
		var revisions appsv1.ControllerRevisionList
		g.Expect(k8sClient.List(ctx, &revisions, client.InNamespace(lws.Namespace), client.MatchingLabels{leaderworkerset.SetNameLabelKey: lws.Name})).To(gomega.Succeed())
		g.Expect(revisions.Items).To(gomega.HaveLen(1))
		g.Expect(revisionutils.GetRevisionKey(&revisions.Items[0])).To(gomega.Equal(revisionKey))
		recorded, err := revisionutils.RecordsPlacement(&revisions.Items[0])
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(recorded).To(gomega.BeTrue())
	}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
}

// workerStatefulSetSpecs returns the specs of the LeaderWorkerSet's worker
// StatefulSets by name.
func workerStatefulSetSpecs(lws *leaderworkerset.LeaderWorkerSet) map[string]appsv1.StatefulSetSpec {
	var list appsv1.StatefulSetList
	gomega.Expect(k8sClient.List(ctx, &list, client.InNamespace(lws.Namespace), client.MatchingLabels{leaderworkerset.SetNameLabelKey: lws.Name})).To(gomega.Succeed())
	specs := map[string]appsv1.StatefulSetSpec{}
	for _, sts := range list.Items {
		if sts.Name != lws.Name {
			specs[sts.Name] = sts.Spec
		}
	}
	return specs
}

// scheduleLeaderPods binds each leader pod to its own node, labelled for the
// topology keys these tests use, so the pod controller creates the worker
// StatefulSets of an exclusively placed group.
func scheduleLeaderPods(lws *leaderworkerset.LeaderWorkerSet, replicas int) {
	for i := 0; i < replicas; i++ {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-node-%d", lws.Namespace, i),
			Labels: map[string]string{
				"cloud.google.com/gke-nodepool": fmt.Sprintf("pool-%d", i),
				"rack":                          fmt.Sprintf("rack-%d", i),
			},
		}}
		gomega.Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, node))).To(gomega.Succeed())
		var pod corev1.Pod
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: fmt.Sprintf("%s-%d", lws.Name, i), Namespace: lws.Namespace}, &pod)).To(gomega.Succeed())
		if pod.Spec.NodeName != "" {
			continue
		}
		binding := &corev1.Binding{
			ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
			Target:     corev1.ObjectReference{Kind: "Node", Name: node.Name},
		}
		gomega.Expect(k8sClient.SubResource("binding").Create(ctx, &pod, binding)).To(gomega.Succeed())
	}
}
