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

package v1alpha1_test

import (
	"encoding/json"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	. "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsport/v1alpha1"
)

func TestOvsPortV1alpha1(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ovsport/v1alpha1")
}

var _ = Describe("OvsPortConfigReference", func() {
	Describe("JSON round-trip", func() {
		It("preserves apiVersion, kind and name", func() {
			ref := OvsPortConfigReference{Name: "tenant-port"}
			ref.APIVersion = APIVersion
			ref.Kind = KindOvsPortConfigReference

			data, err := json.Marshal(ref)
			Expect(err).NotTo(HaveOccurred())

			var got OvsPortConfigReference
			Expect(json.Unmarshal(data, &got)).To(Succeed())
			Expect(got.APIVersion).To(Equal(APIVersion))
			Expect(got.Kind).To(Equal(KindOvsPortConfigReference))
			Expect(got.Name).To(Equal("tenant-port"))
		})

		It("unmarshals from a raw opaque payload", func() {
			raw := `{"apiVersion":"ovsdpdk.k8snetworkplumbingwg.io/v1alpha1","kind":"OvsPortConfigReference","name":"tenant-port"}`
			var ref OvsPortConfigReference
			Expect(json.Unmarshal([]byte(raw), &ref)).To(Succeed())
			Expect(ref.APIVersion).To(Equal(APIVersion))
			Expect(ref.Kind).To(Equal(KindOvsPortConfigReference))
			Expect(ref.Name).To(Equal("tenant-port"))
		})
	})
})
