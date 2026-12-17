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
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/controllers"
	testing "sigs.k8s.io/lws/test/testutils"
	"sigs.k8s.io/lws/test/wrappers"
)

var _ = ginkgo.Describe("Stalled rolling update", func() {
	// kubernetes-sigs/lws#1423: a group that exhausts its restart budget after
	// it was updated keeps the partition from stepping down any further.
	ginkgo.It("reports Progressing=False with RolloutStalled when a Degraded group pins the partition", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "rollout-stalled-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(4).Size(2).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(0).Obj()
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())
		var leaderSts appsv1.StatefulSet
		gomega.Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 4)).To(gomega.Succeed())
		testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
		testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")

		ginkgo.By("updating the worker template and replacing group 3")
		gomega.Eventually(func() error {
			var current leaderworkerset.LeaderWorkerSet
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current); err != nil {
				return err
			}
			current.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Name = "new-worker"
			return k8sClient.Update(ctx, &current)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
		testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
		testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
		testing.ExpectLeaderWorkerSetProgressing(ctx, k8sClient, lws, "Replicas are progressing")

		ginkgo.By("exhausting the restart budget of updated group 3")
		var leader corev1.Pod
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-3", Namespace: lws.Namespace}, &leader)).To(gomega.Succeed())
		testing.CreateWorkerPodsForLeaderPod(ctx, leader, k8sClient, *lws)
		var workers corev1.PodList
		gomega.Expect(k8sClient.List(ctx, &workers, client.InNamespace(lws.Namespace), client.MatchingLabels{
			"worker.pod": "workers", leaderworkerset.GroupIndexLabelKey: "3",
		})).To(gomega.Succeed())
		gomega.Expect(workers.Items).NotTo(gomega.BeEmpty())
		gomega.Expect(k8sClient.Delete(ctx, &workers.Items[0])).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&leader), &leader)).To(gomega.Succeed())
			g.Expect(leader.Annotations[leaderworkerset.GroupRestartBudgetExhaustedAnnotationKey]).To(gomega.Equal("true"))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		ginkgo.By("checking that the rollout reports a stall instead of progress")
		gomega.Eventually(func(g gomega.Gomega) {
			var current leaderworkerset.LeaderWorkerSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
			progressing := apimeta.FindStatusCondition(current.Status.Conditions, string(leaderworkerset.LeaderWorkerSetProgressing))
			g.Expect(progressing).NotTo(gomega.BeNil())
			g.Expect(progressing.Status).To(gomega.Equal(metav1.ConditionFalse))
			g.Expect(progressing.Reason).To(gomega.Equal(controllers.RolloutStalled))
			g.Expect(apimeta.IsStatusConditionTrue(current.Status.Conditions, string(leaderworkerset.LeaderWorkerSetUpdateInProgress))).To(gomega.BeTrue())
			g.Expect(apimeta.IsStatusConditionTrue(current.Status.Conditions, string(leaderworkerset.LeaderWorkerSetDegraded))).To(gomega.BeTrue())
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			var sts appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &sts)).To(gomega.Succeed())
			g.Expect(*sts.Spec.UpdateStrategy.RollingUpdate.Partition).To(gomega.Equal(int32(2)))
		}, 2*time.Second, testing.Interval).Should(gomega.Succeed())
	})
})
