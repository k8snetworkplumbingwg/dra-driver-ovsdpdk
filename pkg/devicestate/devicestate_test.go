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

package devicestate_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	ovsdpdkdrav1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkdra/v1alpha1"
	ovsportv1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsport/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/devicestate"
	devicestatemocks "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/devicestate/mocks"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/ovs"
	ovsmocks "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/ovs/mocks"
	socketfsmocks "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/socketfs/mocks"
	dratypes "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/types"
)

func TestDeviceState(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "DeviceState Suite")
}

var _ = Describe("DeviceState", func() {
	var ds *devicestate.DeviceState

	BeforeEach(func() {
		ds = devicestate.New(nil, socketfsmocks.NewMockSocketFS(GinkgoT()), nil,
			devicestatemocks.NewMockPortConfigClient(GinkgoT()))
	})

	Describe("GetAllocatableDevices", func() {
		It("should return an empty non-nil map when no devices are set", func() {
			devices := ds.GetAllocatableDevices()
			Expect(devices).NotTo(BeNil())
			Expect(devices).To(BeEmpty())
		})

		It("should return a copy that does not affect internal state when modified", func() {
			devices := ds.GetAllocatableDevices()
			devices["injected"] = devicestate.AllocatableDevice{}
			Expect(ds.GetAllocatableDevices()).To(BeEmpty())
		})
	})

	Describe("SetRepublishCallback", func() {
		It("should not call the callback during UpdatePolicyDevices if not set", func(ctx SpecContext) {
			Expect(ds.UpdatePolicyDevices(ctx, nil)).To(Succeed())
		})

		It("should call the callback after a successful UpdatePolicyDevices", func(ctx SpecContext) {
			called := false
			ds.SetRepublishCallback(func(_ context.Context) error {
				called = true
				return nil
			})
			Expect(ds.UpdatePolicyDevices(ctx, nil)).To(Succeed())
			Expect(called).To(BeTrue())
		})

		It("should propagate callback errors back to the caller", func(ctx SpecContext) {
			callbackErr := errors.New("publish failed")
			ds.SetRepublishCallback(func(_ context.Context) error {
				return callbackErr
			})
			Expect(ds.UpdatePolicyDevices(ctx, nil)).To(MatchError(ContainSubstring("publish failed")))
		})

		It("should not call the callback when bridge validation fails", func(ctx SpecContext) {
			called := false
			ds.SetRepublishCallback(func(_ context.Context) error {
				called = true
				return nil
			})
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br0", Mtu: consts.DefaultMTU},
				{Name: "br0", Mtu: consts.DefaultMTU},
			}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).NotTo(Succeed())
			Expect(called).To(BeFalse())
		})
	})

	Describe("UpdatePolicyDevices", func() {
		It("should succeed with an empty bridge list", func(ctx SpecContext) {
			Expect(ds.UpdatePolicyDevices(ctx, nil)).To(Succeed())
		})

		It("should succeed with unique bridge names", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br0", Mtu: consts.DefaultMTU},
				{Name: "br1", Mtu: consts.DefaultMTU},
				{Name: "br2", Mtu: consts.DefaultMTU},
			}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(Succeed())
		})

		It("should return an error when two bridges share the same name", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br0", Mtu: consts.DefaultMTU},
				{Name: "br1", Mtu: consts.DefaultMTU},
				{Name: "br0", Mtu: consts.DefaultMTU},
			}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(
				MatchError(ContainSubstring("duplicate bridge name")),
			)
		})

		It("should return an error when all bridges share the same name", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br-phy0", Mtu: consts.DefaultMTU},
				{Name: "br-phy0", Mtu: consts.DefaultMTU},
			}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(
				MatchError(ContainSubstring(`"br-phy0"`)),
			)
		})

		It("should produce one device per bridge with the correct name", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br0", Mtu: consts.DefaultMTU},
				{Name: "br1", Mtu: consts.DefaultMTU},
			}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(Succeed())
			devices := ds.GetAllocatableDevices()
			Expect(devices).To(HaveLen(2))
			Expect(devices).To(HaveKey("br0"))
			Expect(devices).To(HaveKey("br1"))
			Expect(devices["br0"].Name).To(Equal("br0"))
			Expect(devices["br1"].Name).To(Equal("br1"))
		})

		It("should set consumable capacity to DefaultBridgeCapacity and allow multiple allocations", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{{Name: "br0", Mtu: consts.DefaultMTU}}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(Succeed())
			device := ds.GetAllocatableDevices()["br0"]
			Expect(device.AllowMultipleAllocations).To(Equal(ptr.To(true)))
			cap, ok := device.Capacity["ovsdpdk.k8snetworkplumbingwg.io/ports"]
			Expect(ok).To(BeTrue())
			Expect(cap.Value.Value()).To(Equal(int64(consts.DefaultBridgeCapacity)))
		})

		It("should replace allocatable devices on successive calls", func(ctx SpecContext) {
			Expect(ds.UpdatePolicyDevices(ctx, []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br0", Mtu: consts.DefaultMTU}, {Name: "br1", Mtu: consts.DefaultMTU},
			})).To(Succeed())
			Expect(ds.GetAllocatableDevices()).To(HaveLen(2))

			Expect(ds.UpdatePolicyDevices(ctx, []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br2", Mtu: consts.DefaultMTU},
			})).To(Succeed())
			devices := ds.GetAllocatableDevices()
			Expect(devices).To(HaveLen(1))
			Expect(devices).To(HaveKey("br2"))
		})

		It("should leave allocatable devices unchanged when validation fails", func(ctx SpecContext) {
			Expect(ds.UpdatePolicyDevices(ctx, []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br0", Mtu: consts.DefaultMTU},
			})).To(Succeed())

			Expect(ds.UpdatePolicyDevices(ctx, []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br1", Mtu: consts.DefaultMTU}, {Name: "br1", Mtu: consts.DefaultMTU},
			})).NotTo(Succeed())
			devices := ds.GetAllocatableDevices()
			Expect(devices).To(HaveLen(1))
			Expect(devices).To(HaveKey("br0"))
		})

		It("should succeed with a valid mtu on a bridge", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{{Name: "br0", Mtu: 9000}}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(Succeed())
		})

		It("should return an error when mtu is below 68", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{{Name: "br0", Mtu: 67}}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(
				MatchError(ContainSubstring("mtu 67 out of range")),
			)
		})

		It("should return an error when mtu is above 65535", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{{Name: "br0", Mtu: 65536}}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(
				MatchError(ContainSubstring("mtu 65536 out of range")),
			)
		})

		It("should expose mtu as a device attribute when set", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{{Name: "br0", Mtu: 9000}}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(Succeed())
			attr, ok := ds.GetAllocatableDevices()["br0"].Attributes["ovsdpdk.k8snetworkplumbingwg.io/mtu"]
			Expect(ok).To(BeTrue())
			Expect(attr.IntValue).NotTo(BeNil())
			Expect(*attr.IntValue).To(Equal(int64(9000)))
		})

		It("should expose default mtu as a device attribute", func(ctx SpecContext) {
			bridges := []ovsdpdkdrav1alpha1.BridgeSpec{{Name: "br0", Mtu: consts.DefaultMTU}}
			Expect(ds.UpdatePolicyDevices(ctx, bridges)).To(Succeed())
			attr, ok := ds.GetAllocatableDevices()["br0"].Attributes["ovsdpdk.k8snetworkplumbingwg.io/mtu"]
			Expect(ok).To(BeTrue())
			Expect(attr.IntValue).NotTo(BeNil())
			Expect(*attr.IntValue).To(Equal(int64(consts.DefaultMTU)))
		})
	})

	Describe("GetVhostUserConfig", func() {
		It("should return the configured spec after UpdateConfig", func(ctx SpecContext) {
			spec := &ovsdpdkdrav1alpha1.VhostUserSpec{
				ContainerRootPath: "/custom/container",
			}
			Expect(ds.UpdateConfig(ctx, &ovsdpdkdrav1alpha1.OvsDpdkConfigSpec{VhostUser: spec})).To(Succeed())
			cfg := ds.GetVhostUserConfig()
			Expect(cfg.ContainerRootPath).To(Equal("/custom/container"))
		})
	})

	Describe("UpdateConfig", func() {
		It("should return no error and leave config nil when spec is nil", func(ctx SpecContext) {
			Expect(ds.UpdateConfig(ctx, nil)).To(Succeed())
			Expect(ds.GetVhostUserConfig()).To(BeNil())
		})

		It("should return no error and leave config nil when VhostUser is nil", func(ctx SpecContext) {
			Expect(ds.UpdateConfig(ctx, &ovsdpdkdrav1alpha1.OvsDpdkConfigSpec{VhostUser: nil})).To(Succeed())
			Expect(ds.GetVhostUserConfig()).To(BeNil())
		})

		It("should clear a previously set config when spec is nil", func(ctx SpecContext) {
			spec := &ovsdpdkdrav1alpha1.VhostUserSpec{ContainerRootPath: "/custom/container"}
			Expect(ds.UpdateConfig(ctx, &ovsdpdkdrav1alpha1.OvsDpdkConfigSpec{VhostUser: spec})).To(Succeed())
			Expect(ds.GetVhostUserConfig()).NotTo(BeNil())

			Expect(ds.UpdateConfig(ctx, nil)).To(Succeed())
			Expect(ds.GetVhostUserConfig()).To(BeNil())
		})

		It("should clear a previously set config when VhostUser is nil", func(ctx SpecContext) {
			spec := &ovsdpdkdrav1alpha1.VhostUserSpec{ContainerRootPath: "/custom/container"}
			Expect(ds.UpdateConfig(ctx, &ovsdpdkdrav1alpha1.OvsDpdkConfigSpec{VhostUser: spec})).To(Succeed())
			Expect(ds.GetVhostUserConfig()).NotTo(BeNil())

			Expect(ds.UpdateConfig(ctx, &ovsdpdkdrav1alpha1.OvsDpdkConfigSpec{VhostUser: nil})).To(Succeed())
			Expect(ds.GetVhostUserConfig()).To(BeNil())
		})
	})
})

var _ = Describe("DeviceState prepare/unprepare", func() {
	Describe("PrepareResourceClaim", func() {
		It("should return an error when the claim has no allocation", func(ctx SpecContext) {
			ds, _, _, _ := newDeviceStateWithMocks(ctx, nil)
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", UID: "uid-1"},
				Status:     resourceapi.ResourceClaimStatus{},
			}
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("no allocation")))
		})

		It("should return an error when the claim has no ReservedFor entry", func(ctx SpecContext) {
			ds, _, _, _ := newDeviceStateWithMocks(ctx, nil)
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", UID: "uid-2"},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{},
				},
			}
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("no ReservedFor")))
		})

		It("should return an error when the claim has multiple ReservedFor entries", func(ctx SpecContext) {
			ds, _, _, _ := newDeviceStateWithMocks(ctx, nil)
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", UID: "uid-3"},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{},
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{Resource: "pods", Name: "pod-a", UID: "pod-uid-a"},
						{Resource: "pods", Name: "pod-b", UID: "pod-uid-b"},
					},
				},
			}
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("multiple pods")))
		})

		It("should return an error when the allocation has no results", func(ctx SpecContext) {
			ds, mockFS, _, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Maybe()

			claim := makeClaim("uid-4", "pod-uid-4", "claim-4", "vhost0", "br0")
			claim.Status.Allocation.Devices.Results = nil
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("no allocation results for driver")))
		})

		It("should fall back to claim.Name when the pod-claim-name annotation is absent", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, &ovsdpdkdrav1alpha1.VhostUserSpec{
				ContainerRootPath: "/container",
			})
			podUID := k8stypes.UID("pod-uid-handwritten")

			expectedHostDir := filepath.Join(consts.HostRootPath, string(podUID)+"_"+"my-hand-written-claim"+"_"+"req-0")
			mockFS.EXPECT().CreateSocketDir(mock.Anything, expectedHostDir, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000005", podUID, "my-hand-written-claim", "vhost0", "br0")
			delete(claim.Annotations, resourceapi.PodResourceClaimAnnotation)
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].Mount.HostDir).To(Equal(expectedHostDir))
			Expect(pd[0].Mount.ContainerDir).To(Equal("/container/my-hand-written-claim/req-0"))
		})

		It("should use the pod-local claim name for host and container paths", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, &ovsdpdkdrav1alpha1.VhostUserSpec{
				ContainerRootPath: "/container",
			})
			podUID := k8stypes.UID("pod-uid-ok")
			podClaimName := "vhost1"

			expectedHostDir := filepath.Join(consts.HostRootPath, string(podUID)+"_"+podClaimName+"_"+"req-0")
			mockFS.EXPECT().CreateSocketDir(mock.Anything, expectedHostDir, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000000", podUID, "my-pod-vhost1-xz123", podClaimName, "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].Mount.HostDir).To(Equal(expectedHostDir))
			Expect(pd[0].Mount.ContainerDir).To(Equal("/container/" + podClaimName + "/req-0"))
		})

		It("should set Socket.HostPath to vhost.sock inside Mount.HostDir", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000001", "pod-uid-sp", "claim-sp", "vhost-sp", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].Socket.HostPath).To(Equal(filepath.Join(pd[0].Mount.HostDir, "vhost.sock")))
			Expect(pd[0].Socket.ContainerPath).To(Equal(filepath.Join(pd[0].Mount.ContainerDir, "vhost.sock")))
		})

		It("should set Mount.ContainerDir from ContainerRootPath and pod-local claim name", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, &ovsdpdkdrav1alpha1.VhostUserSpec{
				ContainerRootPath: "/container/root",
			})
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000002", "pod-uid-cm", "claim-cm-xz456", "vhost2", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].Mount.ContainerDir).To(Equal("/container/root/vhost2/req-0"))
		})

		It("should populate BridgeName from the allocation result device", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000003", "pod-uid-bn", "claim-bn", "vhost-bn", "br-dpdk0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].BridgeName).To(Equal("br-dpdk0"))
		})

		It("should populate Device with the correct CDI device ID", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			claimUID := k8stypes.UID("abcdef12-0000-0000-0000-000000000004")
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim(claimUID, "pod-uid-dev", "claim-dev", "vhost-dev", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].Device.CDIDeviceIDs).To(HaveLen(1))
			Expect(pd[0].Device.CDIDeviceIDs[0]).To(Equal(cdi.DeviceID(claimUID, "br0", "req-0")))
		})

		It("should write a CDI spec file on success", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			claimUID := k8stypes.UID("abcdef12-0000-0000-0000-000000000005")
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim(claimUID, "pod-uid-cdi", "claim-cdi", "vhost-cdi", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].Device.CDIDeviceIDs).To(HaveLen(1))
			Expect(pd[0].Device.CDIDeviceIDs[0]).To(ContainSubstring("abcdef12"))
		})

		It("should clean up the socket directory when CDI spec creation fails", func(ctx SpecContext) {
			// Use a read-only CDI root to force CreateClaimSpecFile to fail.
			ds, mockFS, mockOVS, cdiRoot := newDeviceStateWithMocks(ctx, nil)
			Expect(os.Chmod(cdiRoot, 0o555)).To(Succeed())

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			// Rollback calls DeletePort.
			mockOVS.EXPECT().DeletePort(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000006", "pod-uid-cleanup", "claim-cleanup-xz789", "vhost-cleanup", "br0")
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(HaveOccurred())
		})

		It("should prepare multiple resources for a single claim", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, &ovsdpdkdrav1alpha1.VhostUserSpec{
				ContainerRootPath: "/container",
			})
			claimUID := k8stypes.UID("abcdef12-0000-0000-0000-multi0000001")
			podUID := k8stypes.UID("pod-uid-multi")
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(2)
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(2)

			claim := makeClaim(claimUID, podUID, "claim-multi", "vhost-multi", "br0")
			// Add a second allocation result to the same claim.
			claim.Status.Allocation.Devices.Results = append(
				claim.Status.Allocation.Devices.Results,
				resourceapi.DeviceRequestAllocationResult{
					Request: "req-1",
					Driver:  consts.DriverName,
					Pool:    "pool-1",
					Device:  "br1",
				},
			)

			pds, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pds).To(HaveLen(2))

			// Each device should have its own request, bridge, paths, and CDI ID.
			Expect(pds[0].BridgeName).To(Equal("br0"))
			Expect(pds[1].BridgeName).To(Equal("br1"))

			Expect(pds[0].Device.Requests).To(Equal([]string{"req-0"}))
			Expect(pds[1].Device.Requests).To(Equal([]string{"req-1"}))

			Expect(pds[0].Device.CDIDeviceIDs).To(HaveLen(1))
			Expect(pds[1].Device.CDIDeviceIDs).To(HaveLen(1))
			Expect(pds[0].Device.CDIDeviceIDs[0]).To(Equal(cdi.DeviceID(claimUID, "br0", "req-0")))
			Expect(pds[1].Device.CDIDeviceIDs[0]).To(Equal(cdi.DeviceID(claimUID, "br1", "req-1")))

			// Paths must be distinct per request.
			Expect(pds[0].Mount.HostDir).To(Equal(filepath.Join(consts.HostRootPath, string(podUID)+"_vhost-multi_req-0")))
			Expect(pds[1].Mount.HostDir).To(Equal(filepath.Join(consts.HostRootPath, string(podUID)+"_vhost-multi_req-1")))
			Expect(pds[0].Mount.ContainerDir).To(Equal("/container/vhost-multi/req-0"))
			Expect(pds[1].Mount.ContainerDir).To(Equal("/container/vhost-multi/req-1"))

			// Socket paths derive from mount dirs.
			Expect(pds[0].Socket.HostPath).To(Equal(filepath.Join(pds[0].Mount.HostDir, "vhost.sock")))
			Expect(pds[1].Socket.HostPath).To(Equal(filepath.Join(pds[1].Mount.HostDir, "vhost.sock")))

			// Both share the same claim identity.
			Expect(pds[0].ClaimNamespacedName.UID).To(Equal(claimUID))
			Expect(pds[1].ClaimNamespacedName.UID).To(Equal(claimUID))
		})

		It("should forward the current VhostUserConfig permissions to CreateSocketDir", func(ctx SpecContext) {
			spec1 := &ovsdpdkdrav1alpha1.VhostUserSpec{
				User: ovsdpdkdrav1alpha1.NewUserGroupIDFromID(1000),
			}
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, spec1)
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(2)

			// Test default container root path is applied.
			spec1.ContainerRootPath = consts.DefaultContainerRootPath
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, spec1).Return(nil).Once()

			_, err := ds.PrepareResourceClaim(ctx, makeClaim("uid-perm-1", "pod-uid-p1", "claim-p1", "vhost-p1", "br0"))
			Expect(err).NotTo(HaveOccurred())

			spec2 := &ovsdpdkdrav1alpha1.VhostUserSpec{
				ContainerRootPath: "/container",
				User:              ovsdpdkdrav1alpha1.NewUserGroupIDFromID(2000),
				Group:             ovsdpdkdrav1alpha1.NewUserGroupIDFromID(2000),
			}
			Expect(ds.UpdateConfig(ctx, &ovsdpdkdrav1alpha1.OvsDpdkConfigSpec{VhostUser: spec2})).To(Succeed())
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, spec2).Return(nil).Once()

			_, err = ds.PrepareResourceClaim(ctx, makeClaim("uid-perm-2", "pod-uid-p2", "claim-p2", "vhost-p2", "br0"))
			Expect(err).NotTo(HaveOccurred())
		})

		It("should call CreatePort with the correct bridge, port name and socket path", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			claimUID := k8stypes.UID("abcdef12-0000-0000-0000-000000000020")
			podUID := k8stypes.UID("pod-uid-ovs")

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			portName := expectedPortName(claimUID, "req-0")
			mockOVS.EXPECT().CreatePort(mock.Anything, "br-dpdk0", portName, expectedSocketPath(podUID, "vhost-ovs", "req-0"), mock.Anything).Return(nil).Once()

			claim := makeClaim(claimUID, podUID, "claim-ovs", "vhost-ovs", "br-dpdk0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].OVSPortName).To(Equal(portName))
		})

		It("should pass claim and pod metadata as external IDs to CreatePort", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			claimUID := k8stypes.UID("abcdef12-0000-0000-0000-000000000060")

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything,
				mock.MatchedBy(func(p *ovs.OvsPortParams) bool {
					return p.ExternalIDs["claim-uid"] == string(claimUID) &&
						p.ExternalIDs["claim-name"] == "claim-ext" &&
						p.ExternalIDs["namespace"] == "default" &&
						p.ExternalIDs["pod-name"] == "test-pod"
				}),
			).Return(nil).Once()

			claim := makeClaim(claimUID, "pod-uid-ext", "claim-ext", "vhost-ext", "br0")
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should pass the VLAN of the referenced port config to CreatePort params", func(ctx SpecContext) {
			ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{
				Vlan: ptr.To(int32(500)),
			})

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000000", "pod-uid-vlan",
				"claim", "vhost", "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("tenant-port")},
			)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, "br0", mock.Anything, mock.Anything,
				mock.MatchedBy(func(p *ovs.OvsPortParams) bool {
					return p.Vlan != nil && *p.Vlan == 500 &&
						p.ExternalIDs[ovs.ExternalIDPortConfig] == "default/tenant-port"
				}),
			).Return(nil).Once()
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should pass bridge MTU to CreatePort params", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			Expect(ds.UpdatePolicyDevices(ctx, []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br0", Mtu: 9000},
			})).To(Succeed())

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, "br0", mock.Anything, mock.Anything,
				mock.MatchedBy(func(p *ovs.OvsPortParams) bool {
					return p.Mtu == 9000
				}),
			).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000050", "pod-uid-mtu-ovs", "claim-mtu-ovs", "vhost-mtu-ovs", "br0")
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should pass the rate limits of the referenced port config to CreatePort", func(ctx SpecContext) {
			ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{
				RateLimiting: &ovsdpdkdrav1alpha1.OvsDpdkRateLimiting{
					Ingress: &ovsdpdkdrav1alpha1.OvsDpdkIngressPolicing{
						MaxRateKbps: 1000,
						BurstKb:     ptr.To(uint32(256)),
					},
					Egress: &ovsdpdkdrav1alpha1.OvsDpdkEgressPolicing{
						MaxRateKbps: 2000,
						BurstKb:     512,
					},
				},
			})

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything,
				mock.MatchedBy(func(p *ovs.OvsPortParams) bool {
					return p.IngressRate == 1000 && p.IngressBurst == 256 &&
						p.EgressRate == 2000 && p.EgressBurst == 512
				}),
			).Return(nil).Once()

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000061", "pod-uid-qos",
				"claim-qos", "vhost-qos", "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("tenant-port")},
			)
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should fail to prepare when the referenced port config does not exist", func(ctx SpecContext) {
			ds, mockFS, _, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)

			mockPC.EXPECT().AddNodeFinalizer(mock.Anything, "default", "missing").Return(nil).Once()
			mockPC.EXPECT().GetPortConfig(mock.Anything, "default", "missing").Return(nil, notFound("missing")).Once()
			// The reservation is undone, so the object is not held back.
			mockPC.EXPECT().RemoveNodeFinalizer(mock.Anything, "default", "missing").Return(nil).Once()
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000062", "pod-uid-missing",
				"claim-missing", "vhost-missing", "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("missing")},
			)
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("get OvsDpdkPortConfig default/missing")))
			Expect(ds.PortConfigInUse(dratypes.PortConfigRef{Namespace: "default", Name: "missing"})).To(BeFalse())
		})

		It("should fail to prepare when the referenced port config is being deleted", func(ctx SpecContext) {
			ds, mockFS, _, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)

			terminating := makePortConfig("going-away", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{})
			terminating.DeletionTimestamp = ptr.To(metav1.Now())

			mockPC.EXPECT().AddNodeFinalizer(mock.Anything, "default", "going-away").Return(nil).Once()
			mockPC.EXPECT().GetPortConfig(mock.Anything, "default", "going-away").Return(terminating, nil).Once()
			mockPC.EXPECT().RemoveNodeFinalizer(mock.Anything, "default", "going-away").Return(nil).Once()
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000063", "pod-uid-term",
				"claim-term", "vhost-term", "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("going-away")},
			)
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("is being deleted")))
		})

		It("should release the port config when CreatePort fails", func(ctx SpecContext) {
			ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)

			mockPC.EXPECT().AddNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()
			mockPC.EXPECT().GetPortConfig(mock.Anything, "default", "tenant-port").
				Return(makePortConfig("tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{}), nil).Once()
			mockPC.EXPECT().RemoveNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(fmt.Errorf("OVSDB transaction failed")).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000064", "pod-uid-cpfail",
				"claim-cpfail", "vhost-cpfail", "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("tenant-port")},
			)
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("create OVS port")))
			Expect(ds.PortConfigInUse(dratypes.PortConfigRef{Namespace: "default", Name: "tenant-port"})).To(BeFalse())
		})

		It("should return an error when vhost config has been cleared", func(ctx SpecContext) {
			ds, _, _, _ := newDeviceStateWithMocks(ctx, nil)
			Expect(ds.UpdateConfig(ctx, nil)).To(Succeed())

			claim := makeClaim("abcdef12-0000-0000-0000-000000000070", "pod-uid-nocfg", "claim-nocfg", "vhost-nocfg", "br0")
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("missing VhostUser configuration")))
		})

		It("should roll back the socket directory when CreatePort fails", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(fmt.Errorf("OVSDB transaction failed")).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000021", "pod-uid-ovs-fail", "claim-ovs-fail", "vhost-ovs-fail", "br0")
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("create OVS port")))
		})
	})

	Describe("Port config reconciliation", func() {
		tenantRef := dratypes.PortConfigRef{Namespace: "default", Name: "tenant-port"}

		// expectReconciled reconciles the ports of default/tenant-port and
		// checks how many of them were updated.
		expectReconciled := func(ctx SpecContext, ds *devicestate.DeviceState, wantUpdated int) {
			GinkgoHelper()
			updated, err := ds.ReconcilePorts(ctx, tenantRef)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated).To(Equal(wantUpdated))
		}

		// limitedSpec is a port config with rate limits in both directions.
		limitedSpec := func() ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec {
			return ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{
				RateLimiting: &ovsdpdkdrav1alpha1.OvsDpdkRateLimiting{
					Ingress: &ovsdpdkdrav1alpha1.OvsDpdkIngressPolicing{
						MaxRateKbps: 8000,
						BurstKb:     ptr.To(uint32(800)),
					},
					Egress: &ovsdpdkdrav1alpha1.OvsDpdkEgressPolicing{
						MaxRateKbps: 4000,
						BurstKb:     400,
					},
				},
			}
		}

		// existingPort is an OVS port created from default/tenant-port.
		existingPort := func(current ovs.PortRateLimits, vlan *int) ovs.PortInfo {
			return ovs.PortInfo{
				BridgeName:  "br0",
				PortName:    "port0",
				ExternalIDs: map[string]string{ovs.ExternalIDPortConfig: "default/tenant-port"},
				Vlan:        vlan,
				Current:     current,
			}
		}

		It("should apply the rate limits of the port config at prepare time", func(ctx SpecContext) {
			ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", limitedSpec())

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, "br0", mock.Anything, mock.Anything,
				mock.MatchedBy(func(p *ovs.OvsPortParams) bool {
					return p.IngressRate == 8000 && p.IngressBurst == 800 &&
						p.EgressRate == 4000 && p.EgressBurst == 400 &&
						p.ExternalIDs[ovs.ExternalIDPortConfig] == "default/tenant-port"
				}),
			).Return(nil).Once()

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000080", "pod-uid-rl",
				"claim-rl", "vhost-rl", "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("tenant-port")},
			)
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should update the rate limits of a port in place when the port config changes", func(ctx SpecContext) {
			ds, _, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", limitedSpec())

			mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "default/tenant-port").
				Return([]ovs.PortInfo{existingPort(ovs.PortRateLimits{
					IngressRateKbps: 1000, IngressBurstKb: 100,
					EgressRateKbps: 2000, EgressBurstKb: 200,
				}, nil)}, nil).Once()
			mockOVS.EXPECT().SetPortRateLimits(mock.Anything, "port0", ovs.PortRateLimits{
				IngressRateKbps: 8000, IngressBurstKb: 800,
				EgressRateKbps: 4000, EgressBurstKb: 400,
			}).Return(nil).Once()

			expectReconciled(ctx, ds, 1)
		})

		It("should lift the limits of a port when rate limiting is removed from its port config", func(ctx SpecContext) {
			ds, _, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{})

			mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "default/tenant-port").
				Return([]ovs.PortInfo{existingPort(ovs.PortRateLimits{
					IngressRateKbps: 8000, IngressBurstKb: 800,
					EgressRateKbps: 4000, EgressBurstKb: 400,
				}, nil)}, nil).Once()
			mockOVS.EXPECT().SetPortRateLimits(mock.Anything, "port0", ovs.PortRateLimits{}).Return(nil).Once()

			expectReconciled(ctx, ds, 1)
		})

		It("should apply an edited port config to the ports already created from it", func(ctx SpecContext) {
			ds, _, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{
				Vlan: ptr.To(int32(200)),
				RateLimiting: &ovsdpdkdrav1alpha1.OvsDpdkRateLimiting{
					Ingress: &ovsdpdkdrav1alpha1.OvsDpdkIngressPolicing{MaxRateKbps: 5000},
				},
			})

			mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "default/tenant-port").
				Return([]ovs.PortInfo{existingPort(ovs.PortRateLimits{IngressRateKbps: 1000}, ptr.To(100))}, nil).Once()
			mockOVS.EXPECT().SetPortRateLimits(mock.Anything, "port0", ovs.PortRateLimits{IngressRateKbps: 5000}).Return(nil).Once()
			mockOVS.EXPECT().SetPortVlan(mock.Anything, "port0", mock.MatchedBy(func(vlan *int) bool {
				return vlan != nil && *vlan == 200
			})).Return(nil).Once()

			expectReconciled(ctx, ds, 1)
		})

		It("should untag a port when the VLAN is removed from its port config", func(ctx SpecContext) {
			ds, _, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{})

			mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "default/tenant-port").
				Return([]ovs.PortInfo{existingPort(ovs.PortRateLimits{}, ptr.To(100))}, nil).Once()
			mockOVS.EXPECT().SetPortVlan(mock.Anything, "port0", (*int)(nil)).Return(nil).Once()

			expectReconciled(ctx, ds, 1)
		})

		It("should ignore a port that disappears during reconciliation", func(ctx SpecContext) {
			ds, _, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", limitedSpec())

			mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "default/tenant-port").
				Return([]ovs.PortInfo{existingPort(ovs.PortRateLimits{}, nil)}, nil).Once()
			mockOVS.EXPECT().SetPortRateLimits(mock.Anything, "port0", mock.Anything).Return(ovs.ErrPortNotFound).Once()

			expectReconciled(ctx, ds, 0)
		})

		It("should leave a port untouched when its port config is gone", func(ctx SpecContext) {
			ds, _, _, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			mockPC.EXPECT().GetPortConfig(mock.Anything, "default", "tenant-port").Return(nil, notFound("tenant-port")).Once()

			// The ports are neither listed nor updated.
			updated, err := ds.ReconcilePorts(ctx, tenantRef)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated).To(BeZero())
		})

		It("should report a failure to list the ports of the port config", func(ctx SpecContext) {
			ds, _, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", limitedSpec())

			mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "default/tenant-port").
				Return(nil, errors.New("ovsdb down")).Once()

			_, err := ds.ReconcilePorts(ctx, tenantRef)
			Expect(err).To(MatchError(ContainSubstring("list ports of OvsDpdkPortConfig default/tenant-port")))
		})

		It("should not touch a port that already matches its port config", func(ctx SpecContext) {
			ds, _, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			expectPortConfig(mockPC, "tenant-port", limitedSpec())

			mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "default/tenant-port").
				Return([]ovs.PortInfo{existingPort(ovs.PortRateLimits{
					IngressRateKbps: 8000, IngressBurstKb: 800,
					EgressRateKbps: 4000, EgressBurstKb: 400,
				}, nil)}, nil).Once()

			expectReconciled(ctx, ds, 0)
		})
	})

	Describe("Port config protection", func() {
		ref := dratypes.PortConfigRef{Namespace: "default", Name: "tenant-port"}

		// prepareWithPortConfig prepares a claim that references
		// default/tenant-port and returns its prepared devices.
		prepareWithPortConfig := func(ctx SpecContext, ds *devicestate.DeviceState, mockFS *socketfsmocks.MockSocketFS,
			mockOVS *ovsmocks.MockClient, claimUID k8stypes.UID, suffix string) []*dratypes.PreparedDevice {
			GinkgoHelper()
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaimWithConfig(claimUID, k8stypes.UID("pod-uid-"+suffix),
				"claim-"+suffix, "vhost-"+suffix, "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("tenant-port")},
			)
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			return pd
		}

		It("should protect a port config while a port uses it, and release it afterwards", func(ctx SpecContext) {
			ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			mockPC.EXPECT().GetPortConfig(mock.Anything, "default", "tenant-port").
				Return(makePortConfig("tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{}), nil).Once()
			mockPC.EXPECT().AddNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()

			pd := prepareWithPortConfig(ctx, ds, mockFS, mockOVS, "abcdef12-0000-0000-0000-000000000090", "prot1")
			Expect(pd[0].PortConfigRef).To(Equal(&ref))
			Expect(ds.PortConfigInUse(ref)).To(BeTrue())

			mockOVS.EXPECT().DeletePort(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()
			mockPC.EXPECT().RemoveNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()

			Expect(ds.UnprepareResourceClaim(ctx, pd)).To(Succeed())
			Expect(ds.PortConfigInUse(ref)).To(BeFalse())
		})

		It("should hold the finalizer until the last port using the config is unprepared", func(ctx SpecContext) {
			ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			mockPC.EXPECT().GetPortConfig(mock.Anything, "default", "tenant-port").
				Return(makePortConfig("tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{}), nil).Twice()
			// Added once, for the first port only.
			mockPC.EXPECT().AddNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()

			first := prepareWithPortConfig(ctx, ds, mockFS, mockOVS, "abcdef12-0000-0000-0000-000000000091", "prot2")
			second := prepareWithPortConfig(ctx, ds, mockFS, mockOVS, "bbcdef12-0000-0000-0000-000000000092", "prot3")

			mockOVS.EXPECT().DeletePort(mock.Anything, mock.Anything, mock.Anything).Return(nil).Twice()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Twice()

			Expect(ds.UnprepareResourceClaim(ctx, first)).To(Succeed())
			Expect(ds.PortConfigInUse(ref)).To(BeTrue())

			// Only the last unprepare releases the object.
			mockPC.EXPECT().RemoveNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()
			Expect(ds.UnprepareResourceClaim(ctx, second)).To(Succeed())
			Expect(ds.PortConfigInUse(ref)).To(BeFalse())
		})

		It("should restore the usage of the port configs of checkpointed devices", func(ctx SpecContext) {
			ds, _, _, _, _ := newDeviceStateWithPortConfigs(ctx, nil)

			ds.RestorePortConfigUsage(ctx, []*dratypes.PreparedDevice{
				{OVSPortName: "port0", PortConfigRef: &ref},
				{OVSPortName: "port1"},
			})
			Expect(ds.PortConfigInUse(ref)).To(BeTrue())
		})

		Describe("SyncPortConfigFinalizer", func() {
			const finalizer = "ovsdpdk.k8snetworkplumbingwg.io/node-worker-0"

			cached := func(finalizers ...string) *ovsdpdkdrav1alpha1.OvsDpdkPortConfig {
				cfg := makePortConfig("tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{})
				cfg.Finalizers = finalizers
				return cfg
			}

			It("should add the finalizer when the port config is in use on this node", func(ctx SpecContext) {
				ds, _, _, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
				ds.RestorePortConfigUsage(ctx, []*dratypes.PreparedDevice{{OVSPortName: "port0", PortConfigRef: &ref}})
				mockPC.EXPECT().Finalizer().Return(finalizer)

				mockPC.EXPECT().AddNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()
				Expect(ds.SyncPortConfigFinalizer(ctx, cached())).To(Succeed())
			})

			It("should not call the API when an in-use port config already has the finalizer", func(ctx SpecContext) {
				ds, _, _, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
				ds.RestorePortConfigUsage(ctx, []*dratypes.PreparedDevice{{OVSPortName: "port0", PortConfigRef: &ref}})
				mockPC.EXPECT().Finalizer().Return(finalizer)

				Expect(ds.SyncPortConfigFinalizer(ctx, cached(finalizer))).To(Succeed())
			})

			It("should remove the finalizer when the port config is unused on this node", func(ctx SpecContext) {
				ds, _, _, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
				mockPC.EXPECT().Finalizer().Return(finalizer)

				mockPC.EXPECT().RemoveNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()
				Expect(ds.SyncPortConfigFinalizer(ctx, cached("example.com/other", finalizer))).To(Succeed())
			})

			It("should not call the API for an unused port config without the finalizer", func(ctx SpecContext) {
				ds, _, _, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
				mockPC.EXPECT().Finalizer().Return(finalizer)

				Expect(ds.SyncPortConfigFinalizer(ctx, cached("example.com/other"))).To(Succeed())
			})
		})

		Describe("finalizer release failures", func() {
			It("should ask for a retry when the finalizer cannot be released at unprepare", func(ctx SpecContext) {
				ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
				var retried []dratypes.PortConfigRef
				ds.SetPortConfigRetryHandler(func(r dratypes.PortConfigRef) { retried = append(retried, r) })

				mockPC.EXPECT().GetPortConfig(mock.Anything, "default", "tenant-port").
					Return(makePortConfig("tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{}), nil).Once()
				mockPC.EXPECT().AddNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()
				pd := prepareWithPortConfig(ctx, ds, mockFS, mockOVS, "abcdef12-0000-0000-0000-000000000093", "retry1")

				mockOVS.EXPECT().DeletePort(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
				mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()
				mockPC.EXPECT().RemoveNodeFinalizer(mock.Anything, "default", "tenant-port").
					Return(errors.New("api down")).Once()

				// The port is gone, so the unprepare itself succeeds.
				Expect(ds.UnprepareResourceClaim(ctx, pd)).To(Succeed())
				Expect(ds.PortConfigInUse(ref)).To(BeFalse())
				Expect(retried).To(ConsistOf(ref))
			})

			It("should not ask for a retry when the finalizer is released", func(ctx SpecContext) {
				ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
				retried := 0
				ds.SetPortConfigRetryHandler(func(dratypes.PortConfigRef) { retried++ })
				expectPortConfig(mockPC, "tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{})

				pd := prepareWithPortConfig(ctx, ds, mockFS, mockOVS, "abcdef12-0000-0000-0000-000000000094", "retry2")
				mockOVS.EXPECT().DeletePort(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
				mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

				Expect(ds.UnprepareResourceClaim(ctx, pd)).To(Succeed())
				Expect(retried).To(BeZero())
			})
		})

		It("should apply an edit made while a port is being prepared", func(ctx SpecContext) {
			ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			mockPC.EXPECT().AddNodeFinalizer(mock.Anything, "default", "tenant-port").Return(nil).Once()

			v1 := makePortConfig("tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{Vlan: ptr.To(int32(100))})
			v2 := makePortConfig("tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{Vlan: ptr.To(int32(200))})

			// ovsPorts is the OVS state: the ports created so far, with their
			// current VLAN.
			var mu sync.Mutex
			var ovsPorts []ovs.PortInfo
			portVlan := func() *int {
				mu.Lock()
				defer mu.Unlock()
				if len(ovsPorts) != 1 {
					return nil
				}
				return ovsPorts[0].Vlan
			}

			reconciled := make(chan error, 1)
			reads := 0
			mockPC.EXPECT().GetPortConfig(mock.Anything, "default", "tenant-port").RunAndReturn(
				func(context.Context, string, string) (*ovsdpdkdrav1alpha1.OvsDpdkPortConfig, error) {
					mu.Lock()
					reads++
					first := reads == 1
					mu.Unlock()
					if !first {
						return v2, nil
					}
					// The prepare reads v1, then the administrator edits
					// the object to v2 and its reconciliation starts.
					// It must not complete before the port exists, or it
					// would miss it and leave it with v1.
					go func() {
						_, err := ds.ReconcilePorts(ctx, ref)
						reconciled <- err
					}()
					Consistently(reconciled, "100ms").ShouldNot(Receive())
					return v1, nil
				})

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, "br0", mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, bridge, port, _ string, params *ovs.OvsPortParams) error {
					mu.Lock()
					defer mu.Unlock()
					ovsPorts = append(ovsPorts, ovs.PortInfo{BridgeName: bridge, PortName: port, Vlan: params.Vlan,
						ExternalIDs: params.ExternalIDs})
					return nil
				}).Once()
			mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "default/tenant-port").RunAndReturn(
				func(context.Context, string, string) ([]ovs.PortInfo, error) {
					mu.Lock()
					defer mu.Unlock()
					return slices.Clone(ovsPorts), nil
				}).Once()
			mockOVS.EXPECT().SetPortVlan(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, _ string, vlan *int) error {
					mu.Lock()
					defer mu.Unlock()
					ovsPorts[0].Vlan = vlan
					return nil
				}).Maybe()

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000095", "pod-uid-race",
				"claim-race", "vhost-race", "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("tenant-port")},
			)
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			Eventually(reconciled).Should(Receive(BeNil()))
			Expect(portVlan()).To(Equal(ptr.To(200)))
		})
	})

	Describe("UnprepareResourceClaim", func() {
		It("should remove the socket directory and CDI spec on success", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().DeletePort(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000010", "pod-uid-up", "claim-up", "vhost-up", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			Expect(ds.UnprepareResourceClaim(ctx, pd)).To(Succeed())
		})

		It("should return an error when the socket directory removal fails", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().DeletePort(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(fmt.Errorf("remove socket directory: permission denied")).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000011", "pod-uid-fail", "claim-fail", "vhost-fail", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			err = ds.UnprepareResourceClaim(ctx, pd)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("remove socket directory")))
		})

		It("should call DeletePort with the correct bridge and port name", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			claimUID := k8stypes.UID("abcdef12-0000-0000-0000-000000000040")
			portName := expectedPortName(claimUID, "req-0")

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, "br-dpdk0", portName, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().DeletePort(mock.Anything, "br-dpdk0", portName).Return(nil).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

			claim := makeClaim(claimUID, "pod-uid-del", "claim-del", "vhost-del", "br-dpdk0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			Expect(ds.UnprepareResourceClaim(ctx, pd)).To(Succeed())
		})

		It("should tolerate ErrPortNotFound during unprepare", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().DeletePort(mock.Anything, mock.Anything, mock.Anything).Return(ovs.ErrPortNotFound).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000041", "pod-uid-gone", "claim-gone", "vhost-gone", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			Expect(ds.UnprepareResourceClaim(ctx, pd)).To(Succeed())
		})

		It("should return an error when DeletePort fails with a non-ErrPortNotFound error", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)

			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().DeletePort(mock.Anything, mock.Anything, mock.Anything).Return(fmt.Errorf("OVSDB connection lost")).Once()
			mockFS.EXPECT().RemoveSocketDir(mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000042", "pod-uid-delfail", "claim-delfail", "vhost-delfail", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			err = ds.UnprepareResourceClaim(ctx, pd)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("OVSDB connection lost")))
		})
	})

	Describe("PrepareResourceClaim Device.Metadata", func() {
		It("should always populate Device.Metadata with vhost-user-path", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000030", "pod-uid-meta", "claim-meta", "vhost-meta", "br-dpdk0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			meta := pd[0].Device.Metadata
			Expect(meta).NotTo(BeNil())

			socketAttr, ok := meta.Attributes["vhost-user-path"]
			Expect(ok).To(BeTrue())
			Expect(socketAttr.StringValue).NotTo(BeNil())
			Expect(*socketAttr.StringValue).To(Equal(pd[0].Socket.ContainerPath))
			Expect(*socketAttr.StringValue).To(HavePrefix(consts.DefaultContainerRootPath))
		})

		It("should include mtu in Device.Metadata when the bridge has Mtu set", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			Expect(ds.UpdatePolicyDevices(ctx, []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br0", Mtu: 9000},
			})).To(Succeed())
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000031", "pod-uid-mtu1", "claim-mtu1", "vhost-mtu1", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			mtuAttr, ok := pd[0].Device.Metadata.Attributes["mtu"]
			Expect(ok).To(BeTrue())
			Expect(mtuAttr.IntValue).NotTo(BeNil())
			Expect(*mtuAttr.IntValue).To(Equal(int64(9000)))
		})

		It("should include default mtu in Device.Metadata when the bridge uses default Mtu", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			Expect(ds.UpdatePolicyDevices(ctx, []ovsdpdkdrav1alpha1.BridgeSpec{
				{Name: "br0", Mtu: consts.DefaultMTU},
			})).To(Succeed())
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000032", "pod-uid-mtu2", "claim-mtu2", "vhost-mtu2", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			mtuAttr, ok := pd[0].Device.Metadata.Attributes["mtu"]
			Expect(ok).To(BeTrue())
			Expect(mtuAttr.IntValue).NotTo(BeNil())
			Expect(*mtuAttr.IntValue).To(Equal(int64(consts.DefaultMTU)))
		})
	})
})

var _ = Describe("DeviceState port config", func() {
	Describe("PrepareResourceClaim with a port config reference", func() {
		It("should leave PortConfig unset when no opaque config is present", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000040", "pod-uid-pc0", "claim-pc0", "vhost-pc0", "br0")
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].PortConfigRef).To(BeNil())
			Expect(pd[0].PortConfig).To(BeNil())
		})

		It("should store the resolved port config and its reference", func(ctx SpecContext) {
			ds, mockFS, mockOVS, mockPC, _ := newDeviceStateWithPortConfigs(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			expectPortConfig(mockPC, "tenant-port", ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec{
				Vlan: ptr.To(int32(100)),
			})

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000041", "pod-uid-pc1",
				"claim-pc1", "vhost-pc1", "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("tenant-port")},
			)
			pd, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(pd[0].PortConfigRef).To(Equal(&dratypes.PortConfigRef{Namespace: "default", Name: "tenant-port"}))
			Expect(pd[0].PortConfig).NotTo(BeNil())
			Expect(pd[0].PortConfig.Vlan).To(Equal(ptr.To(int32(100))))
		})

		It("should return an error when the opaque config has an invalid kind", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

			entry := makePortConfigRefEntry("tenant-port")
			entry.Opaque.Parameters.Raw = []byte(`{"apiVersion":"` + ovsportv1alpha1.APIVersion + `","kind":"WrongKind","name":"tenant-port"}`)

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000042", "pod-uid-pc2",
				"claim-pc2", "vhost-pc2", "br0",
				[]resourceapi.DeviceAllocationConfiguration{entry},
			)
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("unexpected kind")))
		})

		It("should return an error when the reference names no port config", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

			claim := makeClaimWithConfig(
				"abcdef12-0000-0000-0000-000000000044", "pod-uid-pc4",
				"claim-pc4", "vhost-pc4", "br0",
				[]resourceapi.DeviceAllocationConfiguration{makePortConfigRefEntry("")},
			)
			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).To(MatchError(ContainSubstring("name is required")))
		})

		It("should produce distinct status entries for two requests sharing the same device but with different ShareIDs", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(2)
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(2)

			claimUID := k8stypes.UID("abcdef12-0000-0000-0000-000000000051")
			claim := makeClaim(claimUID, "pod-uid-share", "claim-share", "vhost-share", "br0")
			// Replace the single result with two results for the same bridge,
			// each distinguished by a different ShareID, as the allocator
			// produces when consumable capacity is in use.
			shareA := k8stypes.UID("share-a")
			shareB := k8stypes.UID("share-b")
			claim.Status.Allocation.Devices.Results = []resourceapi.DeviceRequestAllocationResult{
				{Request: "req-0", Driver: consts.DriverName, Pool: "pool-0", Device: "br0", ShareID: &shareA},
				{Request: "req-1", Driver: consts.DriverName, Pool: "pool-0", Device: "br0", ShareID: &shareB},
			}

			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			// Both shares must appear as separate entries; the second must not
			// overwrite the first.
			Expect(claim.Status.Devices).To(HaveLen(2),
				"expected two distinct status entries for two different ShareIDs")
		})

		It("should not duplicate a device-status entry when the claim already carries a stale entry for our driver", func(ctx SpecContext) {
			ds, mockFS, mockOVS, _ := newDeviceStateWithMocks(ctx, nil)
			mockFS.EXPECT().CreateSocketDir(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			mockOVS.EXPECT().CreatePort(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

			claim := makeClaim("abcdef12-0000-0000-0000-000000000050", "pod-uid-dup", "claim-dup", "vhost-dup", "br0")
			// Seed a stale entry for our driver, as would be present after a
			// driver restart where the claim was already prepared.
			claim.Status.Devices = []resourceapi.AllocatedDeviceStatus{
				{
					Driver: consts.DriverName,
					Pool:   "pool-0",
					Device: "br0",
				},
			}

			_, err := ds.PrepareResourceClaim(ctx, claim)
			Expect(err).NotTo(HaveOccurred())

			// The stale entry must be replaced in place, not appended to.
			ownEntries := 0
			for _, d := range claim.Status.Devices {
				if d.Driver == consts.DriverName && d.Device == "br0" {
					ownEntries++
				}
			}
			Expect(ownEntries).To(Equal(1), "expected exactly one status entry for our driver's device, got %d", ownEntries)
		})
	})
})

// newDeviceStateWithPortConfigs creates a DeviceState with a real CDI temp
// directory and mock SocketFS, OVS and port config clients. The CDI temp dir
// is cleaned up via DeferCleanup.
func newDeviceStateWithPortConfigs(ctx SpecContext, vhostUser *ovsdpdkdrav1alpha1.VhostUserSpec) (*devicestate.DeviceState, *socketfsmocks.MockSocketFS, *ovsmocks.MockClient, *devicestatemocks.MockPortConfigClient, string) {
	GinkgoHelper()

	if vhostUser == nil {
		vhostUser = &ovsdpdkdrav1alpha1.VhostUserSpec{}
	}

	cdiRoot, err := os.MkdirTemp("", "cdi-root-*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(os.RemoveAll, cdiRoot)

	mockFS := socketfsmocks.NewMockSocketFS(GinkgoT())
	mockOVS := ovsmocks.NewMockClient(GinkgoT())
	mockPC := devicestatemocks.NewMockPortConfigClient(GinkgoT())
	cdi, err := cdi.New(cdiRoot)
	Expect(err).NotTo(HaveOccurred())
	ds := devicestate.New(cdi, mockFS, mockOVS, mockPC)
	Expect(ds.UpdateConfig(ctx, &ovsdpdkdrav1alpha1.OvsDpdkConfigSpec{VhostUser: vhostUser})).NotTo(HaveOccurred())
	return ds, mockFS, mockOVS, mockPC, cdiRoot
}

// newDeviceStateWithMocks is newDeviceStateWithPortConfigs for the tests that
// do not reference a port config.
func newDeviceStateWithMocks(ctx SpecContext, vhostUser *ovsdpdkdrav1alpha1.VhostUserSpec) (*devicestate.DeviceState, *socketfsmocks.MockSocketFS, *ovsmocks.MockClient, string) {
	GinkgoHelper()
	ds, mockFS, mockOVS, _, cdiRoot := newDeviceStateWithPortConfigs(ctx, vhostUser)
	return ds, mockFS, mockOVS, cdiRoot
}

// makePortConfig builds an OvsDpdkPortConfig as the port config client would
// return it.
func makePortConfig(name string, spec ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec) *ovsdpdkdrav1alpha1.OvsDpdkPortConfig {
	return &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       spec,
	}
}

// expectPortConfig lets the mock client resolve name in the default namespace
// and accept the finalizer calls that bracket the life of a port.
func expectPortConfig(mockPC *devicestatemocks.MockPortConfigClient, name string, spec ovsdpdkdrav1alpha1.OvsDpdkPortConfigSpec) {
	mockPC.EXPECT().GetPortConfig(mock.Anything, "default", name).Return(makePortConfig(name, spec), nil).Maybe()
	mockPC.EXPECT().AddNodeFinalizer(mock.Anything, "default", name).Return(nil).Maybe()
	mockPC.EXPECT().RemoveNodeFinalizer(mock.Anything, "default", name).Return(nil).Maybe()
}

// notFound returns the error the port config client reports for a port config
// that does not exist.
func notFound(name string) error {
	return apierrors.NewNotFound(schema.GroupResource{
		Group:    consts.GroupName,
		Resource: "ovsdpdkportconfigs",
	}, name)
}

// makeClaim builds a minimal ResourceClaim that satisfies PrepareResourceClaim.
// claimName is the auto-generated ResourceClaim name; podClaimName is the
// pod-local claim name stored in the standard annotation.
func makeClaim(claimUID, podUID k8stypes.UID, claimName, podClaimName, bridgeName string) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      claimName,
			Namespace: "default",
			UID:       claimUID,
			Annotations: map[string]string{
				resourceapi.PodResourceClaimAnnotation: podClaimName,
			},
		},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{
							Request: "req-0",
							Driver:  consts.DriverName,
							Pool:    "pool-0",
							Device:  bridgeName,
						},
					},
				},
			},
			ReservedFor: []resourceapi.ResourceClaimConsumerReference{
				{Resource: "pods", Name: "test-pod", UID: podUID},
			},
		},
	}
}

func makeClaimWithConfig(claimUID, podUID k8stypes.UID, claimName, podClaimName, bridgeName string,
	configs []resourceapi.DeviceAllocationConfiguration) *resourceapi.ResourceClaim {

	claim := makeClaim(claimUID, podUID, claimName, podClaimName, bridgeName)
	claim.Status.Allocation.Devices.Config = configs
	return claim
}

// makePortConfigRefEntry builds the opaque claim config that points at a
// named OvsDpdkPortConfig.
func makePortConfigRefEntry(name string) resourceapi.DeviceAllocationConfiguration {
	ref := ovsportv1alpha1.OvsPortConfigReference{Name: name}
	ref.APIVersion = ovsportv1alpha1.APIVersion
	ref.Kind = ovsportv1alpha1.KindOvsPortConfigReference
	raw, err := json.Marshal(ref)
	Expect(err).NotTo(HaveOccurred())
	return resourceapi.DeviceAllocationConfiguration{
		Source: resourceapi.AllocationConfigSourceClaim,
		DeviceConfiguration: resourceapi.DeviceConfiguration{
			Opaque: &resourceapi.OpaqueDeviceConfiguration{
				Driver:     consts.DriverName,
				Parameters: runtime.RawExtension{Raw: raw},
			},
		},
	}
}

// expectedPortName mirrors the production ovsPortName logic:
// first 8 hex chars of the UID (dashes stripped) + "-" + request.
func expectedPortName(claimUID k8stypes.UID, request string) string {
	uid := strings.ReplaceAll(string(claimUID), "-", "")
	return uid[:8] + "-" + request
}

// expectedSocketPath returns the host-side vhost socket path for a given
// pod UID, pod-local claim name and request.
func expectedSocketPath(podUID k8stypes.UID, podClaimName, request string) string {
	return filepath.Join(consts.HostRootPath, string(podUID)+"_"+podClaimName+"_"+request, consts.VhostSocketFilename)
}
