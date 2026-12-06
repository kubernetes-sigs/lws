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

package schedulerprovider

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/features"
)

var delegationParentOwner = metav1.OwnerReference{
	APIVersion: "example.test/v1",
	Kind:       "ParentJob",
	Name:       "parent",
	UID:        types.UID("parent-uid"),
	Controller: ptr.To(true),
}

// delegationWorkload is a parent-owned Workload with the tree
//
//	role (composite)
//	└── child-template (leaf, delegated to a replica level LWS)
//
// and "other-role", a composite template with another leaf.
func delegationWorkload() *schedulingv1beta1.Workload {
	const name = "parent-workload"
	gang := func(minCount int32) schedulingv1beta1.PodGroupSchedulingPolicy {
		return schedulingv1beta1.PodGroupSchedulingPolicy{Gang: &schedulingv1beta1.GangSchedulingPolicy{MinCount: minCount}}
	}
	basic := schedulingv1beta1.CompositePodGroupSchedulingPolicy{Basic: &schedulingv1beta1.CompositeBasicSchedulingPolicy{}}
	return &schedulingv1beta1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", OwnerReferences: []metav1.OwnerReference{delegationParentOwner}},
		Spec: schedulingv1beta1.WorkloadSpec{
			ControllerRef: &schedulingv1beta1.TypedLocalObjectReference{APIGroup: "example.test", Kind: "ParentJob", Name: "parent"},
			CompositePodGroupTemplates: []schedulingv1beta1.CompositePodGroupTemplate{
				{
					Name:              "role",
					SchedulingPolicy:  basic,
					PodGroupTemplates: []schedulingv1beta1.PodGroupTemplate{{Name: "child-template", SchedulingPolicy: gang(3)}},
				},
				{
					Name:              "other-role",
					SchedulingPolicy:  basic,
					PodGroupTemplates: []schedulingv1beta1.PodGroupTemplate{{Name: "other-leaf", SchedulingPolicy: gang(1)}},
				},
			},
		},
	}
}

// delegationParentGroup is the CompositePodGroup "parent-role".
func delegationParentGroup(workloadName, templateName string) *schedulingv1alpha3.CompositePodGroup {
	return &schedulingv1alpha3.CompositePodGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "parent-role", Namespace: "default"},
		Spec: schedulingv1alpha3.CompositePodGroupSpec{
			WorkloadRef:      &schedulingv1alpha3.WorkloadReference{WorkloadName: workloadName, TemplateName: templateName},
			SchedulingPolicy: schedulingv1alpha3.CompositePodGroupSchedulingPolicy{Basic: &schedulingv1alpha3.CompositeBasicSchedulingPolicy{}},
		},
	}
}

func delegatedLWS(annotations map[string]string) *leaderworkerset.LeaderWorkerSet {
	lws := testScheduledLWS()
	lws.OwnerReferences = []metav1.OwnerReference{delegationParentOwner}
	lws.Annotations = annotations
	return lws
}

func listPodGroups(t *testing.T, c client.Client) []schedulingv1beta1.PodGroup {
	t.Helper()
	groups := &schedulingv1beta1.PodGroupList{}
	require.NoError(t, c.List(context.Background(), groups, client.InNamespace("default")))
	return groups.Items
}

func listCompositePodGroups(t *testing.T, c client.Client) []schedulingv1alpha3.CompositePodGroup {
	t.Helper()
	groups := &schedulingv1alpha3.CompositePodGroupList{}
	require.NoError(t, c.List(context.Background(), groups, client.InNamespace("default")))
	return groups.Items
}

func TestParentCompositePodGroupLinkage(t *testing.T) {
	ctx := context.Background()
	annotations := map[string]string{
		GroupTemplateNameAnnotation:       "child-template",
		ParentCompositePodGroupAnnotation: "parent-role",
	}

	t.Run("blocks until the parent exists, then attaches the PodGroups to it", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.WorkloadAwareSchedulingCompositePodGroup, true)
		lws := delegatedLWS(annotations)
		fakeClient := newKubernetesFakeClientBuilder().WithObjects(delegationWorkload()).Build()
		provider := NewKubernetesProvider(fakeClient)

		err := provider.ReconcileScheduling(ctx, lws, 2, "revision-1")
		require.Error(t, err)
		assert.Equal(t, ReasonParentCompositePodGroupNotReady, ReconcileErrorReason(err))
		assert.True(t, IsParentNotReady(err))
		assert.Contains(t, err.Error(), "default/parent-role")
		err = provider.CreatePodGroupIfNotExists(ctx, lws, ordinalLeaderPod(lws, "0"))
		require.Error(t, err)
		assert.True(t, IsParentNotReady(err))
		assert.Empty(t, listPodGroups(t, fakeClient), "no PodGroup may be created without its parent")

		require.NoError(t, fakeClient.Create(ctx, delegationParentGroup("parent-workload", "role")))
		require.NoError(t, provider.ReconcileScheduling(ctx, lws, 2, "revision-1"))
		require.NoError(t, provider.CreatePodGroupIfNotExists(ctx, lws, ordinalLeaderPod(lws, "0")))
		groups := listPodGroups(t, fakeClient)
		require.Len(t, groups, 1)
		assert.Equal(t, ptr.To("parent-role"), groups[0].Spec.ParentCompositePodGroupName)
		assert.Equal(t, "child-template", groups[0].Spec.WorkloadRef.TemplateName)
		assert.Equal(t, "parent-workload", groups[0].Spec.WorkloadRef.WorkloadName)
		assert.Len(t, listCompositePodGroups(t, fakeClient), 1, "LWS creates no CompositePodGroup for a PodGroup template")
	})

	t.Run("attaches the whole-LWS PodGroup", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.WorkloadAwareSchedulingCompositePodGroup, true)
		lws := delegatedLWS(annotations)
		lws.Spec.Scheduling.SchedulingPolicy = &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingPolicy{
			Gang: &schedulingv1alpha3.WorkloadCompositePodGroupGangSchedulingPolicy{},
		}
		fakeClient := newKubernetesFakeClientBuilder().WithObjects(
			delegationWorkload(), delegationParentGroup("parent-workload", "role")).Build()
		require.NoError(t, NewKubernetesProvider(fakeClient).ReconcileScheduling(ctx, lws, 2, "revision-1"))
		groups := listPodGroups(t, fakeClient)
		require.Len(t, groups, 1)
		assert.Equal(t, ptr.To("parent-role"), groups[0].Spec.ParentCompositePodGroupName)
	})

	t.Run("ignores the annotation with the gate disabled", func(t *testing.T) {
		lws := delegatedLWS(annotations)
		compositeReads := 0
		fakeClient := newKubernetesFakeClientBuilder().WithObjects(delegationWorkload()).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: createWithGeneratedUID,
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*schedulingv1alpha3.CompositePodGroup); ok {
						compositeReads++
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		provider := NewKubernetesProvider(fakeClient)
		require.NoError(t, provider.ReconcileScheduling(ctx, lws, 2, "revision-1"))
		require.NoError(t, provider.CreatePodGroupIfNotExists(ctx, lws, ordinalLeaderPod(lws, "0")))
		groups := listPodGroups(t, fakeClient)
		require.Len(t, groups, 1)
		assert.Nil(t, groups[0].Spec.ParentCompositePodGroupName)
		assert.Zero(t, compositeReads)
	})

	t.Run("reads no CompositePodGroup without delegation annotations", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.WorkloadAwareSchedulingCompositePodGroup, true)
		lws := testScheduledLWS()
		compositeCalls := 0
		fakeClient := newKubernetesFakeClientBuilder().
			WithInterceptorFuncs(interceptor.Funcs{
				Create: createWithGeneratedUID,
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*schedulingv1alpha3.CompositePodGroup); ok {
						compositeCalls++
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
					if _, ok := obj.(*schedulingv1alpha3.CompositePodGroupList); ok {
						compositeCalls++
					}
					return c.List(ctx, obj, opts...)
				},
			}).Build()
		provider := NewKubernetesProvider(fakeClient)
		require.NoError(t, provider.ReconcileScheduling(ctx, lws, 2, "revision-1"))
		require.NoError(t, provider.CreatePodGroupIfNotExists(ctx, lws, ordinalLeaderPod(lws, "0")))
		groups := listPodGroups(t, fakeClient)
		require.Len(t, groups, 1)
		assert.Nil(t, groups[0].Spec.ParentCompositePodGroupName)
		assert.Zero(t, compositeCalls)
		assert.Empty(t, listCompositePodGroups(t, fakeClient))
	})

	for name, tc := range map[string]struct {
		parent     *schedulingv1alpha3.CompositePodGroup
		wantReason string
		wantErr    string
	}{
		"parent of another Workload": {
			parent:     delegationParentGroup("other-workload", "role"),
			wantReason: ReasonInvalidSchedulingConfiguration,
			wantErr:    "does not belong to Workload parent-workload",
		},
		"parent without a workloadRef": {
			parent: func() *schedulingv1alpha3.CompositePodGroup {
				group := delegationParentGroup("parent-workload", "role")
				group.Spec.WorkloadRef = nil
				return group
			}(),
			wantReason: ReasonInvalidSchedulingConfiguration,
			wantErr:    "does not belong to Workload parent-workload",
		},
		"template is not a child of the parent template": {
			parent:     delegationParentGroup("parent-workload", "other-role"),
			wantReason: ReasonInvalidSchedulingConfiguration,
			wantErr:    `"child-template" is not a child of "other-role"`,
		},
		"parent is being deleted": {
			parent: func() *schedulingv1alpha3.CompositePodGroup {
				group := delegationParentGroup("parent-workload", "role")
				group.Finalizers = []string{"example.test/hold"}
				group.DeletionTimestamp = ptr.To(metav1.Now())
				return group
			}(),
			wantReason: ReasonParentCompositePodGroupNotReady,
			wantErr:    "is being deleted",
		},
	} {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadAwareSchedulingCompositePodGroup, true)
			lws := delegatedLWS(annotations)
			fakeClient := newKubernetesFakeClientBuilder().WithObjects(delegationWorkload(), tc.parent).Build()
			err := NewKubernetesProvider(fakeClient).ReconcileScheduling(ctx, lws, 2, "revision-1")
			require.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, tc.wantReason, ReconcileErrorReason(err))
			assert.Empty(t, listPodGroups(t, fakeClient))
		})
	}
}
