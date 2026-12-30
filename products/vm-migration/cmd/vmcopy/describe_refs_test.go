package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// portgroup returns the identifier of the distributed portgroup of the name
// and sets its VLAN in the simulator, before any command reads it.
func (v *vcenter) portgroup(name string, vlan int32) string {
	v.t.Helper()
	for _, e := range v.m.Map().All("DistributedVirtualPortgroup") {
		pg, ok := e.(*simulator.DistributedVirtualPortgroup)
		if !ok || pg.Name != name {
			continue
		}
		pg.Config.DefaultPortConfig = &types.VMwareDVSPortSetting{
			Vlan: &types.VmwareDistributedVirtualSwitchVlanIdSpec{VlanId: vlan},
		}
		return pg.Reference().Value
	}
	v.t.Fatalf("the simulator has no portgroup %s", name)
	return ""
}

func (v *vcenter) refs(t *testing.T, extra ...string) (result.Result, refsData) {
	t.Helper()
	res := filepath.Join(t.TempDir(), "result")
	code, stdout, stderr := vmcopy(t, newApp(), v.sourceArgs("describe-refs", res, extra...)...)
	if code != exitOK || stdout != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q; want 0 and nothing on stdout", code, stdout, stderr)
	}
	r := readResult(t, res)
	if !r.OK || r.Error != nil || r.Command != "describe-refs" {
		t.Fatalf("result %+v, want an ok describe-refs", r)
	}
	var d refsData
	decodeStrict(t, r.Data, &d)
	return r, d
}

func TestDescribeRefsReportsVLANsAndDatastores(t *testing.T) {
	v := newVCenter(t)
	pg := v.portgroup("DC0_DVPG0", 42)
	ds := v.m.Map().Any("Datastore").Reference().Value
	_, d := v.refs(t,
		"--network", pg, "--network", "dvportgroup-404", "--network", "network-404",
		"--datastore", ds, "--datastore", "datastore-404")
	wantNetworks := map[string]int{pg: 42, "dvportgroup-404": -1, "network-404": -1}
	wantDatastores := map[string]bool{ds: true, "datastore-404": false}
	if !maps.Equal(d.Networks, wantNetworks) || !maps.Equal(d.Datastores, wantDatastores) {
		t.Fatalf("data %+v, want networks %v and datastores %v", d, wantNetworks, wantDatastores)
	}
}

func TestDescribeRefsOfNothing(t *testing.T) {
	v := newVCenter(t)
	r, _ := v.refs(t)
	if string(r.Data) != `{"networks":{},"datastores":{}}` {
		t.Fatalf("data %s, want two empty maps", r.Data)
	}
}

func TestDescribeRefsFailures(t *testing.T) {
	wrong := strings.Repeat("00:", 19) + "00"
	cases := []struct {
		name   string
		refuse string
		extra  []string
		reason result.Reason
		parts  []string
	}{
		{"thumbprint", "", []string{"--thumbprint", wrong, "--network", "dvportgroup-404"}, result.ThumbprintMismatch, []string{"thumbprint"}},
		{"no secret file", "", []string{"--password-file", filepath.Join(t.TempDir(), "none")}, result.LoginFailed, []string{"none"}},
		{"network refused", "DistributedVirtualPortgroup", []string{"--network", "dvportgroup-404"}, result.ReadFailed, []string{"dvportgroup-404"}},
		{"datastore refused", "Datastore", []string{"--datastore", "datastore-404"}, result.ReadFailed, []string{"datastore-404"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := newVCenter(t)
			if c.refuse != "" {
				v.refuseReadsOf(c.refuse)
			}
			res := filepath.Join(t.TempDir(), "result")
			code, _, stderr := vmcopy(t, newApp(), v.sourceArgs("describe-refs", res, c.extra...)...)
			if code != exitFail {
				t.Fatalf("exit %d, want %d; stderr %q", code, exitFail, stderr)
			}
			r := readResult(t, res)
			wantError(t, r, c.reason, c.parts...)
			if r.Data != nil {
				t.Fatalf("data %s, want none", r.Data)
			}
		})
	}
}

func ids(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s-%04d", prefix, i)
	}
	return out
}

func TestDescribeRefsUsageErrors(t *testing.T) {
	base := []string{"describe-refs", "--provider-url", "https://vc.lab.example/sdk", "--thumbprint", strings.Repeat("AB:", 19) + "AB"}
	many := []string{}
	for _, n := range ids("dvportgroup", 200) {
		many = append(many, "--network", n)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"empty network", []string{"--network", ""}, "an identifier cannot be empty"},
		{"network twice", []string{"--network", "dvportgroup-1", "--network", "dvportgroup-1"}, `"dvportgroup-1" is given twice`},
		{"datastore twice", []string{"--datastore", "datastore-1", "--datastore", "datastore-1"}, `"datastore-1" is given twice`},
		{"too many", many, "the 200 networks and 0 datastores given may not fit the result"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := filepath.Join(t.TempDir(), "result")
			args := append(append(append([]string{}, base...), c.args...), "--result-file", res)
			code, stdout, stderr := vmcopy(t, newApp(), args...)
			if code != exitUsage || stdout != "" || !strings.Contains(stderr, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want %d and %q", code, stdout, stderr, exitUsage, c.want)
			}
			noFile(t, res)
		})
	}
}

// Every set of identifiers the check lets through fits the result with the
// longest answers a source can give, and the check is not empty.
func TestRefsFitHoldsTheLongestAnswers(t *testing.T) {
	refused := 0
	for n := 1; n <= 260; n++ {
		for _, split := range [][2]int{{n, 0}, {0, n}, {n / 2, n - n/2}} {
			nets, stores := ids("dvportgroup", split[0]), ids("datastore", split[1])
			if err := refsFit(nets, stores); err != nil {
				refused++
				continue
			}
			worst := refsData{Networks: map[string]int{}, Datastores: map[string]bool{}}
			for _, id := range nets {
				worst.Networks[id] = 4095
			}
			for _, id := range stores {
				worst.Datastores[id] = false
			}
			data, err := json.Marshal(worst)
			if err != nil {
				t.Fatal(err)
			}
			r := result.Result{Schema: result.Schema, Command: "describe-refs", OK: true, Seconds: 86400.999, Data: data}
			if _, err := result.Encode(r); err != nil {
				t.Fatalf("%d networks and %d datastores pass the check but do not fit: %v", split[0], split[1], err)
			}
		}
	}
	if refused == 0 {
		t.Fatal("the check refused no set of identifiers, want the large ones refused")
	}
	if err := refsFit(ids("dvportgroup", 1), ids("datastore", 1)); err != nil {
		t.Fatalf("one network and one datastore refused: %v", err)
	}
}
