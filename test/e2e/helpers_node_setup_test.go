/*
 * Copyright 2026 Red Hat, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Internal: pure planning logic, testable without a cluster.

package e2e

import (
	"reflect"
	"testing"
)

func testNIC(pci string, numa int) nicInfo {
	return nicInfo{PCI: pci, NUMA: numa}
}

func TestResolveNUMACells(t *testing.T) {
	for _, tc := range []struct {
		name  string
		numas []int
		topo1 nicInfo
		topo2 nicInfo
		bond  nicInfo
		cellA int
		cellB int
	}{
		{
			name:  "no pins, two cells",
			numas: []int{0, 1},
			cellA: 0, cellB: 1,
		},
		{
			name:  "no pins, flat pool",
			numas: []int{0},
			cellA: 0, cellB: -1,
		},
		{
			name:  "topo1 pinned above the lowest cell",
			numas: []int{0, 1},
			topo1: testNIC("t1", 1),
			cellA: 1, cellB: 0,
		},
		{
			name:  "topo1 pinned on a third cell",
			numas: []int{0, 1, 2},
			topo1: testNIC("t1", 2),
			cellA: 2, cellB: 0,
		},
		{
			name:  "topo2 pinned on the lowest cell keeps topo1 off it",
			numas: []int{0, 1},
			topo2: testNIC("t2", 0),
			cellA: 1, cellB: 0,
		},
		{
			name:  "topo2 pinned on a middle cell",
			numas: []int{0, 1, 2},
			topo2: testNIC("t2", 1),
			cellA: 0, cellB: 1,
		},
		{
			name:  "both pinned, different cells",
			numas: []int{0, 1},
			topo1: testNIC("t1", 0),
			topo2: testNIC("t2", 1),
			cellA: 0, cellB: 1,
		},
		{
			name:  "both pinned to one cell",
			numas: []int{0, 1},
			topo1: testNIC("t1", 1),
			topo2: testNIC("t2", 1),
			cellA: 1, cellB: 1,
		},
		{
			name:  "topo2 pinned on the only pool cell",
			numas: []int{0},
			topo2: testNIC("t2", 0),
			cellA: 0, cellB: 0,
		},
		{
			name:  "topo2 pinned off the only pool cell",
			numas: []int{0},
			topo2: testNIC("t2", 1),
			cellA: 0, cellB: 1,
		},
		{
			name:  "topo1 pinned off the only pool cell",
			numas: []int{0},
			topo1: testNIC("t1", 1),
			cellA: 1, cellB: 0,
		},
		{
			name:  "bond pin anchors topo1's cell",
			numas: []int{0, 1},
			bond:  testNIC("tb", 1),
			cellA: 1, cellB: 0,
		},
		{
			name:  "bond pin loses to a topo1 pin",
			numas: []int{0, 1},
			topo1: testNIC("t1", 0),
			bond:  testNIC("tb", 1),
			cellA: 0, cellB: 1,
		},
		{
			name:  "bond pin with topo2 pin",
			numas: []int{0, 1},
			topo2: testNIC("t2", 0),
			bond:  testNIC("tb", 1),
			cellA: 1, cellB: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cellA, cellB := resolveNUMACells(tc.numas, tc.topo1, tc.topo2, tc.bond)
			if cellA != tc.cellA || cellB != tc.cellB {
				t.Errorf("resolveNUMACells() = (%d, %d), want (%d, %d)",
					cellA, cellB, tc.cellA, tc.cellB)
			}
		})
	}
}

func TestAssignRoles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pin   nicPlan
		pool  []nicInfo
		cellA int
		cellB int
		want  nicPlan
	}{
		{
			// Default kubevirtci shape: same picks as the old sequence.
			name:  "no pins, two cells",
			pool:  []nicInfo{testNIC("a0", 0), testNIC("a1", 0), testNIC("a2", 0), testNIC("b0", 1), testNIC("b1", 1)},
			cellA: 0, cellB: 1,
			want: nicPlan{
				uplink0: testNIC("a0", 0), uplink1: testNIC("b0", 1),
				topo1: testNIC("a1", 0), topo2: testNIC("b1", 1), bond: testNIC("a2", 0),
			},
		},
		{
			name: "topo1 pinned above the lowest cell",
			pin:  nicPlan{topo1: testNIC("t1", 1)},
			pool: []nicInfo{testNIC("a0", 0), testNIC("a1", 0), testNIC("b0", 1), testNIC("c0", 2)},
			// cellB avoids the pin, not merely numas[1].
			cellA: 1, cellB: 0,
			want: nicPlan{
				uplink0: testNIC("b0", 1), uplink1: testNIC("a0", 0),
				topo1: testNIC("t1", 1), topo2: testNIC("a1", 0),
			},
		},
		{
			name:  "topo2 pinned on the lowest cell",
			pin:   nicPlan{topo2: testNIC("t2", 0)},
			pool:  []nicInfo{testNIC("a0", 0), testNIC("a1", 0), testNIC("b0", 1), testNIC("b1", 1)},
			cellA: 1, cellB: 0,
			want: nicPlan{
				uplink0: testNIC("b0", 1), uplink1: testNIC("a0", 0),
				topo1: testNIC("b1", 1), topo2: testNIC("t2", 0),
			},
		},
		{
			name:  "flat pool",
			pool:  []nicInfo{testNIC("a0", 0), testNIC("a1", 0), testNIC("a2", 0), testNIC("a3", 0)},
			cellA: 0, cellB: -1,
			want: nicPlan{
				uplink0: testNIC("a0", 0), uplink1: testNIC("a1", 0),
				topo1: testNIC("a2", 0), bond: testNIC("a3", 0),
			},
		},
		{
			// Misconfiguration: must not panic; the check reports it.
			name:  "both tiers pinned to one cell",
			pin:   nicPlan{topo1: testNIC("t1", 0), topo2: testNIC("t2", 0)},
			pool:  []nicInfo{testNIC("a0", 0), testNIC("b0", 1), testNIC("b1", 1)},
			cellA: 0, cellB: 0,
			want: nicPlan{
				uplink0: testNIC("a0", 0),
				topo1:   testNIC("t1", 0), topo2: testNIC("t2", 0),
			},
		},
		{
			// Pinned cell dry: uplink falls back, tiers stay empty.
			name:  "uplink falls back off the pinned cell",
			pin:   nicPlan{topo1: testNIC("t1", 2)},
			pool:  []nicInfo{testNIC("a0", 0), testNIC("a1", 0), testNIC("b0", 1)},
			cellA: 2, cellB: 0,
			want: nicPlan{
				uplink0: testNIC("a0", 0), uplink1: testNIC("a1", 0),
				topo1: testNIC("t1", 2),
			},
		},
		{
			// Only the bond is pinned: topo1 must join its cell, not the
			// lowest one, or the plan needlessly fails validation.
			name:  "bond pin steers topo1 to its cell",
			pin:   nicPlan{bond: testNIC("tb", 1)},
			pool:  []nicInfo{testNIC("a0", 0), testNIC("a1", 0), testNIC("b0", 1), testNIC("b1", 1)},
			cellA: 1, cellB: 0,
			want: nicPlan{
				uplink0: testNIC("b0", 1), uplink1: testNIC("a0", 0),
				topo1: testNIC("b1", 1), topo2: testNIC("a1", 0), bond: testNIC("tb", 1),
			},
		},
		{
			// A pinned tier must not consume a spare its bond still needs.
			name:  "pinned topo1 leaves the bond its spare",
			pin:   nicPlan{topo1: testNIC("t1", 0)},
			pool:  []nicInfo{testNIC("a0", 0), testNIC("a1", 0), testNIC("b0", 1), testNIC("b1", 1)},
			cellA: 0, cellB: 1,
			want: nicPlan{
				uplink0: testNIC("a0", 0), uplink1: testNIC("b0", 1),
				topo1: testNIC("t1", 0), bond: testNIC("a1", 0), topo2: testNIC("b1", 1),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byNUMA, numas := groupByNUMA(tc.pool)
			got := assignRoles(tc.pin, byNUMA, numas, tc.cellA, tc.cellB)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("assignRoles() mismatch:\n got  %+v\n want %+v", got, tc.want)
			}
		})
	}
}
