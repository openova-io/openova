package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
	"github.com/openova-io/openova/products/vm-migration/internal/vsphere"
)

// vcenter is a simulated vCenter with one of its VMs, and a session of its own
// to look at that VM.
type vcenter struct {
	t     *testing.T
	m     *simulator.Model
	url   string
	thumb string
	user  string
	cred  string
	vm    string
	disk  int32
	c     *vsphere.Client
}

func newVCenter(t *testing.T) *vcenter {
	t.Helper()
	m := simulator.VPX()
	if err := m.Create(); err != nil {
		t.Fatalf("create the simulator model: %v", err)
	}
	m.Service.TLS = new(tls.Config)
	s := m.Service.NewServer()
	t.Cleanup(func() {
		s.Close()
		m.Remove()
	})
	dir := t.TempDir()
	v := &vcenter{
		t:     t,
		m:     m,
		url:   s.URL.String(),
		thumb: s.CertificateInfo().ThumbprintSHA1,
		user:  filepath.Join(dir, "user"),
		cred:  filepath.Join(dir, "cred"),
		vm:    m.Map().Any("VirtualMachine").Reference().Value,
		disk:  2000,
	}
	writeFile(t, v.user, []byte("administrator@vsphere.local\n"))
	writeFile(t, v.cred, []byte("lab-only\n"))
	c, err := vsphere.New(context.Background(), v.url, v.thumb, "", v.user, v.cred)
	if err != nil {
		t.Fatalf("sign in to the simulator: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(context.Background()); err != nil {
			t.Errorf("sign out: %v", err)
		}
	})
	v.c = c
	return v
}

// args are the flags of a sync of the disk v.disk of the VM, with extra after
// them.
func (v *vcenter) args(res string, extra ...string) []string {
	args := []string{"sync", "--vm", v.vm, "--cycle", "2", "--disk", fmt.Sprintf("%d=/dev/vda", v.disk),
		"--provider-url", v.url, "--thumbprint", v.thumb,
		"--username-file", v.user, "--password-file", v.cred,
		"--migration", "m1", "--result-file", res}
	return append(args, extra...)
}

// fail runs a sync that is to exit with exitFail and returns its result and
// stderr.
func (v *vcenter) fail(ctx context.Context, t *testing.T, a *app, extra ...string) (result.Result, string) {
	t.Helper()
	res := filepath.Join(t.TempDir(), "result")
	code, _, stderr := vmcopyCtx(ctx, t, a, v.args(res, extra...)...)
	if code != exitFail {
		t.Fatalf("exit %d, want %d; stderr %q", code, exitFail, stderr)
	}
	return readResult(t, res), stderr
}

func (v *vcenter) facts() source.Facts {
	v.t.Helper()
	got, err := v.c.Describe(context.Background(), []string{v.vm})
	if err != nil {
		v.t.Fatalf("Describe: %v", err)
	}
	return got[v.vm]
}

// snapshots names the VM's snapshots, the children after their parent, as
// the simulator holds them.
func (v *vcenter) snapshots() []string {
	v.t.Helper()
	vm, ok := v.m.Map().Get(types.ManagedObjectReference{Type: "VirtualMachine", Value: v.vm}).(*simulator.VirtualMachine)
	if !ok {
		v.t.Fatalf("the simulator has no VM %s", v.vm)
	}
	var names []string
	var walk func([]types.VirtualMachineSnapshotTree)
	walk = func(list []types.VirtualMachineSnapshotTree) {
		for _, s := range list {
			names = append(names, s.Name)
			walk(s.ChildSnapshotList)
		}
	}
	if vm.Snapshot != nil {
		walk(vm.Snapshot.RootSnapshotList)
	}
	return names
}

// take takes the named snapshots one after another, each a child of the one
// before.
func (v *vcenter) take(names ...string) {
	v.t.Helper()
	for _, name := range names {
		if _, err := v.c.CreateSnapshot(context.Background(), v.vm, name); err != nil {
			v.t.Fatalf("CreateSnapshot %s: %v", name, err)
		}
	}
}

// staleRemoved reads how many stale snapshots the result says were removed.
func staleRemoved(t *testing.T, r result.Result) int {
	t.Helper()
	var d struct {
		N *int `json:"staleSnapshotsRemoved"`
	}
	if err := json.Unmarshal(r.Data, &d); err != nil || d.N == nil {
		t.Fatalf("data %s holds no staleSnapshotsRemoved: %v", r.Data, err)
	}
	return *d.N
}

// track turns change tracking on before a sync, so that the only snapshot the
// sync takes is the one of its cycle.
func (v *vcenter) track() {
	v.t.Helper()
	if _, err := v.c.EnableChangeTracking(context.Background(), v.vm); err != nil {
		v.t.Fatalf("EnableChangeTracking: %v", err)
	}
}

// on answers every request of the method name with what h returns: a nil
// object lets the simulator answer, a fault refuses the request.
func (v *vcenter) on(name string, h func(*simulator.Method) (mo.Reference, types.BaseMethodFault)) {
	v.m.Map().Handler = func(_ *simulator.Context, m *simulator.Method) (mo.Reference, types.BaseMethodFault) {
		if m.Name != name {
			return nil, nil
		}
		return h(m)
	}
	v.t.Cleanup(func() { v.m.Map().Handler = nil })
}

// delayTask makes the simulator's tasks of the name run for ms milliseconds,
// while the VM can still be read.
func delayTask(t *testing.T, name string, ms int) {
	t.Helper()
	old := simulator.TaskDelay
	simulator.TaskDelay = simulator.DelayConfig{MethodDelay: map[string]int{name: ms, "LockHandoff": 0}}
	t.Cleanup(func() { simulator.TaskDelay = old })
}

// changedAreas answers QueryChangedDiskAreas, which the simulator does not
// implement: the whole disk is one changed area. It notes the snapshot each
// query names. The simulator looks the object of a call up again in the
// session, which finds every VM: the call is given the reference of
// changedAreas, which no registry holds, so that it reaches changedAreas.
type changedAreas struct {
	vm    types.ManagedObjectReference
	size  int64
	asked *[]string
}

func (h *changedAreas) Reference() types.ManagedObjectReference { return h.vm }

func (h *changedAreas) QueryChangedDiskAreas(req *types.QueryChangedDiskAreas) soap.HasFault {
	snapshot := ""
	if req.Snapshot != nil {
		snapshot = req.Snapshot.Value
	}
	*h.asked = append(*h.asked, snapshot)
	return &methods.QueryChangedDiskAreasBody{Res: &types.QueryChangedDiskAreasResponse{Returnval: types.DiskChangeInfo{
		StartOffset: req.StartOffset,
		Length:      h.size - req.StartOffset,
		ChangedArea: []types.DiskChangeExtent{{Start: 0, Length: h.size}},
	}}}
}

// noDisk stands in for the vddk reader: it notes the snapshot it is asked to
// read and reads nothing.
type noDisk struct{ asked []string }

func (r *noDisk) Open(_ context.Context, req reader.OpenRequest) (reader.Export, error) {
	r.asked = append(r.asked, req.SnapshotID)
	return nil, errors.New("the test reads no disk")
}

// TestSyncOnVSphereTakesAndRemovesTheSnapshot signs in, turns change tracking
// on and takes the snapshot of the cycle. The vddk reader is not built, so the
// copy fails, and the snapshot is removed on that way out too. The subtests
// take the other ways out of the snapshot and hand it to the disk reads.
func TestSyncOnVSphereTakesAndRemovesTheSnapshot(t *testing.T) {
	v := newVCenter(t)
	if f := v.facts(); f.ChangeTracking || f.Snapshots != 0 || !f.PoweredOn {
		t.Fatalf("the VM starts as %+v", f)
	}
	ctx := context.Background()
	r, stderr := v.fail(ctx, t, newApp())
	wantError(t, r, result.LibraryLoadFailed, "vddk reader is not built")
	if r.SnapshotRemoved == nil || !*r.SnapshotRemoved {
		t.Fatalf("snapshotRemoved %v, want true", r.SnapshotRemoved)
	}
	for _, want := range []string{"change tracking turned on for " + v.vm, "snapshot openova-mig-m1-c2 (", " removed"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr %q lacks %q", stderr, want)
		}
	}
	if f := v.facts(); !f.ChangeTracking || f.Snapshots != 0 {
		t.Fatalf("after the sync the VM has change tracking %t and %d snapshots, want on and none", f.ChangeTracking, f.Snapshots)
	}
	// A second cycle finds change tracking on and leaves it so.
	_, stderr = v.fail(ctx, t, newApp(), "--snapshot-prefix", "x-")
	if strings.Contains(stderr, "change tracking turned on") || !strings.Contains(stderr, "snapshot x-m1-c2 (") {
		t.Fatalf("second cycle: stderr %q", stderr)
	}
	if f := v.facts(); f.Snapshots != 0 {
		t.Fatalf("the second cycle left %d snapshots", f.Snapshots)
	}

	t.Run("the run ends while the snapshot task runs", func(t *testing.T) {
		v := newVCenter(t)
		v.track()
		delayTask(t, "CreateSnapshotEx", 300)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		v.on("CreateSnapshot_Task", func(*simulator.Method) (mo.Reference, types.BaseMethodFault) {
			cancel()
			return nil, nil
		})
		r, _ := v.fail(ctx, t, newApp())
		wantError(t, r, result.Timeout, "canceled")
		if r.SnapshotRemoved == nil || !*r.SnapshotRemoved {
			t.Fatalf("snapshotRemoved %v, want true", r.SnapshotRemoved)
		}
		if f := v.facts(); f.Snapshots != 0 {
			t.Fatalf("the stopped sync left %d snapshots", f.Snapshots)
		}
	})

	t.Run("a refused snapshot ends SnapshotFailed", func(t *testing.T) {
		v := newVCenter(t)
		v.track()
		v.on("CreateSnapshot_Task", func(*simulator.Method) (mo.Reference, types.BaseMethodFault) {
			return nil, &types.InvalidState{}
		})
		r, _ := v.fail(ctx, t, newApp())
		wantError(t, r, result.SnapshotFailed, "snapshot "+v.vm)
		if r.SnapshotRemoved == nil || !*r.SnapshotRemoved {
			t.Fatalf("snapshotRemoved %v, want true: a refused snapshot is not made", r.SnapshotRemoved)
		}
		if f := v.facts(); f.Snapshots != 0 {
			t.Fatalf("the refused snapshot left %d snapshots", f.Snapshots)
		}
	})

	t.Run("the stale snapshots of this migration go first, children included", func(t *testing.T) {
		v := newVCenter(t)
		v.track()
		// The stale ones of m1 are the root and the last child; between them
		// are other migrations' names, a name without the prefix and two names
		// that are no cycle's.
		keep := []string{"m1-c1", "openova-mig-m1-copy-c1", "openova-mig-m10-c1", "openova-mig-m1-b-c2", "openova-mig-m1-c1x", "openova-mig-xm1-c1", "openova-mig-m1-c", "openova-mig-m1-c5-c0"}
		v.take("openova-mig-m1-c1")
		v.take(keep...)
		v.take("openova-mig-m1-c12")
		r, stderr := v.fail(ctx, t, newApp())
		wantError(t, r, result.LibraryLoadFailed)
		if n := staleRemoved(t, r); n != 2 {
			t.Errorf("staleSnapshotsRemoved %d, want 2", n)
		}
		if got := v.snapshots(); !slices.Equal(got, keep) {
			t.Errorf("the VM holds the snapshots %q, want %q: only openova-mig-m1-c1 and openova-mig-m1-c12 go", got, keep)
		}
		if !strings.Contains(stderr, "snapshot openova-mig-m1-c2 (") {
			t.Errorf("stderr %q: the cycle's snapshot was not taken", stderr)
		}
	})

	t.Run("a failed removal of a stale snapshot takes no new one", func(t *testing.T) {
		v := newVCenter(t)
		v.track()
		v.take("openova-mig-m1-c1")
		v.on("RemoveSnapshot_Task", func(*simulator.Method) (mo.Reference, types.BaseMethodFault) {
			return nil, &types.InvalidState{}
		})
		r, stderr := v.fail(ctx, t, newApp())
		wantError(t, r, result.SnapshotFailed, "remove the stale snapshots of the migration m1 under the prefix openova-mig-")
		if n := staleRemoved(t, r); n != 0 {
			t.Errorf("staleSnapshotsRemoved %d, want 0", n)
		}
		if r.SnapshotRemoved != nil || strings.Contains(stderr, "openova-mig-m1-c2") {
			t.Errorf("snapshotRemoved %v, stderr %q: the cycle's snapshot was taken", r.SnapshotRemoved, stderr)
		}
		if got, want := v.snapshots(), []string{"openova-mig-m1-c1"}; !slices.Equal(got, want) {
			t.Errorf("the VM holds the snapshots %q, want %q", got, want)
		}
	})

	t.Run("a failed removal says the snapshot stays", func(t *testing.T) {
		v := newVCenter(t)
		v.track()
		v.on("RemoveSnapshot_Task", func(*simulator.Method) (mo.Reference, types.BaseMethodFault) {
			return nil, &types.InvalidState{}
		})
		r, stderr := v.fail(ctx, t, newApp())
		wantError(t, r, result.LibraryLoadFailed)
		if r.SnapshotRemoved == nil || *r.SnapshotRemoved || !strings.Contains(stderr, "remove snapshot") {
			t.Fatalf("snapshotRemoved %v, want false; stderr %q", r.SnapshotRemoved, stderr)
		}
		if f := v.facts(); f.Snapshots != 1 {
			t.Fatalf("the VM holds %d snapshots, want the one not removed", f.Snapshots)
		}
	})

	t.Run("the areas and the reader are given the snapshot of the cycle", func(t *testing.T) {
		v := newVCenter(t)
		disk, asked := v.readyDisk(t)
		rd := &noDisk{}
		a := newApp()
		a.vddk = rd
		r, stderr := v.fail(ctx, t, a)
		wantError(t, r, result.ReadFailed, fmt.Sprintf("disk %d: the test reads no disk", disk.Key))
		_, after, _ := strings.Cut(stderr, "snapshot openova-mig-m1-c2 (")
		id, _, _ := strings.Cut(after, ")")
		if id == "" {
			t.Fatalf("stderr %q names no snapshot", stderr)
		}
		if len(*asked) != 1 || (*asked)[0] != id || len(rd.asked) != 1 || rd.asked[0] != id {
			t.Fatalf("the areas were asked of %q and the reader of %q, want the snapshot %s of the cycle", *asked, rd.asked, id)
		}
		if r.SnapshotRemoved == nil || !*r.SnapshotRemoved {
			t.Fatalf("snapshotRemoved %v, want true", r.SnapshotRemoved)
		}
		if f := v.facts(); f.Snapshots != 0 {
			t.Fatalf("the sync left %d snapshots", f.Snapshots)
		}
	})

	t.Run("the run ends during the copy", func(t *testing.T) {
		v := newVCenter(t)
		v.readyDisk(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a := newApp()
		a.vddk = stopOnOpen{stop: cancel}
		r, stderr := v.fail(ctx, t, a)
		if r.SnapshotRemoved == nil || !*r.SnapshotRemoved {
			t.Fatalf("snapshotRemoved %v, want true; stderr %q", r.SnapshotRemoved, stderr)
		}
		if f := v.facts(); f.Snapshots != 0 {
			t.Fatalf("the stopped copy left %d snapshots", f.Snapshots)
		}
	})
}

// stopOnOpen stands in for the vddk reader: it ends the run's context when a
// disk is opened, as a signal during the copy does.
type stopOnOpen struct{ stop context.CancelFunc }

func (r stopOnOpen) Open(ctx context.Context, _ reader.OpenRequest) (reader.Export, error) {
	r.stop()
	return nil, ctx.Err()
}

// readyDisk readies the first disk of the VM for a cycle: change tracking
// on, a change identifier the snapshot copies, and the areas query answered.
// It returns the disk and the snapshots the areas were asked of.
func (v *vcenter) readyDisk(t *testing.T) (source.Disk, *[]string) {
	t.Helper()
	v.track()
	f := v.facts()
	if len(f.Disks) == 0 {
		t.Fatalf("the VM has no disk: %+v", f)
	}
	disk := f.Disks[0]
	v.disk = disk.Key
	// The simulator gives a disk no change identifier; the snapshot copies
	// the one set here.
	vm, ok := v.m.Map().Get(types.ManagedObjectReference{Type: "VirtualMachine", Value: v.vm}).(*simulator.VirtualMachine)
	if !ok {
		t.Fatalf("the simulator has no VM %s", v.vm)
	}
	for _, d := range vm.Config.Hardware.Device {
		if vd, ok := d.(*types.VirtualDisk); ok && vd.Key == disk.Key {
			b, ok := vd.Backing.(*types.VirtualDiskFlatVer2BackingInfo)
			if !ok {
				t.Fatalf("disk %d has a backing of %T", disk.Key, vd.Backing)
			}
			b.ChangeId = "52 1a 7c/4"
		}
	}
	asked := []string{}
	v.on("QueryChangedDiskAreas", func(m *simulator.Method) (mo.Reference, types.BaseMethodFault) {
		m.This = types.ManagedObjectReference{Type: "ChangedAreas", Value: "test"}
		return &changedAreas{vm: m.This, size: disk.CapacityBytes, asked: &asked}, nil
	})
	return disk, &asked
}

// TestSyncOnVSpherePoweredOff reads a VM that is off without a snapshot and
// refuses one that runs.
func TestSyncOnVSpherePoweredOff(t *testing.T) {
	v := newVCenter(t)
	ctx := context.Background()
	r, _ := v.fail(ctx, t, newApp(), "--powered-off")
	wantError(t, r, result.ReadFailed, "is running", "--powered-off")
	if r.SnapshotRemoved != nil || v.facts().ChangeTracking {
		t.Fatalf("a refused sync changed the VM or took a snapshot: %+v", r)
	}
	if err := v.c.PowerOff(ctx, v.vm, 0); err != nil {
		t.Fatalf("PowerOff: %v", err)
	}
	r, stderr := v.fail(ctx, t, newApp(), "--powered-off")
	wantError(t, r, result.LibraryLoadFailed)
	if r.SnapshotRemoved != nil || strings.Contains(stderr, "snapshot") {
		t.Fatalf("a sync of a VM that is off took a snapshot: %+v, stderr %q", r, stderr)
	}
	if f := v.facts(); !f.ChangeTracking || f.Snapshots != 0 {
		t.Fatalf("after the sync the VM is %+v", f)
	}
}

func TestSyncOnVSphereFailures(t *testing.T) {
	v := newVCenter(t)
	wrong := strings.Repeat("00:", 19) + "00"
	cases := []struct {
		name   string
		extra  []string
		reason result.Reason
		parts  []string
	}{
		{"thumbprint", []string{"--thumbprint", wrong}, result.ThumbprintMismatch, []string{"thumbprint"}},
		{"no user file", []string{"--username-file", filepath.Join(t.TempDir(), "none")}, result.LoginFailed, []string{"none"}},
		{"no CA bundle", []string{"--ca-bundle-file", filepath.Join(t.TempDir(), "ca.pem")}, result.LoginFailed, []string{"CA bundle"}},
		{"unknown VM", []string{"--vm", "vm-999"}, result.ReadFailed, []string{"has no VM vm-999"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, _ := v.fail(context.Background(), t, newApp(), c.extra...)
			wantError(t, r, c.reason, c.parts...)
			if r.SnapshotRemoved != nil {
				t.Fatalf("snapshotRemoved %v, want none", *r.SnapshotRemoved)
			}
		})
	}
	if f := v.facts(); f.ChangeTracking || f.Snapshots != 0 {
		t.Fatalf("a failed sign-in or lookup changed the VM: %+v", f)
	}
}

func TestSyncOnVSphereUsageErrors(t *testing.T) {
	thumb := strings.Repeat("AB:", 19) + "AB"
	base := []string{"sync", "--vm", "vm-1", "--cycle", "0", "--disk", "2000=/dev/vda", "--provider-url", "https://vc.lab.example/sdk"}
	local := []string{"sync", "--vm", "vm-1", "--cycle", "0", "--disk", "2000=/dev/vda", "--reader", "file", "--tracker-file", "inv.json"}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"file reader", append(base, "--thumbprint", thumb, "--migration", "m", "--reader", "file"), "--reader=file reads local files"},
		{"tracker file", append(base, "--thumbprint", thumb, "--migration", "m", "--tracker-file", "inv.json"), "--tracker-file cannot be given with --provider-url"},
		{"no thumbprint", append(base, "--migration", "m"), "--thumbprint is required"},
		{"thumbprint not in the accepted form", append(base, "--thumbprint", "AB:CD", "--migration", "m"), "--thumbprint: "},
		{"no migration", append(base, "--thumbprint", thumb), "--migration is required"},
		{"empty prefix", append(base, "--thumbprint", thumb, "--migration", "m", "--snapshot-prefix", ""), "--snapshot-prefix cannot be empty"},
		{"vSphere flags without --provider-url", append(local, "--thumbprint", thumb, "--migration", "m"), "--migration, --thumbprint can be given only with --provider-url"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := filepath.Join(t.TempDir(), "result")
			code, stdout, stderr := vmcopy(t, newApp(), append(c.args, "--result-file", res)...)
			if code != exitUsage || stdout != "" || !strings.Contains(stderr, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want %d and %q", code, stdout, stderr, exitUsage, c.want)
			}
			noFile(t, res)
		})
	}
}
