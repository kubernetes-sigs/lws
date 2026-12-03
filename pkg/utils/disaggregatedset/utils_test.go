package disaggregatedset

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
)

const (
	testUtilsRolePrefill = "prefill"
	testUtilsRoleDecode  = "decode"
)

func TestIsOwnedByDisaggregatedSet(t *testing.T) {
	assert.False(t, IsOwnedByDisaggregatedSet(&metav1.ObjectMeta{}))
	for _, tc := range []struct {
		name, apiVersion string
		want             bool
	}{
		{"current version", disaggregatedsetv1.GroupVersion.String(), true},
		{"another version", disaggregatedsetv1.GroupVersion.Group + "/v2", true},
		{"another group", "other.example/v1", false},
		{"core group", "v1", false},
		{"malformed version", disaggregatedsetv1.GroupVersion.Group + "/v1/invalid", false},
		{"empty version", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			object := &metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
				APIVersion: tc.apiVersion, Kind: "DisaggregatedSet", Controller: ptr.To(true),
			}}}
			assert.Equal(t, tc.want, IsOwnedByDisaggregatedSet(object))
		})
	}
}

func TestSubRoleRolloutConfig(t *testing.T) {
	parent := &leaderworkersetv1.RollingUpdateConfiguration{MaxSurge: intstr.FromInt(2), MaxUnavailable: intstr.FromString("50%")}
	for _, tc := range []struct {
		name               string
		parent             *leaderworkersetv1.RollingUpdateConfiguration
		surge, unavailable *intstr.IntOrString
		want               leaderworkersetv1.RollingUpdateConfiguration
	}{
		{name: "defaults", want: leaderworkersetv1.RollingUpdateConfiguration{MaxSurge: intstr.FromInt(0), MaxUnavailable: intstr.FromInt(1)}},
		{name: "inherit", parent: parent, want: *parent},
		{name: "explicit zero surge", parent: parent, surge: ptr.To(intstr.FromInt(0)), want: leaderworkersetv1.RollingUpdateConfiguration{MaxSurge: intstr.FromInt(0), MaxUnavailable: parent.MaxUnavailable}},
		{name: "explicit zero unavailable", parent: parent, unavailable: ptr.To(intstr.FromInt(0)), want: leaderworkersetv1.RollingUpdateConfiguration{MaxSurge: parent.MaxSurge}},
		{name: "override both", parent: parent, surge: ptr.To(intstr.FromString("25%")), unavailable: ptr.To(intstr.FromInt(2)), want: leaderworkersetv1.RollingUpdateConfiguration{MaxSurge: intstr.FromString("25%"), MaxUnavailable: intstr.FromInt(2)}},
		{name: "override default", surge: ptr.To(intstr.FromInt(0)), unavailable: ptr.To(intstr.FromInt(1)), want: leaderworkersetv1.RollingUpdateConfiguration{MaxUnavailable: intstr.FromInt(1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role := roleSpec("model", "image:v1")
			role.SubRoles = []disaggregatedsetv1.DisaggregatedSubRoleSpec{{Name: "a"}}
			beforeV1, beforeV2 := ComputeRevisionV1([]disaggregatedsetv1.DisaggregatedRoleSpec{role}), ComputeRevision([]disaggregatedsetv1.DisaggregatedRoleSpec{role})
			role.Spec.RolloutStrategy.RollingUpdateConfiguration = tc.parent
			role.SubRoles[0].MaxSurge, role.SubRoles[0].MaxUnavailable = tc.surge, tc.unavailable
			before := role.DeepCopy()

			assert.Equal(t, tc.want, SubRoleRolloutConfig(&role, &role.SubRoles[0]))
			assert.Equal(t, before, &role, "resolving a child must not modify the parent or its siblings")
			assert.Equal(t, beforeV1, ComputeRevisionV1([]disaggregatedsetv1.DisaggregatedRoleSpec{role}), "budget edits change pacing, not workload identity")
			assert.Equal(t, beforeV2, ComputeRevision([]disaggregatedsetv1.DisaggregatedRoleSpec{role}))
		})
	}
}

func TestGetInitialReplicas(t *testing.T) {
	t.Run("returns parsed int from valid annotation", func(t *testing.T) {
		leaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-lws",
				Annotations: map[string]string{
					disaggregatedsetv1.InitialReplicasAnnotationKey: "5",
				},
			},
		}

		replicas, ok := GetInitialReplicas(leaderWorkerSet)
		require.True(t, ok, "should return ok=true for valid annotation")
		assert.Equal(t, int32(5), replicas, "replicas should be 5")
	})

	t.Run("returns zero and false for missing annotation", func(t *testing.T) {
		leaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-lws",
				Annotations: map[string]string{},
			},
		}

		replicas, ok := GetInitialReplicas(leaderWorkerSet)
		assert.False(t, ok, "should return ok=false for missing annotation")
		assert.Equal(t, int32(0), replicas, "replicas should be 0")
	})

	t.Run("returns zero and false for nil annotations", func(t *testing.T) {
		leaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-lws",
			},
		}

		replicas, ok := GetInitialReplicas(leaderWorkerSet)
		assert.False(t, ok, "should return ok=false for nil annotations")
		assert.Equal(t, int32(0), replicas, "replicas should be 0")
	})

	t.Run("returns zero and false for invalid annotation value", func(t *testing.T) {
		leaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-lws",
				Annotations: map[string]string{
					disaggregatedsetv1.InitialReplicasAnnotationKey: "not-a-number",
				},
			},
		}

		replicas, ok := GetInitialReplicas(leaderWorkerSet)
		assert.False(t, ok, "should return ok=false for invalid annotation")
		assert.Equal(t, int32(0), replicas, "replicas should be 0")
	})

	t.Run("returns zero and false for empty annotation value", func(t *testing.T) {
		leaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-lws",
				Annotations: map[string]string{
					disaggregatedsetv1.InitialReplicasAnnotationKey: "",
				},
			},
		}

		replicas, ok := GetInitialReplicas(leaderWorkerSet)
		assert.False(t, ok, "should return ok=false for empty annotation")
		assert.Equal(t, int32(0), replicas, "replicas should be 0")
	})

	t.Run("handles zero value annotation", func(t *testing.T) {
		leaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-lws",
				Annotations: map[string]string{
					disaggregatedsetv1.InitialReplicasAnnotationKey: "0",
				},
			},
		}

		replicas, ok := GetInitialReplicas(leaderWorkerSet)
		require.True(t, ok, "should return ok=true for zero value annotation")
		assert.Equal(t, int32(0), replicas, "replicas should be 0")
	})

	for _, value := range []string{"-1", "-2147483648", "2147483648"} {
		t.Run("rejects invalid replica baseline "+value, func(t *testing.T) {
			leaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{disaggregatedsetv1.InitialReplicasAnnotationKey: value},
			}}
			replicas, ok := GetInitialReplicas(leaderWorkerSet)
			assert.False(t, ok)
			assert.Zero(t, replicas)
		})
	}
}

func TestComputeInitialReplicaState(t *testing.T) {
	t.Run("returns empty map for empty list", func(t *testing.T) {
		lwsList := []leaderworkersetv1.LeaderWorkerSet{}

		state := ComputeInitialReplicaState(lwsList)

		assert.Equal(t, 0, state[testUtilsRolePrefill], "prefill should be 0 for empty list")
		assert.Equal(t, 0, state[testUtilsRoleDecode], "decode should be 0 for empty list")
	})

	t.Run("sums prefill annotations", func(t *testing.T) {
		lwsList := []leaderworkersetv1.LeaderWorkerSet{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-1",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRolePrefill,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "3",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(3)),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-2",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRolePrefill,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "2",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(2)),
				},
			},
		}

		state := ComputeInitialReplicaState(lwsList)

		assert.Equal(t, 5, state[testUtilsRolePrefill])
		assert.Equal(t, 0, state[testUtilsRoleDecode], "decode should be 0")
	})

	t.Run("sums decode annotations", func(t *testing.T) {
		lwsList := []leaderworkersetv1.LeaderWorkerSet{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-1",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRoleDecode,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "4",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(4)),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-2",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRoleDecode,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "6",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(6)),
				},
			},
		}

		state := ComputeInitialReplicaState(lwsList)

		assert.Equal(t, 0, state[testUtilsRolePrefill], "prefill should be 0")
		assert.Equal(t, 10, state[testUtilsRoleDecode])
	})

	t.Run("sums each role across mixed revisions", func(t *testing.T) {
		lwsList := []leaderworkersetv1.LeaderWorkerSet{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-prefill-1",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRolePrefill,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "3",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(3)),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-decode-1",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRoleDecode,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "6",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(6)),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-prefill-2",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRolePrefill,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "2",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(2)),
				},
			},
		}

		state := ComputeInitialReplicaState(lwsList)

		assert.Equal(t, 5, state[testUtilsRolePrefill])
		assert.Equal(t, 6, state[testUtilsRoleDecode], "decode should be 6")
	})

	t.Run("uses spec.Replicas fallback for missing annotation", func(t *testing.T) {
		lwsList := []leaderworkersetv1.LeaderWorkerSet{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-1",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRolePrefill,
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(4)),
				},
			},
		}

		state := ComputeInitialReplicaState(lwsList)

		assert.Equal(t, 4, state[testUtilsRolePrefill], "prefill should be 4 (from spec.Replicas fallback)")
	})

	t.Run("uses spec.Replicas fallback for invalid annotation", func(t *testing.T) {
		lwsList := []leaderworkersetv1.LeaderWorkerSet{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-1",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRoleDecode,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "not-a-number",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(5)),
				},
			},
		}

		state := ComputeInitialReplicaState(lwsList)

		assert.Equal(t, 5, state[testUtilsRoleDecode], "decode should be 5 (from spec.Replicas fallback)")
	})

	t.Run("handles mixed valid and invalid annotations", func(t *testing.T) {
		lwsList := []leaderworkersetv1.LeaderWorkerSet{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-1",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRolePrefill,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "3",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(3)),
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-2",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRolePrefill,
					},
					Annotations: map[string]string{
						disaggregatedsetv1.InitialReplicasAnnotationKey: "invalid",
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{
					Replicas: ptr.To(int32(2)),
				},
			},
		}

		state := ComputeInitialReplicaState(lwsList)

		assert.Equal(t, 5, state[testUtilsRolePrefill])
	})

	t.Run("handles nil spec.Replicas with missing annotation", func(t *testing.T) {
		lwsList := []leaderworkersetv1.LeaderWorkerSet{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lws-1",
					Labels: map[string]string{
						disaggregatedsetv1.RoleLabelKey: testUtilsRolePrefill,
					},
				},
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{},
			},
		}

		state := ComputeInitialReplicaState(lwsList)

		assert.Equal(t, 1, state[testUtilsRolePrefill], "prefill should be 1 (default when Replicas is nil)")
	})
}

func revisionRoleLWS(revision, role string, replicas *int32, initialReplicas string) *leaderworkersetv1.LeaderWorkerSet {
	lws := &leaderworkersetv1.LeaderWorkerSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: revision + "-" + role,
			Labels: map[string]string{
				disaggregatedsetv1.RevisionLabelKey: revision,
				disaggregatedsetv1.RoleLabelKey:     role,
			},
		},
		Spec: leaderworkersetv1.LeaderWorkerSetSpec{Replicas: replicas},
	}
	if initialReplicas != "" {
		lws.Annotations = map[string]string{disaggregatedsetv1.InitialReplicasAnnotationKey: initialReplicas}
	}
	return lws
}

func TestGroupByRevision(t *testing.T) {
	t.Run("groups roles under their revision", func(t *testing.T) {
		prefillA := revisionRoleLWS("rev-a", testUtilsRolePrefill, ptr.To[int32](2), "")
		decodeA := revisionRoleLWS("rev-a", testUtilsRoleDecode, ptr.To[int32](3), "")
		prefillB := revisionRoleLWS("rev-b", testUtilsRolePrefill, ptr.To[int32](1), "")

		grouped := GroupByRevision([]*leaderworkersetv1.LeaderWorkerSet{prefillA, decodeA, prefillB})

		require.Len(t, grouped, 2)
		byRevision := map[string]RevisionRoles{}
		for _, g := range grouped {
			byRevision[g.Revision] = g
		}
		require.Contains(t, byRevision, "rev-a")
		require.Contains(t, byRevision, "rev-b")
		assert.Same(t, prefillA, byRevision["rev-a"].Roles[testUtilsRolePrefill])
		assert.Same(t, decodeA, byRevision["rev-a"].Roles[testUtilsRoleDecode])
		assert.Len(t, byRevision["rev-b"].Roles, 1)
		assert.Same(t, prefillB, byRevision["rev-b"].Roles[testUtilsRolePrefill])
	})

	t.Run("empty input yields no revisions", func(t *testing.T) {
		assert.Empty(t, GroupByRevision(nil))
	})

	t.Run("a later object with the same revision and role replaces the earlier one", func(t *testing.T) {
		first := revisionRoleLWS("rev-a", testUtilsRolePrefill, ptr.To[int32](1), "")
		second := revisionRoleLWS("rev-a", testUtilsRolePrefill, ptr.To[int32](2), "")

		grouped := GroupByRevision([]*leaderworkersetv1.LeaderWorkerSet{first, second})

		require.Len(t, grouped, 1)
		assert.Same(t, second, grouped[0].Roles[testUtilsRolePrefill])
	})
}

func TestRevisionRolesListSortedByNewestTimestamp(t *testing.T) {
	base := time.Date(2026, time.September, 17, 10, 0, 0, 0, time.UTC)
	revision := func(name string, created ...time.Time) RevisionRoles {
		roles := make(map[string]*leaderworkersetv1.LeaderWorkerSet, len(created))
		for i, role := range []string{testUtilsRolePrefill, testUtilsRoleDecode} {
			if i < len(created) {
				roles[role] = &leaderworkersetv1.LeaderWorkerSet{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(created[i])}}
			}
		}
		return RevisionRoles{Revision: name, Roles: roles}
	}
	assert.Equal(t, base.Add(time.Minute), revision("multiple roles", base, base.Add(time.Minute)).LatestCreationTime())
	assert.True(t, (RevisionRoles{}).LatestCreationTime().IsZero())

	revisions := RevisionRolesList{
		revision("tie-b", base.Add(2*time.Minute)),
		revision("oldest", base),
		revision("newest", base.Add(2*time.Minute)),
		revision("tie-a", base.Add(2*time.Minute)),
		revision("middle", base.Add(time.Minute)),
	}

	sorted := revisions.SortedByNewestTimestamp()

	assert.Equal(t, []string{"newest", "tie-a", "tie-b", "middle", "oldest"},
		[]string{sorted[0].Revision, sorted[1].Revision, sorted[2].Revision, sorted[3].Revision, sorted[4].Revision})
	assert.Equal(t, []string{"tie-b", "oldest", "newest", "tie-a", "middle"},
		[]string{revisions[0].Revision, revisions[1].Revision, revisions[2].Revision, revisions[3].Revision, revisions[4].Revision})
	assert.Empty(t, (RevisionRolesList(nil)).SortedByNewestTimestamp())
}

func TestRevisionRolesListTotals(t *testing.T) {
	revisions := GroupByRevision([]*leaderworkersetv1.LeaderWorkerSet{
		revisionRoleLWS("rev-a", testUtilsRolePrefill, ptr.To[int32](2), "5"),
		revisionRoleLWS("rev-a", testUtilsRoleDecode, ptr.To[int32](3), ""),
		revisionRoleLWS("rev-b", testUtilsRolePrefill, nil, ""),
		revisionRoleLWS("rev-c", testUtilsRolePrefill, ptr.To[int32](4), "not-a-number"),
	})

	t.Run("sums replicas per role across revisions and defaults nil replicas to one", func(t *testing.T) {
		// rev-a prefill 2 + rev-b prefill nil→1 + rev-c prefill 4
		assert.Equal(t, 7, revisions.GetTotalReplicasPerRole(testUtilsRolePrefill))
		assert.Equal(t, 3, revisions.GetTotalReplicasPerRole(testUtilsRoleDecode))
	})

	t.Run("a role missing from every revision totals zero", func(t *testing.T) {
		assert.Equal(t, 0, revisions.GetTotalReplicasPerRole("unknown"))
	})

	t.Run("initial replicas are read from one revision and fall back to spec replicas", func(t *testing.T) {
		byRevision := make(map[string]RevisionRoles, len(revisions))
		for _, revision := range revisions {
			byRevision[revision.Revision] = revision
		}

		assert.Equal(t, 5, byRevision["rev-a"].GetInitialReplicasPerRole(testUtilsRolePrefill))
		assert.Equal(t, 1, byRevision["rev-b"].GetInitialReplicasPerRole(testUtilsRolePrefill), "nil Spec defaults to one")
		assert.Equal(t, 4, byRevision["rev-c"].GetInitialReplicasPerRole(testUtilsRolePrefill), "invalid annotation falls back to Spec")
		assert.Equal(t, 3, byRevision["rev-a"].GetInitialReplicasPerRole(testUtilsRoleDecode))
		assert.Equal(t, 0, byRevision["rev-a"].GetInitialReplicasPerRole("unknown"))
	})
}

func TestGetSlices(t *testing.T) {
	t.Run("defaults to one slice when unset", func(t *testing.T) {
		assert.Equal(t, int32(1), GetSlices(&disaggregatedsetv1.DisaggregatedSet{}))
	})

	t.Run("returns the configured slice count", func(t *testing.T) {
		ds := &disaggregatedsetv1.DisaggregatedSet{}
		ds.Spec.Slices = ptr.To[int32](3)
		assert.Equal(t, int32(3), GetSlices(ds))
	})
}

func TestComputeRevisionPlacement(t *testing.T) {
	role := func(policy *leaderworkersetv1.PlacementPolicy) []disaggregatedsetv1.DisaggregatedRoleSpec {
		return []disaggregatedsetv1.DisaggregatedRoleSpec{{
			Name: testUtilsRolePrefill,
			LeaderWorkerSetTemplateSpec: leaderworkersetv1.LeaderWorkerSetTemplateSpec{
				Spec: leaderworkersetv1.LeaderWorkerSetSpec{PlacementPolicy: policy},
			},
		}}
	}
	own := func(topology string) *leaderworkersetv1.PlacementPolicy {
		return &leaderworkersetv1.PlacementPolicy{Type: leaderworkersetv1.PlacementExclusiveTopology, Scope: leaderworkersetv1.PlacementScopeOwn, Topology: topology}
	}
	all := func(topology string) *leaderworkersetv1.PlacementPolicy {
		return &leaderworkersetv1.PlacementPolicy{Type: leaderworkersetv1.PlacementExclusiveTopology, Topology: topology}
	}
	subGroupOwn := func(topology string) *leaderworkersetv1.PlacementPolicy {
		return &leaderworkersetv1.PlacementPolicy{Type: leaderworkersetv1.PlacementNone,
			SubGroup: &leaderworkersetv1.SubGroupPlacementPolicy{Type: leaderworkersetv1.PlacementExclusiveTopology, Scope: leaderworkersetv1.PlacementScopeOwn, Topology: topology}}
	}

	// Both revision algorithms must see the same placement identities: All and
	// Required hash as the absent fields, every exclusive change rolls.
	for name, compute := range map[string]func([]disaggregatedsetv1.DisaggregatedRoleSpec) string{
		"V1": ComputeRevisionV1,
		"V2": ComputeRevision,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, compute(role(nil)), compute(role(&leaderworkersetv1.PlacementPolicy{Type: leaderworkersetv1.PlacementNone, Topology: "rack"})),
				"a topology key on a None level does not change the identity")
			assert.Equal(t, compute(role(nil)), compute(role(&leaderworkersetv1.PlacementPolicy{})),
				"an empty policy does not change the identity")
			assert.Equal(t, compute(role(all("rack"))), compute(role(&leaderworkersetv1.PlacementPolicy{Type: leaderworkersetv1.PlacementExclusiveTopology, Scope: leaderworkersetv1.PlacementScopeAll, Topology: "rack"})),
				"an explicit All scope hashes as the absent field")

			assert.NotEqual(t, compute(role(nil)), compute(role(own("rack"))),
				"enabling the Own scope must roll out")
			assert.NotEqual(t, compute(role(own("rack"))), compute(role(own("block"))),
				"changing the Own scope topology must roll out")
			assert.NotEqual(t, compute(role(all("rack"))), compute(role(own("rack"))),
				"switching between the exclusive scopes must roll out")
			assert.NotEqual(t, compute(role(own("rack"))), compute(role(nil)),
				"removing the Own scope must roll out")

			assert.NotEqual(t, compute(role(nil)), compute(role(subGroupOwn("rack"))),
				"enabling a subgroup Own scope must roll out")
			assert.NotEqual(t, compute(role(subGroupOwn("rack"))), compute(role(subGroupOwn("host"))),
				"changing the subgroup Own scope topology must roll out")

			preferred := func(topology string) *leaderworkersetv1.PlacementPolicy {
				return &leaderworkersetv1.PlacementPolicy{Type: leaderworkersetv1.PlacementExclusiveTopology, Scope: leaderworkersetv1.PlacementScopeOwn, Topology: topology,
					Enforcement: leaderworkersetv1.PlacementPreferred}
			}
			assert.Equal(t, compute(role(own("rack"))), compute(role(&leaderworkersetv1.PlacementPolicy{Type: leaderworkersetv1.PlacementExclusiveTopology, Scope: leaderworkersetv1.PlacementScopeOwn, Topology: "rack",
				Enforcement: leaderworkersetv1.PlacementRequired})),
				"a Required enforcement hashes as the absent field, so existing revisions stay valid")
			assert.NotEqual(t, compute(role(own("rack"))), compute(role(preferred("rack"))),
				"switching the enforcement to Preferred must roll out")
			assert.NotEqual(t, compute(role(preferred("rack"))), compute(role(preferred("host"))),
				"the topology of a preferred placement is still part of the identity")
		})
	}
}

func TestMaxConcurrentSlicesExcludedFromRevisionHash(t *testing.T) {
	ds := &disaggregatedsetv1.DisaggregatedSet{
		Spec: disaggregatedsetv1.DisaggregatedSetSpec{
			Slices: ptr.To[int32](4),
			Roles: []disaggregatedsetv1.DisaggregatedRoleSpec{
				roleSpec(testUtilsRolePrefill, "nginx:1.0"),
				roleSpec(testUtilsRoleDecode, "nginx:1.0"),
			},
		},
	}
	baseRevision := ComputeDisaggregatedSetRevision(ds)

	withLimit := ds.DeepCopy()
	withLimit.Spec.RolloutStrategy = &disaggregatedsetv1.DisaggregatedSetRolloutStrategy{
		MaxConcurrentSlices: ptr.To(intstr.FromInt32(1)),
	}
	assert.Equal(t, baseRevision, ComputeDisaggregatedSetRevision(withLimit), "setting maxConcurrentSlices must not change the revision hash")

	withPercent := ds.DeepCopy()
	withPercent.Spec.RolloutStrategy = &disaggregatedsetv1.DisaggregatedSetRolloutStrategy{
		MaxConcurrentSlices: ptr.To(intstr.FromString("50%")),
	}
	assert.Equal(t, baseRevision, ComputeDisaggregatedSetRevision(withPercent), "changing maxConcurrentSlices to a percentage must not change the revision hash")
}
