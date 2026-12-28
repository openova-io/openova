package proof

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestCallHome: any answer is a leak, a host that does not answer is OK, and
// the variables document adds the origin registry and the parent API.
func TestCallHome(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	_ = l.Close()
	f := newFake()
	f.vars["ORIGIN_REGISTRY_HOST"] = "https://" + dead + "/org"
	f.vars["ORIGIN_PARENT_API_URL"] = srv.URL
	p := f.prober(t)
	p.HTTP = callHomeClient(2 * time.Second)
	ev, err := p.CallHome(ctx, []string{"http://" + dead + "/healthz"})
	if err == nil || !strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), dead) {
		t.Errorf("err %v, want the leak of %s only", err, srv.URL)
	}
	want := "OK http://" + dead + "/healthz unreachable|OK https://" + dead + "/v2/ unreachable|LEAK " + srv.URL + " answered 404"
	if strings.Join(ev, "|") != want {
		t.Errorf("evidence %v, want %s", ev, want)
	}
	p.Cfg.VarsName = ""
	if ev, err := p.CallHome(ctx, []string{"http://" + dead + "/"}); err != nil || len(ev) != 1 {
		t.Errorf("without a variables document: %v %v", ev, err)
	}
	if _, err := p.CallHome(ctx, []string{"http://[::1"}); err == nil {
		t.Error("a host that is not a URL must fail")
	}
}

// TestCallHomeOriginScheme: the origin registry is dialled over
// ORIGIN_REGISTRY_SCHEME (default https); a plain-http origin that answers is
// a leak only when dialled over http, and another scheme fails.
func TestCallHomeOriginScheme(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	origin := strings.TrimPrefix(srv.URL, "http://")
	for _, c := range []struct{ scheme, want, err string }{
		{"", "OK https://" + origin + "/v2/ unreachable", ""},
		{"https", "OK https://" + origin + "/v2/ unreachable", ""},
		{"http", "LEAK http://" + origin + "/v2/ answered 404", "reachable under the hold: http://" + origin + "/v2/"},
		{"ftp", "", `ORIGIN_REGISTRY_SCHEME "ftp" is neither https nor http`},
	} {
		f := newFake()
		f.vars["ORIGIN_REGISTRY_HOST"], f.vars["ORIGIN_REGISTRY_SCHEME"] = origin, c.scheme
		p := f.prober(t)
		p.HTTP = callHomeClient(2 * time.Second)
		ev, err := p.CallHome(ctx, nil)
		if strings.Join(ev, "|") != c.want || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("scheme %q: evidence %v, err %v; want %q, %q", c.scheme, ev, err, c.want, c.err)
		}
	}
}

// TestHold: every region's hold is read back from its own apiserver and
// recorded with its start; the window is the longer of the duration and
// HANDOVER_HOLD_SECONDS; a region without the hold records nothing.
func TestHold(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	f.vars["HANDOVER_HOLD_SECONDS"] = "900"
	p := f.prober(t)
	ev, err := p.Hold(ctx, p.named("primary region-b"), 600)
	if err != nil || len(ev) != 3 || ev[2] != "900" {
		t.Fatalf("Hold: %v %v", ev, err)
	}
	for _, r := range []string{"primary", "region-b"} {
		if f.status[holdKey(r)+"policyReadBack"] != "r1:true" || f.status[holdKey(r)+"holdStart"] != "r1:1000000" {
			t.Errorf("region %s not recorded: %v", r, f.status)
		}
	}
	if ev, err := p.Hold(ctx, p.named("primary"), 1200); err != nil || ev[len(ev)-1] != "1200" {
		t.Errorf("window %v %v, want 1200", ev, err)
	}
	f.status = map[string]string{}
	f.noHold = map[string]bool{filepath.Join(p.Cfg.SecondaryDir, "region-b.yaml"): true}
	if _, err := p.Hold(ctx, p.named(""), 600); err == nil || !strings.Contains(err.Error(), "region region-b") {
		t.Errorf("err %v, want region-b named", err)
	}
	if len(f.status) != 0 {
		t.Errorf("a hold not read back recorded %v", f.status)
	}
}

// TestHoldTakesTheContractDefault (SOV-153): the first boot does not write
// HANDOVER_HOLD_SECONDS when it holds the default of contract C5, so an absent,
// empty or blank key is a window of 600 seconds, never the bare duration; a
// written value is used, and one that is not a number fails the phase.
func TestHoldTakesTheContractDefault(t *testing.T) {
	absent := "absent"
	for _, c := range []struct {
		name     string
		hold     string
		duration int
		want     string // the window, or in the error
		fails    bool
	}{
		{"absent, no duration", absent, 0, "600", false},
		{"empty", "", 0, "600", false},
		{"blank", " \t", 30, "600", false},
		{"absent, a longer duration", absent, 1200, "1200", false},
		{"a written value below the default", "30", 0, "30", false},
		{"a written value above the default", " 900 ", 600, "900", false},
		{"not a number", "10m", 600, `HANDOVER_HOLD_SECONDS of flux-system/sovereign-variables is "10m", not a number of seconds`, true},
		{"negative", "-5", 600, `"-5", not a number of seconds`, true},
	} {
		f := newFake()
		f.status = map[string]string{} // only what the hold records
		if c.hold != absent {
			f.vars["HANDOVER_HOLD_SECONDS"] = c.hold
		}
		p := f.prober(t)
		ev, err := p.Hold(context.Background(), p.named("primary"), c.duration)
		switch {
		case c.fails && (err == nil || !strings.Contains(err.Error(), c.want) || len(f.status) != 0):
			t.Errorf("%s: %v %v, status %v; want the error %q and nothing recorded", c.name, ev, err, f.status, c.want)
		case !c.fails && (err != nil || len(ev) == 0 || ev[len(ev)-1] != c.want):
			t.Errorf("%s: %v %v; want the window %s", c.name, ev, err, c.want)
		}
	}
}

// TestProbes: the probes run and are recorded; each region that still holds
// the deny-egress policy at the end records holdSeconds from its holdStart,
// one that lost it records policyReadBack false and fails the phase; a probe
// that did not pass is the gate's to judge, not a failure of the phase; the
// last evidence lets the origin login go only after four passes in a window of
// no regression, and the phase itself never drops it.
func TestProbes(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name        string
		newFailures int
		edit        func(f *fake, p *Prober)
		lost        string // the region that records no holdSeconds
		readBack    string // the policyReadBack the lost region records
		want        string // the last evidence, or in the error when lost is set
	}{
		{"no regression", 0, nil, "", "", MayGo},
		{"regression", 2, nil, "", "", "origin login kept: the window counted 2 new regression cycles"},
		{"not counted", -1, nil, "", "", "origin login kept: the window counted -1 new regression cycles"},
		{"a probe failed", 0, func(f *fake, _ *Prober) { f.certReady = false }, "", "", "origin login kept: not all four probes passed"},
		{"the hold lost in region-b", 0, func(f *fake, p *Prober) {
			f.noHold = map[string]bool{filepath.Join(p.Cfg.SecondaryDir, "region-b.yaml"): true}
		}, "region-b", "r1:false", "the hold ended before the probes did: region region-b: its apiserver holds no cutover-egress-block"},
		{"a holdStart of another attempt", 0, func(f *fake, _ *Prober) {
			f.status[holdKey("region-b")+"holdStart"] = "r0:" + strings.TrimPrefix(f.status[holdKey("region-b")+"holdStart"], "r1:")
		}, "region-b", "", "region region-b: no holdStart of run r1 on the status ConfigMap"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			p := f.prober(t)
			start := "r1:" + strconv.FormatInt(p.now().Unix(), 10)
			f.status[holdKey("primary")+"holdStart"], f.status[holdKey("region-b")+"holdStart"] = start, start
			f.clock = f.clock.Add(700 * time.Second)
			bKube := filepath.Join(p.Cfg.SecondaryDir, "region-b.yaml")
			f.secrets[""], f.secrets[bKube] = pullSecret("ghcr.io"), pullSecret("ghcr.io", "harbor.t1.example.invalid")
			if c.edit != nil {
				c.edit(f, p)
			}
			ev, err := p.Probes(ctx, p.named("primary region-b"), c.newFailures)
			switch {
			case c.lost == "" && err != nil:
				t.Fatalf("Probes: %v (%v)", err, ev)
			case c.lost != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("err %v, want it to hold %q", err, c.want)
			case c.lost == "" && ev[len(ev)-1] != c.want:
				t.Errorf("evidence %v, want it to end with %q", ev, c.want)
			}
			for _, k := range Keys {
				if !strings.HasPrefix(f.status[k], "r1:") {
					t.Errorf("%s not recorded by run r1: %q", k, f.status[k])
				}
			}
			for _, r := range []string{"primary", "region-b"} {
				if r == c.lost {
					if f.status[holdKey(r)+"policyReadBack"] != c.readBack || f.status[holdKey(r)+"holdSeconds"] != "" {
						t.Errorf("%s: policyReadBack %q, holdSeconds %q", r, f.status[holdKey(r)+"policyReadBack"], f.status[holdKey(r)+"holdSeconds"])
					}
					continue
				}
				v, ok := strings.CutPrefix(f.status[holdKey(r)+"holdSeconds"], "r1:")
				if s, _ := strconv.Atoi(v); !ok || s < 700 || s > 760 || (c.edit == nil && s != 700) {
					t.Errorf("%s holdSeconds %q", r, f.status[holdKey(r)+"holdSeconds"])
				}
			}
			if len(f.replaced) != 0 {
				t.Errorf("the probes phase dropped a login: %v", f.replaced)
			}
		})
	}
	f := newFake()
	f.secrets[""] = pullSecret("ghcr.io")
	p := f.prober(t)
	if _, err := p.Probes(ctx, p.named("primary"), 0); err == nil || !strings.Contains(err.Error(), "no holdStart") || len(f.replaced) != 0 {
		t.Errorf("err %v, replaced %v: a region without holdStart must fail and keep the login", err, f.replaced)
	}
}

// TestBegin: the first command of an attempt removes every record the proof
// owns, whichever attempt wrote it, keeps every other record and names the
// attempt; an absent status ConfigMap fails.
func TestBegin(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	mine := []string{RunRecord, Keys[0], Keys[3], FreshRecord, ResultRecord, LeftRecord,
		holdKey("primary") + "holdStart", holdKey("region-b") + "holdSeconds", holdKey("region-b") + "policyReadBack",
		holdKey("region-b") + "stayedOpen", holdKey("region-b") + "notProven", HoldRecord, NoProofRecord, holdKey("primary") + "hostNetwork"}
	for _, k := range mine {
		f.status[k] = "r0:x"
	}
	kept := []string{"custodyHolder", "step.egress-block-test.result", "step.egress-block-test.region.primary.name", "proofs"}
	for _, k := range kept {
		f.status[k] = "y"
	}
	p := f.prober(t)
	ev, err := p.Begin(ctx)
	if err != nil || len(ev) != 1 || ev[0] != "run r1 begins: 14 records of earlier attempts removed" {
		t.Fatalf("Begin: %v %v", ev, err)
	}
	if len(f.status) != len(kept)+1 || f.status[RunRecord] != "r1" {
		t.Errorf("status after Begin: %v", f.status)
	}
	for _, k := range kept {
		if f.status[k] != "y" {
			t.Errorf("%s was removed", k)
		}
	}
	f.status = nil
	if _, err := p.Begin(ctx); err == nil || !strings.Contains(err.Error(), "it does not exist") {
		t.Errorf("an absent status ConfigMap: %v", err)
	}
}

// TestDropLogin: the attempt's success is recorded only after the origin
// login left every region; a drop that fails records nothing.
func TestDropLogin(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	p := f.prober(t)
	bKube := filepath.Join(p.Cfg.SecondaryDir, "region-b.yaml")
	f.secrets[""], f.secrets[bKube] = pullSecret("ghcr.io"), pullSecret("ghcr.io", "harbor.t1.example.invalid")
	ev, err := p.DropLogin(ctx)
	if err != nil || ev[len(ev)-1] != "run r1: "+ResultRecord+"=success" || f.status[ResultRecord] != "r1:success" || len(f.replaced) != 2 {
		t.Fatalf("DropLogin: %v %v; status %v, replaced %d", ev, err, f.status, len(f.replaced))
	}
	f = newFake()
	f.vars = nil
	p = f.prober(t)
	if _, err := p.DropLogin(ctx); err == nil || f.status[ResultRecord] != "" {
		t.Errorf("a drop that failed: err %v, %s %q", err, ResultRecord, f.status[ResultRecord])
	}
}

// TestBeginAndDropUsage: a command that lacks what it needs is its usage.
func TestBeginAndDropUsage(t *testing.T) {
	t.Setenv("CUTOVER_NAMESPACE", "catalyst")
	t.Setenv("STATUS_CONFIGMAP", "cutover-status")
	for _, args := range [][]string{{}, {"--run", "Bad Run"}, {"--run", "r1", "extra"}, {"--nope"}} {
		if _, err := BeginMain(context.Background(), args, &strings.Builder{}); err == nil || err.Error() != beginUsage {
			t.Errorf("independence-begin %v: err %v", args, err)
		}
	}
	for _, args := range [][]string{{"--run", "r1"}, {"--variables-name", "v"}, {"--run", "Bad Run", "--variables-name", "v"}, {"--run", "r1", "--variables-name", "v", "extra"}} {
		if _, err := DropMain(context.Background(), args, &strings.Builder{}); err == nil || err.Error() != dropUsage {
			t.Errorf("origin-login-drop %v: err %v", args, err)
		}
	}
	t.Setenv("STATUS_CONFIGMAP", "")
	if _, err := BeginMain(context.Background(), []string{"--run", "r1"}, &strings.Builder{}); err == nil || err.Error() != beginUsage {
		t.Errorf("independence-begin without a status ConfigMap: %v", err)
	}
	if _, err := DropMain(context.Background(), []string{"--run", "r1", "--variables-name", "v"}, &strings.Builder{}); err == nil || err.Error() != dropUsage {
		t.Errorf("origin-login-drop without a status ConfigMap: %v", err)
	}
}

// TestMainUsage: a phase that lacks what it needs is the usage, never a run.
func TestMainUsage(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	t.Setenv("CUTOVER_NAMESPACE", "catalyst")
	t.Setenv("STATUS_CONFIGMAP", "cutover-status")
	for _, args := range [][]string{
		{"--phase", "nope"},
		{"--phase", "hold"},
		{"--phase", "probes", "--variables-name", "v"},
		{"--phase", "call-home", "--call-home-timeout", "0"},
		{"--phase", "hold", "--variables-name", "v", "--duration", "-1"},
		{"--run", "Bad Run", "--phase", "call-home"},
		{"--phase", "call-home", "extra"},
	} {
		if _, err := Main(context.Background(), args, &strings.Builder{}); err == nil || err.Error() != usage {
			t.Errorf("%v: err %v, want the usage", args, err)
		}
	}
	if ev, err := Main(context.Background(), []string{"--phase", "call-home"}, &strings.Builder{}); err != nil || len(ev) != 0 {
		t.Errorf("call-home with no hosts: %v %v", ev, err)
	}
}

// stepTemplate is the chart template of the step egress-block-test.
const stepTemplate = "../../../../../platform/self-sovereign-cutover/chart/templates/08-egress-block-test-job.yaml"

// TestTheOriginLoginDropsLast: the step drops the origin login once, after
// every sub-step that can still fail (pull_credential_remove and the last
// reboot_hold_release), and nothing follows the drop but its own failure.
func TestTheOriginLoginDropsLast(t *testing.T) {
	raw, err := os.ReadFile(stepTemplate)
	if err != nil {
		t.Fatal(err)
	}
	job := string(raw)
	const call = "/ops/sovereign-ops origin-login-drop"
	drop := strings.Index(job, call)
	if drop < 0 || strings.Count(job, call) != 1 {
		t.Fatalf("the step calls %q %d times, want once", call, strings.Count(job, call))
	}
	for _, sub := range []string{"\n            pull_credential_remove\n", "\n            reboot_hold_release\n"} {
		if at := strings.LastIndex(job, sub); at < 0 || at > drop {
			t.Errorf("the sub-step %q runs at %d, after the drop at %d", strings.TrimSpace(sub), at, drop)
		}
	}
	end := strings.Index(job[drop:], "\n        resources:")
	if end < 0 {
		t.Fatal("the step script has no end after the drop")
	}
	for _, line := range strings.Split(job[drop:drop+end], "\n")[1:] {
		switch l := strings.TrimSpace(line); {
		case l == "fi", strings.HasPrefix(l, `|| step_fail "SOV-270: the origin registry login`):
		default:
			t.Errorf("after the drop the step runs %q", l)
		}
	}
}
