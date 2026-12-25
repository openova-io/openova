package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/probe"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// fakeNet is the network and the clock of a probe in a test: every dial ends
// with err, or answers when err is nil, and a pause moves the clock on.
type fakeNet struct {
	now   time.Time
	err   error
	wait  time.Duration
	dials []string
	waits []time.Duration
}

func (f *fakeNet) prober(wait time.Duration) probe.Prober {
	f.wait = wait
	return probe.Prober{
		Dial:  f.dial,
		Now:   func() time.Time { return f.now },
		Sleep: f.sleep,
		Wait:  wait, Try: time.Second, Pause: time.Minute,
	}
}

func (f *fakeNet) dial(_ context.Context, network, address string) (net.Conn, error) {
	f.dials = append(f.dials, network+" "+address)
	if f.err != nil {
		return nil, f.err
	}
	c, peer := net.Pipe()
	if err := peer.Close(); err != nil {
		return nil, err
	}
	return c, nil
}

func (f *fakeNet) sleep(ctx context.Context, d time.Duration) error {
	f.waits = append(f.waits, d)
	f.now = f.now.Add(d)
	return ctx.Err()
}

func (f *fakeNet) app() *app {
	a := newApp()
	a.prober = f.prober
	return a
}

func dialError(e syscall.Errno) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", e)}
}

// probeRun runs a probe with the args after its result file and returns the
// exit code, the result and the standard error.
func probeRun(ctx context.Context, t *testing.T, a *app, args ...string) (int, result.Result, string) {
	t.Helper()
	res := filepath.Join(t.TempDir(), "result")
	code, stdout, stderr := vmcopyCtx(ctx, t, a, append([]string{"probe", "--result-file", res}, args...)...)
	if stdout != "" {
		t.Fatalf("stdout %q, want nothing", stdout)
	}
	return code, readResult(t, res), stderr
}

// wantProbe fails the test unless the probe ended with the reason, the exit
// code its class gives and the data.
func wantProbe(t *testing.T, code int, r result.Result, stderr string, reason result.Reason, wantCode int, data string) {
	t.Helper()
	wantEnd(t, "probe", code, stderr, wantCode, reason)
	if r.Command != "probe" || string(r.Data) != data {
		t.Fatalf("result %+v with data %s, want probe with %s", r, r.Data, data)
	}
	if reason == probe.Answered {
		if !r.OK || r.Error != nil {
			t.Fatalf("result %+v, want ok", r)
		}
		return
	}
	wantError(t, r, reason)
}

// TestProbeEndsWithItsReason: the address answered and the three ways it did
// not are verdicts; every way the probe could not try is not one.
func TestProbeEndsWithItsReason(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		reason result.Reason
		ctx    context.Context
		err    error
		code   int
		data   string
		dials  int
		parts  []string
	}{
		{probe.Answered, nil, nil, exitOK, `{"port":22}`, 1, nil},
		{probe.Refused, nil, dialError(syscall.ECONNREFUSED), exitFail, `{"port":3389}`, 6, []string{"within 2m0s", "connection refused"}},
		{probe.NoRoute, nil, dialError(syscall.EHOSTUNREACH), exitFail, `{"port":3389}`, 6, []string{"within 2m0s", "no route to host"}},
		{probe.TimedOut, nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}, exitFail, `{"port":3389}`, 6, []string{"within 2m0s"}},
		{probe.NoNetwork, nil, dialError(syscall.ENETUNREACH), exitUnreached, `{"port":22}`, 1, []string{"network is unreachable"}},
		{probe.NotResolved, nil, &net.DNSError{Err: "no such host", Name: "db.lab.example", IsNotFound: true}, exitUnreached, `{"port":22}`, 1, []string{"no such host"}},
		{probe.DialFailed, nil, errors.New("socket: too many open files"), exitUnreached, `{"port":22}`, 1, []string{"too many open files"}},
		{probe.Stopped, cancelled, dialError(syscall.ECONNREFUSED), exitUnreached, `{"port":22}`, 1, []string{"stopped"}},
	}
	for _, c := range cases {
		t.Run(string(c.reason), func(t *testing.T) {
			f := &fakeNet{now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), err: c.err}
			ctx := c.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			code, r, stderr := probeRun(ctx, t, f.app(), "--address", "10.0.0.7", "--port", "22", "--port", "3389", "--wait", "2m")
			wantProbe(t, code, r, stderr, c.reason, c.code, c.data)
			if c.reason != probe.Answered {
				wantError(t, r, c.reason, c.parts...)
			}
			if r.VM != "" {
				t.Fatalf("vm %q, want none for a probe not tied to the source", r.VM)
			}
			if len(f.dials) != c.dials || f.dials[0] != "tcp 10.0.0.7:22" {
				t.Fatalf("dials %q, want %d starting with port 22", f.dials, c.dials)
			}
			if f.wait != 2*time.Minute {
				t.Fatalf("the prober waits %s, want the --wait of 2m", f.wait)
			}
			want := []time.Duration(nil)
			if c.dials == 6 {
				want = []time.Duration{time.Minute, time.Minute}
			}
			if !reflect.DeepEqual(f.waits, want) {
				t.Fatalf("pauses %v, want %v", f.waits, want)
			}
		})
	}
}

// TestProbeArguments: the arguments the cutover Job sends are taken with the
// default wait; an argument that cannot be used ends the probe BadArguments
// with its result written; an unknown flag is a usage error.
func TestProbeArguments(t *testing.T) {
	f := &fakeNet{}
	code, r, stderr := probeRun(context.Background(), t, f.app(), "--address", "10.8.0.7", "--port", "22")
	wantProbe(t, code, r, stderr, probe.Answered, exitOK, `{"port":22}`)
	if f.wait != probe.DefaultWait {
		t.Fatalf("the prober waits %s, want the default %s", f.wait, probe.DefaultWait)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no address", []string{"--port", "22"}, "--address is required"},
		{"no port", []string{"--address", "10.0.0.7"}, "at least one --port is required"},
		{"bad port", []string{"--address", "10.0.0.7", "--port", "65536"}, `--port "65536" is not a port`},
		{"bad address", []string{"--address", "10.0.0.7:22", "--port", "22"}, "neither an IP address nor a host name"},
		{"no wait", []string{"--address", "10.0.0.7", "--port", "22", "--wait", "0s"}, "--wait 0s is not above zero"},
		{"tied to a name", []string{"--vm", "vm-1", "--migration", "m1", "--address", "db.lab.example", "--port", "22"}, "needs an IP address"},
		{"tied without provider", []string{"--vm", "vm-1", "--migration", "m1", "--address", "10.0.0.7", "--port", "22"}, "--provider-url is required"},
		{"tied without machine", []string{"--provider-url", "https://vc.lab.example/sdk", "--thumbprint", strings.Repeat("AB:", 19) + "AB",
			"--migration", "m1", "--address", "10.0.0.7", "--port", "22"}, "--vm is required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeNet{}
			code, r, stderr := probeRun(context.Background(), t, f.app(), c.args...)
			wantProbe(t, code, r, stderr, probe.BadArguments, exitUnreached, `{}`)
			wantError(t, r, probe.BadArguments, c.want)
			if len(f.dials) != 0 {
				t.Fatalf("dials %q, want none", f.dials)
			}
		})
	}
	for _, args := range [][]string{{"--address", "10.0.0.7", "--port", "22", "--force"}, {"--address", "10.0.0.7", "--port", "22", "now"}, {"--wait", "soon"}} {
		res := filepath.Join(t.TempDir(), "result")
		code, _, stderr := vmcopy(t, newApp(), append([]string{"probe", "--result-file", res}, args...)...)
		if code != exitUsage || stderr == "" {
			t.Fatalf("%q: exit %d, stderr %q; want %d", args, code, stderr, exitUsage)
		}
		noFile(t, res)
	}
}

// holdAddress powers the source machine on with the address on its card.
func (v *vcenter) holdAddress(ip string) {
	v.t.Helper()
	vm := v.simMachine()
	vm.Runtime.PowerState = types.VirtualMachinePowerStatePoweredOn
	if vm.Guest == nil {
		vm.Guest = &types.GuestInfo{}
	}
	vm.Guest.Net = []types.GuestNicInfo{{DeviceConfigId: v.card().Key, IpAddress: []string{ip}}}
}

// tiedProbe runs the probe a rollback Job sends for the source machine vm.
func (v *vcenter) tiedProbe(f *fakeNet, vm, address string, extra ...string) (int, result.Result, string) {
	v.t.Helper()
	res := filepath.Join(v.t.TempDir(), "result")
	args := v.sourceArgs("probe", res, append([]string{"--vm", vm, "--migration", "mig-a", "--address", address,
		"--port", "22", "--port", "3389", "--wait", "2m", "--phase-generation", "4", "--rollback-generation", "1"}, extra...)...)
	code, stdout, stderr := vmcopy(v.t, f.app(), args...)
	if stdout != "" {
		v.t.Fatalf("stdout %q, want nothing", stdout)
	}
	if want := "vmcopy probe: sent at phase generation 4, rollback generation 1\n"; !strings.Contains(stderr, want) {
		v.t.Fatalf("stderr %q lacks %q", stderr, want)
	}
	return code, readResult(v.t, res), stderr
}

// TestProbeTiedToTheSource: an answer counts only when the provider reads the
// source powered on with the address on one of its cards; when that cannot be
// read the probe could not try. No answer carries the power the provider reads.
func TestProbeTiedToTheSource(t *testing.T) {
	refused := dialError(syscall.ECONNREFUSED)
	off := func(v *vcenter) { v.simMachine().Runtime.PowerState = types.VirtualMachinePowerStatePoweredOff }
	unread := func(v *vcenter) { v.refuseReadsOf("VirtualMachine") }
	cases := []struct {
		name    string
		err     error
		setup   func(v *vcenter)
		vm      string
		address string
		reason  result.Reason
		code    int
		data    string
		parts   []string
		log     string
	}{
		{"the source answers", nil, nil, "", "10.0.0.7", probe.Answered, exitOK, `{"port":22,"poweredOn":true}`, nil, ""},
		{"answer unread", nil, unread, "", "10.0.0.7", probe.SourceUnread, exitUnreached, `{"port":22}`, []string{"10.0.0.7:22 answered", "the provider could not be read"}, ""},
		{"answer powered off", nil, off, "", "10.0.0.7", probe.NotTheSource, exitUnreached, `{"port":22}`, []string{"powered off"}, ""},
		{"answer of no machine", nil, nil, "vm-404", "10.0.0.7", probe.NotTheSource, exitUnreached, `{"port":22}`, []string{"does not hold the machine vm-404"}, ""},
		{"answer of another address", nil, nil, "", "10.0.0.8", probe.NotTheSource, exitUnreached, `{"port":22}`, []string{"no card of the machine", "holds 10.0.0.8"}, ""},
		{"no answer powered off", refused, off, "", "10.0.0.7", probe.Refused, exitFail, `{"port":3389,"poweredOn":false}`, nil, ""},
		{"no answer powered on", refused, nil, "", "10.0.0.7", probe.Refused, exitFail, `{"port":3389,"poweredOn":true}`, nil, ""},
		{"no answer unread", refused, unread, "", "10.0.0.7", probe.Refused, exitFail, `{"port":3389}`, nil, "vmcopy probe: whether the source is powered on is not known: "},
		{"no answer of no machine", refused, nil, "vm-404", "10.0.0.7", probe.Refused, exitFail, `{"port":3389}`, nil,
			"vmcopy probe: the provider does not hold the machine vm-404: whether it is powered on is not known\n"},
		{"could not try", dialError(syscall.ENETUNREACH), unread, "", "10.0.0.7", probe.NoNetwork, exitUnreached, `{"port":22}`, nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := newVCenter(t)
			v.holdAddress("10.0.0.7")
			if c.setup != nil {
				c.setup(v)
			}
			vm := c.vm
			if vm == "" {
				vm = v.vm
			}
			code, r, stderr := v.tiedProbe(&fakeNet{err: c.err}, vm, c.address)
			wantProbe(t, code, r, stderr, c.reason, c.code, c.data)
			if c.reason != probe.Answered {
				wantError(t, r, c.reason, c.parts...)
			}
			if r.VM != vm {
				t.Fatalf("vm %q, want %s", r.VM, vm)
			}
			if c.log != "" && !strings.Contains(stderr, c.log) {
				t.Fatalf("stderr %q lacks %q", stderr, c.log)
			}
			if c.log == "" && strings.Contains(stderr, "is not known") {
				t.Fatalf("stderr %q: the provider was not asked, want no word on the power", stderr)
			}
		})
	}
}

// TestProbeIsRepeatSafe: a probe only reads; run twice it ends the same and
// leaves the source machine as it was.
func TestProbeIsRepeatSafe(t *testing.T) {
	v := newVCenter(t)
	v.holdAddress("10.0.0.7")
	v.setCard(true, true)
	annotation := v.simMachine().Config.Annotation
	var first result.Result
	for i := range 2 {
		code, r, stderr := v.tiedProbe(&fakeNet{}, v.vm, "10.0.0.7")
		wantProbe(t, code, r, stderr, probe.Answered, exitOK, `{"port":22,"poweredOn":true}`)
		r.Seconds = 0
		if i == 1 && !reflect.DeepEqual(r, first) {
			t.Fatalf("second probe %+v, want the first %+v", r, first)
		}
		first = r
	}
	v.wantCard("probed", true, true)
	if got := v.simMachine().Config.Annotation; got != annotation {
		t.Fatalf("annotation %q, want %q", got, annotation)
	}
}

// TestAJudgedResultThatCannotBeWritten: a probe whose result cannot be
// written is not a verdict, whatever the address did.
func TestAJudgedResultThatCannotBeWritten(t *testing.T) {
	res := filepath.Join(t.TempDir(), "missing", "result")
	code, _, stderr := vmcopy(t, (&fakeNet{}).app(), "probe", "--result-file", res, "--address", "10.0.0.7", "--port", "22")
	if code != exitUnreached || !strings.HasSuffix(stderr, "vmcopy probe: not a verdict: the result could not be written\n") {
		t.Fatalf("exit %d, stderr %q; want %d and not a verdict", code, stderr, exitUnreached)
	}
}

// TestAFailureWithoutAnError: a result that failed without saying why exits
// as a failure, judged or not, and is never read for a reason it lacks.
func TestAFailureWithoutAnError(t *testing.T) {
	for _, name := range []string{"sync", "fence", "probe"} {
		var stderr strings.Builder
		if code := exitOf(&stderr, name, result.Result{}, verdictOf[name]); code != exitFail || stderr.Len() != 0 {
			t.Errorf("%s: exit %d, stderr %q; want %d and nothing said", name, code, stderr.String(), exitFail)
		}
	}
}

// TestAFailureOfACommandNotJudged: a command whose every failure is a
// verdict prints its reason and message and exits as a failure.
func TestAFailureOfACommandNotJudged(t *testing.T) {
	var stderr strings.Builder
	r := result.Result{Error: result.Fail("SourceNotDescribable", "the source cannot be described")}
	code := exitOf(&stderr, "sync", r, nil)
	if want := "vmcopy sync: SourceNotDescribable: the source cannot be described\n"; code != exitFail || stderr.String() != want {
		t.Fatalf("exit %d, stderr %q; want %d and %q", code, stderr.String(), exitFail, want)
	}
}

// TestProbeTiedToTheSourceThatRefusesTheSignIn: a provider that refuses the
// sign-in is read as not known, never as a machine it cannot have described.
func TestProbeTiedToTheSourceThatRefusesTheSignIn(t *testing.T) {
	wrong := []string{"--thumbprint", strings.Repeat("00:", 19) + "00"}
	cases := []struct {
		name   string
		err    error
		reason result.Reason
		code   int
		data   string
		parts  []string
		log    string
	}{
		{"an answer", nil, probe.SourceUnread, exitUnreached, `{"port":22}`, []string{"the provider could not be read: " + string(result.ThumbprintMismatch)}, ""},
		{"no answer", dialError(syscall.ECONNREFUSED), probe.Refused, exitFail, `{"port":3389}`, nil,
			"vmcopy probe: whether the source is powered on is not known: " + string(result.ThumbprintMismatch)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := newVCenter(t)
			v.holdAddress("10.0.0.7")
			code, r, stderr := v.tiedProbe(&fakeNet{err: c.err}, v.vm, "10.0.0.7", wrong...)
			wantProbe(t, code, r, stderr, c.reason, c.code, c.data)
			wantError(t, r, c.reason, c.parts...)
			if c.log != "" && !strings.Contains(stderr, c.log) {
				t.Fatalf("stderr %q lacks %q", stderr, c.log)
			}
		})
	}
}

// TestProbeOverTheNetwork: without a fake the probe dials for real; a
// listener answers and a closed port refuses.
func TestProbeOverTheNetwork(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	code, r, stderr := probeRun(context.Background(), t, newApp(), "--address", "127.0.0.1", "--port", port)
	wantProbe(t, code, r, stderr, probe.Answered, exitOK, `{"port":`+port+`}`)
	_, closed, err := net.SplitHostPort(closedAddress(t))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(closed)
	if err != nil {
		t.Fatal(err)
	}
	code, r, stderr = probeRun(context.Background(), t, newApp(), "--address", "127.0.0.1", "--port", closed, "--wait", "1ns")
	wantProbe(t, code, r, stderr, probe.Refused, exitFail, `{"port":`+strconv.Itoa(n)+`}`)
}
