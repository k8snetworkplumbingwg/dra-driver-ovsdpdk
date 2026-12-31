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

package ovs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/ovn-kubernetes/libovsdb/cache"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/klog/v2"

	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/pci"
)

const (
	// DefaultOVSRunDir is the default OVS run directory.
	DefaultOVSRunDir = "/var/run/openvswitch"

	// ExternalIDPortConfig is the external_ids key set on an OVS Port created
	// from an OvsDpdkPortConfig. The value is "<namespace>/<name>", and the
	// driver uses it to find the ports to reconcile when that port config
	// changes.
	ExternalIDPortConfig = "ovsdpdk-port-config"

	// ExternalIDOwner is the external_ids key the driver sets, with the value
	// ExternalIDOwnerValue, on the QoS rows it creates. The driver only ever
	// modifies or deletes QoS rows carrying it, so a QoS configured on a port
	// by someone else is left untouched, and DeleteOrphanQoS can tell the
	// driver's leaked rows apart from those of other OVSDB clients.
	ExternalIDOwner = "ovsdpdk-dra-owned"

	// ExternalIDOwnerValue is the value of ExternalIDOwner on driver-owned rows.
	ExternalIDOwnerValue = "true"
)

// OvsPortParams the OVS port parameters.
type OvsPortParams struct {
	// ExternalIDs is written verbatim to external_ids on the OVS Port row.
	ExternalIDs map[string]string
	// Vlan, when non-nil, sets the 802.1Q access VLAN tag on the port.
	Vlan *int
	// IngressRate sets ingress_policing_rate (kbps) on the Interface; 0 means unlimited.
	IngressRate int
	// IngressBurst sets ingress_policing_burst (kb) on the Interface; 0 means OVS default.
	IngressBurst int
	// EgressRate sets the egress-policer committed information rate in kbps of
	// L3 payload (cir = EgressRate * 1000 / 8 bytes/s); 0 disables egress
	// policing.
	EgressRate int
	// EgressBurst sets the egress-policer committed burst size in kb
	// (cbs = EgressBurst * 1000 / 8 bytes). It must be > 0 when EgressRate > 0.
	EgressBurst int
	// Mtu, sets mtu_request on the Interface.
	// Valid range: 68 (RFC 791 minimum) to 65535. Default: 1500
	Mtu int
}

// PortRateLimits holds the rate limits of an OVS port in kbps/kb, the same
// units used by OvsPortParams.
type PortRateLimits struct {
	// IngressRateKbps is ingress_policing_rate; 0 means unlimited.
	IngressRateKbps int
	// IngressBurstKb is ingress_policing_burst; 0 means the OVS default.
	IngressBurstKb int
	// EgressRateKbps is the egress-policer cir in kbps; 0 disables the policer.
	EgressRateKbps int
	// EgressBurstKb is the egress-policer cbs in kb.
	EgressBurstKb int
}

// PortInfo describes an OVS port selected by an external_ids key, with the
// port properties the driver manages as they are currently programmed in OVS.
type PortInfo struct {
	// BridgeName is the bridge the port is attached to.
	BridgeName string
	// PortName is the OVS Port name.
	PortName string
	// ExternalIDs is the full external_ids map of the port.
	ExternalIDs map[string]string
	// Vlan is the 802.1Q access VLAN tag of the port, nil when untagged.
	Vlan *int
	// Current is the rate limiting currently programmed in OVS.
	Current PortRateLimits
}

// Client defines the interface for interacting with OVSDB.
type Client interface {
	// Connected reports whether the client currently has an active OVSDB connection.
	Connected() bool

	// Close disconnects from OVSDB.
	Close()

	// CreatePort creates an OVS port.
	CreatePort(ctx context.Context, bridgeName, portName, socketPath string, params *OvsPortParams) error

	// DeletePort delets an OVS port.
	DeletePort(ctx context.Context, bridgeName, portName string) error

	// SetPortRateLimits updates the ingress policing and egress policer of an
	// existing port in place. An egress rate of 0 removes the egress policer.
	// It fails without modifying anything if the port references a QoS row
	// the driver does not own.
	SetPortRateLimits(ctx context.Context, portName string, limits PortRateLimits) error

	// SetPortVlan updates the 802.1Q access VLAN tag of an existing port in
	// place. A nil vlan makes the port untagged.
	SetPortVlan(ctx context.Context, portName string, vlan *int) error

	// ListPortsWithExternalID returns the ports whose external_ids[key] is
	// set, with their current VLAN and rate limits. An empty value matches
	// any non-empty external_ids[key]; otherwise only ports whose
	// external_ids[key] equals value are returned.
	ListPortsWithExternalID(ctx context.Context, key, value string) ([]PortInfo, error)

	// DeleteOrphanQoS deletes the driver-owned QoS rows that no Port
	// references any more, and returns how many were deleted.
	DeleteOrphanQoS(ctx context.Context) (int, error)

	// SetBridgeNotifier sets a notifier callback for Bridge events.
	SetBridgeNotifier(fn func(BridgeEvent))

	// SetInterfaceNotifier sets a notifier callback for Interface events.
	SetInterfaceNotifier(fn func(bridgeName string))

	// BridgeExists returns true if the bridge is present in OVS.
	BridgeExists(name string) (bool, error)

	// BridgeNUMANodes return the deduplicated list of NUMA nodes from bridge uplinks.
	BridgeNUMANodes(bridgeName string) []int
}

// ovsClient wraps the libovsdb client for interacting with OVSDB.
type ovsClient struct {
	client client.Client
	log    klog.Logger

	notifierMu     sync.RWMutex
	bridgeNotifier func(BridgeEvent)
	ifaceNotifier  func(bridgeName string)

	numaMu  sync.RWMutex
	numaMap map[string]map[string]int // bridgeName → ifaceUUID → numaNode
	ifaceCh chan ifaceEvent
}

// New creates an ovsClient and blocks until the initial OVSDB connection
// succeeds.
func New(ctx context.Context, runDir string) (*ovsClient, error) {
	endpoint := "unix:" + filepath.Join(runDir, "db.sock")

	dbModel, err := newClientDBModel()
	if err != nil {
		return nil, fmt.Errorf("build OVSDB client model: %w", err)
	}

	ovs, err := client.NewOVSDBClient(dbModel,
		client.WithEndpoint(endpoint),
		client.WithReconnect(30*time.Second, backoff.NewExponentialBackOff()),
	)
	if err != nil {
		return nil, fmt.Errorf("create OVSDB client: %w", err)
	}

	log := klog.Background().WithName("ovsClient")
	log.Info("connecting to OVSDB", "endpoint", endpoint)

	for {
		if err := ovs.Connect(ctx); err == nil {
			break
		} else {
			log.V(2).Info("OVSDB connection failed, retrying in 5s", "endpoint", endpoint, "err", err)
		}

		select {
		case <-ctx.Done():
			ovs.Disconnect()
			return nil, fmt.Errorf("context cancelled while waiting for OVSDB at %q: %w", endpoint, ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}

	log.Info("OVSDB connection established", "endpoint", endpoint)

	c := &ovsClient{
		client:  ovs,
		log:     log,
		numaMap: make(map[string]map[string]int),
		ifaceCh: make(chan ifaceEvent, 16),
	}

	// Start consuming interface events before the monitor emits initial state.
	// Use a ready channel to ensure the goroutine has started before proceeding.
	ready := make(chan struct{})
	go func() {
		close(ready)
		c.processInterfaceEvents(ctx)
	}()
	<-ready

	if err := c.startMonitor(ctx); err != nil {
		ovs.Disconnect()
		return nil, fmt.Errorf("start bridge monitor: %w", err)
	}

	return c, nil
}

// newClientDBModel returns the client model of the OVSDB tables the driver uses.
func newClientDBModel() (model.ClientDBModel, error) {
	return model.NewClientDBModel("Open_vSwitch",
		map[string]model.Model{
			"Open_vSwitch": &OpenvSwitch{},
			"Bridge":       &Bridge{},
			"Port":         &Port{},
			"Interface":    &Interface{},
			"QoS":          &QoS{},
		})
}

// startMonitor registers cache event handlers for Bridge and Interface events,
// then starts a conditional OVSDB monitor that tracks:
//   - Bridge rows with datapath_type == "netdev" (DPDK bridges)
//   - Interface rows with type == "dpdk" (physical DPDK uplinks)
func (c *ovsClient) startMonitor(ctx context.Context) error {
	c.client.Cache().AddEventHandler(&cache.EventHandlerFuncs{
		AddFunc: func(table string, m model.Model) {
			switch table {
			case "Bridge":
				br, ok := m.(*Bridge)
				if !ok {
					return
				}
				c.log.V(2).Info("Bridge added", "name", br.Name, "datapathType", br.DatapathType)
				if fn := c.getBridgeNotifier(); fn != nil {
					fn(BridgeEvent{Name: br.Name, Type: BridgeAdded})
				}
			case "Interface":
				iface, ok := m.(*Interface)
				if !ok {
					return
				}
				devargs := iface.Options["dpdk-devargs"]
				c.log.V(2).Info("DPDK interface added", "name", iface.Name, "uuid", iface.UUID, "devargs", devargs)
				select {
				case c.ifaceCh <- ifaceEvent{uuid: iface.UUID, name: iface.Name, devargs: devargs, added: true}:
				default:
					c.log.V(2).Info("ifaceCh full, dropping add event", "interface", iface.Name)
				}
			}
		},
		DeleteFunc: func(table string, m model.Model) {
			switch table {
			case "Bridge":
				br, ok := m.(*Bridge)
				if !ok {
					return
				}
				c.log.V(2).Info("Bridge deleted", "name", br.Name)
				if fn := c.getBridgeNotifier(); fn != nil {
					fn(BridgeEvent{Name: br.Name, Type: BridgeDeleted})
				}
				// Clean up any NUMA entries for this bridge.
				c.numaMu.Lock()
				delete(c.numaMap, br.Name)
				c.numaMu.Unlock()
			case "Interface":
				iface, ok := m.(*Interface)
				if !ok {
					return
				}
				c.log.V(2).Info("DPDK interface deleted", "name", iface.Name, "uuid", iface.UUID)
				select {
				case c.ifaceCh <- ifaceEvent{uuid: iface.UUID, name: iface.Name, added: false}:
				default:
					c.log.V(2).Info("ifaceCh full, dropping delete event", "interface", iface.Name)
				}
			}
		},
	})

	bridgeProto := &Bridge{}
	ifaceProto := &Interface{}
	monitor := c.client.NewMonitor(
		// Only monitor bridges with datapath_type == "netdev" (DPDK bridges).
		client.WithConditionalTable(bridgeProto, []model.Condition{{
			Field:    &bridgeProto.DatapathType,
			Function: ovsdb.ConditionEqual,
			Value:    "netdev",
		}}),
		// Only monitor interfaces with type == "dpdk" (physical DPDK uplinks).
		client.WithConditionalTable(ifaceProto, []model.Condition{{
			Field:    &ifaceProto.Type,
			Function: ovsdb.ConditionEqual,
			Value:    "dpdk",
		}}),
	)
	if _, err := c.client.Monitor(ctx, monitor); err != nil {
		return fmt.Errorf("monitor Bridge/Interface tables: %w", err)
	}
	return nil
}

// Connected reports whether the client currently has an active OVSDB connection.
func (c *ovsClient) Connected() bool {
	return c.client.Connected()
}

// Close disconnects from OVSDB.
func (c *ovsClient) Close() {
	c.log.Info("Closing OVSDB client")
	c.client.Disconnect()
}

// SetBridgeNotifier sets a callback that is invoked whenever a DPDK bridge
// (datapath_type == "netdev") is added or deleted in OVSDB.
//
// The callback runs on the libovsdb cache goroutine, so it must not block.
func (c *ovsClient) SetBridgeNotifier(fn func(BridgeEvent)) {
	c.notifierMu.Lock()
	defer c.notifierMu.Unlock()
	c.bridgeNotifier = fn
}

// SetInterfaceNotifier sets a callback that is invoked whenever a DPDK
// interface is added or removed from a bridge.
func (c *ovsClient) SetInterfaceNotifier(fn func(bridgeName string)) {
	c.notifierMu.Lock()
	defer c.notifierMu.Unlock()
	c.ifaceNotifier = fn
}

// getBridgeNotifier returns the current bridge notifier callback.
func (c *ovsClient) getBridgeNotifier() func(BridgeEvent) {
	c.notifierMu.RLock()
	defer c.notifierMu.RUnlock()
	return c.bridgeNotifier
}

// getIfaceNotifier returns the current interface notifier callback.
func (c *ovsClient) getIfaceNotifier() func(bridgeName string) {
	c.notifierMu.RLock()
	defer c.notifierMu.RUnlock()
	return c.ifaceNotifier
}

// processInterfaceEvents is a background goroutine that reads ifaceEvents and
// updates the numaMap accordingly.
func (c *ovsClient) processInterfaceEvents(ctx context.Context) {
	for {
		select {
		case ev := <-c.ifaceCh:
			if ev.added {
				c.handleInterfaceAdd(ctx, ev)
			} else {
				c.handleInterfaceDelete(ev)
			}
		case <-ctx.Done():
			return
		}
	}
}

// handleInterfaceAdd resolves the bridge and NUMA node for a newly added dpdk
// interface and stores the result in numaMap.
func (c *ovsClient) handleInterfaceAdd(ctx context.Context, ev ifaceEvent) {
	pciAddr, err := pci.ParseDevargs(ev.devargs)
	if err != nil {
		c.log.Error(err, "Failed NUMA resolution", "interface", ev.name, "devargs", ev.devargs)
		return
	}

	numaNode, err := pci.NodeForPCIAddr(pciAddr)
	if err != nil {
		c.log.Error(err, "Failed to read NUMA node for DPDK interface",
			"interface", ev.name, "pciAddr", pciAddr)
		return
	}

	port, err := c.findPortWithIface(ctx, ev.uuid)
	if err != nil {
		c.log.Error(err, "Failed to find Port with Interface", "interface", ev.name)
		return
	}

	bridge, err := c.findBridgeWithPort(ctx, port)
	if err != nil {
		c.log.Error(err, "Failed to find Bridge with Port", "port", port.Name)
		return
	}

	// Store the bridge->Numa.
	c.numaMu.Lock()
	if c.numaMap[bridge.Name] == nil {
		c.numaMap[bridge.Name] = make(map[string]int)
	}
	c.numaMap[bridge.Name][ev.uuid] = numaNode
	c.numaMu.Unlock()

	c.log.V(2).Info("Resolved DPDK interface NUMA node",
		"interface", ev.name, "bridge", bridge.Name, "numaNode", numaNode)

	if fn := c.getIfaceNotifier(); fn != nil {
		fn(bridge.Name)
	}
}

// handleInterfaceDelete removes a deleted dpdk interface from numaMap.
func (c *ovsClient) handleInterfaceDelete(ev ifaceEvent) {
	var foundBridge string

	c.numaMu.Lock()
	for bridgeName, ifaces := range c.numaMap {
		if _, ok := ifaces[ev.uuid]; ok {
			delete(ifaces, ev.uuid)
			if len(ifaces) == 0 {
				delete(c.numaMap, bridgeName)
			}
			foundBridge = bridgeName
			break
		}
	}
	c.numaMu.Unlock()

	if foundBridge == "" {
		return
	}

	c.log.V(2).Info("Removed DPDK interface from NUMA map",
		"interface", ev.name, "bridge", foundBridge)
	if fn := c.getIfaceNotifier(); fn != nil {
		fn(foundBridge)
	}
}

// BridgeNUMANodes returns the deduplicated set of NUMA nodes for the DPDK
// uplink interfaces attached to the named bridge, as resolved from sysfs.
//
// Returns nil if no DPDK interface information is available yet for
// the bridge (e.g. the monitor has not yet observed any dpdk interfaces on it).
func (c *ovsClient) BridgeNUMANodes(bridgeName string) []int {
	c.numaMu.RLock()
	defer c.numaMu.RUnlock()

	ifaces, ok := c.numaMap[bridgeName]
	if !ok || len(ifaces) == 0 {
		return nil
	}

	seen := make(map[int]struct{})
	var nodes []int
	for _, node := range ifaces {
		if _, dup := seen[node]; !dup {
			seen[node] = struct{}{}
			nodes = append(nodes, node)
		}
	}
	return nodes
}

// BridgeExists reports whether a bridge with the given name currently exists
// in the local OVSDB cache.
func (c *ovsClient) BridgeExists(name string) (bool, error) {
	br := Bridge{Name: name}
	if err := c.client.Get(context.Background(), &br); err == nil {
		return true, nil
	} else if err == client.ErrNotFound {
		return false, nil
	} else {
		return false, err
	}
}

// CreatePort creates a dpdkvhostuserclient OVS port and its associated Interface.
func (c *ovsClient) CreatePort(ctx context.Context, bridgeName, portName, socketPath string, params *OvsPortParams) error {
	iface := &Interface{
		UUID:                 "newiface",
		Name:                 portName,
		Type:                 "dpdkvhostuserclient",
		Options:              map[string]string{"vhost-server-path": socketPath},
		IngressPolicingRate:  params.IngressRate,
		IngressPolicingBurst: params.IngressBurst,
		MTURequest:           &params.Mtu,
	}
	ifaceOps, err := c.client.Create(iface)
	if err != nil {
		return fmt.Errorf("build interface create op: %w", err)
	}

	var qosOps []ovsdb.Operation
	var qosUUID string
	if params.EgressRate > 0 {
		if params.EgressBurst <= 0 {
			return fmt.Errorf("egress rate %d kbps requires a positive burst", params.EgressRate)
		}
		qosUUID = "newqos"
		qos := &QoS{
			UUID:        qosUUID,
			Type:        "egress-policer",
			OtherConfig: egressPolicerOtherConfig(params.EgressRate, params.EgressBurst),
			ExternalIDs: ownerExternalIDs(),
		}
		qosOps, err = c.client.Create(qos)
		if err != nil {
			return fmt.Errorf("build qos create op: %w", err)
		}
	}

	port := &Port{
		UUID:        "newport",
		Name:        portName,
		Tag:         params.Vlan,
		Interfaces:  []string{"newiface"},
		ExternalIDs: params.ExternalIDs,
		OtherConfig: map[string]string{"transient": "true"},
	}
	if qosUUID != "" {
		port.QoS = &qosUUID
	}
	portOps, err := c.client.Create(port)
	if err != nil {
		return fmt.Errorf("build port create op: %w", err)
	}

	bridge := &Bridge{Name: bridgeName}
	mutateOps, err := c.client.Where(bridge).Mutate(bridge, model.Mutation{
		Field:   &bridge.Ports,
		Mutator: ovsdb.MutateOperationInsert,
		Value:   []string{"newport"},
	})
	if err != nil {
		return fmt.Errorf("build bridge mutate op: %w", err)
	}

	ops := append(ifaceOps, qosOps...)
	ops = append(ops, portOps...)
	ops = append(ops, mutateOps...)
	results, err := c.client.Transact(ctx, ops...)
	if err != nil {
		return fmt.Errorf("create port transaction: %w", err)
	}
	if opErrs, err := ovsdb.CheckOperationResults(results, ops); err != nil {
		return fmt.Errorf("create port %q on bridge %q: %w", portName, bridgeName, joinOpErrors(opErrs))
	}

	c.log.Info("Created OVS port", "bridge", bridgeName, "port", portName, "socket", socketPath, "params", params)
	return nil
}

// ownerExternalIDs returns the external_ids marking a row as driver-owned.
func ownerExternalIDs() map[string]string {
	return map[string]string{ExternalIDOwner: ExternalIDOwnerValue}
}

// isDriverOwned reports whether external_ids mark a row as driver-owned.
func isDriverOwned(externalIDs map[string]string) bool {
	return externalIDs[ExternalIDOwner] == ExternalIDOwnerValue
}

// egressPolicerOtherConfig returns the QoS other_config for the OVS-DPDK
// egress-policer type. OVS expects the committed information rate in bytes/s
// of L3 payload and the committed burst size in bytes, so the kbps/kb values
// are converted accordingly.
func egressPolicerOtherConfig(rateKbps, burstKb int) map[string]string {
	return map[string]string{
		"cir": strconv.FormatUint(uint64(rateKbps)*1000/8, 10),
		"cbs": strconv.FormatUint(uint64(burstKb)*1000/8, 10),
	}
}

// kbpsFromBytesString converts an egress-policer cir/cbs value in bytes to
// kbps/kb. The conversion is exact because egressPolicerOtherConfig multiplies
// by 1000/8 = 125.
func kbpsFromBytesString(value string) int {
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return 0
	}
	return n * 8 / 1000
}

// SetPortRateLimits updates the ingress policing and egress policer of an
// existing vhost-user port in place, without recreating it.
//
// The driver only manages the QoS rows it created (see ExternalIDOwner). If
// the port references a QoS row owned by someone else, it is neither
// rewritten nor deleted, and an error is returned instead.
func (c *ovsClient) SetPortRateLimits(ctx context.Context, portName string, limits PortRateLimits) error {
	if limits.EgressRateKbps > 0 && limits.EgressBurstKb <= 0 {
		return fmt.Errorf("egress rate %d kbps requires a positive burst", limits.EgressRateKbps)
	}

	port, err := c.findPort(ctx, portName)
	if err != nil {
		return fmt.Errorf("find port %q: %w", portName, err)
	}
	if port == nil {
		return ErrPortNotFound
	}
	if len(port.Interfaces) != 1 {
		return fmt.Errorf("port %q has %d interfaces, want 1", portName, len(port.Interfaces))
	}
	if port.QoS != nil {
		qos, err := c.findQoS(ctx, *port.QoS)
		if err != nil {
			return fmt.Errorf("find QoS of port %q: %w", portName, err)
		}
		// A nil row means the reference is dangling, which OVSDB referential
		// integrity does not allow; treat it like a foreign row rather than
		// guessing.
		if qos == nil || !isDriverOwned(qos.ExternalIDs) {
			return fmt.Errorf("port %q references QoS %s not owned by the driver (no %s=%s external_id), refusing to modify it",
				portName, *port.QoS, ExternalIDOwner, ExternalIDOwnerValue)
		}
	}

	iface := &Interface{
		UUID:                 port.Interfaces[0],
		IngressPolicingRate:  limits.IngressRateKbps,
		IngressPolicingBurst: limits.IngressBurstKb,
	}
	ops, err := c.client.Where(iface).Update(iface, &iface.IngressPolicingRate, &iface.IngressPolicingBurst)
	if err != nil {
		return fmt.Errorf("build interface rate-limit update for port %q: %w", portName, err)
	}

	if limits.EgressRateKbps > 0 {
		cfg := egressPolicerOtherConfig(limits.EgressRateKbps, limits.EgressBurstKb)
		if port.QoS != nil {
			// Replace the whole other_config map. An OVSDB "insert"
			// mutation would not work here: for map columns it only adds
			// keys that are absent and silently keeps the existing cir/cbs
			// values (see ovsdb_datum_union() in OVS).
			qosRef := &QoS{UUID: *port.QoS}
			qos := &QoS{UUID: *port.QoS, OtherConfig: cfg}
			qosOps, err := c.client.Where(qosRef).Update(qos, &qos.OtherConfig)
			if err != nil {
				return fmt.Errorf("build QoS update for port %q: %w", portName, err)
			}
			ops = append(ops, qosOps...)
		} else {
			qosUUID := "newqos"
			qos := &QoS{UUID: qosUUID, Type: "egress-policer", OtherConfig: cfg, ExternalIDs: ownerExternalIDs()}
			qosOps, err := c.client.Create(qos)
			if err != nil {
				return fmt.Errorf("build QoS create for port %q: %w", portName, err)
			}
			portRef := &Port{UUID: port.UUID, QoS: &qosUUID}
			setQoSOps, err := c.client.Where(portRef).Update(portRef, &portRef.QoS)
			if err != nil {
				return fmt.Errorf("build QoS reference update for port %q: %w", portName, err)
			}
			ops = append(ops, qosOps...)
			ops = append(ops, setQoSOps...)
		}
	} else if port.QoS != nil {
		portRef := &Port{UUID: port.UUID}
		clearQoSOps, err := c.client.Where(portRef).Update(portRef, &portRef.QoS)
		if err != nil {
			return fmt.Errorf("build QoS reference removal for port %q: %w", portName, err)
		}
		qosRef := &QoS{UUID: *port.QoS}
		deleteQoSOps, err := c.client.Where(qosRef).Delete()
		if err != nil {
			return fmt.Errorf("build QoS delete for port %q: %w", portName, err)
		}
		ops = append(ops, clearQoSOps...)
		ops = append(ops, deleteQoSOps...)
	}

	results, err := c.client.Transact(ctx, ops...)
	if err != nil {
		return fmt.Errorf("set rate limits on port %q: %w", portName, err)
	}
	if opErrs, err := ovsdb.CheckOperationResults(results, ops); err != nil {
		return fmt.Errorf("set rate limits on port %q: %w", portName, joinOpErrors(opErrs))
	}

	c.log.Info("Updated OVS port rate limits", "port", portName, "limits", limits)
	return nil
}

// SetPortVlan updates the 802.1Q access VLAN tag of an existing port in place,
// without recreating it. A nil vlan clears the tag, making the port untagged.
func (c *ovsClient) SetPortVlan(ctx context.Context, portName string, vlan *int) error {
	port, err := c.findPort(ctx, portName)
	if err != nil {
		return fmt.Errorf("find port %q: %w", portName, err)
	}
	if port == nil {
		return ErrPortNotFound
	}

	portRef := &Port{UUID: port.UUID, Tag: vlan}
	ops, err := c.client.Where(portRef).Update(portRef, &portRef.Tag)
	if err != nil {
		return fmt.Errorf("build VLAN update for port %q: %w", portName, err)
	}

	results, err := c.client.Transact(ctx, ops...)
	if err != nil {
		return fmt.Errorf("set VLAN on port %q: %w", portName, err)
	}
	if opErrs, err := ovsdb.CheckOperationResults(results, ops); err != nil {
		return fmt.Errorf("set VLAN on port %q: %w", portName, joinOpErrors(opErrs))
	}

	c.log.Info("Updated OVS port VLAN", "port", portName, "vlan", vlan)
	return nil
}

// ListPortsWithExternalID returns the ports whose external_ids[key] is set,
// together with their current VLAN and rate limits. An empty value matches
// any port with a non-empty external_ids[key]; otherwise only the ports whose
// external_ids[key] equals value are returned.
//
// A port whose bridge cannot be found is skipped rather than failing the
// whole listing: the Port select below and the monitored Bridge cache are not
// the same snapshot, so a port being created or deleted concurrently can be
// seen without its bridge.
func (c *ovsClient) ListPortsWithExternalID(ctx context.Context, key, value string) ([]PortInfo, error) {
	portProto := &Port{}
	var portOps []ovsdb.Operation
	var err error
	if value == "" {
		// OVSDB conditions cannot express "key is present with any value"
		// on a map column, so select all ports and filter below.
		portOps, err = c.client.Select(portProto)
	} else {
		// "includes" on a map column matches rows whose map contains every
		// given key/value pair, so the server does the filtering.
		portOps, err = c.client.WhereAll(portProto, model.Condition{
			Field:    &portProto.ExternalIDs,
			Function: ovsdb.ConditionIncludes,
			Value:    map[string]string{key: value},
		}).Select(portProto)
	}
	if err != nil {
		return nil, fmt.Errorf("build port select: %w", err)
	}
	ifaceOps, err := c.client.Select(&Interface{})
	if err != nil {
		return nil, fmt.Errorf("build interface select: %w", err)
	}
	qosOps, err := c.client.Select(&QoS{})
	if err != nil {
		return nil, fmt.Errorf("build QoS select: %w", err)
	}
	ops := make([]ovsdb.Operation, 0, len(portOps)+len(ifaceOps)+len(qosOps))
	ops = append(ops, portOps...)
	ops = append(ops, ifaceOps...)
	ops = append(ops, qosOps...)

	results, err := c.client.Transact(ctx, ops...)
	if err != nil {
		return nil, fmt.Errorf("select ports with external ID %q: %w", key, err)
	}

	// GetSelectResults selects the first query group for the target model's
	// table, so each call below picks its own select operation.
	var ports []*Port
	if err := c.client.GetSelectResults(ops, results, &ports); err != nil {
		return nil, fmt.Errorf("parse port select results: %w", err)
	}
	var ifaces []*Interface
	if err := c.client.GetSelectResults(ops, results, &ifaces); err != nil {
		return nil, fmt.Errorf("parse interface select results: %w", err)
	}
	var qoses []*QoS
	if err := c.client.GetSelectResults(ops, results, &qoses); err != nil {
		return nil, fmt.Errorf("parse QoS select results: %w", err)
	}

	ifaceByUUID := make(map[string]*Interface, len(ifaces))
	for _, iface := range ifaces {
		ifaceByUUID[iface.UUID] = iface
	}
	qosByUUID := make(map[string]*QoS, len(qoses))
	for _, qos := range qoses {
		qosByUUID[qos.UUID] = qos
	}

	infos := make([]PortInfo, 0)
	for _, port := range ports {
		v, ok := port.ExternalIDs[key]
		if !ok || v == "" || (value != "" && v != value) {
			continue
		}

		bridge, err := c.findBridgeWithPort(ctx, port)
		if errors.Is(err, ErrBridgeNotFound) {
			c.log.Info("Skipping port not attached to a known bridge, it may be being created or deleted",
				"port", port.Name, "externalID", key, "value", v)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("find bridge for port %q: %w", port.Name, err)
		}

		info := PortInfo{
			BridgeName:  bridge.Name,
			PortName:    port.Name,
			ExternalIDs: port.ExternalIDs,
			Vlan:        port.Tag,
		}
		if len(port.Interfaces) > 0 {
			if iface, ok := ifaceByUUID[port.Interfaces[0]]; ok {
				info.Current.IngressRateKbps = iface.IngressPolicingRate
				info.Current.IngressBurstKb = iface.IngressPolicingBurst
			}
		}
		if port.QoS != nil {
			if qos, ok := qosByUUID[*port.QoS]; ok && qos.Type == "egress-policer" {
				info.Current.EgressRateKbps = kbpsFromBytesString(qos.OtherConfig["cir"])
				info.Current.EgressBurstKb = kbpsFromBytesString(qos.OtherConfig["cbs"])
			}
		}
		infos = append(infos, info)
	}

	return infos, nil
}

// DeleteOrphanQoS deletes, in a single transaction, the driver-owned QoS rows
// (see ExternalIDOwner) that no Port references, and returns how many were
// deleted.
//
// The driver creates its ports with other_config:transient=true, so OVS
// removes them when it restarts. QoS is a root table in the OVS schema, so
// OVSDB does not garbage collect the QoS rows those ports referenced, and they
// would accumulate across OVS restarts without this cleanup. It is meant to be
// called at driver startup.
//
// The driver only creates owned QoS rows in the same transaction as the Port
// referencing them, so a row found unreferenced here cannot become referenced
// again. Should another client reference one in between anyway, OVSDB
// referential integrity makes the delete transaction fail rather than leave a
// dangling reference.
func (c *ovsClient) DeleteOrphanQoS(ctx context.Context) (int, error) {
	qosProto := &QoS{}
	qosOps, err := c.client.WhereAll(qosProto, model.Condition{
		Field:    &qosProto.ExternalIDs,
		Function: ovsdb.ConditionIncludes,
		Value:    ownerExternalIDs(),
	}).Select(qosProto)
	if err != nil {
		return 0, fmt.Errorf("build owned QoS select: %w", err)
	}
	portProto := &Port{}
	portOps, err := c.client.Select(portProto, &portProto.QoS)
	if err != nil {
		return 0, fmt.Errorf("build port select: %w", err)
	}
	ops := make([]ovsdb.Operation, 0, len(qosOps)+len(portOps))
	ops = append(ops, qosOps...)
	ops = append(ops, portOps...)

	results, err := c.client.Transact(ctx, ops...)
	if err != nil {
		return 0, fmt.Errorf("select owned QoS rows: %w", err)
	}
	var qoses []*QoS
	if err := c.client.GetSelectResults(ops, results, &qoses); err != nil {
		return 0, fmt.Errorf("parse QoS select results: %w", err)
	}
	var ports []*Port
	if err := c.client.GetSelectResults(ops, results, &ports); err != nil {
		return 0, fmt.Errorf("parse port select results: %w", err)
	}

	referenced := make(map[string]struct{}, len(ports))
	for _, port := range ports {
		if port.QoS != nil {
			referenced[*port.QoS] = struct{}{}
		}
	}

	var deleteOps []ovsdb.Operation
	for _, qos := range qoses {
		if _, ok := referenced[qos.UUID]; ok {
			continue
		}
		qosRef := &QoS{UUID: qos.UUID}
		ops, err := c.client.Where(qosRef).Delete()
		if err != nil {
			return 0, fmt.Errorf("build QoS %s delete op: %w", qos.UUID, err)
		}
		deleteOps = append(deleteOps, ops...)
	}
	if len(deleteOps) == 0 {
		return 0, nil
	}

	results, err = c.client.Transact(ctx, deleteOps...)
	if err != nil {
		return 0, fmt.Errorf("delete orphan QoS rows: %w", err)
	}
	if opErrs, err := ovsdb.CheckOperationResults(results, deleteOps); err != nil {
		return 0, fmt.Errorf("delete orphan QoS rows: %w", joinOpErrors(opErrs))
	}

	c.log.Info("Deleted orphan QoS rows", "count", len(deleteOps))
	return len(deleteOps), nil
}

// DeletePort removes the named OVS port (and its Interface) from the named bridge.
// Returns ErrPortNotFound (wrapped) if the port does not exist in OVSDB.
//
// A driver-owned QoS row referenced by the port is deleted along with it; a
// QoS row owned by someone else is left in place.
func (c *ovsClient) DeletePort(ctx context.Context, bridgeName, portName string) error {
	port, err := c.findPort(ctx, portName)
	if err != nil {
		return err
	}
	if port == nil {
		return ErrPortNotFound
	}

	// Remove port from Bridge.Ports.
	bridge := &Bridge{Name: bridgeName}
	ops, err := c.client.Where(bridge).Mutate(bridge, model.Mutation{
		Field:   &bridge.Ports,
		Mutator: ovsdb.MutateOperationDelete,
		Value:   []string{port.UUID},
	})
	if err != nil {
		return fmt.Errorf("build bridge mutate op: %w", err)
	}

	if port.QoS != nil {
		// QoS is a root table in the OVS schema, so OVSDB does not garbage
		// collect it along with the Port. Delete the Port explicitly in the
		// same transaction to release its reference to the QoS row, then
		// delete the QoS row itself, but only if the driver owns it. The
		// ownership check is part of the delete condition, so it is atomic
		// with the delete: a foreign row simply matches nothing and is
		// left in place, and a delete matching no row is not an error.
		portRef := &Port{UUID: port.UUID}
		portDeleteOps, err := c.client.Where(portRef).Delete()
		if err != nil {
			return fmt.Errorf("build port delete op: %w", err)
		}
		qosRef := &QoS{}
		qosDeleteOps, err := c.client.WhereAll(qosRef,
			model.Condition{
				Field:    &qosRef.UUID,
				Function: ovsdb.ConditionEqual,
				Value:    *port.QoS,
			},
			model.Condition{
				Field:    &qosRef.ExternalIDs,
				Function: ovsdb.ConditionIncludes,
				Value:    ownerExternalIDs(),
			},
		).Delete()
		if err != nil {
			return fmt.Errorf("build qos delete op: %w", err)
		}
		ops = append(ops, portDeleteOps...)
		ops = append(ops, qosDeleteOps...)
	}

	results, err := c.client.Transact(ctx, ops...)
	if err != nil {
		return fmt.Errorf("delete port transaction: %w", err)
	}
	if opErrs, err := ovsdb.CheckOperationResults(results, ops); err != nil {
		return fmt.Errorf("delete port %q from bridge %q: %w", portName, bridgeName, joinOpErrors(opErrs))
	}

	c.log.Info("Deleted OVS port", "bridge", bridgeName, "port", portName)
	return nil
}

// findQoS returns the QoS row with the given UUID, or nil if it does not
// exist. QoS rows are not monitored, so this sends a Select query.
func (c *ovsClient) findQoS(ctx context.Context, uuid string) (*QoS, error) {
	qos := &QoS{UUID: uuid}
	ops, err := c.client.Where(qos).Select(qos)
	if err != nil {
		return nil, fmt.Errorf("build select for QoS %s: %w", uuid, err)
	}
	results, err := c.client.Transact(ctx, ops...)
	if err != nil {
		return nil, fmt.Errorf("select QoS %s: %w", uuid, err)
	}
	var qoses []*QoS
	if err := c.client.GetSelectResults(ops, results, &qoses); err != nil {
		return nil, fmt.Errorf("parse select results for QoS %s: %w", uuid, err)
	}
	if len(qoses) == 0 {
		return nil, nil
	}
	return qoses[0], nil
}

// findPort returns the named port, or nil if it does not exist, via a Select
// query to avoid monitoring all ports.
func (c *ovsClient) findPort(ctx context.Context, portName string) (*Port, error) {
	port := &Port{Name: portName}
	ops, err := c.client.Where(port).Select(port)
	if err != nil {
		return nil, fmt.Errorf("build select for port %q: %w", portName, err)
	}
	results, err := c.client.Transact(ctx, ops...)
	if err != nil {
		return nil, fmt.Errorf("select port %q: %w", portName, err)
	}
	var ports []*Port
	if err := c.client.GetSelectResults(ops, results, &ports); err != nil {
		return nil, fmt.Errorf("parse select results for port %q: %w", portName, err)
	}
	if len(ports) == 0 {
		return nil, nil
	}
	return ports[0], nil
}

// findBridgeWithPort looks for the Bridge that contains a port.
func (c *ovsClient) findBridgeWithPort(ctx context.Context, port *Port) (*Bridge, error) {
	if port == nil {
		return nil, ErrBridgeNotFound
	}

	// Bridges are monitored, look in cache.
	var bridges []*Bridge
	b := &Bridge{}

	err := c.client.WhereAll(b,
		model.Condition{
			Field:    &b.Ports,
			Function: ovsdb.ConditionIncludes,
			Value:    []string{port.UUID},
		},
	).List(ctx, &bridges)
	if err != nil {
		return nil, err
	}

	if len(bridges) == 0 {
		return nil, ErrBridgeNotFound
	}
	if len(bridges) > 1 {
		return nil, fmt.Errorf("more than one bridge with port %s", port.Name)
	}
	return bridges[0], nil
}

// findPortWithIface looks for the Port that contains an interface.
func (c *ovsClient) findPortWithIface(ctx context.Context, ifaceUUID string) (*Port, error) {
	// Ports are not monitored, send query to the database.
	var ports []*Port
	port := &Port{}

	ops, err := c.client.WhereAll(port, model.Condition{
		Field:    &port.Interfaces,
		Function: ovsdb.ConditionIncludes,
		Value:    []string{ifaceUUID},
	}).Select(port)
	if err != nil {
		return nil, fmt.Errorf("build select for port with interface %q: %w", ifaceUUID, err)
	}

	results, err := c.client.Transact(ctx, ops...)
	if err != nil {
		return nil, fmt.Errorf("select port with interface %q: %w", ifaceUUID, err)
	}
	if err := c.client.GetSelectResults(ops, results, &ports); err != nil {
		return nil, fmt.Errorf("parse select results for port with interface %q: %w", ifaceUUID, err)
	}

	if len(ports) == 0 {
		return nil, ErrPortNotFound
	}
	if len(ports) > 1 {
		return nil, fmt.Errorf("more than one port with interface %q", ifaceUUID)
	}

	return ports[0], nil
}

// joinOpErrors converts a slice of ovsdb.OperationError to a single error
// containing all individual error messages joined together.
func joinOpErrors(opErrs []ovsdb.OperationError) error {
	errs := make([]error, len(opErrs))
	for i, e := range opErrs {
		errs[i] = e
	}
	return errors.Join(errs...)
}
