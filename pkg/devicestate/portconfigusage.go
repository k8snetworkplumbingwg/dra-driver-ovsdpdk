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
	"maps"
	"slices"
	"sync"

	dratypes "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/types"
)

// portConfigUsage is the node-local index of which OvsDpdkPortConfig objects
// are used by which prepared ports. It is the authority for this node's
// finalizer: as long as a port config has at least one user here, the object
// must not be deleted.
//
// The index is in memory only; it is rebuilt from the prepared-claim store
// when the driver starts.
//
// The finalizer callbacks of add, remove and sync call the API server, with
// conflict retries, so they run under a lock of their own port config only:
// a slow port config does not stall the ports that use other ones.
type portConfigUsage struct {
	// mu guards byConfig and refLocks. It is only held for short map
	// accesses, never across a callback.
	mu sync.Mutex
	// byConfig maps a port config to the names of the OVS ports using it.
	byConfig map[dratypes.PortConfigRef]map[string]struct{}
	// refLocks serializes add, remove and sync for a given port config. An
	// entry only exists while someone holds or waits for it.
	refLocks map[dratypes.PortConfigRef]*refLock
}

// refLock is the lock of one port config, with the number of goroutines
// holding or waiting for it so that the entry can be dropped once unused.
type refLock struct {
	mu    sync.Mutex
	users int
}

func newPortConfigUsage() *portConfigUsage {
	return &portConfigUsage{
		byConfig: make(map[dratypes.PortConfigRef]map[string]struct{}),
		refLocks: make(map[dratypes.PortConfigRef]*refLock),
	}
}

// lock takes the lock of ref and returns the function that releases it.
func (u *portConfigUsage) lock(ref dratypes.PortConfigRef) func() {
	u.mu.Lock()
	l := u.refLocks[ref]
	if l == nil {
		l = &refLock{}
		u.refLocks[ref] = l
	}
	l.users++
	u.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		u.mu.Lock()
		l.users--
		if l.users == 0 {
			delete(u.refLocks, ref)
		}
		u.mu.Unlock()
	}
}

// count returns the number of users of ref.
func (u *portConfigUsage) count(ref dratypes.PortConfigRef) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.byConfig[ref])
}

// add records portName as a user of ref. onFirst, when not nil, is called
// before the first user is recorded, and the entry is only added if it
// succeeds. It runs while ref is locked, so that a port config gains its
// finalizer before any port that depends on it exists.
func (u *portConfigUsage) add(ref dratypes.PortConfigRef, portName string, onFirst func() error) error {
	unlock := u.lock(ref)
	defer unlock()

	if u.count(ref) == 0 && onFirst != nil {
		if err := onFirst(); err != nil {
			return err
		}
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	ports := u.byConfig[ref]
	if ports == nil {
		ports = make(map[string]struct{})
		u.byConfig[ref] = ports
	}
	ports[portName] = struct{}{}
	return nil
}

// remove drops portName as a user of ref. onLast, when not nil, is called
// after the last user is dropped, while ref is locked, so that the finalizer
// is only released once no port depends on the port config. The entry is
// dropped even if onLast fails; the caller is responsible for getting the
// finalizer removal retried.
func (u *portConfigUsage) remove(ref dratypes.PortConfigRef, portName string, onLast func() error) error {
	unlock := u.lock(ref)
	defer unlock()

	u.mu.Lock()
	ports := u.byConfig[ref]
	if _, ok := ports[portName]; !ok {
		u.mu.Unlock()
		return nil
	}
	delete(ports, portName)
	last := len(ports) == 0
	if last {
		delete(u.byConfig, ref)
	}
	u.mu.Unlock()

	if last && onLast != nil {
		return onLast()
	}
	return nil
}

// sync calls fn with the current usage of ref while ref is locked, so that
// the decision it makes cannot race with a concurrent add or remove.
func (u *portConfigUsage) sync(ref dratypes.PortConfigRef, fn func(inUse bool) error) error {
	unlock := u.lock(ref)
	defer unlock()
	return fn(u.count(ref) > 0)
}

// inUse reports whether ref has at least one user on this node.
func (u *portConfigUsage) inUse(ref dratypes.PortConfigRef) bool {
	return u.count(ref) > 0
}

// refs returns the port configs currently in use on this node.
func (u *portConfigUsage) refs() []dratypes.PortConfigRef {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Collect(maps.Keys(u.byConfig))
}
