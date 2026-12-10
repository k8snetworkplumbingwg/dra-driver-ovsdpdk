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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("VLAN tag applied", Label(Tier1), func() {
	const base = "e2e-vlan-tag"

	It("ovs-vsctl get port tag reflects the configured vlan", func(ctx SpecContext) {
		applyPolicy(ctx, base, Workers[0], Plat.Bridge0)
		pod, uid := ApplyClaimPod(ctx, base, ClaimData{BridgeName: Plat.Bridge0, Vlan: IntPtr(100)})
		ports := WaitForOvsPorts(ctx, pod.Spec.NodeName, uid)

		got, err := OvsPortGet(ctx, pod.Spec.NodeName, ports[0], "tag")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("100"))
	})
})

var _ = Describe("No VLAN when unset", Label(Tier2), func() {
	const base = "e2e-vlan-unset"

	It("ovs-vsctl get port tag returns [] (trunk) when vlan is not configured", func(ctx SpecContext) {
		applyPolicy(ctx, base, Workers[0], Plat.Bridge0)
		pod, uid := ApplyClaimPod(ctx, base, ClaimData{BridgeName: Plat.Bridge0})
		ports := WaitForOvsPorts(ctx, pod.Spec.NodeName, uid)

		got, err := OvsPortGet(ctx, pod.Spec.NodeName, ports[0], "tag")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("[]"))
	})
})

var _ = Describe("VLAN 0 is valid", Label(Tier2), func() {
	const base = "e2e-vlan-zero"

	It("ovs-vsctl get port tag returns 0 for the native VLAN", func(ctx SpecContext) {
		applyPolicy(ctx, base, Workers[0], Plat.Bridge0)
		pod, uid := ApplyClaimPod(ctx, base, ClaimData{BridgeName: Plat.Bridge0, Vlan: IntPtr(0)})
		ports := WaitForOvsPorts(ctx, pod.Spec.NodeName, uid)

		got, err := OvsPortGet(ctx, pod.Spec.NodeName, ports[0], "tag")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("0"))
	})
})

var _ = Describe("Invalid VLAN rejected", Label(Tier2), func() {
	const base = "e2e-vlan-invalid"

	It("the driver rejects the claim at prepare, naming the out-of-range vlan", func(ctx SpecContext) {
		applyPolicy(ctx, base, Workers[0], Plat.Bridge0)
		applyClaimAndPod(base, ClaimData{BridgeName: Plat.Bridge0, Vlan: IntPtr(5000)})
		expectPrepareRejected(ctx, base+"-pod", base+"-claim", invalidVlanRejection("5000"))
	})
})

var _ = Describe("Negative VLAN rejected", Label(Tier2), func() {
	const base = "e2e-vlan-negative"

	It("the driver rejects the claim at prepare, naming the negative vlan", func(ctx SpecContext) {
		applyPolicy(ctx, base, Workers[0], Plat.Bridge0)
		applyClaimAndPod(base, ClaimData{BridgeName: Plat.Bridge0, Vlan: IntPtr(-1)})
		expectPrepareRejected(ctx, base+"-pod", base+"-claim", invalidVlanRejection("-1"))
	})
})

var _ = Describe("VLAN apply to all", Label(Tier2), func() {
	const base = "e2e-vlan-apply-all"

	It("a config entry with no requests list applies the vlan to all requests", func(ctx SpecContext) {
		applyPolicy(ctx, base, Workers[0], Plat.Bridge0)
		pod, uid := ApplyClaimPod(ctx, base,
			ClaimData{BridgeName: Plat.Bridge0, Vlan: IntPtr(100), ApplyToAll: true})
		ports := WaitForOvsPorts(ctx, pod.Spec.NodeName, uid)

		got, err := OvsPortGet(ctx, pod.Spec.NodeName, ports[0], "tag")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("100"))
	})
})

var _ = Describe("VLAN apply to all with request-specific override", Label(Tier2), func() {
	const base = "e2e-vlan-override"

	It("the request-specific config wins when listed before the apply-to-all entry", func(ctx SpecContext) {
		applyPolicy(ctx, base, Workers[0], Plat.Bridge0)

		ApplyAndCleanup(MustRenderManifest("claim-vlan-override.yaml.tmpl",
			vlanOverrideClaimData{
				Name:         base + "-claim",
				Namespace:    TestNamespace,
				BridgeName:   Plat.Bridge0,
				SpecificVlan: 200,
				GlobalVlan:   100,
			}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: base + "-pod", Namespace: TestNamespace, ClaimName: base + "-claim"}))
		pod := WaitForPodRunning(ctx, TestNamespace, base+"-pod")
		uid := claimUIDByName(ctx, base+"-claim")

		ports := WaitForOvsPorts(ctx, pod.Spec.NodeName, uid)
		got, err := OvsPortGet(ctx, pod.Spec.NodeName, ports[0], "tag")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("200"))
	})
})
