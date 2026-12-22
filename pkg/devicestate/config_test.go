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

package devicestate

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"

	ovsportv1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsport/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/consts"
)

// makeOpaqueClaimConfig builds a DeviceAllocationConfiguration entry with an
// OvsPortConfigReference payload sourced from a ResourceClaim.
func makeOpaqueClaimConfig(requests []string, ref ovsportv1alpha1.OvsPortConfigReference) resourceapi.DeviceAllocationConfiguration {
	raw, err := json.Marshal(ref)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return makeRawClaimConfig(requests, raw)
}

// makeRawClaimConfig builds a claim-sourced DeviceAllocationConfiguration
// entry from a raw opaque payload.
func makeRawClaimConfig(requests []string, raw []byte) resourceapi.DeviceAllocationConfiguration {
	return resourceapi.DeviceAllocationConfiguration{
		Source:   resourceapi.AllocationConfigSourceClaim,
		Requests: requests,
		DeviceConfiguration: resourceapi.DeviceConfiguration{
			Opaque: &resourceapi.OpaqueDeviceConfiguration{
				Driver:     consts.DriverName,
				Parameters: runtime.RawExtension{Raw: raw},
			},
		},
	}
}

// makeOpaqueClassConfig builds a DeviceAllocationConfiguration entry sourced
// from a DeviceClass (class-sourced).
func makeOpaqueClassConfig(requests []string, raw []byte) resourceapi.DeviceAllocationConfiguration {
	return resourceapi.DeviceAllocationConfiguration{
		Source:   resourceapi.AllocationConfigSourceClass,
		Requests: requests,
		DeviceConfiguration: resourceapi.DeviceConfiguration{
			Opaque: &resourceapi.OpaqueDeviceConfiguration{
				Driver:     consts.DriverName,
				Parameters: runtime.RawExtension{Raw: raw},
			},
		},
	}
}

var _ = Describe("parseClaimConfigs", func() {
	const request = "req-0"

	validRef := func(name string) ovsportv1alpha1.OvsPortConfigReference {
		ref := ovsportv1alpha1.OvsPortConfigReference{Name: name}
		ref.APIVersion = ovsportv1alpha1.APIVersion
		ref.Kind = ovsportv1alpha1.KindOvsPortConfigReference
		return ref
	}

	It("returns no reference when the config list is empty", func() {
		result, err := parseClaimConfigs(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.getRef(request)).To(BeEmpty())
	})

	It("returns no reference when no entry matches the driver", func() {
		cfg := makeOpaqueClaimConfig(nil, validRef("tenant-port"))
		cfg.Opaque.Driver = "other.driver.io"
		result, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.getRef(request)).To(BeEmpty())
	})

	It("returns no reference when the entry is scoped to a different request", func() {
		cfg := makeOpaqueClaimConfig([]string{"other-req"}, validRef("tenant-port"))
		result, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.getRef(request)).To(BeEmpty())
	})

	It("matches an entry with empty Requests (applies to all)", func() {
		cfg := makeOpaqueClaimConfig(nil, validRef("tenant-port"))
		result, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.getRef(request)).To(Equal("tenant-port"))
	})

	It("matches an entry explicitly scoped to the request", func() {
		cfg := makeOpaqueClaimConfig([]string{request}, validRef("tenant-port"))
		result, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.getRef(request)).To(Equal("tenant-port"))
	})

	It("prefers a request-scoped entry over an applies-to-all entry", func() {
		result, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{
			makeOpaqueClaimConfig(nil, validRef("default-port")),
			makeOpaqueClaimConfig([]string{request}, validRef("tenant-port")),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.getRef(request)).To(Equal("tenant-port"))
		// A different request falls back to the applies-to-all entry.
		Expect(result.getRef("other-req")).To(Equal("default-port"))
	})

	It("skips class-sourced entries without error", func() {
		raw, _ := json.Marshal(validRef("tenant-port"))
		cfg := makeOpaqueClassConfig(nil, raw)
		result, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.getRef(request)).To(BeEmpty())
	})

	It("returns an error for an unexpected kind", func() {
		bad := validRef("tenant-port")
		bad.Kind = "WrongKind"
		cfg := makeOpaqueClaimConfig(nil, bad)
		_, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).To(MatchError(ContainSubstring("unexpected kind")))
	})

	It("returns an error for an unexpected apiVersion", func() {
		bad := validRef("tenant-port")
		bad.APIVersion = "wrong.group.io/v1"
		cfg := makeOpaqueClaimConfig(nil, bad)
		_, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).To(MatchError(ContainSubstring("unexpected apiVersion")))
	})

	It("returns an error for malformed JSON", func() {
		cfg := makeRawClaimConfig(nil, []byte(`{not valid json`))
		_, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).To(MatchError(ContainSubstring("unmarshal")))
	})

	It("rejects the inline configuration that the reference replaced", func() {
		raw := []byte(`{"apiVersion":"` + ovsportv1alpha1.APIVersion + `","kind":"OvsPortConfigReference","vlan":100}`)
		cfg := makeRawClaimConfig(nil, raw)
		_, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).To(MatchError(ContainSubstring("unmarshal")))
	})

	It("returns an error when the name is missing", func() {
		cfg := makeOpaqueClaimConfig(nil, validRef(""))
		_, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).To(MatchError(ContainSubstring("name is required")))
	})

	It("returns an error when the name is not a valid object name", func() {
		cfg := makeOpaqueClaimConfig(nil, validRef("Not A Name"))
		_, err := parseClaimConfigs([]resourceapi.DeviceAllocationConfiguration{cfg})
		Expect(err).To(MatchError(ContainSubstring("invalid name")))
	})
})
