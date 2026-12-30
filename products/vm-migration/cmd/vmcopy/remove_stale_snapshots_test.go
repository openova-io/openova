package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// removeArgs are the flags of a remove-stale-snapshots of the VM for the
// migration m1, with extra after them.
func (v *vcenter) removeArgs(res string, extra ...string) []string {
	args := []string{"remove-stale-snapshots", "--vm", v.vm, "--migration", "m1",
		"--provider-url", v.url, "--thumbprint", v.thumb,
		"--username-file", v.user, "--password-file", v.cred, "--result-file", res}
	return append(args, extra...)
}

// removed reads how many snapshots the result says were removed.
func removed(t *testing.T, r result.Result) int {
	t.Helper()
	var d struct {
		N *int `json:"removed"`
	}
	if err := json.Unmarshal(r.Data, &d); err != nil || d.N == nil {
		t.Fatalf("data %s holds no removed: %v", r.Data, err)
	}
	return *d.N
}

func TestRemoveStaleSnapshots(t *testing.T) {
	ctx := context.Background()
	keep := []string{"m1-c1", "openova-mig-m10-c1", "openova-mig-m1-c1x", "openova-mig-xm1-c1"}

	t.Run("the migration's cycle snapshots older than the limit go, children included", func(t *testing.T) {
		v := newVCenter(t)
		v.take("openova-mig-m1-c1")
		v.take(keep...)
		v.take("openova-mig-m1-c12")
		res := filepath.Join(t.TempDir(), "result")
		code, stdout, stderr := vmcopyCtx(ctx, t, newApp(), v.removeArgs(res, "--older-than-minutes", "0")...)
		if code != exitOK || stdout != "" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		r := readResult(t, res)
		if !r.OK || r.Command != "remove-stale-snapshots" || r.VM != v.vm {
			t.Fatalf("result %+v, want ok for the command and the VM", r)
		}
		if n := removed(t, r); n != 2 {
			t.Errorf("removed %d, want 2", n)
		}
		if got := v.snapshots(); !slices.Equal(got, keep) {
			t.Errorf("the VM holds the snapshots %q, want %q", got, keep)
		}
		if !strings.Contains(stderr, "2 stale snapshots of the migration m1 removed") {
			t.Errorf("stderr %q does not say what was removed", stderr)
		}
	})

	t.Run("by default a snapshot taken just now stays", func(t *testing.T) {
		v := newVCenter(t)
		v.take("openova-mig-m1-c1")
		res := filepath.Join(t.TempDir(), "result")
		code, _, stderr := vmcopyCtx(ctx, t, newApp(), v.removeArgs(res)...)
		if code != exitOK {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
		if n := removed(t, readResult(t, res)); n != 0 {
			t.Errorf("removed %d, want 0: the default is %d minutes", n, defaultStaleAfterMinutes)
		}
		if got, want := v.snapshots(), []string{"openova-mig-m1-c1"}; !slices.Equal(got, want) {
			t.Errorf("the VM holds the snapshots %q, want %q", got, want)
		}
	})

	t.Run("a refused removal ends SnapshotFailed", func(t *testing.T) {
		v := newVCenter(t)
		v.take("openova-mig-m1-c1")
		v.on("RemoveSnapshot_Task", func(*simulator.Method) (mo.Reference, types.BaseMethodFault) {
			return nil, &types.InvalidState{}
		})
		res := filepath.Join(t.TempDir(), "result")
		code, _, stderr := vmcopyCtx(ctx, t, newApp(), v.removeArgs(res, "--older-than-minutes", "0")...)
		if code != exitFail {
			t.Fatalf("exit %d, want %d; stderr %q", code, exitFail, stderr)
		}
		r := readResult(t, res)
		wantError(t, r, result.SnapshotFailed, "remove the stale snapshots of the migration m1 under the prefix openova-mig- (0 removed)")
		if n := removed(t, r); n != 0 {
			t.Errorf("removed %d, want 0", n)
		}
	})

	t.Run("a source that cannot be signed in to ends LoginFailed", func(t *testing.T) {
		v := newVCenter(t)
		res := filepath.Join(t.TempDir(), "result")
		code, _, _ := vmcopyCtx(ctx, t, newApp(), v.removeArgs(res, "--username-file", filepath.Join(t.TempDir(), "none"))...)
		if code != exitFail {
			t.Fatalf("exit %d, want %d", code, exitFail)
		}
		wantError(t, readResult(t, res), result.LoginFailed)
	})
}

func TestRemoveStaleSnapshotsUsageErrors(t *testing.T) {
	thumb := strings.Repeat("AB:", 19) + "AB"
	src := []string{"--provider-url", "https://vc.lab.example/sdk", "--thumbprint", thumb}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no machine", append([]string{"--migration", "m1"}, src...), "--vm is required"},
		{"no migration", append([]string{"--vm", "vm-1"}, src...), "--migration is required"},
		{"empty prefix", append([]string{"--vm", "vm-1", "--migration", "m1", "--snapshot-prefix", ""}, src...), "--snapshot-prefix cannot be empty"},
		{"negative age", append([]string{"--vm", "vm-1", "--migration", "m1", "--older-than-minutes", "-1"}, src...), "--older-than-minutes is -1, want 0 or more"},
		{"no source", []string{"--vm", "vm-1", "--migration", "m1"}, "--provider-url is required"},
		{"no thumbprint", []string{"--vm", "vm-1", "--migration", "m1", "--provider-url", "https://vc.lab.example/sdk"}, "--thumbprint is required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := filepath.Join(t.TempDir(), "result")
			args := append(append([]string{"remove-stale-snapshots"}, c.args...), "--result-file", res)
			code, stdout, stderr := vmcopy(t, newApp(), args...)
			if code != exitUsage || stdout != "" || !strings.Contains(stderr, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want %d and %q", code, stdout, stderr, exitUsage, c.want)
			}
			noFile(t, res)
		})
	}
}

func TestHelpListsRemoveStaleSnapshots(t *testing.T) {
	_, stdout, _ := vmcopy(t, newApp(), "--help")
	if !regexp.MustCompile(`(?m)^  remove-stale-snapshots +\S`).MatchString(stdout) {
		t.Fatalf("the help lacks remove-stale-snapshots:\n%s", stdout)
	}
	res := filepath.Join(t.TempDir(), "result")
	code, _, stderr := vmcopy(t, newApp(), "remove-stale-snapshots", "-h", "--result-file", res)
	for _, flag := range []string{"-vm", "-migration", "-snapshot-prefix", "-older-than-minutes", "(default 120)", "-provider-url", "-thumbprint"} {
		if code != exitOK || !strings.Contains(stderr, flag) {
			t.Fatalf("exit %d, the help lacks %s:\n%s", code, flag, stderr)
		}
	}
	noFile(t, res)
}
