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
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Vhost-user port lifecycle", Label(Tier1), func() {
	const base = "e2e-vhost"

	var pod *corev1.Pod
	var ports []string
	var uid string

	BeforeEach(func(ctx SpecContext) {
		applyPolicy(ctx, base, Workers[0], Plat.Bridge0)
		pod, uid = ApplyClaimPod(ctx, base, ClaimData{BridgeName: Plat.Bridge0})
		ports = WaitForOvsPorts(ctx, pod.Spec.NodeName, uid)
	})

	It("OVS port exists after pod is running", func(_ SpecContext) {
		Expect(ports).NotTo(BeEmpty())
	})

	It("OVS port is on the correct bridge", func(ctx SpecContext) {
		got, err := H.OvsExec(ctx, pod.Spec.NodeName, "ovs-vsctl", "port-to-br", ports[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(Plat.Bridge0))
	})

	It("interface type is dpdkvhostuserclient", func(ctx SpecContext) {
		got, err := H.OvsExec(ctx, pod.Spec.NodeName, "ovs-vsctl", "get", "interface", ports[0], "type")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("dpdkvhostuserclient"))
	})

	It("vhost-server-path matches the socket path", func(ctx SpecContext) {
		got, err := H.OvsExec(ctx, pod.Spec.NodeName,
			"ovs-vsctl", "get", "interface", ports[0], "options:vhost-server-path")
		Expect(err).NotTo(HaveOccurred())
		wantDir := SocketDirPath(string(pod.UID), base+"-claim", "vhost-port")
		Expect(strings.Trim(got, `"`)).To(Equal(filepath.Join(wantDir, "vhost.sock")))
	})

	It("OVS port is removed after pod deletion", func(ctx SpecContext) {
		nodeName := pod.Spec.NodeName
		deletePodAndWait(ctx, TestNamespace, base+"-pod")
		Eventually(func(g Gomega) {
			p, err := ovsPortsForClaim(ctx, nodeName, uid)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(p).To(BeEmpty())
		}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})

	It("two claims on the same bridge get distinct ports", func(ctx SpecContext) {
		const (
			claim0 = "e2e-vhost-multi-0"
			claim1 = "e2e-vhost-multi-1"
			pod0   = "e2e-pod-vhost-multi-0"
			pod1   = "e2e-pod-vhost-multi-1"
		)
		for _, name := range []string{claim0, claim1} {
			ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: name, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		}
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: pod0, Namespace: TestNamespace, ClaimName: claim0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: pod1, Namespace: TestNamespace, ClaimName: claim1}))

		runPod0 := WaitForPodRunning(ctx, TestNamespace, pod0)
		runPod1 := WaitForPodRunning(ctx, TestNamespace, pod1)

		rc0, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claim0, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		rc1, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claim1, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())

		// The BeforeEach policy only advertises bridge0 on workers[0], so DRA
		// leaves the scheduler no other node to place either pod on.
		Expect(runPod1.Spec.NodeName).To(Equal(runPod0.Spec.NodeName), "both pods were expected to land on the same node")

		ports0 := WaitForOvsPorts(ctx, runPod0.Spec.NodeName, string(rc0.UID))
		ports1 := WaitForOvsPorts(ctx, runPod1.Spec.NodeName, string(rc1.UID))

		Expect(ports0[0]).NotTo(Equal(ports1[0]), "two claims got the same OVS port name")
	})
})

var _ = Describe("Port on non-existent bridge (bridge deleted after allocation)", Label(Tier2), func() {
	const (
		bridge          = "br-race-create"
		claimName       = "e2e-race-create-claim"
		podName         = "e2e-pod-race-create"
		kubernetesLabel = "kubernetes.io/hostname"
		schedulingGate  = "hold-until-driver-frozen"
	)

	It("pod does not reach Running and no socket dir is leaked when the bridge disappears before prepare", func(ctx SpecContext) {
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-race-create-policy", NodeNames: []string{nodeName}, Bridges: []string{bridge}}))
		addBridgeToOVS(ctx, nodeName, bridge)
		WaitForDeviceInSlice(ctx, nodeName, bridge)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: bridge}))
		// Gated pod: created before the freeze so its cleanup registers
		// before the recovery — DeferCleanup is LIFO, so the recovery
		// runs first at teardown, before pod and claim deletion.
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName,
				NodeSelector:    map[string]string{kubernetesLabel: nodeName},
				SchedulingGates: []string{schedulingGate}}))
		// Recovery armed before the freeze; disarmed after a verified resume.
		driverResumed := false
		DeferCleanup(func(ctx context.Context) {
			if !driverResumed {
				unfreezeDriverPod(ctx, nodeName)
			}
		})
		// Barrier: a frozen driver stays registered (kubelet wipes slices
		// only 30s after deregistration) but serves no prepare.
		freezeDriverPod(ctx, nodeName)
		releaseSchedulingGate(podName)

		var podUID string
		Eventually(func(g Gomega) {
			claim, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(claim.Status.Allocation).NotTo(BeNil(),
				"claim %s not allocated yet", claimName)
			g.Expect(claim.Status.ReservedFor).To(ContainElement(HaveField("Name", podName)),
				"claim %s not reserved for pod %s yet", claimName, podName)
			podUID = string(claim.Status.ReservedFor[0].UID)
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
		// Still frozen: prepare cannot race the bridge deletion.
		deleteBridgeFromOVS(ctx, nodeName, bridge)
		Eventually(func(g Gomega) {
			out, err := H.OvsExec(ctx, nodeName, "ovs-vsctl",
				"--columns=name", "--bare", "find", "bridge", "name="+bridge)
			g.Expect(err).NotTo(HaveOccurred(), "look up OVS bridge %s on %s", bridge, nodeName)
			g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "OVS bridge %s still present on %s", bridge, nodeName)
		}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
		unfreezeDriverPod(ctx, nodeName)
		driverResumed = true
		expectPrepareRejected(ctx, podName, claimName,
			ContainSubstring(`create OVS port`),
			ContainSubstring(`on bridge "`+bridge+`"`))
		socketDir := SocketDirPath(podUID, claimName, "vhost-port")
		rolledBack, err := DirExists(ctx, nodeName, socketDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(rolledBack).To(BeFalse(),
			"socket dir must be rolled back after a failed prepare")
	})
})

var _ = Describe("Port already gone before deletion", Label(Tier2), func() {
	const (
		claimName = "e2e-port-gone-claim"
		podName   = "e2e-pod-port-gone"
	)

	It("unprepare succeeds and the socket dir is still removed when the OVS port is already gone", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-port-gone-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		pod := WaitForPodRunning(ctx, TestNamespace, podName)

		claim, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())

		ports := WaitForOvsPorts(ctx, pod.Spec.NodeName, string(claim.UID))

		deleteOvsPort(ctx, pod.Spec.NodeName, ports[0])

		socketDir := SocketDirPath(string(pod.UID), claimName, "vhost-port")
		deletePodAndWait(ctx, TestNamespace, podName)

		gone, err := DirExists(ctx, pod.Spec.NodeName, socketDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(gone).To(BeFalse(),
			"socket dir must be removed even though the OVS port was already gone")
	})
})

var _ = Describe("Two claims get distinct ports — different nodes", Label(Tier2), func() {
	const (
		claim0          = "e2e-distinct-diff-0"
		claim1          = "e2e-distinct-diff-1"
		pod0            = "e2e-pod-distinct-diff-0"
		pod1            = "e2e-pod-distinct-diff-1"
		kubernetesLabel = "kubernetes.io/hostname"
	)

	It("each node has exactly one port on its local bridge", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-distinct-diff-policy", NodeNames: []string{Workers[0], Workers[1]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		WaitForDeviceInSlice(ctx, Workers[1], Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: claim0, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: claim1, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: pod0, Namespace: TestNamespace, ClaimName: claim0, NodeSelector: map[string]string{kubernetesLabel: Workers[0]}}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: pod1, Namespace: TestNamespace, ClaimName: claim1, NodeSelector: map[string]string{kubernetesLabel: Workers[1]}}))

		WaitForPodRunning(ctx, TestNamespace, pod0)
		WaitForPodRunning(ctx, TestNamespace, pod1)

		rc0, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claim0, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		rc1, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claim1, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())

		ports0 := WaitForOvsPorts(ctx, Workers[0], string(rc0.UID))
		ports1 := WaitForOvsPorts(ctx, Workers[1], string(rc1.UID))

		Expect(ports0).To(HaveLen(1), "worker1 should have exactly one port")
		Expect(ports1).To(HaveLen(1), "worker2 should have exactly one port")
	})
})

var _ = Describe("Bridge hot-plug", Label(Tier2), func() {
	const (
		bridge     = "br-hotplug"
		policyName = "e2e-hotplug-policy"
		claimName  = "e2e-hotplug-claim"
		podName    = "e2e-hotplug-pod"
	)

	It("bridge absent from ResourceSlice before OVS bridge is created", func(ctx SpecContext) {
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: policyName, NodeNames: []string{nodeName}, Bridges: []string{bridge}}))

		nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(deviceNamesFromSlices(nodeSlices)).NotTo(ContainElement(bridge))
	})

	It("bridge appears in ResourceSlice after OVS bridge is created", func(ctx SpecContext) {
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: policyName, NodeNames: []string{nodeName}, Bridges: []string{bridge}}))

		addBridgeToOVS(ctx, nodeName, bridge)

		Eventually(func(g Gomega) {
			nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(nodeSlices)).To(ContainElement(bridge))
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})

	It("pod can be scheduled after bridge is created", func(ctx SpecContext) {
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: policyName, NodeNames: []string{nodeName}, Bridges: []string{bridge}}))

		addBridgeToOVS(ctx, nodeName, bridge)

		Eventually(func(g Gomega) {
			nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(nodeSlices)).To(ContainElement(bridge))
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: bridge}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		WaitForPodRunning(ctx, TestNamespace, podName)
	})

	It("bridge disappears from ResourceSlice after OVS bridge is deleted", func(ctx SpecContext) {
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: policyName, NodeNames: []string{nodeName}, Bridges: []string{bridge}}))

		addBridgeToOVS(ctx, nodeName, bridge)
		Eventually(func(g Gomega) {
			nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(nodeSlices)).To(ContainElement(bridge))
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		deleteBridgeFromOVS(ctx, nodeName, bridge)
		Eventually(func(g Gomega) {
			nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(nodeSlices)).NotTo(ContainElement(bridge))
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})

	It("bridge deleted while pod is running — pod stays Running but new claims cannot be scheduled", func(ctx SpecContext) {
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: policyName, NodeNames: []string{nodeName}, Bridges: []string{bridge}}))

		addBridgeToOVS(ctx, nodeName, bridge)
		Eventually(func(g Gomega) {
			nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(nodeSlices)).To(ContainElement(bridge))
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: bridge}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		runningPod := WaitForPodRunning(ctx, TestNamespace, podName)
		podUID := runningPod.UID

		deleteBridgeFromOVS(ctx, nodeName, bridge)

		Eventually(func(g Gomega) {
			nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(nodeSlices)).NotTo(ContainElement(bridge))
			pod, err := CS.CoreV1().Pods(TestNamespace).Get(ctx, podName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning),
				"pod should remain Running while the bridge is withdrawn")
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		// Re-fetch after the bridge is no longer advertised: the pod must be the
		// same object (same UID) and still Running.
		pod, err := CS.CoreV1().Pods(TestNamespace).Get(ctx, podName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.UID).To(Equal(podUID), "pod should not have been recreated after bridge deletion")
		Expect(pod.Status.Phase).To(Equal(corev1.PodRunning),
			"pod should remain Running even though bridge is deleted")
	})

	It("bridge re-created after deletion — appears again in ResourceSlice and claims work", func(ctx SpecContext) {
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: policyName, NodeNames: []string{nodeName}, Bridges: []string{bridge}}))

		addBridgeToOVS(ctx, nodeName, bridge)
		Eventually(func(g Gomega) {
			nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(nodeSlices)).To(ContainElement(bridge))
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		deleteBridgeFromOVS(ctx, nodeName, bridge)
		Eventually(func(g Gomega) {
			nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(nodeSlices)).NotTo(ContainElement(bridge))
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		addBridgeToOVS(ctx, nodeName, bridge)
		Eventually(func(g Gomega) {
			nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(nodeSlices)).To(ContainElement(bridge), "bridge should reappear after re-creation")
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: bridge}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		WaitForPodRunning(ctx, TestNamespace, podName)
		deleteBridgeFromOVS(ctx, nodeName, bridge)
	})
})

var _ = Describe("Socket dir cleaned even if OVS delete fails", Label(Tier2), func() {
	const (
		claimName = "e2e-ovsdb-fail-claim"
		podName   = "e2e-pod-ovsdb-fail"
	)

	BeforeEach(func() {
		if H.OVSAsDaemonSet && OvsImage == "" {
			Skip("OVS_IMAGE environment variable must be set to stop and start the OVS daemonset")
		}
	})

	It("socket dir is removed even when OVSDB is unavailable during unprepare", func(ctx SpecContext) {
		nodeName := Workers[0]
		applyPolicy(ctx, "e2e-ovsdb-fail", nodeName, Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		pod := WaitForPodRunning(ctx, TestNamespace, podName)
		claim, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		WaitForOvsPorts(ctx, pod.Spec.NodeName, string(claim.UID))
		socketDir := SocketDirPath(string(pod.UID), claimName, "vhost-port")
		ovsNeedsRestart := true
		// Defer included before 'StopOVS' to recover in case of timeouts
		DeferCleanup(func() {
			if ovsNeedsRestart {
				H.StartOVS(context.Background(), nodeName)
			}
		})
		H.StopOVS(ctx, nodeName)
		Expect(CS.CoreV1().Pods(TestNamespace).Delete(ctx, podName, metav1.DeleteOptions{})).To(Succeed())
		Eventually(func(g Gomega) {
			exists, err := DirExists(ctx, pod.Spec.NodeName, socketDir)
			g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir, pod.Spec.NodeName)
			g.Expect(exists).To(BeFalse(),
				"socket dir must be removed even though OVSDB was unavailable during unprepare")
		}).WithTimeout(120 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
		H.StartOVS(ctx, nodeName)
		ovsNeedsRestart = false
		deletePodAndWait(ctx, TestNamespace, podName)
	})
})

var _ = Describe("OVS lifecycle detection", Label(Tier2), func() {
	const policyName = "e2e-ovs-lifecycle-policy"

	BeforeEach(func() {
		if !H.OVSAsDaemonSet {
			Skip("OVS daemonset lifecycle tests require OVS to run as the suite's own daemonset")
		}
		if OvsImage == "" {
			Skip("OVS_IMAGE environment variable must be set to run OVS lifecycle tests")
		}
	})

	It("DRA Driver does not publish any configured slice when OVS is stopped", func(ctx SpecContext) {
		nodeName := Workers[0]

		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: policyName, NodeNames: []string{nodeName}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, nodeName, Plat.Bridge0)
		// Defer included before 'StopOVS' to recover in case of timeouts
		DeferCleanup(startOVSDaemonSet, context.Background())
		stopOVSDaemonSet(ctx)

		restartDriverDaemonSet(ctx)

		waitForResourceSlicesEmpty(ctx, nodeName)

		slices, err := ResourceSlicesForNode(ctx, nodeName)
		Expect(err).NotTo(HaveOccurred())

		totalDevices := 0
		for _, s := range slices {
			totalDevices += len(s.Spec.Devices)
		}
		Expect(totalDevices).To(Equal(0), "DRA Driver should not publish devices when OVS is not running")
	})

	It("DRA Driver reconnects to OVS and re-publishes slices after OVS restart", func(ctx SpecContext) {
		nodeName := Workers[0]

		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: policyName + "-reconnect", NodeNames: []string{nodeName}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, nodeName, Plat.Bridge0)
		ovsNeedsRestart := true
		// Defer included before 'StopOVS' to recover in case of timeouts
		DeferCleanup(func() {
			if ovsNeedsRestart {
				startOVSDaemonSet(context.Background())
			}
		})
		stopOVSDaemonSet(ctx)

		restartDriverDaemonSet(ctx)
		waitForResourceSlicesEmpty(ctx, nodeName)
		startOVSDaemonSet(ctx)
		ovsNeedsRestart = false

		Eventually(func(g Gomega) {
			slices, err := ResourceSlicesForNode(ctx, nodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(deviceNamesFromSlices(slices)).To(ContainElement(Plat.Bridge0),
				"DRA Driver should reconnect to OVS and re-publish the bridge")
		}).WithTimeout(90 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})
})
