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
	"embed"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"k8s.io/client-go/kubernetes"
)

// Needed driver configs for test suite
const (
	DriverNamespace = "dra-driver-ovsdpdk"
	DriverName      = "ovsdpdk.k8snetworkplumbingwg.io"
	HostSocketRoot  = "/var/run/ovsdpdk"
	TestNamespace   = "ovsdpdk-e2e"
)

// --- Test Labels ---

// Labels to describe test tier level
const (
	Tier1 = "tier1"
	Tier2 = "tier2"
)

// Additional labels to run with tiers
// numa runs device plugin tests
// kubevirt runs any test using guests. This requires kubevirt installed.
const (
	Numa     = "numa"
	KubeVirt = "kubevirt"
)

// ------

var (
	// CS is the typed Kubernetes clientset, initialised in BeforeSuite.
	CS kubernetes.Interface

	Kubeconfig string

	// Workers holds the names of worker nodes, discovered in BeforeSuite.
	// Test suite requires two available workers
	Workers []string

	// TopologyPCI1 and TopologyPCI2 are the PCI address of a virtio NIC on workers used for
	// topology/Device Plugin tests.  When non-empty, topology tests run, otherwise test skips
	// It contains two variable to run test toward different numas
	TopologyPCI1 = os.Getenv("TOPOLOGY_PCI_NUMA1")
	TopologyPCI2 = os.Getenv("TOPOLOGY_PCI_NUMA2")

	// TopologyPCIBond is a second PCI address on the same NUMA as TopologyPCI1,
	// used to build an OVS DPDK bond where both members reside on the same NUMA node.
	TopologyPCIBond = os.Getenv("TOPOLOGY_PCI_NUMA_BOND")

	// topologyVFIO* says which driver to assign to the respective topology interface
	// The default set is true for vfio-type interfaces
	// In case of mlx5 driver, it should be set to false
	topologyVFIO1    = EnvBool("TOPOLOGY_PCI_NUMA1_VFIO", true)
	topologyVFIO2    = EnvBool("TOPOLOGY_PCI_NUMA2_VFIO", true)
	topologyVFIOBond = EnvBool("TOPOLOGY_PCI_NUMA_BOND_VFIO", true)

	// OvsImage is the OVS image to use for the OVS daemonset. When empty,
	// tests that require OVS daemonset lifecycle management are skipped.
	OvsImage = os.Getenv("OVS_IMAGE")
)

// EnvBool reads a boolean env var, falling back to def when it is unset or
// does not parse as a boolean.
func EnvBool(name string, def bool) bool {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return def
	}
	return v
}

// This builds the relation between topology addr and nic driver
func VfioForPCI(pciAddr string) bool {
	for _, known := range []struct {
		pci  string
		vfio bool
	}{
		{TopologyPCI1, topologyVFIO1},
		{TopologyPCI2, topologyVFIO2},
		{TopologyPCIBond, topologyVFIOBond},
	} {
		if known.pci != "" && known.pci == pciAddr {
			return known.vfio
		}
	}
	return true
}

// --- Manifest helpers ---

// Manifests travel with the package: an importing suite gets them without
// having to locate this directory on disk.
//
//go:embed manifests
var builtinManifests embed.FS

var manifestLayers = []fs.FS{mustSub(builtinManifests, "manifests")}

func mustSub(tree fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(tree, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

// AddManifests puts an extra manifest tree in front of the built-in one, so a
// downstream suite can add manifests of its own and override those it shares a
// name with. Paths are slash-separated and relative to the tree's root.
func AddManifests(tree fs.FS) {
	manifestLayers = append([]fs.FS{tree}, manifestLayers...)
}

// ReadManifest returns the manifest, from the first layer that has it.
func ReadManifest(name string) ([]byte, error) {
	for _, layer := range manifestLayers {
		raw, err := fs.ReadFile(layer, name)
		if err == nil {
			return raw, nil
		}
	}
	return nil, fmt.Errorf("manifest %s not found in any layer", name)
}
