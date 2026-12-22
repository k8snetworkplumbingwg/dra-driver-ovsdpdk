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

package controllers_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ovsdpdkdrav1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkdra/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/controllers"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/devicestate"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/ovs"
	ovsmocks "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/ovs/mocks"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/portconfig"
	dratypes "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/types"
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "controllers")
}

var _ = Describe("OvsDpdkPortConfigReconciler", func() {
	const (
		namespace = "tenant"
		name      = "tenant-port"
		nodeName  = "worker-0"
	)

	var (
		ref        = dratypes.PortConfigRef{Namespace: namespace, Name: name}
		request    = ctrl.Request{NamespacedName: k8stypes.NamespacedName{Namespace: namespace, Name: name}}
		finalizer  = portconfig.FinalizerForNode(nodeName)
		fakeClient client.Client
		mockOVS    *ovsmocks.MockClient
		ds         *devicestate.DeviceState
		recorder   *events.FakeRecorder
		reconciler *controllers.OvsDpdkPortConfigReconciler
		// updates counts the updates of objects sent to the API server.
		updates int
	)

	// node returns the metadata of a node, as cached by the manager.
	node := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}

	// setup builds a reconciler over the given stored objects, with the port
	// config used by a prepared port on this node when inUse is true. The
	// node of the reconciler always exists.
	setup := func(ctx SpecContext, inUse bool, objs ...client.Object) {
		GinkgoHelper()
		updates = 0
		fakeClient = fake.NewClientBuilder().
			WithScheme(flags.Scheme).
			WithObjects(append(objs, node(nodeName))...).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					updates++
					return c.Update(ctx, obj, opts...)
				},
			}).
			Build()
		mockOVS = ovsmocks.NewMockClient(GinkgoT())
		portConfigs := portconfig.New(fakeClient, fakeClient, fakeClient, nodeName)
		ds = devicestate.New(nil, nil, mockOVS, portConfigs)
		if inUse {
			ds.RestorePortConfigUsage(ctx, []*dratypes.PreparedDevice{
				{OVSPortName: "port0", PortConfigRef: &ref},
			})
		}
		recorder = events.NewFakeRecorder(10)
		reconciler = controllers.NewOvsDpdkPortConfigReconciler(fakeClient, nodeName, portConfigs, ds, recorder)
	}

	portConfig := func(finalizers ...string) *ovsdpdkdrav1alpha1.OvsDpdkPortConfig {
		return &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  namespace,
				Finalizers: finalizers,
			},
		}
	}

	getPortConfig := func(ctx SpecContext) (*ovsdpdkdrav1alpha1.OvsDpdkPortConfig, error) {
		cfg := &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{}
		err := fakeClient.Get(ctx, request.NamespacedName, cfg)
		return cfg, err
	}

	It("protects a port config that a prepared port uses", func(ctx SpecContext) {
		setup(ctx, true, portConfig())
		mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "tenant/tenant-port").Return(nil, nil).Once()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		cfg, err := getPortConfig(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Finalizers).To(ConsistOf(finalizer))
	})

	It("does not protect a port config that no port uses", func(ctx SpecContext) {
		setup(ctx, false, portConfig())
		mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "tenant/tenant-port").Return(nil, nil).Once()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		cfg, err := getPortConfig(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Finalizers).To(BeEmpty())
		// The cached object already agrees with the usage: no API call.
		Expect(updates).To(BeZero())
	})

	It("does not update a protected port config that is still in use", func(ctx SpecContext) {
		setup(ctx, true, portConfig(finalizer))
		mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "tenant/tenant-port").Return(nil, nil).Once()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(updates).To(BeZero())
	})

	It("keeps a deleted port config alive while a port still uses it", func(ctx SpecContext) {
		setup(ctx, true, portConfig(finalizer))
		Expect(fakeClient.Delete(ctx, portConfig())).To(Succeed())

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		cfg, err := getPortConfig(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.DeletionTimestamp).NotTo(BeNil())
		Expect(cfg.Finalizers).To(ConsistOf(finalizer))
	})

	It("lets the deletion through once the last port is released", func(ctx SpecContext) {
		setup(ctx, false, portConfig(finalizer))
		Expect(fakeClient.Delete(ctx, portConfig())).To(Succeed())

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		_, err = getPortConfig(ctx)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("does not protect a port config that is already being deleted", func(ctx SpecContext) {
		otherNode := portconfig.FinalizerForNode("worker-1")
		setup(ctx, true, portConfig(otherNode), node("worker-1"))
		// Another node holds it back, so the object survives the delete.
		Expect(fakeClient.Delete(ctx, portConfig())).To(Succeed())

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		cfg, err := getPortConfig(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Finalizers).To(ConsistOf(otherNode))
	})

	It("does nothing for a port config that no longer exists", func(ctx SpecContext) {
		setup(ctx, false)

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
	})

	It("reports a failure to apply the port config to the OVS ports", func(ctx SpecContext) {
		setup(ctx, false, portConfig())
		mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "tenant/tenant-port").
			Return(nil, apierrors.NewServiceUnavailable("ovsdb down")).Once()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).To(MatchError(ContainSubstring("list ports of OvsDpdkPortConfig tenant/tenant-port")))
		Expect(recorder.Events).To(Receive(And(
			HavePrefix("Warning ApplyFailed"),
			ContainSubstring("node "+nodeName),
		)))
	})

	It("reports the ports updated in place", func(ctx SpecContext) {
		cfg := portConfig()
		cfg.Spec.Vlan = new(int32(200))
		setup(ctx, false, cfg)
		mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "tenant/tenant-port").
			Return([]ovs.PortInfo{{BridgeName: "br0", PortName: "port0"}}, nil).Once()
		mockOVS.EXPECT().SetPortVlan(mock.Anything, "port0", new(200)).Return(nil).Once()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(recorder.Events).To(Receive(HavePrefix("Normal Applied Updated 1 OVS port(s)")))
	})

	It("emits no event when the ports already match", func(ctx SpecContext) {
		setup(ctx, false, portConfig())
		mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "tenant/tenant-port").
			Return([]ovs.PortInfo{{BridgeName: "br0", PortName: "port0"}}, nil).Once()

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(recorder.Events).NotTo(Receive())
	})

	Describe("finalizers of removed nodes", func() {
		// longNode does not fit in a finalizer and is replaced by a hash.
		longNode := strings.Repeat("a", 120) + ".example.com"

		It("removes them from a port config being deleted", func(ctx SpecContext) {
			alive := portconfig.FinalizerForNode("worker-1")
			aliveLong := portconfig.FinalizerForNode(longNode)
			gone := portconfig.FinalizerForNode("worker-2")
			goneLong := portconfig.FinalizerForNode(strings.Repeat("b", 120))
			setup(ctx, false, portConfig(alive, gone, aliveLong, goneLong, "example.com/other"),
				node("worker-1"), node(longNode))
			Expect(fakeClient.Delete(ctx, portConfig())).To(Succeed())

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			cfg, err := getPortConfig(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Finalizers).To(ConsistOf(alive, aliveLong, "example.com/other"))
		})

		It("lets the deletion complete once the last of them is removed", func(ctx SpecContext) {
			setup(ctx, false, portConfig(portconfig.FinalizerForNode("worker-2")))
			Expect(fakeClient.Delete(ctx, portConfig())).To(Succeed())

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			_, err = getPortConfig(ctx)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("leaves them on a port config that is not being deleted", func(ctx SpecContext) {
			gone := portconfig.FinalizerForNode("worker-2")
			setup(ctx, false, portConfig(gone))
			mockOVS.EXPECT().ListPortsWithExternalID(mock.Anything, ovs.ExternalIDPortConfig, "tenant/tenant-port").Return(nil, nil).Once()

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			cfg, err := getPortConfig(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Finalizers).To(ConsistOf(gone))
		})

		It("removes nothing when this node is missing from the node list", func(ctx SpecContext) {
			gone := portconfig.FinalizerForNode("worker-2")
			setup(ctx, false, portConfig(gone))
			Expect(fakeClient.Delete(ctx, node(nodeName))).To(Succeed())
			Expect(fakeClient.Delete(ctx, portConfig())).To(Succeed())

			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("missing from the cached node list")))

			cfg, err := getPortConfig(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Finalizers).To(ConsistOf(gone))
		})

		It("reconciles the port configs they block when a node goes away", func(ctx SpecContext) {
			blocked := portConfig(portconfig.FinalizerForNode("worker-2"))
			ownOnly := portConfig(finalizer)
			ownOnly.Name = "own-only"
			live := portConfig(portconfig.FinalizerForNode("worker-2"))
			live.Name = "live"
			setup(ctx, false, blocked, ownOnly, live)
			Expect(fakeClient.Delete(ctx, blocked)).To(Succeed())
			Expect(fakeClient.Delete(ctx, ownOnly)).To(Succeed())

			requests := controllers.TerminatingPortConfigRequests(reconciler, ctx, node("worker-2"))
			Expect(requests).To(ConsistOf(request))
		})
	})

	It("reports a failure to release this node's finalizer", func(ctx SpecContext) {
		setup(ctx, false, portConfig(finalizer))
		failing := fake.NewClientBuilder().
			WithScheme(flags.Scheme).
			WithObjects(portConfig(finalizer)).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					return errors.New("api down")
				},
			}).
			Build()
		portConfigs := portconfig.New(failing, failing, failing, nodeName)
		ds = devicestate.New(nil, nil, mockOVS, portConfigs)
		reconciler = controllers.NewOvsDpdkPortConfigReconciler(failing, nodeName, portConfigs, ds, recorder)

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).To(MatchError(ContainSubstring("api down")))
	})
})
