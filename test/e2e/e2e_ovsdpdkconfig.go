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
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("OvsDpdkConfig named user resolution", Label(Tier2), func() {
	It("stat resolves a named user (root) to its numeric UID", func(ctx SpecContext) {
		DeferCleanup(ApplyYAML, MustRenderManifest("ovsdpdk-config.yaml.tmpl", defaultOvsDpdkConfigData()))

		cfg := defaultOvsDpdkConfigData()
		cfg.User = "root"
		ApplyYAML(MustRenderManifest("ovsdpdk-config.yaml.tmpl", cfg))

		const (
			claimName = "e2e-config-user-root-claim"
			podName   = "e2e-pod-config-user-root"
		)
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-config-user-root-policy", NodeNames: []string{nodeName}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, nodeName, Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		pod := WaitForPodRunning(ctx, TestNamespace, podName)

		socketDir := SocketDirPath(string(pod.UID), claimName, "vhost-port")
		Eventually(func() bool { return DirExists(ctx, nodeName, socketDir) }).
			WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(BeTrue())

		uid, _ := statOwnership(ctx, nodeName, socketDir)
		Expect(uid).To(Equal("0"), "root should resolve to UID 0")
	})
})

var _ = Describe("OvsDpdkConfig multiple ACL users", Label(Tier2), func() {
	It("getfacl shows an entry for every configured ACL user", func(ctx SpecContext) {
		DeferCleanup(ApplyYAML, MustRenderManifest("ovsdpdk-config.yaml.tmpl", defaultOvsDpdkConfigData()))

		cfg := defaultOvsDpdkConfigData()
		cfg.ACLUsers = []string{Plat.ConfigACLUser, "root"}
		ApplyYAML(MustRenderManifest("ovsdpdk-config.yaml.tmpl", cfg))

		const (
			claimName = "e2e-config-multi-acl-claim"
			podName   = "e2e-pod-config-multi-acl"
		)
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-config-multi-acl-policy", NodeNames: []string{nodeName}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, nodeName, Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		pod := WaitForPodRunning(ctx, TestNamespace, podName)

		socketDir := SocketDirPath(string(pod.UID), claimName, "vhost-port")
		Eventually(func() bool { return DirExists(ctx, nodeName, socketDir) }).
			WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(BeTrue())

		Expect(hasACLEntry(ctx, nodeName, socketDir, Plat.ConfigACLUser)).To(BeTrue(), "missing ACL entry for %s", Plat.ConfigACLUser)
		Expect(hasACLEntry(ctx, nodeName, socketDir, "user:root:rwx")).To(BeTrue(), "missing ACL entry for root")
	})
})

var _ = Describe("OvsDpdkConfig custom containerRootPath", Label(Tier2), func() {
	It("the socket directory is mounted at the configured containerRootPath", func(ctx SpecContext) {
		DeferCleanup(ApplyYAML, MustRenderManifest("ovsdpdk-config.yaml.tmpl", defaultOvsDpdkConfigData()))

		const customRoot = "/custom/ovsdpdk"
		cfg := defaultOvsDpdkConfigData()
		cfg.ContainerRootPath = customRoot
		ApplyYAML(MustRenderManifest("ovsdpdk-config.yaml.tmpl", cfg))

		const (
			claimName = "e2e-config-rootpath-claim"
			podName   = "e2e-pod-config-rootpath"
		)
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-config-rootpath-policy", NodeNames: []string{nodeName}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, nodeName, Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		WaitForPodRunning(ctx, TestNamespace, podName)

		containerDir := filepath.Join(customRoot, claimName, "vhost-port")
		_, err := KubectlExec(ctx, TestNamespace, podName, "consumer", "test", "-d", containerDir)
		Expect(err).NotTo(HaveOccurred(), "container dir %s not found", containerDir)
	})
})

var _ = Describe("Missing OvsDpdkConfig", Label(Tier2), func() {
	It("prepare fails when the default OvsDpdkConfig doesn't exist", func(ctx SpecContext) {
		DeferCleanup(ApplyYAML, MustRenderManifest("ovsdpdk-config.yaml.tmpl", defaultOvsDpdkConfigData()))
		RunKubectl("delete", "ovsdpdkconfig", "default", "--ignore-not-found")

		const (
			claimName = "e2e-config-missing-claim"
			podName   = "e2e-pod-config-missing"
		)
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-config-missing-policy", NodeNames: []string{nodeName}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, nodeName, Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		expectPrepareRejected(ctx, podName, claimName,
			MatchRegexp(`(?i)missing vhostuser configuration`))
	})
})

var _ = Describe("OvsDpdkConfig updated", Label(Tier2), func() {
	It("existing socket dirs keep their ownership; only new ones pick up the new user", func(ctx SpecContext) {
		DeferCleanup(ApplyYAML, MustRenderManifest("ovsdpdk-config.yaml.tmpl", defaultOvsDpdkConfigData()))

		const (
			claimNameA = "e2e-config-update-claim-a"
			podNameA   = "e2e-pod-config-update-a"
			claimNameB = "e2e-config-update-claim-b"
			podNameB   = "e2e-pod-config-update-b"
			newUser    = "2002"
		)
		nodeName := Workers[0]
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-config-update-policy", NodeNames: []string{nodeName}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, nodeName, Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimNameA, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podNameA, Namespace: TestNamespace, ClaimName: claimNameA}))
		podA := WaitForPodRunning(ctx, TestNamespace, podNameA)

		socketDirA := SocketDirPath(string(podA.UID), claimNameA, "vhost-port")
		Eventually(func() bool { return DirExists(ctx, nodeName, socketDirA) }).
			WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(BeTrue())

		uidA, _ := statOwnership(ctx, nodeName, socketDirA)
		Expect(uidA).To(Equal(OvsUID(ctx, nodeName)), "pod A should have the original UID")

		cfg := defaultOvsDpdkConfigData()
		cfg.User = newUser
		ApplyYAML(MustRenderManifest("ovsdpdk-config.yaml.tmpl", cfg))

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimNameB, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podNameB, Namespace: TestNamespace, ClaimName: claimNameB}))
		podB := WaitForPodRunning(ctx, TestNamespace, podNameB)

		socketDirB := SocketDirPath(string(podB.UID), claimNameB, "vhost-port")
		Eventually(func() bool { return DirExists(ctx, nodeName, socketDirB) }).
			WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(BeTrue())

		uidB, _ := statOwnership(ctx, nodeName, socketDirB)
		Expect(uidB).To(Equal(newUser), "pod B should have the new UID")

		uidAAfter, _ := statOwnership(ctx, nodeName, socketDirA)
		Expect(uidAAfter).To(Equal(OvsUID(ctx, nodeName)), "pod A's dir should not be retroactively modified")
	})
})
