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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	testing "sigs.k8s.io/lws/test/testutils"
	"sigs.k8s.io/lws/test/wrappers"
)

var _ = ginkgo.Describe("Group restart budget", func() {
	ginkgo.It("retains compact charged tokens for 4000 group restart counters", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "compact-charges-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(4000).Size(1).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(3).Obj()
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())
		var leaderSts appsv1.StatefulSet
		gomega.Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 1)).To(gomega.Succeed())
		var leader corev1.Pod
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leader)).To(gomega.Succeed())
		revision := leader.Labels[leaderworkerset.RevisionKey]
		counts := make(map[string]int32, 4000)
		for i := range 4000 {
			counts[fmt.Sprintf("%s/%d", revision, i)] = 1
		}
		countsJSON, err := json.Marshal(counts)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		chargedHistory := map[string]string{}
		for i := range 4000 {
			chargedHistory[fmt.Sprintf("%s/%d", revision, i)] = fmt.Sprintf("%016x", i)
		}
		chargedJSON, err := json.Marshal(chargedHistory)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Eventually(func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws); err != nil {
				return err
			}
			if lws.Annotations == nil {
				lws.Annotations = map[string]string{}
			}
			lws.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey] = string(countsJSON)
			lws.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey] = string(chargedJSON)
			return k8sClient.Update(ctx, lws)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		// Seed accounting before the failure, including in the manager's
		// cache, just as it would be after previous group recreations.
		gomega.Eventually(func(g gomega.Gomega) {
			var cached leaderworkerset.LeaderWorkerSet
			g.Expect(podController.Get(ctx, client.ObjectKeyFromObject(lws), &cached)).To(gomega.Succeed())
			g.Expect(cached.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]).To(gomega.Equal(string(countsJSON)))
			g.Expect(cached.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey]).To(gomega.Equal(string(chargedJSON)))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		leader.Status.Phase = corev1.PodRunning
		leader.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "leader", RestartCount: 1}}
		gomega.Expect(k8sClient.Status().Update(ctx, &leader)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			var current leaderworkerset.LeaderWorkerSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
			var gotCounts map[string]int32
			g.Expect(json.Unmarshal([]byte(current.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]), &gotCounts)).To(gomega.Succeed())
			g.Expect(gotCounts).To(gomega.HaveLen(4000))
			g.Expect(gotCounts[revision+"/0"]).To(gomega.Equal(int32(2)))
			var charged map[string]string
			g.Expect(json.Unmarshal([]byte(current.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey]), &charged)).To(gomega.Succeed())
			sum := sha256.Sum256([]byte(leader.UID))
			g.Expect(charged).To(gomega.HaveLen(4000))
			g.Expect(charged[revision+"/0"]).To(gomega.Equal(fmt.Sprintf("%x", sum[:8])))
			var terminating corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&leader), &terminating)).To(gomega.Succeed())
			g.Expect(terminating.DeletionTimestamp).NotTo(gomega.BeNil())
			g.Expect(terminating.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey]).To(gomega.BeEmpty())
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("charges one group failure once when several workers restart together", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "concurrent-failures-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		const size = 8
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(1).Size(size).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(3).Obj()
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		var leaderSts appsv1.StatefulSet
		gomega.Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 1)).To(gomega.Succeed())
		var leader corev1.Pod
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leader)).To(gomega.Succeed())
		testing.CreateWorkerPodsForLeaderPod(ctx, leader, k8sClient, *lws)

		var workers corev1.PodList
		gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), client.MatchingLabels{"worker.pod": "workers"})).To(gomega.Succeed())
		gomega.Expect(workers.Items).To(gomega.HaveLen(size - 1))

		ginkgo.By("restarting every worker at once, as a collective error would")
		var wg sync.WaitGroup
		for i := range workers.Items {
			worker := workers.Items[i]
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer ginkgo.GinkgoRecover()
				worker.Status.Phase = corev1.PodRunning
				worker.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "worker", RestartCount: 1}}
				gomega.Expect(k8sClient.Status().Update(ctx, &worker)).To(gomega.Succeed())
			}()
		}
		wg.Wait()

		gomega.Eventually(func(g gomega.Gomega) {
			var pod corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&leader), &pod)).To(gomega.Succeed())
			g.Expect(pod.DeletionTimestamp).NotTo(gomega.BeNil())
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		ginkgo.By("checking that the failure charged the budget once")
		countKey := leader.Labels[leaderworkerset.RevisionKey] + "/0"
		// The unit regression covers a stale leader cache deterministically.
		// Here verify concurrent real Pod updates keep the single charge stable.
		gomega.Consistently(func(g gomega.Gomega) {
			var current leaderworkerset.LeaderWorkerSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
			var counts map[string]int32
			g.Expect(json.Unmarshal([]byte(current.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]), &counts)).To(gomega.Succeed())
			g.Expect(counts).To(gomega.Equal(map[string]int32{countKey: 1}))
			var charged map[string]string
			g.Expect(json.Unmarshal([]byte(current.Annotations[leaderworkerset.GroupRestartChargedLeadersAnnotationKey]), &charged)).To(gomega.Succeed())
			sum := sha256.Sum256([]byte(leader.UID))
			g.Expect(charged).To(gomega.Equal(map[string]string{countKey: fmt.Sprintf("%x", sum[:8])}))
		}, 2*time.Second, testing.Interval).Should(gomega.Succeed())
	})

	setupOrdinalGroup := func(nsPrefix string, maxRestarts int32) (*leaderworkerset.LeaderWorkerSet, corev1.Pod, corev1.Pod) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: nsPrefix}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(1).Size(2).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(maxRestarts).Obj()
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		var leaderSts appsv1.StatefulSet
		gomega.Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name, Namespace: lws.Namespace}, &leaderSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 1)).To(gomega.Succeed())

		var leader corev1.Pod
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0", Namespace: lws.Namespace}, &leader)).To(gomega.Succeed())
		testing.CreateWorkerPodsForLeaderPod(ctx, leader, k8sClient, *lws)

		var worker corev1.Pod
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-0-1", Namespace: lws.Namespace}, &worker)).To(gomega.Succeed())
		gomega.Eventually(func() error {
			var cached corev1.Pod
			return podController.Get(ctx, client.ObjectKeyFromObject(&worker), &cached)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		return lws, leader, worker
	}

	markPodFailedEvicted := func(target *corev1.Pod) {
		gomega.Eventually(func() error {
			var pod corev1.Pod
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(target), &pod); err != nil {
				return err
			}
			pod.Status.Phase = corev1.PodFailed
			pod.Status.Reason = "Evicted"
			return k8sClient.Status().Update(ctx, &pod)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	}

	expectExhaustedGroup := func(lws *leaderworkerset.LeaderWorkerSet, leader, worker *corev1.Pod, expectWorkerEvicted bool) {
		gomega.Eventually(func(g gomega.Gomega) {
			var gotLeader corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leader), &gotLeader)).To(gomega.Succeed())
			g.Expect(gotLeader.DeletionTimestamp).NotTo(gomega.BeNil())
			g.Expect(gotLeader.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey]).To(gomega.Equal("true"))
			g.Expect(gotLeader.Finalizers).To(gomega.ContainElement(leaderworkerset.GroupRestartBudgetCleanupFinalizer))

			var gotWorker corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(worker), &gotWorker)).To(gomega.Succeed())
			g.Expect(gotWorker.Finalizers).To(gomega.ContainElement(leaderworkerset.GroupRestartBudgetCleanupFinalizer))
			if expectWorkerEvicted {
				g.Expect(gotWorker.Status.Phase).To(gomega.Equal(corev1.PodFailed))
				g.Expect(gotWorker.Status.Reason).To(gomega.Equal("Evicted"))
			}

			var current leaderworkerset.LeaderWorkerSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
			g.Expect(current.Status.Conditions).To(gomega.ContainElement(gomega.And(
				gomega.HaveField("Type", string(leaderworkerset.LeaderWorkerSetDegraded)),
				gomega.HaveField("Status", metav1.ConditionTrue),
				gomega.HaveField("Reason", "ReplicaRestartBudgetExceeded"),
			)))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	}

	ginkgo.It("exhausts maxGroupRestarts and retains leader and worker when an Ordinal leader enters PodFailed", func() {
		lws, leader, worker := setupOrdinalGroup("ordinal-leader-failed-", 0)
		ginkgo.By("transitioning the Ordinal leader to Failed without setting DeletionTimestamp")
		markPodFailedEvicted(&leader)
		expectExhaustedGroup(lws, &leader, &worker, false)
	})

	ginkgo.It("retains an evicted PodFailed worker with cleanup finalizer when maxGroupRestarts is exhausted", func() {
		lws, leader, worker := setupOrdinalGroup("worker-failed-exhausted-", 0)
		ginkgo.By("transitioning the worker to Failed (simulating kubelet eviction before worker STS deletion)")
		markPodFailedEvicted(&worker)
		expectExhaustedGroup(lws, &leader, &worker, true)
	})

	ginkgo.It("does not charge maxGroupRestarts via worker deletion when an Ordinal leader is already deleting", func() {
		lws, leader, worker := setupOrdinalGroup("deleting-leader-worker-", 3)

		ginkgo.By("simulating the leader StatefulSet deleting the leader before cascade-deleting its worker")
		const holdFinalizer = "lws.test/hold"
		gomega.Eventually(func() error {
			var pod corev1.Pod
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&leader), &pod); err != nil {
				return err
			}
			pod.Finalizers = append(pod.Finalizers, holdFinalizer)
			return k8sClient.Update(ctx, &pod)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Delete(ctx, &leader)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			var cached corev1.Pod
			g.Expect(podController.Get(ctx, client.ObjectKeyFromObject(&leader), &cached)).To(gomega.Succeed())
			g.Expect(cached.DeletionTimestamp).NotTo(gomega.BeNil())
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		gomega.Expect(k8sClient.Delete(ctx, &worker)).To(gomega.Succeed())

		gomega.Consistently(func(g gomega.Gomega) {
			var current leaderworkerset.LeaderWorkerSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
			g.Expect(current.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]).To(gomega.BeEmpty())
		}, 2*time.Second, testing.Interval).Should(gomega.Succeed())

		// Clean up the test finalizer so namespace teardown completes cleanly.
		gomega.Eventually(func() error {
			var pod corev1.Pod
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&leader), &pod); err != nil {
				return client.IgnoreNotFound(err)
			}
			pod.Finalizers = nil
			return k8sClient.Update(ctx, &pod)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	})
})
