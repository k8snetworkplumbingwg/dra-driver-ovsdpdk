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
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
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

var _ = BeforeSuite(func() {
	Kubeconfig = os.Getenv("KUBECONFIG")
	if Kubeconfig == "" {
		home, _ := os.UserHomeDir()
		Kubeconfig = filepath.Join(home, ".kube", "config")
	}
	Expect(Kubeconfig).NotTo(BeEmpty(), "KUBECONFIG must be set or ~/.kube/config must exist")

	cfg, err := clientcmd.BuildConfigFromFlags("", Kubeconfig)
	Expect(err).NotTo(HaveOccurred(), "build REST config from %s", Kubeconfig)

	CS, err = kubernetes.NewForConfig(cfg)
	Expect(err).NotTo(HaveOccurred(), "create clientset")

	// The test suite should be capable to run in k8s and downstream.
	// In case of downstream, hook functions overwrite needed
	// methods to run in downstream
	H.Init()
	GinkgoWriter.Printf("[hooks] platform=%s ovsAsDaemonSet=%v\n", H.Name, H.OVSAsDaemonSet)
	Plat = EnvPlatform()
	H.ConfigurePlatform(&Plat)

	// Discover worker nodes.
	nodeList, err := CS.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred(), "list nodes")
	for _, n := range nodeList.Items {
		if _, isCP := n.Labels["node-role.kubernetes.io/control-plane"]; !isCP {
			Workers = append(Workers, n.Name)
		}
	}
	Expect(len(Workers)).To(BeNumerically(">=", 2), "need at least 2 worker nodes")

	if H.TeardownNodes != nil {
		DeferCleanup(func() { H.TeardownNodes(context.Background()) })
	}
	H.SetupNodes(context.Background(), numaSpecsSelected())

	// Verify the driver is running — at least 2 ResourceSlices must exist.
	Eventually(func(g Gomega) {
		slices, err := ResourceSlicesForDriver(context.Background())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(len(slices)).To(BeNumerically(">=", 2),
			"expected at least 2 ResourceSlices for driver %s", DriverName)
	}).WithTimeout(60 * time.Second).WithPolling(5 * time.Second).Should(Succeed())

	// Apply test-scoped cluster resources: DeviceClass and OvsDpdkConfig.
	// Per-node policies are created by individual tests via applyAndCleanup.
	ApplyManifest("deviceclass.yaml")
	DeferCleanup(DeleteManifest, "deviceclass.yaml")
	cfgYAML := MustRenderManifest("ovsdpdk-config.yaml.tmpl", defaultOvsDpdkConfigData())
	ApplyYAML(cfgYAML)
	marker, err := driverConfigMarker(cfgYAML)
	Expect(err).NotTo(HaveOccurred(), "render config marker")
	waitDriverConfigObserved(context.Background(), marker)
	DeferCleanup(DeleteYAML, cfgYAML)
	createTestNamespace(context.Background())
})

func createTestNamespace(ctx context.Context) {
	GinkgoHelper()
	deleteTestNamespace(ctx)
	_, err := CS.CoreV1().Namespaces().Create(ctx,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: TestNamespace}},
		metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "create namespace %s", TestNamespace)
	DeferCleanup(deleteTestNamespace)
}

func deleteTestNamespace(ctx context.Context) {
	GinkgoHelper()
	err := CS.CoreV1().Namespaces().Delete(ctx, TestNamespace, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return
	}
	Expect(err).NotTo(HaveOccurred(), "delete namespace %s", TestNamespace)

	Eventually(func(g Gomega) {
		ns, err := CS.CoreV1().Namespaces().Get(ctx, TestNamespace, metav1.GetOptions{})
		if err == nil {
			err = fmt.Errorf("namespace %s is still %s, pods left: %v",
				TestNamespace, ns.Status.Phase, remainingPodNames(ctx))
		}
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%v", err)
	}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
}

func remainingPodNames(ctx context.Context) []string {
	pods, err := CS.CoreV1().Pods(TestNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	var names []string
	for _, p := range pods.Items {
		names = append(names, p.Name)
	}
	return names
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
