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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("MTU", Ordered, Label(Tier1), func() {
	const (
		claimName = "e2e-mtu-claim"
		podName   = "e2e-mtu-pod"
		mtu       = 9000
	)

	var pod *corev1.Pod
	var ports []string
	var claimUID string

	BeforeAll(func(ctx SpecContext) {
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-mtu-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}, Mtu: IntPtr(mtu)}))
		WaitForDeviceMtuInSlice(ctx, Workers[0], Plat.Bridge0, mtu)

		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		pod = WaitForPodRunning(ctx, TestNamespace, podName)

		c, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		claimUID = string(c.UID)

		ports = WaitForOvsPorts(ctx, pod.Spec.NodeName, claimUID)
	})

	It("mtu attribute is present in the ResourceSlice device", Label(Tier1), func(ctx SpecContext) {
		attrKey := resourceapi.QualifiedName(DriverName + "/mtu")
		nodeSlices, err := ResourceSlicesForNode(ctx, Workers[0])
		Expect(err).NotTo(HaveOccurred())
		var found bool
		for _, s := range nodeSlices {
			for _, d := range s.Spec.Devices {
				if d.Name == Plat.Bridge0 {
					attr, ok := d.Attributes[attrKey]
					Expect(ok).To(BeTrue(), "mtu attribute missing on device %s", Plat.Bridge0)
					Expect(attr.IntValue).NotTo(BeNil())
					Expect(*attr.IntValue).To(Equal(int64(mtu)))
					found = true
				}
			}
		}
		Expect(found).To(BeTrue(), "device %s not found in ResourceSlices", Plat.Bridge0)
	})

	It("mtu_request is set on the OVS interface", Label(Tier1), func(ctx SpecContext) {
		got, err := OvsInterfaceGet(ctx, pod.Spec.NodeName, ports[0], "mtu_request")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(fmt.Sprintf("%d", mtu)))
	})

	It("mtu is present in the in-container device metadata file", Label(Tier1), func(ctx SpecContext) {
		Eventually(func(g Gomega) {
			md, err := readDeviceMetadataFile(ctx, TestNamespace, podName, "consumer",
				claimName, "vhost-port")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(md.Requests).To(HaveLen(1))
			g.Expect(md.Requests[0].Devices).To(HaveLen(1))
			dev := md.Requests[0].Devices[0]
			mtuAttr, ok := dev.Attributes["mtu"]
			g.Expect(ok).To(BeTrue(), "mtu attribute missing from device metadata, got: %v", dev.Attributes)
			g.Expect(mtuAttr.IntValue).NotTo(BeNil())
			g.Expect(*mtuAttr.IntValue).To(Equal(int64(mtu)))
		}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())
	})
})

var _ = Describe("MTU absent", Label(Tier2), func() {
	It("mtu_request is 1500 when no mtu is configured", func(ctx SpecContext) {
		const (
			plainClaimName = "e2e-mtu-absent-claim"
			plainPodName   = "e2e-mtu-absent-pod"
		)
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-mtu-absent-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge1}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge1)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: plainClaimName, Namespace: TestNamespace, BridgeName: Plat.Bridge1}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
			podData{Name: plainPodName, Namespace: TestNamespace, ClaimName: plainClaimName}))
		plainPod := WaitForPodRunning(ctx, TestNamespace, plainPodName)

		c, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, plainClaimName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())

		plainPorts := WaitForOvsPorts(ctx, plainPod.Spec.NodeName, string(c.UID))

		got, err := OvsInterfaceGet(ctx, plainPod.Spec.NodeName, plainPorts[0], "mtu_request")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("1500"))
	})
})
