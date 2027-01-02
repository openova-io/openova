package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestMain doubles as the program TestExecRunner runs: PACK_RESTART_HELPER
// names what it does.
func TestMain(m *testing.M) {
	switch os.Getenv("PACK_RESTART_HELPER") {
	case "print":
		fmt.Print("said " + os.Getenv("PACK_RESTART_WORD"))
		fmt.Fprint(os.Stderr, " and warned")
		os.Exit(0)
	case "fail":
		fmt.Print("half")
		fmt.Fprint(os.Stderr, "it broke")
		os.Exit(3)
	case "hang":
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// clock is the injected clock: sleep moves it on and keeps what was slept.
type clock struct {
	t     time.Time
	slept []time.Duration
}

func (c *clock) now() time.Time { return c.t }

func (c *clock) sleep(d time.Duration) {
	c.slept = append(c.slept, d)
	c.t = c.t.Add(d)
}

type fakeProc struct{ done, stopped bool }

func (p *fakeProc) ended() bool { return p.done }

func (p *fakeProc) stop() { p.done, p.stopped = true, true }

// fake is the runner of the tests: it logs every call as one line and
// answers it by reply.
type fake struct {
	log      []string
	reply    func(line string, c command) (string, error)
	procs    []*fakeProc
	startErr error
}

func (f *fake) run(_ context.Context, c command) ([]byte, error) {
	line := c.name + " " + strings.Join(c.args, " ")
	f.log = append(f.log, line)
	var out string
	var err error
	if f.reply != nil {
		out, err = f.reply(line, c)
	}
	if c.out != nil {
		_, _ = io.WriteString(c.out, out)
		return nil, err
	}
	return []byte(out), err
}

func (f *fake) start(c command) (process, error) {
	f.log = append(f.log, "start "+c.name+" "+strings.Join(c.args, " "))
	if f.startErr != nil {
		return nil, f.startErr
	}
	p := &fakeProc{}
	f.procs = append(f.procs, p)
	return p, nil
}

const gatesJSON = `{"version":1,"checks":[{"id":"CMP-G01"},{"id":"FND-G01"},{"id":"CMP-G02"},{"id":"CMP-G03"},{"id":"CMP-G04"},{"id":"CMP-G01","again":true}]}`

const suiteGreen = "  CMP-G01 PASS one\n  CMP-G02 PASS two\n  CMP-G03 PASS three\n  CMP-G04 PASS four\n"

// The pods of region a: web stays on a-cp1; the DaemonSet pod ds on the
// restarted worker a-w1 turns Ready again 50 seconds after t0, when the
// machine is back.
var (
	web   = podSpec{ns: "n", name: "web", uid: "u1", node: "a-cp1", kind: "StatefulSet", owner: "web"}
	dsOld = podSpec{ns: "n", name: "ds", uid: "u2", node: "a-w1", kind: "DaemonSet", owner: "ds", since: stamp(t0.Add(-time.Hour))}
	dsNew = podSpec{ns: "n", name: "ds", uid: "u2", node: "a-w1", kind: "DaemonSet", owner: "ds", since: stamp(t0.Add(50 * time.Second)), restarts: 1}
)

// pack is a pack of two regions on the fake runner: the drain takes 30
// seconds of the clock and the docker restart 20.
type pack struct {
	t          *testing.T
	dir        string
	cfg        config
	clk        *clock
	f          *fake
	tl         *tool
	out        bytes.Buffer
	pods       []string // the answers to the reads of the pods, in turn; the last repeats
	podsCalls  int
	podsFailAt int // the read of the pods that fails, from 1
	fail       map[string]error
	nodeDown   bool
	suiteOut   string
	suiteErr   error
	suiteEnv   []string
	readyErr   error
}

func newPack(t *testing.T) *pack {
	t.Helper()
	p := &pack{t: t, dir: t.TempDir(), clk: &clock{t: t0}, suiteOut: suiteGreen,
		pods: []string{listOf(web, dsOld), listOf(web, dsNew)}}
	p.write("pack.tfvars.json", `{"sovereign_fqdn":"t1.omani.works","deployment_id":"1234567890ab",
	"regions":[{"code":"a","worker_count":1},{"code":"b","worker_count":0}]}`, 0o600)
	p.write("gates.json", gatesJSON, 0o600)
	p.write("suite", "#!/bin/sh\n", 0o700)
	p.write("session", "tok\n", 0o600)
	p.cfg = config{dir: p.dir, gates: p.at("gates.json"), regionA: "a", regionB: "b", suite: p.at("suite"),
		session: p.at("session"), console: "http://127.0.0.1:18080", deployment: "dep-1"}
	p.f = &fake{reply: p.reply}
	p.tl = &tool{r: p.f, now: p.clk.now, sleep: p.clk.sleep, out: &p.out, lim: defaultLimits,
		ready: func(_ context.Context, u string) error {
			p.f.log = append(p.f.log, "readyz "+u)
			return p.readyErr
		}}
	return p
}

func (p *pack) at(name string) string { return filepath.Join(p.dir, name) }

// write replaces the file name, so that mode applies.
func (p *pack) write(name, text string, mode os.FileMode) {
	_ = os.Remove(p.at(name))
	if err := os.WriteFile(p.at(name), []byte(text), mode); err != nil {
		p.t.Fatal(err)
	}
}

func (p *pack) read(name string) string {
	b, err := os.ReadFile(p.at(name))
	if err != nil {
		p.t.Fatal(err)
	}
	return string(b)
}

func (p *pack) run() error { return p.tl.restart(context.Background(), p.cfg) }

// count returns how many calls contain s.
func (p *pack) count(s string) int {
	n := 0
	for _, l := range p.f.log {
		if strings.Contains(l, s) {
			n++
		}
	}
	return n
}

func (p *pack) reply(line string, c command) (string, error) {
	for k, err := range p.fail {
		if strings.Contains(line, k) {
			return "", err
		}
	}
	switch {
	case strings.Contains(line, " drain "):
		p.clk.t = p.clk.t.Add(30 * time.Second)
		return "node/a-w1 drained\n", nil
	case strings.HasPrefix(line, "docker restart "):
		p.clk.t = p.clk.t.Add(20 * time.Second)
		return "", nil
	case strings.Contains(line, " get pods "):
		p.podsCalls++
		if p.podsCalls == p.podsFailAt {
			return "", errors.New("boom")
		}
		return p.pods[min(p.podsCalls, len(p.pods))-1], nil
	case strings.Contains(line, " get node "):
		if p.nodeDown {
			return `{"status":{"conditions":[{"type":"Ready","status":"Unknown"}]}}`, nil
		}
		return strings.Replace(nodeOK, "%s", stamp(p.clk.t), 1), nil
	case strings.Contains(line, " get "+hrResource+" "):
		return hrList(hrReady), nil
	case strings.Contains(line, " get namespaces "):
		return `{"items":[]}`, nil
	case strings.HasPrefix(line, p.cfg.suite+" "):
		p.suiteEnv = c.env
		return p.suiteOut, p.suiteErr
	}
	return "", nil
}

// in puts the pack's folder for every @.
func (p *pack) in(lines ...string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.ReplaceAll(l, "@", p.dir)
	}
	return out
}

const suiteLine = "@/suite run --env local-pack --run-in local --journeys  --manifest @/restart-gates.json --repo-root @" +
	" --console http://127.0.0.1:18080 --deployment dep-1 --kubeconfig-a @/a.kubeconfig --kubeconfig-b @/b.kubeconfig"

func TestRunUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"up"}, {"restart"}, {"restart", "--dir", "d", "extra"}, {"restart", "--dir", "d", "--bogus"}} {
		f := &fake{}
		var stderr bytes.Buffer
		if code := run(args, &stderr, &tool{r: f}); code != exitUsage || !strings.Contains(stderr.String(), usage) || len(f.log) != 0 {
			t.Errorf("%q: exit %d, calls %q, stderr %q", args, code, f.log, stderr.String())
		}
	}
}

func TestRunWiring(t *testing.T) {
	var b bytes.Buffer
	tl := newTool(&b)
	if _, ok := tl.r.(execRunner); !ok || tl.out != io.Writer(&b) || tl.lim != defaultLimits {
		t.Fatalf("newTool: %+v", tl)
	}
	for name, pair := range map[string][2]any{"now": {tl.now, time.Now}, "sleep": {tl.sleep, time.Sleep}, "ready": {tl.ready, readyz}} {
		if reflect.ValueOf(pair[0]).Pointer() != reflect.ValueOf(pair[1]).Pointer() {
			t.Errorf("newTool does not take %s", name)
		}
	}
	p := newPack(t)
	var stderr bytes.Buffer
	args := []string{"restart", "--dir", p.dir, "--gates", p.cfg.gates, "--region-a", "a", "--region-b", "b", "--suite", p.cfg.suite,
		"--session-file", p.cfg.session, "--console", p.cfg.console, "--deployment", "dep-1"}
	if code := run(args, &stderr, p.tl); code != exitPass || stderr.Len() != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if last := p.f.log[len(p.f.log)-1]; last != p.in(suiteLine)[0] {
		t.Fatalf("the flags do not reach the suite: %s", last)
	}
	q := newPack(t)
	stderr.Reset()
	code := run([]string{"restart", "--dir", q.dir}, &stderr, q.tl)
	if want := "pack-restart: restart needs the manifest the suite step exported: restart <gates.json>\n"; code != exitFail || stderr.String() != want {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

func TestRefusals(t *testing.T) {
	manifest := "restart needs the manifest the suite step exported: restart <gates.json>"
	for _, tc := range []struct {
		name string
		set  func(p *pack)
		want string
	}{
		{"no manifest", func(p *pack) { p.cfg.gates = "" }, manifest},
		{"an empty manifest", func(p *pack) { p.write("gates.json", "", 0o600) }, manifest},
		{"no region B", func(p *pack) { p.cfg.regionB = "" }, "restart needs the two regions of up --regions 2"},
		{"no region A", func(p *pack) { p.cfg.regionA = "" }, "restart needs the two regions of up --regions 2"},
		{"no suite", func(p *pack) { p.cfg.suite = p.at("none") }, "no @/none: run up first"},
		{"a suite that does not run", func(p *pack) { p.write("suite", "", 0o600) }, "no @/suite: run up first"},
		{"no session", func(p *pack) { p.cfg.session = p.at("none") }, `no session in "@/none": run up first`},
		{"an empty session", func(p *pack) { p.write("session", " \n", 0o600) }, `no session in "@/session": run up first`},
		{"a console without a port", func(p *pack) { p.cfg.console = "http://127.0.0.1" }, `the console "http://127.0.0.1" names no port to forward`},
		{"a console that is no URL", func(p *pack) { p.cfg.console = ":" }, `the console ":" names no port to forward`},
		{"no deployment", func(p *pack) { p.cfg.deployment = "" }, "restart needs the deployment id"},
		{"no pack.tfvars.json", func(p *pack) { _ = os.Remove(p.at("pack.tfvars.json")) }, "cannot read @/pack.tfvars.json: run up first"},
		{"a region without a worker", func(p *pack) { p.cfg.regionA, p.cfg.regionB = "b", "a" }, "region b has no worker to restart"},
		{"a manifest without CMP-G04", func(p *pack) {
			p.write("gates.json", `{"checks":[{"id":"CMP-G01"},{"id":"CMP-G02"},{"id":"CMP-G03"},{"id":"CMP-G03"}]}`, 0o600)
		}, "the manifest @/gates.json lacks one of CMP-G01 CMP-G02 CMP-G03 CMP-G04"},
		{"a manifest that is not JSON", func(p *pack) { p.write("gates.json", "{", 0o600) },
			"cannot read the manifest @/gates.json: unexpected end of JSON input"},
	} {
		p := newPack(t)
		tc.set(p)
		err := p.run()
		if err == nil || err.Error() != p.in(tc.want)[0] || len(p.f.log) != 0 {
			t.Errorf("%s: %v, calls %q", tc.name, err, p.f.log)
		}
	}
}

func TestChooseWorker(t *testing.T) {
	d := t.TempDir()
	path := filepath.Join(d, "pack.tfvars.json")
	for _, tc := range []struct{ text, region, machine, node, err string }{
		{`{"sovereign_fqdn":"t1.omani.works","deployment_id":"1234567890ab","regions":[{"code":"a","worker_count":2}]}`, "a",
			"catalyst-t1-omani-works-12345678-a-w1", "a-w1", ""},
		{`{"sovereign_fqdn":"t1.omani.works","deployment_id":"abc","regions":[{"code":"a","worker_count":1}]}`, "a",
			"catalyst-t1-omani-works-abc-a-w1", "a-w1", ""},
		{`{"sovereign_fqdn":"t1.omani.works","deployment_id":"abc","regions":[{"code":"a","worker_count":1}]}`, "b",
			"", "", "region b has no worker to restart"},
		{`{"deployment_id":"abc","regions":[{"code":"a","worker_count":1}]}`, "a", "", "", "cannot read " + path + ": run up first"},
		{`{"sovereign_fqdn":"t1.omani.works","regions":[{"code":"a","worker_count":1}]}`, "a", "", "", "cannot read " + path + ": run up first"},
		{`[`, "a", "", "", "cannot read " + path + ": run up first"},
	} {
		if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
			t.Fatal(err)
		}
		machine, node, err := chooseWorker(path, tc.region)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if machine != tc.machine || node != tc.node || got != tc.err {
			t.Errorf("%s in %s: %q %q %q", tc.region, tc.text, machine, node, got)
		}
	}
}

func TestKeepChecks(t *testing.T) {
	d := t.TempDir()
	in, out := filepath.Join(d, "in.json"), filepath.Join(d, "out.json")
	if err := os.WriteFile(in, []byte(gatesJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := keepChecks(in, out, restartChecks); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Clean(out))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Version int `json:"version"`
		Checks  []struct {
			ID    string `json:"id"`
			Again bool   `json:"again"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(b, &m); err != nil || !bytes.HasSuffix(b, []byte("}\n")) || m.Version != 1 {
		t.Fatalf("%v: %s", err, b)
	}
	var ids []string
	for _, c := range m.Checks {
		if c.Again {
			t.Fatal("a check is kept twice")
		}
		ids = append(ids, c.ID)
	}
	if !reflect.DeepEqual(ids, restartChecks) {
		t.Fatalf("kept %q", ids)
	}
	if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	if err := os.WriteFile(in, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := keepChecks(in, out, restartChecks); err == nil || !strings.HasPrefix(err.Error(), "cannot read the manifest ") {
		t.Fatalf("a manifest without checks: %v", err)
	}
}

func TestRestartOrder(t *testing.T) {
	p := newPack(t)
	if err := p.run(); err != nil {
		t.Fatal(err)
	}
	kc := "kubectl --kubeconfig @/a.kubeconfig "
	ns, pods := kc+"get namespaces -o json -A -l openova.io/organization", kc+"get pods -o json -A"
	want := p.in(ns, pods,
		kc+"drain a-w1 --ignore-daemonsets --delete-emptydir-data --force --timeout=300s",
		"docker restart --time 60 catalyst-t1-omani-works-12345678-a-w1",
		kc+"uncordon a-w1",
		kc+"get node a-w1 -o json", kc+"get helmreleases.helm.toolkit.fluxcd.io -o json -A", ns, pods,
		ns, pods,
		ns, pods,
		kc+"-n catalyst-system rollout restart deployment/catalyst-api",
		kc+"-n catalyst-system rollout status deployment/catalyst-api --timeout=300s",
		"start "+kc+"-n catalyst-system port-forward --address 127.0.0.1 svc/catalyst-api 18080:8080",
		"readyz http://127.0.0.1:18080/readyz",
		suiteLine)
	if !reflect.DeepEqual(p.f.log, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(p.f.log, "\n"), strings.Join(want, "\n"))
	}
	// The restart is the clock at the docker restart, after the 30 seconds of
	// the drain: the region is back 20 seconds after it.
	node := "back after 20s: node a-w1 reported Ready, every HelmRelease is Ready, 2 owners run their ready pods again\n" +
		"restarted node a-w1: 2 pods before, 2 after; a container in CrashLoopBackOff, or above 3 restarts and restarted in the last 180s, is bad\nRESULT PASS\n"
	if got := p.read("restart-node.txt"); got != node {
		t.Fatalf("restart-node.txt:\n%s", got)
	}
	if !reflect.DeepEqual(p.clk.slept, []time.Duration{180 * time.Second}) {
		t.Fatalf("slept %v", p.clk.slept)
	}
	if p.read("restart-drain.txt") != "node/a-w1 drained\n" || p.read("restart-api.txt") != suiteGreen {
		t.Fatal("the output of the drain or of the suite is not kept")
	}
	for _, f := range []string{"restart-before.json", "restart-back.json", "restart-after.json"} {
		var s snapshot
		if err := json.Unmarshal([]byte(p.read(f)), &s); err != nil || len(s.Pods) != 2 {
			t.Fatalf("%s: %v %+v", f, err, s)
		}
	}
	if !strings.Contains(p.read("restart-gates.json"), `"CMP-G04"`) || strings.Contains(p.read("restart-gates.json"), "FND-G01") {
		t.Fatal("restart-gates.json does not hold the four checks only")
	}
	_ = p.read("console-forward.log")
	if !reflect.DeepEqual(p.suiteEnv, []string{"CATALYST_SESSION=tok"}) || !p.f.procs[0].stopped {
		t.Fatalf("env %q, forward stopped %v", p.suiteEnv, p.f.procs[0].stopped)
	}
	if !strings.HasSuffix(p.out.String(), suiteGreen+"\nrestart: a-w1 and catalyst-api came back; CMP-G01 CMP-G02 CMP-G03 CMP-G04 pass again\n") {
		t.Fatalf("out:\n%s", p.out.String())
	}
}

// A pod the drain moved restarted while its store was away and has run since
// the region was back: the restart broke nothing.
func TestRestartPassesOverRestartsThatEnded(t *testing.T) {
	p := newPack(t)
	moved := listOf(set(web, func(s *podSpec) { s.uid, s.restarts = "u9", 6 }), dsNew)
	p.pods = []string{listOf(web, dsOld), moved}
	if err := p.run(); err != nil {
		t.Fatal(err)
	}
}

func TestRestartFailures(t *testing.T) {
	fail := func(k string) func(p *pack) {
		return func(p *pack) { p.fail = map[string]error{k: errors.New("no")} }
	}
	for _, tc := range []struct {
		name   string
		set    func(p *pack)
		want   string
		absent string         // no call after the failure holds this
		counts map[string]int // calls that hold the key, and how many
		out    string         // a line of the output
		node   string         // restart-node.txt
	}{
		{name: "before unreadable", set: func(p *pack) { p.podsFailAt = 1 }, want: "no snapshot of region a: boom", absent: " drain "},
		{name: "nothing before", set: func(p *pack) { p.pods = []string{`{"items":[]}`} },
			want: "no snapshot of region a: no pod was found in the platform namespaces: nothing was measured", absent: " drain "},
		{name: "drain", set: fail(" drain "), want: "node a-w1 did not drain within 300s: no", absent: "docker"},
		{name: "docker", set: fail("docker restart"), want: "machine catalyst-t1-omani-works-12345678-a-w1 did not restart: no", absent: " uncordon "},
		{name: "uncordon", set: fail(" uncordon "), want: "node a-w1 cannot be made schedulable: no", absent: " get node "},
		{name: "not back", set: func(p *pack) { p.nodeDown = true }, want: "region a did not come back within 600s of the restart of a-w1",
			absent: " rollout ", counts: map[string]int{" get node ": 121}, node: "not back after 600s:\n  node a-w1 is not Ready\nRESULT FAIL\n"},
		{name: "back unreadable", set: func(p *pack) { p.podsFailAt = 3 }, want: "no snapshot of region a when it was back: boom", absent: " rollout "},
		{name: "after unreadable", set: func(p *pack) { p.podsFailAt = 4 }, want: "no snapshot of region a after the restart: boom", absent: " rollout "},
		{name: "a crash after", set: func(p *pack) {
			p.pods = []string{listOf(web, dsOld), listOf(web, dsNew), listOf(web, dsNew), listOf(set(web, func(s *podSpec) { s.crash = true }), dsNew)}
		}, want: "the pods of region a crash, restart or are fewer after the restart of a-w1", absent: " rollout ",
			out: "FAIL n/StatefulSet/web/main: 1 bad pods after the restart, 0 before: n/web on a-cp1, 0 restarts, CrashLoopBackOff"},
		{name: "still restarting", set: func(p *pack) {
			moved := set(web, func(s *podSpec) { s.uid, s.restarts = "u9", 6 })
			p.pods = []string{listOf(web, dsOld), listOf(moved, dsNew), listOf(moved, dsNew), listOf(set(moved, func(s *podSpec) { s.restarts = 7 }), dsNew)}
		}, want: "the pods of region a crash, restart or are fewer after the restart of a-w1", absent: " rollout ",
			out: "FAIL n/StatefulSet/web/main: 1 bad pods after the restart, 0 before: n/web on a-cp1, 7 restarts"},
		{name: "fewer after", set: func(p *pack) {
			p.pods = []string{listOf(web, dsOld), listOf(web, dsNew), listOf(web, dsNew), listOf(dsNew)}
		},
			want: "the pods of region a crash, restart or are fewer after the restart of a-w1", absent: " rollout ",
			out: "FAIL n/StatefulSet/web runs 0 of 1 ready pods after the restart"},
		{name: "rollout restart", set: fail(" rollout restart "), want: "catalyst-api cannot be restarted: no", absent: " rollout status "},
		{name: "rollout status", set: fail(" rollout status "), want: "catalyst-api did not roll out within 300s: no", absent: "port-forward"},
		{name: "no port forward", set: func(p *pack) { p.f.startErr = errors.New("busy") },
			want: "the console does not answer /readyz after the restart of catalyst-api: busy", absent: "readyz ", counts: map[string]int{"start kubectl": 25}},
		{name: "no /readyz", set: func(p *pack) { p.readyErr = errors.New("503") },
			want: "the console does not answer /readyz after the restart of catalyst-api: 503", absent: " --env local-pack ",
			counts: map[string]int{"readyz ": 25, "start kubectl": 1}},
		{name: "the checks do not pass", set: func(p *pack) { p.suiteOut = strings.Replace(suiteGreen, "CMP-G04 PASS", "CMP-G04 FAIL", 1) },
			want:   "the checks CMP-G01 CMP-G02 CMP-G03 CMP-G04 did not pass within 300s of the restart of catalyst-api",
			counts: map[string]int{" --env local-pack ": 21}, out: "restart: the checks do not pass yet: a check has no PASS line"},
		{name: "the suite fails", set: func(p *pack) { p.suiteErr = errors.New("exit status 1") },
			want:   "the checks CMP-G01 CMP-G02 CMP-G03 CMP-G04 did not pass within 300s of the restart of catalyst-api",
			counts: map[string]int{" --env local-pack ": 21}, out: "restart: the checks do not pass yet: exit status 1"},
	} {
		p := newPack(t)
		tc.set(p)
		err := p.run()
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if tc.absent != "" && p.count(tc.absent) != 0 {
			t.Errorf("%s: called %q after the failure", tc.name, tc.absent)
		}
		for k, n := range tc.counts {
			if got := p.count(k); got != n {
				t.Errorf("%s: %d calls of %q, want %d", tc.name, got, k, n)
			}
		}
		if !strings.Contains(p.out.String(), tc.out) {
			t.Errorf("%s: no %q in\n%s", tc.name, tc.out, p.out.String())
		}
		if tc.node != "" && p.read("restart-node.txt") != tc.node {
			t.Errorf("%s: restart-node.txt:\n%s", tc.name, p.read("restart-node.txt"))
		}
		for _, proc := range p.f.procs {
			if !proc.done {
				t.Errorf("%s: the port forward is left running", tc.name)
			}
		}
	}
}

func set(p podSpec, f func(*podSpec)) podSpec { f(&p); return p }

func TestUntil(t *testing.T) {
	for _, tc := range []struct {
		limit, every time.Duration
		passAt       int // the try that passes, 0 for none
		tries        int
		err          string
	}{
		{300 * time.Second, 15 * time.Second, 0, 21, "try 21"},
		{600 * time.Second, 5 * time.Second, 0, 121, "try 121"},
		{300 * time.Second, 15 * time.Second, 3, 3, ""},
		{0, 15 * time.Second, 0, 1, "try 1"},
	} {
		clk := &clock{t: t0}
		tl := &tool{now: clk.now, sleep: clk.sleep}
		tries := 0
		err := tl.until(tc.limit, tc.every, func() error {
			if tries++; tries == tc.passAt {
				return nil
			}
			return fmt.Errorf("try %d", tries)
		})
		got := ""
		if err != nil {
			got = err.Error()
		}
		if tries != tc.tries || got != tc.err || len(clk.slept) != tries-1 {
			t.Errorf("%v every %v: %d tries, %q, slept %v", tc.limit, tc.every, tries, got, clk.slept)
		}
		for _, d := range clk.slept {
			if d != tc.every {
				t.Errorf("slept %v, not %v", d, tc.every)
			}
		}
	}
}

func TestPassed(t *testing.T) {
	for _, tc := range []struct {
		out  string
		pass bool
	}{
		{suiteGreen, true},
		{"run\n" + suiteGreen + "summary\n", true},
		{strings.Replace(suiteGreen, "CMP-G02 PASS", "CMP-G02 FAIL", 1), false},
		{strings.Replace(suiteGreen, "  CMP-G03", "CMP-G03", 1), false},
		{strings.Replace(suiteGreen, "\n  CMP-G03", " x  CMP-G03", 1), false},
		{strings.Replace(suiteGreen, "CMP-G04 PASS", "CMP-G044 PASS", 1), false},
		{"", false},
	} {
		if got := passed([]byte(tc.out), restartChecks); got != tc.pass {
			t.Errorf("%q: %v", tc.out, got)
		}
	}
}

func TestForward(t *testing.T) {
	f := &fake{}
	fw := &forward{r: f, c: command{name: "kubectl", args: []string{"port-forward"}}}
	fw.stop()
	first, second := fw.up(), fw.up()
	if first != nil || second != nil || len(f.procs) != 1 {
		t.Fatalf("a running forward is started again: %q", f.log)
	}
	f.procs[0].done = true
	if fw.up() != nil || len(f.procs) != 2 {
		t.Fatalf("an ended forward is not started again: %q", f.log)
	}
	fw.stop()
	if !f.procs[1].stopped || f.procs[0].stopped {
		t.Fatal("stop does not stop the running forward")
	}
	f.startErr = errors.New("busy")
	if err := fw.up(); err == nil || err.Error() != "busy" {
		t.Fatalf("up: %v", err)
	}
	if want := []string{"start kubectl port-forward", "start kubectl port-forward", "start kubectl port-forward"}; !reflect.DeepEqual(f.log, want) {
		t.Fatalf("calls %q", f.log)
	}
}

func TestReadyz(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	ctx := context.Background()
	if err := readyz(ctx, srv.URL+"/readyz"); err != nil {
		t.Fatal(err)
	}
	if err := readyz(ctx, srv.URL+"/x"); err == nil || err.Error() != srv.URL+"/x answers 503 Service Unavailable" {
		t.Fatalf("503: %v", err)
	}
	srv.Close()
	if readyz(ctx, srv.URL+"/readyz") == nil || readyz(ctx, ":") == nil {
		t.Fatal("a closed server or no URL answers")
	}
}

func TestExecRunner(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := func(mode string, env ...string) command {
		return command{name: self, args: []string{"-test.run=^$"}, env: append([]string{"PACK_RESTART_HELPER=" + mode}, env...)}
	}
	ctx := context.Background()
	out, err := execRunner{}.run(ctx, helper("print", "PACK_RESTART_WORD=hi"))
	if err != nil || string(out) != "said hi" {
		t.Fatalf("%q %v", out, err)
	}
	var b bytes.Buffer
	c := helper("print", "PACK_RESTART_WORD=hi")
	c.out = &b
	if out, err := (execRunner{}).run(ctx, c); err != nil || len(out) != 0 || b.String() != "said hi and warned" {
		t.Fatalf("%q %q %v", out, b.String(), err)
	}
	out, err = execRunner{}.run(ctx, helper("fail"))
	if err == nil || string(out) != "half" || !strings.HasSuffix(err.Error(), ": exit status 3 it broke") {
		t.Fatalf("%q %v", out, err)
	}
	p, err := execRunner{}.start(helper("print"))
	if err != nil {
		t.Fatal(err)
	}
	p.stop()
	if !p.ended() {
		t.Fatal("a stopped process has not ended")
	}
	p, err = execRunner{}.start(helper("hang"))
	if err != nil {
		t.Fatal(err)
	}
	if p.ended() {
		t.Fatal("a hanging process has ended")
	}
	p.stop()
	if !p.ended() {
		t.Fatal("stop does not end a hanging process")
	}
	if _, err := (execRunner{}).start(command{name: filepath.Join(t.TempDir(), "none")}); err == nil {
		t.Fatal("a program that does not exist starts")
	}
}

func TestDefaultLimits(t *testing.T) {
	l := defaultLimits
	if sum := l.drain + l.node + l.settle + l.rollout + l.console + l.checks; sum != 30*time.Minute {
		t.Fatalf("the limits add up to %v, not the 30 minutes the step leaves them", sum)
	}
	if l.every != 5*time.Second || l.checksEvery != 15*time.Second {
		t.Fatalf("intervals %v %v", l.every, l.checksEvery)
	}
	if want := []string{"CMP-G01", "CMP-G02", "CMP-G03", "CMP-G04"}; !reflect.DeepEqual(restartChecks, want) {
		t.Fatalf("restartChecks %q", restartChecks)
	}
}
