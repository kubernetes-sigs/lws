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

package schedulerprovider

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	volcanov1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
)

var scheme = runtime.NewScheme()

func init() {
	_ = volcanov1beta1.AddToScheme(scheme)
	_ = leaderworkerset.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
}

func TestVolcanoProvider_CreatePodGroupIfNotExists(t *testing.T) {
	testLeaderPod1 := createTestLeaderPod("test-lws-0", "default", "test-lws", "0", "abc123")
	testLeaderPod2 := createTestLeaderPod("test-lws-1", "default", "test-lws", "1", "def456")
	testLeaderPod3 := createTestLeaderPod("test-lws-0", "default", "test-lws", "0", "xyz789")
	testLeaderPod4 := createTestLeaderPod("test-lws-2", "default-1", "test-lws-1", "2", "jkl012")
	staleLeaderPod := createTestLeaderPod("test-lws-0", "default", "test-lws", "0", "stale123")
	staleLeaderPod.UID = "old-test-lws-0"
	deletionTimestamp := metav1.Now()

	tests := []struct {
		name           string
		lws            *leaderworkerset.LeaderWorkerSet
		leaderPod      *corev1.Pod
		existingPG     *volcanov1beta1.PodGroup
		injectGetError error
		expectError    bool
		expectErrorIs  error
		expectExists   bool
		expectedPG     *volcanov1beta1.PodGroup
	}{
		{
			name: "create podgroup for LeaderCreated policy",
			lws: &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					StartupPolicy: leaderworkerset.LeaderCreatedStartupPolicy,
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{
						Size: ptr.To[int32](3),
						WorkerTemplate: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{
									Name: "worker", Image: "nginx",
									Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}},
								}},
							},
						},
					},
				},
			},
			leaderPod:   testLeaderPod1,
			expectError: false,
			expectedPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-lws-0-abc123",
					Namespace: "default",
					Labels: map[string]string{
						leaderworkerset.GroupIndexLabelKey: "0",
						leaderworkerset.SetNameLabelKey:    "test-lws",
						leaderworkerset.RevisionKey:        "abc123",
					},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(testLeaderPod1, corev1.SchemeGroupVersion.WithKind("Pod"))},
				},
				Spec: volcanov1beta1.PodGroupSpec{
					MinMember:    3,
					MinResources: &corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m")},
				},
			},
		},
		{
			name: "create podgroup for LeaderReady policy",
			lws: &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					StartupPolicy: leaderworkerset.LeaderReadyStartupPolicy,
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{
						Size: ptr.To[int32](3),
						WorkerTemplate: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{
									Name: "worker", Image: "nginx",
									Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}},
								}},
							},
						},
					},
				},
			},
			leaderPod:   testLeaderPod2,
			expectError: false,
			expectedPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-lws-1-def456",
					Namespace: "default",
					Labels: map[string]string{
						leaderworkerset.GroupIndexLabelKey: "1",
						leaderworkerset.SetNameLabelKey:    "test-lws",
						leaderworkerset.RevisionKey:        "def456",
					},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(testLeaderPod2, corev1.SchemeGroupVersion.WithKind("Pod"))},
				},
				Spec: volcanov1beta1.PodGroupSpec{
					MinMember:    1,
					MinResources: &corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m")},
				},
			},
		},
		{
			name: "podgroup already exists",
			lws: &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-lws", Namespace: "default",
					Annotations: map[string]string{VolcanoNetworkTopologyTierAnnotationKey: "1"},
				},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](3)},
				},
			},
			leaderPod: testLeaderPod3,
			existingPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-lws-0-xyz789",
					Namespace: "default",
					Labels: map[string]string{
						leaderworkerset.GroupIndexLabelKey: "0",
						leaderworkerset.SetNameLabelKey:    "test-lws",
						leaderworkerset.RevisionKey:        "xyz789",
					},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(testLeaderPod3, corev1.SchemeGroupVersion.WithKind("Pod"))},
				},
				Spec: volcanov1beta1.PodGroupSpec{MinMember: 3},
			},
			expectError: false,
			expectedPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-lws-0-xyz789",
					Namespace: "default",
					Labels: map[string]string{
						leaderworkerset.GroupIndexLabelKey: "0",
						leaderworkerset.SetNameLabelKey:    "test-lws",
						leaderworkerset.RevisionKey:        "xyz789",
					},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(testLeaderPod3, corev1.SchemeGroupVersion.WithKind("Pod"))},
				},
				Spec: volcanov1beta1.PodGroupSpec{MinMember: 3},
			},
		},
		{
			name: "wait for stale podgroup owned by previous leader pod to be deleted",
			lws: &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](3)},
				},
			},
			leaderPod: testLeaderPod3,
			existingPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-lws-0-xyz789",
					Namespace: "default",
					Labels: map[string]string{
						leaderworkerset.GroupIndexLabelKey: "0",
						leaderworkerset.SetNameLabelKey:    "test-lws",
						leaderworkerset.RevisionKey:        "xyz789",
					},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(staleLeaderPod, corev1.SchemeGroupVersion.WithKind("Pod"))},
				},
				Spec: volcanov1beta1.PodGroupSpec{MinMember: 3},
			},
			expectError:  true,
			expectExists: true,
		},
		{
			name: "return error without deleting podgroup owned by unexpected object",
			lws: &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](3)},
				},
			},
			leaderPod: testLeaderPod3,
			existingPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-lws-0-xyz789",
					Namespace: "default",
					Labels: map[string]string{
						leaderworkerset.GroupIndexLabelKey: "0",
						leaderworkerset.SetNameLabelKey:    "test-lws",
						leaderworkerset.RevisionKey:        "xyz789",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: leaderworkerset.GroupVersion.String(),
							Kind:       "LeaderWorkerSet",
							Name:       "test-lws",
							UID:        "test-lws",
							Controller: ptr.To(true),
						},
					},
				},
				Spec: volcanov1beta1.PodGroupSpec{MinMember: 3},
			},
			expectError:   true,
			expectErrorIs: ErrUnexpectedPodGroupOwner,
			expectExists:  true,
		},
		{
			name: "podgroup already exists with current owner and no labels",
			lws: &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](3)},
				},
			},
			leaderPod: testLeaderPod3,
			existingPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-lws-0-xyz789",
					Namespace:       "default",
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(testLeaderPod3, corev1.SchemeGroupVersion.WithKind("Pod"))},
				},
				Spec: volcanov1beta1.PodGroupSpec{MinMember: 3},
			},
			expectError: false,
			expectedPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-lws-0-xyz789",
					Namespace:       "default",
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(testLeaderPod3, corev1.SchemeGroupVersion.WithKind("Pod"))},
				},
				Spec: volcanov1beta1.PodGroupSpec{MinMember: 3},
			},
		},
		{
			name: "requeue while podgroup is being deleted",
			lws: &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](3)},
				},
			},
			leaderPod: testLeaderPod3,
			existingPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-lws-0-xyz789",
					Namespace:         "default",
					DeletionTimestamp: &deletionTimestamp,
					Finalizers:        []string{"volcano.sh/test"},
					Labels: map[string]string{
						leaderworkerset.GroupIndexLabelKey: "0",
						leaderworkerset.SetNameLabelKey:    "test-lws",
						leaderworkerset.RevisionKey:        "xyz789",
					},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(testLeaderPod3, corev1.SchemeGroupVersion.WithKind("Pod"))},
				},
				Spec: volcanov1beta1.PodGroupSpec{MinMember: 3},
			},
			expectError: true,
		},
		{
			name: "create podgroup inherit volcano annotations",
			lws: &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-lws-1",
					Namespace: "default-1",
					Annotations: map[string]string{
						"volcano.sh/sla-waiting-time": "5m",
					},
				},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{
						Size: ptr.To[int32](3),
						WorkerTemplate: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{
									Name: "worker", Image: "nginx",
									Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}},
								}},
							},
						},
					},
				},
			},
			leaderPod:   testLeaderPod4,
			expectError: false,
			expectedPG: &volcanov1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-lws-1-2-jkl012",
					Namespace: "default-1",
					Labels: map[string]string{
						leaderworkerset.GroupIndexLabelKey: "2",
						leaderworkerset.SetNameLabelKey:    "test-lws-1",
						leaderworkerset.RevisionKey:        "jkl012",
					},
					Annotations: map[string]string{
						"volcano.sh/sla-waiting-time": "5m",
					},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(testLeaderPod4, corev1.SchemeGroupVersion.WithKind("Pod"))},
				},
				Spec: volcanov1beta1.PodGroupSpec{
					MinMember:    3,
					MinResources: &corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m")},
				},
			},
		},
		{
			name: "generic error on getting podgroup",
			lws: &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](3)},
				},
			},
			leaderPod:      testLeaderPod1,
			injectGetError: errors.New("unexpected error"),
			expectError:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objs []client.Object
			if tt.existingPG != nil {
				objs = append(objs, tt.existingPG)
			}

			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...)
			if tt.injectGetError != nil {
				builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*volcanov1beta1.PodGroup); ok {
							return tt.injectGetError
						}
						return c.Get(ctx, key, obj)
					},
				})
			}
			fakeClient := builder.Build()

			provider := NewVolcanoProvider(fakeClient)
			err := provider.CreatePodGroupIfNotExists(context.TODO(), tt.lws, tt.leaderPod)

			if tt.expectError {
				assert.Error(t, err)
				if tt.expectErrorIs != nil {
					assert.ErrorIs(t, err, tt.expectErrorIs)
				} else {
					assert.NotErrorIs(t, err, ErrUnexpectedPodGroupOwner)
				}
				if tt.injectGetError != nil {
					assert.Equal(t, tt.injectGetError, err)
				}
				if tt.expectExists {
					var actualPG volcanov1beta1.PodGroup
					pgName := tt.leaderPod.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey]
					err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: pgName, Namespace: tt.lws.Namespace}, &actualPG)
					assert.NoError(t, err)
				}
				return
			}

			assert.NoError(t, err)

			var actualPG volcanov1beta1.PodGroup
			pgName := tt.leaderPod.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey]
			err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: pgName, Namespace: tt.lws.Namespace}, &actualPG)
			assert.NoError(t, err)

			opts := []cmp.Option{
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
			}

			if diff := cmp.Diff(tt.expectedPG, &actualPG, opts...); diff != "" {
				t.Errorf("PodGroup mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestVolcanoProvider_NetworkTopology(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        *volcanov1beta1.NetworkTopologySpec
		wantError   bool
	}{
		{
			name: "explicit hard mode with tier zero",
			annotations: map[string]string{
				VolcanoNetworkTopologyTierAnnotationKey: "0",
				VolcanoNetworkTopologyModeAnnotationKey: "hard",
			},
			want: &volcanov1beta1.NetworkTopologySpec{Mode: volcanov1beta1.HardNetworkTopologyMode, HighestTierAllowed: ptr.To(0)},
		},
		{
			name: "soft mode with a different tier",
			annotations: map[string]string{
				VolcanoNetworkTopologyTierAnnotationKey: "2",
				VolcanoNetworkTopologyModeAnnotationKey: "soft",
			},
			want: &volcanov1beta1.NetworkTopologySpec{Mode: volcanov1beta1.SoftNetworkTopologyMode, HighestTierAllowed: ptr.To(2)},
		},
		{
			name:        "reject non-numeric tier",
			annotations: map[string]string{VolcanoNetworkTopologyTierAnnotationKey: "rack"},
			wantError:   true,
		},
		{
			name:        "reject negative tier",
			annotations: map[string]string{VolcanoNetworkTopologyTierAnnotationKey: "-1"},
			wantError:   true,
		},
		{
			name: "reject invalid mode",
			annotations: map[string]string{
				VolcanoNetworkTopologyTierAnnotationKey: "1",
				VolcanoNetworkTopologyModeAnnotationKey: "invalid",
			},
			wantError: true,
		},
		{
			name:        "reject mode without tier",
			annotations: map[string]string{VolcanoNetworkTopologyModeAnnotationKey: "hard"},
			wantError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			lws := &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default", Annotations: tt.annotations},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](4)},
				},
			}
			leader := createTestLeaderPod("test-lws-0", lws.Namespace, lws.Name, "0", "rev1")
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			err := NewVolcanoProvider(fakeClient).CreatePodGroupIfNotExists(ctx, lws, leader)
			if tt.wantError {
				require.Error(t, err)
				var groups volcanov1beta1.PodGroupList
				require.NoError(t, fakeClient.List(ctx, &groups))
				assert.Empty(t, groups.Items)
				return
			}
			require.NoError(t, err)
			var pg volcanov1beta1.PodGroup
			require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{
				Name: leader.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey], Namespace: lws.Namespace,
			}, &pg))
			assert.Equal(t, tt.want, pg.Spec.NetworkTopology)
		})
	}
}

func TestVolcanoProvider_PodGroupAnnotation(t *testing.T) {
	for _, tt := range []struct {
		name            string
		scheduler       string
		workerScheduler string
		typedScheduling bool
		annotated       bool
		wantError       bool
	}{
		{name: "existing default scheduler pod", scheduler: corev1.DefaultSchedulerName},
		{name: "existing KAI pod", scheduler: "kai-scheduler"},
		{name: "Volcano requires group annotation", scheduler: string(Volcano), wantError: true},
		{name: "Volcano workers require group annotation", scheduler: corev1.DefaultSchedulerName, workerScheduler: string(Volcano), wantError: true},
		{name: "typed scheduling requires group annotation", scheduler: corev1.DefaultSchedulerName, typedScheduling: true, wantError: true},
		{name: "annotated KAI pod still gets a PodGroup", scheduler: "kai-scheduler", annotated: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			lws := &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](2)},
				},
			}
			if tt.typedScheduling {
				lws.Spec.Scheduling = &leaderworkerset.LeaderWorkerSetScheduling{}
			}
			lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.SchedulerName = tt.workerScheduler
			leader := createTestLeaderPod("test-lws-0", lws.Namespace, lws.Name, "0", "rev1")
			leader.Spec.SchedulerName = tt.scheduler
			groupName := leader.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey]
			if !tt.annotated {
				delete(leader.Annotations, volcanov1beta1.KubeGroupNameAnnotationKey)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(leader).Build()
			require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(leader), leader))
			before := leader.DeepCopy()

			err := NewVolcanoProvider(fakeClient).CreatePodGroupIfNotExists(ctx, lws, leader)
			if tt.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, before, leader)
			var stored corev1.Pod
			require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(leader), &stored))
			assert.Equal(t, before, &stored)
			var groups volcanov1beta1.PodGroupList
			require.NoError(t, fakeClient.List(ctx, &groups))
			if tt.annotated {
				require.Len(t, groups.Items, 1)
				assert.Equal(t, groupName, groups.Items[0].Name)
			} else {
				assert.Empty(t, groups.Items)
			}
		})
	}
}

func TestVolcanoProvider_RecreatesPodGroupAfterGarbageCollection(t *testing.T) {
	ctx := context.Background()
	lws := &leaderworkerset.LeaderWorkerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
		Spec: leaderworkerset.LeaderWorkerSetSpec{
			LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](3)},
		},
	}
	leaderPod := createTestLeaderPod("test-lws-0", "default", "test-lws", "0", "abc123")
	previousLeaderPod := leaderPod.DeepCopy()
	previousLeaderPod.UID = "previous-leader"
	pgName := leaderPod.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey]
	stalePG := &volcanov1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pgName,
			Namespace:       lws.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(previousLeaderPod, corev1.SchemeGroupVersion.WithKind("Pod"))},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stalePG).Build()
	provider := NewVolcanoProvider(fakeClient)

	err := provider.CreatePodGroupIfNotExists(ctx, lws, leaderPod)
	assert.Error(t, err)
	assert.NotErrorIs(t, err, ErrUnexpectedPodGroupOwner)
	var actualPG volcanov1beta1.PodGroup
	assert.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: pgName, Namespace: lws.Namespace}, &actualPG))

	assert.NoError(t, fakeClient.Delete(ctx, &actualPG)) // Simulate owner-reference garbage collection.
	assert.NoError(t, provider.CreatePodGroupIfNotExists(ctx, lws, leaderPod))
	assert.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: pgName, Namespace: lws.Namespace}, &actualPG))

	owner := metav1.GetControllerOf(&actualPG)
	if assert.NotNil(t, owner) {
		assert.Equal(t, leaderPod.UID, owner.UID)
	}
}

// TestVolcanoProvider_CreatePodGroupIfNotExists_TypedSchedulingIsNoop reproduces
// https://github.com/kubernetes-sigs/lws/issues/1075: earlier releases created
// LWS-owned PodGroups when spec.scheduling was set. CreatePodGroupIfNotExists
// must accept a pre-upgrade PodGroup controlled by the current LeaderWorkerSet
// without treating it as an unexpected owner or modifying it.
func TestVolcanoProvider_CreatePodGroupIfNotExists_TypedSchedulingIsNoop(t *testing.T) {
	ctx := context.Background()
	lws := &leaderworkerset.LeaderWorkerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
		Spec: leaderworkerset.LeaderWorkerSetSpec{
			LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{Size: ptr.To[int32](3)},
			Scheduling:           &leaderworkerset.LeaderWorkerSetScheduling{},
		},
	}
	leaderPod := createTestLeaderPod("test-lws-0", "default", "test-lws", "0", "abc123")
	pgName := leaderPod.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey]
	lwsOwnedPG := &volcanov1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pgName,
			Namespace:       lws.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(lws, leaderworkerset.GroupVersion.WithKind("LeaderWorkerSet"))},
		},
		Spec: volcanov1beta1.PodGroupSpec{MinMember: 3},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lwsOwnedPG).Build()
	provider := NewVolcanoProvider(fakeClient)

	assert.NoError(t, provider.CreatePodGroupIfNotExists(ctx, lws, leaderPod))

	// The LWS-owned PodGroup must be left untouched: still owned by the
	// LeaderWorkerSet, not reassigned or recreated under the leader Pod.
	var actualPG volcanov1beta1.PodGroup
	assert.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: pgName, Namespace: lws.Namespace}, &actualPG))
	owner := metav1.GetControllerOf(&actualPG)
	if assert.NotNil(t, owner) {
		assert.Equal(t, "LeaderWorkerSet", owner.Kind)
		assert.Equal(t, lws.UID, owner.UID)
	}
}

func TestVolcanoProvider_CreatePodGroupSetsPriorityClassName(t *testing.T) {
	ctx := context.Background()
	lws := &leaderworkerset.LeaderWorkerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
		Spec: leaderworkerset.LeaderWorkerSetSpec{
			LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{
				Size: ptr.To[int32](2),
				LeaderTemplate: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{PriorityClassName: "high-priority"},
				},
				WorkerTemplate: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{PriorityClassName: "high-priority"},
				},
			},
		},
	}
	leaderPod := createTestLeaderPod("test-lws-0", "default", "test-lws", "0", "abc123")
	pgName := leaderPod.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey]

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	require.NoError(t, NewVolcanoProvider(fakeClient).CreatePodGroupIfNotExists(ctx, lws, leaderPod))

	var pg volcanov1beta1.PodGroup
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: pgName, Namespace: lws.Namespace}, &pg))
	assert.Equal(t, "high-priority", pg.Spec.PriorityClassName)

	t.Run("existing PodGroup priority class is preserved", func(t *testing.T) {
		existing := &volcanov1beta1.PodGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:            pgName,
				Namespace:       lws.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(leaderPod, corev1.SchemeGroupVersion.WithKind("Pod"))},
			},
			Spec: volcanov1beta1.PodGroupSpec{MinMember: 2, PriorityClassName: "admission-default"},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
		require.NoError(t, NewVolcanoProvider(fakeClient).CreatePodGroupIfNotExists(ctx, lws, leaderPod))

		var pg volcanov1beta1.PodGroup
		require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: pgName, Namespace: lws.Namespace}, &pg))
		assert.Equal(t, "admission-default", pg.Spec.PriorityClassName)
	})

	t.Run("size 1 uses leader priority class despite unused worker template", func(t *testing.T) {
		singleLWS := lws.DeepCopy()
		singleLWS.Spec.LeaderWorkerTemplate.Size = ptr.To[int32](1)
		singleLWS.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.PriorityClassName = "leader-priority"
		singleLWS.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.PriorityClassName = "worker-priority"
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		require.NoError(t, NewVolcanoProvider(fakeClient).CreatePodGroupIfNotExists(ctx, singleLWS, leaderPod))

		var pg volcanov1beta1.PodGroup
		require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: pgName, Namespace: lws.Namespace}, &pg))
		assert.Equal(t, "leader-priority", pg.Spec.PriorityClassName)
	})
}

func TestVolcanoProvider_CreatePodGroupPriorityClassNameEdgeCases(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name         string
		size         *int32
		leaderTmpl   *corev1.PodTemplateSpec
		workerTmpl   corev1.PodTemplateSpec
		wantMinMem   int32
		wantPriority string
	}{
		{
			name:         "nil size with matching templates does not panic",
			size:         nil,
			leaderTmpl:   &corev1.PodTemplateSpec{Spec: corev1.PodSpec{PriorityClassName: "high-priority"}},
			workerTmpl:   corev1.PodTemplateSpec{Spec: corev1.PodSpec{PriorityClassName: "high-priority"}},
			wantMinMem:   1,
			wantPriority: "high-priority",
		},
		{
			name:         "nil leader template uses worker priority class",
			size:         ptr.To[int32](2),
			leaderTmpl:   nil,
			workerTmpl:   corev1.PodTemplateSpec{Spec: corev1.PodSpec{PriorityClassName: "worker-priority"}},
			wantMinMem:   2,
			wantPriority: "worker-priority",
		},
		{
			name:         "mismatched leader and worker priority classes leave the field empty",
			size:         ptr.To[int32](2),
			leaderTmpl:   &corev1.PodTemplateSpec{Spec: corev1.PodSpec{PriorityClassName: "leader-priority"}},
			workerTmpl:   corev1.PodTemplateSpec{Spec: corev1.PodSpec{PriorityClassName: "worker-priority"}},
			wantMinMem:   2,
			wantPriority: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lws := &leaderworkerset.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
				Spec: leaderworkerset.LeaderWorkerSetSpec{
					LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{
						Size:           tc.size,
						LeaderTemplate: tc.leaderTmpl,
						WorkerTemplate: tc.workerTmpl,
					},
				},
			}
			leaderPod := createTestLeaderPod("test-lws-0", "default", "test-lws", "0", "abc123")
			pgName := leaderPod.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey]

			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			require.NoError(t, NewVolcanoProvider(fakeClient).CreatePodGroupIfNotExists(ctx, lws, leaderPod))

			var pg volcanov1beta1.PodGroup
			require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: pgName, Namespace: lws.Namespace}, &pg))
			assert.Equal(t, tc.wantMinMem, pg.Spec.MinMember)
			assert.Equal(t, tc.wantPriority, pg.Spec.PriorityClassName)
		})
	}
}

// Helper function to create test leader pods
func createTestLeaderPod(name, namespace, lwsName, groupIndex, revision string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(name),
			Annotations: map[string]string{
				volcanov1beta1.KubeGroupNameAnnotationKey: GetPodGroupName(lwsName, groupIndex, revision),
			},
			Labels: map[string]string{
				leaderworkerset.SetNameLabelKey:    lwsName,
				leaderworkerset.GroupIndexLabelKey: groupIndex,
				leaderworkerset.RevisionKey:        revision,
			},
		},
	}
}

// TestVolcanoProviderReconcileSchedulingGroupIdentity covers both identity
// TestVolcanoProviderReconcileSchedulingGroupIdentity pins the contract between
// the LWS-level scheduling pass and the leader-pod pass across groupIdentity
// modes: both Ordinal and Hash defer replica PodGroup creation to the leader-pod
// pass (CreatePodGroupIfNotExists) while the leader pod is scheduling-gated.
func TestVolcanoProviderReconcileSchedulingGroupIdentity(t *testing.T) {
	ctx := context.Background()
	newLWS := func(identity leaderworkerset.GroupIdentityType) *leaderworkerset.LeaderWorkerSet {
		return &leaderworkerset.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default"},
			Spec: leaderworkerset.LeaderWorkerSetSpec{
				Replicas:      ptr.To[int32](2),
				GroupIdentity: identity,
				Scheduling:    &leaderworkerset.LeaderWorkerSetScheduling{},
				LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{
					Size: ptr.To[int32](2),
					WorkerTemplate: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker", Image: "worker:latest"}},
					}},
				},
			},
		}
	}

	for _, tc := range []struct {
		name     string
		identity leaderworkerset.GroupIdentityType
	}{
		{name: "ordinal defers PodGroups to the leader pods", identity: leaderworkerset.GroupIdentityOrdinal},
		{name: "hash defers PodGroups to the leader pods", identity: leaderworkerset.GroupIdentityHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lws := newLWS(tc.identity)
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws).Build()

			err := NewVolcanoProvider(fakeClient).ReconcileScheduling(ctx, lws, 2, "revision-1")
			assert.NoError(t, err)

			groups := &volcanov1beta1.PodGroupList{}
			assert.NoError(t, fakeClient.List(ctx, groups, client.InNamespace(lws.Namespace)))
			assert.Empty(t, groups.Items)
		})
	}
}

func TestVolcanoProviderCreatePodGroupIfNotExistsOwnership(t *testing.T) {
	ctx := context.Background()
	newLWS := func(identity leaderworkerset.GroupIdentityType, typedScheduling bool) *leaderworkerset.LeaderWorkerSet {
		lws := &leaderworkerset.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-lws", Namespace: "default", UID: "lws-uid-123"},
			Spec: leaderworkerset.LeaderWorkerSetSpec{
				Replicas:      ptr.To[int32](2),
				GroupIdentity: identity,
				LeaderWorkerTemplate: leaderworkerset.LeaderWorkerTemplate{
					Size: ptr.To[int32](2),
					WorkerTemplate: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker", Image: "worker:latest"}},
					}},
				},
			},
		}
		if typedScheduling {
			lws.Spec.Scheduling = &leaderworkerset.LeaderWorkerSetScheduling{}
		}
		return lws
	}

	// Hash groups never reuse a name, so an LWS-owned PodGroup would outlive its
	// group. The leader owns it instead and it is garbage collected with it.
	t.Run("hash identity with typed scheduling creates leader-owned PodGroup", func(t *testing.T) {
		lws := newLWS(leaderworkerset.GroupIdentityHash, true)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws).Build()
		provider := NewVolcanoProvider(fakeClient)

		leader := createTestLeaderPod("leader-hash", lws.Namespace, lws.Name, "hash123", "rev1")
		err := provider.CreatePodGroupIfNotExists(ctx, lws, leader)
		assert.NoError(t, err)

		pg := &volcanov1beta1.PodGroup{}
		err = fakeClient.Get(ctx, types.NamespacedName{Name: GetPodGroupName(lws.Name, "hash123", "rev1"), Namespace: lws.Namespace}, pg)
		assert.NoError(t, err)

		owner := metav1.GetControllerOf(pg)
		assert.NotNil(t, owner)
		assert.Equal(t, "Pod", owner.Kind)
		assert.Equal(t, leader.Name, owner.Name)
		assert.Equal(t, leader.UID, owner.UID)

		// Subsequent call succeeds idempotently.
		err = provider.CreatePodGroupIfNotExists(ctx, lws, leader)
		assert.NoError(t, err)
	})

	t.Run("hash identity accepts LWS-owned PodGroup from earlier releases", func(t *testing.T) {
		lws := newLWS(leaderworkerset.GroupIdentityHash, true)
		leader := createTestLeaderPod("leader-hash", lws.Namespace, lws.Name, "hash123", "rev1")
		pg := &volcanov1beta1.PodGroup{ObjectMeta: metav1.ObjectMeta{
			Name:            GetPodGroupName(lws.Name, "hash123", "rev1"),
			Namespace:       lws.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(lws, leaderworkerset.GroupVersion.WithKind("LeaderWorkerSet"))},
		}}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, pg).Build()
		provider := NewVolcanoProvider(fakeClient)

		assert.NoError(t, provider.CreatePodGroupIfNotExists(ctx, lws, leader))
	})

	t.Run("ordinal identity with typed scheduling creates leader-owned PodGroup", func(t *testing.T) {
		lws := newLWS(leaderworkerset.GroupIdentityOrdinal, true)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws).Build()
		provider := NewVolcanoProvider(fakeClient)

		err := provider.ReconcileScheduling(ctx, lws, 2, "rev1")
		assert.NoError(t, err)

		leader := createTestLeaderPod("leader-0", lws.Namespace, lws.Name, "0", "rev1")
		err = provider.CreatePodGroupIfNotExists(ctx, lws, leader)
		assert.NoError(t, err)

		pg := &volcanov1beta1.PodGroup{}
		err = fakeClient.Get(ctx, types.NamespacedName{Name: GetPodGroupName(lws.Name, "0", "rev1"), Namespace: lws.Namespace}, pg)
		assert.NoError(t, err)

		owner := metav1.GetControllerOf(pg)
		assert.NotNil(t, owner)
		assert.Equal(t, "Pod", owner.Kind)
		assert.Equal(t, leader.Name, owner.Name)
		assert.Equal(t, leader.UID, owner.UID)

		// Subsequent call succeeds idempotently.
		err = provider.CreatePodGroupIfNotExists(ctx, lws, leader)
		assert.NoError(t, err)
	})

	t.Run("ordinal identity accepts LWS-owned PodGroup from earlier releases", func(t *testing.T) {
		lws := newLWS(leaderworkerset.GroupIdentityOrdinal, true)
		leader := createTestLeaderPod("leader-0", lws.Namespace, lws.Name, "0", "rev1")
		pg := &volcanov1beta1.PodGroup{ObjectMeta: metav1.ObjectMeta{
			Name:            GetPodGroupName(lws.Name, "0", "rev1"),
			Namespace:       lws.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(lws, leaderworkerset.GroupVersion.WithKind("LeaderWorkerSet"))},
		}}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, pg).Build()
		provider := NewVolcanoProvider(fakeClient)

		assert.NoError(t, provider.CreatePodGroupIfNotExists(ctx, lws, leader))
	})

	t.Run("ordinal identity waits for stale LWS-owned PodGroup from previous LWS UID", func(t *testing.T) {
		lws := newLWS(leaderworkerset.GroupIdentityOrdinal, true)
		previousLWS := lws.DeepCopy()
		previousLWS.UID = "previous-lws-uid"
		leader := createTestLeaderPod("leader-0", lws.Namespace, lws.Name, "0", "rev1")
		pg := &volcanov1beta1.PodGroup{ObjectMeta: metav1.ObjectMeta{
			Name:            GetPodGroupName(lws.Name, "0", "rev1"),
			Namespace:       lws.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(previousLWS, leaderworkerset.GroupVersion.WithKind("LeaderWorkerSet"))},
		}}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, pg).Build()
		provider := NewVolcanoProvider(fakeClient)

		err := provider.CreatePodGroupIfNotExists(ctx, lws, leader)
		assert.Error(t, err)
		assert.NotErrorIs(t, err, ErrUnexpectedPodGroupOwner)
	})

	t.Run("ordinal identity rejects PodGroup owned by a different LWS name", func(t *testing.T) {
		lws := newLWS(leaderworkerset.GroupIdentityOrdinal, true)
		otherLWS := lws.DeepCopy()
		otherLWS.Name = "other-lws"
		otherLWS.UID = "other-lws-uid"
		leader := createTestLeaderPod("leader-0", lws.Namespace, lws.Name, "0", "rev1")
		pg := &volcanov1beta1.PodGroup{ObjectMeta: metav1.ObjectMeta{
			Name:            GetPodGroupName(lws.Name, "0", "rev1"),
			Namespace:       lws.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(otherLWS, leaderworkerset.GroupVersion.WithKind("LeaderWorkerSet"))},
		}}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, pg).Build()
		provider := NewVolcanoProvider(fakeClient)

		err := provider.CreatePodGroupIfNotExists(ctx, lws, leader)
		assert.ErrorIs(t, err, ErrUnexpectedPodGroupOwner)
	})

	t.Run("ordinal identity with typed scheduling waits for previous leader PodGroup GC and recreates", func(t *testing.T) {
		lws := newLWS(leaderworkerset.GroupIdentityOrdinal, true)
		leader := createTestLeaderPod("leader-0", lws.Namespace, lws.Name, "0", "rev1")
		previousLeader := leader.DeepCopy()
		previousLeader.UID = "previous-leader-uid"
		pgName := leader.Annotations[volcanov1beta1.KubeGroupNameAnnotationKey]
		stalePG := &volcanov1beta1.PodGroup{ObjectMeta: metav1.ObjectMeta{
			Name:            pgName,
			Namespace:       lws.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(previousLeader, corev1.SchemeGroupVersion.WithKind("Pod"))},
		}}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws, stalePG).Build()
		provider := NewVolcanoProvider(fakeClient)

		err := provider.CreatePodGroupIfNotExists(ctx, lws, leader)
		assert.Error(t, err)
		assert.NotErrorIs(t, err, ErrUnexpectedPodGroupOwner)

		assert.NoError(t, fakeClient.Delete(ctx, stalePG)) // Simulate owner-reference garbage collection.
		assert.NoError(t, provider.CreatePodGroupIfNotExists(ctx, lws, leader))

		var actualPG volcanov1beta1.PodGroup
		assert.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: pgName, Namespace: lws.Namespace}, &actualPG))
		owner := metav1.GetControllerOf(&actualPG)
		if assert.NotNil(t, owner) {
			assert.Equal(t, "Pod", owner.Kind)
			assert.Equal(t, leader.Name, owner.Name)
			assert.Equal(t, leader.UID, owner.UID)
		}
	})

	t.Run("legacy mode creates leader-pod-owned PodGroup", func(t *testing.T) {
		lws := newLWS(leaderworkerset.GroupIdentityOrdinal, false)
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(lws).Build()
		provider := NewVolcanoProvider(fakeClient)

		leader := createTestLeaderPod("leader-0", lws.Namespace, lws.Name, "0", "rev1")
		err := provider.CreatePodGroupIfNotExists(ctx, lws, leader)
		assert.NoError(t, err)

		pg := &volcanov1beta1.PodGroup{}
		err = fakeClient.Get(ctx, types.NamespacedName{Name: GetPodGroupName(lws.Name, "0", "rev1"), Namespace: lws.Namespace}, pg)
		assert.NoError(t, err)

		owner := metav1.GetControllerOf(pg)
		assert.NotNil(t, owner)
		assert.Equal(t, "Pod", owner.Kind)
		assert.Equal(t, leader.Name, owner.Name)
		assert.Equal(t, leader.UID, owner.UID)
	})
}
