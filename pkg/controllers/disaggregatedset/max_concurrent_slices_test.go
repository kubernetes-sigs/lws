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

package disaggregatedset

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	disaggv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/pkg/computedomain"
	"sigs.k8s.io/lws/pkg/features"
	disaggutils "sigs.k8s.io/lws/pkg/utils/disaggregatedset"
)

func setMaxConcurrentSlices(ds *disaggv1.DisaggregatedSet, limit *intstr.IntOrString) {
	if limit == nil {
		if ds.Spec.RolloutStrategy != nil {
			ds.Spec.RolloutStrategy.MaxConcurrentSlices = nil
		}
		return
	}
	if ds.Spec.RolloutStrategy == nil {
		ds.Spec.RolloutStrategy = &disaggv1.DisaggregatedSetRolloutStrategy{}
	}
	ds.Spec.RolloutStrategy.MaxConcurrentSlices = limit
}

func newMultiSliceDS(sliceCount int32, replicas [2]int32, surge, unavail [2]int, image string) *disaggv1.DisaggregatedSet {
	ds := newTwoRoleTestDisaggregatedSet(replicas, surge, unavail)
	ds.Spec.Slices = ptr.To(sliceCount)
	ds.Annotations = map[string]string{disaggv1.RevisionHashVersionAnnotationKey: disaggv1.RevisionHashVersion}
	for i := range ds.Spec.Roles {
		ds.Spec.Roles[i].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers = []corev1.Container{{Name: "worker", Image: image}}
	}
	return ds
}

func seedMultiSliceLWS(ds *disaggv1.DisaggregatedSet, revision string, replicas [2]int32, createdAt time.Time) []client.Object {
	sliceCount := int(disaggutils.GetSlices(ds))
	objects := make([]client.Object, 0, sliceCount*2)
	roles := testRoleNames()
	for s := range sliceCount {
		for i, name := range roles {
			lws := revisionLWS(revision, name, replicas[i], replicas[i], createdAt, replicas[i])
			lws.Name = disaggutils.GenerateName(ds.Name, s, revision, name)
			lws.UID = types.UID(lws.Name)
			lws.Labels[disaggv1.SliceLabelKey] = strconv.Itoa(s)
			lws.Status.UpdatedReplicas = replicas[i]
			objects = append(objects, lws)
		}
	}
	return objects
}

func setDSImage(ds *disaggv1.DisaggregatedSet, image string) string {
	for i := range ds.Spec.Roles {
		containers := ds.Spec.Roles[i].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers
		if len(containers) == 0 {
			ds.Spec.Roles[i].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers = []corev1.Container{{Name: "worker", Image: image}}
		} else {
			containers[0].Image = image
		}
	}
	return disaggutils.ComputeDisaggregatedSetRevision(ds)
}

func lwsRevisionsBySlice(t *testing.T, c client.Client) map[int]map[string]map[string]*leaderv1.LeaderWorkerSet {
	t.Helper()
	list := &leaderv1.LeaderWorkerSetList{}
	require.NoError(t, c.List(t.Context(), list))
	result := map[int]map[string]map[string]*leaderv1.LeaderWorkerSet{}
	for i := range list.Items {
		lws := &list.Items[i]
		if !lws.DeletionTimestamp.IsZero() {
			continue
		}
		s, err := strconv.Atoi(lws.Labels[disaggv1.SliceLabelKey])
		require.NoError(t, err)
		rev := lws.Labels[disaggv1.RevisionLabelKey]
		role := lws.Labels[disaggv1.RoleLabelKey]
		if result[s] == nil {
			result[s] = map[string]map[string]*leaderv1.LeaderWorkerSet{}
		}
		if result[s][rev] == nil {
			result[s][rev] = map[string]*leaderv1.LeaderWorkerSet{}
		}
		result[s][rev][role] = lws
	}
	return result
}

func syncAllLWSReady(t *testing.T, c client.Client) {
	t.Helper()
	list := &leaderv1.LeaderWorkerSetList{}
	require.NoError(t, c.List(t.Context(), list))
	for i := range list.Items {
		lws := &list.Items[i]
		if !lws.DeletionTimestamp.IsZero() {
			continue
		}
		r := getLWSReplicas(lws)
		if lws.Status.Replicas == r && lws.Status.ReadyReplicas == r && lws.Status.UpdatedReplicas == r {
			continue
		}
		lws.Status.Replicas = r
		lws.Status.ReadyReplicas = r
		lws.Status.UpdatedReplicas = r
		require.NoError(t, c.Status().Update(t.Context(), lws))
	}
}

func TestResolveMaxConcurrentSlices(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		slices      int
		limit       *intstr.IntOrString
		wantLimit   int
		wantLimited bool
	}{
		{name: "unset rolloutStrategy", slices: 4, limit: nil, wantLimit: 4, wantLimited: false},
		{name: "int 1 of 4", slices: 4, limit: ptr.To(intstr.FromInt32(1)), wantLimit: 1, wantLimited: true},
		{name: "int 2 of 4", slices: 4, limit: ptr.To(intstr.FromInt32(2)), wantLimit: 2, wantLimited: true},
		{name: "int greater than slices", slices: 3, limit: ptr.To(intstr.FromInt32(10)), wantLimit: 10, wantLimited: true},
		{name: "70% of 5 rounds down to 3", slices: 5, limit: ptr.To(intstr.FromString("70%")), wantLimit: 3, wantLimited: true},
		{name: "10% of 5 raises from 0 to 1", slices: 5, limit: ptr.To(intstr.FromString("10%")), wantLimit: 1, wantLimited: true},
		{name: "1% of 1 raises from 0 to 1", slices: 1, limit: ptr.To(intstr.FromString("1%")), wantLimit: 1, wantLimited: true},
		{name: "50% of 4 resolves to 2", slices: 4, limit: ptr.To(intstr.FromString("50%")), wantLimit: 2, wantLimited: true},
		{name: "100% of 5 resolves to 5", slices: 5, limit: ptr.To(intstr.FromString("100%")), wantLimit: 5, wantLimited: true},
		{name: "defensive fallback for 0", slices: 4, limit: ptr.To(intstr.FromInt32(0)), wantLimit: 1, wantLimited: true},
		{name: "defensive fallback for 0%", slices: 4, limit: ptr.To(intstr.FromString("0%")), wantLimit: 1, wantLimited: true},
		{name: "defensive fallback for malformed", slices: 4, limit: ptr.To(intstr.FromString("bad")), wantLimit: 1, wantLimited: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds := &disaggv1.DisaggregatedSet{}
			setMaxConcurrentSlices(ds, tc.limit)
			got, limited := resolveMaxConcurrentSlices(ds, tc.slices)
			require.Equal(t, tc.wantLimit, got)
			require.Equal(t, tc.wantLimited, limited)
		})
	}
}

func TestMaxConcurrentSlicesOrderedAdmissionAndSlotRelease(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		slices    int32
		limit     *intstr.IntOrString
		wantLimit int
	}{
		{name: "int 1 of 4", slices: 4, limit: ptr.To(intstr.FromInt32(1)), wantLimit: 1},
		{name: "int 2 of 4", slices: 4, limit: ptr.To(intstr.FromInt32(2)), wantLimit: 2},
		{name: "50% of 4", slices: 4, limit: ptr.To(intstr.FromString("50%")), wantLimit: 2},
		{name: "70% of 5 rounds down to 3", slices: 5, limit: ptr.To(intstr.FromString("70%")), wantLimit: 3},
		{name: "10% of 5 raises to 1", slices: 5, limit: ptr.To(intstr.FromString("10%")), wantLimit: 1},
		{name: "unset rolls all in parallel", slices: 4, limit: nil, wantLimit: 4},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ds := newMultiSliceDS(tc.slices, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
			setMaxConcurrentSlices(ds, tc.limit)
			rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)
			objs := append([]client.Object{ds}, seedMultiSliceLWS(ds, rev0, [2]int32{2, 2}, time.Unix(1, 0))...)
			c := newTestClient(objs...)

			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
			rev1 := setDSImage(ds, "img:v1")
			require.NotEqual(t, rev0, rev1)
			require.NoError(t, c.Update(t.Context(), ds))

			r := newTestReconciler(c)
			r.Record = &events.FakeRecorder{}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

			admittedOrder := []int{}
			seenAdmitted := map[int]bool{}
			maxActiveObserved := 0

			for step := range 120 {
				_, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err, "step %d", step)

				bySlice := lwsRevisionsBySlice(t, c)
				active := 0
				allDone := true
				for s := range int(tc.slices) {
					revs := bySlice[s]
					_, hasOld := revs[rev0]
					_, hasNew := revs[rev1]
					if hasNew && !seenAdmitted[s] {
						seenAdmitted[s] = true
						admittedOrder = append(admittedOrder, s)
					}
					if hasOld && hasNew {
						active++
					}
					if hasOld || !hasNew {
						allDone = false
					}
				}
				require.LessOrEqual(t, active, tc.wantLimit, "step %d: active slices %d exceeded limit %d", step, active, tc.wantLimit)
				maxActiveObserved = max(maxActiveObserved, active)

				if allDone {
					break
				}
				syncAllLWSReady(t, c)
			}

			// Verify every slice converged and was admitted in ascending index order.
			wantOrder := make([]int, int(tc.slices))
			for i := range int(tc.slices) {
				wantOrder[i] = i
			}
			require.Equal(t, wantOrder, admittedOrder, "slices must be admitted in ascending slice index order")
			require.Equal(t, tc.wantLimit, maxActiveObserved, "concurrency limit should be fully utilized")

			// Verify Available=True once all slices finish.
			syncAllLWSReady(t, c)
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
			avail := meta.FindStatusCondition(ds.Status.Conditions, string(disaggv1.DisaggregatedSetAvailable))
			require.NotNil(t, avail)
			require.Equal(t, metav1.ConditionTrue, avail.Status)
			require.Equal(t, "AllRolesReady", avail.Reason)
		})
	}
}

func TestMaxConcurrentSlicesIgnoresTerminatingLWS(t *testing.T) {
	t.Parallel()
	ds := newMultiSliceDS(3, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
	setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
	rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)
	objs := append([]client.Object{ds}, seedMultiSliceLWS(ds, rev0, [2]int32{2, 2}, time.Unix(1, 0))...)

	// Attach a finalizer to slice 0's old LWS objects so they remain present with
	// DeletionTimestamp != nil after cleanupDrainedLWS deletes them.
	for _, obj := range objs {
		if lws, ok := obj.(*leaderv1.LeaderWorkerSet); ok && lws.Labels[disaggv1.SliceLabelKey] == "0" {
			lws.Finalizers = []string{"test.lws.io/hold-deletion"}
		}
	}
	c := newTestClient(objs...)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
	rev1 := setDSImage(ds, "img:v1")
	require.NoError(t, c.Update(t.Context(), ds))

	r := newTestReconciler(c)
	r.Record = &events.FakeRecorder{}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

	// Drive slice 0 to completion (marking its old LWS objects for deletion).
	slice0OldTerminating := false
	for range 30 {
		res, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		syncAllLWSReady(t, c)

		list := &leaderv1.LeaderWorkerSetList{}
		require.NoError(t, c.List(t.Context(), list))
		terminatingCount := 0
		for i := range list.Items {
			lws := &list.Items[i]
			if lws.Labels[disaggv1.SliceLabelKey] == "0" && lws.Labels[disaggv1.RevisionLabelKey] == rev0 && !lws.DeletionTimestamp.IsZero() {
				terminatingCount++
			}
		}
		if terminatingCount == 2 {
			slice0OldTerminating = true
			require.NotZero(t, res.RequeueAfter, "completing slice 0 while slices wait must schedule a prompt wakeup")
			break
		}
	}
	require.True(t, slice0OldTerminating, "slice 0 old LWS objects should remain terminating due to finalizer")

	// Next reconcile must admit slice 1 immediately despite slice 0's terminating old LWSs.
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	bySlice := lwsRevisionsBySlice(t, c)
	require.Contains(t, bySlice[1], rev1, "slice 1 must be admitted while slice 0 old LWS objects are terminating")
	require.NotContains(t, bySlice[2], rev1, "slice 2 must still wait while slice 1 holds the single slot")
}

func TestWaitingGroupsCanaryResumesAfterScaleToZero(t *testing.T) {
	t.Parallel()
	counts := [2]int32{4, 4}
	ds := newMultiSliceDS(2, counts, [2]int{1, 1}, [2]int{}, "img:a")
	setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
	setCanaryPercent(ds, 25)
	allowCanaryScaling(ds)
	old := disaggutils.ComputeDisaggregatedSetRevision(ds)
	objects := seedMultiSliceLWS(ds, old, counts, time.Unix(1, 0))
	target := setDSImage(ds, "img:b")
	c := newTestClient(append(objects, ds)...)
	r := newTestReconciler(c)
	r.Record = &events.FakeRecorder{}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}
	tick := func() {
		t.Helper()
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
	}
	setDemand := func(n int32) {
		t.Helper()
		require.NoError(t, c.Get(t.Context(), req.NamespacedName, ds))
		for i := range ds.Spec.Roles {
			ds.Spec.Roles[i].Spec.Replicas = ptr.To(n)
		}
		require.Equal(t, target, disaggutils.ComputeDisaggregatedSetRevision(ds))
		require.NoError(t, c.Update(t.Context(), ds))
	}

	// Keep the first slice's new groups unready so the other slice has not started.
	for range 16 {
		tick()
		lws := lwsRevisionsBySlice(t, c)[0][target][testRolePrefill]
		if lws != nil && getLWSReplicas(lws) > 0 {
			break
		}
	}
	bySlice := lwsRevisionsBySlice(t, c)
	require.NotNil(t, bySlice[0][target][testRolePrefill])
	require.Positive(t, getLWSReplicas(bySlice[0][target][testRolePrefill]))
	require.NotContains(t, bySlice[1], target)

	for _, n := range []int32{0, 4} {
		setDemand(n)
		for range 40 {
			tick()
			syncAllLWSReady(t, c)
		}
		bySlice = lwsRevisionsBySlice(t, c)
		for s := range 2 {
			for _, role := range testRoleNames() {
				a, b := bySlice[s][old][role], bySlice[s][target][role]
				require.NotNil(t, a, "slice %d role %s lost its baseline at demand %d", s, role, n)
				require.NotNil(t, b)
				require.Equal(t, [2]int32{n * 3 / 4, n / 4}, [2]int32{getLWSReplicas(a), getLWSReplicas(b)}, "slice %d role %s", s, role)
			}
		}
	}
}

func TestMaxConcurrentSlicesWaitingScalingPolicy(t *testing.T) {
	t.Parallel()
	type policyCase struct {
		name                                  string
		initial, updated                      [2]int32
		scaleUpPolicy, scaleDownPolicy        disaggv1.RolloutScalingPolicy
		wantWaitingPrefill, wantWaitingDecode int32
	}
	cases := []policyCase{
		{
			name:               "Deferred holds both scale-up and scale-down",
			initial:            [2]int32{4, 4},
			updated:            [2]int32{8, 2},
			scaleUpPolicy:      disaggv1.RolloutScalingDeferred,
			scaleDownPolicy:    disaggv1.RolloutScalingDeferred,
			wantWaitingPrefill: 4, wantWaitingDecode: 4,
		},
		{
			name:               "Immediate scale-up only scales increased role on waiting slice",
			initial:            [2]int32{4, 4},
			updated:            [2]int32{8, 2},
			scaleUpPolicy:      disaggv1.RolloutScalingImmediate,
			scaleDownPolicy:    disaggv1.RolloutScalingDeferred,
			wantWaitingPrefill: 8, wantWaitingDecode: 4,
		},
		{
			name:               "Immediate scale-down only scales decreased role on waiting slice",
			initial:            [2]int32{4, 4},
			updated:            [2]int32{8, 2},
			scaleUpPolicy:      disaggv1.RolloutScalingDeferred,
			scaleDownPolicy:    disaggv1.RolloutScalingImmediate,
			wantWaitingPrefill: 4, wantWaitingDecode: 2,
		},
		{
			name:               "Immediate both scales both directions on waiting slice",
			initial:            [2]int32{4, 4},
			updated:            [2]int32{8, 2},
			scaleUpPolicy:      disaggv1.RolloutScalingImmediate,
			scaleDownPolicy:    disaggv1.RolloutScalingImmediate,
			wantWaitingPrefill: 8, wantWaitingDecode: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ds := newMultiSliceDS(3, tc.initial, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
			setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
			ds.Spec.ScalingPolicy = &disaggv1.DisaggregatedSetScalingPolicy{
				ScaleUpDuringRollout:   tc.scaleUpPolicy,
				ScaleDownDuringRollout: tc.scaleDownPolicy,
			}
			rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)
			objs := append([]client.Object{ds}, seedMultiSliceLWS(ds, rev0, tc.initial, time.Unix(1, 0))...)
			c := newTestClient(objs...)

			// Combined template + replica change.
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
			rev1 := setDSImage(ds, "img:v1")
			ds.Spec.Roles[0].Spec.Replicas = ptr.To(tc.updated[0])
			ds.Spec.Roles[1].Spec.Replicas = ptr.To(tc.updated[1])
			require.NoError(t, c.Update(t.Context(), ds))

			r := newTestReconciler(c)
			r.Record = &events.FakeRecorder{}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

			// First reconcile admits slice 0 (creating v1) and holds slices 1 and 2 on v0.
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)

			bySlice := lwsRevisionsBySlice(t, c)
			require.Contains(t, bySlice[0], rev1, "slice 0 must be admitted")
			for _, s := range []int{1, 2} {
				require.NotContains(t, bySlice[s], rev1, "waiting slice %d must not create target revision", s)
				prefill := bySlice[s][rev0][testRolePrefill]
				decode := bySlice[s][rev0][testRoleDecode]
				require.EqualValues(t, tc.wantWaitingPrefill, getLWSReplicas(prefill), "slice %d prefill", s)
				require.EqualValues(t, tc.wantWaitingDecode, getLWSReplicas(decode), "slice %d decode", s)
				prefillInitial, ok := disaggutils.GetInitialReplicas(prefill)
				require.True(t, ok)
				require.EqualValues(t, tc.wantWaitingPrefill, prefillInitial, "slice %d prefill initial-replicas", s)
				decodeInitial, ok := disaggutils.GetInitialReplicas(decode)
				require.True(t, ok)
				require.EqualValues(t, tc.wantWaitingDecode, decodeInitial, "slice %d decode initial-replicas", s)
			}

			// Drive the full rollout to completion and verify final replicas on rev1.
			for range 120 {
				_, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err)
				syncAllLWSReady(t, c)
				bySlice = lwsRevisionsBySlice(t, c)
				done := true
				for s := range 3 {
					if _, hasOld := bySlice[s][rev0]; hasOld {
						done = false
					}
					if _, hasNew := bySlice[s][rev1]; !hasNew {
						done = false
					}
				}
				if done {
					break
				}
			}
			// One final reconcile in steady state converges Deferred scale-down too.
			_, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			bySlice = lwsRevisionsBySlice(t, c)
			for s := range 3 {
				require.NotContains(t, bySlice[s], rev0)
				require.EqualValues(t, tc.updated[0], getLWSReplicas(bySlice[s][rev1][testRolePrefill]))
				require.EqualValues(t, tc.updated[1], getLWSReplicas(bySlice[s][rev1][testRoleDecode]))
			}
		})
	}
}

func TestMaxConcurrentSlicesWaitingSubRolesLayoutFreezeAndScaling(t *testing.T) {
	t.Parallel()

	newSubRoleSliceSetup := func(t *testing.T, withSubRoles bool, initialSubRoles map[string]int) (client.Client, *disaggv1.DisaggregatedSet, string, *subRoleFixture) {
		t.Helper()
		ds := newDSWithRoles("ds")
		ds.Spec.Slices = ptr.To[int32](2)
		ds.Annotations = map[string]string{disaggv1.RevisionHashVersionAnnotationKey: disaggv1.RevisionHashVersion}
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		role := disaggv1.DisaggregatedRoleSpec{
			Name: "model",
			LeaderWorkerSetTemplateSpec: leaderv1.LeaderWorkerSetTemplateSpec{
				Spec: leaderv1.LeaderWorkerSetSpec{
					Replicas: ptr.To[int32](4),
					LeaderWorkerTemplate: leaderv1.LeaderWorkerTemplate{
						Size:           ptr.To[int32](3),
						WorkerTemplate: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "img:v0"}}}},
					},
				},
			},
		}
		if withSubRoles {
			role.Spec.Replicas = nil
			for _, name := range []string{"a", "b"} {
				role.SubRoles = append(role.SubRoles, disaggv1.DisaggregatedSubRoleSpec{Name: name, Replicas: ptr.To(int32(initialSubRoles[name]))})
			}
		}
		ds.Spec.Roles = []disaggv1.DisaggregatedRoleSpec{role}
		rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)

		base := newTestClient(ds)
		c := interceptor.NewClient(base, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID(types.UID(obj.GetName() + "-uid"))
				}
				return cl.Create(ctx, obj, opts...)
			},
		})
		manager := NewLeaderWorkerSetManager(c)

		var slice1 *subRoleFixture
		children := []string{"a", "a", "b", "b"}
		if !withSubRoles {
			children = []string{"", "", "", ""}
		}
		for s := range 2 {
			name := disaggutils.GenerateName(ds.Name, s, rev0, "model")
			lws := &leaderv1.LeaderWorkerSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:            name,
					Namespace:       ds.Namespace,
					UID:             types.UID(fmt.Sprintf("uid-slice-%d", s)),
					Generation:      1,
					Labels:          disaggutils.GenerateLabels(ds.Name, s, rev0, "model"),
					Annotations:     map[string]string{disaggv1.InitialReplicasAnnotationKey: "4"},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, disaggv1.GroupVersion.WithKind("DisaggregatedSet"))},
				},
				Spec: leaderv1.LeaderWorkerSetSpec{
					Replicas:             ptr.To[int32](4),
					LeaderWorkerTemplate: role.Spec.LeaderWorkerTemplate,
				},
				Status: leaderv1.LeaderWorkerSetStatus{
					ObservedGeneration: 1,
					Replicas:           4,
					ReadyReplicas:      4,
					UpdatedReplicas:    4,
				},
			}
			if withSubRoles {
				setSubRoleJSON(lws, subRoleReplicasAnnotation, initialSubRoles)
				setSubRoleJSON(lws, disaggv1.InitialSubRoleReplicasAnnotationKey, initialSubRoles)
			}
			require.NoError(t, c.Create(t.Context(), lws))

			childFixture := &subRoleFixture{t: t, ds: ds, lws: lws, manager: manager, nativeClient: c, identity: leaderv1.GroupIdentityOrdinal}
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:            name,
					Namespace:       ds.Namespace,
					UID:             types.UID(name + "-sts"),
					Generation:      1,
					Labels:          map[string]string{leaderv1.SetNameLabelKey: name},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(lws, leaderv1.GroupVersion.WithKind("LeaderWorkerSet"))},
				},
				Spec:   appsv1.StatefulSetSpec{Replicas: ptr.To[int32](4)},
				Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, Replicas: 4},
			}
			require.NoError(t, c.Create(t.Context(), sts))
			for idx, child := range children {
				childFixture.createGroup(sts, idx, child)
			}
			if s == 1 {
				slice1 = childFixture
			}
		}
		return c, ds, rev0, slice1
	}

	t.Run("draining sub-roles before admission does not start the target", func(t *testing.T) {
		c, ds, _, _ := newSubRoleSliceSetup(t, true, map[string]int{"a": 2, "b": 2})
		setCanaryPercent(ds, 25)
		allowCanaryScaling(ds)
		for i := range ds.Spec.Roles[0].SubRoles {
			ds.Spec.Roles[0].SubRoles[i].Replicas = ptr.To[int32](0)
		}
		target := setDSImage(ds, "img:new")
		desired := resolveDesiredReplicasByRole(ds, nil)
		r := newTestReconciler(c)
		exec := r.createRollingUpdateExecutor()
		ctx := t.Context()
		for range 4 {
			objects, err := r.LWSManager.ListForSlice(ctx, ds, 1, "")
			require.NoError(t, err)
			w := groupLWSBySlice(objects, 2, target)[1]
			require.Nil(t, w.new)
			require.Equal(t, sliceWaiting, r.classifySlice(ctx, exec, ds, 1, w, desired, nil), "a local resize must not claim a rollout slot")
			_, err = r.reconcileWaitingSlice(ctx, exec, ds, 1, target, w, desired)
			require.NoError(t, err)
		}
		stored, err := r.LWSManager.ListForSlice(ctx, ds, 1, "")
		require.NoError(t, err)
		require.Len(t, stored, 1)
		require.Equal(t, "true", stored[0].Annotations[canaryStableAnnotation])
	})

	t.Run("same subRoles layout scales in Immediate direction on waiting slice", func(t *testing.T) {
		t.Parallel()
		c, ds, rev0, slice1 := newSubRoleSliceSetup(t, true, map[string]int{"a": 2, "b": 2})
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		ds.Spec.ScalingPolicy = &disaggv1.DisaggregatedSetScalingPolicy{
			ScaleUpDuringRollout:   disaggv1.RolloutScalingImmediate,
			ScaleDownDuringRollout: disaggv1.RolloutScalingDeferred,
		}
		ds.Spec.Roles[0].SubRoles = []disaggv1.DisaggregatedSubRoleSpec{
			{Name: "a", Replicas: ptr.To[int32](4)},
			{Name: "b", Replicas: ptr.To[int32](1)},
		}
		ds.Spec.Roles[0].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image = "img:v1"
		rev1 := disaggutils.ComputeDisaggregatedSetRevision(ds)
		require.NotEqual(t, rev0, rev1)
		require.NoError(t, c.Update(t.Context(), ds))

		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		// Two reconciles: syncSubRoles persists initial counts first, then issued/Spec.
		for range 2 {
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)})
			require.NoError(t, err)
		}

		bySlice := lwsRevisionsBySlice(t, c)
		require.Contains(t, bySlice[0], rev1, "slice 0 must be admitted")
		require.NotContains(t, bySlice[1], rev1, "slice 1 must wait")

		got := &leaderv1.LeaderWorkerSet{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(slice1.lws), got))
		issued, err := subRoleCounts(got, subRoleReplicasAnnotation)
		require.NoError(t, err)
		require.Equal(t, map[string]int{"a": 4, "b": 2}, issued, "Immediate scale-up applies to a while Deferred holds b")
		require.EqualValues(t, 6, getLWSReplicas(got))
	})

	t.Run("in-flight subRolePlan finishes on waiting slice even under Deferred scaling", func(t *testing.T) {
		t.Parallel()
		c, ds, rev0, slice1 := newSubRoleSliceSetup(t, true, map[string]int{"a": 2, "b": 2})

		// Seed an already-accepted sub-role reassignment plan on slice 1 (for example,
		// started right before the rollout began) while ScalingPolicy stays Deferred.
		lws1 := &leaderv1.LeaderWorkerSet{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(slice1.lws), lws1))
		setSubRoleJSON(lws1, subRolePlanAnnotation, map[string]int{"a": 3, "b": 1})
		require.NoError(t, c.Update(t.Context(), lws1))

		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		ds.Spec.Roles[0].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image = "img:v1"
		rev1 := disaggutils.ComputeDisaggregatedSetRevision(ds)
		require.NotEqual(t, rev0, rev1)
		require.NoError(t, c.Update(t.Context(), ds))

		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		for range 3 {
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)})
			require.NoError(t, err)
		}

		bySlice := lwsRevisionsBySlice(t, c)
		require.Contains(t, bySlice[0], rev1, "slice 0 must be admitted")
		require.NotContains(t, bySlice[1], rev1, "slice 1 must wait")

		got := &leaderv1.LeaderWorkerSet{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(slice1.lws), got))
		require.Empty(t, got.Annotations[subRolePlanAnnotation], "accepted subRolePlan must complete on waiting slice under Deferred")
		issued, err := subRoleCounts(got, subRoleReplicasAnnotation)
		require.NoError(t, err)
		require.Equal(t, map[string]int{"a": 3, "b": 1}, issued)
	})

	for _, policy := range []disaggv1.RolloutScalingPolicy{disaggv1.RolloutScalingImmediate, disaggv1.RolloutScalingDeferred} {
		t.Run(fmt.Sprintf("external replica change on waiting slice under %s scaling", policy), func(t *testing.T) {
			t.Parallel()
			c, ds, rev0, slice1 := newSubRoleSliceSetup(t, true, map[string]int{"a": 2, "b": 2})
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
			ds.Spec.ScalingPolicy = &disaggv1.DisaggregatedSetScalingPolicy{ScaleUpDuringRollout: policy, ScaleDownDuringRollout: policy}
			ds.Spec.Roles[0].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image = "img:v1"
			rev1 := disaggutils.ComputeDisaggregatedSetRevision(ds)
			require.NotEqual(t, rev0, rev1)
			require.NoError(t, c.Update(t.Context(), ds))

			got := &leaderv1.LeaderWorkerSet{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(slice1.lws), got))
			got.Spec.Replicas = ptr.To[int32](5)
			require.NoError(t, c.Update(t.Context(), got))

			r := newTestReconciler(c)
			r.Record = &events.FakeRecorder{}
			for range 2 {
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)})
				require.NoError(t, err)
			}

			bySlice := lwsRevisionsBySlice(t, c)
			require.Contains(t, bySlice[0], rev1, "slice 0 must be admitted")
			require.NotContains(t, bySlice[1], rev1, "slice 1 must wait")

			// Like an ordinary role, a waiting role keeps its replicas while scaling is deferred.
			want := int32(5)
			if policy == disaggv1.RolloutScalingImmediate {
				want = 4
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(slice1.lws), got))
			require.EqualValues(t, want, getLWSReplicas(got))
			require.JSONEq(t, `{"a":2,"b":2}`, got.Annotations[subRoleReplicasAnnotation])
		})
	}

	layoutChanges := []struct {
		name         string
		startSubRole bool
		newSubRoles  []disaggv1.DisaggregatedSubRoleSpec
		newReplicas  *int32
	}{
		{
			name:         "renamed subRole freezes waiting slice",
			startSubRole: true,
			newSubRoles:  []disaggv1.DisaggregatedSubRoleSpec{{Name: "a", Replicas: ptr.To[int32](4)}, {Name: "c", Replicas: ptr.To[int32](4)}},
		},
		{
			name:         "added subRole freezes waiting slice",
			startSubRole: true,
			newSubRoles:  []disaggv1.DisaggregatedSubRoleSpec{{Name: "a", Replicas: ptr.To[int32](4)}, {Name: "b", Replicas: ptr.To[int32](4)}, {Name: "c", Replicas: ptr.To[int32](2)}},
		},
		{
			name:         "removed subRole freezes waiting slice",
			startSubRole: true,
			newSubRoles:  []disaggv1.DisaggregatedSubRoleSpec{{Name: "a", Replicas: ptr.To[int32](6)}},
		},
		{
			name:         "dropped all subRoles freezes waiting slice",
			startSubRole: true,
			newSubRoles:  nil,
			newReplicas:  ptr.To[int32](8),
		},
		{
			name:         "unpartitioned to subRoles freezes waiting slice",
			startSubRole: false,
			newSubRoles:  []disaggv1.DisaggregatedSubRoleSpec{{Name: "a", Replicas: ptr.To[int32](4)}, {Name: "b", Replicas: ptr.To[int32](4)}},
		},
	}

	for _, tc := range layoutChanges {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, ds, rev0, slice1 := newSubRoleSliceSetup(t, tc.startSubRole, map[string]int{"a": 2, "b": 2})
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
			allowCanaryScaling(ds) // Immediate in both directions!
			ds.Spec.Roles[0].SubRoles = tc.newSubRoles
			ds.Spec.Roles[0].Spec.Replicas = tc.newReplicas
			ds.Spec.Roles[0].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image = "img:v1"
			rev1 := disaggutils.ComputeDisaggregatedSetRevision(ds)
			require.NotEqual(t, rev0, rev1)
			require.NoError(t, c.Update(t.Context(), ds))

			beforeLWS := &leaderv1.LeaderWorkerSet{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(slice1.lws), beforeLWS))
			beforeLabels := map[string]string{}
			for _, group := range slice1.observe().Groups {
				for _, pod := range group.Pods {
					beforeLabels[pod.Name] = pod.Labels[disaggv1.SubRoleLabelKey]
				}
			}

			r := newTestReconciler(c)
			r.Record = &events.FakeRecorder{}
			for range 2 {
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)})
				require.NoError(t, err)
			}

			bySlice := lwsRevisionsBySlice(t, c)
			require.Contains(t, bySlice[0], rev1, "slice 0 must be admitted")
			require.NotContains(t, bySlice[1], rev1, "slice 1 must wait")

			afterLWS := &leaderv1.LeaderWorkerSet{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(slice1.lws), afterLWS))
			require.Equal(t, beforeLWS.Spec.Replicas, afterLWS.Spec.Replicas, "waiting slice replicas must stay frozen")
			require.Equal(t, beforeLWS.Annotations, afterLWS.Annotations, "waiting slice annotations must stay frozen")
			for _, group := range slice1.observe().Groups {
				for _, pod := range group.Pods {
					require.Equal(t, beforeLabels[pod.Name], pod.Labels[disaggv1.SubRoleLabelKey], "running old-revision Pod %s must not be relabeled", pod.Name)
				}
			}
		})
	}
}

func TestMaxConcurrentSlicesMidRolloutDynamics(t *testing.T) {
	t.Parallel()

	t.Run("stuck slice holds slot without automatic rollback", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(3, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)
		c := newTestClient(append([]client.Object{ds}, seedMultiSliceLWS(ds, rev0, [2]int32{2, 2}, time.Unix(1, 0))...)...)

		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		rev1 := setDSImage(ds, "img:v1-bad")
		require.NoError(t, c.Update(t.Context(), ds))

		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

		// Repeated reconciles without marking rev1 Ready keep slice 0 stuck in its slot.
		for range 5 {
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
		}
		bySlice := lwsRevisionsBySlice(t, c)
		require.Contains(t, bySlice[0], rev0)
		require.Contains(t, bySlice[0], rev1)
		require.EqualValues(t, 1, getLWSReplicas(bySlice[0][rev1][testRolePrefill]), "slice 0 surged and stays waiting for readiness")
		require.NotContains(t, bySlice[1], rev1, "slice 1 must remain blocked behind stuck slice 0")
		require.NotContains(t, bySlice[2], rev1, "slice 2 must remain blocked behind stuck slice 0")
	})

	t.Run("revert rolls back only started slices and leaves waiting slices untouched", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(4, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)
		c := newTestClient(append([]client.Object{ds}, seedMultiSliceLWS(ds, rev0, [2]int32{2, 2}, time.Unix(1, 0))...)...)

		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		rev1 := setDSImage(ds, "img:v1")
		require.NoError(t, c.Update(t.Context(), ds))

		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

		// Finish slice 0 on v1, and start slice 1 on v1 (mid-rollout v0+v1), while slices 2 and 3 wait on v0.
		for range 40 {
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			bySlice := lwsRevisionsBySlice(t, c)
			if _, s0Old := bySlice[0][rev0]; !s0Old {
				if _, s1New := bySlice[1][rev1]; s1New && getLWSReplicas(bySlice[1][rev1][testRolePrefill]) > 0 {
					break
				}
			}
			syncAllLWSReady(t, c)
		}
		bySlice := lwsRevisionsBySlice(t, c)
		require.NotContains(t, bySlice[0], rev0, "slice 0 finished v1")
		require.Contains(t, bySlice[1], rev0, "slice 1 is mid-rollout")
		require.Contains(t, bySlice[1], rev1, "slice 1 is mid-rollout")
		require.NotContains(t, bySlice[2], rev1, "slice 2 is waiting on v0")
		require.NotContains(t, bySlice[3], rev1, "slice 3 is waiting on v0")

		// Revert templates back to v0.
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		require.Equal(t, rev0, setDSImage(ds, "img:v0"))
		require.NoError(t, c.Update(t.Context(), ds))

		// Slice 1 (already mid-rollout v0+v1) keeps its slot and rolls back first;
		// slice 0 (only v1) waits until slice 1 finishes; slices 2 and 3 stay untouched.
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		bySlice = lwsRevisionsBySlice(t, c)
		require.NotContains(t, bySlice[0], rev0, "slice 0 must wait while slice 1 holds the single slot rolling back")
		require.Contains(t, bySlice[2], rev0)
		require.NotContains(t, bySlice[2], rev1)
		require.Contains(t, bySlice[3], rev0)
		require.NotContains(t, bySlice[3], rev1)

		// Finish full rollback to v0.
		for range 60 {
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			syncAllLWSReady(t, c)
			bySlice = lwsRevisionsBySlice(t, c)
			active := 0
			done := true
			for s := range 4 {
				_, has0 := bySlice[s][rev0]
				_, has1 := bySlice[s][rev1]
				if has0 && has1 {
					active++
				}
				if has1 || !has0 {
					done = false
				}
			}
			require.LessOrEqual(t, active, 1, "rollback must respect maxConcurrentSlices")
			if done {
				break
			}
		}
		bySlice = lwsRevisionsBySlice(t, c)
		for s := range 4 {
			require.Contains(t, bySlice[s], rev0)
			require.NotContains(t, bySlice[s], rev1)
		}
	})

	t.Run("newer revision mid-rollout keeps active slice slot and queues finished slices", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(4, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)
		c := newTestClient(append([]client.Object{ds}, seedMultiSliceLWS(ds, rev0, [2]int32{2, 2}, time.Unix(1, 0))...)...)

		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		rev1 := setDSImage(ds, "img:v1")
		require.NoError(t, c.Update(t.Context(), ds))

		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

		// Let slice 0 finish v1 and slice 1 start rolling v0 -> v1.
		for range 40 {
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			bySlice := lwsRevisionsBySlice(t, c)
			if _, s0Old := bySlice[0][rev0]; !s0Old {
				if _, s1New := bySlice[1][rev1]; s1New {
					break
				}
			}
			syncAllLWSReady(t, c)
		}

		// Update to v2 while slice 1 has both v0 and v1.
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		rev2 := setDSImage(ds, "img:v2")
		require.NoError(t, c.Update(t.Context(), ds))

		admittedForV2 := []int{}
		seenV2 := map[int]bool{}
		for range 120 {
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			bySlice := lwsRevisionsBySlice(t, c)
			active := 0
			allDone := true
			for s := range 4 {
				if _, has2 := bySlice[s][rev2]; has2 && !seenV2[s] {
					seenV2[s] = true
					admittedForV2 = append(admittedForV2, s)
				}
				if len(bySlice[s]) > 1 {
					active++
				}
				if len(bySlice[s]) != 1 || bySlice[s][rev2] == nil {
					allDone = false
				}
			}
			require.LessOrEqual(t, active, 1, "active slices must never exceed 1")
			if allDone {
				break
			}
			syncAllLWSReady(t, c)
		}
		// Slice 1 kept its slot first; then slice 0 rejoined the queue ahead of 2 and 3.
		require.Equal(t, []int{1, 0, 2, 3}, admittedForV2)
	})

	t.Run("stale-cache creation race does not over-admit on rapid v0 -> v1 -> v2", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(3, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)

		dsV1 := ds.DeepCopy()
		rev1 := setDSImage(dsV1, "img:v1")

		// Slice 0 is already on v1; slices 1 and 2 are on v0.
		baseObjs := []client.Object{dsV1.DeepCopy()}
		for _, role := range testRoleNames() {
			s0 := revisionLWS(rev1, role, 2, 2, time.Unix(2, 0), 2)
			s0.Name = disaggutils.GenerateName(ds.Name, 0, rev1, role)
			s0.UID = types.UID(s0.Name)
			s0.Labels[disaggv1.SliceLabelKey] = "0"
			baseObjs = append(baseObjs, s0)
			for _, s := range []int{1, 2} {
				old := revisionLWS(rev0, role, 2, 2, time.Unix(1, 0), 2)
				old.Name = disaggutils.GenerateName(ds.Name, s, rev0, role)
				old.UID = types.UID(old.Name)
				old.Labels[disaggv1.SliceLabelKey] = strconv.Itoa(s)
				baseObjs = append(baseObjs, old)
			}
		}
		cachedObjs := make([]client.Object, len(baseObjs))
		for i, obj := range baseObjs {
			cachedObjs[i] = obj.DeepCopyObject().(client.Object)
		}

		base := interceptor.NewClient(newTestClient(baseObjs...), interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID(types.UID(obj.GetName()))
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		cached := newTestClient(cachedObjs...)
		r := newTestReconciler(base)
		r.Record = &events.FakeRecorder{}
		r.LWSManager.reader = cached
		r.LWSManager.pending = testPendingWrites(cached)
		// Mark existing LWS UIDs as already taken over so slice 1 proceeds straight to Create.
		r.LWSManager.pending.initialized = map[types.UID]client.ObjectKey{}
		for _, obj := range baseObjs {
			if lws, ok := obj.(*leaderv1.LeaderWorkerSet); ok {
				r.LWSManager.pending.initialized[lws.UID] = client.ObjectKeyFromObject(ds)
			}
		}

		fakeClock := clocktesting.NewFakeClock(time.Unix(100, 0))
		r.LWSManager.clock = fakeClock
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}
		// Reconcile 1 (target v1): slice 1 is admitted and creates ds-1-v1-* in base,
		// NOT YET delivered to cached!
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		require.Contains(t, lwsRevisionsBySlice(t, base)[1], rev1, "slice 1 created v1 in API server")
		require.NotContains(t, lwsRevisionsBySlice(t, cached)[1], rev1, "informer cache has not observed slice 1 v1 yet")

		// Rapid template update v1 -> v2 arrives BEFORE ds-1-v1-* enters cached!
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		rev2 := setDSImage(ds, "img:v2")
		require.NoError(t, base.Update(t.Context(), ds))

		// Reconcile 2 (target v2): even after >1 minute with slice 1's creation
		// still unobserved (NotFound in cache), the reservation must not expire
		// and slice 0 must NOT be admitted alongside slice 1.
		fakeClock.Step(61 * time.Second)
		_, err = r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		baseBySlice := lwsRevisionsBySlice(t, base)
		require.NotContains(t, baseBySlice[0], rev2, "slice 0 must NOT be over-admitted while slice 1 has an unobserved creation")
		require.NotContains(t, baseBySlice[2], rev2, "slice 2 must NOT be over-admitted")

		// Verify forget cleans up pending creates when the DS disappears.
		r.LWSManager.pending.forget(client.ObjectKeyFromObject(ds))
		require.Empty(t, r.LWSManager.pending.creates)
	})

	t.Run("admission snapshot includes creates cleared after initial LIST", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(3, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)

		dsV1 := ds.DeepCopy()
		rev1 := setDSImage(dsV1, "img:v1")

		baseObjs := []client.Object{dsV1.DeepCopy()}
		for _, role := range testRoleNames() {
			s0 := revisionLWS(rev1, role, 2, 2, time.Unix(2, 0), 2)
			s0.Name = disaggutils.GenerateName(ds.Name, 0, rev1, role)
			s0.UID = types.UID(s0.Name)
			s0.Labels[disaggv1.SliceLabelKey] = "0"
			baseObjs = append(baseObjs, s0)
			for _, s := range []int{1, 2} {
				old := revisionLWS(rev0, role, 2, 2, time.Unix(1, 0), 2)
				old.Name = disaggutils.GenerateName(ds.Name, s, rev0, role)
				old.UID = types.UID(old.Name)
				old.Labels[disaggv1.SliceLabelKey] = strconv.Itoa(s)
				baseObjs = append(baseObjs, old)
			}
		}
		cachedObjs := make([]client.Object, len(baseObjs))
		for i, obj := range baseObjs {
			cachedObjs[i] = obj.DeepCopyObject().(client.Object)
		}

		base := interceptor.NewClient(newTestClient(baseObjs...), interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID(types.UID(obj.GetName()))
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		cached := newTestClient(cachedObjs...)
		deliverAfterInitialList := false
		delivered := false
		racingReader := interceptor.NewClient(cached, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				err := c.List(ctx, list, opts...)
				if err != nil || !deliverAfterInitialList || delivered {
					return err
				}
				if _, isLWS := list.(*leaderv1.LeaderWorkerSetList); !isLWS {
					return nil
				}
				// Deliver slice 1's v1 children into the informer cache right after
				// Reconcile's initial LIST snapshot returns, before syncMaxUnavailable
				// calls pending.observed and clears pending.creates.
				delivered = true
				for _, lws := range lwsRevisionsBySlice(t, base)[1][rev1] {
					copyObj := lws.DeepCopy()
					copyObj.ResourceVersion = ""
					if createErr := cached.Create(ctx, copyObj); createErr != nil {
						return createErr
					}
				}
				return nil
			},
		})

		r := newTestReconciler(base)
		r.Record = &events.FakeRecorder{}
		r.LWSManager.reader = racingReader
		r.LWSManager.pending = testPendingWrites(racingReader)
		r.LWSManager.pending.initialized = map[types.UID]client.ObjectKey{}
		for _, obj := range baseObjs {
			if lws, ok := obj.(*leaderv1.LeaderWorkerSet); ok {
				r.LWSManager.pending.initialized[lws.UID] = client.ObjectKeyFromObject(ds)
			}
		}

		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}
		// Reconcile 1 (target v1): creates slice 1 v1 in base while cached lags.
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		require.Contains(t, lwsRevisionsBySlice(t, base)[1], rev1)
		require.NotContains(t, lwsRevisionsBySlice(t, cached)[1], rev1)

		// Switch to v2 and deliver slice 1's v1 LWS right after initial LIST.
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		rev2 := setDSImage(ds, "img:v2")
		require.NoError(t, base.Update(t.Context(), ds))
		deliverAfterInitialList = true

		_, err = r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		require.True(t, delivered)
		baseBySlice := lwsRevisionsBySlice(t, base)
		require.NotContains(t, baseBySlice[0], rev2, "slice 0 must NOT start v2 when slice 1 v1 arrived after initial LIST")
		require.NotContains(t, baseBySlice[2], rev2, "slice 2 must NOT start v2")
		require.Contains(t, baseBySlice[1], rev2, "slice 1 must keep the single rollout slot")
	})

	t.Run("unlimited DisaggregatedSet does not accumulate pending creates", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(3, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		c := newTestClient(ds)
		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		r.LWSManager.pending = testPendingWrites(c)

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)})
		require.NoError(t, err)
		require.Empty(t, r.LWSManager.pending.creates, "unset maxConcurrentSlices must not accumulate pending.creates entries")
	})

	t.Run("deleting a recently created LWS clears its pending create entry", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(3, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		c := newTestClient(ds)
		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		r.LWSManager.pending = testPendingWrites(c)

		rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)
		role := &ds.Spec.Roles[0]
		require.NoError(t, r.LWSManager.Create(t.Context(), ds, role, 1, rev0, 2, nil))
		require.NotEmpty(t, r.LWSManager.pending.creates)

		lwsName := disaggutils.GenerateName(ds.Name, 1, rev0, role.Name)
		created := &leaderv1.LeaderWorkerSet{}
		require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: ds.Namespace, Name: lwsName}, created))
		require.NoError(t, r.LWSManager.deleteInForeground(t.Context(), created))

		// Immediately after deletion, slice 1 must not be falsely flagged as
		// having a pending rollout creation.
		pending := r.LWSManager.pending.pendingRolloutSlices(t.Context(), ds.UID)
		require.False(t, pending.Has("1"), "deleted LWS must not retain a pending-create slot reservation")
		require.Empty(t, r.LWSManager.pending.creates)
	})

	t.Run("externally deleted superseded canary child clears reservation and unblocks later slices", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(2, [2]int32{4, 4}, [2]int{2, 2}, [2]int{0, 0}, "img:A")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		setCanaryPercent(ds, 50)
		ds.Spec.RolloutStrategy.Canary.Dimension = disaggv1.CanaryDimensionGroups
		revA := disaggutils.ComputeDisaggregatedSetRevision(ds)

		seedObjs := append([]client.Object{ds}, seedMultiSliceLWS(ds, revA, [2]int32{4, 4}, time.Unix(1, 0))...)
		c := interceptor.NewClient(newTestClient(seedObjs...), interceptor.Funcs{
			Create: func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetUID() == "" {
					obj.SetUID(types.UID(obj.GetName()))
				}
				return cli.Create(ctx, obj, opts...)
			},
		})
		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		r.LWSManager.pending = testPendingWrites(c)
		r.LWSManager.pending.initialized = map[types.UID]client.ObjectKey{}
		for _, obj := range seedObjs {
			if lws, ok := obj.(*leaderv1.LeaderWorkerSet); ok {
				r.LWSManager.pending.initialized[lws.UID] = client.ObjectKeyFromObject(ds)
			}
		}

		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}
		// Step 1: update A -> B and reconcile once so slice 0 creates its zero-replica B children.
		require.NoError(t, c.Get(t.Context(), req.NamespacedName, ds))
		revB := setDSImage(ds, "img:B")
		require.NoError(t, c.Update(t.Context(), ds))
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		bChildren := lwsRevisionsBySlice(t, c)[0][revB]
		require.Len(t, bChildren, 2, "slice 0 must create both zero-replica B children")
		require.Len(t, r.LWSManager.pending.creates, 2)

		// Step 2: externally delete slice 0's B children before the next reconcile, then switch to C.
		for _, lws := range bChildren {
			require.NoError(t, c.Delete(t.Context(), lws))
		}
		require.NoError(t, c.Get(t.Context(), req.NamespacedName, ds))
		revC := setDSImage(ds, "img:C")
		require.NoError(t, c.Update(t.Context(), ds))

		// Step 3: reconcile with readiness simulation; slice 0 settles at A=2/C=2,
		// clears the superseded deleted-B reservations once C is observed, and
		// slice 1 proceeds to its Ready A=2/C=2 hold.
		settled := false
		for range 60 {
			_, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			syncAllLWSReady(t, c)
			bySlice := lwsRevisionsBySlice(t, c)
			bothAtHold := true
			for s := range 2 {
				for _, role := range testRoleNames() {
					lwsA := bySlice[s][revA][role]
					lwsC := bySlice[s][revC][role]
					if lwsA == nil || lwsC == nil ||
						getLWSReplicas(lwsA) != 2 || lwsA.Status.ReadyReplicas != 2 ||
						getLWSReplicas(lwsC) != 2 || lwsC.Status.ReadyReplicas != 2 {
						bothAtHold = false
					}
				}
			}
			require.NoError(t, c.Get(t.Context(), req.NamespacedName, ds))
			if bothAtHold && ds.Status.Canary != nil && ds.Status.Canary.Settled {
				settled = true
				break
			}
		}
		require.True(t, settled, "slice 1 must not stall on deleted superseded B reservations")
		require.Empty(t, r.LWSManager.pending.creates)
	})

	t.Run("observeEvent clears pending create on matching UID and ignores stale UID", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(2, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		cached := newTestClient(ds)
		pending := testPendingWrites(cached)

		lws := &leaderv1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ds.Namespace,
				Name:      "ds-0-revC-prefill",
				UID:       "uid-new",
			},
		}
		pending.recordCreate(ds, 0, lws)

		stale := lws.DeepCopy()
		stale.UID = "uid-old"
		pending.observeEvent(stale)
		require.True(t, pending.pendingRolloutSlices(t.Context(), ds.UID).Has("0"), "event for an older UID must not clear a newer creation")

		pending.observeEvent(lws)
		require.Empty(t, pending.creates, "matching watch event must clear pending create even when object is already gone from cache")
		require.Empty(t, pending.pendingRolloutSlices(t.Context(), ds.UID))

		pending.forget(client.ObjectKeyFromObject(ds))
		require.Empty(t, pending.observedSeq)
	})

	t.Run("raising admits more slices immediately and lowering lets active slices finish", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(4, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)
		c := newTestClient(append([]client.Object{ds}, seedMultiSliceLWS(ds, rev0, [2]int32{2, 2}, time.Unix(1, 0))...)...)

		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		rev1 := setDSImage(ds, "img:v1")
		require.NoError(t, c.Update(t.Context(), ds))

		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

		// Limit 1 -> only slice 0 starts.
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		bySlice := lwsRevisionsBySlice(t, c)
		require.Contains(t, bySlice[0], rev1)
		require.NotContains(t, bySlice[1], rev1)

		// Raise limit 1 -> 3: slices 1 and 2 are admitted right away, slice 3 waits.
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(3)))
		require.NoError(t, c.Update(t.Context(), ds))
		_, err = r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		bySlice = lwsRevisionsBySlice(t, c)
		require.Contains(t, bySlice[0], rev1)
		require.Contains(t, bySlice[1], rev1)
		require.Contains(t, bySlice[2], rev1)
		require.NotContains(t, bySlice[3], rev1)

		// Lower limit 3 -> 1: slices 0, 1, 2 keep rolling (not paused), while slice 3
		// waits until ALL 3 finish and active drops below 1.
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		require.NoError(t, c.Update(t.Context(), ds))

		// Advance one step: all 3 already-rolling slices grow rev1 while slice 3 waits.
		_, err = r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		bySlice = lwsRevisionsBySlice(t, c)
		for _, s := range []int{0, 1, 2} {
			require.Greater(t, getLWSReplicas(bySlice[s][rev1][testRolePrefill]), int32(0), "active slice %d must continue without pausing", s)
		}
		require.NotContains(t, bySlice[3], rev1, "slice 3 must wait while active slices >= 1")

		// Finish slices 0, 1, 2, then slice 3 is admitted and finishes.
		for range 60 {
			syncAllLWSReady(t, c)
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			bySlice = lwsRevisionsBySlice(t, c)
			if len(bySlice[3]) == 1 && bySlice[3][rev1] != nil {
				break
			}
		}
		bySlice = lwsRevisionsBySlice(t, c)
		for s := range 4 {
			require.NotContains(t, bySlice[s], rev0)
			require.Contains(t, bySlice[s], rev1)
		}
	})

	t.Run("adding slices starts directly on target without consuming a slot and removing slices deletes them", func(t *testing.T) {
		t.Parallel()
		ds := newMultiSliceDS(2, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)
		c := newTestClient(append([]client.Object{ds}, seedMultiSliceLWS(ds, rev0, [2]int32{2, 2}, time.Unix(1, 0))...)...)

		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		rev1 := setDSImage(ds, "img:v1")
		require.NoError(t, c.Update(t.Context(), ds))

		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

		// Slice 0 starts rolling; slice 1 waits.
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		bySlice := lwsRevisionsBySlice(t, c)
		require.Contains(t, bySlice[0], rev1)
		require.NotContains(t, bySlice[1], rev1)

		// Add slices 2 and 3 while slice 0 holds the only rollout slot.
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		ds.Spec.Slices = ptr.To[int32](4)
		require.NoError(t, c.Update(t.Context(), ds))

		// Two reconciles: create empty v1 LWSs on slices 2 and 3, then scale them to 2.
		for range 2 {
			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
		}
		bySlice = lwsRevisionsBySlice(t, c)
		require.NotContains(t, bySlice[1], rev1, "waiting slice 1 must still wait behind slice 0")
		for _, s := range []int{2, 3} {
			require.NotContains(t, bySlice[s], rev0)
			require.Contains(t, bySlice[s], rev1, "new slice %d must start directly on target revision", s)
			require.EqualValues(t, 2, getLWSReplicas(bySlice[s][rev1][testRolePrefill]), "new slice %d must scale without waiting for a slot", s)
		}

		// Remove slice 3.
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		ds.Spec.Slices = ptr.To[int32](3)
		require.NoError(t, c.Update(t.Context(), ds))
		_, err = r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		bySlice = lwsRevisionsBySlice(t, c)
		require.Empty(t, bySlice[3], "removed slice 3 must be deleted")
		require.Contains(t, bySlice[2], rev1, "retained slice 2 stays intact")
	})
}

func TestMaxConcurrentSlicesAutoComputeDomain(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.AutoComputeDomain, true)

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, leaderv1.AddToScheme(scheme))
	require.NoError(t, disaggv1.AddToScheme(scheme))
	require.NoError(t, computedomain.AddToScheme(scheme))

	gpuRes := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			computedomain.NvidiaGPUResourceName: resource.MustParse("4"),
		},
	}
	ds := newMultiSliceDS(3, [2]int32{2, 2}, [2]int{1, 1}, [2]int{0, 0}, "img:v0")
	ds.Annotations[disaggv1.AutoComputeDomainAnnotationKey] = leaderv1.AutoComputeDomainEnabled
	setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
	for i := range ds.Spec.Roles {
		ds.Spec.Roles[i].Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Resources = gpuRes
	}
	rev0 := disaggutils.ComputeDisaggregatedSetRevision(ds)

	objs := append([]client.Object{ds}, seedMultiSliceLWS(ds, rev0, [2]int32{2, 2}, time.Unix(1, 0))...)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&corev1.Pod{}, computedomain.PodClaimTemplateIndex, computedomain.PodClaimTemplateNames).
		WithObjects(objs...).
		WithStatusSubresource(&disaggv1.DisaggregatedSet{}, &leaderv1.LeaderWorkerSet{}).
		Build()

	// Seed existing v0 ComputeDomains for all 3 slices.
	for s := range 3 {
		require.NoError(t, computedomain.EnsureSliceComputeDomain(t.Context(), c, ds, s, rev0, true))
	}

	// Update template to v1 and also plant a stray unreferenced v1 ComputeDomain on
	// waiting slice 1 to confirm CleanupDisaggregatedSetComputeDomains removes it.
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
	rev1 := setDSImage(ds, "img:v1")
	require.NoError(t, c.Update(t.Context(), ds))
	require.NoError(t, computedomain.EnsureSliceComputeDomain(t.Context(), c, ds, 1, rev1, false))

	r := newTestReconciler(c)
	r.Scheme = scheme
	r.Record = &events.FakeRecorder{}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	// Slice 0 (admitted) must have a v1 ComputeDomain; waiting slices 1 and 2 must NOT.
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: ds.Namespace, Name: computedomain.SliceComputeDomainName(ds, 0, rev1)}, &computedomain.ComputeDomain{}))
	for _, s := range []int{1, 2} {
		err := c.Get(t.Context(), types.NamespacedName{Namespace: ds.Namespace, Name: computedomain.SliceComputeDomainName(ds, s, rev1)}, &computedomain.ComputeDomain{})
		require.True(t, apierrors.IsNotFound(err), "waiting slice %d must not have target-revision ComputeDomain, got err=%v", s, err)
		// Existing v0 ComputeDomains on waiting slices must remain intact.
		require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: ds.Namespace, Name: computedomain.SliceComputeDomainName(ds, s, rev0)}, &computedomain.ComputeDomain{}))
	}

	// Finish slice 0 -> slice 1 is admitted and gets its v1 ComputeDomain; slice 2 still waits.
	for range 30 {
		syncAllLWSReady(t, c)
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		if _, has1 := lwsRevisionsBySlice(t, c)[1][rev1]; has1 {
			break
		}
	}
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: ds.Namespace, Name: computedomain.SliceComputeDomainName(ds, 1, rev1)}, &computedomain.ComputeDomain{}))
	err = c.Get(t.Context(), types.NamespacedName{Namespace: ds.Namespace, Name: computedomain.SliceComputeDomainName(ds, 2, rev1)}, &computedomain.ComputeDomain{})
	require.True(t, apierrors.IsNotFound(err), "slice 2 must still not have v1 ComputeDomain while waiting")
}

func TestMaxConcurrentSlicesWithCanarySlices(t *testing.T) {
	t.Parallel()

	newRunner := func(t *testing.T, sliceCount int) (*disaggv1.DisaggregatedSet, client.WithWatch, *DisaggregatedSetReconciler, ctrl.Request, string, func(*testing.T, string, int32, string, []int) string) {
		t.Helper()
		ds := newMultiSliceDS(int32(sliceCount), [2]int32{2, 2}, [2]int{2, 2}, [2]int{0, 0}, "img:A")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		setCanaryPercent(ds, 0)
		ds.Spec.RolloutStrategy.Canary.Dimension = disaggv1.CanaryDimensionSlices
		revA := disaggutils.ComputeDisaggregatedSetRevision(ds)

		c := newTestClient(append([]client.Object{ds}, seedMultiSliceLWS(ds, revA, [2]int32{2, 2}, time.Unix(1, 0))...)...)
		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

		// Helper: drive a Slices canary phase to settlement while asserting at most
		// 1 slice is actively changing at any step, and CanaryHeld stays false until
		// every slice settles.
		runSlicesPhase := func(t *testing.T, label string, percent int32, image string, expectedTargetSlices []int) string {
			t.Helper()
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
			setCanaryPercent(ds, percent)
			if percent >= 0 && percent < 100 {
				ds.Spec.RolloutStrategy.Canary.Dimension = disaggv1.CanaryDimensionSlices
			}
			targetRev := setDSImage(ds, image)
			require.NoError(t, c.Update(t.Context(), ds))

			// Track the order in which slices first grow replicas on targetRev.
			startedOrder := []int{}
			alreadyAtTarget := map[int]bool{}
			initialBySlice := lwsRevisionsBySlice(t, c)
			for s := range sliceCount {
				if targetLWS := initialBySlice[s][targetRev]; targetLWS != nil && getLWSReplicas(targetLWS[testRolePrefill]) == 2 {
					alreadyAtTarget[s] = true
				}
			}

			settled := false
			for step := range 200 {
				_, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err, "%s step %d", label, step)

				bySlice := lwsRevisionsBySlice(t, c)
				moving := 0
				allAtGoal := true
				for s := range sliceCount {
					wantOnTarget := slices.Contains(expectedTargetSlices, s)
					targetReplicas := int32(0)
					targetReady := int32(0)
					if m := bySlice[s][targetRev]; m != nil {
						targetReplicas = getLWSReplicas(m[testRolePrefill])
						targetReady = m[testRolePrefill].Status.ReadyReplicas
					}
					if targetReplicas > 0 && !alreadyAtTarget[s] && !slices.Contains(startedOrder, s) {
						startedOrder = append(startedOrder, s)
					}
					otherReplicas := int32(0)
					otherCount := 0
					for rev, roles := range bySlice[s] {
						if rev == targetRev {
							continue
						}
						otherCount++
						otherReplicas += getLWSReplicas(roles[testRolePrefill])
					}
					if wantOnTarget {
						if targetReplicas != 2 || targetReady != 2 || otherReplicas != 0 {
							allAtGoal = false
						}
						if percent < 0 || percent == 100 {
							if otherCount > 0 {
								allAtGoal = false
							}
						}
						if targetReplicas > 0 && (targetReplicas != 2 || targetReady != 2 || otherReplicas != 0) {
							moving++
						}
					} else {
						if targetReplicas != 0 || otherReplicas != 2 {
							allAtGoal = false
						}
					}
				}
				require.LessOrEqual(t, moving, 1, "%s step %d: moving slices %d exceeded limit 1", label, step, moving)

				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
				if !allAtGoal && percent >= 0 && percent < 100 {
					if ds.Status.Canary != nil {
						require.False(t, ds.Status.Canary.Settled, "%s step %d: CanaryHeld must remain false while slices are still rolling or waiting", label, step)
					}
				}

				if allAtGoal {
					if percent >= 0 && percent < 100 {
						if ds.Status.Canary != nil && ds.Status.Canary.Settled {
							settled = true
							break
						}
					} else {
						avail := meta.FindStatusCondition(ds.Status.Conditions, string(disaggv1.DisaggregatedSetAvailable))
						if avail != nil && avail.Status == metav1.ConditionTrue && ds.Status.Canary == nil {
							settled = true
							break
						}
					}
				}
				syncAllLWSReady(t, c)
			}
			require.True(t, settled, "%s did not settle", label)

			// Verify newly rolled slices started strictly in ascending index order.
			expectedNew := []int{}
			for _, s := range expectedTargetSlices {
				if !alreadyAtTarget[s] {
					expectedNew = append(expectedNew, s)
				}
			}
			require.Equal(t, expectedNew, startedOrder, "%s: slices must roll in ascending order", label)
			return targetRev
		}
		return ds, c, r, req, revA, runSlicesPhase
	}

	t.Run("progression revision change and rollback", func(t *testing.T) {
		t.Parallel()
		_, c, _, _, revA, runSlicesPhase := newRunner(t, 8)

		// 0%: all slices stay on A and settle at CanaryHeld.
		runSlicesPhase(t, "0% A->B", 0, "img:B", nil)

		// 0 -> 25%: selected slices 0, 1 roll one at a time while 2..7 stay on A.
		runSlicesPhase(t, "25% A->B", 25, "img:B", []int{0, 1})

		// 25 -> 50%: slices 0, 1 stay settled at 0 slots; slices 2, 3 roll one at a time.
		runSlicesPhase(t, "50% A->B", 50, "img:B", []int{0, 1, 2, 3})

		// B -> C while held at 50%: slices 0..3 roll B -> C one at a time; 4..7 stay on A.
		revC := runSlicesPhase(t, "50% B->C", 50, "img:C", []int{0, 1, 2, 3})
		bySlice := lwsRevisionsBySlice(t, c)
		for s := range 4 {
			require.Contains(t, bySlice[s], revA, "baseline A template retained on selected slice %d", s)
			require.EqualValues(t, 0, getLWSReplicas(bySlice[s][revA][testRolePrefill]))
			require.Contains(t, bySlice[s], revC)
		}

		// Git rollback to A (restore A templates and omit canary.percent): slices 4..7
		// clean up drained C without holding slots; slices 0..3 roll back one at a time.
		runSlicesPhase(t, "rollback C->A", -1, "img:A", []int{0, 1, 2, 3, 4, 5, 6, 7})
	})

	t.Run("finalize cleans up drained baseline without holding slot", func(t *testing.T) {
		t.Parallel()
		ds, c, r, req, revA, runSlicesPhase := newRunner(t, 4)

		// Start a fresh 50% Slices canary A -> D, then finalize 50 -> 100 and verify
		// zero-replica canary-stable A LWSs on slices 0..1 clean up immediately without
		// holding rollout slots while slices 2..3 roll one at a time.
		runSlicesPhase(t, "50% A->D", 50, "img:D", []int{0, 1})

		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		setCanaryPercent(ds, 100)
		revD := disaggutils.ComputeDisaggregatedSetRevision(ds)
		require.NoError(t, c.Update(t.Context(), ds))

		// First reconcile at 100%: slices 0..1 must immediately clean up zero-replica A
		// WITHOUT blocking slice 2 from starting its rollout!
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		bySlice := lwsRevisionsBySlice(t, c)
		for s := range 2 {
			require.NotContains(t, bySlice[s], revA, "slice %d zero-replica baseline must clean up immediately without holding a slot", s)
		}
		require.Greater(t, getLWSReplicas(bySlice[2][revD][testRolePrefill]), int32(0), "slice 2 must start immediately while 0..1 clean up")
		require.EqualValues(t, 0, getLWSReplicas(bySlice[3][revD][testRolePrefill]), "slice 3 must wait while slice 2 rolls")

		// Finish finalization 50 -> 100 (slices 2, 3 one at a time).
		runSlicesPhase(t, "100% finalize A->D", 100, "img:D", []int{0, 1, 2, 3})
	})
}

func TestMaxConcurrentSlicesWithCanaryGroups(t *testing.T) {
	t.Parallel()
	const sliceCount = 4

	newRunner := func(t *testing.T) (*disaggv1.DisaggregatedSet, client.WithWatch, func(*testing.T, string, int32, string, int32, int32, int32, bool)) {
		t.Helper()
		ds := newMultiSliceDS(sliceCount, [2]int32{4, 4}, [2]int{2, 2}, [2]int{0, 0}, "img:A")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		setCanaryPercent(ds, 0)
		ds.Spec.RolloutStrategy.Canary.Dimension = disaggv1.CanaryDimensionGroups
		revA := disaggutils.ComputeDisaggregatedSetRevision(ds)

		c := newTestClient(append([]client.Object{ds}, seedMultiSliceLWS(ds, revA, [2]int32{4, 4}, time.Unix(1, 0))...)...)
		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

		runGroupsPhase := func(t *testing.T, label string, percent int32, image string, desiredReplicas int32, wantOld, wantTarget int32, expectOrder bool) {
			t.Helper()
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
			setCanaryPercent(ds, percent)
			if percent >= 0 && percent < 100 {
				ds.Spec.RolloutStrategy.Canary.Dimension = disaggv1.CanaryDimensionGroups
			}
			for i := range ds.Spec.Roles {
				ds.Spec.Roles[i].Spec.Replicas = ptr.To(desiredReplicas)
			}
			targetRev := setDSImage(ds, image)
			require.NoError(t, c.Update(t.Context(), ds))

			initialTargetBySlice := make([]int32, sliceCount)
			initialBySlice := lwsRevisionsBySlice(t, c)
			for s := range sliceCount {
				if m := initialBySlice[s][targetRev]; m != nil {
					initialTargetBySlice[s] = getLWSReplicas(m[testRolePrefill])
				}
			}

			movedOrder := []int{}
			settled := false
			for step := range 250 {
				_, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err, "%s step %d", label, step)

				bySlice := lwsRevisionsBySlice(t, c)
				moving := 0
				allAtGoal := true
				for s := range sliceCount {
					targetSpec, targetReady := int32(0), int32(0)
					if m := bySlice[s][targetRev]; m != nil {
						targetSpec = getLWSReplicas(m[testRolePrefill])
						targetReady = m[testRolePrefill].Status.ReadyReplicas
					}
					if targetSpec != initialTargetBySlice[s] && !slices.Contains(movedOrder, s) {
						movedOrder = append(movedOrder, s)
					}
					otherSpec, otherReady := int32(0), int32(0)
					otherCount := 0
					for rev, roles := range bySlice[s] {
						if rev == targetRev {
							continue
						}
						otherCount++
						otherSpec += getLWSReplicas(roles[testRolePrefill])
						otherReady += roles[testRolePrefill].Status.ReadyReplicas
					}
					sliceAtGoal := targetSpec == wantTarget && targetReady == wantTarget && otherSpec == wantOld && otherReady == wantOld
					if percent < 0 || percent == 100 {
						sliceAtGoal = sliceAtGoal && otherCount == 0
					}
					if !sliceAtGoal {
						allAtGoal = false
						// A slice is actively moving if it has already moved away from its
						// pre-phase state or is surging/loading.
						if targetSpec != initialTargetBySlice[s] || targetReady != targetSpec {
							moving++
						}
					}
				}
				require.LessOrEqual(t, moving, 1, "%s step %d: moving slices %d exceeded limit 1", label, step, moving)

				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
				if !allAtGoal && percent >= 0 && percent < 100 {
					if ds.Status.Canary != nil {
						require.False(t, ds.Status.Canary.Settled, "%s step %d: CanaryHeld must stay false until all slices settle", label, step)
					}
				}

				if allAtGoal {
					if percent >= 0 && percent < 100 {
						if ds.Status.Canary != nil && ds.Status.Canary.Settled {
							settled = true
							break
						}
					} else {
						avail := meta.FindStatusCondition(ds.Status.Conditions, string(disaggv1.DisaggregatedSetAvailable))
						if avail != nil && avail.Status == metav1.ConditionTrue && ds.Status.Canary == nil {
							settled = true
							break
						}
					}
				}
				syncAllLWSReady(t, c)
			}
			require.True(t, settled, "%s did not settle", label)
			if expectOrder {
				require.Equal(t, []int{0, 1, 2, 3}, movedOrder, "%s: slices must move in ascending index order", label)
			}
		}
		return ds, c, runGroupsPhase
	}

	t.Run("progression scale up and finalize", func(t *testing.T) {
		t.Parallel()
		ds, c, runGroupsPhase := newRunner(t)

		// 0%: all slices hold at A=4, B=0 and settle.
		runGroupsPhase(t, "0% A->B", 0, "img:B", 4, 4, 0, false)

		// 0 -> 25%: moves slices 0, 1, 2, 3 one at a time to A=3, B=1.
		runGroupsPhase(t, "25% A->B", 25, "img:B", 4, 3, 1, true)

		// 25 -> 50%: moves slices 0, 1, 2, 3 one at a time to A=2, B=2 even though all
		// slices already hold both A and B LWS objects.
		runGroupsPhase(t, "50% A->B", 50, "img:B", 4, 2, 2, true)

		// B -> C while held at 50%: moves slices 0, 1, 2, 3 one at a time to A=2, C=2.
		runGroupsPhase(t, "50% B->C", 50, "img:C", 4, 2, 2, true)

		// Simultaneous promotion (50 -> 75%) and Immediate scale-up (4 -> 8): A=2, C=6.
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
		allowCanaryScaling(ds)
		require.NoError(t, c.Update(t.Context(), ds))
		runGroupsPhase(t, "75% scale-up 4->8", 75, "img:C", 8, 2, 6, true)

		// Finalization 75 -> 100%: moves slices 0, 1, 2, 3 one at a time to A=0, C=8.
		runGroupsPhase(t, "100% finalize C", 100, "img:C", 8, 0, 8, true)
	})

	t.Run("direct 50 percent and rollback", func(t *testing.T) {
		t.Parallel()
		_, _, runGroupsPhase := newRunner(t)

		// Start a fresh 50% Groups canary A -> D (skipping 0%), then Git rollback to A
		// (omitting canary.percent): verify both pace 1 slice at a time.
		runGroupsPhase(t, "direct 50% A->D", 50, "img:D", 4, 2, 2, true)
		runGroupsPhase(t, "rollback D->A", -1, "img:A", 4, 0, 4, true)
	})
}

func TestMaxConcurrentSlicesHotPathAvoidsRedundantReads(t *testing.T) {
	t.Parallel()
	const sliceCount = 4
	ds := newMultiSliceDS(sliceCount, [2]int32{4, 4}, [2]int{1, 1}, [2]int{0, 0}, "img:A")
	setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
	setCanaryPercent(ds, 50)
	ds.Spec.RolloutStrategy.Canary.Dimension = disaggv1.CanaryDimensionGroups
	revA := disaggutils.ComputeDisaggregatedSetRevision(ds)
	revB := setDSImage(ds, "img:B")

	objects := []client.Object{ds}
	for _, obj := range seedMultiSliceLWS(ds, revA, [2]int32{3, 3}, time.Unix(1, 0)) {
		lws := obj.(*leaderv1.LeaderWorkerSet)
		lws.Annotations[canaryStableAnnotation] = "true"
		setInitialReplicasAnnotation(lws, 4)
		lws.Annotations[canaryDemandAnnotation] = `{"":4}`
		objects = append(objects, lws)
	}
	for _, obj := range seedMultiSliceLWS(ds, revB, [2]int32{1, 1}, time.Unix(2, 0)) {
		lws := obj.(*leaderv1.LeaderWorkerSet)
		setInitialReplicasAnnotation(lws, 4)
		objects = append(objects, lws)
	}

	sliceListCalls := map[string]int{}
	baseClient := newTestClient(objects...)
	wrapped := interceptor.NewClient(baseClient, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, isLWS := list.(*leaderv1.LeaderWorkerSetList); isLWS {
				var lo client.ListOptions
				for _, opt := range opts {
					opt.ApplyToList(&lo)
				}
				if lo.LabelSelector != nil {
					if reqs, selectable := lo.LabelSelector.Requirements(); selectable {
						for _, req := range reqs {
							if req.Key() == disaggv1.SliceLabelKey {
								for s := range req.Values() {
									sliceListCalls[s]++
								}
							}
						}
					}
				}
			}
			return c.List(ctx, list, opts...)
		},
	})

	r := newTestReconciler(wrapped)
	r.Record = &events.FakeRecorder{}
	observeCalls := map[string]int{}
	baseObserve := r.LWSManager.observeReadiness
	r.LWSManager.observeReadiness = func(ctx context.Context, sets []*leaderv1.LeaderWorkerSet) (rolloutReadiness, error) {
		for _, lws := range sets {
			observeCalls[lws.Name]++
		}
		return baseObserve(ctx, sets)
	}

	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)})
	require.NoError(t, err)

	for _, waitingSlice := range []string{"1", "2", "3"} {
		require.Zero(t, sliceListCalls[waitingSlice], "waiting slice %s without GroupIdentityHash must not trigger ListForSlice", waitingSlice)
	}
	for _, role := range testRoleNames() {
		for _, rev := range []string{revA, revB} {
			name := disaggutils.GenerateName(ds.Name, 0, rev, role)
			require.Equal(t, 1, observeCalls[name], "admitted canary LWS %s must be observed once per reconcile", name)
		}
	}
}

func TestMaxConcurrentSlicesDecreasingCanaryPercentPacesRestoration(t *testing.T) {
	t.Parallel()

	t.Run("Slices canary 50 to 0 restores previously selected slices one at a time", func(t *testing.T) {
		t.Parallel()
		for _, budget := range []struct {
			name           string
			surge, unavail [2]int
		}{
			{name: "surge=2 unavail=0", surge: [2]int{2, 2}, unavail: [2]int{0, 0}},
			{name: "surge=0 unavail=1", surge: [2]int{0, 0}, unavail: [2]int{1, 1}},
		} {
			t.Run(budget.name, func(t *testing.T) {
				t.Parallel()
				const sliceCount = 4
				ds := newMultiSliceDS(sliceCount, [2]int32{2, 2}, budget.surge, budget.unavail, "img:A")
				setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
				setCanaryPercent(ds, 0)
				ds.Spec.RolloutStrategy.Canary.Dimension = disaggv1.CanaryDimensionSlices
				revA := disaggutils.ComputeDisaggregatedSetRevision(ds)
				revB := setDSImage(ds, "img:B")

				// Seed a settled 50% Slices canary: slices 0..1 on B=2, A=0; slices 2..3 on A=2, B=0.
				objects := []client.Object{ds}
				for s := range sliceCount {
					specA, specB := int32(2), int32(0)
					if s < 2 {
						specA, specB = 0, 2
					}
					for _, role := range testRoleNames() {
						lwsA := revisionLWS(revA, role, specA, specA, time.Unix(1, 0), 2)
						lwsA.Name = disaggutils.GenerateName(ds.Name, s, revA, role)
						lwsA.UID = types.UID(lwsA.Name)
						lwsA.Labels[disaggv1.SliceLabelKey] = strconv.Itoa(s)
						lwsA.Annotations[canaryStableAnnotation] = "true"
						lwsA.Annotations[canaryDemandAnnotation] = `{"":2}`
						lwsA.Status.UpdatedReplicas = specA
						objects = append(objects, lwsA)

						lwsB := revisionLWS(revB, role, specB, specB, time.Unix(2, 0), 2)
						lwsB.Name = disaggutils.GenerateName(ds.Name, s, revB, role)
						lwsB.UID = types.UID(lwsB.Name)
						lwsB.Labels[disaggv1.SliceLabelKey] = strconv.Itoa(s)
						lwsB.Status.UpdatedReplicas = specB
						objects = append(objects, lwsB)
					}
				}

				c := newTestClient(objects...)
				r := newTestReconciler(c)
				r.Record = &events.FakeRecorder{}
				req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

				restoredOrder := []int{}
				settled := false
				for step := range 80 {
					_, err := r.Reconcile(t.Context(), req)
					require.NoError(t, err, "step %d", step)

					bySlice := lwsRevisionsBySlice(t, c)
					moving := 0
					allSettled := true
					for s := range sliceCount {
						specA := getLWSReplicas(bySlice[s][revA][testRolePrefill])
						readyA := bySlice[s][revA][testRolePrefill].Status.ReadyReplicas
						specB := getLWSReplicas(bySlice[s][revB][testRolePrefill])
						readyB := bySlice[s][revB][testRolePrefill].Status.ReadyReplicas
						if s < 2 && (specA > 0 || specB < 2) && !slices.Contains(restoredOrder, s) {
							restoredOrder = append(restoredOrder, s)
						}
						if specA != 2 || readyA != 2 || specB != 0 || readyB != 0 {
							allSettled = false
							if specA > 0 || specB < 2 {
								moving++
							}
						}
					}
					require.LessOrEqual(t, moving, 1, "step %d: restoring slices %d exceeded maxConcurrentSlices=1", step, moving)
					if step == 0 {
						// Very first reconcile must leave slice 1 untouched on B=2, A=0.
						require.EqualValues(t, 0, getLWSReplicas(bySlice[1][revA][testRolePrefill]))
						require.EqualValues(t, 2, getLWSReplicas(bySlice[1][revB][testRolePrefill]))
					}

					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
					if !allSettled && ds.Status.Canary != nil {
						require.False(t, ds.Status.Canary.Settled, "step %d: CanaryHeld must stay false while restoring slices", step)
					}
					if allSettled && ds.Status.Canary != nil && ds.Status.Canary.Settled {
						settled = true
						break
					}
					syncAllLWSReady(t, c)
				}
				require.True(t, settled, "50% -> 0% restoration did not settle")
				require.Equal(t, []int{0, 1}, restoredOrder, "previously selected slices must restore in ascending order")
			})
		}
	})

	t.Run("Groups canary 50 to 25 to 0 restores one slice at a time", func(t *testing.T) {
		t.Parallel()
		const sliceCount = 3
		ds := newMultiSliceDS(sliceCount, [2]int32{4, 4}, [2]int{2, 2}, [2]int{0, 0}, "img:A")
		setMaxConcurrentSlices(ds, ptr.To(intstr.FromInt32(1)))
		setCanaryPercent(ds, 50)
		ds.Spec.RolloutStrategy.Canary.Dimension = disaggv1.CanaryDimensionGroups
		revA := disaggutils.ComputeDisaggregatedSetRevision(ds)
		revB := setDSImage(ds, "img:B")

		objects := []client.Object{ds}
		for _, obj := range seedMultiSliceLWS(ds, revA, [2]int32{2, 2}, time.Unix(1, 0)) {
			lws := obj.(*leaderv1.LeaderWorkerSet)
			setInitialReplicasAnnotation(lws, 4)
			lws.Annotations[canaryStableAnnotation] = "true"
			lws.Annotations[canaryDemandAnnotation] = `{"":4}`
			objects = append(objects, lws)
		}
		for _, obj := range seedMultiSliceLWS(ds, revB, [2]int32{2, 2}, time.Unix(2, 0)) {
			lws := obj.(*leaderv1.LeaderWorkerSet)
			setInitialReplicasAnnotation(lws, 4)
			objects = append(objects, lws)
		}

		c := newTestClient(objects...)
		r := newTestReconciler(c)
		r.Record = &events.FakeRecorder{}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ds)}

		for _, phase := range []struct {
			percent       int32
			startA, wantA int32
			wantB         int32
		}{
			{percent: 25, startA: 2, wantA: 3, wantB: 1},
			{percent: 0, startA: 3, wantA: 4, wantB: 0},
		} {
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
			setCanaryPercent(ds, phase.percent)
			require.NoError(t, c.Update(t.Context(), ds))

			order := []int{}
			settled := false
			for step := range 80 {
				_, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err)
				bySlice := lwsRevisionsBySlice(t, c)
				moving := 0
				allSettled := true
				for s := range sliceCount {
					specA := getLWSReplicas(bySlice[s][revA][testRolePrefill])
					readyA := bySlice[s][revA][testRolePrefill].Status.ReadyReplicas
					specB := getLWSReplicas(bySlice[s][revB][testRolePrefill])
					readyB := bySlice[s][revB][testRolePrefill].Status.ReadyReplicas
					if specA != phase.startA && !slices.Contains(order, s) {
						order = append(order, s)
					}
					if specA != phase.wantA || readyA != phase.wantA || specB != phase.wantB || readyB != phase.wantB {
						allSettled = false
						if specA != phase.startA || readyA != specA {
							moving++
						}
					}
				}
				require.LessOrEqual(t, moving, 1, "percent=%d step=%d: moving=%d exceeded 1", phase.percent, step, moving)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(ds), ds))
				if allSettled && ds.Status.Canary != nil && ds.Status.Canary.Settled {
					settled = true
					break
				}
				syncAllLWSReady(t, c)
			}
			require.True(t, settled, "percent=%d did not settle", phase.percent)
			require.Equal(t, []int{0, 1, 2}, order, "percent=%d must restore slices in ascending order", phase.percent)
		}
	})
}
