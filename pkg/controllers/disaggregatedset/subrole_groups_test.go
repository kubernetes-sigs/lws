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
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
)

// TestSubRoleCounts checks that a malformed count annotation fails the read
// instead of seeding the scaler with wrong totals, and that only issued counts
// must add up to the physical replicas.
func TestSubRoleCounts(t *testing.T) {
	issued := subRoleReplicasAnnotation
	initial := disaggregatedsetv1.InitialSubRoleReplicasAnnotationKey
	for _, tc := range []struct {
		name     string
		key      string
		value    string
		replicas *int32
		want     map[string]int
		wantErr  string
	}{
		{name: "absent", key: issued},
		{name: "issued counts match replicas", key: issued, value: `{"a":2,"b":1}`, replicas: ptr.To[int32](3), want: map[string]int{"a": 2, "b": 1}},
		{name: "issued counts match default replicas", key: issued, value: `{"a":1}`, want: map[string]int{"a": 1}},
		{name: "issued counts differ from replicas", key: issued, value: `{"a":2,"b":2}`, replicas: ptr.To[int32](3), wantErr: "must sum to physical replicas"},
		{name: "initial counts may differ from replicas", key: initial, value: `{"a":2,"b":2}`, replicas: ptr.To[int32](0), want: map[string]int{"a": 2, "b": 2}},
		{name: "invalid JSON", key: issued, value: `{"a":`, wantErr: "invalid " + issued},
		{name: "null map", key: initial, value: `null`, wantErr: "must contain a count map"},
		{name: "negative count summing to replicas", key: issued, value: `{"a":-1,"b":2}`, wantErr: "invalid sub-role replica counts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lws := &leaderworkersetv1.LeaderWorkerSet{Spec: leaderworkersetv1.LeaderWorkerSetSpec{Replicas: tc.replicas}}
			if tc.value != "" {
				lws.ObjectMeta = metav1.ObjectMeta{Annotations: map[string]string{tc.key: tc.value}}
			}
			counts, err := subRoleCounts(lws, tc.key)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, counts)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, counts)
		})
	}
}

// TestSyncSubRolesCanaryDemand covers the sub-role half of waiting-slice
// scaling under maxConcurrentSlices. When a waiting slice resizes its
// canary-stable LWS in place, the admitted canary demand must move with the
// issued counts; otherwise the next admission pass compares the new spec with
// the old demand and treats the slice as mid-rollout. Rollout writes, which do
// not set syncCanaryDemand, keep the admitted counts.
func TestSyncSubRolesCanaryDemand(t *testing.T) {
	for _, tc := range []struct {
		name       string
		target     map[string]int
		demand     bool
		sync       bool
		wantDemand map[string]int
	}{
		{name: "waiting scale-up", target: map[string]int{"a": 3, "b": 1}, demand: true, sync: true, wantDemand: map[string]int{"a": 3, "b": 1}},
		{name: "waiting scale-down", target: map[string]int{"a": 1, "b": 1}, demand: true, sync: true, wantDemand: map[string]int{"a": 1, "b": 1}},
		{name: "rollout keeps admitted demand", target: map[string]int{"a": 3, "b": 1}, demand: true, wantDemand: map[string]int{"a": 2, "b": 1}},
		{name: "no canary demand to sync", target: map[string]int{"a": 3, "b": 1}, sync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSubRoleFixture(t, 0, "a", "a", "b")
			if tc.demand {
				lws := f.observe().LWS
				setSubRoleJSON(lws, canaryDemandAnnotation, map[string]int{"a": 2, "b": 1})
				require.NoError(t, f.manager.client.Update(t.Context(), lws))
			}
			update := subRoleUpdate{target: tc.target, initial: tc.target, syncCanaryDemand: tc.sync}
			for range 6 {
				_, err := f.manager.syncSubRoles(t.Context(), f.ds, f.observe().LWS, update)
				require.True(t, err == nil || errors.Is(err, errReplicaGroupsPending), "%v", err)
				f.native()
			}
			got := f.observe().LWS
			issued, err := subRoleCounts(got, subRoleReplicasAnnotation)
			require.NoError(t, err)
			require.Equal(t, tc.target, issued)
			demand, err := subRoleCounts(got, canaryDemandAnnotation)
			require.NoError(t, err)
			require.Equal(t, tc.wantDemand, demand)
		})
	}
}
