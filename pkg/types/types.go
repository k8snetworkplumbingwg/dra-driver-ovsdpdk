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

package types

import (
	"context"

	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	ctrl "sigs.k8s.io/controller-runtime"

	ovsdpdkdrav1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkdra/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/flags"
)

// Flags holds all parsed CLI flags.
type Flags struct {
	NodeName                      string
	Namespace                     string
	ConfigName                    string
	CdiRoot                       string
	DBPath                        string
	KubeletRegistrarDirectoryPath string
	KubeletPluginsDirectoryPath   string
	OVSRunDir                     string
	EnableDeviceMetadata          bool
	LoggingConfig                 *flags.LoggingConfig
	KubeClientConfig              flags.KubeClientConfig
}

// Config is the top-level runtime configuration passed between components.
type Config struct {
	Flags         *Flags
	K8sClient     coreclientset.Interface
	Manager       ctrl.Manager
	CancelMainCtx context.CancelCauseFunc
}

// DriverPluginPath returns the path where the driver registers its kubelet plugin socket.
func (c *Config) DriverPluginPath() string {
	return c.Flags.KubeletPluginsDirectoryPath + "/" + consts.DriverName
}

// MountInfo describes the vhost-user socket directory on both sides of the CDI mount.
type MountInfo struct {
	HostDir      string `json:"hostDir"`
	ContainerDir string `json:"containerDir"`
}

// SocketInfo describes the vhost-user socket path on both sides of the CDI mount.
type SocketInfo struct {
	HostPath      string `json:"hostPath"`
	ContainerPath string `json:"containerPath"`
}

// PortConfigRef identifies the OvsDpdkPortConfig a device was prepared from.
// It lives in the namespace of the ResourceClaim that referenced it.
type PortConfigRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// String returns the "<namespace>/<name>" form of the reference, as recorded
// in the OVS port external_ids.
func (r PortConfigRef) String() string {
	return r.Namespace + "/" + r.Name
}

// PreparedDevice is the unit of prepared state for a single ResourceClaim.
type PreparedDevice struct {
	Device              kubeletplugin.Device           `json:"device"`
	ClaimNamespacedName kubeletplugin.NamespacedObject `json:"claimNamespacedName"`
	BridgeName          string                         `json:"bridgeName"`
	OVSPortName         string                         `json:"ovsPortName"`
	Mount               MountInfo                      `json:"mount"`
	Socket              SocketInfo                     `json:"socket"`
	// PortConfigRef is the OvsDpdkPortConfig the device was prepared from,
	// nil when the claim did not reference one. It is what lets the driver
	// rebuild, after a restart, the set of port configs this node must keep
	// alive with its finalizer.
	PortConfigRef *PortConfigRef `json:"portConfigRef,omitempty"`
	// PortConfig is the spec of that object as it was at prepare time. Later
	// changes are applied to the OVS port but are not reflected here.
	PortConfig *ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec `json:"portConfig,omitempty"`
}
