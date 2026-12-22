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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/consts"
)

const (
	// KindOvsPortConfigReference is the Kind value for OvsPortConfigReference.
	KindOvsPortConfigReference = "OvsPortConfigReference"

	// APIVersion is the apiVersion value for types in this package.
	APIVersion = consts.GroupName + "/v1alpha1"
)

// OvsPortConfigReference is the opaque per-allocation configuration embedded
// in a ResourceClaim. It selects, by name, the OvsDpdkPortConfig that holds
// the OVS port properties to apply to the allocated port.
//
// The referenced object must live in the same namespace as the ResourceClaim.
// Preparation fails when it does not exist or is being deleted.
type OvsPortConfigReference struct {
	metav1.TypeMeta `json:",inline"`

	// Name is the name of the OvsDpdkPortConfig to apply, in the namespace of
	// the ResourceClaim.
	Name string `json:"name"`
}
