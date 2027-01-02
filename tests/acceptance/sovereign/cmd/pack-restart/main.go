// Command pack-restart restarts one worker of the conformance pack and judges
// what comes back (FND-136). scripts/local-pack.sh restart builds it and runs,
// after the suite step:
//
//	pack-restart restart --dir <pack folder> --gates <manifest> --region-a <code> --region-b <code>
//	    --suite <suite binary> --session-file <file> --console <url> --deployment <id>
//
// It refuses before any change when the manifest, region B, the suite binary,
// the session, the console's port, the deployment or a worker of region A is
// missing, or when the manifest lacks one of the checks CMP-G01 to CMP-G04.
// Then, in this order, it:
//
//  1. writes the pods of the platform namespaces of region A to restart-before.json;
//  2. drains the first worker of region A (<region-a>-w1), within 300 s;
//  3. restarts its machine (docker restart) and makes the node schedulable;
//  4. waits, within 600 s, until the region is back (see back below);
//  5. writes the pods to restart-back.json, waits 180 s, writes them to
//     restart-after.json and judges them (see judge);
//  6. restarts catalyst-api and waits for its rollout, within 300 s;
//  7. forwards the console's port to catalyst-api and waits for /readyz, within 120 s;
//  8. runs the suite on the four checks every 15 s until each prints PASS, within 300 s.
//
// The limits add up to 30 minutes. Every external program (kubectl, docker,
// the suite) is called through a runner, and every wait reads an injected clock.
//
// Back: the node is Ready by a heartbeat sent at or after the restart and is
// not cordoned; every HelmRelease that is not suspended is Ready and not
// stalled (the first rule of check FND-G04); every owner runs at least as many
// ready pods as before. A pod on the restarted node counts as ready only when
// its Ready condition turned True at or after the restart: the node controller
// keeps a lost node and its pods Ready for its grace period of 40 seconds, so
// an older Ready was reported by the kubelet that went away. Pods of a Job and
// pods without an owner are not counted: a drain removes them for good.
//
// Judge: the pod rules of check FND-G04, as a change, since the pack does not
// start clean. After the restart a container is bad when it is in
// CrashLoopBackOff, or when it has more than maxRestarts restarts and is still
// restarting: its count rose in the 180 s after the region was back. The count
// alone is no verdict: it covers the whole life of a pod, so a pod the drain
// moved while its store was away keeps the restarts of those minutes for good,
// also when it has run since. Before the restart there is one reading only, and
// a container in CrashLoopBackOff or above maxRestarts is bad. For every owner
// and container, the pods after the restart may not hold more bad pods than
// before, and a container of a pod that stayed on the node is allowed the one
// restart the node restart gave it. Every owner must also run as many ready
// pods after the restart as before, by the same rule of ready: a pod that never
// comes back fails there, whatever its count.
//
// When the region does not come back, or is judged to have failed, it writes to
// restart-databases.txt why each database cluster with fewer ready pods is not
// whole (see databases): the Cluster's status, the description and the last log
// lines of each instance that is not ready, and the events of its namespace.
//
// Exit codes: 0 pass, 1 a refusal or a failure, 2 usage.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	exitPass  = 0
	exitFail  = 1
	exitUsage = 2
)

const usage = `usage: pack-restart restart --dir <pack folder> --gates <manifest> --region-a <code> --region-b <code>
    --suite <suite binary> --session-file <file> --console <url> --deployment <id>`

// restartChecks are the checks that read the caches of catalyst-api: they must
// pass again once catalyst-api has been restarted.
var restartChecks = []string{"CMP-G01", "CMP-G02", "CMP-G03", "CMP-G04"}

// limits bound the steps of the restart; every and checksEvery are the
// intervals of the waits. The pack's step has 35 minutes; these add up to 30.
type limits struct {
	drain, node, settle, rollout, console, checks time.Duration
	every, checksEvery                            time.Duration
}

var defaultLimits = limits{
	drain: 300 * time.Second, node: 600 * time.Second, settle: 180 * time.Second,
	rollout: 300 * time.Second, console: 120 * time.Second, checks: 300 * time.Second,
	every: 5 * time.Second, checksEvery: 15 * time.Second,
}

// readLimit bounds one read of the region.
const readLimit = time.Minute

// command is one call of an external program. env is added to the environment
// of this process; out, when set, receives stdout and stderr.
type command struct {
	name string
	args []string
	env  []string
	out  io.Writer
}

// runner calls the external programs: kubectl, docker and the suite.
type runner interface {
	// run runs c to its end. With c.out nil it returns what c printed on
	// stdout, and an error that holds what it printed on stderr.
	run(ctx context.Context, c command) ([]byte, error)
	// start starts c and leaves it running.
	start(c command) (process, error)
}

// process is a program that start left running.
type process interface {
	ended() bool
	stop()
}

type execRunner struct{}

func (execRunner) run(ctx context.Context, c command) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.name, c.args...) // #nosec G204 -- docker, kubectl and the suite of the pack, with arguments this tool builds
	cmd.Env = append(os.Environ(), c.env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if c.out != nil {
		cmd.Stdout, cmd.Stderr = c.out, c.out
	}
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("%s %s: %w %s", c.name, strings.Join(c.args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

type execProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (execRunner) start(c command) (process, error) {
	cmd := exec.Command(c.name, c.args...) // #nosec G204 -- the port forward of kubectl, with arguments this tool builds
	cmd.Env = append(os.Environ(), c.env...)
	cmd.Stdout, cmd.Stderr = c.out, c.out
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &execProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *execProcess) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop ends the process and returns once it has ended.
func (p *execProcess) stop() {
	if !p.ended() {
		_ = p.cmd.Process.Kill()
	}
	<-p.done
}

// readyz reads u once: nil when it answers 200 within 10 seconds.
func readyz(ctx context.Context, u string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answers %s", u, resp.Status)
	}
	return nil
}

// tool runs the restart; the tests replace every field.
type tool struct {
	r     runner
	now   func() time.Time
	sleep func(time.Duration)
	ready func(ctx context.Context, url string) error
	out   io.Writer
	lim   limits
}

func newTool(out io.Writer) *tool {
	return &tool{r: execRunner{}, now: time.Now, sleep: time.Sleep, ready: readyz, out: out, lim: defaultLimits}
}

func main() { os.Exit(run(os.Args[1:], os.Stderr, newTool(os.Stdout))) }

// config is the command line.
type config struct {
	dir, gates, regionA, regionB, suite, session, console, deployment string
}

func run(args []string, stderr io.Writer, t *tool) int {
	if len(args) == 0 || args[0] != "restart" {
		say(stderr, "%s\n", usage)
		return exitUsage
	}
	var c config
	fs := flag.NewFlagSet("restart", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.dir, "dir", "", "the folder of the pack")
	fs.StringVar(&c.gates, "gates", "", "the manifest the suite step exported")
	fs.StringVar(&c.regionA, "region-a", "", "the region whose worker restarts")
	fs.StringVar(&c.regionB, "region-b", "", "the second region")
	fs.StringVar(&c.suite, "suite", "", "the suite binary")
	fs.StringVar(&c.session, "session-file", "", "the file of the console session")
	fs.StringVar(&c.console, "console", "", "the URL of the console on this host's forwarded port")
	fs.StringVar(&c.deployment, "deployment", "", "the deployment id")
	if fs.Parse(args[1:]) != nil || fs.NArg() != 0 || c.dir == "" {
		say(stderr, "%s\n", usage)
		return exitUsage
	}
	if err := t.restart(context.Background(), c); err != nil {
		say(stderr, "pack-restart: %v\n", err)
		return exitFail
	}
	return exitPass
}

func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func (t *tool) say(format string, a ...any) { say(t.out, format+"\n", a...) }

func secs(d time.Duration) string { return fmt.Sprintf("%ds", d/time.Second) }

// plan is what the refusals establish before anything changes.
type plan struct {
	worker, node  string // the machine of the first worker of region A, and its node
	kc, kcB       string // the kubeconfigs of region A and region B
	manifest      string // the manifest of the four checks
	session, port string // the console session, and the port the console's URL names
}

func prepare(c config) (plan, error) {
	p := plan{
		kc:       filepath.Join(c.dir, c.regionA+".kubeconfig"),
		kcB:      filepath.Join(c.dir, c.regionB+".kubeconfig"),
		manifest: filepath.Join(c.dir, "restart-gates.json"),
	}
	if fi, err := os.Stat(c.gates); err != nil || fi.Size() == 0 {
		return p, errors.New("restart needs the manifest the suite step exported: restart <gates.json>")
	}
	if c.regionA == "" || c.regionB == "" {
		return p, errors.New("restart needs the two regions of up --regions 2")
	}
	if fi, err := os.Stat(c.suite); err != nil || fi.Mode().Perm()&0o111 == 0 {
		return p, fmt.Errorf("no %s: run up first", c.suite)
	}
	b, err := os.ReadFile(filepath.Clean(c.session))
	p.session = strings.TrimSpace(string(b))
	if err != nil || p.session == "" {
		return p, fmt.Errorf("no session in %q: run up first", c.session)
	}
	u, err := url.Parse(c.console)
	if err != nil || u.Port() == "" {
		return p, fmt.Errorf("the console %q names no port to forward", c.console)
	}
	p.port = u.Port()
	if c.deployment == "" {
		return p, errors.New("restart needs the deployment id")
	}
	if p.worker, p.node, err = chooseWorker(filepath.Join(c.dir, "pack.tfvars.json"), c.regionA); err != nil {
		return p, err
	}
	return p, keepChecks(c.gates, p.manifest, restartChecks)
}

// chooseWorker returns the machine of the first worker of region and its node:
// catalyst-<fqdn, dots as dashes>-<first 8 of the deployment id>-<region>-w1
// and <region>-w1, the names infra/providers/local gives them.
func chooseWorker(path, region string) (machine, node string, err error) {
	var v struct {
		FQDN       string `json:"sovereign_fqdn"`
		Deployment string `json:"deployment_id"`
		Regions    []struct {
			Code    string `json:"code"`
			Workers int    `json:"worker_count"`
		} `json:"regions"`
	}
	b, err := os.ReadFile(filepath.Clean(path))
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err != nil || v.FQDN == "" || v.Deployment == "" {
		return "", "", fmt.Errorf("cannot read %s: run up first", path)
	}
	id := v.Deployment
	if len(id) > 8 {
		id = id[:8]
	}
	for _, r := range v.Regions {
		if r.Code == region && r.Workers > 0 {
			node = region + "-w1"
			return "catalyst-" + strings.ReplaceAll(v.FQDN, ".", "-") + "-" + id + "-" + node, node, nil
		}
	}
	return "", "", fmt.Errorf("region %s has no worker to restart", region)
}

// keepChecks writes to out the manifest in with only the checks ids, each
// once, and refuses when one of them is missing.
func keepChecks(in, out string, ids []string) error {
	var m map[string]json.RawMessage
	var checks []json.RawMessage
	b, err := os.ReadFile(filepath.Clean(in))
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	if err == nil {
		err = json.Unmarshal(m["checks"], &checks)
	}
	if err != nil {
		return fmt.Errorf("cannot read the manifest %s: %w", in, err)
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	kept := []json.RawMessage{}
	for _, c := range checks {
		var head struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(c, &head) == nil && want[head.ID] {
			kept = append(kept, c)
			delete(want, head.ID)
		}
	}
	if len(kept) != len(ids) {
		return fmt.Errorf("the manifest %s lacks one of %s", in, strings.Join(ids, " "))
	}
	if m["checks"], err = json.Marshal(kept); err == nil {
		b, err = json.MarshalIndent(m, "", "  ")
	}
	if err == nil {
		err = os.WriteFile(filepath.Clean(out), append(b, '\n'), 0o600)
	}
	return err
}

// until calls try, then again every interval, until it returns nil or limit
// has passed since the first call; it returns the last error.
func (t *tool) until(limit, interval time.Duration, try func() error) error {
	start := t.now()
	for {
		err := try()
		if err == nil || t.now().Sub(start) >= limit {
			return err
		}
		t.sleep(interval)
	}
}

// toFile runs c with its output in path, and returns that output.
func (t *tool) toFile(ctx context.Context, path string, c command) ([]byte, error) {
	var b bytes.Buffer
	c.out = &b
	_, err := t.r.run(ctx, c)
	if werr := os.WriteFile(filepath.Clean(path), b.Bytes(), 0o600); err == nil {
		err = werr
	}
	return b.Bytes(), err
}

// passed reports whether the suite's output has a PASS line for every id.
func passed(out []byte, ids []string) bool {
	text := "\n" + string(out)
	for _, id := range ids {
		if !strings.Contains(text, "\n  "+id+" PASS ") {
			return false
		}
	}
	return true
}

// forward keeps the port forward to catalyst-api running: up starts it again
// when it ended, as it does when the pod behind it goes away.
type forward struct {
	r runner
	c command
	p process
}

func (f *forward) up() error {
	if f.p != nil && !f.p.ended() {
		return nil
	}
	p, err := f.r.start(f.c)
	if err != nil {
		return err
	}
	f.p = p
	return nil
}

func (f *forward) stop() {
	if f.p != nil {
		f.p.stop()
	}
}

// restart runs the steps in their order; the first that fails ends it.
func (t *tool) restart(ctx context.Context, c config) error {
	p, err := prepare(c)
	if err != nil {
		return err
	}
	before, err := t.readPods(ctx, p.kc)
	if err == nil && len(before.Pods) == 0 {
		err = errNothing
	}
	if err == nil {
		err = writeSnapshot(filepath.Join(c.dir, "restart-before.json"), before)
	}
	if err != nil {
		return fmt.Errorf("no snapshot of region %s: %w", c.regionA, err)
	}
	t.say("restart: draining %s", p.node)
	drain := command{name: "kubectl", args: []string{"--kubeconfig", p.kc, "drain", p.node, "--ignore-daemonsets",
		"--delete-emptydir-data", "--force", "--timeout=" + secs(t.lim.drain)}}
	if out, err := t.toFile(ctx, filepath.Join(c.dir, "restart-drain.txt"), drain); err != nil {
		t.say("%s", out)
		return fmt.Errorf("node %s did not drain within %s: %w", p.node, secs(t.lim.drain), err)
	}
	since := t.now()
	if _, err := t.r.run(ctx, command{name: "docker", args: []string{"restart", "--time", "60", p.worker}}); err != nil {
		return fmt.Errorf("machine %s did not restart: %w", p.worker, err)
	}
	if _, err := t.kubectl(ctx, p.kc, "uncordon", p.node); err != nil {
		return fmt.Errorf("node %s cannot be made schedulable: %w", p.node, err)
	}
	// What the wait and the judge print is also kept in restart-node.txt.
	var report bytes.Buffer
	w := io.MultiWriter(t.out, &report)
	defer func() { _ = os.WriteFile(filepath.Join(c.dir, "restart-node.txt"), report.Bytes(), 0o600) }()
	want := running(before, "", time.Time{})
	var left []string
	if err := t.until(t.lim.node, t.lim.every, func() error {
		if left = t.notBack(ctx, p.kc, p.node, since, want); len(left) > 0 {
			return errors.New(strings.Join(left, "; "))
		}
		return nil
	}); err != nil {
		say(w, "not back after %s:\n  %s\nRESULT FAIL\n", secs(t.lim.node), strings.Join(left, "\n  "))
		t.databases(ctx, c.dir, p.kc, p.node, since, want)
		return fmt.Errorf("region %s did not come back within %s of the restart of %s", c.regionA, secs(t.lim.node), p.node)
	}
	say(w, "back after %s: node %s reported Ready, every HelmRelease is Ready, %d owners run their ready pods again\n",
		t.now().Sub(since).Round(time.Second), p.node, len(want))
	back, err := t.readPods(ctx, p.kc)
	if err == nil {
		err = writeSnapshot(filepath.Join(c.dir, "restart-back.json"), back)
	}
	if err != nil {
		return fmt.Errorf("no snapshot of region %s when it was back: %w", c.regionA, err)
	}
	t.sleep(t.lim.settle)
	after, err := t.readPods(ctx, p.kc)
	if err == nil {
		err = writeSnapshot(filepath.Join(c.dir, "restart-after.json"), after)
	}
	if err != nil {
		return fmt.Errorf("no snapshot of region %s after the restart: %w", c.regionA, err)
	}
	lines, pass := judge(before, back, after, p.node, since)
	say(w, "restarted node %s: %d pods before, %d after; a container in CrashLoopBackOff, or above %d restarts and restarted in the last %s, is bad\n",
		p.node, len(before.Pods), len(after.Pods), maxRestarts, secs(t.lim.settle))
	for _, l := range lines {
		say(w, "%s\n", l)
	}
	if !pass {
		say(w, "RESULT FAIL\n")
		t.databases(ctx, c.dir, p.kc, p.node, since, want)
		return fmt.Errorf("the pods of region %s crash, restart or are fewer after the restart of %s", c.regionA, p.node)
	}
	say(w, "RESULT PASS\n")
	return t.apiBack(ctx, c, p)
}

// apiBack restarts catalyst-api, then runs the checks that read its caches
// through a port forward to it until they pass.
func (t *tool) apiBack(ctx context.Context, c config, p plan) error {
	t.say("restart: restarting catalyst-api")
	if _, err := t.kubectl(ctx, p.kc, "-n", "catalyst-system", "rollout", "restart", "deployment/catalyst-api"); err != nil {
		return fmt.Errorf("catalyst-api cannot be restarted: %w", err)
	}
	if _, err := t.kubectl(ctx, p.kc, "-n", "catalyst-system", "rollout", "status", "deployment/catalyst-api",
		"--timeout="+secs(t.lim.rollout)); err != nil {
		return fmt.Errorf("catalyst-api did not roll out within %s: %w", secs(t.lim.rollout), err)
	}
	fwdLog, err := os.OpenFile(filepath.Clean(filepath.Join(c.dir, "console-forward.log")), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = fwdLog.Close() }()
	fwd := &forward{r: t.r, c: command{name: "kubectl", args: []string{"--kubeconfig", p.kc, "-n", "catalyst-system",
		"port-forward", "--address", "127.0.0.1", "svc/catalyst-api", p.port + ":8080"}, out: fwdLog}}
	defer fwd.stop()
	readyURL := strings.TrimSuffix(c.console, "/") + "/readyz"
	if err := t.until(t.lim.console, t.lim.every, func() error {
		if err := fwd.up(); err != nil {
			return err
		}
		return t.ready(ctx, readyURL)
	}); err != nil {
		return fmt.Errorf("the console does not answer /readyz after the restart of catalyst-api: %w", err)
	}
	// --repo-root: the hold file of the full run (tests/acceptance/sovereign/
	// local-pack-expected-fail.txt) names checks this manifest does not hold.
	suite := command{name: c.suite, env: []string{"CATALYST_SESSION=" + p.session}, args: []string{"run",
		"--env", "local-pack", "--run-in", "local", "--journeys", "", "--manifest", p.manifest, "--repo-root", c.dir,
		"--console", c.console, "--deployment", c.deployment, "--kubeconfig-a", p.kc, "--kubeconfig-b", p.kcB}}
	var out []byte
	err = t.until(t.lim.checks, t.lim.checksEvery, func() error {
		if err := fwd.up(); err != nil {
			return err
		}
		var rerr error
		out, rerr = t.toFile(ctx, filepath.Join(c.dir, "restart-api.txt"), suite)
		switch {
		case rerr != nil:
		case !passed(out, restartChecks):
			rerr = errors.New("a check has no PASS line")
		}
		if rerr != nil {
			t.say("restart: the checks do not pass yet: %v", rerr)
		}
		return rerr
	})
	t.say("%s", out)
	if err != nil {
		return fmt.Errorf("the checks %s did not pass within %s of the restart of catalyst-api",
			strings.Join(restartChecks, " "), secs(t.lim.checks))
	}
	t.say("restart: %s and catalyst-api came back; %s pass again", p.node, strings.Join(restartChecks, " "))
	return nil
}
