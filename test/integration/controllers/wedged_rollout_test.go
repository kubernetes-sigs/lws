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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	testing "sigs.k8s.io/lws/test/testutils"
	"sigs.k8s.io/lws/test/wrappers"
)

// exhaustGroupRestartBudget fails a worker of the group so that a zero restart
// budget terminates it at once, and waits for the exhausted marker.
func exhaustGroupRestartBudget(lws *leaderworkerset.LeaderWorkerSet, groupName string) {
	var leader corev1.Pod
	gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: groupName, Namespace: lws.Namespace}, &leader)).To(gomega.Succeed())
	testing.CreateWorkerPodsForLeaderPod(ctx, leader, k8sClient, *lws)
	gomega.Eventually(func() error {
		var worker corev1.Pod
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: groupName + "-1", Namespace: lws.Namespace}, &worker); err != nil {
			return err
		}
		return k8sClient.Delete(ctx, &worker)
	}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	testing.ExpectDegradedCondition(ctx, k8sClient, lws, "ReplicaRestartBudgetExceeded")
}

func conditionStatus(lws *leaderworkerset.LeaderWorkerSet, condType leaderworkerset.LeaderWorkerSetConditionType) (metav1.ConditionStatus, string) {
	var cur leaderworkerset.LeaderWorkerSet
	gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &cur)).To(gomega.Succeed())
	for _, c := range cur.Status.Conditions {
		if c.Type == string(condType) {
			return c.Status, c.Reason
		}
	}
	return "", ""
}

var _ = ginkgo.Describe("Rollout wedged by a degraded group", func() {
	ginkgo.It("withdraws Progressing once the disruption budget can no longer advance", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "wedged-rollout-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		defer func() {
			gomega.Expect(testing.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		}()

		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(4).Size(4).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(0).Obj()
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		var leaderSts appsv1.StatefulSet
		gomega.Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 4)).To(gomega.Succeed())
		testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
		testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")

		ginkgo.By("rolling group 3 onto a new revision, then exhausting its restart budget")
		testing.UpdateLeaderTemplate(ctx, k8sClient, lws)
		testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 3)
		testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
		testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
		exhaustGroupRestartBudget(lws, lws.Name+"-3")

		ginkgo.By("the partition is pinned, so the rollout stops claiming progress")
		gomega.Eventually(func(g gomega.Gomega) {
			status, reason := conditionStatus(lws, leaderworkerset.LeaderWorkerSetProgressing)
			g.Expect(status).To(gomega.Equal(metav1.ConditionFalse))
			g.Expect(reason).To(gomega.Equal("ReplicaRestartBudgetExceeded"))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		gomega.Consistently(func(g gomega.Gomega) {
			var sts appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &sts)).To(gomega.Succeed())
			g.Expect(*sts.Spec.UpdateStrategy.RollingUpdate.Partition).To(gomega.Equal(int32(2)))
			status, _ := conditionStatus(lws, leaderworkerset.LeaderWorkerSetProgressing)
			g.Expect(status).To(gomega.Equal(metav1.ConditionFalse))
			// The rollout is unfinished, so it is still reported as in progress.
			updating, _ := conditionStatus(lws, leaderworkerset.LeaderWorkerSetUpdateInProgress)
			g.Expect(updating).To(gomega.Equal(metav1.ConditionTrue))
			degradedStatus, _ := conditionStatus(lws, leaderworkerset.LeaderWorkerSetDegraded)
			g.Expect(degradedStatus).To(gomega.Equal(metav1.ConditionTrue))
		}, 5*time.Second, testing.Interval).Should(gomega.Succeed())

		ginkgo.By("a non-degraded group going unready is recoverable, so Progressing returns")
		var group1 appsv1.StatefulSet
		gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: lws.Name + "-1", Namespace: lws.Namespace}, &group1)).To(gomega.Succeed())
		testing.SetStatefulsetToUnReady(ctx, k8sClient, &group1)
		gomega.Eventually(func() metav1.ConditionStatus {
			status, _ := conditionStatus(lws, leaderworkerset.LeaderWorkerSetProgressing)
			return status
		}, testing.Timeout, testing.Interval).Should(gomega.Equal(metav1.ConditionTrue))
	})

	ginkgo.It("keeps Progressing while maxUnavailable still has room beyond the degraded group", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "wedged-rollout-room-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		defer func() {
			gomega.Expect(testing.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		}()

		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(4).Size(4).
			RestartPolicy(leaderworkerset.RecreateGroupOnPodRestart).MaxGroupRestarts(0).
			RolloutStrategy(leaderworkerset.RolloutStrategy{
				Type: leaderworkerset.RollingUpdateStrategyType,
				RollingUpdateConfiguration: &leaderworkerset.RollingUpdateConfiguration{
					Partition:      ptr.To[int32](0),
					MaxUnavailable: intstr.FromInt32(2),
					MaxSurge:       intstr.FromInt32(0),
				},
			}).Obj()
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		var leaderSts appsv1.StatefulSet
		gomega.Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 4)).To(gomega.Succeed())
		testing.SetSuperPodToReady(ctx, k8sClient, lws, 4)
		testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")

		ginkgo.By("rolling group 3 onto a new revision, then exhausting its restart budget")
		testing.UpdateLeaderTemplate(ctx, k8sClient, lws)
		// maxUnavailable 2 lets the partition drop to the floor of 4-2 right away.
		testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 2)
		testing.SetPodGroupToReady(ctx, k8sClient, lws.Name+"-3", lws)
		exhaustGroupRestartBudget(lws, lws.Name+"-3")

		ginkgo.By("one degraded group does not exhaust a budget of two")
		gomega.Consistently(func(g gomega.Gomega) {
			status, _ := conditionStatus(lws, leaderworkerset.LeaderWorkerSetProgressing)
			g.Expect(status).To(gomega.Equal(metav1.ConditionTrue))
		}, 5*time.Second, testing.Interval).Should(gomega.Succeed())
	})
})
