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
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/features"
	"sigs.k8s.io/lws/pkg/schedulerprovider"
	testing "sigs.k8s.io/lws/test/testutils"
	"sigs.k8s.io/lws/test/wrappers"
)

var _ = ginkgo.Describe("Delegated workload-aware scheduling under a parent CompositePodGroup", func() {
	var (
		ns          *corev1.Namespace
		parentOwner metav1.OwnerReference
	)

	setCompositeGate := func(enabled bool) {
		gomega.Expect(utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
			string(features.WorkloadAwareSchedulingCompositePodGroup): enabled,
		})).To(gomega.Succeed())
	}

	ginkgo.BeforeEach(func() {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "lws-delegation-ns-"}}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
		parent := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "delegating-parent", Namespace: ns.Name},
			Data:       runtime.RawExtension{Raw: []byte("{}")},
			Revision:   1,
		}
		gomega.Expect(k8sClient.Create(ctx, parent)).To(gomega.Succeed())
		parentOwner = metav1.OwnerReference{
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Kind:       "ControllerRevision",
			Name:       parent.Name,
			UID:        parent.UID,
			Controller: ptr.To(true),
		}
		setCompositeGate(true)
		ginkgo.DeferCleanup(setCompositeGate, false)
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(testing.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	// parentWorkload nests the delegated leaf template under the "role"
	// composite template that the parent CompositePodGroup is created from.
	parentWorkload := func() *schedulingv1beta1.Workload {
		return &schedulingv1beta1.Workload{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "parent-workload",
				Namespace:       ns.Name,
				OwnerReferences: []metav1.OwnerReference{parentOwner},
			},
			Spec: schedulingv1beta1.WorkloadSpec{
				ControllerRef: &schedulingv1beta1.TypedLocalObjectReference{
					APIGroup: appsv1.GroupName, Kind: parentOwner.Kind, Name: parentOwner.Name,
				},
				CompositePodGroupTemplates: []schedulingv1beta1.CompositePodGroupTemplate{{
					Name: "role",
					SchedulingPolicy: schedulingv1beta1.CompositePodGroupSchedulingPolicy{
						Basic: &schedulingv1beta1.CompositeBasicSchedulingPolicy{},
					},
					PodGroupTemplates: []schedulingv1beta1.PodGroupTemplate{{
						Name: "child-template",
						SchedulingPolicy: schedulingv1beta1.PodGroupSchedulingPolicy{
							Gang: &schedulingv1beta1.GangSchedulingPolicy{MinCount: 2},
						},
					}},
				}},
			},
		}
	}
	lwsPodGroups := func(g gomega.Gomega, lws *leaderworkerset.LeaderWorkerSet) []schedulingv1beta1.PodGroup {
		groups := &schedulingv1beta1.PodGroupList{}
		g.Expect(k8sClient.List(ctx, groups, client.InNamespace(ns.Name), client.MatchingLabels{
			leaderworkerset.SetNameLabelKey: lws.Name,
		})).To(gomega.Succeed())
		return groups.Items
	}
	compositePodGroups := func(g gomega.Gomega) []schedulingv1alpha3.CompositePodGroup {
		composites := &schedulingv1alpha3.CompositePodGroupList{}
		g.Expect(k8sClient.List(ctx, composites, client.InNamespace(ns.Name))).To(gomega.Succeed())
		return composites.Items
	}
	leaderStatefulSetOf := func(lws *leaderworkerset.LeaderWorkerSet) *appsv1.StatefulSet {
		leaderStatefulSet := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: lws.Name}, leaderStatefulSet)).To(gomega.Succeed())
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		return leaderStatefulSet
	}
	parentGroup := func(workload *schedulingv1beta1.Workload) *schedulingv1alpha3.CompositePodGroup {
		return &schedulingv1alpha3.CompositePodGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "parent-role", Namespace: ns.Name},
			Spec: schedulingv1alpha3.CompositePodGroupSpec{
				WorkloadRef: &schedulingv1alpha3.WorkloadReference{WorkloadName: workload.Name, TemplateName: "role"},
				SchedulingPolicy: schedulingv1alpha3.CompositePodGroupSchedulingPolicy{
					Basic: &schedulingv1alpha3.CompositeBasicSchedulingPolicy{},
				},
			},
		}
	}
	delegatedLWS := func(annotations map[string]string) *leaderworkerset.LeaderWorkerSet {
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Name("delegated-child").Replica(2).Size(2).Obj()
		lws.OwnerReferences = []metav1.OwnerReference{parentOwner}
		lws.Annotations = annotations
		lws.Spec.Scheduling = &leaderworkerset.LeaderWorkerSetScheduling{}
		return lws
	}
	schedulingCondition := func(g gomega.Gomega, lws *leaderworkerset.LeaderWorkerSet) *metav1.Condition {
		got := &leaderworkerset.LeaderWorkerSet{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), got)).To(gomega.Succeed())
		return apimeta.FindStatusCondition(got.Status.Conditions, string(leaderworkerset.LeaderWorkerSetWorkloadSchedulingCreated))
	}

	ginkgo.It("keeps pods blocked until the named parent CompositePodGroup exists, then attaches the PodGroups to it", func() {
		workload := parentWorkload()
		gomega.Expect(k8sClient.Create(ctx, workload)).To(gomega.Succeed())
		lws := delegatedLWS(map[string]string{
			schedulerprovider.GroupTemplateNameAnnotation:       "child-template",
			schedulerprovider.ParentCompositePodGroupAnnotation: "parent-role",
		})
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		ginkgo.By("reporting the missing parent and creating no leader StatefulSet, so no pod exists")
		gomega.Eventually(func(g gomega.Gomega) {
			cond := schedulingCondition(g, lws)
			g.Expect(cond).NotTo(gomega.BeNil())
			g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(gomega.Equal(schedulerprovider.ReasonParentCompositePodGroupNotReady))
			g.Expect(cond.Message).To(gomega.ContainSubstring("parent-role"))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		leaderKey := types.NamespacedName{Namespace: ns.Name, Name: lws.Name}
		gomega.Consistently(func(g gomega.Gomega) {
			err := k8sClient.Get(ctx, leaderKey, &appsv1.StatefulSet{})
			g.Expect(apierrors.IsNotFound(err)).To(gomega.BeTrue(), "leader StatefulSet must not exist: %v", err)
			groups := &schedulingv1beta1.PodGroupList{}
			g.Expect(k8sClient.List(ctx, groups, client.InNamespace(ns.Name))).To(gomega.Succeed())
			g.Expect(groups.Items).To(gomega.BeEmpty())
		}, 3*time.Second, testing.Interval).Should(gomega.Succeed())

		ginkgo.By("creating the parent CompositePodGroup")
		gomega.Expect(k8sClient.Create(ctx, parentGroup(workload))).To(gomega.Succeed())

		ginkgo.By("resuming reconciliation")
		leaderStatefulSet := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, leaderKey, leaderStatefulSet)).To(gomega.Succeed())
			cond := schedulingCondition(g, lws)
			g.Expect(cond).NotTo(gomega.BeNil())
			g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionTrue))
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(testing.CreateLeaderPods(ctx, *leaderStatefulSet, k8sClient, lws, 0, 2)).To(gomega.Succeed())

		ginkgo.By("attaching every replica PodGroup to the parent")
		gomega.Eventually(func(g gomega.Gomega) {
			groups := &schedulingv1beta1.PodGroupList{}
			g.Expect(k8sClient.List(ctx, groups, client.InNamespace(ns.Name), client.MatchingLabels{
				leaderworkerset.SetNameLabelKey: lws.Name,
			})).To(gomega.Succeed())
			g.Expect(groups.Items).To(gomega.HaveLen(2))
			for _, group := range groups.Items {
				g.Expect(group.Spec.ParentCompositePodGroupName).To(gomega.HaveValue(gomega.Equal("parent-role")))
				g.Expect(group.Spec.WorkloadRef).NotTo(gomega.BeNil())
				g.Expect(group.Spec.WorkloadRef.WorkloadName).To(gomega.Equal(workload.Name))
				g.Expect(group.Spec.WorkloadRef.TemplateName).To(gomega.Equal("child-template"))
			}
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())

		ginkgo.By("creating no CompositePodGroup of its own")
		composites := &schedulingv1alpha3.CompositePodGroupList{}
		gomega.Expect(k8sClient.List(ctx, composites, client.InNamespace(ns.Name))).To(gomega.Succeed())
		gomega.Expect(composites.Items).To(gomega.HaveLen(1))
	})
	ginkgo.It("ignores the parent annotation while the composite gate is disabled", func() {
		setCompositeGate(false)
		workload := parentWorkload()
		gomega.Expect(k8sClient.Create(ctx, workload)).To(gomega.Succeed())
		lws := delegatedLWS(map[string]string{
			schedulerprovider.GroupTemplateNameAnnotation:       "child-template",
			schedulerprovider.ParentCompositePodGroupAnnotation: "parent-role",
		})
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		leaderStatefulSet := leaderStatefulSetOf(lws)
		gomega.Expect(testing.CreateLeaderPods(ctx, *leaderStatefulSet, k8sClient, lws, 0, 2)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			groups := lwsPodGroups(g, lws)
			g.Expect(groups).To(gomega.HaveLen(2))
			for _, group := range groups {
				g.Expect(group.Spec.ParentCompositePodGroupName).To(gomega.BeNil())
			}
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(compositePodGroups(gomega.Default)).To(gomega.BeEmpty())
	})

	ginkgo.It("creates no CompositePodGroup and no parent link without delegation annotations", func() {
		lws := wrappers.BuildLeaderWorkerSet(ns.Name).Name("standalone").Replica(2).Size(2).Obj()
		lws.Spec.Scheduling = &leaderworkerset.LeaderWorkerSetScheduling{}
		gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.Succeed())

		leaderStatefulSet := leaderStatefulSetOf(lws)
		gomega.Expect(testing.CreateLeaderPods(ctx, *leaderStatefulSet, k8sClient, lws, 0, 2)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			groups := lwsPodGroups(g, lws)
			g.Expect(groups).To(gomega.HaveLen(2))
			for _, group := range groups {
				g.Expect(group.Spec.ParentCompositePodGroupName).To(gomega.BeNil())
				g.Expect(group.Spec.WorkloadRef.WorkloadName).To(gomega.Equal(schedulerprovider.KubernetesWorkloadName(lws)))
			}
		}, testing.Timeout, testing.Interval).Should(gomega.Succeed())
		gomega.Expect(compositePodGroups(gomega.Default)).To(gomega.BeEmpty())
	})
})
