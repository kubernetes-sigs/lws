// Copyright 2026 The Kubernetes Authors.
// SPDX-License-Identifier: Apache-2.0
package harness

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRoleChangeHoldProtectsOriginalRoleSet(t *testing.T) {
	for _, tc := range []struct {
		name, held  string
		old, target Targets
	}{
		{"split", "decode", Targets{"aggregate": 2}, pair(2, 2)},
		{"add", "encode", pair(2, 2), Targets{"encode": 2, "prefill": 2, "decode": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counts := func() map[string]map[string]Counts {
				out := map[string]map[string]Counts{"A": {}, "B": {}}
				for role, n := range tc.old {
					out["A"][role] = Counts{n, n, n}
				}
				for role := range tc.target {
					ready := 1
					if role == tc.held {
						ready = 0
					}
					out["B"][role] = Counts{1, ready, 1}
				}
				return out
			}
			check := func(c map[string]map[string]Counts) error {
				return catch(func() { roleChangeHoldSafety(testLab(t, &fakeExecutor{}), fleet(c, 1), tc.old, tc.target, tc.held) })
			}
			require.NoError(t, check(counts()))
			if tc.name == "split" {
				allowed := counts()
				allowed["A"]["aggregate"] = Counts{1, 1, 1}
				require.NoError(t, check(allowed))
			}
			for role := range tc.old {
				bad := counts()
				n := 0
				if _, retained := tc.target[role]; retained {
					n = 1
				}
				bad["A"][role] = Counts{n, n, n}
				require.ErrorContains(t, check(bad), "Incomplete B drained old "+role)
			}
			bad := counts()
			bad["B"][tc.held] = Counts{1, 1, 1}
			require.ErrorContains(t, check(bad), "Held role became Ready")
			bad = counts()
			bad["B"][tc.held] = Counts{5, 0, 5}
			require.ErrorContains(t, check(bad), "surge ceiling")
		})
	}
}
