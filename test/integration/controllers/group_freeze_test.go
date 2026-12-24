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
	"encoding/json"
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

var _ = ginkgo.Describe("Group freeze", func() {
	ginkgo.It("keeps a frozen group running while an identical failure recreates its neighbour", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "group-freeze-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(2).Size(2).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(3).Obj()
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		var leaderSts appsv1.StatefulSet
		gomega.Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 2)).To(gomega.Succeed())

		getPod := func(name string) corev1.Pod {
			var pod corev1.Pod
			gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: lws.Namespace}, &pod)).To(gomega.Succeed())
			return pod
		}
		frozenLeader := getPod(lws.Name + "-0")
		runningLeader := getPod(lws.Name + "-1")
		testing.CreateWorkerPodsForLeaderPod(ctx, frozenLeader, k8sClient, *lws)
		testing.CreateWorkerPodsForLeaderPod(ctx, runningLeader, k8sClient, *lws)
		revision := frozenLeader.Labels[leaderworkerset.RevisionKey]

		ginkgo.By("freezing group 0")
		gomega.Eventually(func() error {
			leader := getPod(lws.Name + "-0")
			if leader.Annotations == nil {
				leader.Annotations = map[string]string{}
			}
			leader.Annotations[leaderworkerset.GroupFreezeAnnotationKey] = "true"
			return k8sClient.Update(ctx, &leader)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		ginkgo.By("restarting one worker in each group")
		restartWorker := func(name string, count int32) {
			worker := getPod(name)
			worker.Status.Phase = corev1.PodRunning
			worker.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "worker", RestartCount: count}}
			gomega.Expect(k8sClient.Status().Update(ctx, &worker)).To(gomega.Succeed())
		}
		restartWorker(lws.Name+"-0-1", 1)
		restartWorker(lws.Name+"-1-1", 1)

		ginkgo.By("checking that the group that was not frozen is recreated")
		gomega.Eventually(func(g gomega.Gomega) {
			var leader corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&runningLeader), &leader)).To(gomega.Succeed())
			g.Expect(leader.DeletionTimestamp).NotTo(gomega.BeNil())
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		ginkgo.By("checking that the frozen group is left running and is not charged")
		gomega.Consistently(func(g gomega.Gomega) {
			var leader corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&frozenLeader), &leader)).To(gomega.Succeed())
			g.Expect(leader.DeletionTimestamp).To(gomega.BeNil())
			g.Expect(leader.Annotations).NotTo(gomega.HaveKey(leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey))

			var current leaderworkerset.LeaderWorkerSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
			counts := map[string]int32{}
			if raw := current.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]; raw != "" {
				g.Expect(json.Unmarshal([]byte(raw), &counts)).To(gomega.Succeed())
			}
			g.Expect(counts).NotTo(gomega.HaveKey(revision + "/0"))
			g.Expect(counts).To(gomega.HaveKeyWithValue(revision+"/1", int32(1)))
		}, 2*time.Second, testing.Interval).Should(gomega.Succeed())

		ginkgo.By("unfreezing group 0 without another worker restart")
		gomega.Eventually(func() error {
			leader := getPod(lws.Name + "-0")
			delete(leader.Annotations, leaderworkerset.GroupFreezeAnnotationKey)
			return k8sClient.Update(ctx, &leader)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			var leader corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&frozenLeader), &leader)).To(gomega.Succeed())
			g.Expect(leader.DeletionTimestamp).NotTo(gomega.BeNil())
			var current leaderworkerset.LeaderWorkerSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
			counts := map[string]int32{}
			g.Expect(json.Unmarshal([]byte(current.Annotations[leaderworkerset.GroupRestartCountsAnnotationKey]), &counts)).To(gomega.Succeed())
			g.Expect(counts).To(gomega.HaveKeyWithValue(revision+"/0", int32(1)))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	})
})
