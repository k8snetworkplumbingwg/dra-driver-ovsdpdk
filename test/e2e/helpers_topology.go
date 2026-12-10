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

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/dynamic-resource-allocation/api/metadata"
	"k8s.io/dynamic-resource-allocation/devicemetadata"
)

// --- Topology / Device Plugin helpers ---

// vfioDriver is the userspace PCI driver an OVS-DPDK port needs when the NIC
// is not bifurcated.
const vfioDriver = "vfio-pci"

// pciCurrentDriver returns the driver pciAddr is bound to on nodeName, or ""
// when the device is unbound.
func pciCurrentDriver(ctx context.Context, nodeName, pciAddr string) (string, error) {
	script := fmt.Sprintf(
		`if [ -L /sys/bus/pci/devices/%[1]q/driver ]; then `+
			`basename "$(readlink -f /sys/bus/pci/devices/%[1]q/driver)"; fi`, pciAddr)
	out, err := H.NodeExec(ctx, nodeName, "sh", "-c", script)
	if err != nil {
		return "", fmt.Errorf("read driver of PCI device %s on %s: %w", pciAddr, nodeName, err)
	}
	var driver string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			driver = line
		}
	}
	return driver, nil
}

// bindPCIDriver binds pciAddr on nodeName to driver, unbinding whatever holds
// it first.
func bindPCIDriver(ctx context.Context, nodeName, pciAddr, driver string) error {
	script := fmt.Sprintf(`set -e
pci=%q
want=%q
dev=/sys/bus/pci/devices/$pci
[ -e "$dev" ] || { echo "no such PCI device: $pci" >&2; exit 1; }
cur=""
if [ -L "$dev/driver" ]; then cur=$(basename "$(readlink -f "$dev/driver")"); fi
if [ -n "$want" ]; then modprobe "$want" || true; fi
if [ -n "$cur" ]; then echo "$pci" > "$dev/driver/unbind"; fi
echo "$want" > "$dev/driver_override"
echo "$pci" > /sys/bus/pci/drivers_probe || true
if [ "$want" != %q ]; then echo "" > "$dev/driver_override"; fi
`, pciAddr, driver, vfioDriver)

	if _, err := H.NodeExec(ctx, nodeName, "sh", "-c", script); err != nil {
		return fmt.Errorf("bind PCI device %s to driver %q on %s: %w", pciAddr, driver, nodeName, err)
	}
	return nil
}

// ensurePCIDriver binds pciAddr to want ("" meaning its own kernel driver)
// and waits for the bind to settle. It returns the driver the device was on
// before, so a caller that has to undo the change can.
func ensurePCIDriver(ctx context.Context, nodeName, pciAddr, want string) string {
	GinkgoHelper()
	ExpectWithOffset(1, pciAddr).NotTo(BeEmpty(), "cannot assign a driver without a PCI address")

	orig, err := pciCurrentDriver(ctx, nodeName, pciAddr)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())

	if orig != want {
		GinkgoWriter.Printf("[dpdk-driver] %s on %s: driver %q, binding to %q\n",
			pciAddr, nodeName, orig, want)
		ExpectWithOffset(1, bindPCIDriver(ctx, nodeName, pciAddr, want)).To(Succeed())
	}

	EventuallyWithOffset(1, func(g Gomega) {
		got, err := pciCurrentDriver(ctx, nodeName, pciAddr)
		g.Expect(err).NotTo(HaveOccurred())
		if want == "" {
			g.Expect(got).NotTo(Equal(vfioDriver), "%s should be on its kernel driver", pciAddr)
			g.Expect(got).NotTo(BeEmpty(), "%s is unbound, expected its kernel driver", pciAddr)
			return
		}
		g.Expect(got).To(Equal(want), "%s should be bound to %s", pciAddr, want)
	}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

	return orig
}

// assignDPDKDriver puts the device at pciAddr on the driver its OVS-DPDK port needs
func assignDPDKDriver(ctx context.Context, nodeName, pciAddr string) {
	GinkgoHelper()

	want := ""
	if VfioForPCI(pciAddr) {
		want = vfioDriver
	}

	orig, err := pciCurrentDriver(ctx, nodeName, pciAddr)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	if orig != want {
		DeferCleanup(func(ctx context.Context) {
			if err := bindPCIDriver(ctx, nodeName, pciAddr, orig); err != nil {
				GinkgoWriter.Printf("[dpdk-driver] restoring driver %q on %s: %v\n", orig, pciAddr, err)
			}
		})
	}
	ensurePCIDriver(ctx, nodeName, pciAddr, want)
}

// addDPDKPort makes portName exist as a DPDK interface on bridge, bound to
// pciAddr, through whatever mechanism the platform owns, then polls live OVS
// state to confirm the port landed as expected.
func addDPDKPort(ctx context.Context, nodeName, bridge, portName, pciAddr string) {
	GinkgoHelper()
	H.PrepareDPDKPort(ctx, nodeName, pciAddr)
	DeferCleanup(removeDPDKPort, context.Background(), nodeName, portName)
	H.CreateDPDKPort(ctx, nodeName, bridge, portName, pciAddr)

	waitForDPDKPort(ctx, nodeName, bridge, portName, pciAddr)
}

// addOvsDPDKPort creates the port with ovs-vsctl. It is the default
// H.CreateDPDKPort, and is also what addExtraDPDKPort uses on every
// platform.
func addOvsDPDKPort(ctx context.Context, nodeName, bridge, portName, pciAddr string) {
	GinkgoHelper()
	_, err := H.OvsExec(ctx, nodeName,
		"ovs-vsctl", "--may-exist", "add-port", bridge, portName,
		"--", "set", "interface", portName,
		"type=dpdk", "options:dpdk-devargs="+pciAddr)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "add DPDK port %s", portName)
}

// addExtraDPDKPort adds portName as a *second* DPDK interface on bridge,
// leaving the port already configured there in place
func addExtraDPDKPort(ctx context.Context, nodeName, bridge, portName, pciAddr string) {
	GinkgoHelper()
	ExpectWithOffset(1, pciAddr).NotTo(BeEmpty(),
		"a TOPOLOGY_PCI_NUMA* env var is required to configure DPDK interface %s but is not set", portName)
	assignDPDKDriver(ctx, nodeName, pciAddr)
	DeferCleanup(deleteOvsPort, context.Background(), nodeName, portName)

	addOvsDPDKPort(ctx, nodeName, bridge, portName, pciAddr)
	waitForDPDKPort(ctx, nodeName, bridge, portName, pciAddr)
}

// waitForDPDKPort polls live OVS state until portName exists on bridge as a
// DPDK interface bound to pciAddr.
func waitForDPDKPort(ctx context.Context, nodeName, bridge, portName, pciAddr string) {
	GinkgoHelper()
	EventuallyWithOffset(1, func(g Gomega) {
		bridgeName, err := H.OvsExec(ctx, nodeName, "ovs-vsctl", "port-to-br", portName)
		g.Expect(err).NotTo(HaveOccurred(), "DPDK port %s not found", portName)
		g.Expect(strings.TrimSpace(bridgeName)).To(Equal(bridge),
			"port %s found on bridge %s, expected %s", portName, bridgeName, bridge)

		ifaceType, err := OvsInterfaceGet(ctx, nodeName, portName, "type")
		g.Expect(err).NotTo(HaveOccurred(), "failed to get interface type for %s", portName)
		ifaceType = strings.Trim(strings.TrimSpace(ifaceType), "\"")
		g.Expect(ifaceType).To(Equal("dpdk"), "expected type=dpdk for %s, got %s", portName, ifaceType)

		devargs, err := OvsInterfaceGet(ctx, nodeName, portName, "options:dpdk-devargs")
		g.Expect(err).NotTo(HaveOccurred(), "failed to get dpdk-devargs for %s", portName)
		devargs = strings.Trim(strings.TrimSpace(devargs), "\"")
		g.Expect(devargs).To(Equal(pciAddr),
			"expected dpdk-devargs=%s for %s, got %s", pciAddr, portName, devargs)
	}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

// removeDPDKPort is the inverse of addDPDKPort.
func removeDPDKPort(ctx context.Context, nodeName, portName string) {
	H.RemoveDPDKPort(ctx, nodeName, portName)
}

// deleteOvsPortIfExists is the default H.RemoveDPDKPort.
func deleteOvsPortIfExists(ctx context.Context, nodeName, portName string) {
	_, _ = H.OvsExec(ctx, nodeName,
		"ovs-vsctl", "--if-exists", "del-port", portName)
}

func nodeAllocatableQuantity(ctx context.Context, nodeName, resourceName string) int64 {
	GinkgoHelper()
	node, err := CS.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	qty, ok := node.Status.Allocatable[corev1.ResourceName(resourceName)]
	if !ok {
		return 0
	}
	return qty.Value()
}

func waitForNodeResource(ctx context.Context, nodeName, resourceName string) {
	GinkgoHelper()
	resName := corev1.ResourceName(resourceName)
	EventuallyWithOffset(1, func(g Gomega) {
		node, err := CS.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		qty, ok := node.Status.Allocatable[resName]
		g.Expect(ok).To(BeTrue(), "resource %s not in allocatable", resourceName)
		g.Expect(qty.Cmp(resource.MustParse("0"))).To(BeNumerically(">", 0))
	}).WithTimeout(90 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

// waitForNodeResourceGone waits until the resource is no longer usable on the
// node. The kubelet device manager does not remove an extended resource key
// from Allocatable once it has been advertised — it only zeroes its quantity
// when the device plugin unregisters. The key itself sticks around until the
// kubelet is restarted (and even then may be restored from its on-disk
// checkpoint). So "gone" here means "allocatable quantity is zero", not
// "key absent".
func waitForNodeResourceGone(ctx context.Context, nodeName, resourceName string) {
	GinkgoHelper()
	resName := corev1.ResourceName(resourceName)
	EventuallyWithOffset(1, func(g Gomega) {
		node, err := CS.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		qty, ok := node.Status.Allocatable[resName]
		if !ok {
			return
		}
		g.Expect(qty.Cmp(resource.MustParse("0"))).To(BeNumerically("<=", 0), "resource %s still allocatable", resourceName)
	}).WithTimeout(90 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

// readDeviceMetadataFile reads and parses the DRA device metadata file
// (KEP-5304) for a directly referenced ResourceClaim from inside the named
// container. The file is mounted automatically by the kubelet at:
//
//	/var/run/kubernetes.io/dra-device-attributes/resourceclaims/
//	  <claimName>/<requestName>/<driverName>-metadata.json
//
// It returns the decoded internal DeviceMetadata object.
func readDeviceMetadataFile(ctx context.Context, namespace, podName, container, claimName, requestName string) (*metadata.DeviceMetadata, error) {
	metadataPath := strings.Join([]string{
		"/var/run/kubernetes.io/dra-device-attributes",
		"resourceclaims",
		claimName,
		requestName,
		DriverName + "-metadata.json",
	}, "/")
	raw, err := KubectlExec(ctx, namespace, podName, container, "cat", metadataPath)
	if err != nil {
		return nil, err
	}
	var md metadata.DeviceMetadata
	if err := devicemetadata.DecodeMetadataFromStream(json.NewDecoder(strings.NewReader(raw)), &md); err != nil {
		return nil, fmt.Errorf("decode metadata file %s: %w", metadataPath, err)
	}
	return &md, nil
}
