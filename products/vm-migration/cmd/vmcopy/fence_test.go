package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
)

// simMachine is the simulated source machine v.vm.
func (v *vcenter) simMachine() *simulator.VirtualMachine {
	v.t.Helper()
	vm, ok := v.m.Map().Get(types.ManagedObjectReference{Type: "VirtualMachine", Value: v.vm}).(*simulator.VirtualMachine)
	if !ok {
		v.t.Fatalf("the simulator has no machine %s", v.vm)
	}
	return vm
}

// card is the network card of the source machine as the simulator holds it.
func (v *vcenter) card() *types.VirtualEthernetCard {
	v.t.Helper()
	for _, d := range v.simMachine().Config.Hardware.Device {
		if c, ok := d.(types.BaseVirtualEthernetCard); ok {
			return c.GetVirtualEthernetCard()
		}
	}
	v.t.Fatalf("the machine %s has no network card", v.vm)
	return nil
}

// setCard sets the flags of the machine's card: connected now and connected
// when the machine powers on.
func (v *vcenter) setCard(connected, atPowerOn bool) {
	v.t.Helper()
	c := v.card()
	if c.Connectable == nil {
		c.Connectable = &types.VirtualDeviceConnectInfo{}
	}
	c.Connectable.Connected, c.Connectable.StartConnected = connected, atPowerOn
}

// wantCard fails the test unless the card has the flags.
func (v *vcenter) wantCard(step string, connected, atPowerOn bool) {
	v.t.Helper()
	c := v.card()
	if c.Connectable == nil || c.Connectable.Connected != connected || c.Connectable.StartConnected != atPowerOn {
		v.t.Fatalf("%s: card %+v, want connected %t and at power-on %t", step, c.Connectable, connected, atPowerOn)
	}
}

// fenceRun runs fence or unfence for the Migration against the simulated
// vCenter with extra flags after the machine's; it returns the exit code, the
// result and the standard error.
func (v *vcenter) fenceRun(ctx context.Context, name, migration string, extra ...string) (int, result.Result, string) {
	v.t.Helper()
	res := filepath.Join(v.t.TempDir(), "result")
	args := v.sourceArgs(name, res, append([]string{"--vm", v.vm, "--migration", migration}, extra...)...)
	code, stdout, stderr := vmcopyCtx(ctx, v.t, newApp(), args...)
	if stdout != "" {
		v.t.Fatalf("%s: stdout %q, want nothing", name, stdout)
	}
	return code, readResult(v.t, res), stderr
}

// wantEnd fails the test unless the run ended with the exit code and, for a
// failure, the last line of its standard error says verdict or not one.
func wantEnd(t *testing.T, name string, code int, stderr string, wantCode int, reason result.Reason) {
	t.Helper()
	if code != wantCode {
		t.Fatalf("%s: exit %d, want %d; stderr %q", name, code, wantCode, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	last := lines[len(lines)-1]
	switch wantCode {
	case exitFail:
		if !strings.HasPrefix(last, fmt.Sprintf("vmcopy %s: verdict: %s: ", name, reason)) {
			t.Fatalf("%s: last line %q, want a %s verdict", name, last, reason)
		}
	case exitUnreached:
		if !strings.HasPrefix(last, fmt.Sprintf("vmcopy %s: not a verdict: %s: ", name, reason)) {
			t.Fatalf("%s: last line %q, want %s as no verdict", name, last, reason)
		}
	case exitOK:
		if strings.Contains(stderr, "verdict") {
			t.Fatalf("%s: stderr %q, want no verdict line on success", name, stderr)
		}
	}
}

func TestFenceThenUnfenceRestoresTheRecordedCards(t *testing.T) {
	cases := []struct {
		name                 string
		connected, atPowerOn bool
	}{
		{"connected and at power-on", true, true},
		{"connected now only", true, false},
		{"at power-on only", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := newVCenter(t)
			v.simMachine().Runtime.PowerState = types.VirtualMachinePowerStatePoweredOn
			v.simMachine().Config.Annotation = "note\n"
			v.setCard(c.connected, c.atPowerOn)
			key := v.card().Key
			code, r, stderr := v.fenceRun(context.Background(), "fence", "mig-a",
				"--phase-generation", "3", "--rollback-generation", "2")
			wantEnd(t, "fence", code, stderr, exitOK, "")
			if !r.OK || r.Error != nil || r.Command != "fence" || r.VM != v.vm || r.Data != nil {
				t.Fatalf("fence result %+v, want ok for %s without data", r, v.vm)
			}
			if want := "vmcopy fence: sent at phase generation 3, rollback generation 2\n"; !strings.Contains(stderr, want) {
				t.Fatalf("fence stderr %q lacks %q", stderr, want)
			}
			v.wantCard("fenced", false, false)
			ann := v.simMachine().Config.Annotation
			record := fmt.Sprintf("%s=%d:%d:%d", source.FenceCardsAnnotation, key, b2i(c.connected), b2i(c.atPowerOn))
			if !strings.Contains(ann, source.FenceAnnotation+"=mig-a\n") || !strings.Contains(ann, record) || !strings.Contains(ann, "note") {
				t.Fatalf("fenced: annotation %q, want the owner, %q and the note", ann, record)
			}
			code, r, stderr = v.fenceRun(context.Background(), "unfence", "mig-a")
			wantEnd(t, "unfence", code, stderr, exitOK, "")
			if !r.OK || r.Command != "unfence" || r.VM != v.vm || r.Data != nil {
				t.Fatalf("unfence result %+v, want ok without data", r)
			}
			if strings.Contains(stderr, "sent at") {
				t.Fatalf("unfence stderr %q: no generation was sent, want none logged", stderr)
			}
			v.wantCard("unfenced", c.connected, c.atPowerOn)
			if got := v.simMachine().Config.Annotation; got != "note\n" {
				t.Fatalf("unfenced: annotation %q, want the note alone", got)
			}
		})
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestFenceAndUnfenceAreRepeatSafe: a second fence keeps the first record, and
// a second unfence of cards that were connected is a clean no-op.
func TestFenceAndUnfenceAreRepeatSafe(t *testing.T) {
	v := newVCenter(t)
	v.simMachine().Runtime.PowerState = types.VirtualMachinePowerStatePoweredOn
	// The simulator applies only an annotation that is not empty, so a note
	// stays for the unfence to leave.
	v.simMachine().Config.Annotation = "kept\n"
	v.setCard(true, true)
	for i := range 2 {
		code, r, stderr := v.fenceRun(context.Background(), "fence", "mig-a")
		wantEnd(t, "fence", code, stderr, exitOK, "")
		if !r.OK {
			t.Fatalf("fence %d: result %+v, want ok", i+1, r)
		}
		v.wantCard(fmt.Sprintf("fence %d", i+1), false, false)
	}
	if ann := v.simMachine().Config.Annotation; !strings.Contains(ann, fmt.Sprintf("%d:1:1", v.card().Key)) {
		t.Fatalf("annotation %q, want the first record of a connected card kept", ann)
	}
	for i := range 2 {
		code, r, stderr := v.fenceRun(context.Background(), "unfence", "mig-a")
		wantEnd(t, "unfence", code, stderr, exitOK, "")
		if !r.OK || r.Data != nil {
			t.Fatalf("unfence %d: result %+v, want ok without data", i+1, r)
		}
		v.wantCard(fmt.Sprintf("unfence %d", i+1), true, true)
	}
	if ann := v.simMachine().Config.Annotation; ann != "kept\n" {
		t.Fatalf("annotation %q, want the note alone again", ann)
	}
}

// TestUnfenceWithoutItsRecord: a card left disconnected without the fence
// line is not touched; the cards are named and the end is a verdict.
func TestUnfenceWithoutItsRecord(t *testing.T) {
	v := newVCenter(t)
	v.simMachine().Runtime.PowerState = types.VirtualMachinePowerStatePoweredOn
	v.setCard(true, false)
	if code, _, stderr := v.fenceRun(context.Background(), "fence", "mig-a"); code != exitOK {
		t.Fatalf("fence: exit %d, stderr %q", code, stderr)
	}
	v.simMachine().Config.Annotation = "note\n"
	code, r, stderr := v.fenceRun(context.Background(), "unfence", "mig-a")
	wantEnd(t, "unfence", code, stderr, exitFail, result.FenceRecordMissing)
	wantError(t, r, result.FenceRecordMissing, "fence line is gone")
	key := v.card().Key
	if want := fmt.Sprintf(`{"unknownCards":[%d]}`, key); string(r.Data) != want {
		t.Fatalf("data %s, want %s", r.Data, want)
	}
	if want := fmt.Sprintf("vmcopy unfence: the cards [%d] are not in the fence record and are left as they are\n", key); !strings.Contains(stderr, want) {
		t.Fatalf("stderr %q lacks %q", stderr, want)
	}
	v.wantCard("left", false, false)
}

// TestFenceOfAnotherMigration: a machine fenced by one Migration is neither
// fenced again nor unfenced by another; the end is a verdict.
func TestFenceOfAnotherMigration(t *testing.T) {
	v := newVCenter(t)
	v.setCard(true, true)
	if code, _, stderr := v.fenceRun(context.Background(), "fence", "mig-a"); code != exitOK {
		t.Fatalf("fence: exit %d, stderr %q", code, stderr)
	}
	for _, name := range []string{"fence", "unfence"} {
		code, r, stderr := v.fenceRun(context.Background(), name, "mig-b")
		wantEnd(t, name, code, stderr, exitFail, result.NotFencedByOwner)
		wantError(t, r, result.NotFencedByOwner, "another owner")
		v.wantCard(name+" of another Migration", false, false)
	}
	if ann := v.simMachine().Config.Annotation; !strings.Contains(ann, source.FenceAnnotation+"=mig-a") {
		t.Fatalf("annotation %q, want mig-a's fence kept", ann)
	}
}

// TestFenceFailures: what the provider answers is a verdict; a provider that
// cannot be read, or a run that ends first, is not one.
func TestFenceFailures(t *testing.T) {
	refuseReconfigure := func(f types.BaseMethodFault) func(v *vcenter) {
		return func(v *vcenter) {
			v.on("ReconfigVM_Task", func(*simulator.Method) (mo.Reference, types.BaseMethodFault) { return nil, f })
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name    string
		command string
		ctx     context.Context
		setup   func(v *vcenter)
		extra   []string
		code    int
		reason  result.Reason
		parts   []string
	}{
		{"thumbprint", "fence", nil, nil, []string{"--thumbprint", strings.Repeat("00:", 19) + "00"}, exitFail, result.ThumbprintMismatch, nil},
		{"reads refused", "fence", nil, func(v *vcenter) { v.refuseReadsOf("VirtualMachine") }, nil, exitFail, result.LoginFailed, nil},
		{"change refused", "fence", nil, refuseReconfigure(&types.InvalidState{}), nil, exitFail, result.WriteFailed, []string{"fence"}},
		{"changed meanwhile", "unfence", nil, func(v *vcenter) {
			v.simMachine().Config.Annotation = fmt.Sprintf("%s=mig-a\n%s=%d:1:1\n", source.FenceAnnotation, source.FenceCardsAnnotation, v.card().Key)
			refuseReconfigure(&types.ConcurrentAccess{})(v)
		}, nil, exitFail, result.WriteFailed, []string{"attempts"}},
		{"record unreadable", "unfence", nil, func(v *vcenter) {
			v.simMachine().Config.Annotation = source.FenceAnnotation + "=mig-a\n" + source.FenceCardsAnnotation + "=4000-1\n"
		}, nil, exitUnreached, result.ReadFailed, []string{"4000-1"}},
		{"no provider", "unfence", nil, nil, []string{"--provider-url", "https://" + closedAddress(t) + "/sdk"}, exitUnreached, result.ReadFailed, []string{"connect to"}},
		{"stopped", "fence", cancelled, nil, nil, exitUnreached, result.Timeout, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := newVCenter(t)
			v.setCard(true, true)
			if c.setup != nil {
				c.setup(v)
			}
			ctx := c.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			code, r, stderr := v.fenceRun(ctx, c.command, "mig-a", c.extra...)
			wantEnd(t, c.command, code, stderr, c.code, c.reason)
			wantError(t, r, c.reason, c.parts...)
			if r.VM != v.vm {
				t.Fatalf("vm %q, want %s", r.VM, v.vm)
			}
			if c.reason != result.ReadFailed && c.reason != result.Timeout {
				return
			}
			v.wantCard("untouched", true, true)
		})
	}
}

// TestFenceTakesEveryArgumentOfTheRollbackJob: the arguments a rollback Job
// sends are all taken, an unknown one is refused, and a missing machine or
// Migration is a usage error that writes no result.
func TestFenceTakesEveryArgumentOfTheRollbackJob(t *testing.T) {
	base := []string{"--provider-url", "https://vc.lab.example/sdk", "--thumbprint", strings.Repeat("AB:", 19) + "AB"}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no machine", []string{"--migration", "m1"}, "--vm is required"},
		{"no Migration", []string{"--vm", "vm-1"}, "--migration is required"},
		{"no provider", nil, "--provider-url"},
		{"unknown flag", []string{"--vm", "vm-1", "--migration", "m1", "--force"}, "flag provided but not defined: -force"},
		{"bad generation", []string{"--vm", "vm-1", "--migration", "m1", "--phase-generation", "two"}, "invalid value"},
		{"extra argument", []string{"--vm", "vm-1", "--migration", "m1", "now"}, `unexpected argument "now"`},
	}
	for _, name := range []string{"fence", "unfence"} {
		for _, c := range cases {
			t.Run(name+" "+c.name, func(t *testing.T) {
				res := filepath.Join(t.TempDir(), "result")
				args := append([]string{name, "--result-file", res}, c.args...)
				if c.name != "no provider" {
					args = append(args, base...)
				} else {
					args = append(args, "--vm", "vm-1", "--migration", "m1")
				}
				code, stdout, stderr := vmcopy(t, newApp(), args...)
				if code != exitUsage || stdout != "" || !strings.Contains(stderr, c.want) {
					t.Fatalf("exit %d, stdout %q, stderr %q; want %d and %q", code, stdout, stderr, exitUsage, c.want)
				}
				noFile(t, res)
			})
		}
	}
	v := newVCenter(t)
	v.setCard(true, true)
	job := []string{"--phase-generation", "7", "--rollback-generation", "5"}
	for _, name := range []string{"fence", "unfence"} {
		code, r, stderr := v.fenceRun(context.Background(), name, "mig-a", job...)
		wantEnd(t, name, code, stderr, exitOK, "")
		if !r.OK {
			t.Fatalf("%s: result %+v, want ok", name, r)
		}
		if want := fmt.Sprintf("vmcopy %s: sent at phase generation 7, rollback generation 5\n", name); !strings.Contains(stderr, want) {
			t.Fatalf("%s: stderr %q lacks %q", name, stderr, want)
		}
	}
	code, _, stderr := v.fenceRun(context.Background(), "fence", "mig-a", "--rollback-generation", "0")
	if want := "vmcopy fence: sent at phase generation -1, rollback generation 0\n"; code != exitOK || !strings.Contains(stderr, want) {
		t.Fatalf("exit %d, stderr %q; want 0 and %q", code, stderr, want)
	}
}

func TestHelpListsTheFenceAndProbeCommands(t *testing.T) {
	code, stdout, _ := vmcopy(t, newApp(), "help")
	if code != exitOK {
		t.Fatalf("exit %d, want 0", code)
	}
	for _, want := range []string{"\n  fence ", "\n  unfence ", "\n  probe ", "says whether their end is a\nverdict"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("help %q lacks %q", stdout, want)
		}
	}
}
