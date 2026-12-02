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

package revision

import (
	"bytes"
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/lru"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/test/wrappers"
)

// These tests are a local reproduction of the "reordering an unordered list in
// the template rolls every group" gap. They are expected to FAIL on the current
// behaviour: each case documents the behaviour we would want, so a failure here
// is the reproduction, not a regression.

func reorderCases() []struct {
	name    string
	reorder func(*leaderworkerset.LeaderWorkerSet)
} {
	return []struct {
		name    string
		reorder func(*leaderworkerset.LeaderWorkerSet)
	}{
		{
			name: "tolerations",
			reorder: func(lws *leaderworkerset.LeaderWorkerSet) {
				t := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Tolerations
				t[0], t[1] = t[1], t[0]
			},
		},
		{
			name: "volumes",
			reorder: func(lws *leaderworkerset.LeaderWorkerSet) {
				v := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Volumes
				v[0], v[1] = v[1], v[0]
			},
		},
		{
			name: "containerPorts",
			reorder: func(lws *leaderworkerset.LeaderWorkerSet) {
				p := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Ports
				p[0], p[1] = p[1], p[0]
			},
		},
		{
			name: "env",
			reorder: func(lws *leaderworkerset.LeaderWorkerSet) {
				e := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Env
				e[0], e[1] = e[1], e[0]
			},
		},
	}
}

// buildLwsWithUnorderedLists returns an LWS whose worker template carries two
// tolerations, two volumes, two container ports and two env vars, none of which
// reference each other, so any order is semantically identical.
func buildLwsWithUnorderedLists() *leaderworkerset.LeaderWorkerSet {
	lws := wrappers.BuildLeaderWorkerSet("default").Obj()
	spec := &lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec
	spec.Tolerations = []corev1.Toleration{
		{Key: "a-taint", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Key: "b-taint", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
	}
	spec.Volumes = []corev1.Volume{
		{Name: "a-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "b-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	spec.Containers[0].Ports = []corev1.ContainerPort{
		{Name: "a-port", ContainerPort: 8080, Protocol: corev1.ProtocolTCP},
		{Name: "b-port", ContainerPort: 9090, Protocol: corev1.ProtocolTCP},
	}
	spec.Containers[0].Env = []corev1.EnvVar{
		{Name: "A_VAR", Value: "a"},
		{Name: "B_VAR", Value: "b"},
	}
	return lws
}

// TestReorderingUnorderedListsKeepsRevisionIdentity shows that only swapping the
// order of semantically unordered lists produces a different revision key, which
// is what makes the controller roll every group.
func TestReorderingUnorderedListsKeepsRevisionIdentity(t *testing.T) {
	for _, tc := range reorderCases() {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientBuilder().Build()

			original := buildLwsWithUnorderedLists()
			reordered := original.DeepCopy()
			tc.reorder(reordered)

			first, err := NewRevision(context.TODO(), client, original, "")
			if err != nil {
				t.Fatal(err)
			}
			second, err := NewRevision(context.TODO(), client, reordered, "")
			if err != nil {
				t.Fatal(err)
			}

			if !bytes.Equal(first.Data.Raw, second.Data.Raw) {
				t.Errorf("reordering %s changed the revision data", tc.name)
			}
			if GetRevisionKey(first) != GetRevisionKey(second) {
				t.Errorf("reordering %s changed the revision key: %q vs %q", tc.name, GetRevisionKey(first), GetRevisionKey(second))
			}
		})
	}
}

// TestSetMatchesRevisionToleratesReordering shows that the semantic comparison
// used to avoid spurious rollouts across serialization changes does not treat a
// pure reordering as a match either.
func TestSetMatchesRevisionToleratesReordering(t *testing.T) {
	for _, tc := range reorderCases() {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientBuilder().Build()

			original := buildLwsWithUnorderedLists()
			existing, err := NewRevision(context.TODO(), client, original, "")
			if err != nil {
				t.Fatal(err)
			}

			reordered := original.DeepCopy()
			reordered.Generation = original.Generation + 1
			tc.reorder(reordered)
			proposed, err := NewRevision(context.TODO(), client, reordered, "")
			if err != nil {
				t.Fatal(err)
			}

			if !SetMatchesRevision(reordered, proposed, existing, lru.New(1)) {
				t.Errorf("a pure %s reordering is not recognized as matching the existing revision", tc.name)
			}
		})
	}
}
