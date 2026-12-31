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
)

// OvsDpdkPortConfig defines the OVS port properties applied to the vhost-user
// ports of the ResourceClaims that reference it. It is namespaced and is
// referenced by name from a claim's opaque configuration, through an
// OvsPortConfigReference, within the same namespace as the claim.
//
// The driver applies the spec when the port is created and keeps existing
// ports in sync with it, so VLAN and rate limiting can be changed without
// recreating the ResourceClaim and therefore without migrating a VM. One
// object can serve any number of claims, in which case editing it re-rates
// all of their ports at once.
//
// While at least one prepared claim on a node references the object, that node
// keeps a finalizer on it, so deletion only completes once no port uses it.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="VLAN",type=integer,JSONPath=`.spec.vlan`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type OvsDpdkPortConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is the OVS port configuration applied to the ports of the claims
	// referencing this object.
	Spec OvsDpdkPortConfigSpec `json:"spec"`
}

// OvsDpdkPortConfigSpec defines the desired OVS port properties.
type OvsDpdkPortConfigSpec struct {
	// Vlan is the VLAN ID to configure on the OVS port (0-4095).
	// When unset, the port is untagged.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4095
	Vlan *int32 `json:"vlan,omitempty"`

	// RateLimiting configures ingress and egress rate limiting on the OVS port.
	// +optional
	RateLimiting *OvsDpdkRateLimiting `json:"rateLimiting,omitempty"`
}

// OvsDpdkRateLimiting configures ingress and egress rate limiting on an OVS
// port. A nil Ingress or Egress means no limiting in that direction.
type OvsDpdkRateLimiting struct {
	// Ingress configures policing of traffic received by OVS from the guest.
	// +optional
	Ingress *OvsDpdkIngressPolicing `json:"ingress,omitempty"`

	// Egress configures policing of traffic transmitted by OVS to the guest,
	// using the OVS-DPDK "egress-policer" QoS type.
	// +optional
	Egress *OvsDpdkEgressPolicing `json:"egress,omitempty"`
}

// OvsDpdkIngressPolicing configures ingress policing on an OVS port.
type OvsDpdkIngressPolicing struct {
	// MaxRateKbps is the maximum ingress rate in kbps
	// (ingress_policing_rate). 0 means unlimited.
	// +kubebuilder:validation:Minimum=0
	MaxRateKbps uint32 `json:"maxRateKbps"`

	// BurstKb is the maximum ingress burst size in kb
	// (ingress_policing_burst). 0 or omitted means the OVS default.
	// +optional
	// +kubebuilder:validation:Minimum=0
	BurstKb *uint32 `json:"burstKb,omitempty"`
}

// OvsDpdkEgressPolicing configures egress policing on an OVS port. Only the
// OVS-DPDK "egress-policer" QoS type (srTCM, single token bucket) is
// supported.
type OvsDpdkEgressPolicing struct {
	// MaxRateKbps is the maximum egress rate in kbps of L3 payload, mapped to
	// the egress-policer committed information rate (cir = maxRateKbps * 1000
	// / 8 bytes/s). Omit the egress block entirely to disable egress policing.
	// +kubebuilder:validation:Minimum=1
	MaxRateKbps uint32 `json:"maxRateKbps"`

	// BurstKb is the committed burst size in kb, mapped to the egress-policer
	// committed burst size (cbs = burstKb * 1000 / 8 bytes). OVS-DPDK has no
	// default cbs, so it is required and must be greater than 0.
	// +kubebuilder:validation:Minimum=1
	BurstKb uint32 `json:"burstKb"`
}

// OvsDpdkPortConfigList contains a list of OvsDpdkPortConfig.
//
// +kubebuilder:object:root=true
type OvsDpdkPortConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OvsDpdkPortConfig `json:"items"`
}
