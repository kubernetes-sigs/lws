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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/controllers"
	disaggregatedsetutils "sigs.k8s.io/lws/pkg/utils/disaggregatedset"
	testing "sigs.k8s.io/lws/test/testutils"
)

var _ = ginkgo.Describe("DisaggregatedSet controller", func() {
	var ns *corev1.Namespace

	ginkgo.BeforeEach(func() {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-ds-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(testing.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	// The volume is named "models". The first template mounts firstMount.
	createsNextRevision := func(firstMount string, rejected bool) {
		ds := &disaggregatedsetv1.DisaggregatedSet{
			ObjectMeta: metav1.ObjectMeta{Name: "serving", Namespace: ns.Name},
			Spec: disaggregatedsetv1.DisaggregatedSetSpec{Roles: []disaggregatedsetv1.DisaggregatedRoleSpec{{
				Name: "decode",
				LeaderWorkerSetTemplateSpec: leaderworkerset.LeaderWorkerSetTemplateSpec{Spec: leaderworkerset.LeaderWorkerSetSpec{
					Replicas:        ptr.To[int32](1),
					StartupPolicy:   leaderworkerset.LeaderCreatedStartupPolicy,
					RolloutStrategy: leaderworkerset.RolloutStrategy{Type: leaderworkerset.RollingUpdateStrategyType},
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{
						Size: ptr.To[int32](1),
						WorkerTemplate: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
							Containers: []corev1.Container{{
								Name: "worker", Image: "registry.k8s.io/pause:3.10",
								VolumeMounts: []corev1.VolumeMount{{Name: firstMount, MountPath: "/models"}},
							}},
							Volumes: []corev1.Volume{{Name: "models", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
						}},
					},
				}},
			}}},
		}
		gomega.Expect(k8sClient.Create(ctx, ds)).To(gomega.Succeed())
		childKey := func() types.NamespacedName {
			return types.NamespacedName{Namespace: ns.Name, Name: disaggregatedsetutils.GenerateName(ds.Name, 0, disaggregatedsetutils.ComputeDisaggregatedSetRevision(ds), "decode")}
		}

		first := childKey()
		if rejected {
			gomega.Eventually(func(g gomega.Gomega) {
				lws := &leaderworkerset.LeaderWorkerSet{}
				g.Expect(k8sClient.Get(ctx, first, lws)).To(gomega.Succeed())
				condition := meta.FindStatusCondition(lws.Status.Conditions, string(leaderworkerset.LeaderWorkerSetProgressing))
				g.Expect(condition).NotTo(gomega.BeNil())
				g.Expect(condition.Reason).To(gomega.Equal(controllers.InvalidTemplate))
				g.Expect(condition.Message).To(gomega.ContainSubstring("volumeMounts[0].name"))
			}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
			gomega.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, first, &appsv1.StatefulSet{}))).To(gomega.BeTrue())
		} else {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, first, &appsv1.StatefulSet{})).To(gomega.Succeed())
			}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		}

		ginkgo.By("applying a valid template")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(gomega.Succeed())
			container := &ds.Spec.Roles[0].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0]
			container.VolumeMounts[0] = corev1.VolumeMount{Name: "models", MountPath: "/data"}
			g.Expect(k8sClient.Update(ctx, ds)).To(gomega.Succeed())
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		second := childKey()
		gomega.Expect(second).NotTo(gomega.Equal(first))
		gomega.Eventually(func(g gomega.Gomega) {
			// envtest runs no garbage collector to finish foreground deletion.
			old := &leaderworkerset.LeaderWorkerSet{}
			if err := k8sClient.Get(ctx, first, old); err == nil && !old.DeletionTimestamp.IsZero() {
				old.Finalizers = nil
				g.Expect(client.IgnoreNotFound(k8sClient.Update(ctx, old))).To(gomega.Succeed())
			}
			// Nor does it run a StatefulSet controller to acknowledge the spec.
			sts := &appsv1.StatefulSet{}
			if err := k8sClient.Get(ctx, first, sts); err == nil && sts.Status.ObservedGeneration != sts.Generation {
				sts.Status.ObservedGeneration = sts.Generation
				g.Expect(k8sClient.Status().Update(ctx, sts)).To(gomega.Succeed())
			}
			g.Expect(k8sClient.Get(ctx, second, &leaderworkerset.LeaderWorkerSet{})).To(gomega.Succeed())
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	}

	ginkgo.It("creates the next revision after an accepted template", func() {
		createsNextRevision("models", false)
	})
	ginkgo.It("creates the next revision after the API server rejected the template", func() {
		createsNextRevision("model", true)
	})
})
