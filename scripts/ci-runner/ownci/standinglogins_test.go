package main

import (
	"encoding/base64"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	registryLine = "${{ secrets.OWNCI_REGISTRY_TOKEN || github.token }}"
	chooseStep   = "Choose the folder of the logins"
	shredStep    = "Shred the logins of this job"
)

var jobHeadRE = regexp.MustCompile(`(?m)^  ([A-Za-z0-9_-]+):\n`)

// wfStep is one step of a workflow's text; run is its script.
type wfStep struct{ job, name, text, run string }

func stepsOf(text string) (steps []wfStep) {
	_, jobs, _ := strings.Cut(text, "\njobs:\n")
	heads := jobHeadRE.FindAllStringSubmatchIndex(jobs, -1)
	for i, h := range heads {
		end := len(jobs)
		if i+1 < len(heads) {
			end = heads[i+1][0]
		}
		_, list, _ := strings.Cut(jobs[h[1]:end], "\n    steps:\n")
		for _, one := range strings.Split("\n"+list, "\n      - ")[1:] {
			s := wfStep{job: jobs[h[2]:h[3]], text: one}
			if first, _, _ := strings.Cut(one, "\n"); strings.HasPrefix(first, "name: ") {
				s.name = strings.Trim(strings.TrimPrefix(first, "name: "), `"`)
			}
			if _, body, ok := strings.Cut(one, "\n        run: |\n"); ok {
				s.run = strings.ReplaceAll("\n"+body, "\n          ", "\n")
			} else if _, body, ok := strings.Cut(one, "\n        run: "); ok {
				s.run, _, _ = strings.Cut(body, "\n")
			}
			steps = append(steps, s)
		}
	}
	return steps
}

// workflowText is a workflow of the repository; it skips the test in the deploy build.
func workflowText(t *testing.T, file string) string {
	t.Helper()
	return slurp(t, filepath.Join(repoTree(t), ".github", "workflows", file))
}

func workflowTexts(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoTree(t), ".github", "workflows", "*.y*ml"))
	if err != nil || len(files) < 50 {
		t.Fatalf("%d workflows (%v)", len(files), err)
	}
	texts := map[string]string{}
	for _, f := range files {
		texts[filepath.Base(f)] = slurp(t, f)
	}
	return texts
}

// The content of a login, as it is and as the secret carries it (base64, at each of its offsets).
var loginMarks = []string{"kind: Config", "client-key-data", "stand-in-login"}

func looksLikeALogin(s string) bool {
	for _, m := range loginMarks {
		if strings.Contains(s, m) {
			return true
		}
		for off := range 3 {
			enc := base64.StdEncoding.EncodeToString([]byte("xx"[:off] + m + "yyy"))
			if strings.Contains(s, enc[4:len(enc)-8]) {
				return true
			}
		}
	}
	return false
}

func filesBelow(t *testing.T, dir string) (files []string) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files = append(files, p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// Every job that writes a login of the standing installation runs its own steps here, with stand-ins
// for the logins, the memory of the machine and its disk. What touches a disk or a log is then searched.
func TestALoginOfTheStandingInstallationNeverTouchesADisk(t *testing.T) {
	texts := map[string]string{standingWorkflow: workflowText(t, standingWorkflow), "foundation-gate.yaml": workflowText(t, "foundation-gate.yaml")}
	login := base64.StdEncoding.EncodeToString([]byte("apiVersion: v1\nkind: Config\nusers: [{user: {client-key-data: stand-in-login}}]\n"))
	for _, job := range []struct {
		file, name string
		writes     int // the steps that write one
		logins     int
	}{{standingWorkflow, "update", 2, 3}, {standingWorkflow, "regions", 2, 3}, {"foundation-gate.yaml", "addresses", 2, 3}, {"foundation-gate.yaml", "live", 4, 4}} {
		for _, how := range []string{"ends", "is killed", "has no memory folder"} {
			memory, disk := t.TempDir(), t.TempDir()
			keys, logins := filepath.Join(memory, "ownci-train"), filepath.Join(memory, "ownci-train", standingRunLogins)
			if how != "has no memory folder" {
				if err := os.MkdirAll(logins, 0o700); err != nil {
					t.Fatal(err)
				}
				put(t, filepath.Join(logins, "left.yaml"), "kind: Config of a run that was killed", 0o600)
			}
			temp := filepath.Join(disk, "temp")
			for _, d := range []string{temp, filepath.Join(disk, "work")} {
				if err := os.Mkdir(d, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			var log strings.Builder
			play := func(s wfStep, script string) error {
				put(t, filepath.Join(disk, "env"), slurp(t, touched(t, filepath.Join(disk, "github-env"))), 0o600)
				cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", //nolint:gosec // G204: a step of a workflow of this tree
					"set -a; . \"$DISK/env\"; set +a\n"+script)
				cmd.Dir = filepath.Join(disk, "work")
				cmd.Env = append(os.Environ(), "DISK="+disk, "KEYS="+keys, "STANDING_RUN=true", "FLIGHT_RUN=", "RUNNER_TEMP="+temp, "KP="+login, "KA="+login, "KB="+login,
					"GITHUB_ENV="+filepath.Join(disk, "github-env"), "GITHUB_OUTPUT="+filepath.Join(disk, "output"), "GITHUB_STEP_SUMMARY="+filepath.Join(disk, "summary"))
				out, err := cmd.CombinedOutput()
				log.Write(out)
				return err
			}
			chosen, wrote, shredded := false, 0, false
			for _, s := range stepsOf(texts[job.file]) {
				if s.job != job.name {
					continue
				}
				switch {
				case s.name == chooseStep:
					chosen = true
					if err := play(s, s.run); (err != nil) != (how == "has no memory folder") {
						t.Fatalf("%s, a job that %s: %q ends with %v\n%s", job.name, how, s.name, err, log.String())
					}
				case strings.Contains(s.run, "base64 -d > "):
					if !chosen {
						t.Errorf("%s: %q writes a login before its folder is chosen", job.name, s.name)
					}
					if how == "has no memory folder" {
						continue
					}
					wrote++
					// The lines that write; what the step does with the installation after them is not played.
					var lines []string
					for _, l := range strings.Split(s.run, "\n") {
						if strings.Contains(l, "umask ") || strings.Contains(l, "base64 -d > ") {
							lines = append(lines, l)
						}
					}
					if err := play(s, strings.Join(lines, "\n")); err != nil {
						t.Fatalf("%s: %q: %v\n%s", job.name, s.name, err, log.String())
					}
				case s.name == shredStep:
					shredded = true
					if !strings.Contains(s.text, "\n        if: always()\n") {
						t.Errorf("%s: %q does not run always", job.name, s.name)
					}
					if how != "ends" {
						continue
					}
					if got := len(filesBelow(t, logins)); got != job.logins {
						t.Errorf("%s has %d logins in memory before it shreds them, want %d", job.name, got, job.logins)
					}
					if err := play(s, s.run); err != nil {
						t.Errorf("%s: %q: %v", job.name, s.name, err)
					}
				case shredded && strings.Contains(s.text, "GATE_LOGIN_DIR") && !strings.Contains(s.text, "inputs.part == 'one'"):
					t.Errorf("%s: %q uses a login after they are shredded", job.name, s.name)
				}
			}
			if !chosen || !shredded || (how != "has no memory folder" && wrote != job.writes) {
				t.Errorf("%s: chosen %v, %d steps write, shredded %v", job.name, chosen, wrote, shredded)
			}
			if how == "is killed" {
				for _, f := range filesBelow(t, logins) {
					if fi, err := os.Stat(f); err != nil || fi.Mode().Perm() != 0o600 || strings.HasSuffix(f, "left.yaml") {
						t.Errorf("%s: %s has the mode %v (%v), or is of the run before", job.name, f, fi.Mode(), err)
					}
				}
				if fi, err := os.Stat(logins); err != nil || fi.Mode().Perm() != 0o700 {
					t.Errorf("%s: the folder: %v", job.name, err)
				}
				s := &standing{memory: keys}
				if err := s.shredRunLogins(); err != nil {
					t.Error(err)
				}
			}
			for _, f := range filesBelow(t, memory) {
				t.Errorf("%s, a job that %s: %s stays in memory", job.name, how, f)
			}
			if looksLikeALogin(log.String()) {
				t.Errorf("%s prints a login", job.name)
			}
			for _, f := range filesBelow(t, disk) {
				if looksLikeALogin(slurp(t, f)) {
					t.Errorf("%s, a job that %s: a login is in %s, on the disk", job.name, how, strings.TrimPrefix(f, disk))
				}
			}
		}
	}
	if !looksLikeALogin(login) || !looksLikeALogin(" "+login[4:]) || looksLikeALogin("dir=/x\nGATE_LOGIN_DIR=/x\n") {
		t.Error("the search of this test does not find a login, or finds one where none is")
	}
}

func touched(t *testing.T, path string) string {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	return path
}

// The memory a job writes to is the machine's only when the job runs on the machine, and the gate it
// calls uses it only when it is told to. No other path of a login is left in the two files.
func TestTheStandingWorkflowRunsOnTheMachine(t *testing.T) {
	if !strings.Contains(slurp(t, "../host-jobs.txt"), "\n"+standingWorkflow+" update bind\n") {
		t.Errorf("host-jobs.txt does not run %s on the machine: /dev/shm of a job container is no memory of the machine", standingWorkflow)
	}
	if standingRunLogins != loginsBeside[len(loginsBeside)-1] || filepath.Dir(defaultFlightStore) != "/dev/shm/ownci-train" {
		t.Errorf("ownci flight expire does not cover %s: %q", standingRunLogins, loginsBeside)
	}
	text := workflowText(t, standingWorkflow)
	calls := strings.Count(text, "uses: ./.github/workflows/foundation-gate.yaml\n")
	if told := strings.Count(text, "\n      standing_run: true "); calls != 2 || told != calls {
		t.Errorf("%d calls of the gate, %d with standing_run", calls, told)
	}
	for file, chooses := range map[string]int{standingWorkflow: 2, "foundation-gate.yaml": 2} {
		n := 0
		for _, s := range stepsOf(workflowText(t, file)) {
			if s.name == chooseStep {
				n++
				if !strings.Contains(s.text, "\n          KEYS: /dev/shm/ownci-train\n") || (file != standingWorkflow && !strings.Contains(s.text, "\n          STANDING_RUN: ${{ inputs.standing_run }}\n")) {
					t.Errorf("%s, %s: the folder is not the machine's memory:\n%s", file, s.job, s.text)
				}
			}
			for _, l := range strings.Split(s.run, "\n") {
				if s.job != "part_two" && strings.Contains(l, "base64 -d > ") && !strings.Contains(l, `> "$GATE_LOGIN_DIR/`) && !strings.Contains(l, `> "$l/`) {
					t.Errorf("%s, %s writes a login elsewhere: %s", file, s.job, l)
				}
			}
		}
		if n != chooses {
			t.Errorf("%s chooses the folder in %d jobs, want %d", file, n, chooses)
		}
	}
}

// Whatever a step left in memory is shredded when it ends, and when its run died; what cannot be
// shredded stops the following.
func TestStandingShredsWhatARunLeft(t *testing.T) {
	left := func(l *standLab) string { return filepath.Join(l.s.memory, standingRunLogins, "a.yaml") }
	leave := func(l *standLab) {
		if err := os.MkdirAll(filepath.Dir(left(l)), 0o700); err != nil {
			t.Fatal(err)
		}
		put(t, left(l), "x", 0o600)
	}
	gone := func(l *standLab) bool { _, err := os.Stat(left(l)); return err != nil }

	l := newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	l.cut(rc2, "two")
	kept := 0
	l.during = func(int) {
		if !gone(l) {
			kept++
		}
		leave(l)
	}
	l.do(standingOK, "follow")
	if kept != 0 || !gone(l) {
		t.Errorf("a login stayed after %d steps, at the end: %v", kept, !gone(l))
	}

	// The run died: the record names a step and nobody holds the lock.
	r := l.record()
	r.State, r.Step, r.Target = stGating, "gate 1", rc2
	if err := l.s.save(r); err != nil {
		t.Fatal(err)
	}
	leave(l)
	l.do(standingIdle, "due")
	if l.is(stStopped, rc2, 3); !gone(l) {
		t.Error("the login of a run that died stays")
	}

	// The folder is no folder: the step is not green.
	l = newStandLab(t)
	l.cut(rc1, "one")
	l.begin()
	l.cut(rc2, "two")
	put(t, filepath.Join(l.s.memory, standingRunLogins), "x", 0o600)
	l.do(standingStopped, "follow")
	if r := l.is(stStopped, rc1, 1); !strings.Contains(r.Reason, "are not shredded") {
		t.Errorf("the reason does not say it: %s", r.Reason)
	}
}

var verifyRE = regexp.MustCompile(`release-candidate\.sh"? (?:verify|cut)`)

// Every workflow that verifies a candidate reads the images with the registry's own login: on the
// own runner github.token is the API token, which cannot read a package. The list is found, not kept.
func TestEveryCallerOfVerifyHasTheRegistryLogin(t *testing.T) {
	verifies, images, pulls := map[string]int{}, map[string]int{}, map[string]int{}
	for file, text := range workflowTexts(t) {
		called := strings.Contains(text, "\n  workflow_call:")
		for _, s := range stepsOf(text) {
			has := func(line string) bool {
				return strings.Contains(s.text+"\n", "\n          "+line+"\n") || strings.Contains(s.text, "\n          "+line+" #")
			}
			// The dry run of a cut has no login on purpose (its own comment says why).
			verify := verifyRE.MatchString(s.run) && !strings.Contains(s.run, "args+=(--dry-run)")
			image := strings.Contains(s.run, "gate-parent-job.sh image")
			pull := strings.Contains(s.run, "GATE_PULL_TOKEN=")
			if verify {
				verifies[file]++
				if !has("GHCR_USER: ${{ github.actor }}") || !has("GHCR_TOKEN: "+registryLine) {
					t.Errorf("%s, %s, %q verifies a candidate without the registry's login: GHCR_USER, and GHCR_TOKEN: %s", file, s.job, s.name, registryLine)
				}
			}
			if image {
				images[file]++
				if !has("GH_TOKEN: " + registryLine) {
					t.Errorf("%s, %s, %q pushes the images of the Job without the registry's login", file, s.job, s.name)
				}
			}
			if pull {
				pulls[file]++
				if !has("PULL_TOKEN: "+registryLine) || !strings.Contains(s.run, `GATE_PULL_TOKEN="$PULL_TOKEN"`) {
					t.Errorf("%s, %s, %q hands the Job another login than the registry's", file, s.job, s.name)
				}
			}
			if (verify || image || pull) && called && !strings.Contains(text, "\n      OWNCI_REGISTRY_TOKEN:") {
				t.Errorf("%s is called and does not declare OWNCI_REGISTRY_TOKEN: it receives none", file)
			}
		}
	}
	for _, f := range []string{standingWorkflow, "foundation-gate.yaml", flightWorkflow, "release-train.yaml", "cut-release-candidate.yaml"} {
		if verifies[f] == 0 {
			t.Errorf("the search finds no verify in %s", f)
		}
	}
	if images[standingWorkflow] != 2 || images["foundation-gate.yaml"] == 0 || pulls[standingWorkflow] != 2 || pulls["foundation-gate.yaml"] != 3 {
		t.Errorf("the search finds %v steps that push the images and %v that hand their login on", images, pulls)
	}
	if n := strings.Count(workflowText(t, standingWorkflow), "\n      OWNCI_REGISTRY_TOKEN: ${{ secrets.OWNCI_REGISTRY_TOKEN }}\n"); n != 2 {
		t.Errorf("%s passes the registry's login to %d of its 2 calls of the gate", standingWorkflow, n)
	}
}
