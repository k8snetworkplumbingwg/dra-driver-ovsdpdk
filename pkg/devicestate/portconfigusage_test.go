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

package devicestate

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	dratypes "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/types"
)

var _ = Describe("portConfigUsage", func() {
	ref := dratypes.PortConfigRef{Namespace: "tenant", Name: "tenant-port"}
	other := dratypes.PortConfigRef{Namespace: "tenant", Name: "other-port"}

	var usage *portConfigUsage

	BeforeEach(func() {
		usage = newPortConfigUsage()
	})

	It("reports a port config with no user as unused", func() {
		Expect(usage.inUse(ref)).To(BeFalse())
		Expect(usage.refs()).To(BeEmpty())
	})

	It("calls onFirst only for the first user", func() {
		calls := 0
		onFirst := func() error { calls++; return nil }

		Expect(usage.add(ref, "port0", onFirst)).To(Succeed())
		Expect(usage.add(ref, "port1", onFirst)).To(Succeed())
		Expect(calls).To(Equal(1))
		Expect(usage.inUse(ref)).To(BeTrue())
	})

	It("calls onFirst again for a different port config", func() {
		calls := 0
		onFirst := func() error { calls++; return nil }

		Expect(usage.add(ref, "port0", onFirst)).To(Succeed())
		Expect(usage.add(other, "port1", onFirst)).To(Succeed())
		Expect(calls).To(Equal(2))
		Expect(usage.refs()).To(ConsistOf(ref, other))
	})

	It("does not record the user when onFirst fails", func() {
		err := usage.add(ref, "port0", func() error { return fmt.Errorf("denied") })
		Expect(err).To(MatchError("denied"))
		Expect(usage.inUse(ref)).To(BeFalse())
	})

	It("calls onLast only when the last user goes away", func() {
		calls := 0
		onLast := func() error { calls++; return nil }

		Expect(usage.add(ref, "port0", nil)).To(Succeed())
		Expect(usage.add(ref, "port1", nil)).To(Succeed())

		Expect(usage.remove(ref, "port0", onLast)).To(Succeed())
		Expect(calls).To(Equal(0))
		Expect(usage.inUse(ref)).To(BeTrue())

		Expect(usage.remove(ref, "port1", onLast)).To(Succeed())
		Expect(calls).To(Equal(1))
		Expect(usage.inUse(ref)).To(BeFalse())
	})

	It("ignores the removal of a port that is not a user", func() {
		calls := 0
		Expect(usage.remove(ref, "port0", func() error { calls++; return nil })).To(Succeed())
		Expect(calls).To(Equal(0))
	})

	It("drops the entry even when onLast fails", func() {
		Expect(usage.add(ref, "port0", nil)).To(Succeed())
		err := usage.remove(ref, "port0", func() error { return fmt.Errorf("api down") })
		Expect(err).To(MatchError("api down"))
		Expect(usage.inUse(ref)).To(BeFalse())
	})

	It("reports the usage to sync", func() {
		Expect(usage.add(ref, "port0", nil)).To(Succeed())

		var seen []bool
		Expect(usage.sync(ref, func(inUse bool) error { seen = append(seen, inUse); return nil })).To(Succeed())
		Expect(usage.sync(other, func(inUse bool) error { seen = append(seen, inUse); return nil })).To(Succeed())
		Expect(seen).To(Equal([]bool{true, false}))
	})

	It("propagates the error returned by sync", func() {
		Expect(usage.sync(ref, func(bool) error { return fmt.Errorf("boom") })).To(MatchError("boom"))
	})

	It("does not stall a port config behind a slow callback of another one", func() {
		release := make(chan struct{})
		entered := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- usage.add(ref, "port0", func() error {
				close(entered)
				<-release
				return nil
			})
		}()
		Eventually(entered).Should(BeClosed())

		// ref is locked by the blocked callback, other is not.
		Expect(usage.add(other, "port1", func() error { return nil })).To(Succeed())
		Expect(usage.inUse(ref)).To(BeFalse())

		close(release)
		Eventually(done).Should(Receive(BeNil()))
		Expect(usage.inUse(ref)).To(BeTrue())
	})

	It("serializes the callbacks of a given port config", func() {
		release := make(chan struct{})
		entered := make(chan struct{})
		first := make(chan error, 1)
		go func() {
			first <- usage.add(ref, "port0", func() error {
				close(entered)
				<-release
				return nil
			})
		}()
		Eventually(entered).Should(BeClosed())

		synced := make(chan bool, 1)
		go func() {
			_ = usage.sync(ref, func(inUse bool) error { synced <- inUse; return nil })
		}()
		// sync waits for the add in progress, then observes its outcome.
		Consistently(synced, "50ms").ShouldNot(Receive())
		close(release)
		Eventually(first).Should(Receive(BeNil()))
		Eventually(synced).Should(Receive(BeTrue()))
	})

	It("forgets the lock of a port config once nobody holds it", func() {
		Expect(usage.add(ref, "port0", nil)).To(Succeed())
		Expect(usage.sync(other, func(bool) error { return nil })).To(Succeed())
		Expect(usage.remove(ref, "port0", nil)).To(Succeed())
		Expect(usage.refLocks).To(BeEmpty())
	})
})
