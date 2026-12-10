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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type PlatformConfig struct {
	Bridge0    string
	Bridge1    string
	Bridge2    string
	TopoBridge string

	ACLEntry string

	ConfigUser    string
	ConfigGroup   string
	ConfigACLUser string

	SelinuxLabel string
}

var Plat PlatformConfig

func EnvPlatform() PlatformConfig {
	return PlatformConfig{
		Bridge0:    "br-dpdk0",
		Bridge1:    "br-dpdk1",
		Bridge2:    "br-dpdk2",
		TopoBridge: "br-tdptest",

		ACLEntry: "user:openvswitch",

		ConfigUser:    "openvswitch",
		ConfigGroup:   "107",
		ConfigACLUser: "openvswitch",
		SelinuxLabel:  "system_u:object_r:container_file_t:s0",
	}
}

// This function resolves the uid in the respective platform
func OvsUID(ctx context.Context, nodeName string) string {
	GinkgoHelper()
	out, err := DriverPodExec(ctx, nodeName, "id", "-u", Plat.ConfigUser)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "resolve uid of user %s on %s", Plat.ConfigUser, nodeName)
	uid := strings.TrimSpace(out)
	ExpectWithOffset(1, uid).NotTo(BeEmpty(), "user %s has no uid on %s", Plat.ConfigUser, nodeName)
	return uid
}
