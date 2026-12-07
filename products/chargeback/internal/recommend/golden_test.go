package recommend

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The recommendations are pinned byte for byte, so moving where a rule
// lives cannot change what an operator is told. The cases reach every cloud
// rule both firing and not firing, and every branch inside each one: a
// saving, an unpriced SKU, an estimate, a clamp, and each threshold on both
// sides. Each row is written as its wire JSON plus the Go type of every
// evidence value, which the JSON alone would not show (an int and a float
// marshal alike).

// goldenPath is the file captured from the rules before they moved. No flag
// rewrites it: a run of the moved rules that differs is a failure, never a
// new golden file.
const goldenPath = "testdata/recommendations.golden"

func goldenCases() []struct {
	name string
	in   Input
} {
	acme := store.CustomerBook{CustomerID: "c-a", CustomerName: "Acme", Status: "active", HasBook: true, BookName: "list", Currency: "OMR", BillStopped: "compute",
		Rates: map[string]store.Decimal{
			"ecs.m7n.2xlarge.8":  "0.80000000",
			"ecs.m7n.xlarge.8":   "0.50000000",
			"ecs.s6.large.2":     "0.10000000",
			"ecs.s6.medium.2":    "0.20000000",
			"ecs.c7.6xlarge.2":   "1.20000000",
			"ecs.c7.4xlarge.2":   "0.90000000",
			"ecs.s6.small.1":     "0.01000000",
			"evs.ssd.gb":         "0.00100000",
			"eip":                "0.02000000",
			"eip.bandwidth_mbps": "0.00500000",
		}}
	noBW := store.CustomerBook{CustomerID: "c-e", CustomerName: "Echo", Status: "active", HasBook: true, BookName: "lean", Currency: "OMR", BillStopped: "compute",
		Rates: map[string]store.Decimal{"eip": "0.02000000"}}
	bravo := store.CustomerBook{CustomerID: "c-b", CustomerName: "Bravo", Status: "active", HasBook: false, Rates: map[string]store.Decimal{}}
	res := func(cid, src, id, kind, name string, attrs map[string]any) store.LiveResource {
		cname := map[string]string{"c-a": "Acme", "c-b": "Bravo", "c-e": "Echo"}[cid]
		return store.LiveResource{CustomerID: cid, CustomerName: cname, SourceID: src, ResourceID: id, Kind: kind, Name: name, Attrs: attrs}
	}
	pipe := func(bw float64, mode, share string) map[string]any {
		return map[string]any{"bandwidth_mbps": bw, "bandwidth_charge_mode": mode, "bandwidth_share_type": share, "bandwidth_id": "bw", "status": "ACTIVE"}
	}

	resources := Input{Now: now, Books: []store.CustomerBook{acme, noBW, bravo}, Resources: []store.LiveResource{
		// stopped-instance-billed: each stopped spelling fires; an unpriced
		// flavor, a book without one and a running instance do not.
		res("c-a", "s", "vm-shutoff", "ecs", "", map[string]any{"flavor": "m7n.xlarge.8", "status": "shutoff"}),
		res("c-a", "s", "vm-stopped", "ecs", "stop-1", map[string]any{"flavor": "m7n.2xlarge.8", "status": "STOPPED"}),
		res("c-a", "s", "vm-shutdown", "ecs", "stop-2", map[string]any{"flavor": "s6.large.2", "status": "SHUTDOWN"}),
		res("c-a", "s", "vm-unpriced", "ecs", "stop-3", map[string]any{"flavor": "x9.huge.1", "status": "SHUTOFF"}),
		res("c-b", "s", "vm-nobook", "ecs", "stop-4", map[string]any{"flavor": "m7n.xlarge.8", "status": "SHUTOFF"}),
		res("c-a", "s", "vm-active", "ecs", "run-1", map[string]any{"flavor": "m7n.xlarge.8", "status": "ACTIVE"}),
		// unattached-volume: priced, unpriced class, and the attached control.
		res("c-a", "s", "vol-ssd", "evs", "v-1", map[string]any{"size_gb": 50.0, "volume_type": "GPSSD", "status": "available"}),
		res("c-a", "s", "vol-hdd", "evs", "v-2", map[string]any{"size_gb": 40, "volume_type": "SATA", "status": "available"}),
		res("c-b", "s", "vol-nobook", "evs", "v-3", map[string]any{"size_gb": "12.5", "volume_type": "SSD", "status": "available"}),
		res("c-a", "s", "vol-used", "evs", "v-4", map[string]any{"size_gb": 50.0, "volume_type": "SSD", "attached_to": "vm-active"}),
		// unbound-eip: DOWN in any case fires, with or without the pipe rate;
		// an ACTIVE address does not.
		res("c-a", "s", "eip-down", "eip", "", map[string]any{"public_ip_address": "10.0.0.1", "bandwidth_mbps": 5.0, "bandwidth_name": "bw-1", "status": "down", "bandwidth_charge_mode": "bandwidth", "bandwidth_share_type": "PER"}),
		res("c-e", "s", "eip-down-nobw", "eip", "ip-2", map[string]any{"public_ip_address": "10.0.0.2", "bandwidth_mbps": 20.0, "status": "DOWN", "bandwidth_charge_mode": "bandwidth", "bandwidth_share_type": "PER"}),
		res("c-a", "s", "eip-up", "eip", "ip-3", map[string]any{"public_ip_address": "10.0.0.3", "bandwidth_mbps": 5.0, "status": "ACTIVE"}),
	}}

	cpu := Input{Now: now, Books: []store.CustomerBook{acme, bravo}, Resources: []store.LiveResource{
		res("c-a", "s", "vm-low", "ecs", "low", map[string]any{"flavor": "m7n.2xlarge.8", "status": "ACTIVE"}),
		res("c-a", "s", "vm-edge", "ecs", "edge", map[string]any{"flavor": "c7.6xlarge.2", "status": "ACTIVE"}),
		res("c-a", "s", "vm-estimate", "ecs", "est", map[string]any{"flavor": "m7n.xlarge.8", "status": "ACTIVE"}),
		res("c-a", "s", "vm-clamp", "ecs", "clamp", map[string]any{"flavor": "s6.large.2", "status": "ACTIVE"}),
		res("c-a", "s", "vm-unpriced", "ecs", "unp", map[string]any{"flavor": "z1.large.4", "status": "ACTIVE"}),
		res("c-b", "s", "vm-nobook", "ecs", "nob", map[string]any{"flavor": "m7n.xlarge.8", "status": "ACTIVE"}),
		res("c-a", "s", "vm-smallest", "ecs", "tiny", map[string]any{"flavor": "s6.small.1", "status": "ACTIVE"}),
		res("c-a", "s", "vm-nosize", "ecs", "odd", map[string]any{"flavor": "custom", "status": "ACTIVE"}),
		res("c-a", "s", "vm-at", "ecs", "at", map[string]any{"flavor": "m7n.2xlarge.8", "status": "ACTIVE"}),
		res("c-a", "s", "vm-few", "ecs", "few", map[string]any{"flavor": "m7n.2xlarge.8", "status": "ACTIVE"}),
		res("c-a", "s", "vol-low", "evs", "disk", map[string]any{"size_gb": 10.0, "volume_type": "SSD", "attached_to": "vm-low"}),
	}, CPUUtil: []store.CPUUtilMean{
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vm-low", Samples: 168, Mean: 3.456},
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vm-edge", Samples: MinCPUSamples, Mean: LowCPUPct - 0.01},
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vm-estimate", Samples: 100, Mean: 1},
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vm-clamp", Samples: 100, Mean: 1},
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vm-unpriced", Samples: 100, Mean: 1},
		{CustomerID: "c-b", SourceID: "s", ResourceID: "vm-nobook", Samples: 100, Mean: 1},
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vm-smallest", Samples: 100, Mean: 1},
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vm-nosize", Samples: 100, Mean: 1},
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vm-at", Samples: 100, Mean: LowCPUPct},
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vm-few", Samples: MinCPUSamples - 1, Mean: 1},
		{CustomerID: "c-a", SourceID: "s", ResourceID: "vol-low", Samples: 100, Mean: 1},
		{CustomerID: "c-a", SourceID: "other", ResourceID: "vm-low", Samples: 100, Mean: 1},
	}}

	traffic := func(id string, hours int, total, peak float64) store.EIPTrafficWindow {
		return store.EIPTrafficWindow{CustomerID: "c-a", SourceID: "s", ResourceID: id, Hours: hours, TotalGB: total, PeakGB: peak}
	}
	bw := Input{Now: now, Books: []store.CustomerBook{acme, noBW}, Resources: []store.LiveResource{
		res("c-a", "s", "bw-shared", "bandwidth", "shared", pipe(300, "bandwidth", "WHOLE")),
		res("c-a", "s", "eip-shared", "eip", "on-shared", pipe(300, "bandwidth", "WHOLE")),
		res("c-a", "s", "eip-metered", "eip", "metered", pipe(300, "traffic", "PER")),
		res("c-a", "s", "vm-fat", "ecs", "vm", map[string]any{"bandwidth_mbps": 300.0, "flavor": "m7n.xlarge.8", "status": "ACTIVE"}),
		res("c-a", "s", "eip-zero", "eip", "zero", pipe(0, "bandwidth", "PER")),
		res("c-a", "s", "eip-edge", "eip", "edge", pipe(40, "bandwidth", "PER")),
		res("c-a", "s", "eip-under", "eip", "under", pipe(39, "bandwidth", "PER")),
		res("c-a", "s", "eip-young", "eip", "young", pipe(300, "bandwidth", "PER")),
		res("c-a", "s", "eip-min", "eip", "min", pipe(300, "bandwidth", "PER")),
		res("c-a", "s", "eip-top", "eip", "top", pipe(2000, "bandwidth", "PER")),
		res("c-a", "s", "eip-busy", "eip", "busy", pipe(5000, "bandwidth", "PER")),
		res("c-e", "s", "eip-norate", "eip", "", pipe(1000, "bandwidth", "PER")),
	}, EIPTraffic: []store.EIPTrafficWindow{
		traffic("bw-shared", 168, 84, 1.2),
		traffic("eip-shared", 168, 84, 1.2),
		traffic("eip-metered", 168, 84, 1.2),
		traffic("vm-fat", 168, 84, 1.2),
		traffic("eip-zero", 168, 84, 1.2),
		traffic("eip-edge", 168, 84, 1.2),
		traffic("eip-under", 168, 84, 1.2),
		traffic("eip-young", MinTrafficHours-1, 10, 0.1),
		traffic("eip-min", MinTrafficHours, 3.3, 0.123),
		traffic("eip-top", 168, 50000, 600),
		traffic("eip-busy", 168, 50000, 600),
		{CustomerID: "c-e", SourceID: "s", ResourceID: "eip-norate", Hours: 200, TotalGB: 1, PeakGB: 0.01},
		traffic("eip-gone", 168, 84, 1.2),
	}}

	converted := fixture()
	for i := range converted.Books {
		if converted.Books[i].CustomerID == "c-a" {
			converted.Books[i].Currency, converted.Books[i].RateToBase = "USD", "2.6"
		}
	}
	converted.ReportingCurrency = "OMR"

	return []struct {
		name string
		in   Input
	}{
		{"every-rule", fixture()},
		{"every-rule-reporting-currency", converted},
		{"resource-rules", resources},
		{"low-cpu", cpu},
		{"oversized-bandwidth", bw},
		{"empty", Input{Now: now}},
	}
}

func renderGolden(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	for _, c := range goldenCases() {
		rows := Evaluate(c.in)
		fmt.Fprintf(&b, "== %s (%d rows)\n", c.name, len(rows))
		for _, r := range rows {
			j, err := json.Marshal(r)
			if err != nil {
				t.Fatalf("%s: marshal %s: %v", c.name, r.ID, err)
			}
			keys := make([]string, 0, len(r.Evidence))
			for k := range r.Evidence {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			types := make([]string, 0, len(keys))
			for _, k := range keys {
				types = append(types, fmt.Sprintf("%s=%T", k, r.Evidence[k]))
			}
			fmt.Fprintf(&b, "%s\n  types: %s\n", j, strings.Join(types, " "))
		}
	}
	return b.Bytes()
}

// TestRecommendationsMatchTheGoldenFile: every recommendation of every case
// is the one recorded before the cloud rules moved, to the byte.
func TestRecommendationsMatchTheGoldenFile(t *testing.T) {
	got := renderGolden(t)
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read the golden file: %v", err)
	}
	if !bytes.Equal(got, want) {
		gl, wl := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
		for i := 0; i < len(gl) || i < len(wl); i++ {
			var g, w string
			if i < len(gl) {
				g = gl[i]
			}
			if i < len(wl) {
				w = wl[i]
			}
			if g != w {
				t.Fatalf("line %d differs from the golden file\n got: %s\nwant: %s", i+1, g, w)
			}
		}
	}
}
