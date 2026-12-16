package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
	"github.com/openova-io/openova/products/vm-migration/internal/vsphere"
)

// answerOf runs a source command that must succeed and decodes its answer
// line into v; it returns the result.
func (v *vcenter) answerOf(t *testing.T, into any, name string, extra ...string) result.Result {
	t.Helper()
	res := filepath.Join(t.TempDir(), "result")
	code, stdout, stderr := vmcopy(t, newApp(), v.sourceArgs(name, res, extra...)...)
	if code != exitOK {
		t.Fatalf("exit %d, stderr %q; want 0", code, stderr)
	}
	if lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], validate.LinePrefix) {
		t.Fatalf("stdout %q, want one answer line", stdout)
	}
	if err := validate.DecodeLine([]byte(stdout), into); err != nil {
		t.Fatalf("decode the answer: %v", err)
	}
	r := readResult(t, res)
	if !r.OK || r.Error != nil || r.Command != name {
		t.Fatalf("result %+v, want an ok %s", r, name)
	}
	return r
}

// simVM returns the simulated machine of the name.
func (v *vcenter) simVM(name string) *simulator.VirtualMachine {
	v.t.Helper()
	for _, e := range v.m.Map().All("VirtualMachine") {
		if vm, ok := e.(*simulator.VirtualMachine); ok && vm.Name == name {
			return vm
		}
	}
	v.t.Fatalf("the simulator has no machine %s", name)
	return nil
}

func TestDescribePrintsTheFactsOfTheMachinesFound(t *testing.T) {
	v := newVCenter(t)
	want := v.facts()
	var got map[string]source.Facts
	r := v.answerOf(t, &got, "describe", "--vm", v.vm, "--vm", "vm-404")
	if len(got) != 1 || got[v.vm].Name != want.Name || got[v.vm].HardwareVersion != want.HardwareVersion ||
		len(got[v.vm].Disks) != len(want.Disks) || len(got[v.vm].NICs) != len(want.NICs) || want.Name == "" {
		t.Fatalf("answer %+v, want only %s as %+v", got, v.vm, want)
	}
	if string(r.Data) != `{"asked":2,"found":1}` {
		t.Fatalf("data %s, want 2 asked and 1 found", r.Data)
	}
}

func TestDescribeFailures(t *testing.T) {
	wrong := strings.Repeat("00:", 19) + "00"
	cases := []struct {
		name   string
		refuse string
		extra  []string
		reason result.Reason
	}{
		{"thumbprint", "", []string{"--thumbprint", wrong}, result.ThumbprintMismatch},
		{"machines refused", "VirtualMachine", nil, result.ReadFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := newVCenter(t)
			if c.refuse != "" {
				v.refuseReadsOf(c.refuse)
			}
			res := filepath.Join(t.TempDir(), "result")
			code, stdout, stderr := vmcopy(t, newApp(), v.sourceArgs("describe", res, append([]string{"--vm", v.vm}, c.extra...)...)...)
			if code != exitFail || stdout != "" {
				t.Fatalf("exit %d, stdout %q, stderr %q; want %d and no answer", code, stdout, stderr, exitFail)
			}
			wantError(t, readResult(t, res), c.reason)
		})
	}
}

func TestListMachinesPrintsTheMachinesByName(t *testing.T) {
	v := newVCenter(t)
	off := v.simVM("DC0_H0_VM1")
	off.Runtime.PowerState = types.VirtualMachinePowerStatePoweredOff
	off.Config.GuestId = "windows9Server64Guest"
	v.simVM("DC0_C0_RP0_VM1").Config.Template = true
	var got []vsphere.Machine
	r := v.answerOf(t, &got, "list-machines", "--name", "vm1")
	if len(got) != 1 || got[0].Name != "DC0_H0_VM1" || got[0].ID != off.Self.Value || got[0].PoweredOn ||
		got[0].GuestFamily != "windows" || got[0].NICs != 1 || got[0].DiskBytes <= 0 {
		t.Fatalf("machines %+v, want the powered-off windows DC0_H0_VM1 alone", got)
	}
	if string(r.Data) != `{"machines":1}` {
		t.Fatalf("data %s, want 1 machine", r.Data)
	}
	v.answerOf(t, &got, "list-machines", "--name", "_VM", "--limit", "2")
	if len(got) != 2 || got[0].Name != "DC0_C0_RP0_VM0" || got[1].Name != "DC0_H0_VM0" || !got[0].PoweredOn {
		t.Fatalf("machines %+v, want the first two by name", got)
	}
}

func TestListMachinesFailsWhenTheReadIsRefused(t *testing.T) {
	v := newVCenter(t)
	// A list reads the machines through a container view of the inventory.
	v.refuseReadsOf("ContainerView")
	res := filepath.Join(t.TempDir(), "result")
	if code, stdout, _ := vmcopy(t, newApp(), v.sourceArgs("list-machines", res)...); code != exitFail || stdout != "" {
		t.Fatalf("exit %d, stdout %q; want %d and no answer", code, stdout, exitFail)
	}
	wantError(t, readResult(t, res), result.ReadFailed)
}

func TestDescribeAndListUsageErrors(t *testing.T) {
	base := []string{"--provider-url", "https://vc.lab.example/sdk", "--thumbprint", strings.Repeat("AB:", 19) + "AB"}
	var many []string
	for _, id := range ids("vm", maxDescribe+1) {
		many = append(many, "--vm", id)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"describe of nothing", []string{"describe"}, "--vm is required"},
		{"describe of too many", append([]string{"describe"}, many...), fmt.Sprintf("at most %d", maxDescribe)},
		{"describe of a machine twice", []string{"describe", "--vm", "vm-1", "--vm", "vm-1"}, "given twice"},
		{"describe of an empty machine", []string{"describe", "--vm", ""}, "cannot be empty"},
		{"list of none", []string{"list-machines", "--limit", "0"}, "--limit must be 1 to 500"},
		{"list of too many", []string{"list-machines", "--limit", "501"}, "--limit must be 1 to 500"},
		{"describe without a source", []string{"describe", "--vm", "vm-1", "--provider-url", ""}, "--provider-url is required"},
		{"list without a source", []string{"list-machines", "--provider-url", ""}, "--provider-url is required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := filepath.Join(t.TempDir(), "result")
			args := append(append(append([]string{c.args[0]}, base...), c.args[1:]...), "--result-file", res)
			code, stdout, stderr := vmcopy(t, newApp(), args...)
			if code != exitUsage || stdout != "" || !strings.Contains(stderr, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want %d and %q", code, stdout, stderr, exitUsage, c.want)
			}
			noFile(t, res)
		})
	}
}

func TestHelpListsDescribeAndList(t *testing.T) {
	_, stdout, _ := vmcopy(t, newApp(), "--help")
	got := regexp.MustCompile(`(?m)^  (describe|list-machines) +\S`).FindAllStringSubmatch(stdout, -1)
	if len(got) != 2 || got[0][1] != "describe" || got[1][1] != "list-machines" {
		t.Fatalf("command lines %q in\n%s", got, stdout)
	}
	for name, own := range map[string][]string{"describe": {"-vm"}, "list-machines": {"-name", "-limit"}} {
		res := filepath.Join(t.TempDir(), "result")
		code, _, stderr := vmcopy(t, newApp(), name, "-h", "--result-file", res)
		for _, flag := range append([]string{"-provider-url", "-thumbprint"}, own...) {
			if code != exitOK || !strings.Contains(stderr, flag) {
				t.Fatalf("%s: exit %d, the help lacks %s:\n%s", name, code, flag, stderr)
			}
		}
		noFile(t, res)
	}
}
