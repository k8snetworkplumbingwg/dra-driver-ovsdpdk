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
	"fmt"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Claim lifecycle on worker1", Label(Tier1), func() {
	const (
		claimName = "e2e-claim-lifecycle"
		podName   = "e2e-pod-lifecycle"
	)

	var pod *corev1.Pod
	var socketDir string

	BeforeEach(func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-lifecycle-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		pod = WaitForPodRunning(ctx, TestNamespace, podName)
		socketDir = SocketDirPath(string(pod.UID), claimName, "vhost-port")
		Eventually(func(g Gomega) {
			exists, err := DirExists(ctx, pod.Spec.NodeName, socketDir)
			g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir, pod.Spec.NodeName)
			g.Expect(exists).To(BeTrue())
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})

	It("socket directory is created", func(_ SpecContext) {
		// Assertion is in BeforeEach — if we got here, the dir exists.
	})

	It("socket directory has correct ownership per OvsDpdkConfig", func(ctx SpecContext) {
		uid, gid := statOwnership(ctx, pod.Spec.NodeName, socketDir)
		Expect(uid).To(Equal(OvsUID(ctx, pod.Spec.NodeName)), "UID mismatch")
		Expect(gid).To(Equal("107"), "GID should be 107 (qemu)")
	})

	It("socket directory has ACL entry for ovsdpdk user", func(ctx SpecContext) {
		Expect(hasACLEntry(ctx, pod.Spec.NodeName, socketDir, Plat.ACLEntry)).To(BeTrue())
	})

	It("socket directory is removed when pod is deleted", func(ctx SpecContext) {
		nodeName := pod.Spec.NodeName
		deletePodAndWait(ctx, TestNamespace, podName)
		Eventually(func(g Gomega) {
			exists, err := DirExists(ctx, nodeName, socketDir)
			g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir, nodeName)
			g.Expect(exists).To(BeFalse())
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})
})

var _ = Describe("Socket created using pod-claim-name annotation name", Label(Tier2), func() {
	const (
		templateName = "e2e-claim-tmpl"
		podClaimName = "vhost-test-name"
		podName      = "e2e-pod-claim-tmpl"
	)

	It("socket directory uses the pod-local claim name, not the generated claim name", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-tmpl-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim-template.yaml.tmpl",
			ClaimData{Name: templateName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod-claim-template.yaml.tmpl",
			claimTemplatePodData{podName, TestNamespace, podClaimName, templateName}))
		pod := WaitForPodRunning(ctx, TestNamespace, podName)

		claims, err := CS.ResourceV1().ResourceClaims(TestNamespace).List(ctx, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		var generatedClaimName string
		for _, c := range claims.Items {
			if ann := c.Annotations["resource.kubernetes.io/pod-claim-name"]; ann == podClaimName {
				if ref := metav1.GetControllerOf(&c); ref != nil && ref.Name == podName {
					generatedClaimName = c.Name
					break
				}
			}
		}
		Expect(generatedClaimName).NotTo(BeEmpty(), "generated ResourceClaim not found")
		Expect(generatedClaimName).NotTo(Equal(podClaimName), "claim name should be auto-generated")

		socketDir := SocketDirPath(string(pod.UID), podClaimName, "vhost-port")
		Eventually(func(g Gomega) {
			exists, err := DirExists(ctx, pod.Spec.NodeName, socketDir)
			g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir, pod.Spec.NodeName)
			g.Expect(exists).To(BeTrue(),
				"socket dir should use pod-local claim name %q, not generated name %q", podClaimName, generatedClaimName)
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		wrongDir := SocketDirPath(string(pod.UID), generatedClaimName, "vhost-port")
		wrongExists, err := DirExists(ctx, pod.Spec.NodeName, wrongDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(wrongExists).To(BeFalse(),
			"socket dir should NOT use the generated claim name %q", generatedClaimName)
	})
})

var _ = Describe("Claim targeting non-existent bridge", Label(Tier2), func() {
	const (
		claimName = "e2e-nomatch-claim"
		podName   = "e2e-pod-nomatch"
	)

	It("pod stays Pending when claim selects a bridge not in any ResourceSlice", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-nomatch-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: "br-nonexistent"}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))

		expectClaimUnschedulable(ctx, podName, claimName, claimUnallocatable())
	})
})

var _ = Describe("Pod deleted while still preparing", Label(Tier2), func() {
	const (
		claimName = "e2e-early-del-claim"
		podName   = "e2e-pod-early-del"
	)

	It("no orphaned socket dir or OVS port when pod is deleted immediately", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-early-del-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))

		pod, err := CS.CoreV1().Pods(TestNamespace).Get(ctx, podName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		podUID := string(pod.UID)

		claim, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		claimUID := string(claim.UID)

		deletePodAndWait(ctx, TestNamespace, podName)

		Eventually(func(g Gomega) {
			ports, err := ovsPortsForClaim(ctx, Workers[0], claimUID)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ports).To(BeEmpty(), "orphaned OVS ports for claim %s", claimUID)
		}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		socketDir := SocketDirPath(podUID, claimName, "vhost-port")
		orphaned, err := DirExists(ctx, Workers[0], socketDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(orphaned).To(BeFalse(), "orphaned socket dir %s", socketDir)
	})
})

var _ = Describe("Claim with unknown device class name", Label(Tier2), func() {
	const (
		claimName = "e2e-unknown-class-claim"
		podName   = "e2e-pod-unknown-class"
	)

	It("pod stays Pending when claim references a non-existent DeviceClass", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-unknown-class-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim-unknown-class.yaml.tmpl",
			unknownClassClaimData{claimName, TestNamespace, "nonexistent-class"}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))

		expectClaimUnschedulable(ctx, podName, claimName,
			SatisfyAny(ContainSubstring("nonexistent-class"), claimUnallocatable()))
	})
})

var _ = Describe("Claim status", Label(Tier1), func() {
	const (
		claimName = "e2e-claim-status"
		podName   = "e2e-pod-status"
	)

	It("ResourceClaim.Status.Devices[0].Data is populated after prepare", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-status-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		WaitForPodRunning(ctx, TestNamespace, podName)

		var claim resourceapi.ResourceClaim
		Eventually(func(g Gomega) {
			c, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(c.Status.Devices).NotTo(BeEmpty())
			g.Expect(c.Status.Devices[0].Data).NotTo(BeNil())
			claim = *c
		}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		data := string(claim.Status.Devices[0].Data.Raw)
		Expect(data).To(ContainSubstring(claimName))
		Expect(data).To(SatisfyAny(ContainSubstring("hostPath"), ContainSubstring("hostDir")))
		Expect(data).To(SatisfyAny(ContainSubstring("containerPath"), ContainSubstring("containerDir")))
		Expect(data).To(ContainSubstring("bridgeName"))
	})
})

var _ = Describe("OvsPortConfig propagation to claim status", Label(Tier2), func() {
	const (
		claimName = "e2e-portconfig-claim"
		podName   = "e2e-pod-portconfig"
	)

	It("vlan and policing values are reflected in ResourceClaim status data", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-portconfig-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{
				Name:       claimName,
				Namespace:  TestNamespace,
				BridgeName: Plat.Bridge0,
				Vlan:       IntPtr(42),
				MaxRate:    Uint32Ptr(50000), // 50 Mbps in kbps
				Burst:      5000,             // 5 Mb in kb
			}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		WaitForPodRunning(ctx, TestNamespace, podName)

		Eventually(func(g Gomega) {
			c, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(c.Status.Devices).NotTo(BeEmpty())
			g.Expect(c.Status.Devices[0].Data).NotTo(BeNil())
			data := string(c.Status.Devices[0].Data.Raw)
			g.Expect(data).To(ContainSubstring(`"config"`))
			g.Expect(data).To(ContainSubstring(`"vlan":42`))
			g.Expect(data).To(ContainSubstring(`"policing"`))
			g.Expect(data).To(ContainSubstring(`"max_rate":50000`))
			g.Expect(data).To(ContainSubstring(`"burst":5000`))
		}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})
})

var _ = Describe("Multiple ports from same bridge in one pod", Label(Tier2), func() {
	const podName = "e2e-pod-multi-port"
	claimNames := []string{"e2e-multi-port-0", "e2e-multi-port-1"}

	var pod *corev1.Pod

	BeforeEach(func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-multi-port-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		for _, name := range claimNames {
			ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: name, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		}
		ApplyAndCleanup(MustRenderManifest("pod-multi-claim.yaml.tmpl",
			multiClaimPodData{podName, TestNamespace, claimNames}))
		pod = WaitForPodRunning(ctx, TestNamespace, podName)
	})

	It("both claims allocated and pod reaches Running", func(_ SpecContext) {
		// Assertion is in BeforeEach.
	})

	It("each claim gets a distinct socket directory", func(ctx SpecContext) {
		for _, name := range claimNames {
			socketDir := SocketDirPath(string(pod.UID), name, "vhost-port")
			Eventually(func(g Gomega) {
				exists, err := DirExists(ctx, pod.Spec.NodeName, socketDir)
				g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir, pod.Spec.NodeName)
				g.Expect(exists).To(BeTrue(), "socket dir for claim %s", name)
			}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
		}
	})

	It("each claim has status data with its own claim name", func(ctx SpecContext) {
		for _, name := range claimNames {
			Eventually(func(g Gomega) {
				c, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(c.Status.Devices).NotTo(BeEmpty())
				g.Expect(c.Status.Devices[0].Data).NotTo(BeNil())
				g.Expect(string(c.Status.Devices[0].Data.Raw)).To(ContainSubstring(name))
			}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
		}
	})

	It("both socket directories removed on pod deletion", func(ctx SpecContext) {
		nodeName := pod.Spec.NodeName
		var socketDirs []string
		for _, name := range claimNames {
			sd := SocketDirPath(string(pod.UID), name, "vhost-port")
			Eventually(func(g Gomega) {
				exists, err := DirExists(ctx, nodeName, sd)
				g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", sd, nodeName)
				g.Expect(exists).To(BeTrue())
			}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
			socketDirs = append(socketDirs, sd)
		}

		deletePodAndWait(ctx, TestNamespace, podName)
		for _, sd := range socketDirs {
			Eventually(func(g Gomega) {
				exists, err := DirExists(ctx, nodeName, sd)
				g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", sd, nodeName)
				g.Expect(exists).To(BeFalse())
			}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
		}
	})
})

var _ = Describe("Two claims, two Pods", Label(Tier2), func() {
	const (
		claim0 = "e2e-two-claim-0"
		claim1 = "e2e-two-claim-1"
		pod0   = "e2e-two-pod-0"
		pod1   = "e2e-two-pod-1"
	)

	It("each pod gets its own socket dir and deleting one does not affect the other", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-two-claim-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: claim0, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", ClaimData{Name: claim1, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: pod0, Namespace: TestNamespace, ClaimName: claim0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: pod1, Namespace: TestNamespace, ClaimName: claim1}))

		p0 := WaitForPodRunning(ctx, TestNamespace, pod0)
		p1 := WaitForPodRunning(ctx, TestNamespace, pod1)

		socketDir0 := SocketDirPath(string(p0.UID), claim0, "vhost-port")
		socketDir1 := SocketDirPath(string(p1.UID), claim1, "vhost-port")
		Eventually(func(g Gomega) {
			exists, err := DirExists(ctx, p0.Spec.NodeName, socketDir0)
			g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir0, p0.Spec.NodeName)
			g.Expect(exists).To(BeTrue())
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			exists, err := DirExists(ctx, p1.Spec.NodeName, socketDir1)
			g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir1, p1.Spec.NodeName)
			g.Expect(exists).To(BeTrue())
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		nodeName1 := p1.Spec.NodeName
		deletePodAndWait(ctx, TestNamespace, pod0)

		survives, err := DirExists(ctx, nodeName1, socketDir1)
		Expect(err).NotTo(HaveOccurred())
		Expect(survives).To(BeTrue(),
			"pod1 socket dir must survive pod0 deletion")
	})
})

var _ = Describe("Single claim with multiple requests", Label(Tier1), func() {
	const (
		claimName = "e2e-multi-request"
		podName   = "e2e-pod-multi-request"
		nPorts    = 2
	)

	portNames := func() []string {
		p := make([]string, nPorts)
		for i := range nPorts {
			p[i] = fmt.Sprintf("port-%d", i)
		}
		return p
	}()

	var pod *corev1.Pod

	BeforeEach(func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-multi-req-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim-multi-request.yaml.tmpl",
			multiRequestClaimData{claimName, TestNamespace, Plat.Bridge0, portNames}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		pod = WaitForPodRunning(ctx, TestNamespace, podName)
	})

	It("pod reaches Running", func(_ SpecContext) {
		// Assertion is in BeforeEach.
	})

	It("all request socket directories are present on the host", func(ctx SpecContext) {
		for _, reqName := range portNames {
			socketDir := SocketDirPath(string(pod.UID), claimName, reqName)
			Eventually(func(g Gomega) {
				exists, err := DirExists(ctx, pod.Spec.NodeName, socketDir)
				g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir, pod.Spec.NodeName)
				g.Expect(exists).To(BeTrue(), "socket dir for request %s", reqName)
			}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
		}
	})

	It("all request mounts are injected into the container", func(ctx SpecContext) {
		for _, reqName := range portNames {
			containerDir := filepath.Join(HostSocketRoot, claimName, reqName)
			_, err := KubectlExec(ctx, TestNamespace, podName, "consumer", "test", "-d", containerDir)
			Expect(err).NotTo(HaveOccurred(), "container dir %s for request %s not found", containerDir, reqName)
		}
	})

	It("all OVS ports exist tagged with the claim UID", func(ctx SpecContext) {
		claim, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			p, err := ovsPortsForClaim(ctx, pod.Spec.NodeName, string(claim.UID))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(len(p)).To(BeNumerically(">=", nPorts))
		}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})

	It("all socket dirs and OVS ports removed on pod deletion", func(ctx SpecContext) {
		nodeName := pod.Spec.NodeName
		claim, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())

		deletePodAndWait(ctx, TestNamespace, podName)

		for _, reqName := range portNames {
			socketDir := SocketDirPath(string(pod.UID), claimName, reqName)
			Eventually(func(g Gomega) {
				exists, err := DirExists(ctx, nodeName, socketDir)
				g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir, nodeName)
				g.Expect(exists).To(BeFalse())
			}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
		}
		Eventually(func(g Gomega) {
			p, err := ovsPortsForClaim(ctx, nodeName, string(claim.UID))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(p).To(BeEmpty())
		}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})
})

var _ = Describe("Claim allocation atomicity", Label(Tier2), func() {
	const (
		claimName = "e2e-atomicity-claim"
		podName   = "e2e-pod-atomicity"
	)

	It("no request is allocated when another request in the same claim cannot be satisfied", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-atomicity-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim-multi-bridge-request.yaml.tmpl",
			multiBridgeClaimData{
				Name:      claimName,
				Namespace: TestNamespace,
				Requests: []requestBridgePair{
					{"valid-port", Plat.Bridge0},
					{"bad-port", "br-nonexistent"},
				},
			}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		expectClaimUnschedulable(ctx, podName, claimName, claimUnallocatable())
	})
})

var _ = Describe("Requests on different bridges", Label(Tier2), func() {
	const (
		claimName = "e2e-diff-bridge-claim"
		podName   = "e2e-pod-diff-bridge"
	)

	It("each request creates a port on its own bridge and cleanup removes both", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-diff-bridge-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0, Plat.Bridge1}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge1)

		ApplyAndCleanup(MustRenderManifest("claim-multi-bridge-request.yaml.tmpl",
			multiBridgeClaimData{
				Name:      claimName,
				Namespace: TestNamespace,
				Requests: []requestBridgePair{
					{"port-on-br0", Plat.Bridge0},
					{"port-on-br1", Plat.Bridge1},
				},
			}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		pod := WaitForPodRunning(ctx, TestNamespace, podName)

		socketDir0 := SocketDirPath(string(pod.UID), claimName, "port-on-br0")
		socketDir1 := SocketDirPath(string(pod.UID), claimName, "port-on-br1")
		Eventually(func(g Gomega) {
			exists, err := DirExists(ctx, pod.Spec.NodeName, socketDir0)
			g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir0, pod.Spec.NodeName)
			g.Expect(exists).To(BeTrue())
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
		Eventually(func(g Gomega) {
			exists, err := DirExists(ctx, pod.Spec.NodeName, socketDir1)
			g.Expect(err).NotTo(HaveOccurred(), "probe socket dir %s on %s", socketDir1, pod.Spec.NodeName)
			g.Expect(exists).To(BeTrue())
		}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		claim, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		claimUID := string(claim.UID)

		Eventually(func(g Gomega) {
			ports, err := ovsPortsForClaim(ctx, pod.Spec.NodeName, claimUID)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(len(ports)).To(BeNumerically(">=", 2))
		}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

		Expect(claim.Status.Devices).To(HaveLen(2))
		for _, d := range claim.Status.Devices {
			Expect(d.Data).NotTo(BeNil())
			raw := string(d.Data.Raw)
			Expect(raw).To(ContainSubstring("bridgeName"))
		}

		nodeName := pod.Spec.NodeName
		deletePodAndWait(ctx, TestNamespace, podName)

		Eventually(func(g Gomega) {
			ports, err := ovsPortsForClaim(ctx, nodeName, claimUID)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ports).To(BeEmpty())
		}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})
})

var _ = Describe("Cannot request 2 ports on the same request", Label(Tier2), func() {
	const (
		claimName = "e2e-count-claim"
		podName   = "e2e-pod-count"
	)

	It("pod stays Pending when a single request asks for count 2", func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-count-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0, Count: 2}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		expectClaimUnschedulable(ctx, podName, claimName, claimUnallocatable())
	})
})
