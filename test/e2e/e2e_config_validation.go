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

var _ = Describe("SELinux label CRD validation", Label(Tier2), func() {
	It("valid label is accepted by the API server", func(_ SpecContext) {
		manifest := MustRenderManifest("ovsdpdk-config.yaml.tmpl",
			ovsDpdkConfigData{Name: "e2e-selinux-valid", SelinuxLabel: "system_u:object_r:container_file_t:s0", User: Plat.ConfigUser, Group: Plat.ConfigGroup, ACLUsers: []string{Plat.ConfigACLUser}})
		ApplyAndCleanup(manifest)
	})

	It("label missing a component is rejected", func(_ SpecContext) {
		manifest := MustRenderManifest("ovsdpdk-config.yaml.tmpl",
			ovsDpdkConfigData{Name: "e2e-selinux-invalid-short", SelinuxLabel: "system_u:object_r:container_file_t", User: Plat.ConfigUser, Group: Plat.ConfigGroup, ACLUsers: []string{Plat.ConfigACLUser}})
		expectApplyRejected(manifest,
			ContainSubstring("spec.vhostUser.selinuxLabel"), ContainSubstring("should match"))
	})

	It("label with an empty component is rejected", func(_ SpecContext) {
		manifest := MustRenderManifest("ovsdpdk-config.yaml.tmpl",
			ovsDpdkConfigData{Name: "e2e-selinux-invalid-empty", SelinuxLabel: "system_u::container_file_t:s0", User: Plat.ConfigUser, Group: Plat.ConfigGroup, ACLUsers: []string{Plat.ConfigACLUser}})
		expectApplyRejected(manifest,
			ContainSubstring("spec.vhostUser.selinuxLabel"), ContainSubstring("should match"))
	})

	It("label with no colons is rejected", func(_ SpecContext) {
		manifest := MustRenderManifest("ovsdpdk-config.yaml.tmpl",
			ovsDpdkConfigData{Name: "e2e-selinux-invalid-plain", SelinuxLabel: "badlabel", User: Plat.ConfigUser, Group: Plat.ConfigGroup, ACLUsers: []string{Plat.ConfigACLUser}})
		expectApplyRejected(manifest,
			ContainSubstring("spec.vhostUser.selinuxLabel"), ContainSubstring("should match"))
	})
})

var _ = Describe("MTU CRD validation", Label(Tier2), func() {
	It("valid mtu is accepted by the API server", func(_ SpecContext) {
		manifest := MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-mtu-valid", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}, Mtu: IntPtr(9000)})
		ApplyAndCleanup(manifest)
	})

	It("mtu below 68 is rejected by the API server", func(_ SpecContext) {
		manifest := MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-mtu-too-small", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}, Mtu: IntPtr(67)})
		expectApplyRejected(manifest,
			ContainSubstring("spec.bridges[0].mtu"), ContainSubstring("should be greater than or equal to 68"))
	})

	It("mtu above 65535 is rejected by the API server", func(_ SpecContext) {
		manifest := MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-mtu-too-large", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}, Mtu: IntPtr(65536)})
		expectApplyRejected(manifest,
			ContainSubstring("spec.bridges[0].mtu"), ContainSubstring("should be less than or equal to 65535"))
	})
})

var _ = Describe("Opaque config validation", Label(Tier2), func() {
	It("prepare fails when the opaque config kind is wrong", func(ctx SpecContext) {
		const (
			claimName = "e2e-config-wrong-kind"
			podName   = "e2e-pod-config-wrong-kind"
		)
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-config-wrong-kind-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0, ConfigKind: "WrongKind"}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		expectPrepareRejected(ctx, podName, claimName,
			SatisfyAny(ContainSubstring("WrongKind"), MatchRegexp(`(?i)kind`)))
	})

	It("prepare fails when the opaque config apiVersion is wrong", func(ctx SpecContext) {
		const (
			claimName = "e2e-config-wrong-apiversion"
			podName   = "e2e-pod-config-wrong-apiversion"
		)
		ApplyAndCleanup(MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-config-wrong-apiversion-policy", NodeNames: []string{Workers[0]}, Bridges: []string{Plat.Bridge0}}))
		WaitForDeviceInSlice(ctx, Workers[0], Plat.Bridge0)
		ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl",
			ClaimData{Name: claimName, Namespace: TestNamespace, BridgeName: Plat.Bridge0, ConfigAPIVersion: "wrong/v1"}))
		ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl", podData{Name: podName, Namespace: TestNamespace, ClaimName: claimName}))
		expectPrepareRejected(ctx, podName, claimName,
			SatisfyAny(ContainSubstring("wrong/v1"), MatchRegexp(`(?i)api\s?version|group`)))
	})
})

var _ = Describe("Policy API validation", Label(Tier1), func() {
	It("policy without bridges is rejected by the API server", func(_ SpecContext) {
		manifest := MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-policy-no-bridge", NodeNames: []string{Workers[0]}, Bridges: []string{}})
		// An empty list renders `bridges:` with no items, so the server
		// rejects it either as a null value for the required array or, if a
		// future template emits `[]`, as a minItems violation.
		expectApplyRejected(manifest,
			ContainSubstring("spec.bridges"),
			SatisfyAny(
				ContainSubstring("must be of type array"),
				ContainSubstring("should have at least 1 items"),
				ContainSubstring("Required value"),
			))
	})

	It("a bridge entry without a name is rejected by the API server", func(_ SpecContext) {
		manifest := MustRenderManifest("policy.yaml.tmpl",
			PolicyData{Name: "e2e-policy-bridge-no-name", NodeNames: []string{Workers[0]}, Bridges: []string{""}})
		// `name:` with no value parses as null: rejected either as a type
		// mismatch for the string field or as a missing required field.
		expectApplyRejected(manifest,
			ContainSubstring("spec.bridges[0]"),
			SatisfyAny(
				ContainSubstring("must be of type string"),
				ContainSubstring("Required value"),
			))
	})
})
