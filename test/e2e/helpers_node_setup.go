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

package e2e

// Temporary hack until the operator exists. The default H.SetupNodes, for
// the kubevirtci cluster only: discovers the worker NICs, binds them to
// vfio-pci and creates the DPDK bridges. Destructive on every run; a
// downstream platform replaces it or sets E2E_SKIP_NODE_SETUP.

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	uplinkPort0 = "dpdk-uplink0"
	uplinkPort1 = "dpdk-uplink1"

	uplinkPort1MTU = 1500

	SkipNodeSetupEnvVar = "E2E_SKIP_NODE_SETUP"
)

type nicInfo struct {
	PCI    string
	NUMA   int
	Driver string
	// Empty once the device is bound to vfio-pci.
	Iface string
}

func (n nicInfo) String() string {
	return fmt.Sprintf("%s (NUMA %d, driver %s, iface %s)",
		n.PCI, n.NUMA, OrDash(n.Driver), OrDash(n.Iface))
}

// nicPlan is the role each NIC of a node plays.
type nicPlan struct {
	uplink0 nicInfo // plat.bridge0 uplink, prefers topo1's cell
	uplink1 nicInfo // plat.bridge1 uplink, prefers topo2's cell
	topo1   nicInfo // TOPOLOGY_PCI_NUMA1
	topo2   nicInfo // TOPOLOGY_PCI_NUMA2, never topo1's cell
	bond    nicInfo // TOPOLOGY_PCI_NUMA_BOND, always topo1's cell
}

func (p nicPlan) pcis() []string {
	return []string{p.uplink0.PCI, p.uplink1.PCI, p.topo1.PCI, p.topo2.PCI, p.bond.PCI}
}

func (p nicPlan) nics() []nicInfo {
	return []nicInfo{p.uplink0, p.uplink1, p.topo1, p.topo2, p.bond}
}

// setupUpstreamNodes prepares every worker and resolves the topologyPCI_*
// variables. numaWanted says a "numa" spec was selected, which needs a second
// NUMA node and a spare NIC on it.
func setupUpstreamNodes(ctx context.Context, numaWanted bool) {
	GinkgoHelper()

	if EnvBool(SkipNodeSetupEnvVar, false) {
		GinkgoWriter.Printf("[node-setup] %s set, leaving the nodes alone\n", SkipNodeSetupEnvVar)
		return
	}

	waitForOVSPodsReady(ctx)

	// The database outlives the DaemonSet; clear leftovers of dead runs.
	for _, node := range Workers {
		clearOVSDatabase(ctx, node)
	}

	plans := map[string]nicPlan{}
	for _, node := range Workers {
		prepareVFIO(ctx, node)

		nics := discoverNICs(ctx, node)
		for _, n := range nics {
			GinkgoWriter.Printf("[node-setup] %s: candidate %s\n", node, n)
		}
		plans[node] = planNICs(node, nics, numaWanted)
	}

	// topologyPCI_* is suite-wide: all workers must resolve the same devices.
	ref := plans[Workers[0]]
	for _, node := range Workers[1:] {
		Expect(plans[node].pcis()).To(Equal(ref.pcis()),
			"worker %s resolved different NICs than %s; the suite needs identically wired workers",
			node, Workers[0])
	}

	for _, node := range Workers {
		for _, nic := range plans[node].nics() {
			if nic.PCI != "" {
				bindToVFIO(ctx, node, nic)
			}
		}
	}
	nodePlans = plans
	ensureNodeBridges(ctx)

	TopologyPCI1, TopologyPCI2, TopologyPCIBond = ref.topo1.PCI, ref.topo2.PCI, ref.bond.PCI
	GinkgoWriter.Printf("[node-setup] TOPOLOGY_PCI_NUMA1=%s NUMA2=%s NUMA_BOND=%s\n",
		OrDash(TopologyPCI1), OrDash(TopologyPCI2), OrDash(TopologyPCIBond))
}

// planNICs gives each NIC a role. Pinned TOPOLOGY_PCI_* leave the pool; the
// rest are picked relative to their NUMA cells, then the plan is validated.
func planNICs(node string, nics []nicInfo, numaWanted bool) nicPlan {
	GinkgoHelper()

	var p nicPlan
	p.topo1, nics = takePinnedNIC(node, nics, "TOPOLOGY_PCI_NUMA1", TopologyPCI1)
	p.topo2, nics = takePinnedNIC(node, nics, "TOPOLOGY_PCI_NUMA2", TopologyPCI2)
	p.bond, nics = takePinnedNIC(node, nics, "TOPOLOGY_PCI_NUMA_BOND", TopologyPCIBond)

	byNUMA, numas := groupByNUMA(nics)

	Expect(len(nics)).To(BeNumerically(">=", 2),
		"worker %s has %d usable PCI NICs left, the %s and %s uplinks need 2",
		node, len(nics), Plat.Bridge0, Plat.Bridge1)

	cellA, cellB := resolveNUMACells(numas, p.topo1, p.topo2, p.bond)
	p = assignRoles(p, byNUMA, numas, cellA, cellB)

	// Invariants: fail here with a fix hint, not in a spec as a timeout.
	if p.topo1.PCI != "" && p.topo2.PCI != "" {
		Expect(p.topo1.NUMA).NotTo(Equal(p.topo2.NUMA),
			"worker %s: the topology tiers %s and %s are both on NUMA node %d; "+
				"TOPOLOGY_PCI_NUMA1 and TOPOLOGY_PCI_NUMA2 must sit on different cells",
			node, p.topo1.PCI, p.topo2.PCI, p.topo1.NUMA)
	}
	if p.topo1.PCI != "" && p.bond.PCI != "" {
		Expect(p.bond.NUMA).To(Equal(p.topo1.NUMA),
			"worker %s: bond NIC %s is on NUMA node %d but must share the cell of "+
				"topology tier %s (NUMA %d); check the TOPOLOGY_PCI_NUMA1 and "+
				"TOPOLOGY_PCI_NUMA_BOND pins",
			node, p.bond.PCI, p.bond.NUMA, p.topo1.PCI, p.topo1.NUMA)
	}

	if !numaWanted {
		if TopologyPCI2 == "" {
			p.topo2 = nicInfo{}
		}
		if TopologyPCIBond == "" {
			p.bond = nicInfo{}
		}
		return p
	}

	// Unfilled topo2: the worker has no second NUMA cell.
	if p.topo2.PCI == "" {
		Expect(len(numas)).To(BeNumerically(">=", 2),
			"a %q spec was selected but worker %s exposes NICs on a single NUMA node; "+
				"bring the cluster up with KUBEVIRT_NUM_NUMA_NODES=2", Numa, node)
	}
	Expect(p.topo1.PCI).NotTo(BeEmpty(),
		"a %q spec was selected but worker %s has no spare NIC on NUMA %d; "+
			"raise KUBEVIRT_NUM_SECONDARY_NICS", Numa, node, cellA)
	Expect(p.topo2.PCI).NotTo(BeEmpty(),
		"a %q spec was selected but worker %s has no spare NIC on NUMA %d; "+
			"raise KUBEVIRT_NUM_SECONDARY_NICS", Numa, node, cellB)
	return p
}

// takePinnedNIC resolves a pinned TOPOLOGY_PCI_* address and removes it from
// the pool.
func takePinnedNIC(node string, nics []nicInfo, envName, pciAddr string) (nicInfo, []nicInfo) {
	GinkgoHelper()
	if pciAddr == "" {
		return nicInfo{}, nics
	}
	for i, n := range nics {
		if n.PCI == pciAddr {
			GinkgoWriter.Printf("[node-setup] %s: %s=%s pinned by the environment\n", node, envName, pciAddr)
			return n, append(nics[:i:i], nics[i+1:]...)
		}
	}
	Fail(fmt.Sprintf("%s=%s is not a usable PCI NIC of worker %s", envName, pciAddr, node))
	return nicInfo{}, nics
}

func fillEmpty(dst *nicInfo, src nicInfo) {
	if dst.PCI == "" {
		*dst = src
	}
}

func at(nics []nicInfo, i int) nicInfo {
	if i < len(nics) {
		return nics[i]
	}
	return nicInfo{}
}

// groupByNUMA buckets the pool per cell; numas is ascending.
func groupByNUMA(nics []nicInfo) (byNUMA map[int][]nicInfo, numas []int) {
	byNUMA = map[int][]nicInfo{}
	for _, n := range nics {
		if _, seen := byNUMA[n.NUMA]; !seen {
			numas = append(numas, n.NUMA)
		}
		byNUMA[n.NUMA] = append(byNUMA[n.NUMA], n)
	}
	sort.Ints(numas)
	return byNUMA, numas
}

// resolveNUMACells picks the tiers' cells: a topo1 or bond pin fixes cellA
// (the bond shares topo1's), a topo2 pin cellB; otherwise the lowest pool
// cells, kept apart. cellB is -1 on a flat pool.
func resolveNUMACells(numas []int, topo1, topo2, bond nicInfo) (cellA, cellB int) {
	cellA, cellB = -1, -1
	if topo1.PCI != "" {
		cellA = topo1.NUMA
	}
	if topo2.PCI != "" {
		cellB = topo2.NUMA
	}
	if cellA < 0 && bond.PCI != "" {
		cellA = bond.NUMA
	}
	if cellA < 0 {
		if cellA = cellOtherThan(numas, cellB); cellA < 0 {
			// Single-cell pool holding topo2: the check reports the clash.
			cellA = numas[0]
		}
	}
	if cellB < 0 {
		cellB = cellOtherThan(numas, cellA)
	}
	return cellA, cellB
}

// cellOtherThan returns the lowest pool cell != avoid; -1 if none.
func cellOtherThan(numas []int, avoid int) int {
	for _, numa := range numas {
		if numa != avoid {
			return numa
		}
	}
	return -1
}

// assignRoles fills the unpinned roles: uplink0/bond on topo1's cell,
// uplink1/topo2 on the other. Consumes byNUMA; flat or clashing cells fall
// back to a plain sequence.
func assignRoles(p nicPlan, byNUMA map[int][]nicInfo, numas []int, cellA, cellB int) nicPlan {
	if cellB >= 0 && cellB != cellA {
		p.uplink0 = takeUplink(byNUMA, numas, cellA)
		p.uplink1 = takeUplink(byNUMA, numas, cellB)
		fillSpare(&p.topo1, byNUMA, cellA)
		fillSpare(&p.bond, byNUMA, cellA)
		fillSpare(&p.topo2, byNUMA, cellB)
	} else {
		// A flat cluster still gets uplinks and non-NUMA tiers.
		a := byNUMA[numas[0]]
		p.uplink0, p.uplink1 = at(a, 0), at(a, 1)
		fillEmpty(&p.topo1, at(a, 2))
		fillEmpty(&p.bond, at(a, 3))
	}
	return p
}

// takeSpare pops the first NIC of a cell; no cross-cell fallback.
func takeSpare(byNUMA map[int][]nicInfo, cell int) nicInfo {
	q := byNUMA[cell]
	if len(q) == 0 {
		return nicInfo{}
	}
	byNUMA[cell] = q[1:]
	return q[0]
}

// fillSpare fills an unfilled role from its cell; a pool NIC is consumed
// only when the role is empty.
func fillSpare(dst *nicInfo, byNUMA map[int][]nicInfo, cell int) {
	if dst.PCI == "" {
		*dst = takeSpare(byNUMA, cell)
	}
}

// takeUplink pops a NIC preferring the given cell, else the lowest with one.
func takeUplink(byNUMA map[int][]nicInfo, numas []int, cell int) nicInfo {
	if n := takeSpare(byNUMA, cell); n.PCI != "" {
		return n
	}
	for _, numa := range numas {
		if n := takeSpare(byNUMA, numa); n.PCI != "" {
			return n
		}
	}
	return nicInfo{}
}

// teardownUpstreamNodes is the default H.TeardownNodes. Walks Workers, not
// nodePlans, so a failed-halfway setup is cleaned up too.
func teardownUpstreamNodes(ctx context.Context) {
	// Not the suite's to wipe outside its own DaemonSet.
	if !H.OVSAsDaemonSet {
		return
	}
	if EnvBool(SkipNodeSetupEnvVar, false) {
		return
	}
	for _, node := range Workers {
		clearOVSDatabase(ctx, node)
	}
	nodePlans = nil
}

// Teardown runs with context.Background(): bound each ovs-vsctl command so a
// hung one cannot stall the suite. ovs-vsctl exits on its own (25s) before
// the context deadline (30s) kills kubectl mid-flight.
const (
	ovsCleanupCmdTimeout   = 30 * time.Second
	ovsCleanupVsctlTimeout = 25 // seconds
)

// cleanupOvsExec runs one bounded ovs-vsctl cleanup command.
func cleanupOvsExec(ctx context.Context, nodeName string, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, ovsCleanupCmdTimeout)
	defer cancel()
	return H.OvsExec(cmdCtx, nodeName,
		append([]string{"ovs-vsctl", "--timeout", strconv.Itoa(ovsCleanupVsctlTimeout)}, args...)...)
}

// clearOVSDatabase empties the node's OVSDB: bridges and other_config. Best
// effort: also runs against a broken cluster.
func clearOVSDatabase(ctx context.Context, nodeName string) {
	out, err := cleanupOvsExec(ctx, nodeName, "list-br")
	if err != nil {
		GinkgoWriter.Printf("[node-teardown] %s: cannot list bridges: %v\n", nodeName, err)
		return
	}
	for _, br := range strings.Fields(out) {
		if _, err := cleanupOvsExec(ctx, nodeName, "--if-exists", "del-br", br); err != nil {
			GinkgoWriter.Printf("[node-teardown] %s: cannot delete bridge %s: %v\n", nodeName, br, err)
			continue
		}
		GinkgoWriter.Printf("[node-teardown] %s: bridge %s removed\n", nodeName, br)
	}
	if _, err := cleanupOvsExec(ctx, nodeName, "clear", "Open_vSwitch", ".", "other_config"); err != nil {
		GinkgoWriter.Printf("[node-teardown] %s: cannot clear other_config: %v\n", nodeName, err)
	}
}

// nodePlans is what setupUpstreamNodes resolved, so the bridges can be put
// back after a DaemonSet restart.
var nodePlans map[string]nicPlan

func ensureNodeBridges(ctx context.Context) {
	GinkgoHelper()
	for node, p := range nodePlans {
		for _, br := range []string{Plat.Bridge0, Plat.Bridge1, Plat.Bridge2, Plat.TopoBridge} {
			ensureBridge(ctx, node, br)
		}
		ensureUplink(ctx, node, Plat.Bridge0, uplinkPort0, p.uplink0.PCI, 0)
		ensureUplink(ctx, node, Plat.Bridge1, uplinkPort1, p.uplink1.PCI, uplinkPort1MTU)
	}
}

// waitForOVSPodsReady gates the setup on the OVS DaemonSet every node command
// runs in.
func waitForOVSPodsReady(ctx context.Context) {
	GinkgoHelper()
	EventuallyWithOffset(1, func(g Gomega) {
		for _, node := range Workers {
			pods, err := CS.CoreV1().Pods(DriverNamespace).List(ctx, metav1.ListOptions{
				LabelSelector: "app=ovs",
				FieldSelector: "spec.nodeName=" + node,
			})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pods.Items).NotTo(BeEmpty(), "no OVS pod on worker %s", node)
			for _, c := range pods.Items[0].Status.ContainerStatuses {
				g.Expect(c.Ready).To(BeTrue(), "container %s of OVS pod %s is not ready", c.Name, pods.Items[0].Name)
			}
		}
	}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
}

// prepareVFIO must run before the first bind: no-IOMMU mode cannot be enabled
// once vfio holds a device. Enables the module's unsafe no-IOMMU mode when
// the node has no IOMMU groups.
func prepareVFIO(ctx context.Context, nodeName string) {
	GinkgoHelper()
	const script = `modprobe vfio-pci || true
if [ -z "$(ls -A /sys/kernel/iommu_groups 2>/dev/null)" ]; then
  echo 1 > /sys/module/vfio/parameters/enable_unsafe_noiommu_mode 2>/dev/null \
    || echo "node-setup: could not enable vfio no-IOMMU mode" >&2
fi`
	_, err := H.NodeExec(ctx, nodeName, "sh", "-c", script)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "prepare vfio on %s", nodeName)
}

// discoverNICs lists the PCI Ethernet devices the suite may take over,
// skipping the management NIC and interfaces with a global address. Matched
// by PCI address, not name: a NIC on vfio-pci has no netdev.
func discoverNICs(ctx context.Context, nodeName string) []nicInfo {
	GinkgoHelper()

	const script = `set -u
SYS=/sys

mgmt=$(ip -o route show default | sed -n 's/.* dev \([^ ]*\) .*/\1/p' | head -n 1)
mgmt_pci=""
if [ -n "$mgmt" ]; then
  p=$(readlink -f "$SYS/class/net/$mgmt/device" 2>/dev/null)
  while [ -n "$p" ] && [ "$p" != / ]; do
    if [ -e "$SYS/bus/pci/devices/${p##*/}" ]; then mgmt_pci=${p##*/}; break; fi
    p=${p%/*}
  done
fi
echo "MGMT ${mgmt:--} ${mgmt_pci:--}"

for dev in "$SYS"/bus/pci/devices/*; do
  pci=${dev##*/}
  case "$(cat "$dev/class" 2>/dev/null)" in
    0x0200*) ;;
    *) continue ;;
  esac
  if [ "$pci" = "$mgmt_pci" ]; then continue; fi

  iface=$(ls -d "$dev"/net/* "$dev"/*/net/* 2>/dev/null | head -n 1)
  iface=${iface##*/}
  if [ -n "$iface" ] && ip -o addr show dev "$iface" scope global 2>/dev/null | grep -q .; then
    echo "SKIP $pci $iface carries a global address"
    continue
  fi

  drv=""
  if [ -L "$dev/driver" ]; then drv=$(basename "$(readlink -f "$dev/driver")"); fi
  numa=$(cat "$dev/numa_node" 2>/dev/null)
  echo "NIC $pci ${numa:--1} ${drv:--} ${iface:--}"
done`

	out, err := H.NodeExec(ctx, nodeName, "sh", "-c", script)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "discover NICs on %s", nodeName)

	var nics []nicInfo
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "MGMT", "SKIP":
			GinkgoWriter.Printf("[node-setup] %s: %s\n", nodeName, strings.TrimSpace(line))
		case "NIC":
			if len(f) < 5 {
				continue
			}
			numaNode, err := strconv.Atoi(f[2])
			if err != nil || numaNode < 0 {
				numaNode = 0
			}
			nics = append(nics, nicInfo{PCI: f[1], NUMA: numaNode, Driver: undash(f[3]), Iface: undash(f[4])})
		}
	}
	sort.Slice(nics, func(i, j int) bool { return nics[i].PCI < nics[j].PCI })
	return nics
}

func bindToVFIO(ctx context.Context, nodeName string, nic nicInfo) {
	GinkgoHelper()
	if nic.Driver == vfioDriver {
		return
	}
	if nic.Iface != "" {
		_, _ = H.NodeExec(ctx, nodeName, "ip", "link", "set", nic.Iface, "down")
	}
	ensurePCIDriver(ctx, nodeName, nic.PCI, vfioDriver)
}

// mtu <= 0 leaves the uplink on the OVS default.
func ensureUplink(ctx context.Context, nodeName, bridgeName, portName, pciAddr string, mtu int) {
	GinkgoHelper()
	if pciAddr == "" {
		return
	}
	addOvsDPDKPort(ctx, nodeName, bridgeName, portName, pciAddr)
	if mtu > 0 {
		_, err := H.OvsExec(ctx, nodeName,
			"ovs-vsctl", "set", "interface", portName, "mtu_request="+strconv.Itoa(mtu))
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "set mtu_request=%d on %s", mtu, portName)
	}
	waitForDPDKPort(ctx, nodeName, bridgeName, portName, pciAddr)
	// The port existing is not proof the device attached: check its error.
	ifaceErr, err := OvsInterfaceGet(ctx, nodeName, portName, "error")
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, strings.TrimSpace(ifaceErr)).To(Equal("[]"),
		"DPDK uplink %s (%s) on %s", portName, pciAddr, nodeName)
	if mtu > 0 {
		EventuallyWithOffset(1, func(g Gomega) {
			got, err := OvsInterfaceGet(ctx, nodeName, portName, "mtu")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(got)).To(Equal(strconv.Itoa(mtu)))
		}).WithTimeout(time.Minute).WithPolling(2*time.Second).Should(Succeed(),
			"DPDK uplink %s (%s) on %s did not come up with MTU %d", portName, pciAddr, nodeName, mtu)
	}
	GinkgoWriter.Printf("[node-setup] %s: %s -> %s on %s\n", nodeName, pciAddr, portName, bridgeName)
}

// numaLabelSets is filled at tree-construction time by numaLabels, so it is
// complete when BeforeSuite evaluates the label filter.
var numaLabelSets [][]string

// numaLabels is Label() for a spec that needs two NUMA nodes; pass the
// effective labels, inherited ones included.
func numaLabels(labels ...string) Labels {
	numaLabelSets = append(numaLabelSets, labels)
	return Label(labels...)
}

func numaSpecsSelected() bool {
	cfg, _ := GinkgoConfiguration()
	if strings.TrimSpace(cfg.LabelFilter) == "" {
		return true
	}
	filter, err := types.ParseLabelFilter(cfg.LabelFilter)
	if err != nil {
		return true
	}
	for _, set := range numaLabelSets {
		if filter(set) {
			return true
		}
	}
	return false
}

func OrDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func undash(s string) string {
	if s == "-" {
		return ""
	}
	return s
}
