package openova

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// vmObject is the VirtualMachine composite resource of a bp-virtual-machine
// Application as the chart renders it. The DESIRED power state in the spec is
// always Running, so a collector that read it instead of status.powerState
// would bill a stopped machine; power "" leaves the status unreported. The
// labels are written as the chart writes them, not from the collector's
// constants, so a change on either side fails here.
func vmObject(ns, name, uid string, created time.Time, flavor string, rootGiB int64, data []int64, power string) *unstructured.Unstructured {
	disks := []any{}
	for i, g := range data {
		disks = append(disks, map[string]any{"name": fmt.Sprintf("data%d", i), "sizeGiB": g})
	}
	obj := map[string]any{
		"apiVersion": "compose.openova.io/v1alpha1",
		"kind":       "VirtualMachine",
		"metadata": map[string]any{
			"namespace":         ns,
			"name":              name,
			"uid":               uid,
			"creationTimestamp": created.UTC().Format(time.RFC3339),
			"labels": map[string]any{
				"catalyst.openova.io/blueprint": "bp-virtual-machine",
				"app.kubernetes.io/name":        "bp-virtual-machine",
				"app.kubernetes.io/instance":    name,
			},
		},
		"spec": map[string]any{
			"flavor":     flavor,
			"image":      "ubuntu-24.04",
			"powerState": "Running",
			"rootDisk":   map[string]any{"sizeGiB": rootGiB},
			"dataDisks":  disks,
		},
	}
	if power != "" {
		obj["status"] = map[string]any{"powerState": power}
	}
	return &unstructured.Unstructured{Object: obj}
}

func vmSpec(u *unstructured.Unstructured) map[string]any { return u.Object["spec"].(map[string]any) }

// gbOf is a size in GiB in decimal GB, multiplied at run time as the
// collector does (a constant expression would be exact and differ in the
// last bit).
func gbOf(gib int64) float64 { return float64(gib) * gibToGB }

// vmRecords are the records of the source written for virtual machines,
// keyed SKU|HH:MM.
func vmRecords(t *testing.T, repo *fakeRepo, slug string) map[string]store.UsageRecord {
	t.Helper()
	cust, ok := repo.customerBySlug(slug)
	if !ok {
		t.Fatalf("customer %s absent", slug)
	}
	srcs := repo.sourcesOf(cust.ID)
	if len(srcs) != 1 {
		t.Fatalf("sources of %s = %d, want the one platform source", slug, len(srcs))
	}
	if srcs[0].Kind != store.SourceKindOrg {
		t.Fatalf("source of %s is a %q, want the Organization's %q source", slug, srcs[0].Kind, store.SourceKindOrg)
	}
	var recs []store.UsageRecord
	for _, r := range repo.usageRecords(srcs[0].ID) {
		if r.ResourceKind == "k8s-vm" {
			recs = append(recs, r)
		}
	}
	m := recordMap(recs)
	if len(m) != len(recs) {
		t.Fatalf("%d virtual machine records collapse to %d keys", len(recs), len(m))
	}
	return m
}

func sortedKeys(m map[string]store.UsageRecord) []string {
	out := keysOf(m)
	sort.Strings(out)
	return out
}

// TestPlatformCollectorVMPowerAndDisks: every combination of the power state
// the cloud reports and the disks the Application was installed with. The
// disk (root plus data disks, GiB → GB) bills every hour on k8s.pvc_gb; the
// compute hour vm.<flavor> bills only while status.powerState is exactly
// Running — Stopped, a lower-case running, Unknown and an unreported state
// bill none, whatever the desired state in the spec says.
func TestPlatformCollectorVMPowerAndDisks(t *testing.T) {
	type disks struct {
		name           string
		data           []int64
		half, full     string // disk GB-hours of the 30-minute and the full slice
		totalGiBFactor float64
	}
	diskCases := []disks{
		{"root only", nil, "21.474836", "42.949673", gbOf(40)},                               // 40 GiB = 42.94967296 GB
		{"root and two data disks", []int64{100, 60}, "107.374182", "214.748365", gbOf(200)}, // 200 GiB
	}
	powers := []struct {
		power   string
		running bool
	}{
		{"Running", true},
		{"Stopped", false},
		{"running", false},
		{"Unknown", false},
		{"", false},
	}
	for _, dc := range diskCases {
		for _, pc := range powers {
			t.Run(fmt.Sprintf("%s/power=%q", dc.name, pc.power), func(t *testing.T) {
				repo := newFakeRepo()
				cust := repo.addActiveCustomer("acme")
				now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
				c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
				c.ObserveNamespace(orgNamespace("acme"))
				vm := vmObject("acme", "web-vm", "vm-uid-1", time.Date(2026, 12, 10, 10, 30, 0, 0, time.UTC), "s6.large.2", 40, dc.data, pc.power)
				if err := c.ObserveVM(vm); err != nil {
					t.Fatal(err)
				}
				if _, err := c.EmitOrg(context.Background(), "acme"); err != nil {
					t.Fatal(err)
				}
				m := vmRecords(t, repo, "acme")
				want := map[string]string{
					SKUPVC + "|10:30": dc.half,
					SKUPVC + "|11:00": dc.full,
				}
				if pc.running {
					want["vm.s6.large.2|10:30"] = "0.500000"
					want["vm.s6.large.2|11:00"] = "1.000000"
				}
				if len(m) != len(want) {
					t.Fatalf("records %v, want %d", sortedKeys(m), len(want))
				}
				src := repo.sourcesOf(cust.ID)[0]
				for k, q := range want {
					r, ok := m[k]
					if !ok {
						t.Fatalf("record %s absent; have %v", k, sortedKeys(m))
					}
					if string(r.Quantity) != q {
						t.Fatalf("%s quantity = %s, want %s", k, r.Quantity, q)
					}
					if r.CustomerID != cust.ID || r.SourceID != src.ID || r.ResourceID != "vm/vm-uid-1" || r.ResourceKind != "k8s-vm" {
						t.Fatalf("%s attribution = %s/%s/%s/%s", k, r.CustomerID, r.SourceID, r.ResourceID, r.ResourceKind)
					}
					wantUnit, wantClass := UnitPVC, store.MeterClassPlatformStorage
					if strings.HasPrefix(k, "vm.") {
						wantUnit, wantClass = "hour", store.MeterClassComputeInstance
					}
					if r.Unit != wantUnit || r.MeterClass != wantClass {
						t.Fatalf("%s unit/class = %s/%s, want %s/%s", k, r.Unit, r.MeterClass, wantUnit, wantClass)
					}
					var lb map[string]any
					if err := json.Unmarshal(r.Labels, &lb); err != nil {
						t.Fatal(err)
					}
					if lb["kind"] != "vm" || lb["name"] != "acme/web-vm" || lb["namespace"] != "acme" || lb["tier"] != nil {
						t.Fatalf("%s labels = %s", k, r.Labels)
					}
					if got := fmt.Sprint(lb["tags"]); got != "map[app:bp-virtual-machine instance:web-vm]" {
						t.Fatalf("%s tags = %s, want the Application's name and instance labels", k, got)
					}
				}
				tr := c.res["vm/vm-uid-1"]
				if tr.DiskGB != dc.totalGiBFactor || tr.Running != pc.running || tr.Flavor != "s6.large.2" {
					t.Fatalf("tracked size = %s/%v/%v, want s6.large.2/%v/%v", tr.Flavor, tr.DiskGB, tr.Running, dc.totalGiBFactor, pc.running)
				}
			})
		}
	}
}

// TestPlatformCollectorVMPowerAndResizeMidHour: a machine stopped at 10:20
// and started again at 10:40 on a bigger flavor with a new data disk bills
// each part of the hour at the size in force for it; an update that changes
// nothing billable records no transition.
func TestPlatformCollectorVMPowerAndResizeMidHour(t *testing.T) {
	repo := newFakeRepo()
	repo.addActiveCustomer("acme")
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.ObserveNamespace(orgNamespace("acme"))
	created := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	steps := []struct {
		at     time.Time
		flavor string
		data   []int64
		power  string
	}{
		{created, "s6.large.2", nil, "Running"},
		{time.Date(2026, 12, 10, 10, 20, 0, 0, time.UTC), "s6.large.2", nil, "Stopped"},
		{time.Date(2026, 12, 10, 10, 40, 0, 0, time.UTC), "c7.xlarge.4", []int64{60}, "Running"},
		{time.Date(2026, 12, 10, 10, 50, 0, 0, time.UTC), "c7.xlarge.4", []int64{60}, "Running"},
	}
	for _, s := range steps {
		now = s.at
		if err := c.ObserveVM(vmObject("acme", "web-vm", "vm-uid-1", created, s.flavor, 40, s.data, s.power)); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(c.res["vm/vm-uid-1"].Transitions); n != 3 {
		t.Fatalf("transitions = %d, want 3 (created, stopped, resized and started); the unchanged update adds none", n)
	}
	now = time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	if _, err := c.EmitOrg(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	m := vmRecords(t, repo, "acme")
	want := map[string]struct {
		qty string
		end time.Time
	}{
		SKUPVC + "|09:00":      {"42.949673", time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)},
		"vm.s6.large.2|09:00":  {"1.000000", time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)},
		SKUPVC + "|10:00":      {"14.316558", time.Date(2026, 12, 10, 10, 20, 0, 0, time.UTC)}, // 20 min × 42.94967296 GB
		"vm.s6.large.2|10:00":  {"0.333333", time.Date(2026, 12, 10, 10, 20, 0, 0, time.UTC)},
		SKUPVC + "|10:20":      {"14.316558", time.Date(2026, 12, 10, 10, 40, 0, 0, time.UTC)}, // stopped: the disk only
		SKUPVC + "|10:40":      {"35.791394", time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)},  // 20 min × 100 GiB
		"vm.c7.xlarge.4|10:40": {"0.333333", time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)},
	}
	if len(m) != len(want) {
		t.Fatalf("records %v, want %d", sortedKeys(m), len(want))
	}
	for k, w := range want {
		r, ok := m[k]
		if !ok {
			t.Fatalf("record %s absent; have %v", k, sortedKeys(m))
		}
		if string(r.Quantity) != w.qty || !r.WindowEnd.Equal(w.end) {
			t.Fatalf("%s = %s until %v, want %s until %v", k, r.Quantity, r.WindowEnd, w.qty, w.end)
		}
	}
}

// TestPlatformCollectorVMDeletionClosesTheWindow: a machine bills to its
// deletion instant and not an hour longer, whether the deletion arrives as an
// update carrying the deletion timestamp or as the delete event; a delete
// event after the update keeps the earlier instant.
func TestPlatformCollectorVMDeletionClosesTheWindow(t *testing.T) {
	deletedAt := time.Date(2026, 12, 10, 12, 30, 0, 0, time.UTC)
	for _, way := range []string{"delete event", "update then delete event"} {
		t.Run(way, func(t *testing.T) {
			repo := newFakeRepo()
			repo.addActiveCustomer("acme")
			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
			c.ObserveNamespace(orgNamespace("acme"))
			vm := vmObject("acme", "web-vm", "vm-uid-1", time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC), "s6.large.2", 40, nil, "Running")
			if err := c.ObserveVM(vm); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, err := c.EmitOrg(ctx, "acme"); err != nil {
				t.Fatal(err)
			}
			now = time.Date(2026, 12, 10, 13, 0, 0, 0, time.UTC)
			gone := vmObject("acme", "web-vm", "vm-uid-1", time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC), "s6.large.2", 40, nil, "Running")
			gone.SetDeletionTimestamp(&metav1.Time{Time: deletedAt})
			if way == "update then delete event" {
				if err := c.ObserveVM(gone); err != nil {
					t.Fatal(err)
				}
				c.ObserveVMDeleted(vmObject("acme", "web-vm", "vm-uid-1", time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC), "s6.large.2", 40, nil, "Running"))
			} else {
				c.ObserveVMDeleted(gone)
			}
			if _, err := c.EmitOrg(ctx, "acme"); err != nil {
				t.Fatal(err)
			}
			m := vmRecords(t, repo, "acme")
			want := map[string]string{
				SKUPVC + "|11:00":     "42.949673",
				"vm.s6.large.2|11:00": "1.000000",
				SKUPVC + "|12:00":     "21.474836",
				"vm.s6.large.2|12:00": "0.500000",
			}
			if len(m) != len(want) {
				t.Fatalf("records %v, want %d: billing must stop at the deletion", sortedKeys(m), len(want))
			}
			for k, q := range want {
				r, ok := m[k]
				if !ok {
					t.Fatalf("record %s absent; have %v", k, sortedKeys(m))
				}
				if string(r.Quantity) != q {
					t.Fatalf("%s quantity = %s, want %s", k, r.Quantity, q)
				}
				if strings.HasSuffix(k, "|12:00") && !r.WindowEnd.Equal(deletedAt) {
					t.Fatalf("%s window_end = %v, want the deletion instant", k, r.WindowEnd)
				}
			}
		})
	}
}

// TestPlatformCollectorVMLaterObservationReopens: the latest observation of a
// machine stands; a close followed by an observation of the same live object
// (no deletion timestamp) keeps the machine billed through the hour.
func TestPlatformCollectorVMLaterObservationReopens(t *testing.T) {
	repo := newFakeRepo()
	repo.addActiveCustomer("acme")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.ObserveNamespace(orgNamespace("acme"))
	created := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	if err := c.ObserveVM(vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.EmitOrg(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	now = time.Date(2026, 12, 10, 12, 30, 0, 0, time.UTC)
	c.ObserveVMDeleted(vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running"))
	if err := c.ObserveVM(vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")); err != nil {
		t.Fatal(err)
	}
	now = time.Date(2026, 12, 10, 13, 0, 0, 0, time.UTC)
	if _, err := c.EmitOrg(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	m := vmRecords(t, repo, "acme")
	want := map[string]string{
		SKUPVC + "|11:00":     "42.949673",
		"vm.s6.large.2|11:00": "1.000000",
		SKUPVC + "|12:00":     "42.949673",
		"vm.s6.large.2|12:00": "1.000000",
	}
	if len(m) != len(want) {
		t.Fatalf("records %v, want %d", sortedKeys(m), len(want))
	}
	for k, q := range want {
		r, ok := m[k]
		if !ok {
			t.Fatalf("record %s absent; have %v", k, sortedKeys(m))
		}
		if string(r.Quantity) != q {
			t.Fatalf("%s quantity = %s, want %s: the later observation must reopen the window", k, r.Quantity, q)
		}
	}
}

// TestPlatformCollectorVMNotTracked: a composite resource that is not a
// bp-virtual-machine Application, or that sits outside an Organization
// namespace, is no usage of any Organization.
func TestPlatformCollectorVMNotTracked(t *testing.T) {
	created := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	cases := map[string]*unstructured.Unstructured{
		"no blueprint label": func() *unstructured.Unstructured {
			u := vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")
			u.SetLabels(map[string]string{"app.kubernetes.io/name": "bp-virtual-machine"})
			return u
		}(),
		"another blueprint": func() *unstructured.Unstructured {
			u := vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")
			u.SetLabels(map[string]string{"catalyst.openova.io/blueprint": "bp-wordpress"})
			return u
		}(),
		"namespace of no Organization": vmObject("other", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running"),
		"platform stack of the Organization": func() *unstructured.Unstructured {
			u := vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")
			u.SetLabels(map[string]string{"catalyst.openova.io/blueprint": "bp-virtual-machine", "app.kubernetes.io/instance": "bp-agenity"})
			return u
		}(),
	}
	for name, u := range cases {
		t.Run(name, func(t *testing.T) {
			c := &PlatformCollector{Repo: newFakeRepo(), Metrics: metrics.New(), Now: func() time.Time { return created.Add(time.Hour) }}
			c.ObserveNamespace(orgNamespace("acme"))
			c.mu.Lock()
			c.dirty = map[string]bool{}
			c.mu.Unlock()
			if err := c.ObserveVM(u); err != nil {
				t.Fatalf("an object not metered is no error: %v", err)
			}
			if len(c.res) != 0 || len(c.dirty) != 0 {
				t.Fatalf("tracked %d resources, dirty %v; want none", len(c.res), c.dirty)
			}
		})
	}
}

// TestPlatformCollectorVMUnreadable: every field the size and the power
// state are read from, in every shape the schema never admits. A machine seen
// for the first time is not tracked (never billed as an empty machine); a
// machine already tracked keeps its last good size; the informer path counts
// each on the unreadable metric.
func TestPlatformCollectorVMUnreadable(t *testing.T) {
	created := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		break_ func(u *unstructured.Unstructured)
		errHas string
	}{
		{"flavor missing", func(u *unstructured.Unstructured) { delete(vmSpec(u), "flavor") }, "spec.flavor"},
		{"flavor empty", func(u *unstructured.Unstructured) { vmSpec(u)["flavor"] = "" }, "spec.flavor"},
		{"flavor upper case", func(u *unstructured.Unstructured) { vmSpec(u)["flavor"] = "S6.Large.2" }, "spec.flavor"},
		{"flavor trailing dot", func(u *unstructured.Unstructured) { vmSpec(u)["flavor"] = "s6." }, "spec.flavor"},
		{"flavor of 64 characters", func(u *unstructured.Unstructured) { vmSpec(u)["flavor"] = strings.Repeat("a", 64) }, "spec.flavor"},
		{"flavor not a string", func(u *unstructured.Unstructured) { vmSpec(u)["flavor"] = int64(6) }, "spec.flavor"},
		{"root disk missing", func(u *unstructured.Unstructured) { delete(vmSpec(u), "rootDisk") }, "spec.rootDisk.sizeGiB is missing"},
		{"root disk not an object", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = "40" }, "spec.rootDisk.sizeGiB"},
		{"root size missing", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{} }, "spec.rootDisk.sizeGiB is missing"},
		{"root size zero", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": int64(0)} }, "not a positive size"},
		{"root size negative", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": int64(-5)} }, "not a positive size"},
		{"root size fractional", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": 1.5} }, "not a whole number"},
		{"root size beyond the integer range", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": 1e10} }, "out of range"},
		{"root size beyond the int64 range", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": 1e30} }, "out of range"},
		{"root size int64 beyond the integer range", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": int64(1) << 40} }, "out of range"},
		{"root size int beyond the integer range", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": 1 << 40} }, "out of range"},
		{"root size negative float64", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": -5.0} }, "not a positive size"},
		{"root size a string", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": "40"} }, "not a number"},
		{"data disks not a list", func(u *unstructured.Unstructured) { vmSpec(u)["dataDisks"] = map[string]any{"sizeGiB": int64(10)} }, "spec.dataDisks is a"},
		{"data disk not an object", func(u *unstructured.Unstructured) { vmSpec(u)["dataDisks"] = []any{"100"} }, "spec.dataDisks[0] is a"},
		{"data disk size missing", func(u *unstructured.Unstructured) {
			vmSpec(u)["dataDisks"] = []any{map[string]any{"name": "d0", "sizeGiB": int64(10)}, map[string]any{"name": "d1"}}
		}, "spec.dataDisks[1].sizeGiB is missing"},
		{"data disk size zero", func(u *unstructured.Unstructured) {
			vmSpec(u)["dataDisks"] = []any{map[string]any{"sizeGiB": int64(0)}}
		}, "not a positive size"},
		{"power state not a string", func(u *unstructured.Unstructured) { u.Object["status"] = map[string]any{"powerState": int64(1)} }, "status.powerState"},
		{"status not an object", func(u *unstructured.Unstructured) { u.Object["status"] = "Running" }, "status.powerState"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, []int64{100}, "Running")
			tc.break_(bad)

			// First sight: an error, nothing tracked, nothing to emit.
			c := &PlatformCollector{Repo: newFakeRepo(), Metrics: metrics.New(), Now: func() time.Time { return created.Add(time.Hour) }}
			c.ObserveNamespace(orgNamespace("acme"))
			c.mu.Lock()
			c.dirty = map[string]bool{}
			c.mu.Unlock()
			err := c.ObserveVM(bad)
			if err == nil || !strings.Contains(err.Error(), tc.errHas) || !strings.Contains(err.Error(), "acme/web-vm") {
				t.Fatalf("error = %v, want one naming acme/web-vm and %q", err, tc.errHas)
			}
			if len(c.res) != 0 || len(c.dirty) != 0 {
				t.Fatalf("an unreadable machine was tracked: %d resources, dirty %v", len(c.res), c.dirty)
			}

			// Already tracked: the last good size stands; the event is counted.
			reg := metrics.New()
			c = &PlatformCollector{Repo: newFakeRepo(), Metrics: reg, Now: func() time.Time { return created.Add(time.Hour) }}
			c.ObserveNamespace(orgNamespace("acme"))
			if err := c.ObserveVM(vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, []int64{100}, "Running")); err != nil {
				t.Fatal(err)
			}
			c.vmEvent(bad)
			if got := reg.Get("chargeback_platform_vm_unreadable_total", nil); got != 1 {
				t.Fatalf("chargeback_platform_vm_unreadable_total = %v, want 1", got)
			}
			tr := c.res["vm/vm-uid-1"]
			if got, want := vmShapeOf(tr), "vm=s6.large.2,gb="+fmtFactor(gbOf(140))+",run=1"; got != want || len(tr.Transitions) != 1 {
				t.Fatalf("tracked shape %q with %d transitions, want %q with 1", got, len(tr.Transitions), want)
			}
		})
	}
}

// TestReadVMSizeAccepts: the number types a decoded object carries for a
// whole size, and a data disk list that is absent, null or empty.
func TestReadVMSizeAccepts(t *testing.T) {
	created := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		set     func(u *unstructured.Unstructured)
		wantGiB int64
	}{
		{"int64", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": int64(40)} }, 40},
		{"int32", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": int32(40)} }, 40},
		{"int", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": 40} }, 40},
		{"whole float64", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": 40.0} }, 40},
		{"float64 at the integer limit", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": 2147483647.0} }, 2147483647},
		{"int64 at the integer limit", func(u *unstructured.Unstructured) {
			vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": int64(2147483647)}
		}, 2147483647},
		{"one GiB", func(u *unstructured.Unstructured) { vmSpec(u)["rootDisk"] = map[string]any{"sizeGiB": int64(1)} }, 1},
		{"data disks absent", func(u *unstructured.Unstructured) { delete(vmSpec(u), "dataDisks") }, 40},
		{"data disks null", func(u *unstructured.Unstructured) { vmSpec(u)["dataDisks"] = nil }, 40},
		{"data disks of every number type", func(u *unstructured.Unstructured) {
			vmSpec(u)["dataDisks"] = []any{map[string]any{"sizeGiB": int64(10)}, map[string]any{"sizeGiB": int32(20)}, map[string]any{"sizeGiB": 30}, map[string]any{"sizeGiB": 40.0}}
		}, 140},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := vmObject("acme", "web-vm", "vm-uid-1", created, "c7.xlarge.4", 40, nil, "Stopped")
			tc.set(u)
			sz, err := readVMSize(u)
			if err != nil {
				t.Fatal(err)
			}
			if want := float64(tc.wantGiB) * gibToGB; sz.gb != want || sz.flavor != "c7.xlarge.4" || sz.running {
				t.Fatalf("size = %+v, want c7.xlarge.4 / %v GB / not running", sz, want)
			}
		})
	}
	// The longest flavor the schema admits.
	long := strings.Repeat("a", 63)
	if sz, err := readVMSize(vmObject("acme", "web-vm", "vm-uid-1", created, long, 40, nil, "Running")); err != nil || sz.flavor != long || !sz.running {
		t.Fatalf("63-character flavor: %+v, %v", sz, err)
	}
}

// TestParseVMShape: a shape token decodes only with each of its three keys
// present once and readable; anything else falls back to the tracked size.
func TestParseVMShape(t *testing.T) {
	cases := []struct {
		token string
		want  vmSize
		ok    bool
	}{
		{"vm=s6.large.2,gb=42.94967296,run=1", vmSize{"s6.large.2", 42.94967296, true}, true},
		{"vm=s6.large.2,gb=42.94967296,run=0", vmSize{"s6.large.2", 42.94967296, false}, true},
		{"run=1,gb=2,vm=a", vmSize{"a", 2, true}, true},
		{"", vmSize{}, false},
		{"gb=1,run=1", vmSize{}, false},
		{"vm=a,run=1", vmSize{}, false},
		{"vm=a,gb=1", vmSize{}, false},
		{"vm=a,vm=b,gb=1", vmSize{}, false},
		{"vm=a,gb=1,run=1,run=1", vmSize{}, false},
		{"vm=a,gb=1,run=1,x=2", vmSize{}, false},
		{"vm=A,gb=1,run=1", vmSize{}, false},
		{"vm=,gb=1,run=1", vmSize{}, false},
		{"vm=a,gb=x,run=1", vmSize{}, false},
		{"vm=a,gb=0,run=1", vmSize{}, false},
		{"vm=a,gb=-1,run=1", vmSize{}, false},
		{"vm=a,gb=NaN,run=1", vmSize{}, false},
		{"vm=a,gb=Inf,run=1", vmSize{}, false},
		{"vm=a,gb=1,run=2", vmSize{}, false},
		{"vm=a,gb=1,run", vmSize{}, false},
		{"cpu=1,mem=2", vmSize{}, false},
		{"gb=10", vmSize{}, false},
	}
	for _, tc := range cases {
		got, ok := parseVMShape(tc.token)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("parseVMShape(%q) = %+v, %v; want %+v, %v", tc.token, got, ok, tc.want, tc.ok)
		}
	}
	tr := &trackedResource{Kind: "vm", Flavor: "c7.xlarge.4", DiskGB: 140 * gibToGB, Running: true}
	if got, ok := parseVMShape(shapeOf(tr)); !ok || got != (vmSize{"c7.xlarge.4", 140 * gibToGB, true}) {
		t.Fatalf("round trip of %q = %+v, %v", shapeOf(tr), got, ok)
	}
}

// TestVMSKUs: the slice's shape decides the lines; with no readable shape the
// tracked size does.
func TestVMSKUs(t *testing.T) {
	tr := &trackedResource{Kind: "vm", Flavor: "s6.large.2", DiskGB: 40 * gibToGB, Running: true}
	cases := []struct {
		name  string
		shape string
		want  []skuLine
	}{
		{"running slice", "vm=c7.xlarge.4,gb=10,run=1", []skuLine{{SKUPVC, UnitPVC, 10}, {"vm.c7.xlarge.4", "hour", 1}}},
		{"stopped slice of a machine running now", "vm=c7.xlarge.4,gb=10,run=0", []skuLine{{SKUPVC, UnitPVC, 10}}},
		{"no shape", "", []skuLine{{SKUPVC, UnitPVC, 40 * gibToGB}, {"vm.s6.large.2", "hour", 1}}},
		{"unreadable shape", "cpu=1,mem=2", []skuLine{{SKUPVC, UnitPVC, 40 * gibToGB}, {"vm.s6.large.2", "hour", 1}}},
	}
	for _, tc := range cases {
		got := platformSKUs(tr, tc.shape, true)
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Fatalf("%s: lines = %v, want %v", tc.name, got, tc.want)
		}
	}
	stopped := &trackedResource{Kind: "vm", Flavor: "s6.large.2", DiskGB: 40 * gibToGB}
	if got := fmt.Sprint(vmSKUs(stopped, "")); got != fmt.Sprint([]skuLine{{SKUPVC, UnitPVC, 40 * gibToGB}}) {
		t.Fatalf("stopped machine with no shape: %s", got)
	}
}

// TestLineClass: the compute hour of a virtual machine is the class of a
// machine's running time; every other platform line keeps its platform class.
func TestLineClass(t *testing.T) {
	cases := map[string]string{
		"vm.s6.large.2":    store.MeterClassComputeInstance,
		"vm.a":             store.MeterClassComputeInstance,
		SKUPVC:             store.MeterClassPlatformStorage,
		SKUVCPU:            store.MeterClassPlatformCompute,
		SKUMem:             store.MeterClassPlatformMemory,
		store.SKUVCPULimit: store.MeterClassPlatformCompute,
		"vmx.a":            "",
		"ecs.vm.a":         "",
	}
	for sku, want := range cases {
		if got := lineClass(sku); got != want {
			t.Fatalf("lineClass(%q) = %q, want %q", sku, got, want)
		}
	}
	if store.VMSKU("s6.large.2") != "vm.s6.large.2" {
		t.Fatalf("VMSKU = %q", store.VMSKU("s6.large.2"))
	}
}

// TestPlatformCollectorVMInformerWiring: the real informer path against the
// fake dynamic client — the list and the watch carry the bp-virtual-machine
// label selector; the first emission waits for the VirtualMachine handler, so
// a machine whose initial list arrives late is billed from its creation; the
// delete event closes the window; a machine whose size cannot be read is
// counted and not billed.
func TestPlatformCollectorVMInformerWiring(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	created := time.Date(2026, 12, 10, 10, 30, 0, 0, time.UTC)
	bad := vmObject("acme", "broken-vm", "vm-uid-2", created, "s6.large.2", 40, nil, "Running")
	delete(vmSpec(bad), "flavor")
	other := vmObject("acme", "not-a-vm", "vm-uid-3", created, "s6.large.2", 40, nil, "Running")
	other.SetLabels(map[string]string{"catalyst.openova.io/blueprint": "bp-wordpress"})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{vmGVR: "VirtualMachineList"},
		vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, []int64{100}, "Running"), bad, other)
	// The VirtualMachine list answers after the pods and namespaces have
	// synced: an emission that did not wait for it would stamp the source as
	// collected at now and the machine's hours before now would be lost.
	dyn.PrependReactor("list", "virtualmachines", func(clienttesting.Action) (bool, runtime.Object, error) {
		time.Sleep(300 * time.Millisecond)
		return false, nil, nil
	})
	client := k8sfake.NewSimpleClientset(orgNamespace("acme"))
	repo := newFakeRepo()
	cust := repo.addActiveCustomer("acme")
	reg := metrics.New()
	c := &PlatformCollector{Client: client, Dyn: dyn, Repo: repo, Metrics: reg, Debounce: 50 * time.Millisecond, Now: func() time.Time { return now }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	vmRecs := func() map[string]store.UsageRecord {
		srcs := repo.sourcesOf(cust.ID)
		if len(srcs) == 0 {
			return nil
		}
		out := map[string]store.UsageRecord{}
		for k, r := range vmRecords(t, repo, "acme") {
			if r.ResourceID == "vm/vm-uid-1" {
				out[k] = r
			}
		}
		return out
	}
	waitFor(t, 10*time.Second, "virtual machine usage emitted through the informer path", func() bool { return len(vmRecs()) > 0 })
	m := vmRecs()
	want := map[string]string{
		"vm.s6.large.2|10:30": "0.500000",
		"vm.s6.large.2|11:00": "1.000000",
		SKUPVC + "|10:30":     "75.161928", // 30 min × 140 GiB = 150.32385536 GB
		SKUPVC + "|11:00":     "150.323855",
	}
	if len(m) != len(want) {
		t.Fatalf("records %v, want %d: the machine must be billed from its creation", sortedKeys(m), len(want))
	}
	for k, q := range want {
		if r, ok := m[k]; !ok || string(r.Quantity) != q {
			t.Fatalf("record %s = %+v, want quantity %s; have %v", k, r, q, sortedKeys(m))
		}
	}

	waitFor(t, 5*time.Second, "the VirtualMachine watch started", func() bool {
		for _, a := range dyn.Actions() {
			if a.GetVerb() == "watch" && a.GetResource() == vmGVR {
				return true
			}
		}
		return false
	})
	wantSel := "catalyst.openova.io/blueprint=bp-virtual-machine"
	lists, watches := 0, 0
	for _, a := range dyn.Actions() {
		if a.GetResource() != vmGVR {
			continue
		}
		var sel string
		switch x := a.(type) {
		case clienttesting.ListAction:
			sel = x.GetListRestrictions().Labels.String()
			lists++
		case clienttesting.WatchAction:
			sel = x.GetWatchRestrictions().Labels.String()
			watches++
		default:
			continue
		}
		if sel != wantSel {
			t.Fatalf("%s of %s with label selector %q, want %q", a.GetVerb(), vmGVR.Resource, sel, wantSel)
		}
	}
	if lists == 0 || watches == 0 {
		t.Fatalf("lists %d, watches %d of %s; want both", lists, watches, vmGVR.Resource)
	}

	waitFor(t, 5*time.Second, "the unreadable machine counted", func() bool { return reg.Get("chargeback_platform_vm_unreadable_total", nil) >= 1 })
	for _, r := range repo.usageRecords(repo.sourcesOf(cust.ID)[0].ID) {
		if r.ResourceID == "vm/vm-uid-2" || r.ResourceID == "vm/vm-uid-3" {
			t.Fatalf("record for %s: %s %s", r.ResourceID, r.SKU, r.Quantity)
		}
	}

	if err := dyn.Resource(vmGVR).Namespace("acme").Delete(ctx, "web-vm", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "the delete event closed the machine's window", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		tr, ok := c.res[resourceKey("vm", "acme", "web-vm", "vm-uid-1")]
		return ok && tr.Deleted.Equal(now)
	})
}

// TestPlatformCollectorVMReplayedWhenTheNamespaceIsLearned: a machine whose
// event arrives before its namespace's Organization is known is not tracked;
// the replay of the informer's store for that namespace, once the
// Organization is learned, tracks it. The informer path above cannot prove
// this, because the order of its events is not fixed.
func TestPlatformCollectorVMReplayedWhenTheNamespaceIsLearned(t *testing.T) {
	created := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	vm := vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, []int64{100}, "Running")
	inf := cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
	if err := inf.GetStore().Add(vm); err != nil {
		t.Fatal(err)
	}
	c := &PlatformCollector{Repo: newFakeRepo(), Metrics: metrics.New(), Now: func() time.Time { return created.Add(time.Hour) }}
	c.vmEvent(vm)
	if len(c.res) != 0 {
		t.Fatalf("tracked %d resources before the namespace is known; want none", len(c.res))
	}
	c.ObserveNamespace(orgNamespace("acme"))
	c.rescanVMs(inf, "other")
	if len(c.res) != 0 {
		t.Fatalf("the replay of another namespace tracked %d resources; want none", len(c.res))
	}
	c.rescanVMs(nil, "acme")
	c.rescanVMs(inf, "acme")
	tr, ok := c.res[resourceKey("vm", "acme", "web-vm", "vm-uid-1")]
	if !ok {
		t.Fatalf("the replay once the namespace is learned did not track the machine")
	}
	if tr.Org != "acme" || tr.Flavor != "s6.large.2" || tr.DiskGB != gbOf(140) || !tr.Running {
		t.Fatalf("tracked %+v; want acme, s6.large.2, %v GB, running", tr, gbOf(140))
	}
}

// storeOf is an informer whose store holds objs, as the replay reads it.
func storeOf(t *testing.T, example runtime.Object, objs ...runtime.Object) cache.SharedIndexInformer {
	t.Helper()
	inf := cache.NewSharedIndexInformer(&cache.ListWatch{}, example, 0, cache.Indexers{})
	for _, o := range objs {
		if err := inf.GetStore().Add(o); err != nil {
			t.Fatal(err)
		}
	}
	return inf
}

// TestPlatformCollectorVMReplayKeepsAClosedMachineClosed: the store the replay
// reads need not hold the version the handler applied last. A machine whose
// delete the handler applied stays closed at its delete time when the replay
// sees an older copy of it.
func TestPlatformCollectorVMReplayKeepsAClosedMachineClosed(t *testing.T) {
	created := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := created.Add(time.Hour)
	c := &PlatformCollector{Repo: newFakeRepo(), Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.ObserveNamespace(orgNamespace("acme"))
	vm := vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")
	c.vmEvent(vm)
	c.vmDeleteEvent(vm)
	key := resourceKey("vm", "acme", "web-vm", "vm-uid-1")
	closedAt := created.Add(time.Hour)
	if tr := c.res[key]; tr == nil || !tr.Deleted.Equal(closedAt) {
		t.Fatalf("after the delete event %+v; want closed at %v", tr, closedAt)
	}
	now = now.Add(30 * time.Minute)
	c.rescanVMs(storeOf(t, &unstructured.Unstructured{}, vm), "acme")
	if tr := c.res[key]; tr == nil || !tr.Deleted.Equal(closedAt) {
		t.Fatalf("after a replay of a stale store %+v; want still closed at %v", tr, closedAt)
	}
}

// TestPlatformCollectorVMReplayKeepsAStoppedMachineStopped: a machine the
// handler saw stop stays stopped when the replay sees the copy of it that was
// still Running.
func TestPlatformCollectorVMReplayKeepsAStoppedMachineStopped(t *testing.T) {
	created := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	c := &PlatformCollector{Repo: newFakeRepo(), Metrics: metrics.New(), Now: func() time.Time { return created.Add(time.Hour) }}
	c.ObserveNamespace(orgNamespace("acme"))
	running := vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")
	c.vmEvent(running)
	c.vmEvent(vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Stopped"))
	c.rescanVMs(storeOf(t, &unstructured.Unstructured{}, running), "acme")
	if tr := c.res[resourceKey("vm", "acme", "web-vm", "vm-uid-1")]; tr == nil || tr.Running {
		t.Fatalf("after a replay of the Running copy %+v; want tracked and stopped", tr)
	}
}

// TestPlatformCollectorVMNamespaceReplayOnlyWhenLearned: a namespace event
// replays the namespace's machines only when it maps the namespace to an
// Organization for the first time or to another one. The machine in a
// namespace labelled later is picked up once, from the instant of the label;
// the move to another Organization closes it for the old one at that instant
// and opens it for the new one from it. The unreadable machine beside it is
// counted once per replay, so the counter shows how many replays ran.
func TestPlatformCollectorVMNamespaceReplayOnlyWhenLearned(t *testing.T) {
	created := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	reg := metrics.New()
	now := created
	c := &PlatformCollector{Repo: newFakeRepo(), Metrics: reg, Now: func() time.Time { return now }}
	bad := vmObject("acme", "bad-vm", "vm-uid-2", created, "s6.large.2", 40, nil, "Running")
	spec, _, _ := unstructured.NestedMap(bad.Object, "spec")
	delete(spec, "flavor")
	if err := unstructured.SetNestedMap(bad.Object, spec, "spec"); err != nil {
		t.Fatal(err)
	}
	vmInf := storeOf(t, &unstructured.Unstructured{}, vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running"), bad)
	podInf := storeOf(t, &corev1.Pod{})
	pvcInf := storeOf(t, &corev1.PersistentVolumeClaim{})
	key := resourceKey("vm", "acme", "web-vm", "vm-uid-1")
	at := func(m int) time.Time { return created.Add(time.Duration(m) * time.Minute) }
	steps := []struct {
		name    string
		ns      *corev1.Namespace
		org     string
		since   time.Time
		replays float64
	}{
		{"namespace of no Organization", ns("acme", nil), "", time.Time{}, 0},
		{"labelled with an Organization", ns("acme", map[string]string{orgLabel: "acme"}), "acme", at(20), 1},
		{"the same Organization again", ns("acme", map[string]string{orgLabel: "acme"}), "acme", at(20), 1},
		{"moved to another Organization", ns("acme", map[string]string{orgLabel: "beta"}), "beta", at(40), 2},
	}
	for i, s := range steps {
		now = at(10 * (i + 1))
		c.namespaceEvent(s.ns, podInf, pvcInf, vmInf)
		tr := c.res[key]
		if (s.org == "") != (tr == nil) || (tr != nil && (tr.Org != s.org || !tr.Created.Equal(s.since))) {
			t.Fatalf("%s: tracked %+v; want Organization %q from %v", s.name, tr, s.org, s.since)
		}
		if got := reg.Get("chargeback_platform_vm_unreadable_total", nil); got != s.replays {
			t.Fatalf("%s: chargeback_platform_vm_unreadable_total = %v, want %v replays", s.name, got, s.replays)
		}
	}
	if old := c.res[key+"@0"]; old == nil || old.Org != "acme" || !old.Created.Equal(at(20)) || !old.Deleted.Equal(at(40)) || c.res[key+"@1"] != nil {
		t.Fatalf("the machine's record for acme %+v; want one, from %v closed at %v", old, at(20), at(40))
	}
}

// vmOwner is a collector with one running machine created at 10:00 in
// namespace acme, the stores the namespace handler replays, and a clock the
// test moves.
type vmOwner struct {
	t                     *testing.T
	repo                  *fakeRepo
	c                     *PlatformCollector
	now                   time.Time
	vmInf, podInf, pvcInf cache.SharedIndexInformer
}

func newVMOwner(t *testing.T, overheadOrg string) *vmOwner {
	o := &vmOwner{t: t, repo: newFakeRepo(), now: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)}
	o.repo.addActiveCustomer("acme")
	o.repo.addActiveCustomer("beta")
	o.c = &PlatformCollector{Repo: o.repo, Metrics: metrics.New(), Now: func() time.Time { return o.now }}
	if overheadOrg != "" {
		o.c.SetOverheadOrg(overheadOrg)
	}
	o.vmInf = storeOf(t, &unstructured.Unstructured{}, vmObject("acme", "web-vm", "vm-uid-1", o.now, "s6.large.2", 40, nil, "Running"))
	o.podInf = storeOf(t, &corev1.Pod{})
	o.pvcInf = storeOf(t, &corev1.PersistentVolumeClaim{})
	return o
}

// label applies a namespace event at 10:<minute> in which acme carries the
// Organization label org ("" = none).
func (o *vmOwner) label(minute int, org string) {
	o.now = time.Date(2026, 12, 10, 10, minute, 0, 0, time.UTC)
	var labels map[string]string
	if org != "" {
		labels = map[string]string{orgLabel: org}
	}
	o.c.namespaceEvent(ns("acme", labels), o.podInf, o.pvcInf, o.vmInf)
}

// billed emits org at 11:00 and fails unless the machine's records on its
// source are exactly want (SKU|HH:MM → quantity), each for resource
// vm/vm-uid-1 and on the platform-overhead tier exactly when org is the
// Sovereign's own Organization.
func (o *vmOwner) billed(org string, want map[string]string) {
	o.t.Helper()
	o.now = time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	if _, err := o.c.EmitOrg(context.Background(), org); err != nil {
		o.t.Fatal(err)
	}
	internal := org == o.c.overheadOrg
	var m map[string]store.UsageRecord
	if internal {
		src, ok := o.repo.internalSource(org)
		if !ok {
			o.t.Fatalf("no internal source for %s", org)
		}
		var recs []store.UsageRecord
		for _, r := range o.repo.usageRecords(src.ID) {
			if r.ResourceKind == "k8s-vm" {
				recs = append(recs, r)
			}
		}
		m = recordMap(recs)
	} else {
		m = vmRecords(o.t, o.repo, org)
	}
	if len(m) != len(want) {
		o.t.Fatalf("%s billed %v, want %v", org, sortedKeys(m), want)
	}
	for k, q := range want {
		r, ok := m[k]
		if !ok || string(r.Quantity) != q || r.ResourceID != "vm/vm-uid-1" {
			o.t.Fatalf("%s record %s = %+v, want %s for vm/vm-uid-1; have %v", org, k, r, q, sortedKeys(m))
		}
		var lb map[string]any
		if err := json.Unmarshal(r.Labels, &lb); err != nil {
			o.t.Fatal(err)
		}
		if (lb["tier"] == overheadTier) != internal {
			o.t.Fatalf("%s record %s labels %s; the overhead tier only on the Sovereign's own Organization", org, k, r.Labels)
		}
	}
}

// TestPlatformCollectorVMLabelRemovedMidHour: when the namespace loses its
// Organization label at 10:20, the Organization is billed up to 10:20 and not
// after, and the event-driven pass writes that close; the machine bills no
// one while the namespace has no owner, and the Sovereign's own Organization
// from 10:20 once it is known.
func TestPlatformCollectorVMLabelRemovedMidHour(t *testing.T) {
	t.Run("no owner after the label", func(t *testing.T) {
		o := newVMOwner(t, "")
		o.label(0, "acme")
		o.now = time.Date(2026, 12, 10, 10, 10, 0, 0, time.UTC)
		o.c.EmitDirty(context.Background())
		o.label(20, "")
		o.now = time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
		o.c.EmitDirty(context.Background())
		if r := vmRecords(t, o.repo, "acme")["vm.s6.large.2|10:00"]; string(r.Quantity) != "0.333333" {
			t.Fatalf("after the event-driven pass acme's 10:00 record %+v; want 0.333333, closed at 10:20", r)
		}
		o.billed("acme", map[string]string{"vm.s6.large.2|10:00": "0.333333", SKUPVC + "|10:00": "14.316558"})
		for k, tr := range o.c.res {
			if tr.Deleted.IsZero() {
				t.Fatalf("%s %+v open in a namespace of no owner", k, tr)
			}
		}
	})
	t.Run("the overhead line after the label", func(t *testing.T) {
		o := newVMOwner(t, "sov")
		o.label(0, "acme")
		o.label(20, "")
		o.billed("acme", map[string]string{"vm.s6.large.2|10:00": "0.333333", SKUPVC + "|10:00": "14.316558"})
		o.billed("sov", map[string]string{"vm.s6.large.2|10:20": "0.666667", SKUPVC + "|10:20": "28.633115"})
	})
}

// TestPlatformCollectorVMLabelChangedMidHour: a label changed from acme to
// beta at 10:20 splits the hour at 10:20 into two records, the second to beta.
// Moved back at 10:40, acme bills both of its parts and beta the one between;
// a machine whose deletion ends at 10:50 bills beta only up to 10:50.
func TestPlatformCollectorVMLabelChangedMidHour(t *testing.T) {
	t.Run("to another Organization", func(t *testing.T) {
		o := newVMOwner(t, "")
		o.label(0, "acme")
		o.label(20, "beta")
		o.billed("acme", map[string]string{"vm.s6.large.2|10:00": "0.333333", SKUPVC + "|10:00": "14.316558"})
		o.billed("beta", map[string]string{"vm.s6.large.2|10:20": "0.666667", SKUPVC + "|10:20": "28.633115"})
	})
	t.Run("and back within the hour", func(t *testing.T) {
		o := newVMOwner(t, "")
		o.label(0, "acme")
		o.label(20, "beta")
		o.label(40, "acme")
		key := resourceKey("vm", "acme", "web-vm", "vm-uid-1")
		orgOf := func(k string) string {
			if tr := o.c.res[k]; tr != nil {
				return tr.Org
			}
			return ""
		}
		if len(o.c.res) != 3 || orgOf(key+"@0") != "acme" || orgOf(key+"@1") != "beta" || orgOf(key) != "acme" {
			t.Fatalf("records %v; want acme's and beta's closed ones and acme's open one", o.c.res)
		}
		o.billed("acme", map[string]string{
			"vm.s6.large.2|10:00": "0.333333", SKUPVC + "|10:00": "14.316558",
			"vm.s6.large.2|10:40": "0.333333", SKUPVC + "|10:40": "14.316558",
		})
		o.billed("beta", map[string]string{"vm.s6.large.2|10:20": "0.333333", SKUPVC + "|10:20": "14.316558"})
	})
	t.Run("a machine being deleted", func(t *testing.T) {
		o := newVMOwner(t, "")
		vm := vmObject("acme", "web-vm", "vm-uid-1", o.now, "s6.large.2", 40, nil, "Running")
		vm.SetDeletionTimestamp(&metav1.Time{Time: o.now.Add(50 * time.Minute)})
		o.vmInf = storeOf(t, &unstructured.Unstructured{}, vm)
		o.label(0, "acme")
		o.label(20, "beta")
		o.billed("acme", map[string]string{"vm.s6.large.2|10:00": "0.333333", SKUPVC + "|10:00": "14.316558"})
		o.billed("beta", map[string]string{"vm.s6.large.2|10:20": "0.500000", SKUPVC + "|10:20": "21.474836"})
	})
}

// TestPlatformCollectorVMLabelSetLater: a namespace first observed with no
// label and labelled at 10:40 bills its Organization from 10:40, not from the
// machine's creation at 10:00. A namespace first observed with an owner bills
// from creation (here the overhead line), and so does an unlabelled namespace
// when only the Sovereign's own Organization becomes known: no label was set.
func TestPlatformCollectorVMLabelSetLater(t *testing.T) {
	t.Run("on a namespace of no owner", func(t *testing.T) {
		o := newVMOwner(t, "")
		o.label(0, "")
		o.label(40, "acme")
		o.billed("acme", map[string]string{"vm.s6.large.2|10:40": "0.333333", SKUPVC + "|10:40": "14.316558"})
	})
	t.Run("on a namespace of the overhead line", func(t *testing.T) {
		o := newVMOwner(t, "sov")
		o.label(0, "")
		o.label(40, "acme")
		o.billed("acme", map[string]string{"vm.s6.large.2|10:40": "0.333333", SKUPVC + "|10:40": "14.316558"})
		o.billed("sov", map[string]string{"vm.s6.large.2|10:00": "0.666667", SKUPVC + "|10:00": "28.633115"})
	})
	t.Run("the Sovereign's own Organization learned later", func(t *testing.T) {
		o := newVMOwner(t, "")
		o.label(0, "")
		o.c.SetOverheadOrg("sov")
		o.label(30, "")
		o.billed("sov", map[string]string{"vm.s6.large.2|10:00": "1.000000", SKUPVC + "|10:00": "42.949673"})
	})
}

// TestPlatformCollectorVMSelectorMatchesTheChart: the informer selects the
// label the bp-virtual-machine chart stamps, read from the chart itself.
func TestPlatformCollectorVMSelectorMatchesTheChart(t *testing.T) {
	raw, err := os.ReadFile("../../../../../platform/virtual-machine/chart/templates/_helpers.tpl")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*catalyst\.openova\.io/blueprint:\s*(\S+)\s*$`).FindSubmatch(raw)
	if m == nil {
		t.Fatalf("the chart stamps no catalyst.openova.io/blueprint label")
	}
	if string(m[1]) != "bp-virtual-machine" {
		t.Fatalf("the chart stamps catalyst.openova.io/blueprint: %s, want bp-virtual-machine", m[1])
	}
	if got := vmSelector(); got != "catalyst.openova.io/blueprint=bp-virtual-machine" {
		t.Fatalf("selector %q, want catalyst.openova.io/blueprint=bp-virtual-machine", got)
	}
}

// TestPlatformCollectorVMOverheadOrg: once the Sovereign's own Organization is
// set, a machine in a namespace carrying no Organization label is the
// Sovereign's footprint — written on the internal source, with no customer,
// as a platform-overhead line.
func TestPlatformCollectorVMOverheadOrg(t *testing.T) {
	repo := newFakeRepo()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.SetOverheadOrg("sov")
	c.ObserveNamespace(ns("infra", nil))
	if err := c.ObserveVM(vmObject("infra", "infra-vm", "vm-uid-1", time.Date(2026, 12, 10, 10, 30, 0, 0, time.UTC), "s6.large.2", 40, nil, "Running")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EmitOrg(context.Background(), "sov"); err != nil {
		t.Fatal(err)
	}
	src, ok := repo.internalSource("sov")
	if !ok {
		t.Fatal("no internal source for the Sovereign's own Organization")
	}
	var recs []store.UsageRecord
	for _, r := range repo.usageRecords(src.ID) {
		if r.ResourceKind == "k8s-vm" {
			recs = append(recs, r)
		}
	}
	m := recordMap(recs)
	want := map[string]string{
		"vm.s6.large.2|10:30": "0.500000",
		"vm.s6.large.2|11:00": "1.000000",
		SKUPVC + "|10:30":     "21.474836",
		SKUPVC + "|11:00":     "42.949673",
	}
	if len(recs) != len(want) || len(m) != len(want) {
		t.Fatalf("records %v (%d), want %d", sortedKeys(m), len(recs), len(want))
	}
	for k, q := range want {
		r, ok := m[k]
		if !ok {
			t.Fatalf("record %s absent; have %v", k, sortedKeys(m))
		}
		if string(r.Quantity) != q || r.CustomerID != "" || r.ResourceID != "vm/vm-uid-1" {
			t.Fatalf("%s = %s for customer %q resource %s, want %s for no customer", k, r.Quantity, r.CustomerID, r.ResourceID, q)
		}
		var lb map[string]any
		if err := json.Unmarshal(r.Labels, &lb); err != nil {
			t.Fatal(err)
		}
		if lb["tier"] != overheadTier || lb["namespace"] != "infra" {
			t.Fatalf("%s labels = %s, want the %s tier", k, r.Labels, overheadTier)
		}
	}
}

// TestPlatformCollectorVMSameFlavorStopStartWithinAnHour: a machine stopped
// at 10:10 and started again at 10:40 on the same flavor bills two compute
// rows in the 10:00 hour, one per running part, and the disk all hour.
func TestPlatformCollectorVMSameFlavorStopStartWithinAnHour(t *testing.T) {
	repo := newFakeRepo()
	repo.addActiveCustomer("acme")
	created := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	now := created
	c := &PlatformCollector{Repo: repo, Metrics: metrics.New(), Now: func() time.Time { return now }}
	c.ObserveNamespace(orgNamespace("acme"))
	for _, s := range []struct {
		at    time.Time
		power string
	}{
		{created, "Running"},
		{time.Date(2026, 12, 10, 10, 10, 0, 0, time.UTC), "Stopped"},
		{time.Date(2026, 12, 10, 10, 40, 0, 0, time.UTC), "Running"},
	} {
		now = s.at
		if err := c.ObserveVM(vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, s.power)); err != nil {
			t.Fatal(err)
		}
	}
	now = time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	if _, err := c.EmitOrg(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	m := vmRecords(t, repo, "acme")
	want := map[string]string{
		"vm.s6.large.2|09:00": "1.000000",
		"vm.s6.large.2|10:00": "0.166667", // 10:00-10:10
		"vm.s6.large.2|10:40": "0.333333", // 10:40-11:00
		SKUPVC + "|09:00":     "42.949673",
		SKUPVC + "|10:00":     "7.158279",  // 10 min × 42.94967296 GB
		SKUPVC + "|10:10":     "21.474836", // stopped: the disk only
		SKUPVC + "|10:40":     "14.316558",
	}
	if len(m) != len(want) {
		t.Fatalf("records %v, want %d", sortedKeys(m), len(want))
	}
	for k, q := range want {
		if r, ok := m[k]; !ok || string(r.Quantity) != q {
			t.Fatalf("record %s = %+v, want quantity %s; have %v", k, r, q, sortedKeys(m))
		}
	}
}

// TestPlatformCollectorVMSyncWaitIsBounded: when the VirtualMachine cache
// never syncs, the first emission still happens once the bounded wait ends —
// pods and PVCs are not held back by it.
func TestPlatformCollectorVMSyncWaitIsBounded(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{vmGVR: "VirtualMachineList"})
	dyn.PrependReactor("list", "virtualmachines", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("virtual machines unavailable")
	})
	client := k8sfake.NewSimpleClientset(orgNamespace("acme"),
		testPod("acme", "p", "pod-uid-1", time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC), "1", "1Gi"))
	repo := newFakeRepo()
	cust := repo.addActiveCustomer("acme")
	c := &PlatformCollector{Client: client, Dyn: dyn, Repo: repo, Metrics: metrics.New(), Debounce: 50 * time.Millisecond,
		Now: func() time.Time { return now }, syncWait: 2 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	go c.Run(ctx)
	waitFor(t, 15*time.Second, "the pod billed after the bounded wait", func() bool {
		srcs := repo.sourcesOf(cust.ID)
		return len(srcs) > 0 && len(repo.usageRecords(srcs[0].ID)) > 0
	})
	if waited := time.Since(start); waited < 2*time.Second {
		t.Fatalf("first emission after %v; it must wait for the VirtualMachine cache up to its bound", waited)
	}
}

// TestPlatformCollectorVMNamespaceLabelledLater: through the informers, a
// machine in a namespace that gets its Organization label only later is
// billed from the instant the label arrives, not from its creation — the
// namespace event replays the VirtualMachine store for that namespace.
func TestPlatformCollectorVMNamespaceLabelledLater(t *testing.T) {
	labelledAt := time.Date(2026, 12, 10, 11, 20, 0, 0, time.UTC)
	clock := &muClock{now: labelledAt}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{vmGVR: "VirtualMachineList"},
		vmObject("acme", "web-vm", "vm-uid-1", time.Date(2026, 12, 10, 10, 30, 0, 0, time.UTC), "s6.large.2", 40, nil, "Running"))
	client := k8sfake.NewSimpleClientset(ns("acme", nil), orgNamespace("beta"),
		testPod("beta", "p", "pod-uid-1", time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC), "1", "1Gi"))
	repo := newFakeRepo()
	acme := repo.addActiveCustomer("acme")
	beta := repo.addActiveCustomer("beta")
	c := &PlatformCollector{Client: client, Dyn: dyn, Repo: repo, Metrics: metrics.New(), Debounce: 50 * time.Millisecond,
		Reconcile: 200 * time.Millisecond, Now: clock.get}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, 10*time.Second, "the first emission", func() bool {
		srcs := repo.sourcesOf(beta.ID)
		return len(srcs) > 0 && len(repo.usageRecords(srcs[0].ID)) > 0
	})
	waitFor(t, 5*time.Second, "the namespace watch started", func() bool {
		for _, a := range client.Actions() {
			if a.GetVerb() == "watch" && a.GetResource().Resource == "namespaces" {
				return true
			}
		}
		return false
	})
	for _, s := range repo.sourcesOf(acme.ID) {
		if n := len(repo.usageRecords(s.ID)); n != 0 {
			t.Fatalf("%d records for a namespace of no Organization", n)
		}
	}
	if _, err := client.CoreV1().Namespaces().Update(ctx, orgNamespace("acme"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	key := resourceKey("vm", "acme", "web-vm", "vm-uid-1")
	waitFor(t, 10*time.Second, "the machine tracked once its namespace is labelled", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		tr := c.res[key]
		return tr != nil && tr.Org == "acme" && tr.Created.Equal(labelledAt)
	})
	clock.set(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	want := map[string]string{
		"vm.s6.large.2|11:20": "0.666667",
		SKUPVC + "|11:20":     "28.633115",
	}
	waitFor(t, 10*time.Second, "the machine billed once its namespace is labelled", func() bool {
		return len(repo.sourcesOf(acme.ID)) > 0 && len(vmRecords(t, repo, "acme")) == len(want)
	})
	m := vmRecords(t, repo, "acme")
	if len(m) != len(want) {
		t.Fatalf("records %v, want %d", sortedKeys(m), len(want))
	}
	for k, q := range want {
		if r, ok := m[k]; !ok || string(r.Quantity) != q {
			t.Fatalf("record %s = %+v, want quantity %s; have %v", k, r, q, sortedKeys(m))
		}
	}
}

// TestPlatformCollectorVMDeleteEvent: the informer's delete handler closes
// the window for the object itself, for a tombstone left by a missed delete,
// and for an object that stopped matching the label selector; any other value
// is ignored.
func TestPlatformCollectorVMDeleteEvent(t *testing.T) {
	created := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	unlabelled := vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")
	unlabelled.SetLabels(nil)
	cases := map[string]any{
		"object": vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running"),
		"tombstone": cache.DeletedFinalStateUnknown{Key: "acme/web-vm",
			Obj: vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")},
		"left the label selector": unlabelled,
		"not an object":           "acme/web-vm",
	}
	for name, obj := range cases {
		t.Run(name, func(t *testing.T) {
			c := &PlatformCollector{Repo: newFakeRepo(), Metrics: metrics.New(), Now: func() time.Time { return now }}
			c.ObserveNamespace(orgNamespace("acme"))
			if err := c.ObserveVM(vmObject("acme", "web-vm", "vm-uid-1", created, "s6.large.2", 40, nil, "Running")); err != nil {
				t.Fatal(err)
			}
			c.vmDeleteEvent(obj)
			tr := c.res[resourceKey("vm", "acme", "web-vm", "vm-uid-1")]
			if name == "not an object" {
				if !tr.Deleted.IsZero() {
					t.Fatalf("closed at %v by a value that is no object", tr.Deleted)
				}
				return
			}
			if !tr.Deleted.Equal(now) {
				t.Fatalf("deleted = %v, want %v", tr.Deleted, now)
			}
		})
	}
}
