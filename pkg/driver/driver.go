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

// Package driver implements the DRA kubelet plugin for OVS-DPDK vhost-user ports.
package driver

import (
	"context"
	"fmt"
	"sync"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	coreclientset "k8s.io/client-go/kubernetes"
	metadatav1alpha1 "k8s.io/dynamic-resource-allocation/api/metadata/v1alpha1"
	metadatav1beta1 "k8s.io/dynamic-resource-allocation/api/metadata/v1beta1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"

	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/claimstore"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/devicestate"
	dratypes "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/types"
)

// Driver is the DRA kubelet plugin for OVS-DPDK vhost-user ports.
type Driver struct {
	log         klog.Logger
	nodeName    string
	deviceState devicestate.DeviceStateIface
	claimStore  claimstore.PreparedClaimStore
	helper      *kubeletplugin.Helper
	client      coreclientset.Interface
	// wg tracks in-flight PrepareResourceClaims / UnprepareResourceClaims
	wg sync.WaitGroup
}

// Config encapsulates the Driver configuration.
type Config struct {
	NodeName             string
	EnableDeviceMetadata bool
	PluginDataDir        string
	CdiDir               string
	DBPath               string
}

// New creates a new Driver and registers it with kubelet.
func New(ctx context.Context, devState devicestate.DeviceStateIface, kubeClient coreclientset.Interface, config *Config) (*Driver, error) {
	logger := klog.FromContext(ctx).WithName("driver")

	cs, err := claimstore.New(config.DBPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create PreparedClaimStore: %w", err)
	}

	// Rebuild the state derived from the claims prepared before this restart,
	// so that the port configs they use stay protected from deletion.
	stored, err := cs.List()
	if err != nil {
		_ = cs.Close()
		return nil, fmt.Errorf("list prepared claims: %w", err)
	}
	restored := make([]*dratypes.PreparedDevice, 0, len(stored))
	for _, devices := range stored {
		restored = append(restored, devices...)
	}
	devState.RestorePortConfigUsage(ctx, restored)

	d := &Driver{
		log:         logger,
		nodeName:    config.NodeName,
		deviceState: devState,
		claimStore:  cs,
		client:      kubeClient,
	}

	opts := pluginOptions(config, kubeClient)

	helper, err := kubeletplugin.Start(ctx, d, opts...)
	if err != nil {
		_ = cs.Close()
		return nil, fmt.Errorf("start kubelet plugin: %w", err)
	}

	d.helper = helper
	d.deviceState.SetRepublishCallback(d.PublishResources)
	d.log.Info("DRA driver started")
	return d, nil
}

// pluginOptions configures the kubelet helper, including optional metadata output.
func pluginOptions(config *Config, kubeClient coreclientset.Interface) []kubeletplugin.Option {
	opts := []kubeletplugin.Option{
		kubeletplugin.DriverName(consts.DriverName),
		kubeletplugin.NodeName(config.NodeName),
		kubeletplugin.KubeClient(kubeClient),
		kubeletplugin.PluginDataDirectoryPath(config.PluginDataDir),
	}
	if config.EnableDeviceMetadata {
		opts = append(opts,
			// v1beta1 is required by the helper; retain v1alpha1 for older consumers.
			kubeletplugin.EnableDeviceMetadata(true, []schema.GroupVersion{
				metadatav1beta1.SchemeGroupVersion,
				metadatav1alpha1.SchemeGroupVersion,
			}),
			kubeletplugin.CDIDirectory(config.CdiDir),
		)
	}

	return opts
}

// PublishResources publishes the current set of allocatable devices as a
// ResourceSlice to the Kubernetes API server.
func (d *Driver) PublishResources(ctx context.Context) error {
	logger := klog.FromContext(ctx).WithName("PublishResources")

	allocatable := d.deviceState.GetAllocatableDevices()
	devices := make([]resourceapi.Device, 0, len(allocatable))
	for _, device := range allocatable {
		devices = append(devices, device.Device)
	}

	resources := resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			d.nodeName: {
				Slices: []resourceslice.Slice{
					{Devices: devices},
				},
			},
		},
	}

	logger.Info("Publishing resources", "devices", len(devices))
	return d.helper.PublishResources(ctx, resources)
}

// WatchHealthStatus reports that this driver does not monitor device health.
// The helper translates this sentinel into an Unimplemented response to kubelet.
// TODO: Consider implementing device health monitoring in the future.
func (d *Driver) WatchHealthStatus(_ context.Context, _ chan<- kubeletplugin.DeviceHealthReport) error {
	return kubeletplugin.ErrHealthNotSupported
}

func (d *Driver) HandleError(ctx context.Context, err error, msg string) {
	klog.FromContext(ctx).WithName("HandleError").Error(err, msg)
}

// Stop shuts down the DRA driver and deregisters from kubelet.
func (d *Driver) Stop() {
	d.helper.Stop()

	// kubeletplugin.Helper.Stop() will stop accepting new requests but
	// in-flight operations are not aborted. Wait until all active
	// PrepareResourceClaims / UnprepareResourceClaims handlers
	// return, and only then close the claimStore.
	d.wg.Wait()
	if err := d.claimStore.Close(); err != nil {
		d.log.Error(err, "Failed to close claim store")
	}
}
