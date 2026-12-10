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

// Internal, not package e2e_test: the override case has to restore
// manifestLayers, which the suite running in the same binary depends on.

package e2e

import (
	"io/fs"
	"slices"
	"testing"
	"testing/fstest"
)

// The suite reads its manifests from the embedded tree, so a missing or
// misspelled file is an asset problem that should not wait for a cluster.
func TestManifestsAreEmbedded(t *testing.T) {
	for _, name := range []string{
		"deviceclass.yaml",
		"claim.yaml.tmpl",
		"pod.yaml.tmpl",
		"policy.yaml.tmpl",
		"ovsdpdk-config.yaml.tmpl",
		"ovs-files/ovs-daemonset.yaml",
	} {
		raw, err := ReadManifest(name)
		if err != nil {
			t.Errorf("ReadManifest(%q): %v", name, err)
			continue
		}
		if len(raw) == 0 {
			t.Errorf("ReadManifest(%q): empty", name)
		}
	}
}

func TestEveryEmbeddedManifestIsReadable(t *testing.T) {
	err := fs.WalkDir(manifestLayers[len(manifestLayers)-1], ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if _, err := ReadManifest(path); err != nil {
			t.Errorf("ReadManifest(%q): %v", path, err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded manifests: %v", err)
	}
}

func TestAddManifestsTakesPrecedence(t *testing.T) {
	const name = "deviceclass.yaml"

	saved := slices.Clone(manifestLayers)
	t.Cleanup(func() { manifestLayers = saved })

	before, err := ReadManifest(name)
	if err != nil {
		t.Fatalf("baseline ReadManifest(%q): %v", name, err)
	}

	AddManifests(fstest.MapFS{
		name:              &fstest.MapFile{Data: []byte("overridden")},
		"extra-only.yaml": &fstest.MapFile{Data: []byte("added")},
	})

	got, err := ReadManifest(name)
	if err != nil {
		t.Fatalf("ReadManifest(%q) after override: %v", name, err)
	}
	if string(got) != "overridden" {
		t.Errorf("override ignored: got %q, want %q", got, "overridden")
	}
	if string(before) == "overridden" {
		t.Error("baseline was already the override")
	}

	added, err := ReadManifest("extra-only.yaml")
	if err != nil {
		t.Fatalf("added manifest not readable: %v", err)
	}
	if string(added) != "added" {
		t.Errorf("added manifest: got %q, want %q", added, "added")
	}

	if _, err := ReadManifest("does-not-exist.yaml"); err == nil {
		t.Error("expected an error for a manifest in no layer")
	}
}

// The barrier must match the exact JSON klog emits for VhostUserSpec;
// this pins the format so it cannot drift silently.
func TestDriverConfigMarker(t *testing.T) {
	Plat = EnvPlatform()

	for _, tc := range []struct {
		name string
		data ovsDpdkConfigData
		want string
	}{
		{
			name: "default",
			data: defaultOvsDpdkConfigData(),
			want: `config={"containerRootPath":"/var/run/ovsdpdk","user":"openvswitch","group":107,` +
				`"selinuxLabel":"system_u:object_r:container_file_t:s0","aclUsers":["openvswitch"]}`,
		},
		{
			name: "numeric user, omitted optional fields",
			data: ovsDpdkConfigData{Name: "default", User: "2002", Group: "107"},
			want: `config={"containerRootPath":"/var/run/ovsdpdk","user":2002,"group":107}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest, err := renderManifest("ovsdpdk-config.yaml.tmpl", tc.data)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			marker, err := driverConfigMarker(manifest)
			if err != nil {
				t.Fatalf("driverConfigMarker: %v", err)
			}
			if marker != tc.want {
				t.Errorf("marker mismatch:\n got %s\nwant %s", marker, tc.want)
			}
		})
	}
}
