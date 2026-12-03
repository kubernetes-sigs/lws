// Copyright 2026 The Kubernetes Authors.
// SPDX-License-Identifier: Apache-2.0
package harness

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSliceCanaryChecksEachCompleteSliceNotJustTotals(t *testing.T) {
	l := testLab(t, &fakeExecutor{})
	s := fleet(nil, 1)
	s.DS["spec"] = Object{"slices": 8, "rolloutStrategy": Object{"canary": Object{"percent": 25, "dimension": "Slices"}}}
	obj(s.DS["status"])["conditions"] = []any{Object{"type": "Progressing", "reason": "CanaryHeld", "status": "True", "observedGeneration": 2}}
	for index := range 8 {
		version := "A"
		if index < 2 {
			version = "B"
		}
		part := fleet(map[string]map[string]Counts{version: {"prefill": {1, 1, 1}, "decode": {1, 1, 1}}}, 1)
		suffix := fmt.Sprintf("-slice-%d", index)
		for _, workload := range part.LWS {
			obj(at(workload, "metadata", "labels"))[sliceLabel] = fmt.Sprint(index)
			obj(workload["metadata"])["name"] = name(workload) + suffix
		}
		for _, p := range part.Pods {
			labels := obj(at(p, "metadata", "labels"))
			labels[LWSLabel] = label(p, LWSLabel) + suffix
			labels[GroupLabel] = label(p, GroupLabel) + suffix
		}
		s.LWS = append(s.LWS, part.LWS...)
		s.Pods = append(s.Pods, part.Pods...)
	}
	require.True(t, sliceCanarySettled(l, s, "B", 25))
	require.NoError(t, catch(func() { sliceCanarySafety(l, s) }))
	// Exchange one old and one new Decode between slices. Totals still match,
	// but neither affected slice contains a complete Ready revision.
	for _, workload := range s.LWS {
		if label(workload, RoleLabel) == "decode" {
			labels := obj(at(workload, "metadata", "labels"))
			switch label(workload, sliceLabel) {
			case "0":
				labels[sliceLabel] = "2"
			case "2":
				labels[sliceLabel] = "0"
			}
		}
	}
	require.True(t, canarySettled(s, pair(6, 6), pair(2, 2), 25, false), "aggregate checks alone miss the crossed slices")
	require.False(t, sliceCanarySettled(l, s, "B", 25))
	require.ErrorContains(t, catch(func() { sliceCanarySafety(l, s) }), "same-revision serving capacity")
}

func TestCanarySettledRequiresExactSplitAndFreshReadyStatus(t *testing.T) {
	s := fleet(map[string]map[string]Counts{
		"A": {"prefill": {3, 3, 3}, "decode": {6, 6, 6}},
		"B": {"prefill": {1, 1, 1}, "decode": {2, 2, 2}},
	}, 1)
	s.DS["spec"] = Object{"rolloutStrategy": Object{"canary": Object{"percent": 25}}}
	obj(s.DS["status"])["conditions"] = []any{Object{"type": "Progressing", "reason": "CanaryHeld", "status": "True", "observedGeneration": 2}}
	require.True(t, canarySettled(s, pair(3, 6), pair(1, 2), 25, false))
	require.False(t, canarySettled(s, pair(2, 4), pair(2, 4), 25, false), "total Ready alone cannot prove the requested split")
	for name, change := range map[string]func(*Snapshot){
		"unready Pod":  func(s *Snapshot) { obj(objects(at(s.Pods[0], "status", "conditions"))[0])["status"] = "False" },
		"stale status": func(s *Snapshot) { obj(s.DS["status"])["observedGeneration"] = 1 },
		"stale hold":   func(s *Snapshot) { objects(at(s.DS, "status", "conditions"))[0]["observedGeneration"] = 1 },
		"pending assignments": func(s *Snapshot) {
			obj(s.LWS[0]["metadata"])["annotations"] = Object{Prefix + "subrole-plan": "pending"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := json.Marshal(s)
			require.NoError(t, err)
			var changed Snapshot
			require.NoError(t, json.Unmarshal(data, &changed))
			change(&changed)
			require.False(t, canarySettled(changed, pair(3, 6), pair(1, 2), 25, false))
		})
	}
}

func TestCanarySafetyChecksPhysicalSurgeAndReadyFloor(t *testing.T) {
	before := fleet(map[string]map[string]Counts{"A": {"prefill": {4, 4, 4}, "decode": {8, 8, 8}}}, 1)
	for _, counts := range []Counts{{4, 3, 4}, {7, 4, 7}} {
		l := testLab(t, &fakeExecutor{})
		guard := canarySafety(l, before, pair(4, 8))
		bad := fleet(map[string]map[string]Counts{"A": {"prefill": counts, "decode": {8, 8, 8}}}, 1)
		require.Error(t, catch(func() { guard(bad) }))
	}
	// Raw4/8 Ready is insufficient when B's last Prefill has gone but its
	// remaining Decode is still needed to cover A's incomplete replacement.
	l := testLab(t, &fakeExecutor{})
	incomplete := fleet(map[string]map[string]Counts{
		"A": {"prefill": {4, 4, 4}, "decode": {7, 7, 7}},
		"B": {"prefill": {0, 0, 0}, "decode": {1, 1, 1}},
	}, 1)
	require.ErrorContains(t, catch(func() { canarySafety(l, before, pair(4, 8))(incomplete) }), "same-revision serving floor")
	// A protected A plus a complete C is valid after the intermediate B drains.
	chain := fleet(map[string]map[string]Counts{
		"A": {"prefill": {2, 2, 2}, "decode": {4, 4, 4}},
		"C": {"prefill": {2, 2, 2}, "decode": {4, 4, 4}},
	}, 1)
	require.NoError(t, catch(func() { canarySafety(l, before, pair(4, 8))(chain) }))
	chain.DS["spec"] = Object{"rolloutStrategy": Object{"canary": Object{"percent": 50}}}
	obj(chain.DS["status"])["conditions"] = []any{Object{"type": "Progressing", "reason": "CanaryHeld", "status": "True", "observedGeneration": 2}}
	require.True(t, canaryVersionsSettled(chain, map[string]Targets{"A": pair(2, 4), "B": pair(0, 0), "C": pair(2, 4)}, 50, false))
	frozen := canaryStableIdentity(chain)
	obj(chain.Pods[0]["metadata"])["uid"] = "replacement-pod"
	require.NotEqual(t, frozen, canaryStableIdentity(chain), "A replacement must not pass just because its Ready count is unchanged")
}

func TestCanaryBootstrapNeedsFreshMatchingEvent(t *testing.T) {
	before := fleet(map[string]map[string]Counts{"A": {"prefill": {4, 4, 4}, "decode": {8, 8, 8}}}, 1)
	obj(before.DS["metadata"])["uid"] = "this-set"
	extra := fleet(map[string]map[string]Counts{
		"A": {"prefill": {4, 4, 4}, "decode": {8, 8, 8}},
		"B": {"prefill": {1, 1, 1}, "decode": {2, 1, 2}},
	}, 1)
	obj(extra.DS["metadata"])["uid"] = "this-set"
	event := Object{"metadata": Object{"uid": "bootstrap"}, "reason": "BootstrapSurge", "count": 1,
		"involvedObject": Object{"uid": "this-set"}, "message": "Created one bootstrap replica for roles [decode]"}
	l := testLab(t, &fakeExecutor{})
	guard := canarySafety(l, before, pair(4, 8))
	require.False(t, guard(extra), "a sampled extra slot cannot pass before its Event arrives")
	require.False(t, guard(before), "returning within the ceiling does not erase missing evidence")
	for _, change := range []Object{
		{"involvedObject": Object{"uid": "other-set"}},
		{"message": "Created one bootstrap replica for roles [prefill]"},
	} {
		wrong := clone(event)
		for key, value := range change {
			wrong[key] = value
		}
		extra.Events = []Object{wrong}
		require.False(t, guard(extra), "unrelated Events cannot authorize the Decode slot")
	}
	extra.Events = []Object{event}
	require.True(t, guard(extra))
	before.Events = extra.Events
	require.False(t, canarySafety(l, before, pair(4, 8))(extra), "old Events do not authorize a later stage")
}

func TestCanaryFullPercentageFinalizes(t *testing.T) {
	s := fleet(map[string]map[string]Counts{"B": {"prefill": {4, 4, 4}, "decode": {8, 8, 8}}}, 1)
	s.DS["spec"] = Object{"rolloutStrategy": Object{"canary": Object{"percent": 100}}}
	condition := Object{"type": "Progressing", "reason": "CanaryHeld", "status": "True", "observedGeneration": 2}
	obj(s.DS["status"])["conditions"] = []any{condition}
	require.False(t, canarySettled(s, pair(0, 0), pair(4, 8), 100, false))
	condition["type"], condition["reason"] = "Available", "AllRolesReady"
	require.True(t, canarySettled(s, pair(0, 0), pair(4, 8), 100, false))
	delete(obj(at(s.DS, "spec", "rolloutStrategy", "canary")), "percent")
	require.True(t, canarySettled(s, pair(0, 0), pair(4, 8), -1, false))
}

func TestCanaryQueuedDemandAndRetainedPairAreNotSettled(t *testing.T) {
	for _, requested := range []Targets{pair(8, 16), pair(1, 8)} {
		s := fleet(map[string]map[string]Counts{
			"A": {"prefill": {1, 1, 1}, "decode": {4, 4, 4}},
			"B": {"prefill": {1, 1, 1}, "decode": {4, 4, 4}},
		}, 1)
		s.DS["spec"] = Object{"rolloutStrategy": Object{"canary": Object{"percent": 50}}}
		status := obj(s.DS["status"])
		status["canary"] = Object{"settled": false}
		status["conditions"] = []any{Object{"type": "Progressing", "reason": "RolloutInProgress", "status": "True", "observedGeneration": 2}}
		versions := map[string]Targets{"A": pair(1, 4), "B": pair(1, 4)}
		require.True(t, canaryObserved(s, versions, requested, 50, false, false))
		require.False(t, canaryObserved(s, versions, requested, 50, false, true))
		status["canary"] = Object{"settled": true}
		require.False(t, canaryObserved(s, versions, requested, 50, false, false))
	}
}

func TestCanaryPeerResumeDoesNotCountIncompleteRevisions(t *testing.T) {
	before := fleet(map[string]map[string]Counts{
		"A": {"prefill": {1, 1, 1}, "decode": {}},
		"B": {"prefill": {1, 1, 1}, "decode": {}},
	}, 1)
	resumed := fleet(map[string]map[string]Counts{
		"A": {"prefill": {1, 1, 1}, "decode": {1, 1, 1}},
		"B": {"prefill": {1, 1, 1}, "decode": {}},
	}, 1)
	l := testLab(t, &fakeExecutor{})
	guard := canarySafety(l, before, pair(1, 1))
	require.NoError(t, catch(func() { guard(resumed) }))
	require.ErrorContains(t, catch(func() { guard(before) }), "floor", "the newly observed serving capacity is protected")
}

func TestCanaryUpdatePatchesControlsCountsAndTemplateTogether(t *testing.T) {
	parent := RoleSpec("model", 1, "Hash", "A", 1, 0, 1, false)
	delete(obj(parent["spec"]), "replicas")
	parent["subRoles"] = childList(pair(4, 8))
	ds := Object{"spec": Object{"roles": []any{parent}}}
	executor := &fakeExecutor{run: func(c command) ([]byte, []byte, error) {
		if slices.Contains(c.args, "get") {
			return []byte(jsonText(ds)), nil, nil
		}
		return nil, nil, nil
	}}
	l := testLab(t, executor)
	percent := 25
	require.NoError(t, catch(func() {
		l.Update(Update{Version: "B", CanaryPercent: &percent, Counts: Targets{"model/prefill": 8, "model/decode": 16}})
	}))
	require.Len(t, executor.calls, 2, "one read and one atomic patch")
	var patch Object
	call := executor.calls[1]
	require.NoError(t, json.Unmarshal([]byte(call.args[slices.Index(call.args, "-p")+1]), &patch))
	require.Equal(t, 25, integer(at(patch, "spec", "rolloutStrategy", "canary", "percent")))
	role := objects(at(patch, "spec", "roles"))[0]
	require.Nil(t, at(role, "spec", "replicas"), "subroles must not acquire parent replicas")
	require.Equal(t, "B", at(role, "spec", "leaderWorkerTemplate", "workerTemplate", "metadata", "labels", VersionLabel))
	children := objects(role["subRoles"])
	require.Equal(t, 16, integer(children[0]["replicas"])) // childList sorts names.
	require.Equal(t, 8, integer(children[1]["replicas"]))
	executor.calls = nil
	require.NoError(t, catch(func() { l.Update(Update{ExternalRoles: []string{"model/prefill", "model/decode"}}) }))
	call = executor.calls[1]
	require.NoError(t, json.Unmarshal([]byte(call.args[slices.Index(call.args, "-p")+1]), &patch))
	for _, child := range objects(objects(at(patch, "spec", "roles"))[0]["subRoles"]) {
		require.Nil(t, child["replicas"])
		require.Equal(t, "External", at(child, "scaling", "mode"))
	}
}
