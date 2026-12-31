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

// Package devicestate manages the lifecycle of vhost-user socket directories
// and their associated OVS ports on a given node.
package devicestate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	ovsdpdkdrav1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkdra/v1alpha1"
	dracdi "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/ovs"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/socketfs"
	dratypes "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/types"
)

// AllocatableDevice pairs a DRA device with its associated BridgeSpec.
type AllocatableDevice struct {
	resourceapi.Device
	BridgeSpec ovsdpdkdrav1alpha1.BridgeSpec
}

// AllocatableDevices maps bridge names to their allocatable device state.
type AllocatableDevices map[string]AllocatableDevice

// DeviceState manages the set of vhost-user devices advertised by this node
// and owns the prepare/unprepare lifecycle for resource claims.
type DeviceState struct {
	mutex             sync.RWMutex
	log               klog.Logger
	republishCallback func(ctx context.Context) error
	allocatable       AllocatableDevices
	vhostUserConfig   *ovsdpdkdrav1alpha1.VhostUserSpec
	cdi               *dracdi.Handler
	socketFS          socketfs.SocketFS
	ovsClient         ovs.Client
	portConfigs       PortConfigClient

	// portConfigUsage records which OvsDpdkPortConfig objects the prepared
	// ports of this node use, and drives this node's finalizer on them.
	portConfigUsage *portConfigUsage

	// portConfigRetry, when set, asks the port config controller to reconcile
	// a port config again. It is used when this node's finalizer could not be
	// released, as no watch event would otherwise bring the object back.
	portConfigRetry atomic.Pointer[func(dratypes.PortConfigRef)]

	// reconcileMu serializes port reconciliation with the resolution of the
	// port configuration and the creation of the port, so an update either
	// observes a newly created port or the port is created from the updated
	// configuration.
	reconcileMu sync.Mutex
}

// portState is the set of OVS port properties the driver keeps in sync with
// the OvsDpdkPortConfig a port was created from.
type portState struct {
	vlan   *int
	limits ovs.PortRateLimits
}

// preparedPortConfig is the port configuration resolved for a device at
// prepare time. Both fields are nil when the claim references no port config.
type preparedPortConfig struct {
	ref  *dratypes.PortConfigRef
	spec *ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec
}

// deviceStatusData is the driver-specific debug payload written into
// ResourceClaim.Status.Devices[].Data after a successful prepare.
type deviceStatusData struct {
	Mount         dratypes.MountInfo                        `json:"mount"`
	Socket        dratypes.SocketInfo                       `json:"socket"`
	BridgeName    string                                    `json:"bridgeName"`
	CDIDeviceIDs  []string                                  `json:"cdiDeviceID"`
	PortConfigRef *dratypes.PortConfigRef                   `json:"portConfigRef,omitempty"`
	Config        *ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec `json:"config,omitempty"`
}

// New creates a new DeviceState with the given CDI handler, SocketFS, OVS
// client and port config client.
func New(cdi *dracdi.Handler, socketFS socketfs.SocketFS, ovsClient ovs.Client, portConfigs PortConfigClient) *DeviceState {
	ds := &DeviceState{
		log:             klog.Background().WithName("DeviceState"),
		allocatable:     AllocatableDevices{},
		cdi:             cdi,
		socketFS:        socketFS,
		ovsClient:       ovsClient,
		portConfigs:     portConfigs,
		portConfigUsage: newPortConfigUsage(),
	}
	ds.updateBridges(make([]ovsdpdkdrav1alpha1.BridgeSpec, 0))
	return ds
}

func (d *DeviceState) clearConfig() {
	d.mutex.Lock()
	d.vhostUserConfig = nil
	d.mutex.Unlock()
}

// UpdateConfig is called by the controller whenever the OvsDpdkConfig object changes.
// spec is nil when the config object does not exist.
func (d *DeviceState) UpdateConfig(ctx context.Context, spec *ovsdpdkdrav1alpha1.OvsDpdkConfigSpec) error {
	logger := klog.FromContext(ctx).WithName("UpdateConfig")
	if spec == nil || spec.VhostUser == nil {
		// The config was deleted (or has no VhostUser). This is a legitimate
		// state, not an error: clear the in-memory config so that prepareDevice
		// consistently refuses to prepare devices without a config, matching the
		// behavior after a node/driver restart.
		logger.Info("OvsDpdkConfig missing or has no VhostUser; clearing config")
		d.clearConfig()
		return nil
	}
	d.updateConfig(spec.VhostUser)
	logger.Info("Config updated", "config", spec.VhostUser)
	return nil
}

// SetRepublishCallback sets a callback that is invoked after UpdatePolicyDevices
// successfully updates the set of allocatable devices.
func (d *DeviceState) SetRepublishCallback(callback func(ctx context.Context) error) {
	d.republishCallback = callback
}

// GetAllocatableDevices returns a copy of the current set of allocatable devices.
func (d *DeviceState) GetAllocatableDevices() AllocatableDevices {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	return maps.Clone(d.allocatable)
}

// GetVhostUserConfig returns the effective vhost-user configuration. If no
// policy has set one, defaults are returned.
func (d *DeviceState) GetVhostUserConfig() *ovsdpdkdrav1alpha1.VhostUserSpec {
	d.mutex.RLock()
	defer d.mutex.RUnlock()
	return d.vhostUserConfig
}

func (d *DeviceState) updateConfig(vhostUser *ovsdpdkdrav1alpha1.VhostUserSpec) {
	vhostUserConfig := vhostUser.DeepCopy()

	// Apply default values
	if vhostUserConfig.ContainerRootPath == "" {
		vhostUserConfig.ContainerRootPath = consts.DefaultContainerRootPath
	}

	d.mutex.Lock()
	d.vhostUserConfig = vhostUserConfig
	d.mutex.Unlock()
}

func (d *DeviceState) updateBridges(bridges []ovsdpdkdrav1alpha1.BridgeSpec) {
	d.mutex.Lock()
	d.allocatable = computeAllocatableDevices(bridges)
	d.mutex.Unlock()
}

// UpdatePolicyDevices is called by the controller whenever the set of matching
// OvsDpdkResourcePolicy objects changes. bridges is the consolidated list of
// bridge specs that apply to this node.
func (d *DeviceState) UpdatePolicyDevices(ctx context.Context, bridges []ovsdpdkdrav1alpha1.BridgeSpec) error {
	logger := klog.FromContext(ctx).WithName("UpdatePolicyDevices")
	logger.Info("Updating policy devices", "bridges", len(bridges))

	seen := make(map[string]struct{}, len(bridges))
	for _, b := range bridges {
		if _, dup := seen[b.Name]; dup {
			return fmt.Errorf("duplicate bridge name %q across OvsDpdkResourcePolicy objects", b.Name)
		}
		seen[b.Name] = struct{}{}
		if b.Mtu < 68 || b.Mtu > 65535 {
			return fmt.Errorf("bridge %q: mtu %d out of range [68, 65535]", b.Name, b.Mtu)
		}
	}

	d.updateBridges(bridges)

	logger.Info("Allocatable devices updated", "bridges", slices.Collect(maps.Keys(d.allocatable)))
	logger.V(2).Info("Allocatable devices updated", "devices", d.allocatable)

	if d.republishCallback != nil {
		if err := d.republishCallback(ctx); err != nil {
			logger.Error(err, "Republish callback failed")
			return fmt.Errorf("republish callback: %w", err)
		}
	}

	return nil
}

// ReconcilePorts brings the OVS ports created from the given OvsDpdkPortConfig
// back in line with its current spec, and returns the number of ports it
// updated. It is called whenever the port config changes, and for every
// existing one after start-up, so that state converges after a driver restart.
func (d *DeviceState) ReconcilePorts(ctx context.Context, ref dratypes.PortConfigRef) (int, error) {
	logger := klog.FromContext(ctx).WithName("ReconcilePorts")

	// Hold reconcileMu across the whole pass so that a concurrent prepare
	// either creates its port before the list below, and is therefore
	// reconciled here, or resolves its configuration afterwards and is
	// created from the latest state.
	d.reconcileMu.Lock()
	defer d.reconcileMu.Unlock()

	// Read the spec under the lock as well: it is served by the informer
	// cache, which is updated before the controller is notified, so it is at
	// least as recent as the change that triggered this reconciliation.
	cfg, err := d.portConfigs.GetPortConfig(ctx, ref.Namespace, ref.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Deletion is blocked while a port uses the config, so this only
			// happens if no port uses it or if the finalizer was
			// force-removed. Leave the ports with the values they were
			// created with.
			logger.V(1).Info("OvsDpdkPortConfig is gone, leaving its ports untouched", "portConfig", ref)
			return 0, nil
		}
		return 0, fmt.Errorf("get OvsDpdkPortConfig %s: %w", ref, err)
	}

	ports, err := d.ovsClient.ListPortsWithExternalID(ctx, ovs.ExternalIDPortConfig, ref.String())
	if err != nil {
		return 0, fmt.Errorf("list ports of OvsDpdkPortConfig %s: %w", ref, err)
	}

	desired := desiredPortState(&cfg.Spec)
	updated := 0
	var errs []error
	for _, port := range ports {
		changed, err := d.applyPortState(ctx, port, desired)
		if err != nil {
			errs = append(errs, err)
		}
		if changed {
			updated++
		}
	}

	return updated, errors.Join(errs...)
}

// applyPortState programs the differences between the current state of an OVS
// port and the state its port config asks for. It reports whether it changed
// anything.
func (d *DeviceState) applyPortState(ctx context.Context, port ovs.PortInfo, desired portState) (bool, error) {
	logger := klog.FromContext(ctx).WithName("applyPortState")
	changed := false

	if desired.limits != port.Current {
		logger.Info("Updating OVS port rate limits",
			"port", port.PortName, "bridge", port.BridgeName,
			"portConfig", port.ExternalIDs[ovs.ExternalIDPortConfig],
			"limits", desired.limits,
		)
		if err := d.ovsClient.SetPortRateLimits(ctx, port.PortName, desired.limits); err != nil {
			if errors.Is(err, ovs.ErrPortNotFound) {
				logger.Info("OVS port disappeared during reconciliation", "port", port.PortName)
				return false, nil
			}
			return false, fmt.Errorf("set rate limits on port %q: %w", port.PortName, err)
		}
		changed = true
	}

	if !equalVlan(desired.vlan, port.Vlan) {
		logger.Info("Updating OVS port VLAN",
			"port", port.PortName, "bridge", port.BridgeName,
			"portConfig", port.ExternalIDs[ovs.ExternalIDPortConfig],
			"vlan", desired.vlan,
		)
		if err := d.ovsClient.SetPortVlan(ctx, port.PortName, desired.vlan); err != nil {
			if errors.Is(err, ovs.ErrPortNotFound) {
				logger.Info("OVS port disappeared during reconciliation", "port", port.PortName)
				return changed, nil
			}
			return changed, fmt.Errorf("set VLAN on port %q: %w", port.PortName, err)
		}
		changed = true
	}

	return changed, nil
}

// SyncPortConfigFinalizer makes this node's finalizer on a port config match
// its local usage: present while at least one prepared port uses it, absent
// otherwise. It is what blocks the deletion of a port config that is still in
// use, and what lets a pending deletion complete once the last port is gone.
//
// cfg is the object as seen by the informer cache. The API server is only
// called when the cached finalizers disagree with the local usage, so that
// syncing the port configs this node does not use, on every node, costs
// nothing. This is eventually consistent: every finalizer change produces a
// watch event, which triggers another sync against the updated object.
func (d *DeviceState) SyncPortConfigFinalizer(ctx context.Context, cfg *ovsdpdkdrav1alpha1.OvsDpdkPortConfig) error {
	ref := dratypes.PortConfigRef{Namespace: cfg.Namespace, Name: cfg.Name}
	return d.portConfigUsage.sync(ref, func(inUse bool) error {
		if slices.Contains(cfg.Finalizers, d.portConfigs.Finalizer()) == inUse {
			return nil
		}
		if inUse {
			return d.portConfigs.AddNodeFinalizer(ctx, ref.Namespace, ref.Name)
		}
		return d.portConfigs.RemoveNodeFinalizer(ctx, ref.Namespace, ref.Name)
	})
}

// SetPortConfigRetryHandler sets the function called when this node's
// finalizer on a port config could not be released, so that the port config
// controller reconciles the object again and retries the removal.
func (d *DeviceState) SetPortConfigRetryHandler(handler func(ref dratypes.PortConfigRef)) {
	d.portConfigRetry.Store(&handler)
}

// PortConfigInUse reports whether a prepared port on this node uses the given
// port config.
func (d *DeviceState) PortConfigInUse(ref dratypes.PortConfigRef) bool {
	return d.portConfigUsage.inUse(ref)
}

// RestorePortConfigUsage rebuilds the port config usage index from the
// devices checkpointed by the driver, so that a restart does not lose track
// of the port configs this node must keep alive. The finalizers themselves
// are not touched here: the port config controller syncs them when it
// reconciles each object after start-up.
func (d *DeviceState) RestorePortConfigUsage(ctx context.Context, devices []*dratypes.PreparedDevice) {
	logger := klog.FromContext(ctx).WithName("RestorePortConfigUsage")

	ports := 0
	for _, pd := range devices {
		if pd == nil || pd.PortConfigRef == nil {
			continue
		}
		// No finalizer call: the object is already protected from the time
		// the port was prepared.
		_ = d.portConfigUsage.add(*pd.PortConfigRef, pd.OVSPortName, nil)
		ports++
	}

	if ports > 0 {
		logger.Info("Restored port config usage", "ports", ports, "portConfigs", d.portConfigUsage.refs())
	}
}

// acquirePortConfig records the port as a user of the OvsDpdkPortConfig a
// request references, and makes sure this node's finalizer protects it before
// the port exists. It returns nil when the claim references no port config.
// On success the caller must call releasePortConfig once the port is gone, or
// if it is never created.
//
// The spec is not read here but by resolvePortConfig, under reconcileMu, so
// that an edit made in between is not missed.
func (d *DeviceState) acquirePortConfig(ctx context.Context, namespace, name, portName string) (*dratypes.PortConfigRef, error) {
	if name == "" {
		return nil, nil
	}
	ref := dratypes.PortConfigRef{Namespace: namespace, Name: name}

	if err := d.portConfigUsage.add(ref, portName, func() error {
		return d.portConfigs.AddNodeFinalizer(ctx, ref.Namespace, ref.Name)
	}); err != nil {
		return nil, fmt.Errorf("reserve OvsDpdkPortConfig %s: %w", ref, err)
	}
	return &ref, nil
}

// resolvePortConfig reads the current spec of an acquired port config. The
// caller must hold reconcileMu: the spec is served by the informer cache,
// which is updated before the port config controller is notified of a
// change, so either the spec read here already includes an edit, or the
// reconciliation of that edit runs after the port is created and fixes it.
// The resolved configuration is empty when ref is nil.
func (d *DeviceState) resolvePortConfig(ctx context.Context, ref *dratypes.PortConfigRef) (*preparedPortConfig, error) {
	if ref == nil {
		return &preparedPortConfig{}, nil
	}
	cfg, err := d.portConfigs.GetPortConfig(ctx, ref.Namespace, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("get OvsDpdkPortConfig %s: %w", ref, err)
	}
	if cfg.DeletionTimestamp != nil {
		// This node's finalizer may already have been there, protecting the
		// ports of other claims, so AddNodeFinalizer did not refuse it.
		return nil, fmt.Errorf("OvsDpdkPortConfig %s is being deleted", ref)
	}
	return &preparedPortConfig{ref: ref, spec: cfg.Spec.DeepCopy()}, nil
}

// releasePortConfig drops a port from the usage index and releases this
// node's finalizer when it was the last user of the port config.
func (d *DeviceState) releasePortConfig(ctx context.Context, ref *dratypes.PortConfigRef, portName string) {
	if ref == nil {
		return
	}
	err := d.portConfigUsage.remove(*ref, portName, func() error {
		return d.portConfigs.RemoveNodeFinalizer(ctx, ref.Namespace, ref.Name)
	})
	if err != nil {
		// Not fatal: the usage entry is gone, so the next reconciliation of
		// the object removes the finalizer. Ask for one, as a terminating
		// object would otherwise get no further watch event.
		klog.FromContext(ctx).Error(err, "Failed to release OvsDpdkPortConfig finalizer, will retry",
			"portConfig", ref.String(), "port", portName)
		if retry := d.portConfigRetry.Load(); retry != nil {
			(*retry)(*ref)
		}
	}
}

// desiredPortState computes the OVS port properties a port config asks for.
func desiredPortState(spec *ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec) portState {
	if spec == nil {
		return portState{}
	}
	state := portState{vlan: vlanPtr(spec.Vlan)}
	if spec.RateLimiting != nil {
		state.limits = rateLimits(spec.RateLimiting.Ingress, spec.RateLimiting.Egress)
	}
	return state
}

// vlanPtr converts an API VLAN ID to the type used by the OVS client.
func vlanPtr(vlan *int32) *int {
	if vlan == nil {
		return nil
	}
	return new(int(*vlan))
}

// equalVlan compares two optional VLAN tags.
func equalVlan(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// rateLimits converts the ingress and egress sections of a port config into
// OVS port rate limits.
func rateLimits(ingress *ovsdpdkdrav1alpha1.OvsDpdkIngressPolicing, egress *ovsdpdkdrav1alpha1.OvsDpdkEgressPolicing) ovs.PortRateLimits {
	var limits ovs.PortRateLimits
	if ingress != nil {
		limits.IngressRateKbps = int(ingress.MaxRateKbps)
		if ingress.BurstKb != nil {
			limits.IngressBurstKb = int(*ingress.BurstKb)
		}
	}
	if egress != nil {
		limits.EgressRateKbps = int(egress.MaxRateKbps)
		limits.EgressBurstKb = int(egress.BurstKb)
	}
	return limits
}

// PrepareResourceClaim prepares all devices in a resource claim. It creates a
// socket directory per device and writes the CDI spec.
func (d *DeviceState) PrepareResourceClaim(ctx context.Context, claim *resourceapi.ResourceClaim) ([]*dratypes.PreparedDevice, error) {
	logger := klog.FromContext(ctx).WithName("PrepareResourceClaim")
	preparedDevices := make([]*dratypes.PreparedDevice, 0)

	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim %s/%s has no allocation", claim.Namespace, claim.Name)
	}
	if len(claim.Status.ReservedFor) == 0 {
		return nil, fmt.Errorf("claim %s/%s has no ReservedFor entry", claim.Namespace, claim.Name)
	}
	if len(claim.Status.ReservedFor) > 1 {
		return nil, fmt.Errorf("multiple pods found for claim %s/%s not supported", claim.Namespace, claim.Name)
	}

	portConfigRefs, err := parseClaimConfigs(claim.Status.Allocation.Devices.Config)
	if err != nil {
		return nil, fmt.Errorf("parse claim configs: %w", err)
	}

	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}

		preparedDevice, err := d.prepareDevice(ctx, claim, &result, portConfigRefs.getRef(result.Request))
		if err != nil {
			logger.Error(err, "error preparing device", "result", result)
			return nil, d.rollback(ctx, fmt.Errorf("error preparing device: %v", err), preparedDevices)
		}
		updateClaimStatus(ctx, claim, result, preparedDevice)
		preparedDevices = append(preparedDevices, preparedDevice)
	}

	if len(preparedDevices) == 0 {
		return nil, fmt.Errorf("no allocation results for driver %s", consts.DriverName)
	}

	if err := d.cdi.CreateClaimSpecFile(preparedDevices); err != nil {
		logger.Error(err, "error creating CDI spec file")
		return nil, d.rollback(ctx, fmt.Errorf("error creating CDI spec file: %v", err), preparedDevices)
	}

	return preparedDevices, nil
}

func (d *DeviceState) prepareDevice(ctx context.Context, claim *resourceapi.ResourceClaim, result *resourceapi.DeviceRequestAllocationResult, portConfigName string) (*dratypes.PreparedDevice, error) {
	logger := klog.FromContext(ctx).WithName("prepareDevice")

	podUID := k8stypes.UID(claim.Status.ReservedFor[0].UID)

	vhostConfig := d.GetVhostUserConfig()
	if vhostConfig == nil {
		return nil, fmt.Errorf("missing VhostUser configuration")
	}

	// Get the bridge spec while holding the read lock.
	d.mutex.RLock()
	bridgeSpec := d.allocatable[result.Device].BridgeSpec
	d.mutex.RUnlock()

	socketDir := getSocketDir(podUID, claim, result)
	if err := d.socketFS.CreateSocketDir(ctx, socketDir, d.GetVhostUserConfig()); err != nil {
		return nil, fmt.Errorf("create socket directory %q: %w", socketDir, err)
	}

	hostSocketPath := filepath.Join(socketDir, consts.VhostSocketFilename)
	portName := ovsPortName(claim.UID, result.Request)

	// Protect the port config with this node's finalizer before the port
	// that depends on it exists.
	portConfigRef, err := d.acquirePortConfig(ctx, claim.Namespace, portConfigName, portName)
	if err != nil {
		_ = d.socketFS.RemoveSocketDir(socketDir)
		return nil, err
	}

	portConfig, params, err := d.createPort(ctx, claim, result, portName, hostSocketPath, portConfigRef, bridgeSpec)
	if err != nil {
		d.releasePortConfig(ctx, portConfigRef, portName)
		_ = d.socketFS.RemoveSocketDir(socketDir)
		return nil, err
	}

	cdiDeviceID := dracdi.DeviceID(claim.UID, result.Device, result.Request)
	containerDir := getContainerDir(vhostConfig.ContainerRootPath, claim, result.Request)
	containerSocketPath := filepath.Join(containerDir, consts.VhostSocketFilename)

	pd := &dratypes.PreparedDevice{
		Device: kubeletplugin.Device{
			Requests:     []string{result.Request},
			PoolName:     result.Pool,
			DeviceName:   result.Device,
			CDIDeviceIDs: []string{cdiDeviceID},
			Metadata: &kubeletplugin.DeviceMetadata{
				Attributes: deviceMetadataAttrs(containerSocketPath, params),
			},
		},
		ClaimNamespacedName: kubeletplugin.NamespacedObject{
			NamespacedName: k8stypes.NamespacedName{
				Name:      claim.Name,
				Namespace: claim.Namespace,
			},
			UID: claim.UID,
		},
		BridgeName:  result.Device,
		OVSPortName: portName,
		Mount: dratypes.MountInfo{
			HostDir:      socketDir,
			ContainerDir: containerDir,
		},
		Socket: dratypes.SocketInfo{
			HostPath:      hostSocketPath,
			ContainerPath: containerSocketPath,
		},
		PortConfigRef: portConfig.ref,
		PortConfig:    portConfig.spec,
	}

	logger.Info("Prepared successful", "device", pd)
	return pd, nil
}

// createPort resolves the port config and creates the OVS port from it.
// Both happen under reconcileMu, serialized with port reconciliation: either
// the reconciler observes this port or this creation observes the latest
// configuration.
func (d *DeviceState) createPort(
	ctx context.Context,
	claim *resourceapi.ResourceClaim,
	result *resourceapi.DeviceRequestAllocationResult,
	portName, hostSocketPath string,
	portConfigRef *dratypes.PortConfigRef,
	bridgeSpec ovsdpdkdrav1alpha1.BridgeSpec,
) (*preparedPortConfig, *ovs.OvsPortParams, error) {
	logger := klog.FromContext(ctx).WithName("createPort")

	d.reconcileMu.Lock()
	defer d.reconcileMu.Unlock()

	portConfig, err := d.resolvePortConfig(ctx, portConfigRef)
	if err != nil {
		return nil, nil, err
	}

	params := ovsPortParams(claim, portConfig, bridgeSpec)
	logger.Info("creating OVS port", "name", portName, "socket", hostSocketPath, "params", params)
	if err := d.ovsClient.CreatePort(ctx, result.Device, portName, hostSocketPath, params); err != nil {
		return nil, nil, fmt.Errorf("create OVS port %q on bridge %q: %w", portName, result.Device, err)
	}
	return portConfig, params, nil
}

func (d *DeviceState) rollback(ctx context.Context, err error, devices []*dratypes.PreparedDevice) error {
	rollbackErrs := []error{err}

	for _, device := range devices {
		if rollbackErr := d.unprepareDevice(ctx, device); rollbackErr != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback unprepare failed: %w", rollbackErr))
		}
	}

	return errors.Join(rollbackErrs...)
}

// UnprepareResourceClaim removes the CDI spec and socket directory for each prepared device.
func (d *DeviceState) UnprepareResourceClaim(ctx context.Context, preparedDevices []*dratypes.PreparedDevice) error {
	var errs []error

	for _, pd := range preparedDevices {
		if err := d.unprepareDevice(ctx, pd); err != nil {
			errs = append(errs, fmt.Errorf("unprepare failed: %w", err))
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func (d *DeviceState) unprepareDevice(ctx context.Context, pd *dratypes.PreparedDevice) error {
	logger := klog.FromContext(ctx).WithName("unprepareDevice")
	claimUID := pd.ClaimNamespacedName.UID
	var errs []error

	if err := d.cdi.DeleteClaimSpecFile(claimUID); err != nil {
		logger.Error(err, "Failed to delete CDI spec", "claimUID", claimUID)
	}

	if err := d.ovsClient.DeletePort(ctx, pd.BridgeName, pd.OVSPortName); err != nil {
		if errors.Is(err, ovs.ErrPortNotFound) {
			logger.Info("OVS port already gone, continuing cleanup", "port", pd.OVSPortName, "bridge", pd.BridgeName)
		} else {
			logger.Error(err, "Failed to delete OVS port", "port", pd.OVSPortName, "bridge", pd.BridgeName)
			errs = append(errs, err)
		}
	}

	if err := d.socketFS.RemoveSocketDir(pd.Mount.HostDir); err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		// Keep holding the port config: the port may still exist, and the
		// driver retries the unprepare.
		return errors.Join(errs...)
	}

	// The port is gone: stop holding the port config back from deletion.
	d.releasePortConfig(ctx, pd.PortConfigRef, pd.OVSPortName)
	logger.Info("Cleaned up claim resources", "claimUID", claimUID, "socketDir", pd.Mount.HostDir)
	return nil
}

// getContainerDir returns the container-side mount point for a given claim and request.
func getContainerDir(root string, claim *resourceapi.ResourceClaim, requestName string) string {
	return filepath.Join(root, getPodClaimName(claim), requestName)
}

// getSocketDir returns the socket directory for a given claim and request.
func getSocketDir(podUID k8stypes.UID, claim *resourceapi.ResourceClaim, result *resourceapi.DeviceRequestAllocationResult) string {
	return filepath.Join(consts.HostRootPath, string(podUID)+"_"+getPodClaimName(claim)+"_"+result.Request)
}

// updateClaimStatus writes driver debug data into ResourceClaim.Status.Devices
// after a successful prepare.
func updateClaimStatus(
	ctx context.Context,
	claim *resourceapi.ResourceClaim,
	allocResult resourceapi.DeviceRequestAllocationResult,
	pd *dratypes.PreparedDevice,
) {
	logger := klog.FromContext(ctx).WithName("updateClaimStatus")

	payload, err := json.Marshal(deviceStatusData{
		Mount:         pd.Mount,
		Socket:        pd.Socket,
		BridgeName:    pd.BridgeName,
		CDIDeviceIDs:  pd.Device.CDIDeviceIDs,
		PortConfigRef: pd.PortConfigRef,
		Config:        pd.PortConfig,
	})
	if err != nil {
		logger.Error(err, "Failed to marshal claim status data", "claimUID", claim.UID)
		return
	}

	claim.Status.Devices = upsertDeviceStatus(claim.Status.Devices, resourceapi.AllocatedDeviceStatus{
		Driver:  allocResult.Driver,
		Pool:    allocResult.Pool,
		Device:  allocResult.Device,
		ShareID: (*string)(allocResult.ShareID),
		Data:    &runtime.RawExtension{Raw: payload},
	})
}

// computeAllocatableDevices converts a list of bridge specs into DRA device specifications.
func computeAllocatableDevices(bridges []ovsdpdkdrav1alpha1.BridgeSpec) AllocatableDevices {
	devices := make(AllocatableDevices, len(bridges))
	for _, bridge := range bridges {
		devices[bridge.Name] = bridgeToDevice(bridge)
	}
	return devices
}

func bridgeToDevice(bridge ovsdpdkdrav1alpha1.BridgeSpec) AllocatableDevice {
	one := resource.NewQuantity(1, resource.DecimalSI)
	allowMultiple := true
	bridgeName := bridge.Name
	attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
		consts.DriverName + "/" + "bridgeName": {
			StringValue: &bridgeName,
		},
	}
	mtu := int64(bridge.Mtu)
	attrs[consts.DriverName+"/"+"mtu"] = resourceapi.DeviceAttribute{
		IntValue: &mtu,
	}
	return AllocatableDevice{
		Device: resourceapi.Device{
			Name:                     bridge.Name,
			AllowMultipleAllocations: &allowMultiple,
			Attributes:               attrs,
			Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
				consts.DriverName + "/" + "ports": {
					Value: *resource.NewQuantity(consts.DefaultBridgeCapacity, resource.DecimalSI),
					RequestPolicy: &resourceapi.CapacityRequestPolicy{
						Default: one,
						ValidRange: &resourceapi.CapacityRequestPolicyRange{
							Min:  resource.NewQuantity(1, resource.DecimalSI),
							Step: one,
						},
					},
				},
			},
		},
		BridgeSpec: bridge,
	}
}

// ovsPortName derives a stable OVS port/interface name from the first 8 hex
// chars of the claim UID (dashes stripped) and the request name.
func ovsPortName(claimUID k8stypes.UID, request string) string {
	uid := strings.ReplaceAll(string(claimUID), "-", "")
	return uid[:8] + "-" + request
}

// deviceMetadataAttrs builds the DRA device metadata attributes for a prepared
// device.
func deviceMetadataAttrs(containerSocketPath string, params *ovs.OvsPortParams) map[string]resourceapi.DeviceAttribute {
	socketPath := containerSocketPath
	attrs := map[string]resourceapi.DeviceAttribute{
		"vhost-user-path": {StringValue: &socketPath},
	}
	mtu := int64(params.Mtu)
	attrs["mtu"] = resourceapi.DeviceAttribute{IntValue: &mtu}

	if params.IngressRate > 0 {
		rate := int64(params.IngressRate)
		attrs["ingress-policing-rate"] = resourceapi.DeviceAttribute{IntValue: &rate}
	}
	if params.IngressBurst > 0 {
		burst := int64(params.IngressBurst)
		attrs["ingress-policing-burst"] = resourceapi.DeviceAttribute{IntValue: &burst}
	}
	if params.EgressRate > 0 {
		rate := int64(params.EgressRate)
		attrs["egress-policing-rate"] = resourceapi.DeviceAttribute{IntValue: &rate}
	}
	if params.EgressBurst > 0 {
		burst := int64(params.EgressBurst)
		attrs["egress-policing-burst"] = resourceapi.DeviceAttribute{IntValue: &burst}
	}
	return attrs
}

// ovsPortParams creates the port parameters for a request, from the port
// config it references.
func ovsPortParams(claim *resourceapi.ResourceClaim, portConfig *preparedPortConfig, bridge ovsdpdkdrav1alpha1.BridgeSpec) *ovs.OvsPortParams {
	externalIDs := map[string]string{
		"claim-uid":  string(claim.UID),
		"claim-name": claim.Name,
		"namespace":  claim.Namespace,
		"pod-name":   claim.Status.ReservedFor[0].Name,
	}
	if portConfig.ref != nil {
		// Recorded so that the driver can find this port again when the port
		// config changes.
		externalIDs[ovs.ExternalIDPortConfig] = portConfig.ref.String()
	}

	state := desiredPortState(portConfig.spec)

	return &ovs.OvsPortParams{
		ExternalIDs:  externalIDs,
		Vlan:         state.vlan,
		Mtu:          bridge.Mtu,
		IngressRate:  state.limits.IngressRateKbps,
		IngressBurst: state.limits.IngressBurstKb,
		EgressRate:   state.limits.EgressRateKbps,
		EgressBurst:  state.limits.EgressBurstKb,
	}
}

// getPodClaimName returns the stable name of a claim in a Pod.
// For claims created from a ResourceClaimTemplate the kubelet sets the
// pod-local claim name in a standard annotation. For hand-written claims
// the annotation is absent and claim.Name is already stable.
func getPodClaimName(claim *resourceapi.ResourceClaim) string {
	podClaimName := claim.Annotations[resourceapi.PodResourceClaimAnnotation]
	if podClaimName == "" {
		podClaimName = claim.Name
	}
	return podClaimName
}
