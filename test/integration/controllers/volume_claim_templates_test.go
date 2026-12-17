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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	testing "sigs.k8s.io/lws/test/testutils"
	"sigs.k8s.io/lws/test/wrappers"
)

var _ = ginkgo.Describe("LeaderWorkerSet volumeClaimTemplates", func() {
	var ns *corev1.Namespace

	ginkgo.BeforeEach(func() {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "vct-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(testing.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	claim := func() corev1.PersistentVolumeClaim {
		return corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "weights"},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		}
	}
	withSnapshot := func(c corev1.PersistentVolumeClaim) corev1.PersistentVolumeClaim {
		c.Labels = map[string]string{"backup": "daily"}
		c.Annotations = map[string]string{"example.com/tier": "hot"}
		c.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "fast"}}
		c.Spec.DataSource = &corev1.TypedLocalObjectReference{
			APIGroup: ptr.To("snapshot.storage.k8s.io"), Kind: "VolumeSnapshot", Name: "weights-snapshot",
		}
		return c
	}

	ginkgo.It("copies claim metadata, selector and dataSource to the leader and worker StatefulSets", func() {
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(1).Size(2).
			VolumeClaimTemplates([]corev1.PersistentVolumeClaim{withSnapshot(claim())}).Obj()
		testing.MustCreateLws(ctx, k8sClient, lws)

		expectClaim := func(g gomega.Gomega, sts *appsv1.StatefulSet) {
			g.Expect(sts.Spec.VolumeClaimTemplates).To(gomega.HaveLen(1))
			got := sts.Spec.VolumeClaimTemplates[0]
			g.Expect(got.Labels).To(gomega.Equal(map[string]string{"backup": "daily"}))
			g.Expect(got.Annotations).To(gomega.Equal(map[string]string{"example.com/tier": "hot"}))
			g.Expect(got.Spec.Selector).To(gomega.Equal(&metav1.LabelSelector{MatchLabels: map[string]string{"pool": "fast"}}))
			g.Expect(got.Spec.DataSource).To(gomega.Equal(&corev1.TypedLocalObjectReference{
				APIGroup: ptr.To("snapshot.storage.k8s.io"), Kind: "VolumeSnapshot", Name: "weights-snapshot",
			}))
		}
		var leaderSts appsv1.StatefulSet
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)).To(gomega.Succeed())
			expectClaim(g, &leaderSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		gomega.Expect(testing.CreateLeaderPods(ctx, leaderSts, k8sClient, lws, 0, 1)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			var workerSts appsv1.StatefulSet
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: lws.Name + "-0"}, &workerSts)).To(gomega.Succeed())
			expectClaim(g, &workerSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	})

	// A leader StatefulSet created by an earlier release does not carry the
	// claim fields that release dropped. volumeClaimTemplates are immutable on
	// the StatefulSet, so applying them now would block every later update.
	ginkgo.It("keeps scaling a leader StatefulSet whose templates lack the fields earlier releases dropped", func() {
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Replica(1).Size(1).
			VolumeClaimTemplates([]corev1.PersistentVolumeClaim{claim()}).Obj()
		testing.MustCreateLws(ctx, k8sClient, lws)
		var leaderSts appsv1.StatefulSet
		gomega.Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		original := leaderSts.Spec.VolumeClaimTemplates

		// No webhook runs in this suite, so the LWS can reach the state of an
		// object created with these fields by an earlier release.
		gomega.Eventually(func() error {
			current := lws.DeepCopy()
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), current); err != nil {
				return err
			}
			current.Spec.LeaderWorkerTemplate.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{withSnapshot(claim())}
			return k8sClient.Update(ctx, current)
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		testing.UpdateReplicaCount(ctx, k8sClient, lws, 2)

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), &leaderSts)).To(gomega.Succeed())
			g.Expect(leaderSts.Spec.Replicas).To(gomega.HaveValue(gomega.Equal(int32(2))))
			g.Expect(leaderSts.Spec.VolumeClaimTemplates).To(gomega.Equal(original))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
	})
})
