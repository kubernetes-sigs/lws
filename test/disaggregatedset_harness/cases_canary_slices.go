// Copyright 2026 The Kubernetes Authors.
// SPDX-License-Identifier: Apache-2.0
package harness

import (
	"fmt"
	"strconv"
	"strings"
)

const sliceLabel = Prefix + "slice"

// sliceView prevents Ready capacity in a different slice from covering a gap.
func sliceView(s Snapshot, index int) Snapshot {
	view := Snapshot{DS: s.DS}
	workloads := map[string]bool{}
	for _, w := range s.LWS {
		if label(w, sliceLabel) == strconv.Itoa(index) {
			view.LWS = append(view.LWS, w)
			workloads[name(w)] = true
		}
	}
	for _, p := range s.Pods {
		if workloads[label(p, LWSLabel)] {
			view.Pods = append(view.Pods, p)
		}
	}
	return view
}

func sliceCanarySettled(l *Lab, s Snapshot, target string, percent int) bool {
	selected := 8 * percent / 100
	versions := map[string]Targets{}
	for _, version := range []string{"A", "B", "C"} {
		count := 0
		if version == "A" {
			count = 8 - selected
		} else if version == target {
			count = selected
		}
		versions[version] = canaryTargets(l, count, count)
	}
	if !canaryVersionsSettled(s, versions, percent, l.virtual) {
		return false
	}
	for index := range 8 {
		version := "A"
		if index < selected {
			version = target
		}
		for role := range canaryTargets(l, 1, 1) {
			c := l.Count(sliceView(s, index), version, role)
			if c.Spec != 1 || c.Ready != 1 {
				return false
			}
		}
	}
	return true
}

func sliceCanarySafety(l *Lab, s Snapshot) {
	for index := range 8 {
		view := sliceView(s, index)
		serving := Targets{}
		for _, version := range []string{"A", "B", "C"} {
			complete := true
			for role := range canaryTargets(l, 1, 1) {
				complete = complete && l.Count(view, version, role).Ready > 0
			}
			if complete {
				for role := range canaryTargets(l, 1, 1) {
					serving[role] += l.Count(view, version, role).Ready
				}
			}
		}
		for role := range canaryTargets(l, 1, 1) {
			l.Assert(serving[role] >= 1, fmt.Sprintf("Slice %d lost same-revision serving capacity for %s", index, role))
		}
		physical := Targets{}
		for _, workload := range view.LWS {
			physical[label(workload, RoleLabel)] += integer(at(workload, "spec", "replicas"), 1)
		}
		ceiling := 2 // One desired and one surge group per logical role per slice.
		if l.virtual {
			ceiling = 4 // Two children share the physical parent.
		}
		for parent, count := range physical {
			l.Assert(count <= ceiling, fmt.Sprintf("Slice %d exceeded requested surge for %s", index, parent))
		}
	}
}

func percentageCanarySlices(l *Lab) {
	l.virtual = strings.HasSuffix(l.Case.Name, "subroles")
	l.SetSlots(32)
	var specs []any
	if l.virtual {
		parent := RoleSpec("model", 1, l.Case.Identity, "A", 1, 0, 1, false)
		delete(obj(parent["spec"]), "replicas")
		parent["subRoles"] = childList(pair(1, 1))
		specs = append(specs, parent)
	} else {
		for _, role := range roles {
			specs = append(specs, RoleSpec(role, 1, l.Case.Identity, "A", 1, 0, 1, false))
		}
	}
	l.Apply(Object{"apiVersion": "disaggregatedset.x-k8s.io/v1", "kind": "DisaggregatedSet",
		"metadata": Object{"name": SetName}, "spec": Object{"slices": 8, "roles": specs}})
	l.StartObserver()
	l.Converge("A", canaryTargets(l, 8, 8), 0)
	l.Note("Eight Static slices, each with one Prefill and one Decode group. Whole slices promote in index order; maxSurge=1 and maxUnavailable=0 apply per logical role in each slice.")
	var frozen map[string]string
	for _, stage := range []struct {
		version string
		percent int
	}{{"B", 0}, {"B", 25}, {"B", 50}, {"C", 50}, {"C", 100}} {
		selected := 8 * stage.percent / 100
		l.Checkpoint(fmt.Sprintf("Slices: %s at %d%%; %d selected slices, %d on A.", stage.version, stage.percent, selected, 8-selected),
			"Commit the target templates and Slices percentage together. New groups start with application readiness closed.")
		l.Update(Update{Version: stage.version, CanaryPercent: &stage.percent, CanaryDimension: "Slices"})
		guard := func(s Snapshot) bool {
			sliceCanarySafety(l, s)
			if stage.version == "C" && stage.percent == 50 {
				l.Assert(jsonText(canaryStableIdentity(s)) == jsonText(frozen), "Whole-slice B→C replacement changed A's protected workloads or Pods")
			}
			return true
		}
		if stage.percent > 0 {
			l.WaitFor("New target groups schedule while the previous revision serves", func(s Snapshot) bool {
				guard(s)
				for role := range canaryTargets(l, 1, 1) {
					c := l.Count(s, stage.version, role)
					if c.Scheduled > c.Ready {
						return true
					}
				}
				return false
			})
			l.Hold("Loading target groups do not remove a slice's serving pair", 3, guard)
		}
		l.Checkpoint("Open readiness in selected slices.", "Allow both target roles to become Ready; the other slices must stay on A.")
		s := l.Wait(fmt.Sprintf("%d%%: exact whole-slice split on A and %s is Ready", stage.percent, stage.version), func(s Snapshot) bool {
			return guard(s) && sliceCanarySettled(l, s, stage.version, stage.percent)
		}, 0, 3, func(s Snapshot) { guard(s); l.Release(stage.version, "", -1, &s) })
		if stage.version == "B" && stage.percent == 50 {
			frozen = canaryStableIdentity(s)
			l.Checkpoint("Reject partial-canary configuration changes.", "Try 50→25, Slices→Groups, and 8→9 slices; each must be denied without changing the current specification.")
			for _, tc := range []struct {
				edit Object
				want string
			}{
				{Object{"rolloutStrategy": Object{"canary": Object{"percent": 25}}}, "cannot decrease percent"},
				{Object{"rolloutStrategy": Object{"canary": Object{"dimension": "Groups"}}}, "cannot change dimension"},
				{Object{"slices": 9}, "slice-count changes"},
			} {
				_, stderr, err := l.Options.Executor.Run(l.ctx, l.Options.Kubectl, l.Options.kube("-n", Namespace, "patch", DSResource, SetName, "--type=merge", "-p", jsonText(Object{"spec": tc.edit})), nil)
				l.Assert(err != nil && strings.Contains(string(stderr), tc.want), fmt.Sprintf("Partial slice-canary edit: expected rejection containing %q; got error %v, stderr %q", tc.want, err, stderr))
				l.Assert(jsonText(l.Snapshot().DS["spec"]) == jsonText(s.DS["spec"]), "Rejected edit mutated the DisaggregatedSet specification")
			}
		}
		l.Hold("Whole-slice split stays Ready without another trigger", 3, func(s Snapshot) bool {
			return guard(s) && sliceCanarySettled(l, s, stage.version, stage.percent)
		})
	}
	l.WaitFor("100% finalizes: only C workloads remain and canary status is cleared", func(s Snapshot) bool {
		for _, workload := range s.LWS {
			if VersionOf(workload) != "C" {
				return false
			}
		}
		return at(s.DS, "status", "canary") == nil && sliceCanarySettled(l, s, "C", 100)
	})
}
