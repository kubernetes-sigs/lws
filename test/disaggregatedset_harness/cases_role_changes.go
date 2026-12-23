// Copyright 2026 The Kubernetes Authors.
// SPDX-License-Identifier: Apache-2.0
package harness

import "time"

// Replace the complete roles list in one API update: Update.Names only renames
// existing entries and cannot model adding or removing a role.
func roleChangeSpecs(identity, version string, targets Targets, ready bool) []any {
	var specs []any
	for _, role := range keys(targets) {
		specs = append(specs, RoleSpec(role, targets[role], identity, version, 2, 0, 1, ready))
	}
	return specs
}

func roleSplit(l *Lab) {
	roleChange(l, Targets{"aggregate": 8}, pair(3, 5), "decode",
		"Replace one aggregate role (8 Pods) with 3 Prefill and 5 Decode Pods.")
}

func roleAdd(l *Lab) {
	roleChange(l, pair(2, 2), Targets{"encode": 2, "prefill": 2, "decode": 2}, "encode",
		"Add Encode to the existing Prefill and Decode roles.")
}

func roleChange(l *Lab, old, target Targets, heldRole, title string) {
	l.Checkpoint("Start with the original role set.", "Create A with "+describe(old)+"; every group becomes Ready. maxSurge=2, maxUnavailable=0.")
	if _, removed := old["aggregate"]; removed {
		l.Note("The removed aggregate role receives a minimum one-group unavailability allowance: one old group may drain before B is Ready; the remaining groups must stay Ready.")
	}
	l.createSet(roleChangeSpecs(l.Case.Identity, "A", old, true))
	l.Converge("A", old, 0)
	l.Checkpoint(title, "Replace spec.roles in one patch; B requests "+describe(target)+" with readiness closed.")
	l.Patch(Object{"spec": Object{"roles": roleChangeSpecs(l.Case.Identity, "B", target, false)}})

	guard := func(s Snapshot) { roleChangeHoldSafety(l, s, old, target, heldRole) }
	l.WaitFor("Every target role has a scheduled replacement group", func(s Snapshot) bool {
		guard(s)
		for role := range target {
			if l.Count(s, "B", role).Scheduled == 0 {
				return false
			}
		}
		return true
	})
	l.Checkpoint("Keep "+heldRole+" loading while the other new roles become Ready.",
		"Open B readiness for its peers. A must still serve its own complete role set.")
	for _, role := range keys(target) {
		if role != heldRole {
			l.Release("B", role, -1, nil)
		}
	}
	l.WaitFor("B peers are Ready while "+heldRole+" remains unready", func(s Snapshot) bool {
		guard(s)
		for role := range target {
			if role != heldRole && l.Count(s, "B", role).Ready == 0 {
				return false
			}
		}
		return true
	})
	l.Hold("Preserve A while B is missing a required Ready role", 8, func(s Snapshot) bool {
		guard(s)
		return true
	})
	l.Checkpoint("Release "+heldRole+" and finish replacing A.", "Open all B readiness files until only the requested role set remains.")
	l.Converge("B", target, 360*time.Second)
	l.Note("This checks controller workloads and readiness, not inference traffic. Router configuration and in-flight request draining need separate coordination.")
}

// B peers cannot replace A's serving capacity until B has every required
// role. Current roles keep maxUnavailable=0; removed roles receive the
// controller's minimum one-group unavailability allowance.
func roleChangeHoldSafety(l *Lab, s Snapshot, old, target Targets, heldRole string) {
	l.Assert(l.Count(s, "B", heldRole).Ready == 0, "Held role became Ready before its release")
	for role, desired := range old {
		floor := desired
		if _, retained := target[role]; !retained {
			floor = max(0, desired-1)
		}
		l.Assert(l.Count(s, "A", role).Ready >= floor, "Incomplete B drained old "+role+" capacity")
	}
	for role, desired := range target {
		l.Assert(l.Total(s, role, "spec") <= desired+2, "Role change exceeded "+role+" surge ceiling")
	}
}
