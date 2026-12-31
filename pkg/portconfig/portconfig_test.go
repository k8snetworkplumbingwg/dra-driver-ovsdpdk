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

package portconfig_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ovsdpdkdrav1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkdra/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/portconfig"
)

func TestPortConfig(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "portconfig")
}

const (
	namespace = "tenant"
	name      = "tenant-port"
	nodeName  = "worker-0.example.com"
)

// newClient returns a port config client backed by a fake API, together with
// that fake client.
func newClient(objs ...client.Object) (*portconfig.Client, client.Client) {
	fakeClient := fake.NewClientBuilder().
		WithScheme(flags.Scheme).
		WithObjects(objs...).
		Build()
	return portconfig.New(fakeClient, fakeClient, fakeClient, nodeName), fakeClient
}

func portConfig(finalizers ...string) *ovsdpdkdrav1alpha1.OvsDpdkPortConfig {
	return &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  namespace,
			Finalizers: finalizers,
		},
	}
}

func get(c client.Client, ctx SpecContext) *ovsdpdkdrav1alpha1.OvsDpdkPortConfig {
	GinkgoHelper()
	cfg := &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{}
	Expect(c.Get(ctx, k8stypes.NamespacedName{Namespace: namespace, Name: name}, cfg)).To(Succeed())
	return cfg
}

var _ = Describe("FinalizerForNode", func() {
	It("names the node it belongs to", func() {
		Expect(portconfig.FinalizerForNode("worker-0")).
			To(Equal("ovsdpdk.k8snetworkplumbingwg.io/node-worker-0"))
	})

	It("is a valid qualified name for a node name that does not fit", func() {
		long := strings.Repeat("a", 120) + ".example.com"
		finalizer := portconfig.FinalizerForNode(long)
		Expect(validation.IsQualifiedName(finalizer)).To(BeEmpty())
		Expect(finalizer).NotTo(ContainSubstring(long))
	})

	It("gives different node names different finalizers", func() {
		a := portconfig.FinalizerForNode(strings.Repeat("a", 120))
		b := portconfig.FinalizerForNode(strings.Repeat("b", 120))
		Expect(a).NotTo(Equal(b))
	})
})

var _ = Describe("IsNodeFinalizer", func() {
	It("recognizes the finalizers of any node", func() {
		Expect(portconfig.IsNodeFinalizer(portconfig.FinalizerForNode("worker-0"))).To(BeTrue())
		Expect(portconfig.IsNodeFinalizer(portconfig.FinalizerForNode(strings.Repeat("a", 120)))).To(BeTrue())
	})

	It("ignores the finalizers of other controllers", func() {
		Expect(portconfig.IsNodeFinalizer("example.com/protect")).To(BeFalse())
	})
})

var _ = Describe("Client", func() {
	Describe("GetPortConfig", func() {
		It("returns the object", func(ctx SpecContext) {
			c, _ := newClient(portConfig())
			cfg, err := c.GetPortConfig(ctx, namespace, name)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Name).To(Equal(name))
		})

		It("reports a missing object as NotFound", func(ctx SpecContext) {
			c, _ := newClient()
			_, err := c.GetPortConfig(ctx, namespace, name)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("reports a cache that is not started yet as transient", func(ctx SpecContext) {
			reader := fake.NewClientBuilder().
				WithScheme(flags.Scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return &cache.ErrCacheNotStarted{}
					},
				}).
				Build()
			c := portconfig.New(reader, reader, reader, nodeName)

			_, err := c.GetPortConfig(ctx, namespace, name)
			Expect(err).To(MatchError(ContainSubstring("port config cache not ready yet, retry")))
			Expect(errors.As(err, new(*cache.ErrCacheNotStarted))).To(BeTrue())
		})
	})

	Describe("AddNodeFinalizer", func() {
		It("adds this node's finalizer", func(ctx SpecContext) {
			c, fakeClient := newClient(portConfig())
			Expect(c.AddNodeFinalizer(ctx, namespace, name)).To(Succeed())
			Expect(get(fakeClient, ctx).Finalizers).To(ConsistOf(c.Finalizer()))
		})

		It("keeps the finalizers of the other nodes", func(ctx SpecContext) {
			other := portconfig.FinalizerForNode("worker-1")
			c, fakeClient := newClient(portConfig(other))
			Expect(c.AddNodeFinalizer(ctx, namespace, name)).To(Succeed())
			Expect(get(fakeClient, ctx).Finalizers).To(ConsistOf(other, c.Finalizer()))
		})

		It("is a no-op when already present", func(ctx SpecContext) {
			c, fakeClient := newClient(portConfig(portconfig.FinalizerForNode(nodeName)))
			Expect(c.AddNodeFinalizer(ctx, namespace, name)).To(Succeed())
			Expect(get(fakeClient, ctx).Finalizers).To(HaveLen(1))
		})

		It("refuses an object that is being deleted", func(ctx SpecContext) {
			other := portconfig.FinalizerForNode("worker-1")
			c, fakeClient := newClient(portConfig(other))
			// The other node's finalizer keeps the object around.
			Expect(fakeClient.Delete(ctx, portConfig())).To(Succeed())

			err := c.AddNodeFinalizer(ctx, namespace, name)
			Expect(err).To(MatchError(portconfig.ErrTerminating))
			Expect(get(fakeClient, ctx).Finalizers).To(ConsistOf(other))
		})

		It("accepts an object being deleted that this node already protects", func(ctx SpecContext) {
			c, fakeClient := newClient(portConfig(portconfig.FinalizerForNode(nodeName)))
			Expect(fakeClient.Delete(ctx, portConfig())).To(Succeed())

			Expect(c.AddNodeFinalizer(ctx, namespace, name)).To(Succeed())
		})

		It("fails when the object does not exist", func(ctx SpecContext) {
			c, _ := newClient()
			Expect(c.AddNodeFinalizer(ctx, namespace, name)).To(MatchError(ContainSubstring("not found")))
		})
	})

	Describe("RemoveNodeFinalizer", func() {
		It("removes this node's finalizer and leaves the others", func(ctx SpecContext) {
			other := portconfig.FinalizerForNode("worker-1")
			c, fakeClient := newClient(portConfig(other, portconfig.FinalizerForNode(nodeName)))

			Expect(c.RemoveNodeFinalizer(ctx, namespace, name)).To(Succeed())
			Expect(get(fakeClient, ctx).Finalizers).To(ConsistOf(other))
		})

		It("lets a pending deletion complete once no finalizer is left", func(ctx SpecContext) {
			c, fakeClient := newClient(portConfig(portconfig.FinalizerForNode(nodeName)))
			Expect(fakeClient.Delete(ctx, portConfig())).To(Succeed())

			Expect(c.RemoveNodeFinalizer(ctx, namespace, name)).To(Succeed())

			cfg := &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{}
			err := fakeClient.Get(ctx, k8stypes.NamespacedName{Namespace: namespace, Name: name}, cfg)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("is a no-op when the finalizer is absent", func(ctx SpecContext) {
			c, fakeClient := newClient(portConfig())
			Expect(c.RemoveNodeFinalizer(ctx, namespace, name)).To(Succeed())
			Expect(get(fakeClient, ctx).Finalizers).To(BeEmpty())
		})

		It("is a no-op when the object is already gone", func(ctx SpecContext) {
			c, _ := newClient()
			Expect(c.RemoveNodeFinalizer(ctx, namespace, name)).To(Succeed())
		})
	})

	Describe("RemoveFinalizers", func() {
		It("removes the given finalizers and leaves the others", func(ctx SpecContext) {
			gone1 := portconfig.FinalizerForNode("worker-1")
			gone2 := portconfig.FinalizerForNode("worker-2")
			kept := portconfig.FinalizerForNode(nodeName)
			c, fakeClient := newClient(portConfig(gone1, kept, gone2))

			Expect(c.RemoveFinalizers(ctx, namespace, name, []string{gone1, gone2})).To(Succeed())
			Expect(get(fakeClient, ctx).Finalizers).To(ConsistOf(kept))
		})

		It("is a no-op when none of the finalizers is present", func(ctx SpecContext) {
			kept := portconfig.FinalizerForNode(nodeName)
			c, fakeClient := newClient(portConfig(kept))

			Expect(c.RemoveFinalizers(ctx, namespace, name, []string{portconfig.FinalizerForNode("worker-1")})).To(Succeed())
			Expect(get(fakeClient, ctx).Finalizers).To(ConsistOf(kept))
		})

		It("is a no-op when the object is already gone", func(ctx SpecContext) {
			c, _ := newClient()
			Expect(c.RemoveFinalizers(ctx, namespace, name, []string{portconfig.FinalizerForNode("worker-1")})).To(Succeed())
		})
	})
})
