package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	flightWorkflow = "release-flight.yaml"
	gateWorkflow   = "release-gate.yaml"
)

// The names that can wipe or reach a Sovereign: the mothership's key and the kubeconfigs of the
// parent and of the two regions, and the mailbox that gets the owner's sign-in code. Only the
// flight and the gate of an installation receive them.
var wipeCapable = []string{"ACCEPTANCE_KUBECONFIG_A", "ACCEPTANCE_KUBECONFIG_B", "ACCEPTANCE_OWNER_MAILBOX", "ACCEPTANCE_PARENT_KUBECONFIG", "CATALYST_MOTHERSHIP_KEY"}

// What push-secrets.txt hands a dispatch of the flight and of the gate: exactly their named
// secrets, plus the two "*" names every workflow without a line of its own receives.
var flightAndGateSecrets = map[string]string{
	flightWorkflow: "ACCEPTANCE_OWNER_MAILBOX ACCEPTANCE_PARENT_KUBECONFIG BASTION_HARBOR_ROBOT_TOKEN CATALYST_MOTHERSHIP_KEY GITHUB_TOKEN OWNCI_REGISTRY_TOKEN",
	gateWorkflow:   "ACCEPTANCE_KUBECONFIG_A ACCEPTANCE_KUBECONFIG_B ACCEPTANCE_OWNER_MAILBOX ACCEPTANCE_PARENT_KUBECONFIG BASTION_HARBOR_ROBOT_TOKEN GITHUB_TOKEN OWNCI_REGISTRY_TOKEN RELEASE_WRITER_KEY",
}

func TestTheFlightAndTheGateArePlannedWithTheirNamedSecrets(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	all := func(string) bool { return true }
	for wf, want := range flightAndGateSecrets {
		plan, left, err := planSecrets(lines, wf, false, all)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(plannedNames(plan), " "); got != want || len(left) != 0 {
			t.Errorf("a dispatch of %s receives %q, leaves %q; want %q and nothing left", wf, got, left, want)
		}
	}
}

// A wipe-capable name is on no "*" line and on the lines of no other workflow, and its file is one
// of a run in memory (/dev/shm), never a file on a disk of the machine.
func TestAWipeCapableSecretGoesToTheFlightAndTheGateOnly(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	held := map[string]bool{}
	for _, n := range wipeCapable {
		held[n] = true
	}
	for _, l := range lines {
		if !held[l.name] {
			continue
		}
		if l.workflow != flightWorkflow && l.workflow != gateWorkflow {
			t.Errorf("push-secrets.txt gives %s to %q: only %s and %s may receive it", l.name, l.workflow, flightWorkflow, gateWorkflow)
		}
		if !strings.HasPrefix(l.file, "/dev/shm/ownci-train/") {
			t.Errorf("push-secrets.txt reads %s of %s from %s: a wipe-capable secret is a file of one run under /dev/shm/ownci-train", l.name, l.workflow, l.file)
		}
		if l.unlessDryRun {
			t.Errorf("%s of %s carries unless-dry-run", l.name, l.workflow)
		}
	}
}

// Through the command, with the list's lines of the two workflows and every file in a folder of
// the test: a dispatch with every file is planned with exactly the named secrets; with any one
// file missing or empty it is refused, by name, before a job starts (exit 2, "is missing").
func TestTheFlightAndTheGateAreRefusedWhenAFileIsMissing(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	dir := t.TempDir()
	local := func(f string) string {
		return filepath.Join(dir, strings.ReplaceAll(strings.TrimPrefix(f, "/"), "/", "_"))
	}
	var list []string
	for _, l := range lines {
		if l.workflow == "*" || l.workflow == flightWorkflow || l.workflow == gateWorkflow {
			list = append(list, l.workflow+" "+l.name+" "+local(l.file))
		}
	}
	listFile := filepath.Join(dir, "push-secrets.txt")
	writeFile(t, listFile, strings.Join(list, "\n")+"\n")
	for _, l := range lines {
		writeFile(t, local(l.file), "x")
	}
	event := filepath.Join(dir, "event.json")
	writeFile(t, event, `{"inputs":{"confirm_wipe":""}}`)

	run := func(wf string) (int, string, string) {
		var out, errOut bytes.Buffer
		rc := runSecrets([]string{"-file", listFile, "-workflow", wf, "-event", event}, &out, &errOut)
		return rc, out.String(), errOut.String()
	}
	for wf, want := range flightAndGateSecrets {
		rc, out, errs := run(wf)
		if rc != 0 {
			t.Fatalf("%s with every file: exit %d, %s", wf, rc, errs)
		}
		var names []string
		for _, ln := range strings.Split(strings.TrimSpace(out), "\n") {
			names = append(names, strings.Fields(ln)[0])
		}
		if got := strings.Join(plannedNames(toPlanned(names)), " "); got != want {
			t.Errorf("%s with every file receives %q, want %q", wf, got, want)
		}
		plan, _, err := planSecrets(lines, wf, false, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range plan {
			if p.name == "GITHUB_TOKEN" {
				continue // run-workflow.sh reads the API token's file itself
			}
			f := local(p.file)
			for _, absent := range []bool{true, false} {
				if absent {
					if err := os.Remove(f); err != nil {
						t.Fatal(err)
					}
				} else {
					writeFile(t, f, "")
				}
				rc, out, errs := run(wf)
				msg := "run-workflow: the secret " + p.name + " of " + wf + ": " + f + " is missing\n"
				if rc != 2 || errs != msg || out != "" {
					t.Errorf("%s without %s (removed %v): exit %d, stderr %q, stdout %q; want exit 2 and %q", wf, p.name, absent, rc, errs, out, msg)
				}
			}
			writeFile(t, f, "x")
		}
	}
}

func toPlanned(names []string) []plannedSecret {
	var p []plannedSecret
	for _, n := range names {
		p = append(p, plannedSecret{name: n})
	}
	return p
}

// Both run on a push-mode dispatch (push-run.txt) with at most 12 hours: past its limit a run is
// killed whole and its last job, which shreds the keys of the run, would not start.
func TestTheFlightAndTheGateRunWithinTwelveHours(t *testing.T) {
	f, err := os.Open("../push-run.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	l, err := parseRunList(f, "push-run.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, r := range l.runs {
		got[r.workflow] = append(got[r.workflow], r.timeout)
	}
	for _, wf := range []string{flightWorkflow, gateWorkflow} {
		if g := strings.Join(got[wf], " "); g != "12h" {
			t.Errorf("push-run.txt states %q for %s, want one run line stating 12h", g, wf)
		}
	}
}

// The flight receives the public SSH key of its fire body as a variable; the gate needs none.
func TestTheFlightsVariables(t *testing.T) {
	b, err := os.ReadFile("../push-vars.txt")
	if err != nil {
		t.Fatal(err)
	}
	lines, err := parseVarsList(bytes.NewReader(b), "push-vars.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, l := range lines {
		got[l.workflow] = append(got[l.workflow], l.name)
	}
	if g := strings.Join(got[flightWorkflow], " "); g != "TRAIN_SSH_PUBLIC_KEY" {
		t.Errorf("push-vars.txt gives %s %q, want TRAIN_SSH_PUBLIC_KEY", flightWorkflow, g)
	}
	if g := got[gateWorkflow]; len(g) != 0 {
		t.Errorf("push-vars.txt gives %s %q, want none", gateWorkflow, g)
	}
}
