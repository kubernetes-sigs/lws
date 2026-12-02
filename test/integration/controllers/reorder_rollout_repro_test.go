/*
Copyright 2025.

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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	testing "sigs.k8s.io/lws/test/testutils"
	"sigs.k8s.io/lws/test/wrappers"
)

// Local reproduction of the "reordering an unordered list rolls every group"
// gap. The assertions describe the behaviour we would want, so a failure is the
// reproduction itself.
var _ = ginkgo.Describe("Reordering unordered template lists", func() {
	ginkgo.It("does not roll the groups", func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "reorder-repro-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(2).Size(2).Obj()
		// volumes carries patchMergeKey="name" in the core API, so Kubernetes
		// itself treats it as a keyed set rather than an ordered sequence.
		lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Volumes = []corev1.Volume{
			{Name: "a-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "b-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		}
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		// There is no StatefulSet controller here, so create the leader Pods.
		var leaderSts appsv1.StatefulSet
		testing.GetLeaderStatefulset(ctx, lws, k8sClient, &leaderSts)
		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 2)).To(gomega.Succeed())

		// Bring every group up and let the rollout settle.
		testing.SetSuperPodToReady(ctx, k8sClient, lws, 2)
		testing.ExpectLeaderWorkerSetAvailable(ctx, k8sClient, lws, "All replicas are ready")
		testing.ExpectStatefulsetPartitionEqualTo(ctx, k8sClient, lws, 0)

		var before appsv1.StatefulSet
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &before)).To(gomega.Succeed())
		revisionBefore := before.Labels[leaderworkerset.RevisionKey]
		gomega.Expect(revisionBefore).NotTo(gomega.BeEmpty())

		// Swap the two volumes. Nothing about the desired Pods changes.
		gomega.Eventually(func() error {
			var current leaderworkerset.LeaderWorkerSet
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current); err != nil {
				return err
			}
			v := current.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Volumes
			v[0], v[1] = v[1], v[0]
			return k8sClient.Update(ctx, &current)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		// The revision the leader StatefulSet tracks should stay the same, and
		// the rollout should stay finished (partition 0, still Available).
		gomega.Consistently(func(g gomega.Gomega) {
			var after appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &after)).To(gomega.Succeed())
			g.Expect(after.Labels[leaderworkerset.RevisionKey]).To(gomega.Equal(revisionBefore), "reordering volumes started a new revision")

			var current leaderworkerset.LeaderWorkerSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &current)).To(gomega.Succeed())
			for _, c := range current.Status.Conditions {
				if c.Type == string(leaderworkerset.LeaderWorkerSetUpdateInProgress) {
					g.Expect(c.Status).NotTo(gomega.Equal(metav1.ConditionTrue), "reordering volumes started a rolling update")
				}
			}
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	})
})
