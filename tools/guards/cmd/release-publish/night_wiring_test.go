package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const aNight = "n20270102-0123456789ab"

func stepsOf(t *testing.T, file, job string) []yamlMap {
	t.Helper()
	j, _ := workflow(t, file)["jobs"].(yamlMap)[job].(yamlMap)
	var out []yamlMap
	steps, _ := j["steps"].([]any)
	for _, s := range steps {
		out = append(out, s.(yamlMap))
	}
	if len(out) == 0 {
		t.Fatalf("%s has no steps in a job %s", file, job)
	}
	return out
}

func stepCalled(t *testing.T, steps []yamlMap, has string) yamlMap {
	t.Helper()
	for _, s := range steps {
		if name, _ := s["name"].(string); strings.Contains(name, has) {
			return s
		}
	}
	t.Fatalf("there is no step %q", has)
	return nil
}

// nightRun runs steps of a workflow with stand-ins for ownci and the lifecycle script, which write
// what they are asked into one list. An answer is keyed by the beginning of a call: its exit code
// and what it prints.
type nightRun struct {
	t    *testing.T
	dir  string
	env  map[string]string
	ctx  map[string]any
	exit map[string]int
	says map[string]string
}

func newNightRun(t *testing.T) *nightRun {
	d := t.TempDir()
	for _, f := range []string{"bin", "scripts", "keys/run/flight", "keys/run/key", "answers"} {
		if err := os.MkdirAll(filepath.Join(d, f), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	r := &nightRun{t: t, dir: d, ctx: map[string]any{"inputs.night": aNight}, exit: map[string]int{}, says: map[string]string{}}
	r.env = map[string]string{"PATH": filepath.Join(d, "bin") + ":" + os.Getenv("PATH"), "KEYS": filepath.Join(d, "keys"), "RUN": filepath.Join(d, "keys", "run"),
		"FLIGHT_DIR": filepath.Join(d, "keys", "run", "flight"), "NIGHT": aNight, "GITHUB_OUTPUT": filepath.Join(d, "output"), "GITHUB_ENV": filepath.Join(d, "env"),
		"GITHUB_STEP_SUMMARY": filepath.Join(d, "summary"), "LAB": d}
	const standIn = `for f in "$LAB"/answers/*.call; do
  [ -e "$f" ] || break
  c="$(cat "$f")"
  case "$line " in "$c "*) cat "${f%.call}.says"; exit "$(cat "${f%.call}.exit")" ;; esac
done
exit 0
`
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(d, name), []byte(text), 0o700); err != nil { //nolint:gosec // G306: a stand-in program
			t.Fatal(err)
		}
	}
	write("bin/ownci", "#!/bin/sh\nline=\"ownci $*\"; echo \"$line\" >> \"$LAB/list\"\n"+standIn)
	write("scripts/sovereign-lifecycle.sh", "API=\"https://parent.example/deployments\"\n[ \"$1\" != owner-env ] || cat > /dev/null\nline=\"lifecycle $*\"; echo \"$line\" >> \"$LAB/list\"\n"+standIn)
	return r
}

func (r *nightRun) write(name, text string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// step runs one step and reads its outputs and variables as the runner does; false when it is red.
func (r *nightRun) step(s yamlMap) bool {
	r.t.Helper()
	i := 0
	for call, code := range r.exit {
		n := filepath.Join("answers", string(rune('a'+i)))
		r.write(n+".call", call)
		r.write(n+".exit", string(rune('0'+code)))
		r.write(n+".says", r.says[call])
		i++
	}
	r.write("output", "")
	r.write("env", "")
	run, _ := s["run"].(string)
	cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", run) //nolint:gosec // G204: the workflow's own step, read from this tree
	cmd.Dir = r.dir
	for k, v := range r.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	env, _ := s["env"].(yamlMap)
	for k, v := range env {
		text, _ := v.(string)
		cmd.Env = append(cmd.Env, k+"="+interpolate(r.t, text, r.ctx))
	}
	b, err := cmd.CombinedOutput()
	r.t.Logf("%v: %v\n%s", s["name"], err, b)
	for file, put := range map[string]func(k, v string){
		"env": func(k, v string) { r.env[k] = v },
		"output": func(k, v string) {
			if id, _ := s["id"].(string); id != "" {
				r.ctx["steps."+id+".outputs."+k] = v
			}
		},
	} {
		text, rerr := os.ReadFile(filepath.Join(r.dir, file)) //nolint:gosec // G304: a file of the test's own folder
		if rerr != nil {
			r.t.Fatal(rerr)
		}
		for _, l := range strings.Split(string(text), "\n") {
			if k, v, ok := strings.Cut(l, "="); ok {
				put(k, v)
			}
		}
	}
	return err == nil
}

// asked is the list of the calls whose first two words are of the kinds that change or permit something.
func (r *nightRun) asked() string {
	b, _ := os.ReadFile(filepath.Join(r.dir, "list")) //nolint:gosec // G304: a file of the test's own folder
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		l = strings.ReplaceAll(strings.ReplaceAll(l, r.dir, "."), " -night "+aNight, "")
		if !strings.HasPrefix(l, "lifecycle owner-env") && !strings.HasPrefix(l, "ownci night owner") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// A night is a resume without a stored flight: it installs beside what stands, so no step that wipes
// may run, whatever the inputs say.
func TestAFlightOfANightWipesNothing(t *testing.T) {
	ctx := map[string]any{"github.event_name": "workflow_dispatch", "inputs.night": aNight, "inputs.resume": true, "inputs.wipe_existing": "dep-1", "inputs.confirm_wipe": "dep-1",
		"needs.rules.outputs.wipe": "true", "needs.rules.outputs.fly": "true", "steps.target.outputs.id": "dep-1", "steps.size.outputs.fly": "true"}
	wipes := regexp.MustCompile(`sovereign-lifecycle\.sh (wipe|wipe-result|cloudinit-log|decommission)( |"|$)`)
	fires := regexp.MustCompile(`sovereign-lifecycle\.sh (sweep|fire|request-body)( |"|$)`)
	var fired []string
	jobs, _ := workflow(t, "release-flight.yaml")["jobs"].(yamlMap)
	for _, job := range []string{"rules", "flight"} {
		if !runs(t, jobs[job].(yamlMap)["if"], ctx) {
			t.Fatalf("the job %s does not run for a night", job)
		}
		for _, s := range stepsOf(t, "release-flight.yaml", job) {
			run, _ := s["run"].(string)
			if !runs(t, s["if"], ctx) {
				continue
			}
			if id := s["id"]; id == "records" || id == "stored" {
				t.Errorf("the step %v reads the flight of another installation for a night", id)
			}
			for _, l := range strings.Split(run, "\n") {
				if wipes.MatchString(l) {
					t.Errorf("the step %q wipes in a night: %s", s["name"], strings.TrimSpace(l))
				}
				if m := fires.FindStringSubmatch(l); m != nil {
					fired = append(fired, m[1])
				}
			}
		}
	}
	if want := []string{"request-body", "sweep", "fire"}; !slices.Equal(fired, want) {
		t.Errorf("a night runs %v, want %v", fired, want)
	}
	// Without resume the steps of a wipe would run: the step target refuses that before anything else.
	var target yamlMap
	for _, s := range stepsOf(t, "release-flight.yaml", "rules") {
		if s["id"] == "target" {
			target = s
		}
	}
	for resume, want := range map[bool]bool{true: true, false: false} {
		r := newNightRun(t)
		r.ctx["inputs.resume"], r.ctx["secrets.CATALYST_MOTHERSHIP_KEY"] = resume, "x"
		r.exit["ownci night target"], r.says["ownci night target"] = 0, "id=dep-1\nmark=nightly-"+aNight+"\n"
		if got := r.step(target); got != want {
			t.Errorf("resume=%t: the step target ends green: %t, want %t", resume, got, want)
		}
		if asked := r.asked(); strings.Contains(asked, "lifecycle") || (want && asked != "ownci night target -api https://parent.example/deployments") {
			t.Errorf("resume=%t: the step target asks %q", resume, asked)
		}
	}
	// Without a night none of its steps runs.
	ctx["inputs.night"] = ""
	for _, s := range stepsOf(t, "release-flight.yaml", "flight") {
		if name, _ := s["name"].(string); strings.HasPrefix(name, "Night: ") && runs(t, s["if"], ctx) {
			t.Errorf("the step %q runs in a flight without a night", name)
		}
	}
}

// The mark a removal compares is in the create request, or there is no request.
func TestTheRequestOfANightHoldsItsMark(t *testing.T) {
	body := stepCalled(t, stepsOf(t, "release-flight.yaml", "flight"), "Before the wipe: the complete fire body")
	run, _ := body["run"].(string)
	line := ""
	for _, l := range strings.Split(run, "\n") {
		if strings.Contains(l, "orgName") {
			line = l
		}
	}
	for _, c := range []struct{ night, mark, want string }{
		{aNight, "nightly-" + aNight, `{"a":1,"orgName":"nightly-` + aNight + `"}`},
		{"", "", `{"a":1,"orgName":"Example"}`},
		{aNight, "", ""},
	} {
		cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", line+"\nprintenv FIRE_REQUEST") //nolint:gosec // G204: the workflow's own line, read from this tree
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "NIGHT=" + c.night, "MARK=" + c.mark, `FIRE_REQUEST={"a":1,"orgName":"Example"}`}
		b, err := cmd.Output()
		if got := strings.TrimSpace(string(b)); (err == nil) != (c.want != "") || (err == nil && got != c.want) {
			t.Errorf("night %q, mark %q: the request is %q (%v), want %q", c.night, c.mark, got, err, c.want)
		}
	}
}

// A fire counts as not sent only when the whole log says so.
func TestAFireOfANightIsNotSentOnlyWhenItsLogSaysSo(t *testing.T) {
	fire := stepCalled(t, stepsOf(t, "release-flight.yaml", "flight"), "Fire the stored body")
	for _, c := range []struct {
		name, log string
		exit      int
		want      string
	}{
		{"refused by the pre-flight", "PRE-FLIGHT FAIL\n", 1, "ownci night unfired"},
		{"refused after the request", "== firing x\nHTTP 500\n", 1, ""},
		{"another exit without the line", "x\n", 2, ""},
		{"taken", "== firing x\nDEPLOYMENT_ID=dep-2\n", 0, "ownci night fired -deployment dep-2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newNightRun(t)
			r.env["FQDN"] = "t10.omani.works"
			r.exit["lifecycle fire"], r.says["lifecycle fire"] = c.exit, c.log
			r.step(fire)
			want := "ownci night firing\nlifecycle fire t10 omani.works"
			if c.want != "" {
				want += "\n" + c.want
			}
			if got := r.asked(); got != want {
				t.Errorf("the step asks\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// The mothership key can wipe. The last job of a flight shreds it, but for a night that is handed on, whose
// removal needs it: a red flight of a night leaves no login at all, one that is ready leaves the gate's.
func TestAFlightLeavesTheMothershipKeyOnlyToTheRemovalOfItsNight(t *testing.T) {
	logins := []string{"keys/mothership-key", "keys/parent-kubeconfig", "keys/owner-mailbox", "store/kubeconfig-a", "store/kubeconfig-b"}
	jobs, _ := workflow(t, "release-flight.yaml")["jobs"].(yamlMap)
	if cond, _ := jobs["end"].(yamlMap)["if"].(string); !strings.Contains(cond, "always()") {
		t.Fatalf("the job end runs if %q: not after a red flight", cond)
	}
	for _, c := range []struct {
		night, ready string
		left         []string
	}{
		{aNight, "failure", nil},
		{aNight, "skipped", nil},
		{aNight, "cancelled", nil},
		{aNight, "", nil},
		{"", "failure", nil},
		{aNight, "success", logins},
		{"", "success", logins[1:]},
	} {
		t.Run("night "+c.night+", ready "+c.ready, func(t *testing.T) {
			r := newNightRun(t)
			if err := os.Mkdir(filepath.Join(r.dir, "store"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, f := range append([]string{"keys/run/key/mothership.pem"}, logins...) {
				r.write(f, "a login")
			}
			r.env["OWNCI_FLIGHT_STORE"] = filepath.Join(r.dir, "store")
			r.ctx["inputs.night"], r.ctx["needs.ready.result"] = c.night, c.ready
			if !r.step(stepCalled(t, stepsOf(t, "release-flight.yaml", "end"), "Shred the run directory and the mothership key")) {
				t.Error("the step is red")
			}
			for _, f := range append([]string{"keys/run"}, logins...) {
				_, err := os.Stat(filepath.Join(r.dir, f))
				if want := slices.Contains(c.left, f); (err == nil) != want {
					t.Errorf("%s is there: %t, want %t (%v)", f, err == nil, want, err)
				}
			}
		})
	}
}

// release-night-end.yaml removes exactly what may-remove printed, after it printed it, with the
// variables document opened and the first-boot log stored before; and closes the night only after a sweep.
func TestTheEndOfANightRemovesOnlyWhatItMayRemove(t *testing.T) {
	const may = "ownci night may-remove -api https://parent.example/deployments"
	const unseal = "lifecycle unseal ./v ./keys/run/flight/dep-2-vars.json"
	const kept = "lifecycle cloudinit-log dep-2 ./logs"
	const wipe = "lifecycle wipe dep-2 t10.omani.works"
	const result = "lifecycle wipe-result dep-2"
	const sweep = "lifecycle sweep dep-2"
	const closed = "ownci night removed -from ./keys/run/flight/dep-2-sweep.json"
	for _, c := range []struct {
		name, how string
		exit      map[string]int
		green     bool
		want      []string
	}{
		{"wiped", "wipe", nil, true, []string{may, unseal, kept, wipe, result, sweep, closed}},
		{"the API took it without its 202", "wipe", map[string]int{"lifecycle wipe": 4}, true, []string{may, unseal, kept, wipe, result, sweep, closed}},
		{"gone already", "sweep", nil, true, []string{may, unseal, sweep, closed}},
		{"never made", "none", nil, true, []string{may}},
		{"released", "wipe", map[string]int{"lifecycle wipe": 6}, true, []string{may, unseal, kept, wipe, "ownci night released"}},
		{"released, and the record cannot be written", "wipe", map[string]int{"lifecycle wipe": 6, "ownci night released": 1}, false, []string{may, unseal, kept, wipe, "ownci night released"}},
		{"refused", "wipe", map[string]int{"ownci night may-remove": 1}, false, []string{may}},
		{"no variables document", "wipe", map[string]int{"lifecycle unseal": 1}, false, []string{may, unseal}},
		{"the first-boot log is not stored", "wipe", map[string]int{"lifecycle cloudinit-log": 1}, false, []string{may, unseal, kept}},
		{"the wipe fails", "wipe", map[string]int{"lifecycle wipe": 1}, false, []string{may, unseal, kept, wipe}},
		{"the wipe does not end", "wipe", map[string]int{"lifecycle wipe-result": 1}, false, []string{may, unseal, kept, wipe, result}},
		{"something is left", "wipe", map[string]int{"lifecycle sweep": 1}, false, []string{may, unseal, kept, wipe, result, sweep}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newNightRun(t)
			r.write("keys/mothership-key", "x")
			for k, v := range c.exit {
				r.exit[k] = v
			}
			if _, ok := r.exit["ownci night may-remove"]; !ok {
				r.exit["ownci night may-remove"] = 0
				r.says["ownci night may-remove"] = "id=dep-2\nfqdn=t10.omani.works\nhow=" + c.how + "\nvars=" + r.dir + "/v\nlogs=" + r.dir + "/logs\n"
			}
			green := true
			for _, s := range stepsOf(t, "release-night-end.yaml", "end") {
				cond, _ := s["if"].(string)
				if name, _ := s["name"].(string); s["run"] == nil || strings.HasPrefix(name, "Install PyYAML") || !green && !strings.Contains(cond, "always()") || !runs(t, s["if"], r.ctx) {
					continue
				}
				green = r.step(s) && green
			}
			if got, want := r.asked(), strings.Join(c.want, "\n"); got != want || green != c.green {
				t.Errorf("green %t (want %t), it asks\n%s\nwant\n%s", green, c.green, got, want)
			}
			for _, f := range []string{"keys/mothership-key", "keys/run"} {
				if _, err := os.Stat(filepath.Join(r.dir, f)); !os.IsNotExist(err) {
					t.Errorf("%s is left (%v)", f, err)
				}
			}
		})
	}
	on, _ := workflow(t, "release-night-end.yaml")["on"].(yamlMap)
	if len(on) != 1 || on["workflow_dispatch"] == nil {
		t.Errorf("release-night-end.yaml starts on %v, want workflow_dispatch alone", on)
	}
}
