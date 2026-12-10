# Tests

End-to-end tests for the OVS-DPDK DRA driver, and the kubevirtci cluster they
run on.

## Layout

| Path | What lives there |
| --- | --- |
| `Makefile` | Every target: cluster, images, deployment, test runs |
| `cluster/pin.mk` | **Versions**: Kubernetes provider, kubevirtci ref/tag, KubeVirt release |
| `cluster/topology.mk` | **Cluster shape**: node count, vCPUs, NUMA cells, memory, hugepages, NICs |
| `cluster/kubevirtci.mk` | kubevirtci plumbing and cluster lifecycle targets |
| `cluster/sync.sh` | Checks out kubevirtci at the pinned ref |
| `cluster/install-kubevirt.sh` | Deploys the KubeVirt operator (`DEPLOY_KUBEVIRT=true`) |
| `cluster/install-go.sh` | Installs the `go.mod` toolchain, for CI images without Go |
| `cluster/kubevirtci/` | The checkout itself (git-ignored, created by `sync.sh`) |
| `cluster/_ci-configs/` | Cluster state and kubeconfig (git-ignored) |
| `ovs/Containerfile.ovs` | OVS/OVS-DPDK image used by the test DaemonSet |
| `e2e/` | The Ginkgo suite and the manifests it renders at runtime |
| `../automation/e2e.sh` | CI entrypoint, drives the targets below |

`e2e/` holds only what the suite itself reads: the Go sources and
`e2e/manifests/`, including `manifests/ovs-files/`, which the specs re-apply
when they stop and start OVS. Everything else is infrastructure and lives
outside it.

## Reusing the suite downstream

`e2e/` is an importable package, not a directory of `_test.go` files. The
specs register from package init, so importing the package is what puts them
in the suite, and `entrypoint_test.go` is the whole of what a consumer needs:

```go
package e2e_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	_ "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/test/e2e"
)

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "OVS-DPDK DRA Driver E2E Suite")
}
```

A downstream repository adds, next to that file, its own specs and an `init`
that swaps the platform in:

```go
func init() { e2e.H = openshiftHooks() }   // e2e.DefaultHooks() with fields replaced
e2e.AddManifests(os.DirFS("manifests"))    // extra manifests, and overrides of shared ones
e2e.Kubectl = "oc"                         // optional; the KUBECTL env var works too
```

The init of an imported package runs before the init of the package importing
it, so the override always lands on top of the defaults — file names do not
decide the order. Manifests are embedded in the package (`//go:embed`), so a
consumer gets them without locating this directory on disk;
`AddManifests` puts another tree in front of the embedded one.

The default node setup does not come along for that ride. It is written for
the throwaway kubevirtci cluster and assumes it: it wipes the OVS database,
rebinds NICs and toggles no-IOMMU mode through the suite's own OVS DaemonSet,
none of which holds on a real distribution. A downstream platform replaces
`SetupNodes`/`TeardownNodes` with its own hooks, or provisions the nodes out
of band and sets `E2E_SKIP_NODE_SETUP=true` — the upstream setup is not
intended to work there.

Dot-importing the package (`. "…/test/e2e"`) keeps downstream specs reading
like the ones here, with `Plat`, `ApplyAndCleanup`, `MustRenderManifest` and
the `Tier*` labels unqualified.

## Where to change what

* **Bump Kubernetes, kubevirtci or KubeVirt** → `cluster/pin.mk`.
  `KUBEVIRTCI_REF` and `KUBEVIRTCI_TAG` move together: the ref is the source
  checkout, the tag selects the matching published images.
* **More nodes, more NICs, different NUMA layout** → `cluster/topology.mk`.
* **Test timeouts** → the `TIER*_TIMEOUT` block in `Makefile`.
* **Which specs a CI lane runs** → `E2E_TARGET` in the Prow job, pointing at one
  of the `test-tier*` targets.

## kubevirtci

The checkout is not vendored and not a submodule: `cluster/sync.sh` clones it
at the exact SHA in `cluster/pin.mk` and leaves it git-ignored. A submodule
would force a recursive clone on every CI job for a tree this large. `gocli`
always comes from the published build, never built locally.

A kubevirtci build has two halves that must match: the node and `gocli` images
(`KUBEVIRTCI_TAG`) and the `cluster-up` scripts (`KUBEVIRTCI_REF`). Both are
pinned in `cluster/pin.mk`, so a CI lane keeps running the build it was
reviewed with; bumping them is a commit. The pin must be at or after
`2612020658-d34e572b`, the first build whose `gocli` carries
`gocli: Enable IOMMU on secondary NICs` — without `iommu_platform=on` the
secondary virtio NICs bypass the emulated IOMMU and DPDK's virtio PMD stalls
while configuring the port.

A bump is prepared by hand: pick a published build, set `KUBEVIRTCI_TAG` to it
and `KUBEVIRTCI_REF` to the full sha its tag suffix abbreviates, run the suite,
and commit the pair.

`sync.sh` refuses to move a checkout with local edits; `KUBEVIRTCI_ALLOW_DIRTY=true`
discards them.

The whole repository targets **Kubernetes 1.36** (`KUBEVIRT_PROVIDER=k8s-1.36`),
with KubeVirt **v1.10.0**, the first release built against the 1.36 API.

## Local workflow

Requires rootful podman with a listening socket
([PODMAN.md](https://github.com/kubevirt/kubevirtci/blob/main/PODMAN.md)).

```bash
make -C test e2e-up        # cluster + OVS image + driver image + both deployed
make -C test test-tier1    # run the PR-gate specs
make -C test e2e-down      # tear down
```

`e2e-up` chains targets that stay usable on their own: `cluster-up`,
`push-ovs-image`, `deploy-ovs`, `deploy-driver`. `make -C test help` lists them.

The suite configures the workers itself, and it does so on **every run**, not
just the first: it starts by clearing the OVS database — every bridge with
its ports, plus `other_config` — then discovers the secondary NICs, binds them
to `vfio-pci`, creates `br-dpdk0/1/2` and `br-tdptest` with uplinks from two
NUMA nodes, and resolves the topology devices from the spare NICs. On a node
without IOMMU groups it also enables vfio's unsafe no-IOMMU mode, which is
required for DPDK to hold a device there.

> **Warning: the node setup is destructive.** Every run deletes all OVS
> bridges and `other_config` it finds, rebinds the NICs it takes over to
> `vfio-pci` — detaching them from their kernel driver — and may enable
> unsafe no-IOMMU mode. Run it against isolated, disposable test nodes only,
> such as the kubevirtci cluster above; never against a node whose OVS
> configuration or NICs anything else depends on. For a cluster provisioned
> some other way, `E2E_SKIP_NODE_SETUP=true` leaves the nodes alone.

Claims and pods go in `ovsdpdk-e2e`, a namespace the suite creates and deletes
around the run — deleting it is what removes anything a spec leaked. A run that
was interrupted leaves it behind; the next one waits for it to go away before
recreating it, so a namespace stuck in `Terminating` surfaces as a suite
failure rather than as a confusing one later.

| Env var | Effect |
| --- | --- |
| `TOPOLOGY_PCI_NUMA1` / `_NUMA2` / `_NUMA_BOND` | Pin a PCI address instead of letting discovery pick one; a pinned device is never used as an uplink. Validated: `_NUMA1` and `_NUMA2` must sit on different NUMA cells, `_NUMA_BOND` on `_NUMA1`'s |
| `TOPOLOGY_PCI_NUMA1_VFIO` / `_NUMA2_VFIO` / `_NUMA_BOND_VFIO` | Bind that device to `vfio-pci` (default `true`); `false` for a bifurcated NIC kept on its kernel driver |
| `E2E_SKIP_NODE_SETUP` | Leave the nodes alone, for a cluster provisioned some other way |
| `GINKGO_ARGS` | Extra args forwarded to Ginkgo |

## Test tiers

| Target | Label filter | Timeout |
| --- | --- | --- |
| `test-tier1` | `tier1` | 30m |
| `test-tier2` | `tier2 && !kubevirt` | 90m |
| `test-tier2-numa` | `tier2 && numa && !kubevirt` | 45m |
| `test-tier2-kubevirt-numa` | `tier2 && numa && kubevirt` | 60m |
| `test-all` | `tier1 \|\| tier2 \|\| numa \|\| kubevirt` | 120m |

The timeout is Ginkgo's, not `go test`'s (`-timeout 0`): an overrun is then
reported as a spec failure with a progress report rather than an opaque panic.

`test-all` is the lane `automation/e2e.sh` runs by default (`E2E_TARGET`). Its
filter is a union, so it selects every spec carrying at least one of the
labels — and since every spec carries a tier (`tier1` or `tier2`), that is the
whole suite, `numa` and `kubevirt` specs included. The `numa` term is what
triggers the full NUMA node setup: `numaSpecsSelected()` in `suite.go` gates
SetupNodes on it, so it stays spelled out in the union rather than riding on
a spec's tier label.

The `kubevirt` lane needs the operator, so bring the cluster up with
`DEPLOY_KUBEVIRT=true`.

## CI

`../automation/e2e.sh` is the only thing a Prow job invokes. It runs four
phases — `cluster`, `images`, `deploy`, `test` — and on every exit path collects
artifacts and tears the cluster down.

```bash
ARTIFACTS=/logs/artifacts E2E_TARGET=test-tier1 ./automation/e2e.sh
```

* `E2E_TARGET` is what distinguishes one lane from another; one script, N jobs.
* The test phase appends `--ginkgo.fail-on-empty`, so a lane whose filter
  selects no spec fails instead of reporting green.
* `ARTIFACTS` is set by Prow. `junit.xml` lands there, which is what the job
  page renders, alongside pod logs, the CR dumps and a full cluster dump.
* `PHASES=test ./automation/e2e.sh` re-runs only the specs against a cluster
  that is already up — a run that did not create the cluster never deletes it.
* `SKIP_CLUSTER_DOWN=true` keeps a failed cluster alive for debugging.

The default `CONTAINER_TOOL=podman` is also what CI uses: with the
`preset-podman-in-container-enabled` label, the Prow runner starts a rootful
podman service on `/run/podman/podman.sock`, the same socket `cluster/kubevirtci.mk`
points `CONTAINER_HOST` at.

Two tools the job does not have to install:

* **Go** — the `quay.io/kubevirtci/bootstrap` image ships none, so `e2e.sh`
  runs `cluster/install-go.sh`, which installs the `go.mod` toolchain into `bin/go` and
  does nothing when the one on `PATH` is already current. Only the e2e flow
  installs Go; the driver's own build targets never do.
* **kubectl** — `cluster-up` copies the node's own binary to
  `cluster/_ci-configs/$KUBEVIRT_PROVIDER/.kubectl`, and `KUBECTL` prefers it
  over `PATH`, where the Prow image has a kubectl of its own from the Google
  Cloud SDK, at an unrelated version. Override `KUBECTL` to force another; the
  `test` recipe exports the resolved value to the suite, which falls back to
  `kubectl` from `PATH` when it is unset — downstream can point it at `oc`.
  The targets of the repository Makefile — `deploy-driver` calls `deploy` — are
  not covered: those call `kubectl` by name and take it from `PATH`.
