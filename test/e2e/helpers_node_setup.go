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

// It is a temporary hack to be replaced in the future once the operator is available
// Upstream node setup, the default H.SetupNodes: discover the PCI NICs of
// every worker, bind them to vfio-pci, create the DPDK bridges with an uplink
// from two different NUMA nodes, and resolve the TOPOLOGY_PCI_* devices the
// topology specs use.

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
	uplink0 nicInfo // plat.bridge0 uplink
	uplink1 nicInfo // plat.bridge1 uplink, on another NUMA node
	topo1   nicInfo // TOPOLOGY_PCI_NUMA1, NUMA of uplink0
	topo2   nicInfo // TOPOLOGY_PCI_NUMA2, NUMA of uplink1
	bond    nicInfo // TOPOLOGY_PCI_NUMA_BOND, NUMA of topo1
}

func (p nicPlan) pcis() []string {
	return []string{p.uplink0.PCI, p.uplink1.PCI, p.topo1.PCI, p.topo2.PCI, p.bond.PCI}
}

func (p nicPlan) nics() []nicInfo {
	return []nicInfo{p.uplink0, p.uplink1, p.topo1, p.topo2, p.bond}
}

// setupUpstreamNodes prepares every worker and resolves the topologyPCI_*
// variables. numaWanted says whether the run selected a spec carrying the
// "numa" label: only then is a second NUMA node, and a spare NIC on it,
// required.
func setupUpstreamNodes(ctx context.Context, numaWanted bool) {
	GinkgoHelper()

	if EnvBool(SkipNodeSetupEnvVar, false) {
		GinkgoWriter.Printf("[node-setup] %s set, leaving the nodes alone\n", SkipNodeSetupEnvVar)
		return
	}

	waitForOVSPodsReady(ctx)

	// The database outlives the DaemonSet, so a run that died before its
	// teardown would otherwise hand this one its leftovers.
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

	// topologyPCI_* is suite-wide, so every worker has to resolve to the same
	// devices.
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

// planNICs gives each NIC a role. An address pinned through a TOPOLOGY_PCI_*
// env var keeps the role it was given and is taken out of the pool, so the
// uplinks never steal a device the run asked the topology specs to use.
//
// The uplinks come from two different NUMA nodes and the topology devices are
// the spare NICs of those same nodes, so a topology spec always gets a device
// no bridge is already using.
func planNICs(node string, nics []nicInfo, numaWanted bool) nicPlan {
	GinkgoHelper()

	var p nicPlan
	p.topo1, nics = takePinnedNIC(node, nics, "TOPOLOGY_PCI_NUMA1", TopologyPCI1)
	p.topo2, nics = takePinnedNIC(node, nics, "TOPOLOGY_PCI_NUMA2", TopologyPCI2)
	p.bond, nics = takePinnedNIC(node, nics, "TOPOLOGY_PCI_NUMA_BOND", TopologyPCIBond)

	byNUMA := map[int][]nicInfo{}
	var numas []int
	for _, n := range nics {
		if _, seen := byNUMA[n.NUMA]; !seen {
			numas = append(numas, n.NUMA)
		}
		byNUMA[n.NUMA] = append(byNUMA[n.NUMA], n)
	}
	sort.Ints(numas)

	Expect(len(nics)).To(BeNumerically(">=", 2),
		"worker %s has %d usable PCI NICs left, the %s and %s uplinks need 2",
		node, len(nics), Plat.Bridge0, Plat.Bridge1)

	if len(numas) >= 2 {
		a, b := byNUMA[numas[0]], byNUMA[numas[1]]
		p.uplink0, p.uplink1 = a[0], b[0]
		fillEmpty(&p.topo1, at(a, 1))
		fillEmpty(&p.bond, at(a, 2))
		fillEmpty(&p.topo2, at(b, 1))
	} else {
		// A flat cluster still gets its uplinks and every non-NUMA tier.
		a := byNUMA[numas[0]]
		p.uplink0, p.uplink1 = a[0], a[1]
		fillEmpty(&p.topo1, at(a, 2))
		fillEmpty(&p.bond, at(a, 3))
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

	Expect(len(numas)).To(BeNumerically(">=", 2),
		"a %q spec was selected but worker %s exposes NICs on a single NUMA node; "+
			"bring the cluster up with KUBEVIRT_NUM_NUMA_NODES=2", Numa, node)
	Expect(p.topo1.PCI).NotTo(BeEmpty(),
		"a %q spec was selected but worker %s has no spare NIC on NUMA %d; "+
			"raise KUBEVIRT_NUM_SECONDARY_NICS", Numa, node, numas[0])
	Expect(p.topo2.PCI).NotTo(BeEmpty(),
		"a %q spec was selected but worker %s has no spare NIC on NUMA %d; "+
			"raise KUBEVIRT_NUM_SECONDARY_NICS", Numa, node, numas[1])
	return p
}

// takePinnedNIC resolves a manually set TOPOLOGY_PCI_* address against the
// discovered NICs and removes it from the pool.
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

// teardownUpstreamNodes is the default H.TeardownNodes. It walks Workers and
// not nodePlans, so a run that failed halfway through the setup is cleaned up
// too.
func teardownUpstreamNodes(ctx context.Context) {
	// Guard rail: never wipe the database of a cluster that is not upstream
	// k8s with the suite's own OVS DaemonSet. Anywhere else the bridges
	// belong to the cluster, not to the suite.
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

// clearOVSDatabase empties the node's OVSDB: every bridge with its ports, and
// the other_config the DaemonSet entrypoint reapplies on each start. Best
// effort: it also runs against an already broken cluster.
func clearOVSDatabase(ctx context.Context, nodeName string) {
	out, err := H.OvsExec(ctx, nodeName, "ovs-vsctl", "list-br")
	if err != nil {
		GinkgoWriter.Printf("[node-teardown] %s: cannot list bridges: %v\n", nodeName, err)
		return
	}
	for _, br := range strings.Fields(out) {
		if _, err := H.OvsExec(ctx, nodeName, "ovs-vsctl", "--if-exists", "del-br", br); err != nil {
			GinkgoWriter.Printf("[node-teardown] %s: cannot delete bridge %s: %v\n", nodeName, br, err)
			continue
		}
		GinkgoWriter.Printf("[node-teardown] %s: bridge %s removed\n", nodeName, br)
	}
	if _, err := H.OvsExec(ctx, nodeName, "ovs-vsctl", "clear", "Open_vSwitch", ".", "other_config"); err != nil {
		GinkgoWriter.Printf("[node-teardown] %s: cannot clear other_config: %v\n", nodeName, err)
	}
}

// nodePlans is what setupUpstreamNodes resolved, kept so the bridges can be
// put back after a spec stops and starts the OVS DaemonSet.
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

// waitForOVSPodsReady gates the setup on the OVS DaemonSet: every node command
// below runs inside one of its pods.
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

// prepareVFIO must run before the first bind: no-IOMMU mode cannot be turned
// on once vfio holds a device.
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

// discoverNICs lists the PCI Ethernet devices the suite may take over, in PCI
// address order, leaving out the management NIC and anything else carrying a
// global address. Devices are found by PCI address and never by interface
// name: a NIC already on vfio-pci has no netdev at all, which is the state a
// second run against the same cluster starts from.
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
	// A device DPDK could not attach stays in the database with an error set,
	// so the port existing is not proof that it works.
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
// complete by the time BeforeSuite evaluates the run's label filter.
var numaLabelSets [][]string

// numaLabels is Label() for a spec that needs two NUMA nodes. Pass the
// effective labels, the ones inherited from the containers included.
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
