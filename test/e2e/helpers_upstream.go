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

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	sigsyaml "sigs.k8s.io/yaml"
)

// --- ResourceSlice helpers ---

// ResourceSlicesForDriver returns all ResourceSlices for the OVS-DPDK driver.
func ResourceSlicesForDriver(ctx context.Context) ([]resourceapi.ResourceSlice, error) {
	list, err := CS.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var result []resourceapi.ResourceSlice
	for _, s := range list.Items {
		if s.Spec.Driver == DriverName {
			result = append(result, s)
		}
	}
	return result, nil
}

// ResourceSlicesForNode returns ResourceSlices for a specific node.
func ResourceSlicesForNode(ctx context.Context, nodeName string) ([]resourceapi.ResourceSlice, error) {
	all, err := ResourceSlicesForDriver(ctx)
	if err != nil {
		return nil, err
	}
	var result []resourceapi.ResourceSlice
	for _, s := range all {
		if s.Spec.NodeName != nil && *s.Spec.NodeName == nodeName {
			result = append(result, s)
		}
	}
	return result, nil
}

// deviceNamesFromSlices extracts all device names from a list of ResourceSlices.
func deviceNamesFromSlices(sliceList []resourceapi.ResourceSlice) []string {
	var names []string
	for _, s := range sliceList {
		for _, d := range s.Spec.Devices {
			names = append(names, d.Name)
		}
	}
	return names
}

// --- OVS helpers ---

func ovsPortsForClaim(ctx context.Context, nodeName, claimUID string) ([]string, error) {
	out, err := H.OvsExec(ctx, nodeName,
		"ovs-vsctl", "--columns=name", "--bare",
		"find", "port", "external_ids:claim-uid="+claimUID)
	if err != nil {
		return nil, err
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}
	var ports []string
	for _, line := range strings.Split(out, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			ports = append(ports, name)
		}
	}
	return ports, nil
}

// deleteOvsPort deletes a single port from OVS with ovs-vsctl and waits until
// OVS no longer reports it.
func deleteOvsPort(ctx context.Context, nodeName, portName string) {
	GinkgoHelper()
	_, err := H.OvsExec(ctx, nodeName, "ovs-vsctl", "--if-exists", "del-port", portName)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "delete OVS port %s on %s", portName, nodeName)

	EventuallyWithOffset(1, func(g Gomega) {
		out, err := H.OvsExec(ctx, nodeName, "ovs-vsctl", "--columns=name", "--bare", "find", "port", "name="+portName)
		g.Expect(err).NotTo(HaveOccurred(), "look up OVS port %s on %s", portName, nodeName)
		g.Expect(strings.TrimSpace(out)).To(BeEmpty(), "OVS port %s still present on %s", portName, nodeName)
	}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
}

// OvsInterfaceGet returns the value of a single column on an OVS Interface row.
func OvsInterfaceGet(ctx context.Context, nodeName, portName, column string) (string, error) {
	return H.OvsExec(ctx, nodeName, "ovs-vsctl", "get", "interface", portName, column)
}

// OvsPortGet returns the value of a single column on an OVS Port row.
func OvsPortGet(ctx context.Context, nodeName, portName, column string) (string, error) {
	return H.OvsExec(ctx, nodeName, "ovs-vsctl", "get", "port", portName, column)
}

// WaitForOvsPorts polls until at least one OVS port exists for claimUID and
// returns the port names.
func WaitForOvsPorts(ctx context.Context, nodeName, claimUID string) []string {
	GinkgoHelper()
	var ports []string
	EventuallyWithOffset(1, func(g Gomega) {
		p, err := ovsPortsForClaim(ctx, nodeName, claimUID)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p).NotTo(BeEmpty())
		ports = p
	}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	return ports
}

// SocketDirPath returns the host path of the per-request vhost-user socket
// directory the driver creates for a claim.
func SocketDirPath(podUID, claimName, requestName string) string {
	return filepath.Join(HostSocketRoot, podUID+"_"+claimName+"_"+requestName)
}

// addBridgeToOVS makes bridgeName exist, through whatever mechanism the
// platform owns. In upstream, it translates to ensureBridge
func addBridgeToOVS(ctx context.Context, nodeName, bridgeName string) {
	GinkgoHelper()
	DeferCleanup(deleteBridgeFromOVS, context.Background(), nodeName, bridgeName)
	H.AddBridge(ctx, nodeName, bridgeName)
}

// ensureBridge creates bridgeName as a netdev (DPDK) bridge, registering no
// per-spec cleanup: the suite's own bridges go away with H.TeardownNodes.
func ensureBridge(ctx context.Context, nodeName, bridgeName string) {
	GinkgoHelper()
	_, err := H.OvsExec(ctx, nodeName,
		"ovs-vsctl", "--may-exist", "add-br", bridgeName,
		"--", "set", "bridge", bridgeName, "datapath_type=netdev")
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "add bridge %s on %s", bridgeName, nodeName)
}

// deleteBridgeFromOVS is the inverse of addBridgeToOVS.
func deleteBridgeFromOVS(ctx context.Context, nodeName, bridgeName string) {
	H.DeleteBridge(ctx, nodeName, bridgeName)
}

// deleteBridge is the default H.DeleteBridge.
func deleteBridge(ctx context.Context, nodeName, bridgeName string) {
	_, _ = H.OvsExec(ctx, nodeName,
		"ovs-vsctl", "--if-exists", "del-br", bridgeName)
}

// --- Host filesystem helpers (via driver pod) ---

func DirExists(ctx context.Context, nodeName, path string) (bool, error) {
	out, err := DriverPodExec(ctx, nodeName,
		"sh", "-c", `test -d "$1" && echo present || echo absent`, "dir-exists", path)
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(out) {
	case "present":
		return true, nil
	case "absent":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected dir probe output for %s on %s: %q", path, nodeName, out)
	}
}

func statOwnership(ctx context.Context, nodeName, path string) (uid, gid string) {
	GinkgoHelper()
	out, err := DriverPodExec(ctx, nodeName, "stat", "-c", "%u %g", path)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "stat %s on %s", path, nodeName)
	parts := strings.Fields(out)
	ExpectWithOffset(1, parts).To(HaveLen(2), "unexpected stat output: %q", out)
	return parts[0], parts[1]
}

func hasACLEntry(ctx context.Context, nodeName, path, entry string) bool {
	out, err := DriverPodExec(ctx, nodeName, "getfacl", path)
	if err != nil {
		return false
	}
	return strings.Contains(out, entry)
}

// --- OvsDpdkConfig driver-observed configuration barrier ---

func driverObservedConfigState(ctx context.Context, nodeName string) (string, error) {
	podName, err := DriverPodOnNode(ctx, nodeName)
	if err != nil {
		return "", err
	}
	logs, err := KubectlLogs(ctx, DriverNamespace, podName)
	if err != nil {
		return "", err
	}
	state := ""
	for _, line := range strings.Split(logs, "\n") {
		switch {
		case strings.Contains(line, `"Config updated"`):
			if i := strings.Index(line, "config="); i >= 0 {
				state = line[i:]
			}
		case strings.Contains(line, "clearing config"):
			state = ""
		}
	}
	return state, nil
}

// Matches the latest observed state, not mere line presence, so a
// restoration cannot pass on a stale log line.
func waitDriverConfigObserved(ctx context.Context, marker string) {
	GinkgoHelper()
	EventuallyWithOffset(1, func(g Gomega) {
		for _, node := range Workers {
			state, err := driverObservedConfigState(ctx, node)
			g.Expect(err).NotTo(HaveOccurred(), "read driver logs on %s", node)
			g.Expect(state).To(ContainSubstring(marker),
				"driver on %s still holds a different vhost-user configuration, expected %s", node, marker)
		}
	}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

func applyOvsDpdkConfigObserved(ctx context.Context, data ovsDpdkConfigData) {
	GinkgoHelper()
	manifest := MustRenderManifest("ovsdpdk-config.yaml.tmpl", data)
	ApplyYAML(manifest)
	marker, err := driverConfigMarker(manifest)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "render config marker")
	waitDriverConfigObserved(ctx, marker)
}

func deleteOvsDpdkConfigObserved(ctx context.Context) {
	GinkgoHelper()
	RunKubectl("delete", "ovsdpdkconfig", "default", "--ignore-not-found")
	EventuallyWithOffset(1, func(g Gomega) {
		for _, node := range Workers {
			state, err := driverObservedConfigState(ctx, node)
			g.Expect(err).NotTo(HaveOccurred(), "read driver logs on %s", node)
			g.Expect(state).To(BeEmpty(),
				"driver on %s still holds a vhost-user configuration, expected none", node)
		}
	}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

	// Corner case: the driver logs "clearing config" just before clearConfig()
	// runs; reconciles are serial, so a reconcile of an ignored config name
	// proves the delete completed.
	barrierName := fmt.Sprintf("e2e-clear-barrier-%d", time.Now().Unix())
	barrier := defaultOvsDpdkConfigData()
	barrier.Name = barrierName
	ApplyYAML(MustRenderManifest("ovsdpdk-config.yaml.tmpl", barrier))
	DeferCleanup(RunKubectl, "delete", "ovsdpdkconfig", barrierName, "--ignore-not-found")
	waitDriverLogLine(ctx, `"OvsDpdkConfig has unexpected name"`, barrierName)
}

func waitDriverLogLine(ctx context.Context, parts ...string) {
	GinkgoHelper()
	EventuallyWithOffset(1, func(g Gomega) {
		for _, node := range Workers {
			podName, err := DriverPodOnNode(ctx, node)
			g.Expect(err).NotTo(HaveOccurred())
			logs, err := KubectlLogs(ctx, DriverNamespace, podName)
			g.Expect(err).NotTo(HaveOccurred(), "read driver logs on %s", node)
			found := false
			for _, line := range strings.Split(logs, "\n") {
				matches := true
				for _, p := range parts {
					matches = matches && strings.Contains(line, p)
				}
				found = found || matches
			}
			g.Expect(found).To(BeTrue(), "driver on %s has not logged %v yet", node, parts)
		}
	}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

func restoreDefaultOvsDpdkConfig() {
	GinkgoHelper()
	DeferCleanup(func() {
		applyOvsDpdkConfigObserved(context.Background(), defaultOvsDpdkConfigData())
	})
}

// Mirrors VhostUserSpec's field order and json tags — its JSON rendering
// must match the driver's "Config updated" log line byte for byte.
type driverVhostUserSpec struct {
	ContainerRootPath string          `json:"containerRootPath,omitempty"`
	User              json.RawMessage `json:"user"`
	Group             json.RawMessage `json:"group"`
	SelinuxLabel      *string         `json:"selinuxLabel,omitempty"`
	ACLUsers          []string        `json:"aclUsers,omitempty"`
}

// driverConfigMarker parses the rendered manifest itself, staying in sync
// with template defaults and numeric ID vs name encoding.
func driverConfigMarker(manifest string) (string, error) {
	var doc struct {
		Spec struct {
			VhostUser driverVhostUserSpec `json:"vhostUser"`
		} `json:"spec"`
	}
	if err := sigsyaml.Unmarshal([]byte(manifest), &doc); err != nil {
		return "", fmt.Errorf("parse OvsDpdkConfig manifest: %w", err)
	}
	raw, err := json.Marshal(doc.Spec.VhostUser)
	if err != nil {
		return "", fmt.Errorf("render vhost-user spec: %w", err)
	}
	return "config=" + string(raw), nil
}

// --- Pod helpers ---

func WaitForPodRunning(ctx context.Context, namespace, name string) *corev1.Pod {
	GinkgoHelper()
	var pod *corev1.Pod
	EventuallyWithOffset(1, func(g Gomega) {
		p, err := CS.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		// Fail fast on terminal states.
		g.Expect(p.Status.Phase).NotTo(Equal(corev1.PodFailed), "pod %s failed", name)
		if p.Status.Phase != corev1.PodRunning {
			// Log why the pod is not running yet for diagnostics.
			events, _ := CS.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
				FieldSelector: "involvedObject.name=" + name + ",involvedObject.kind=Pod",
			})
			if events != nil {
				for _, ev := range events.Items {
					GinkgoWriter.Printf("[wait] pod %s: %s: %s\n", name, ev.Reason, ev.Message)
				}
			}
		}
		g.Expect(p.Status.Phase).To(Equal(corev1.PodRunning), "pod %s phase", name)
		pod = p
	}).WithTimeout(90 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
	return pod
}

func deletePodAndWait(ctx context.Context, namespace, name string) {
	GinkgoHelper()
	_ = CS.CoreV1().Pods(namespace).Delete(ctx, name, metav1.DeleteOptions{})
	EventuallyWithOffset(1, func(g Gomega) {
		p, err := CS.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return // pod is gone — success
		}
		if p.DeletionTimestamp != nil {
			// Check for DRA unprepare failures in pod events.
			events, _ := CS.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
				FieldSelector: "involvedObject.name=" + name + ",involvedObject.kind=Pod",
			})
			if events != nil {
				for _, ev := range events.Items {
					if strings.Contains(ev.Reason, "FailedUnprepareDynamicResources") ||
						strings.Contains(ev.Reason, "FailedPrepareDynamicResources") {
						GinkgoWriter.Printf("[ERROR] pod %s: %s: %s\n", name, ev.Reason, ev.Message)
					}
				}
			}
			GinkgoWriter.Printf("[wait] pod %s still terminating (phase=%s)\n", name, p.Status.Phase)
		}
		g.Expect(err).To(HaveOccurred(), "pod %s still exists (phase=%s)", name, p.Status.Phase)
	}).WithTimeout(120 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

// --- High-level spec setup helpers ---

// renderBridgePolicy renders an OvsDpdkResourcePolicy manifest
func renderBridgePolicy(name, node string, bridges []string, mtu int) string {
	data := PolicyData{Name: name, NodeNames: []string{node}, Bridges: bridges}
	if mtu > 0 {
		data.Mtu = IntPtr(mtu)
	}
	return MustRenderManifest("policy.yaml.tmpl", data)
}

// WaitForDeviceInSlice polls until the named device appears in the
// ResourceSlices for the given node.
func WaitForDeviceInSlice(ctx context.Context, nodeName, deviceName string) {
	GinkgoHelper()
	EventuallyWithOffset(1, func(g Gomega) {
		nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(deviceNamesFromSlices(nodeSlices)).To(ContainElement(deviceName))
	}).WithTimeout(60 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
}

// WaitForDevice variation to check the slice's MTU
func WaitForDeviceMtuInSlice(ctx context.Context, nodeName, deviceName string, mtu int) {
	GinkgoHelper()
	attrKey := resourceapi.QualifiedName(DriverName + "/mtu")
	EventuallyWithOffset(1, func(g Gomega) {
		nodeSlices, err := ResourceSlicesForNode(ctx, nodeName)
		g.Expect(err).NotTo(HaveOccurred())
		found := false
		for _, s := range nodeSlices {
			for _, d := range s.Spec.Devices {
				if d.Name != deviceName {
					continue
				}
				if attr, ok := d.Attributes[attrKey]; ok && attr.IntValue != nil && *attr.IntValue == int64(mtu) {
					found = true
				}
			}
		}
		g.Expect(found).To(BeTrue(),
			"device %s with mtu %d not found in ResourceSlices for node %s", deviceName, mtu, nodeName)
	}).WithTimeout(60 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
}

// waitForDevicesInSlice waits for every one of bridges to appear in node's
// ResourceSlices.
func waitForDevicesInSlice(ctx context.Context, node string, bridges ...string) {
	GinkgoHelper()
	for _, b := range bridges {
		WaitForDeviceInSlice(ctx, node, b)
	}
}

// applyPolicy renders and applies an OvsDpdkResourcePolicy ("<base>-policy")
// advertising bridges on node, then blocks until each bridge appears in that
// node's ResourceSlices. The policy is removed via DeferCleanup on scope exit.
func applyPolicy(ctx context.Context, base, node string, bridges ...string) {
	GinkgoHelper()
	ApplyAndCleanup(renderBridgePolicy(base+"-policy", node, bridges, 0))
	waitForDevicesInSlice(ctx, node, bridges...)
}

// applyClaimAndPod renders and applies a claim ("<base>-claim") and a pod
// ("<base>-pod") bound to it, without waiting — for negative-path specs that
// assert the pod never becomes Running (see expectPrepareRejected). The caller
// fills only the claim's distinguishing fields; Name/Namespace come from base.
// Both objects are removed via DeferCleanup on scope exit.
func applyClaimAndPod(base string, c ClaimData) {
	GinkgoHelper()
	c.Name = base + "-claim"
	c.Namespace = TestNamespace
	ApplyAndCleanup(MustRenderManifest("claim.yaml.tmpl", c))
	ApplyAndCleanup(MustRenderManifest("pod.yaml.tmpl",
		podData{Name: base + "-pod", Namespace: TestNamespace, ClaimName: c.Name}))
}

// ApplyClaimPod is applyClaimAndPod plus a wait for the pod to reach Running.
// It returns the running pod and the generated claim's UID — the two values a
// happy-path spec almost always needs next (e.g. to locate the OVS port).
func ApplyClaimPod(ctx context.Context, base string, c ClaimData) (*corev1.Pod, string) {
	GinkgoHelper()
	applyClaimAndPod(base, c)
	pod := WaitForPodRunning(ctx, TestNamespace, base+"-pod")
	return pod, claimUIDByName(ctx, base+"-claim")
}

// claimUIDByName returns the UID of the named ResourceClaim.
func claimUIDByName(ctx context.Context, name string) string {
	GinkgoHelper()
	c, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, name, metav1.GetOptions{})
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "get claim %s", name)
	return string(c.UID)
}

// --- Not-running pod assertions ---

// Failure messages to capture pod not-running issues
var unrelatedFailures = []string{
	"Insufficient cpu",
	"Insufficient memory",
	"Insufficient hugepages",
	"node(s) didn't match Pod's node affinity/selector",
	"ErrImagePull",
	"ImagePullBackOff",
	"InvalidImageName",
	"CreateContainerConfigError",
	"CreateContainerError",
	"CrashLoopBackOff",
	"RunContainerError",
}

// expectNoUnrelatedFailure fails when detail mentions a blocker that has
// nothing to do with the tested configuration. what names the pod/stage for
// the failure message.
func expectNoUnrelatedFailure(what, detail string) {
	GinkgoHelper()
	for _, f := range unrelatedFailures {
		Expect(detail).NotTo(ContainSubstring(f),
			"%s is blocked by an unrelated cluster problem, not by the configuration under test:\n%s", what, detail)
	}
}

// --- Rejection matchers ---
// functions to help with the rejection identification
func claimUnallocatable() types.GomegaMatcher {
	return SatisfyAny(
		ContainSubstring("cannot allocate all claims"),
		MatchRegexp(`(?i)resourceclaim|resource claim|device`),
	)
}

func invalidVlanRejection(value string) types.GomegaMatcher {
	return SatisfyAll(
		MatchRegexp(`(?i)vlan`),
		SatisfyAny(
			ContainSubstring(value),
			MatchRegexp(`(?i)(invalid|out of range|must be|range|4095)`),
		),
	)
}

func podEventMessages(ctx context.Context, namespace, name, reason string) []string {
	events, err := CS.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + name + ",involvedObject.kind=Pod",
	})
	if err != nil {
		return nil
	}
	var msgs []string
	for _, ev := range events.Items {
		if reason == "" {
			msgs = append(msgs, ev.Reason+": "+ev.Message)
			continue
		}
		if strings.Contains(ev.Reason, reason) {
			msgs = append(msgs, ev.Message)
		}
	}
	return msgs
}

func logPodState(ctx context.Context, namespace, name string) {
	p, err := CS.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		GinkgoWriter.Printf("[pod %s] get failed: %v\n", name, err)
		return
	}
	GinkgoWriter.Printf("[pod %s] phase=%s node=%q\n", name, p.Status.Phase, p.Spec.NodeName)
	for _, c := range p.Status.Conditions {
		GinkgoWriter.Printf("[pod %s] %s=%s reason=%q: %s\n", name, c.Type, c.Status, c.Reason, c.Message)
	}
	for _, m := range podEventMessages(ctx, namespace, name, "") {
		GinkgoWriter.Printf("[pod %s] event %s\n", name, m)
	}
}

func podScheduledCondition(p *corev1.Pod) *corev1.PodCondition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == corev1.PodScheduled {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

func expectNoOvsPortsForClaim(ctx context.Context, claimUID string, nodes ...string) {
	GinkgoHelper()
	for _, node := range nodes {
		ports, err := ovsPortsForClaim(ctx, node, claimUID)
		Expect(err).NotTo(HaveOccurred(), "list OVS ports for claim %s on %s", claimUID, node)
		Expect(ports).To(BeEmpty(), "claim %s was rejected but left OVS ports on %s: %v", claimUID, node, ports)
	}
}

// expectClaimUnschedulable asserts the pod stays Pending *because the
// scheduler could not allocate claimName* — the expected outcome when a claim
// asks for a device no ResourceSlice offers, or for a DeviceClass that does
// not exist.
func expectClaimUnschedulable(ctx context.Context, podName, claimName string, msgMatchers ...types.GomegaMatcher) {
	GinkgoHelper()
	DeferCleanup(logPodState, context.Background(), TestNamespace, podName)

	var condMsg string
	Eventually(func(g Gomega) {
		p, err := CS.CoreV1().Pods(TestNamespace).Get(ctx, podName, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p.Spec.NodeName).To(BeEmpty(),
			"pod %s was scheduled onto %s, so the scheduler did allocate the claim", podName, p.Spec.NodeName)
		cond := podScheduledCondition(p)
		g.Expect(cond).NotTo(BeNil(), "pod %s has no PodScheduled condition yet", podName)
		g.Expect(cond.Status).To(Equal(corev1.ConditionFalse), "pod %s was scheduled", podName)
		g.Expect(cond.Reason).To(Equal(corev1.PodReasonUnschedulable),
			"pod %s is Pending with reason %q, not because it is unschedulable", podName, cond.Reason)
		condMsg = cond.Message
	}).WithTimeout(60 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

	detail := strings.Join(append([]string{condMsg},
		podEventMessages(ctx, TestNamespace, podName, "FailedScheduling")...), "\n")
	expectNoUnrelatedFailure("pod "+podName, detail)
	for _, m := range msgMatchers {
		Expect(detail).To(m, "pod %s is unschedulable for another reason than the one under test:\n%s", podName, detail)
	}

	claim, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "get claim %s", claimName)
	Expect(claim.Status.Allocation).To(BeNil(), "claim %s was allocated despite the pod being unschedulable", claimName)

	// The state must hold: a pod that is scheduled a moment later would mean
	// the spec merely raced the scheduler.
	Consistently(func(g Gomega) {
		p, err := CS.CoreV1().Pods(TestNamespace).Get(ctx, podName, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p.Status.Phase).To(Equal(corev1.PodPending), "pod %s left Pending", podName)
		g.Expect(p.Spec.NodeName).To(BeEmpty(), "pod %s was scheduled onto %s", podName, p.Spec.NodeName)
	}).WithTimeout(20 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

	expectNoOvsPortsForClaim(ctx, string(claim.UID), Workers...)
}

func expectPrepareRejected(ctx context.Context, podName, claimName string, msgMatchers ...types.GomegaMatcher) {
	GinkgoHelper()
	DeferCleanup(logPodState, context.Background(), TestNamespace, podName)
	// Matchers are polled: the barrier's failures may precede the real one.
	var nodeName, detail string
	Eventually(func(g Gomega) {
		p, err := CS.CoreV1().Pods(TestNamespace).Get(ctx, podName, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p.Spec.NodeName).NotTo(BeEmpty(),
			"pod %s was never scheduled, so the driver never saw claim %s", podName, claimName)
		nodeName = p.Spec.NodeName
		msgs := podEventMessages(ctx, TestNamespace, podName, "FailedPrepareDynamicResources")
		g.Expect(msgs).NotTo(BeEmpty(), "kubelet reported no prepare failure for pod %s", podName)
		detail = strings.Join(msgs, "\n")
		for _, m := range msgMatchers {
			g.Expect(detail).To(m, "prepare failed for another reason than the one under test:\n%s", detail)
		}
	}).WithTimeout(120 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

	// The event only quotes the driver's gRPC error, which does not name the
	// claim, so the failure is tied to claimName from the claim's side: the
	// claim is reserved for this pod, so the NodePrepareResources call the
	// kubelet made for it is the one that failed.
	claim, err := CS.ResourceV1().ResourceClaims(TestNamespace).Get(ctx, claimName, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "get claim %s", claimName)
	Expect(claim.Status.ReservedFor).To(ContainElement(HaveField("Name", podName)),
		"claim %s is not reserved for pod %s, so its prepare failure is about another consumer: %+v",
		claimName, podName, claim.Status.ReservedFor)
	expectNoUnrelatedFailure("pod "+podName, detail)

	// The pod must stay blocked, and stay blocked on prepare: no container may
	// start, and none may be waiting on an image or runtime problem instead.
	Consistently(func(g Gomega) {
		p, err := CS.CoreV1().Pods(TestNamespace).Get(ctx, podName, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p.Status.Phase).To(Equal(corev1.PodPending), "pod %s left Pending", podName)
		for _, st := range p.Status.ContainerStatuses {
			g.Expect(st.State.Running).To(BeNil(), "container %s started despite the rejected claim", st.Name)
			if w := st.State.Waiting; w != nil {
				g.Expect(w.Reason).NotTo(BeElementOf(unrelatedFailures),
					"container %s is waiting on %s, an unrelated failure: %s", st.Name, w.Reason, w.Message)
			}
		}
	}).WithTimeout(20 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

	expectNoOvsPortsForClaim(ctx, string(claim.UID), nodeName)
}

// --- DRA driver DaemonSet helpers ---

// restartDriverOnNode deletes the driver pod on the given node and waits for
// the DaemonSet to recreate it with a new Running pod.
func restartDriverOnNode(ctx context.Context, nodeName string) {
	GinkgoHelper()

	oldPodName, err := DriverPodOnNode(ctx, nodeName)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "find driver pod on %s", nodeName)

	err = CS.CoreV1().Pods(DriverNamespace).Delete(ctx, oldPodName, metav1.DeleteOptions{})
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "delete driver pod %s", oldPodName)

	EventuallyWithOffset(1, func(g Gomega) {
		pods, err := CS.CoreV1().Pods(DriverNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: "app=dra-driver-ovsdpdk",
			FieldSelector: "spec.nodeName=" + nodeName,
		})
		g.Expect(err).NotTo(HaveOccurred())
		var found bool
		for _, p := range pods.Items {
			if p.Name != oldPodName && p.Status.Phase == corev1.PodRunning {
				found = true
			}
		}
		g.Expect(found).To(BeTrue(), "new driver pod not yet Running on %s", nodeName)
	}).WithTimeout(120 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

// applyOVSDaemonSet applies the OVS daemonset manifest with the image from
// OVS_IMAGE, hugepages patch included, the way the deploy-ovs target does.
func applyOVSDaemonSet(ctx context.Context) {
	GinkgoHelper()
	raw, err := ReadManifest("ovs-files/ovs-daemonset.yaml")
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "read ovs-daemonset.yaml")
	ApplyYAML(strings.ReplaceAll(string(raw), "OVS_IMAGE_PLACEHOLDER", OvsImage))

	if !ovsHugepagesEnabled(ctx) {
		return
	}
	patch, err := ReadManifest("ovs-files/ovs-daemonset-hugepages.json")
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "read ovs-daemonset-hugepages.json")
	_, err = CS.AppsV1().DaemonSets(DriverNamespace).Patch(ctx, "ovs",
		k8stypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "patch OVS daemonset with hugepages")
}

// ovsHugepagesEnabled reads OVS_HUGEPAGES back from the ConfigMap deploy-ovs
// wrote it to. The per-node "<node>_HUGEPAGES" form has no bearing here: the
// patch is on the DaemonSet.
func ovsHugepagesEnabled(ctx context.Context) bool {
	cm, err := CS.CoreV1().ConfigMaps(DriverNamespace).Get(ctx, "ovs-config", metav1.GetOptions{})
	if err != nil {
		return false
	}
	on, _ := strconv.ParseBool(strings.TrimSpace(cm.Data["HUGEPAGES"]))
	return on
}

const (
	DriverAppLabel = "app=dra-driver-ovsdpdk"
	OvsAppLabel    = "app=ovs"
)

// stopOVSDaemonSet deletes the OVS DaemonSet and waits for all OVS pods to be gone.
func stopOVSDaemonSet(ctx context.Context) {
	GinkgoHelper()

	err := CS.AppsV1().DaemonSets(DriverNamespace).Delete(ctx, "ovs", metav1.DeleteOptions{})
	if err != nil {
		GinkgoWriter.Printf("[stopOVS] Warning: failed to delete OVS daemonset: %v\n", err)
	}

	EventuallyWithOffset(1, func(g Gomega) {
		pods, err := CS.CoreV1().Pods(DriverNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: OvsAppLabel,
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(pods.Items).To(BeEmpty(), "OVS pods still exist")
	}).WithTimeout(120 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

// startOVSDaemonSet recreates the OVS DaemonSet by applying the manifest and waits for pods to be Running.
func startOVSDaemonSet(ctx context.Context) {
	GinkgoHelper()

	if OvsImage == "" {
		Fail("OVS_IMAGE environment variable must be set to start OVS daemonset")
	}

	applyOVSDaemonSet(ctx)

	EventuallyWithOffset(1, func(g Gomega) {
		pods, err := CS.CoreV1().Pods(DriverNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: OvsAppLabel,
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(len(pods.Items)).To(BeNumerically(">=", 2), "expected at least 2 OVS pods")

		for _, p := range pods.Items {
			g.Expect(p.Status.Phase).To(Equal(corev1.PodRunning), "OVS pod %s not Running", p.Name)
		}
	}).WithTimeout(120 * time.Second).WithPolling(3 * time.Second).Should(Succeed())

	ensureNodeBridges(ctx)
}

// waitForResourceSlicesEmpty waits for all ResourceSlices on a node to have no devices.
func waitForResourceSlicesEmpty(ctx context.Context, nodeName string) {
	GinkgoHelper()
	EventuallyWithOffset(1, func(g Gomega) {
		slices, err := ResourceSlicesForNode(ctx, nodeName)
		g.Expect(err).NotTo(HaveOccurred())

		totalDevices := 0
		for _, s := range slices {
			totalDevices += len(s.Spec.Devices)
		}
		g.Expect(totalDevices).To(Equal(0), "ResourceSlices for node %s still have %d devices", nodeName, totalDevices)
	}).WithTimeout(90 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

// restartDriverDaemonSet deletes all driver pods and waits for the DaemonSet to recreate them.
func restartDriverDaemonSet(ctx context.Context) {
	GinkgoHelper()

	pods, err := CS.CoreV1().Pods(DriverNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: DriverAppLabel,
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())

	oldPodNames := make(map[string]bool)
	for _, p := range pods.Items {
		oldPodNames[p.Name] = true
		err = CS.CoreV1().Pods(DriverNamespace).Delete(ctx, p.Name, metav1.DeleteOptions{})
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), "delete driver pod %s", p.Name)
	}

	EventuallyWithOffset(1, func(g Gomega) {
		pods, err := CS.CoreV1().Pods(DriverNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: DriverAppLabel,
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(len(pods.Items)).To(BeNumerically(">=", 2), "expected at least 2 driver pods")

		for _, p := range pods.Items {
			if oldPodNames[p.Name] {
				g.Expect(false).To(BeTrue(), "old driver pod %s still exists", p.Name)
			}
			g.Expect(p.Status.Phase).To(Equal(corev1.PodRunning), "new driver pod %s not Running", p.Name)
		}
	}).WithTimeout(120 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
}

// freezeDriverPod SIGSTOPs the driver on nodeName and waits for state T.
// Found by command line, not PID — the pod runs hostPID, so PID 1 is the
// host's init. Frozen = registered but prepare-less: kubelet wipes slices
// only 30s after deregistration, and prepares time out until resumed.
func freezeDriverPod(ctx context.Context, nodeName string) {
	GinkgoHelper()
	signalDriverProcess(ctx, nodeName, "-STOP", true, 2)
}

// unfreezeDriverPod resumes a frozen driver and waits for it to leave state T.
func unfreezeDriverPod(ctx context.Context, nodeName string) {
	GinkgoHelper()
	signalDriverProcess(ctx, nodeName, "-CONT", false, 2)
}

// signalDriverProcess sends signal to the driver process of nodeName,
// found by scanning /proc for its command line, and waits for it to reach
// (wantStopped) or leave state T. off is the Gomega offset.
func signalDriverProcess(ctx context.Context, nodeName, signal string, wantStopped bool, off int) {
	GinkgoHelper()
	test := `[ "$s" = "T" ]`
	if !wantStopped {
		test = `[ "$s" != "T" ]`
	}
	script := `p=""; for d in /proc/[0-9]*; do c=$(tr '\0' ' ' < "$d/cmdline" 2>/dev/null); ` +
		`case "$c" in "/usr/bin/dra-driver-ovsdpdk"*) p="${d#/proc/}";; esac; done; ` +
		`test -n "$p" || { echo "driver process not found"; exit 1; }; ` +
		`kill ` + signal + ` "$p"; ` +
		`for i in 1 2 3 4 5; do s=$(awk '{print $3}' /proc/$p/stat); ` +
		test + ` && { echo "driver pid $p state $s"; exit 0; }; sleep 0.2; done; ` +
		`echo "driver pid $p stuck in state $s"; exit 1`
	out, err := DriverPodExec(ctx, nodeName, "sh", "-c", script)
	ExpectWithOffset(off, err).NotTo(HaveOccurred(),
		"signal %s to driver on %s: %s", signal, nodeName, out)
}
