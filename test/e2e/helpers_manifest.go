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
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"text/template"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// --- Template rendering ---

func renderManifest(name string, data any) (string, error) {
	raw, err := ReadManifest(name)
	if err != nil {
		return "", fmt.Errorf("read template %s: %w", name, err)
	}
	tmpl, err := template.New(name).Parse(string(raw))
	if err != nil {
		return "", fmt.Errorf("parse template %s: %w", name, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("execute template %s: %w", name, err)
	}
	return buf.String(), nil
}

func MustRenderManifest(name string, data any) string {
	s, err := renderManifest(name, data)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "render %s", name)
	return s
}

// --- Template data types ---

// ClaimData renders claim.yaml.tmpl. Count, Vlan, MaxRate/Burst and
// ApplyToAll are all optional — a zero-value ClaimData renders a plain
// single-request claim with no config block.
//
// Vlan and MaxRate are pointers (rather than plain int/uint32) so that an
// explicit zero value can be distinguished from "not configured": Go
// templates treat a non-nil pointer as truthy even when it points at the
// zero value, which lets tests exercise "vlan 0" or "max_rate 0" (meaning
// unlimited) as distinct from omitting the field entirely. Burst has no
// such case in practice (0 always means "not set") so it stays a plain
// uint32.
type ClaimData struct {
	Name, Namespace, BridgeName string
	Count                       int     // 0 omits the count field (defaults to 1)
	Vlan                        *int    // nil omits vlan from the config block
	MaxRate                     *uint32 // nil omits max_rate from the policing block
	Burst                       uint32  // 0 omits burst from the policing block
	ApplyToAll                  bool    // omit the config entry's "requests" list

	ConfigKind, ConfigAPIVersion string
}

// HasPolicing reports whether the rendered claim needs a policing block.
func (c ClaimData) HasPolicing() bool {
	return c.MaxRate != nil || c.Burst != 0
}

// HasConfig reports whether the rendered claim needs a config block at all.
func (c ClaimData) HasConfig() bool {
	return c.Vlan != nil || c.HasPolicing() || c.ConfigKind != "" || c.ConfigAPIVersion != ""
}

type unknownClassClaimData struct {
	Name, Namespace, DeviceClassName string
}

// podData renders pod.yaml.tmpl. NodeSelector, TopologyResource and
// SchedulingGates are optional. There is deliberately no NodeName field:
// every pod rendered from this template consumes a ResourceClaim, and
// setting spec.nodeName would bypass the scheduler, leaving the claim
// unallocated. Pin a pod to a node with NodeSelector instead, so the
// scheduler can allocate and reserve the claim.
type podData struct {
	Name, Namespace, ClaimName string
	NodeSelector               map[string]string
	TopologyResource           string
	SchedulingGates            []string
}

type ovsDpdkConfigData struct {
	Name, SelinuxLabel, User, Group, ContainerRootPath string
	ACLUsers                                           []string
}

func defaultOvsDpdkConfigData() ovsDpdkConfigData {
	return ovsDpdkConfigData{
		Name:         "default",
		SelinuxLabel: Plat.SelinuxLabel,
		User:         Plat.ConfigUser,
		Group:        Plat.ConfigGroup,
		ACLUsers:     []string{Plat.ConfigACLUser},
	}
}

type multiClaimPodData struct {
	Name, Namespace string
	ClaimNames      []string
}

type multiRequestClaimData struct {
	Name, Namespace, BridgeName string
	Ports                       []string
}

// PolicyData renders policy.yaml.tmpl. Mtu and TopologyResource are
// optional and apply to every bridge in Bridges (in practice only ever
// used with a single bridge).
type PolicyData struct {
	Name             string
	NodeNames        []string
	Bridges          []string
	Mtu              *int
	TopologyResource string
}

type claimTemplatePodData struct {
	Name, Namespace, PodClaimName, TemplateName string
}

type requestBridgePair struct {
	Name, BridgeName string
}

type multiBridgeClaimData struct {
	Name, Namespace string
	Requests        []requestBridgePair
}

type vlanOverrideClaimData struct {
	Name, Namespace, BridgeName string
	SpecificVlan, GlobalVlan    int
}

// IntPtr returns a pointer to v, useful for optional *int template fields
// where the zero value is a meaningful, non-omitted setting (e.g. vlan 0).
func IntPtr(v int) *int { return &v }

// Uint32Ptr returns a pointer to v, useful for optional *uint32 template
// fields where the zero value is a meaningful, non-omitted setting (e.g.
// max_rate 0, meaning unlimited).
func Uint32Ptr(v uint32) *uint32 { return &v }

// --- kubectl manifests ---

// This takes the KUBECTL env var when set, "kubectl" from PATH
// otherwise.
var Kubectl = cmp.Or(strings.TrimSpace(os.Getenv("KUBECTL")), "kubectl")

// ApplyManifest applies a static YAML file from manifests/.
func ApplyManifest(name string) {
	GinkgoHelper()
	raw, err := ReadManifest(name)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "read %s", name)
	runKubectlStdin(string(raw), "apply", "-f", "-")
}

// DeleteManifest deletes a static YAML file from manifests/ (ignores not-found).
func DeleteManifest(name string) {
	GinkgoHelper()
	raw, err := ReadManifest(name)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "read %s", name)
	runKubectlStdin(string(raw), "delete", "--ignore-not-found", "-f", "-")
}

// ApplyYAML applies a rendered YAML string via kubectl.
func ApplyYAML(manifest string) {
	GinkgoHelper()
	runKubectlStdin(manifest, "apply", "-f", "-")
}

// DeleteYAML deletes resources described by a rendered YAML string and waits
// for them to be fully removed (finalizers included).  The 30s timeout ensures
// we detect stuck unprepare rather than hanging indefinitely.
func DeleteYAML(manifest string) {
	GinkgoHelper()
	runKubectlStdin(manifest, "delete", "--ignore-not-found", "--timeout=30s", "-f", "-")
}

// tryApplyYAML applies a rendered YAML string and returns an error instead of
// failing the test.  Use for tests that expect the API server to reject input.
func tryApplyYAML(manifest string) error {
	allArgs := []string{"--kubeconfig", Kubeconfig, "apply", "-f", "-"}
	cmd := exec.Command(Kubectl, allArgs...)
	cmd.Stdin = strings.NewReader(manifest)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// expectApplyRejected applies a manifest the API server is expected to reject
// and asserts that the rejection is strictly the tested one.
func expectApplyRejected(manifest string, matchers ...types.GomegaMatcher) {
	GinkgoHelper()
	err := tryApplyYAML(manifest)
	Expect(err).To(HaveOccurred(), "expected the API server to reject:\n%s", manifest)

	msg := err.Error()
	Expect(msg).To(
		SatisfyAny(ContainSubstring("is invalid"), ContainSubstring("error validating")),
		"expected a schema validation rejection, got another kind of failure:\n%s", msg)
	for _, m := range matchers {
		Expect(msg).To(m, "rejection is not the validation failure under test:\n%s", msg)
	}
}

// ApplyAndCleanup applies a rendered YAML string and registers DeferCleanup
// to delete it when the current test/suite scope exits.
func ApplyAndCleanup(manifest string) {
	GinkgoHelper()
	ApplyYAML(manifest)
	DeferCleanup(DeleteYAML, manifest)
}

func RunKubectl(args ...string) {
	GinkgoHelper()
	allArgs := append([]string{"--kubeconfig", Kubeconfig}, args...)
	out, err := exec.Command(Kubectl, allArgs...).CombinedOutput()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "kubectl %v:\n%s", args, out)
}

// releaseSchedulingGate lets the scheduler place podName by removing its
// scheduling gates.
func releaseSchedulingGate(podName string) {
	GinkgoHelper()
	RunKubectl("-n", TestNamespace, "patch", "pod", podName,
		"--type=json", "--patch", `[{"op": "remove", "path": "/spec/schedulingGates"}]`)
}

func runKubectlStdin(stdin string, args ...string) {
	GinkgoHelper()
	allArgs := append([]string{"--kubeconfig", Kubeconfig}, args...)
	cmd := exec.Command(Kubectl, allArgs...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "kubectl %v:\n%s", args, out)
}

// --- kubectl exec helpers ---

// KubectlExec runs a command inside a pod.  If container is empty, the
// default container is used.
func KubectlExec(ctx context.Context, namespace, podName, container string, args ...string) (string, error) {
	kubectlArgs := []string{"--kubeconfig", Kubeconfig, "-n", namespace, "exec"}
	if container != "" {
		kubectlArgs = append(kubectlArgs, "-c", container)
	}
	kubectlArgs = append(kubectlArgs, podName, "--")
	kubectlArgs = append(kubectlArgs, args...)

	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, Kubectl, kubectlArgs...)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("kubectl exec %s %v: %w\n%s", podName, args, err, errOut.String())
	}
	return strings.TrimSpace(out.String()), nil
}

// KubectlLogs returns the current logs of a pod's default container.
func KubectlLogs(ctx context.Context, namespace, podName string) (string, error) {
	kubectlArgs := []string{"--kubeconfig", Kubeconfig, "-n", namespace, "logs", podName}

	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, Kubectl, kubectlArgs...)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("kubectl logs %s: %w\n%s", podName, err, errOut.String())
	}
	return out.String(), nil
}

// DriverPodExec runs a command inside the driver pod on nodeName.
// As driver runs as hostNetwork, it consume node's info as well
func DriverPodExec(ctx context.Context, nodeName string, args ...string) (string, error) {
	podName, err := DriverPodOnNode(ctx, nodeName)
	if err != nil {
		return "", err
	}
	return KubectlExec(ctx, DriverNamespace, podName, "", args...)
}

func DriverPodOnNode(ctx context.Context, nodeName string) (string, error) {
	pods, err := CS.CoreV1().Pods(DriverNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=dra-driver-ovsdpdk",
		FieldSelector: "spec.nodeName=" + nodeName,
	})
	if err != nil {
		return "", fmt.Errorf("list driver pods on %s: %w", nodeName, err)
	}
	if len(pods.Items) == 0 {
		return "", fmt.Errorf("no driver pod found on node %s", nodeName)
	}
	return pods.Items[0].Name, nil
}

const (
	ovsVswitchdContainer = "ovs-vswitchd"
	ovsdbContainer       = "ovsdb"
)

// ovsPodExec runs a command inside the ovs-vswitchd container of the OVS pod
// on nodeName.
// Due to function hooks, OvsExec translates the callers to the ovsPodExec in k8s platforms
func ovsPodExec(ctx context.Context, nodeName string, args ...string) (string, error) {
	return ovsPodContainerExec(ctx, nodeName, ovsVswitchdContainer, args...)
}

// ovsPodContainerExec runs a command in one container of the OVS pod on
// nodeName. ovsdbContainer is the one with the node's sysfs writable, so it
// stands in for node access.
func ovsPodContainerExec(ctx context.Context, nodeName, container string, args ...string) (string, error) {
	pods, err := CS.CoreV1().Pods(DriverNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=ovs",
		FieldSelector: "spec.nodeName=" + nodeName,
	})
	if err != nil {
		return "", fmt.Errorf("find OVS pod on %s: %w", nodeName, err)
	}
	if len(pods.Items) == 0 {
		return "", fmt.Errorf("no OVS pod on node %s", nodeName)
	}
	return KubectlExec(ctx, DriverNamespace, pods.Items[0].Name, container, args...)
}
