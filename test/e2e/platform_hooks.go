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

package e2e

// Hooks. Everything a distribution does differently from upstream Kubernetes
// is one field of Hooks, preset to the upstream implementation. A downstream
// suite imports this package and assigns H from an init of its own; no file
// here changes.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
)

type Hooks struct {
	Name string

	// Init runs at the start of BeforeSuite, once the clientset exists and
	// before anything else is resolved.
	Init func()

	ConfigurePlatform func(*PlatformConfig)

	OvsExec func(context.Context, string, ...string) (string, error)

	// NodeExec runs a command against the node itself — sysfs writes,
	// modprobe, PCI driver binding.
	NodeExec func(context.Context, string, ...string) (string, error)

	// SetupNodes prepares the workers for the suite. The default,
	// setupUpstreamNodes, is destructive and assumes the kubevirtci
	// cluster (see helpers_node_setup.go): a downstream platform replaces
	// it with a hook of its own rather than running it there.
	SetupNodes func(context.Context, bool)

	// TeardownNodes undoes SetupNodes. The OVS database outlives the pods,
	// so what a run leaves behind is what the next one starts from.
	TeardownNodes func(context.Context)

	AddBridge    func(context.Context, string, string)
	DeleteBridge func(context.Context, string, string)

	// PrepareDPDKPort puts the PCI device on the driver its port needs,
	// before the port is created.
	PrepareDPDKPort func(context.Context, string, string)
	CreateDPDKPort  func(context.Context, string, string, string, string)
	RemoveDPDKPort  func(context.Context, string, string)

	// OVSAsDaemonSet says OVS runs as the suite's own DaemonSet, so the
	// specs that stop and start it can run.
	OVSAsDaemonSet bool

	StopOVS  func(context.Context, string)
	StartOVS func(context.Context, string)
}

// H is assigned from init, not from a var initializer: the default
// implementations below read H themselves, which a var initializer would
// reject as an initialization cycle. An importing package's init runs after
// this one, so a downstream override of H always lands on top of the
// defaults, whatever its file is called.
var H Hooks

//nolint:gochecknoinits // the override ordering above is the whole point
func init() {
	H = DefaultHooks()
}

func DefaultHooks() Hooks {
	return Hooks{
		Name: "kubernetes",

		Init: func() {},

		ConfigurePlatform: func(*PlatformConfig) {},

		OvsExec: ovsPodExec,

		NodeExec: func(ctx context.Context, nodeName string, args ...string) (string, error) {
			return ovsPodContainerExec(ctx, nodeName, ovsdbContainer, args...)
		},

		SetupNodes:    setupUpstreamNodes,
		TeardownNodes: teardownUpstreamNodes,

		AddBridge:    ensureBridge,
		DeleteBridge: deleteBridge,

		PrepareDPDKPort: assignDPDKDriver,
		CreateDPDKPort:  addOvsDPDKPort,
		RemoveDPDKPort:  deleteOvsPortIfExists,

		OVSAsDaemonSet: true,

		StopOVS: func(ctx context.Context, _ string) {
			GinkgoHelper()
			stopOVSDaemonSet(ctx)
		},

		StartOVS: func(ctx context.Context, _ string) {
			GinkgoHelper()
			startOVSDaemonSet(ctx)
		},
	}
}
