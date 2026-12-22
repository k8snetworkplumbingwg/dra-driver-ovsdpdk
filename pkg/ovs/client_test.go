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
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/ovn-kubernetes/libovsdb/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"
)

func TestKbpsFromBytesString(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  int
	}{
		{name: "converts bytes back to kbps", value: "5750000", want: 46000},
		{name: "converts bytes back to kb", value: "256000", want: 2048},
		{name: "zero", value: "0", want: 0},
		{name: "invalid value", value: "not-a-number", want: 0},
		{name: "negative value", value: "-125", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := kbpsFromBytesString(tt.value); got != tt.want {
				t.Errorf("kbpsFromBytesString(%q) = %d, want %d", tt.value, got, tt.want)
			}
		})
	}
}

func TestEgressPolicerRoundTrip(t *testing.T) {
	for _, rate := range []int{1, 1000, 46000, 100000} {
		cfg := egressPolicerOtherConfig(rate, rate)
		if got := kbpsFromBytesString(cfg["cir"]); got != rate {
			t.Errorf("cir round trip for %d = %d", rate, got)
		}
		if got := kbpsFromBytesString(cfg["cbs"]); got != rate {
			t.Errorf("cbs round trip for %d = %d", rate, got)
		}
	}
}

func TestEgressPolicerOtherConfig(t *testing.T) {
	tests := []struct {
		name     string
		rateKbps int
		burstKb  int
		wantCir  string
		wantCbs  string
	}{
		{
			name:     "converts kbps and kb to bytes",
			rateKbps: 46000,
			burstKb:  2048,
			wantCir:  "5750000",
			wantCbs:  "256000",
		},
		{
			name:     "zero values",
			rateKbps: 0,
			burstKb:  0,
			wantCir:  "0",
			wantCbs:  "0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := egressPolicerOtherConfig(tt.rateKbps, tt.burstKb)
			if got["cir"] != tt.wantCir {
				t.Errorf("cir = %q, want %q", got["cir"], tt.wantCir)
			}
			if got["cbs"] != tt.wantCbs {
				t.Errorf("cbs = %q, want %q", got["cbs"], tt.wantCbs)
			}
		})
	}
}

// testSchema is the subset of the Open_vSwitch schema the driver uses. Like
// the real schema, Open_vSwitch and QoS are root tables while Bridge, Port and
// Interface are garbage collected once nothing references them.
const testSchema = `{
  "name": "Open_vSwitch",
  "version": "8.8.0",
  "tables": {
    "Open_vSwitch": {
      "isRoot": true,
      "maxRows": 1,
      "columns": {
        "bridges": {"type": {"key": {"type": "uuid", "refTable": "Bridge"}, "min": 0, "max": "unlimited"}}
      }
    },
    "Bridge": {
      "indexes": [["name"]],
      "columns": {
        "name": {"type": "string", "mutable": false},
        "datapath_type": {"type": "string"},
        "ports": {"type": {"key": {"type": "uuid", "refTable": "Port"}, "min": 0, "max": "unlimited"}}
      }
    },
    "Port": {
      "indexes": [["name"]],
      "columns": {
        "name": {"type": "string", "mutable": false},
        "tag": {"type": {"key": {"type": "integer", "minInteger": 0, "maxInteger": 4095}, "min": 0, "max": 1}},
        "interfaces": {"type": {"key": {"type": "uuid", "refTable": "Interface"}, "min": 1, "max": "unlimited"}},
        "qos": {"type": {"key": {"type": "uuid", "refTable": "QoS"}, "min": 0, "max": 1}},
        "external_ids": {"type": {"key": "string", "value": "string", "min": 0, "max": "unlimited"}},
        "other_config": {"type": {"key": "string", "value": "string", "min": 0, "max": "unlimited"}}
      }
    },
    "Interface": {
      "indexes": [["name"]],
      "columns": {
        "name": {"type": "string", "mutable": false},
        "type": {"type": "string"},
        "options": {"type": {"key": "string", "value": "string", "min": 0, "max": "unlimited"}},
        "ingress_policing_rate": {"type": {"key": {"type": "integer", "minInteger": 0}}},
        "ingress_policing_burst": {"type": {"key": {"type": "integer", "minInteger": 0}}},
        "mtu_request": {"type": {"key": {"type": "integer", "minInteger": 1}, "min": 0, "max": 1}}
      }
    },
    "QoS": {
      "isRoot": true,
      "columns": {
        "type": {"type": "string"},
        "other_config": {"type": {"key": "string", "value": "string", "min": 0, "max": "unlimited"}},
        "external_ids": {"type": {"key": "string", "value": "string", "min": 0, "max": "unlimited"}}
      }
    }
  }
}`

// newTestClient starts an in-memory OVSDB server holding two DPDK bridges,
// br0 and br1, and returns an ovsClient connected to it through New.
func newTestClient(t *testing.T) *ovsClient {
	t.Helper()

	var schema ovsdb.DatabaseSchema
	require.NoError(t, json.Unmarshal([]byte(testSchema), &schema))
	clientModel, err := newClientDBModel()
	require.NoError(t, err)
	dbModel, errs := model.NewDatabaseModel(schema, clientModel)
	require.Empty(t, errs)

	logger := klog.Background()
	db := inmemory.NewDatabase(map[string]model.ClientDBModel{"Open_vSwitch": clientModel}, &logger)
	srv, err := server.NewOvsdbServer(db, &logger, dbModel)
	require.NoError(t, err)

	// os.MkdirTemp rather than t.TempDir keeps the socket path below the
	// unix socket path length limit.
	dir, err := os.MkdirTemp("", "ovsdb")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	go func() {
		if err := srv.Serve("unix", filepath.Join(dir, "db.sock")); err != nil {
			t.Errorf("serve OVSDB: %v", err)
		}
	}()
	t.Cleanup(srv.Close)
	require.Eventually(t, srv.Ready, 5*time.Second, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c, err := New(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(c.Close)

	var ops []ovsdb.Operation
	var bridgeUUIDs []string
	for _, name := range []string{"br0", "br1"} {
		br := &Bridge{UUID: "new" + name, Name: name, DatapathType: "netdev"}
		brOps, err := c.client.Create(br)
		require.NoError(t, err)
		ops = append(ops, brOps...)
		bridgeUUIDs = append(bridgeUUIDs, br.UUID)
	}
	rootOps, err := c.client.Create(&OpenvSwitch{UUID: "newroot", Bridges: bridgeUUIDs})
	require.NoError(t, err)
	ops = append(ops, rootOps...)
	transact(t, c, ops)

	require.Eventually(t, func() bool {
		ok0, _ := c.BridgeExists("br0")
		ok1, _ := c.BridgeExists("br1")
		return ok0 && ok1
	}, 5*time.Second, 10*time.Millisecond)
	return c
}

// transact runs ops and fails the test on any error.
func transact(t *testing.T, c *ovsClient, ops []ovsdb.Operation) {
	t.Helper()
	results, err := c.client.Transact(context.Background(), ops...)
	require.NoError(t, err)
	opErrs, err := ovsdb.CheckOperationResults(results, ops)
	require.NoError(t, err, "operation errors: %v", opErrs)
}

// listQoS returns all the QoS rows in the database.
func listQoS(t *testing.T, c *ovsClient) []*QoS {
	t.Helper()
	ops, err := c.client.Select(&QoS{})
	require.NoError(t, err)
	results, err := c.client.Transact(context.Background(), ops...)
	require.NoError(t, err)
	var qoses []*QoS
	require.NoError(t, c.client.GetSelectResults(ops, results, &qoses))
	return qoses
}

// getPort returns the named port, failing the test if it does not exist.
func getPort(t *testing.T, c *ovsClient, name string) *Port {
	t.Helper()
	port, err := c.findPort(context.Background(), name)
	require.NoError(t, err)
	require.NotNil(t, port, "port %q not found", name)
	return port
}

// getQoS returns the QoS row with the given UUID, or nil.
func getQoS(t *testing.T, c *ovsClient, uuid string) *QoS {
	t.Helper()
	qos, err := c.findQoS(context.Background(), uuid)
	require.NoError(t, err)
	return qos
}

// createPort creates a vhost-user port on bridge with the given external_ids
// and egress rate (0 for none), and waits until the bridge cache sees it.
func createPort(t *testing.T, c *ovsClient, bridge, name string, externalIDs map[string]string, egressKbps int) {
	t.Helper()
	params := &OvsPortParams{ExternalIDs: externalIDs, Mtu: 1500, EgressRate: egressKbps}
	if egressKbps > 0 {
		params.EgressBurst = egressKbps
	}
	require.NoError(t, c.CreatePort(context.Background(), bridge, name, "/tmp/"+name, params))

	port := getPort(t, c, name)
	require.Eventually(t, func() bool {
		br, err := c.findBridgeWithPort(context.Background(), port)
		return err == nil && br.Name == bridge
	}, 5*time.Second, 10*time.Millisecond)
}

// attachForeignQoS creates a QoS row that the driver does not own and makes
// the named port reference it, as another OVSDB client could. It returns the
// UUID of the QoS row.
func attachForeignQoS(t *testing.T, c *ovsClient, portName string) string {
	t.Helper()
	port := getPort(t, c, portName)
	qosUUID := "foreignqos"
	qosOps, err := c.client.Create(&QoS{
		UUID:        qosUUID,
		Type:        "linux-htb",
		OtherConfig: map[string]string{"max-rate": "1000000"},
		ExternalIDs: map[string]string{"owner": "someone-else"},
	})
	require.NoError(t, err)
	portRef := &Port{UUID: port.UUID, QoS: &qosUUID}
	portOps, err := c.client.Where(portRef).Update(portRef, &portRef.QoS)
	require.NoError(t, err)
	transact(t, c, append(qosOps, portOps...))

	port = getPort(t, c, portName)
	require.NotNil(t, port.QoS)
	return *port.QoS
}

func portNames(infos []PortInfo) []string {
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		names = append(names, info.PortName)
	}
	sort.Strings(names)
	return names
}

func TestListPortsWithExternalIDValueFilter(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	createPort(t, c, "br0", "vhu-a", map[string]string{ExternalIDPortConfig: "ns/a"}, 0)
	createPort(t, c, "br0", "vhu-b", map[string]string{ExternalIDPortConfig: "ns/b"}, 1000)
	createPort(t, c, "br1", "vhu-a2", map[string]string{ExternalIDPortConfig: "ns/a", "other": "x"}, 0)
	createPort(t, c, "br0", "vhu-none", map[string]string{"other": "ns/a"}, 0)
	createPort(t, c, "br0", "vhu-empty", map[string]string{ExternalIDPortConfig: ""}, 0)

	tests := []struct {
		name  string
		value string
		want  []string
	}{
		{name: "empty value matches any non-empty value", value: "", want: []string{"vhu-a", "vhu-a2", "vhu-b"}},
		{name: "value selects matching ports", value: "ns/a", want: []string{"vhu-a", "vhu-a2"}},
		{name: "value matching no port", value: "ns/missing", want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infos, err := c.ListPortsWithExternalID(ctx, ExternalIDPortConfig, tt.value)
			require.NoError(t, err)
			assert.Equal(t, tt.want, portNames(infos))
		})
	}

	infos, err := c.ListPortsWithExternalID(ctx, ExternalIDPortConfig, "ns/b")
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.Equal(t, "br0", infos[0].BridgeName)
	assert.Equal(t, PortRateLimits{EgressRateKbps: 1000, EgressBurstKb: 1000}, infos[0].Current)
}

func TestListPortsWithExternalIDSkipsPortWithoutBridge(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	createPort(t, c, "br0", "vhu-0", map[string]string{ExternalIDPortConfig: "ns/a"}, 0)
	createPort(t, c, "br1", "vhu-1", map[string]string{ExternalIDPortConfig: "ns/a"}, 0)

	// Simulate a Bridge cache lagging behind the Port select: drop br1 from
	// the cache while its port is still in the database.
	br1 := &Bridge{Name: "br1"}
	require.NoError(t, c.client.Get(ctx, br1))
	require.NoError(t, c.client.Cache().Table("Bridge").Delete(br1.UUID))

	infos, err := c.ListPortsWithExternalID(ctx, ExternalIDPortConfig, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"vhu-0"}, portNames(infos))
}

func TestQoSOwnershipMarker(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	t.Run("CreatePort", func(t *testing.T) {
		createPort(t, c, "br0", "vhu-create", nil, 1000)
		port := getPort(t, c, "vhu-create")
		require.NotNil(t, port.QoS)
		qos := getQoS(t, c, *port.QoS)
		require.NotNil(t, qos)
		assert.Equal(t, ExternalIDOwnerValue, qos.ExternalIDs[ExternalIDOwner])
	})

	t.Run("SetPortRateLimits", func(t *testing.T) {
		createPort(t, c, "br0", "vhu-set", nil, 0)
		require.Nil(t, getPort(t, c, "vhu-set").QoS)
		require.NoError(t, c.SetPortRateLimits(ctx, "vhu-set", PortRateLimits{EgressRateKbps: 2000, EgressBurstKb: 100}))
		port := getPort(t, c, "vhu-set")
		require.NotNil(t, port.QoS)
		qos := getQoS(t, c, *port.QoS)
		require.NotNil(t, qos)
		assert.Equal(t, ExternalIDOwnerValue, qos.ExternalIDs[ExternalIDOwner])
		assert.Equal(t, egressPolicerOtherConfig(2000, 100), qos.OtherConfig)
	})
}

func TestSetPortRateLimitsOwnedQoS(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()
	createPort(t, c, "br0", "vhu-0", nil, 1000)
	qosUUID := *getPort(t, c, "vhu-0").QoS

	// Updating the rate rewrites the driver's QoS row in place.
	require.NoError(t, c.SetPortRateLimits(ctx, "vhu-0", PortRateLimits{EgressRateKbps: 3000, EgressBurstKb: 300}))
	port := getPort(t, c, "vhu-0")
	require.NotNil(t, port.QoS)
	assert.Equal(t, qosUUID, *port.QoS)
	assert.Equal(t, egressPolicerOtherConfig(3000, 300), getQoS(t, c, qosUUID).OtherConfig)

	// Disabling egress removes both the reference and the row.
	require.NoError(t, c.SetPortRateLimits(ctx, "vhu-0", PortRateLimits{}))
	assert.Nil(t, getPort(t, c, "vhu-0").QoS)
	assert.Nil(t, getQoS(t, c, qosUUID))
}

func TestSetPortRateLimitsRefusesForeignQoS(t *testing.T) {
	tests := []struct {
		name   string
		limits PortRateLimits
	}{
		{name: "update egress", limits: PortRateLimits{IngressRateKbps: 500, EgressRateKbps: 2000, EgressBurstKb: 100}},
		{name: "remove egress", limits: PortRateLimits{IngressRateKbps: 500}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t)
			createPort(t, c, "br0", "vhu-0", nil, 0)
			qosUUID := attachForeignQoS(t, c, "vhu-0")
			before := getQoS(t, c, qosUUID)

			err := c.SetPortRateLimits(context.Background(), "vhu-0", tt.limits)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not owned by the driver")

			// Nothing was modified: not the QoS row, not the port's
			// reference to it, not the ingress policing.
			assert.Equal(t, before, getQoS(t, c, qosUUID))
			port := getPort(t, c, "vhu-0")
			require.NotNil(t, port.QoS)
			assert.Equal(t, qosUUID, *port.QoS)
			iface := &Interface{Name: "vhu-0"}
			ops, err := c.client.Where(iface).Select(iface)
			require.NoError(t, err)
			results, err := c.client.Transact(context.Background(), ops...)
			require.NoError(t, err)
			var ifaces []*Interface
			require.NoError(t, c.client.GetSelectResults(ops, results, &ifaces))
			require.Len(t, ifaces, 1)
			assert.Equal(t, 0, ifaces[0].IngressPolicingRate)
		})
	}
}

func TestDeletePortQoS(t *testing.T) {
	ctx := context.Background()

	t.Run("owned QoS is deleted", func(t *testing.T) {
		c := newTestClient(t)
		createPort(t, c, "br0", "vhu-0", nil, 1000)
		qosUUID := *getPort(t, c, "vhu-0").QoS

		require.NoError(t, c.DeletePort(ctx, "br0", "vhu-0"))
		port, err := c.findPort(ctx, "vhu-0")
		require.NoError(t, err)
		assert.Nil(t, port)
		assert.Nil(t, getQoS(t, c, qosUUID))
	})

	t.Run("foreign QoS is kept", func(t *testing.T) {
		c := newTestClient(t)
		createPort(t, c, "br0", "vhu-0", nil, 0)
		qosUUID := attachForeignQoS(t, c, "vhu-0")
		before := getQoS(t, c, qosUUID)

		require.NoError(t, c.DeletePort(ctx, "br0", "vhu-0"))
		port, err := c.findPort(ctx, "vhu-0")
		require.NoError(t, err)
		assert.Nil(t, port)
		assert.Equal(t, before, getQoS(t, c, qosUUID))
	})

	t.Run("port without QoS", func(t *testing.T) {
		c := newTestClient(t)
		createPort(t, c, "br0", "vhu-0", nil, 0)

		require.NoError(t, c.DeletePort(ctx, "br0", "vhu-0"))
		port, err := c.findPort(ctx, "vhu-0")
		require.NoError(t, err)
		assert.Nil(t, port)
	})
}

func TestDeleteOrphanQoS(t *testing.T) {
	c := newTestClient(t)
	ctx := context.Background()

	// An owned QoS still referenced by a port, and one referenced by a port
	// using a foreign QoS, must both survive.
	createPort(t, c, "br0", "vhu-owned", nil, 1000)
	referencedOwned := *getPort(t, c, "vhu-owned").QoS
	createPort(t, c, "br0", "vhu-foreign", nil, 0)
	referencedForeign := attachForeignQoS(t, c, "vhu-foreign")

	// Orphans: two owned rows, as left behind by transient ports removed on
	// an OVS restart, and one foreign row that is not ours to delete.
	var ops []ovsdb.Operation
	for i, qos := range []*QoS{
		{UUID: "orphan0", Type: "egress-policer", ExternalIDs: ownerExternalIDs()},
		{UUID: "orphan1", Type: "egress-policer", ExternalIDs: ownerExternalIDs()},
		{UUID: "orphanforeign", Type: "egress-policer", ExternalIDs: map[string]string{ExternalIDOwner: "false"}},
	} {
		qos.OtherConfig = egressPolicerOtherConfig(1000*(i+1), 100)
		qosOps, err := c.client.Create(qos)
		require.NoError(t, err)
		ops = append(ops, qosOps...)
	}
	transact(t, c, ops)
	require.Len(t, listQoS(t, c), 5)

	n, err := c.DeleteOrphanQoS(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	remaining := make(map[string]*QoS)
	for _, qos := range listQoS(t, c) {
		remaining[qos.UUID] = qos
	}
	require.Len(t, remaining, 3)
	assert.Contains(t, remaining, referencedOwned)
	assert.Contains(t, remaining, referencedForeign)
	var foreignOrphanKept bool
	for _, qos := range remaining {
		if qos.ExternalIDs[ExternalIDOwner] == "false" {
			foreignOrphanKept = true
		}
	}
	assert.True(t, foreignOrphanKept, "foreign orphan QoS was deleted")

	// Nothing left to clean up.
	n, err = c.DeleteOrphanQoS(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}
