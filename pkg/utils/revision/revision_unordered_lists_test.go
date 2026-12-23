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
	"context"
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/lru"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	leaderworkerset "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/lws/test/wrappers"
)

// buildLwsWithUnorderedLists returns an LWS whose worker template carries two
// volumes, two container ports, two env vars and two tolerations, none of which
// reference each other, so any order of each list describes the same Pods.
func buildLwsWithUnorderedLists() *leaderworkerset.LeaderWorkerSet {
	lws := wrappers.BuildLeaderWorkerSet("default").Obj()
	spec := &lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec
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
	spec.Tolerations = []corev1.Toleration{
		{Key: "a-taint", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Key: "b-taint", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
	}
	return lws
}

// TestReorderingKeyedListsKeepsRevisionData pins the boundary of the fix:
// revision generation is untouched, so a reordering still produces a new
// revision. Only the semantic comparison absorbs it, which is what keeps
// existing revision keys stable across a controller upgrade.
func TestReorderingKeyedListsKeepsRevisionData(t *testing.T) {
	swap := map[string]func(*leaderworkerset.LeaderWorkerSet){
		"volumes": func(lws *leaderworkerset.LeaderWorkerSet) {
			v := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Volumes
			v[0], v[1] = v[1], v[0]
		},
		"containerPorts": func(lws *leaderworkerset.LeaderWorkerSet) {
			p := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Ports
			p[0], p[1] = p[1], p[0]
		},
	}
	for name, reorder := range swap {
		t.Run(name, func(t *testing.T) {
			client := fake.NewClientBuilder().Build()

			original := buildLwsWithUnorderedLists()
			reordered := original.DeepCopy()
			reorder(reordered)

			first, err := NewRevision(context.TODO(), client, original, "")
			if err != nil {
				t.Fatal(err)
			}
			second, err := NewRevision(context.TODO(), client, reordered, "")
			if err != nil {
				t.Fatal(err)
			}
			if GetRevisionKey(first) == GetRevisionKey(second) {
				t.Fatalf("revision generation must stay order-sensitive, even for %s", name)
			}
		})
	}
}

// TestSetMatchesRevisionToleratesReorderingKeyedLists covers the lists the core
// API models as keyed sets: reordering them describes the same Pods, so it must
// not be reported as a template change.
func TestSetMatchesRevisionToleratesReorderingKeyedLists(t *testing.T) {
	swap := map[string]func(*leaderworkerset.LeaderWorkerSet){
		"volumes": func(lws *leaderworkerset.LeaderWorkerSet) {
			v := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Volumes
			v[0], v[1] = v[1], v[0]
		},
		"containerPorts": func(lws *leaderworkerset.LeaderWorkerSet) {
			p := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Ports
			p[0], p[1] = p[1], p[0]
		},
	}
	for name, reorder := range swap {
		t.Run(name, func(t *testing.T) {
			client := fake.NewClientBuilder().Build()

			original := buildLwsWithUnorderedLists()
			existing, err := NewRevision(context.TODO(), client, original, "")
			if err != nil {
				t.Fatal(err)
			}

			reordered := original.DeepCopy()
			reordered.Generation = original.Generation + 1
			reorder(reordered)
			proposed, err := NewRevision(context.TODO(), client, reordered, "")
			if err != nil {
				t.Fatal(err)
			}

			if !SetMatchesRevision(reordered, proposed, existing, lru.New(10)) {
				t.Errorf("a pure %s reordering must match the existing revision", name)
			}
		})
	}
}

func TestMatchRevisionCachesRecordedOrder(t *testing.T) {
	original := buildLwsWithUnorderedLists()
	existing := mustNewRevision(t, original)
	live := original.DeepCopy()
	volumes := live.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Volumes
	volumes[0], volumes[1] = volumes[1], volumes[0]
	proposed := mustNewRevision(t, live)
	cache := lru.New(1)
	match, recorded := MatchRevision(live, proposed, existing, cache)
	if !match || recorded == nil || recorded.WorkerTemplate.Spec.Volumes[0].Name != "a-vol" || volumes[0].Name != "b-vol" {
		t.Fatal("expected the recorded order without changing the live template")
	}
	// A hit must not try to restore the revision a second time.
	existing.Data.Raw = nil
	if match, cached := MatchRevision(live, proposed, existing, cache); !match || cached != recorded {
		t.Fatal("cache hit did not return the already restored template")
	}
}

func TestSetMatchesRevisionPortProtocols(t *testing.T) {
	for _, tcp := range []corev1.Protocol{corev1.ProtocolTCP, ""} {
		t.Run("TCP="+string(tcp), func(t *testing.T) {
			original := buildLwsWithUnorderedLists()
			ports := original.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Ports
			ports[0].Protocol = tcp
			ports[1].ContainerPort = ports[0].ContainerPort
			ports[1].Protocol = corev1.ProtocolUDP
			existing := mustNewRevision(t, original)
			reordered := original.DeepCopy()
			ports = reordered.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Ports
			ports[0], ports[1] = ports[1], ports[0]
			if !SetMatchesRevision(reordered, mustNewRevision(t, reordered), existing, lru.New(1)) {
				t.Error("reordering TCP and UDP on the same port should match")
			}
			ports[0].Protocol = corev1.ProtocolSCTP
			if SetMatchesRevision(reordered, mustNewRevision(t, reordered), existing, lru.New(1)) {
				t.Error("changing UDP to SCTP should not match")
			}
		})
	}
}

// TestSetMatchesRevisionKeepsOrderedListsSignificant makes sure the fix does not
// over-reach: env ordering carries meaning through $(VAR) references, and
// tolerations is an atomic list, so both must still be reported as a change.
func TestSetMatchesRevisionKeepsOrderedListsSignificant(t *testing.T) {
	swap := map[string]func(*leaderworkerset.LeaderWorkerSet){
		"env": func(lws *leaderworkerset.LeaderWorkerSet) {
			e := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Env
			e[0], e[1] = e[1], e[0]
		},
		"tolerations": func(lws *leaderworkerset.LeaderWorkerSet) {
			t := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Tolerations
			t[0], t[1] = t[1], t[0]
		},
	}
	for name, reorder := range swap {
		t.Run(name, func(t *testing.T) {
			client := fake.NewClientBuilder().Build()

			original := buildLwsWithUnorderedLists()
			existing, err := NewRevision(context.TODO(), client, original, "")
			if err != nil {
				t.Fatal(err)
			}

			reordered := original.DeepCopy()
			reordered.Generation = original.Generation + 1
			reorder(reordered)
			proposed, err := NewRevision(context.TODO(), client, reordered, "")
			if err != nil {
				t.Fatal(err)
			}

			if SetMatchesRevision(reordered, proposed, existing, lru.New(10)) {
				t.Errorf("reordering %s must still be treated as a change", name)
			}
		})
	}
}

// TestSetMatchesRevisionDetectsNonOrderingChanges makes sure normalizing the
// unordered lists does not hide a real edit to one of their elements.
func TestSetMatchesRevisionDetectsNonOrderingChanges(t *testing.T) {
	client := fake.NewClientBuilder().Build()

	original := buildLwsWithUnorderedLists()
	existing, err := NewRevision(context.TODO(), client, original, "")
	if err != nil {
		t.Fatal(err)
	}

	edited := original.DeepCopy()
	edited.Generation = original.Generation + 1
	edited.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Volumes[0].Name = "renamed-vol"
	proposed, err := NewRevision(context.TODO(), client, edited, "")
	if err != nil {
		t.Fatal(err)
	}

	if SetMatchesRevision(edited, proposed, existing, lru.New(10)) {
		t.Error("renaming a volume must still be treated as a change")
	}
}

// TestNormalizeUnorderedListsLeavesAmbiguousListsAlone covers the guard that
// stops the normalizer from reordering a list it cannot identify: duplicated
// keys or keyless entries keep their original order.
func TestNormalizeUnorderedListsLeavesAmbiguousListsAlone(t *testing.T) {
	cases := map[string][]string{
		"duplicate keys": {"b", "a", "a"},
		"missing key":    {"b", ""},
		"empty key":      {"b", ""},
	}
	for name, names := range cases {
		t.Run(name, func(t *testing.T) {
			list := make([]map[string]interface{}, 0, len(names))
			for _, entry := range names {
				if entry == "" && name == "missing key" {
					list = append(list, map[string]interface{}{"emptyDir": map[string]interface{}{}})
					continue
				}
				list = append(list, map[string]interface{}{"name": entry})
			}
			input, err := json.Marshal(map[string]interface{}{"volumes": list})
			if err != nil {
				t.Fatal(err)
			}

			normalized, err := normalizeUnorderedLists(input)
			if err != nil {
				t.Fatal(err)
			}
			volumes := normalized["volumes"].([]interface{})
			if len(volumes) != len(list) {
				t.Fatalf("normalization changed the number of entries: got %d want %d", len(volumes), len(list))
			}
			for i := range list {
				got, _ := volumes[i].(map[string]interface{})["name"].(string)
				want, _ := list[i]["name"].(string)
				if got != want {
					t.Errorf("ambiguous list entry %d was reordered: got %q want %q", i, got, want)
				}
			}
		})
	}
}
