# dra-driver-ovsdpdk

A Kubernetes [Dynamic Resource Allocation (DRA)](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/) driver that exposes OVS-DPDK bridges as schedulable devices. Each allocated device gets a unique per-pod vhost-user socket directory, bind-mounted into the container via CDI.

> **Status:** proof-of-concept / experimentation.

## How it works

1. An `OvsDpdkResourcePolicy` CRD (namespaced) tells the driver which OVS bridges to advertise on which nodes.
2. An `OvsDpdkConfig` CRD (cluster-scoped) defines global vhost-user socket settings — ownership, ACLs, SELinux labels, and the container mount path.
3. An `OvsDpdkPortConfig` CRD (namespaced) defines the VLAN and rate limiting of a port. A `ResourceClaim` selects one by name, and the driver keeps the ports in sync with it while they exist.
4. The driver runs as a DaemonSet. On each node it reconciles matching policies and publishes a `ResourceSlice` listing the bridges as DRA devices (with `AllowMultipleAllocations=true`) (see [DRA consumable-capacity](https://kubernetes.io/blog/2025/09/18/kubernetes-v1-34-dra-consumable-capacity/)).
5. When a pod claims a device, the driver creates a per-pod socket directory on the host, writes a CDI spec that bind-mounts it into the container, and updates `ResourceClaim.Status.Devices` with the mount and socket paths.
6. On pod deletion the directory and CDI spec are removed.

## Configuration

### OvsDpdkConfig (cluster-scoped)

Defines global vhost-user socket directory settings. The driver watches the
object whose name matches the `--config-name` flag (default: `default`).

```yaml
apiVersion: ovsdpdk.k8snetworkplumbingwg.io/v1alpha1
kind: OvsDpdkConfig
metadata:
  name: default
spec:
  vhostUser:
    containerRootPath: /var/run/ovsdpdk
    user: openvswitch       # name or numeric UID
    group: 107              # name or numeric GID
    selinuxLabel: "system_u:object_r:container_file_t:s0"
    aclUsers:
      - openvswitch
```

| Field | Required | Description |
|---|---|---|
| `vhostUser.containerRootPath` | no | Container root for CDI mount. Default: `/var/run/ovsdpdk` |
| `vhostUser.user` | no | Owner of the socket directory (name or UID) |
| `vhostUser.group` | no | Group of the socket directory (name or GID) |
| `vhostUser.selinuxLabel` | no | SELinux label applied to the socket directory (`user:role:type:level`) |
| `vhostUser.aclUsers` | no | Users granted access via `setfacl` |

> The host root path is fixed at `/var/run/ovsdpdk`.

### OvsDpdkResourcePolicy (namespaced)

Defines which OVS bridges to advertise as DRA devices and on which nodes.

```yaml
apiVersion: ovsdpdk.k8snetworkplumbingwg.io/v1alpha1
kind: OvsDpdkResourcePolicy
metadata:
  name: worker-policy
  namespace: dra-driver-ovsdpdk
spec:
  # nodeSelector restricts which nodes this policy applies to.
  # Omit to apply to all nodes.
  nodeSelector:
    nodeSelectorTerms:
      - matchExpressions:
          - key: node-role.kubernetes.io/worker
            operator: Exists
  bridges:
    - name: br-dpdk0
    - name: br-dpdk1
      mtu: 9000  # for jumbo frames support, default: 1500
```

| Field | Required | Description |
|---|---|---|
| `bridges[].name` | yes | OVS bridge name to advertise as a DRA device |
| `bridges[].topologyResource` | no | Enable a topology Device Plugin for this bridge (see [Topology Device Plugin](#topology-device-plugin)) |
| `bridges[].mtu` | no | MTU for ports on this bridge (68–65535, default: 1500). Applied to OVS interface `mtu_request`. |
| `nodeSelector` | no | Limit to matching nodes; omit for all nodes |


### OvsDpdkPortConfig (namespaced)

Defines the OVS port properties applied to the ports of the ResourceClaims
that reference it: VLAN and rate limiting. It is a standalone, reconciled CRD,
meant to be managed by an administrator in the namespace of the workloads that
use it.

```yaml
apiVersion: ovsdpdk.k8snetworkplumbingwg.io/v1alpha1
kind: OvsDpdkPortConfig
metadata:
  name: tenant-port
  namespace: default
spec:
  vlan: 100
  rateLimiting:
    ingress:
      maxRateKbps: 100000
      burstKb: 10000
    egress:
      maxRateKbps: 50000
      burstKb: 2048
```

| Field | Required | Description |
|---|---|---|
| `vlan` | no | VLAN ID to tag the OVS port (0–4095). Omit for an untagged port. |
| `rateLimiting.ingress.maxRateKbps` | yes (if `rateLimiting.ingress` is set) | Maximum ingress rate in kbps (`ingress_policing_rate`). 0 means unlimited. |
| `rateLimiting.ingress.burstKb` | no | Maximum ingress burst size in kb (`ingress_policing_burst`). 0 or omitted means OVS default. |
| `rateLimiting.egress.maxRateKbps` | yes (if `rateLimiting.egress` is set) | Maximum egress rate in kbps of L3 payload, mapped to the OVS-DPDK `egress-policer` `cir` (`maxRateKbps * 1000 / 8` bytes/s). Must be greater than 0; omit `rateLimiting.egress` entirely to disable egress policing. |
| `rateLimiting.egress.burstKb` | yes (if `rateLimiting.egress` is set) | Committed burst size in kb, mapped to the `egress-policer` `cbs` (`burstKb * 1000 / 8` bytes). Must be greater than 0, as OVS-DPDK has no default `cbs`. |

> `rateLimiting.ingress` polices traffic the pod sends into the bridge (OVS RX); `rateLimiting.egress` polices traffic the bridge sends to the pod (OVS TX) using the OVS-DPDK `egress-policer` QoS type.

**Live updates.** The spec is applied when the port is created *and* whenever
it changes afterwards: each driver updates the ports on its node in place, so
the VLAN or the bandwidth of a running pod can be changed without recreating
its `ResourceClaim`, and therefore without migrating a VM. One object can
serve any number of claims, so editing it re-rates all of their ports at once.
Reconciliation also runs for every port config after a driver restart, so OVS
converges on the current spec. If an update cannot be applied to a port, the
driver records a `Warning` event on the port config (`kubectl describe
ovsdpdkportconfig <name>`).

The values reported in `ResourceClaim.Status.Devices` and in the DRA device
metadata attributes are those applied at prepare time; they are not rewritten
when the port config changes.

**Deletion protection.** Each node that has a prepared port using a port
config keeps a finalizer named after itself on the object:

```bash
kubectl get ovsdpdkportconfig tenant-port -o jsonpath='{.metadata.finalizers}'
```
```
["ovsdpdk.k8snetworkplumbingwg.io/node-worker-0"]
```

`kubectl delete` on such an object therefore blocks: the object is marked for
deletion and disappears once the last pod using it is gone, each node dropping
its own finalizer as it unprepares the last of its ports. Claims that
reference a port config already marked for deletion fail to prepare.

If a node is removed from the cluster while it still holds a finalizer, the
drivers on the remaining nodes drop that node's finalizer once the object is
marked for deletion, so the deletion is not blocked forever. Should a finalizer
remain for any other reason, it can be removed by hand once no pod on that node
uses the port config:

```bash
kubectl patch ovsdpdkportconfig tenant-port --type=json \
  -p='[{"op":"remove","path":"/metadata/finalizers/0"}]'
```

### OvsPortConfigReference (per-allocation, in ResourceClaim)

Selects the `OvsDpdkPortConfig` to apply to an allocated port. Embed it in the
`devices.config` stanza of a `ResourceClaim` or `ResourceClaimTemplate`; the
driver resolves it when preparing the device.

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: dpdk-port-tagged
  namespace: default
spec:
  spec:
    devices:
      requests:
        - name: vhost-port
          exactly:
            deviceClassName: ovsdpdk
      config:
        - opaque:
            driver: ovsdpdk.k8snetworkplumbingwg.io
            parameters:
              apiVersion: ovsdpdk.k8snetworkplumbingwg.io/v1alpha1
              kind: OvsPortConfigReference
              name: tenant-port
```

| Field | Required | Description |
|---|---|---|
| `name` | yes | Name of the `OvsDpdkPortConfig` to apply, in the namespace of the `ResourceClaim`. |

The referenced object must exist in the claim's own namespace when the device
is prepared; otherwise preparation fails. A claim with no opaque config gets a
port with the driver defaults: untagged and unlimited.

> **Breaking change.** `OvsPortConfigReference` replaces the former inline
> `OvsPortConfig` kind, whose `vlan` and `policing` fields moved to
> `OvsDpdkPortConfig`. Claims that still embed `kind: OvsPortConfig` fail to
> prepare after upgrading; recreate them to reference an `OvsDpdkPortConfig`.
> Ports prepared before the upgrade keep working and are unprepared normally,
> but are not reconciled against any port config.

> The `kind` must be `OvsPortConfigReference` and `apiVersion` must be `ovsdpdk.k8snetworkplumbingwg.io/v1alpha1`; the driver rejects configs with mismatched values.

## Deploying

### Prerequisites

- Kubernetes ≥ 1.36 with these feature gates enabled on the API server, scheduler, and all kubelets:
  ```
  --feature-gates=DRAConsumableCapacity=true,DRAResourceClaimDeviceStatus=true
  ```
  For kubeadm, set `featureGates` in `KubeletConfiguration`, `KubeSchedulerConfiguration`, and the API server `ClusterConfiguration`. For OpenShift, use the `FeatureGate` CR.
- OVS-DPDK installed on worker nodes with the bridges already created.
- A container registry reachable from the cluster nodes.

### Build and push

```bash
export IMAGE_NAME=ghcr.io/k8snetworkplumbingwg/dra-driver-ovsdpdk  # adjust as needed
export IMAGE_TAG=latest
make build-image
podman push "${IMAGE_NAME}:${IMAGE_TAG}"
```

### Deploy on Kubernetes

```bash
# CRD, namespace, RBAC, and DaemonSet in one shot:
make deploy

# Or step by step:
kubectl apply -f deployments/crds/
kubectl kustomize deployments/k8s/ | \
    sed "s|IMAGE|${IMAGE_NAME}:${IMAGE_TAG}|g" | \
    kubectl apply -f -
```

Wait for rollout:

```bash
kubectl rollout status daemonset/dra-driver-ovsdpdk -n dra-driver-ovsdpdk
kubectl logs -n dra-driver-ovsdpdk -l app=dra-driver-ovsdpdk --prefix
```

### Configure the driver

Apply the global config and a resource policy.

```bash
# Global vhost-user settings (edit to match your environment):
kubectl apply -f deployments/examples/k8s-config.yaml

# Bridge policy (edit bridges and nodeSelector):
kubectl apply -f deployments/examples/policy.yaml

# Optional: a port config and the claim template that references it:
kubectl apply -f deployments/examples/port-config.yaml
```

Verify the driver published ResourceSlices:

```bash
kubectl get resourceslices -o wide
```

### Consume a device

The recommended pattern is a `ResourceClaimTemplate` so that each pod gets its
own claim. The socket path is built from the pod-local claim name (here `vhost`)
and the request name (here `vhost-port`), giving stable, predictable paths
across pod restarts and VM migrations. A single claim can contain multiple
requests, each getting its own socket directory:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: dpdk-port
spec:
  spec:
    devices:
      requests:
        - name: vhost-port
          exactly:
            deviceClassName: ovsdpdk
            selectors:
              - cel:
                  expression: 'device.attributes["ovsdpdk.k8snetworkplumbingwg.io"].bridgeName == "br-dpdk0"'
---
apiVersion: v1
kind: Pod
metadata:
  name: my-dpdk-pod
spec:
  restartPolicy: Never
  resourceClaims:
    - name: vhost
      resourceClaimTemplateName: dpdk-port
  containers:
    - name: app
      image: quay.io/fedora/fedora-minimal:latest
      command: ["/bin/bash"]
      args:
        - "-c"
        - "sleep INF"
      resources:
        claims:
          - name: vhost
```

The CEL selector pins scheduling to the node that owns `br-dpdk0`. After the
pod starts, inspect the claim status for the exact socket paths:

```bash
kubectl get resourceclaim
```
```
NAME                      STATE                AGE
my-dpdk-pod-vhost-p5bzb   allocated,reserved   7m58s
```
```bash
kubectl get resourceclaim my-dpdk-pod-vhost-p6bzb \
  -o jsonpath='{.status.devices[0].data}' | jq .
```

```json
{
  "bridgeName": "br-dpdk0",
  "cdiDeviceID": "ovsdpdk.k8snetworkplumbingwg.io/vhost-user=aaa85ca7",
  "portConfigRef": {
    "namespace": "default",
    "name": "tenant-port"
  },
  "config": {
    "vlan": 100
  },
  "mount": {
    "containerDir": "/var/run/ovsdpdk/vhost/vhost-port",
    "hostDir": "/var/run/ovsdpdk/c362b1d7-d4ea-4efe-9e90-e4cd83131baf_vhost_vhost-port"
  },
  "socket": {
    "containerPath": "/var/run/ovsdpdk/vhost/vhost-port/vhost.sock",
    "hostPath": "/var/run/ovsdpdk/c362b1d7-d4ea-4efe-9e90-e4cd83131baf_vhost_vhost-port/vhost.sock"
  }
}
```

> **Hand-written claims**: if you create a `ResourceClaim` directly (without a
> template), the driver uses the claim's name for the socket path.

### Uninstall

```bash
make undeploy
# also remove config and policies:
kubectl delete -f deployments/examples/k8s-config.yaml
kubectl delete -f deployments/examples/policy.yaml
```

> Delete the pods using a port config before the port config itself: while a
> port still uses it, its deletion is blocked by the finalizer of each node
> running one of those pods.

### Deploying on OpenShift

```bash
make deploy-openshift
```

Then apply the OpenShift-specific config and a bridge policy:

```bash
kubectl apply -f deployments/examples/openshift-config.yaml
kubectl apply -f deployments/examples/policy.yaml
```

To remove:

```bash
make undeploy-openshift
kubectl delete -f deployments/examples/openshift-config.yaml
kubectl delete -f deployments/examples/policy.yaml
```

## Development

```bash
make build    # compile
make test     # unit tests
make check    # vet + lint
make generate # regenerate CRD manifests and deepcopy
```

## Device metadata (KEP-5304 DownwardAPI)

When the driver is started with `--enable-device-metadata` (or `ENABLE_DEVICE_METADATA=true`), it uses the built-in support in `k8s.io/dynamic-resource-allocation` to write a versioned metadata JSON file for each prepared device and bind-mount it read-only into the container at the standard KEP-5304 path:

```
/var/run/kubernetes.io/dra-device-attributes/<pod-claim-name>/<request-name>/metadata.json
```

The file is a JSON stream in the `metadata.resource.k8s.io/v1alpha1` format. It contains the following attributes:

| Attribute key | Value |
|---|---|
| `vhost-user-path` | Container-side path of the vhost-user socket |
| `mtu` | MTU value (default: 1500, or the value configured in the policy) |
| `ingress-policing-rate` | Ingress policing rate in kbps (optional, present when configured with a positive value; `0` means unlimited) |
| `ingress-policing-burst` | Ingress policing burst in kb (optional, present when configured with a positive value; `0` or omission uses OVS default) |
| `egress-policing-rate` | Egress policing rate in kbps of L3 payload (present when egress policing is configured; always greater than 0) |
| `egress-policing-burst` | Egress policing burst in kb (present when egress policing is configured; always greater than 0) |

## Topology Device Plugin

The driver can optionally run a Kubernetes [Device Plugin](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/) to expose the NUMA topology of DPDK bridges. This enables the kubelet's Topology Manager to schedule pods on NUMA-local CPUs and memory, reducing latency for DPDK workloads.

### How it works

1. When `topologyResource` is set on one or more bridges in the resource policy, the driver queries the NUMA affinity of each bridge's DPDK interfaces.
2. If all bridges sharing the same `topologyResource` reside on the same NUMA node, the driver starts a single Device Plugin advertising that topology.
3. The Device Plugin registers an extended resource (e.g. `ovsdpdk.k8snetworkplumbingwg.io/numa0-bridges`) with 1024 devices, each annotated with the NUMA node.
4. Pods requesting this resource get scheduled according to the kubelet's Topology Manager policy.

The Device Plugin only carries topology information — it does not inject devices into containers. Use it alongside the DRA claim when NUMA alignment matters.

### Configuration

Add `topologyResource` to bridge entries in your `OvsDpdkResourcePolicy`. Multiple bridges can share the same `topologyResource` if they reside on the same NUMA node:

```yaml
apiVersion: ovsdpdk.k8snetworkplumbingwg.io/v1alpha1
kind: OvsDpdkResourcePolicy
metadata:
  name: worker-policy
  namespace: dra-driver-ovsdpdk
spec:
  bridges:
    # Two bridges on NUMA 0 share a single topology resource
    - name: br-dpdk0
      topologyResource: numa0-bridges
    - name: br-dpdk1
      topologyResource: numa0-bridges
    # A bridge on NUMA 1 uses its own topology resource
    - name: br-dpdk2
      topologyResource: numa1-bridges
```

The value is a suffix; the full extended resource name becomes `ovsdpdk.k8snetworkplumbingwg.io/<suffix>`.

### Consuming the topology resource

Request the topology resource in your pod spec alongside the DRA claim:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: numa-aware-dpdk-pod
spec:
  restartPolicy: Never
  resourceClaims:
    - name: vhost
      resourceClaimTemplateName: dpdk-port
  containers:
    - name: app
      image: quay.io/fedora/fedora-minimal:latest
      command: ["sleep", "INF"]
      resources:
        claims:
          - name: vhost
        limits:
          ovsdpdk.k8snetworkplumbingwg.io/numa0-bridges: 1
```

### Requirements

- The kubelet must have Topology Manager enabled. Use `--topology-manager-policy=restricted` or `single-numa-node` to enforce NUMA alignment; `best-effort` provides hints but does not reject pods when alignment cannot be achieved.
- Each bridge must have at least one DPDK interface with known NUMA affinity.
- All DPDK interfaces on a bridge must reside on the same NUMA node.
- All bridges sharing a `topologyResource` must reside on the same NUMA node; if they span multiple NUMA nodes, the Device Plugin is not started.

