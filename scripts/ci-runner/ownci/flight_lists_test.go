package main

import (
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	flightWorkflow = "release-flight.yaml"
	gateWorkflow   = gateOfAnInstallation
	nightWorkflow  = "release-night-end.yaml"
)

// The names that can wipe or reach a Sovereign: the mothership's key and the kubeconfigs of the
// parent and of the two regions, and the mailbox that gets the owner's sign-in code. Only the
// flight and the gate of an installation receive them, the removal of a night's installation the key
// alone, and the update of the standing installation the three kubeconfigs of that installation, from
// its own folder. It never gets the mothership's key.
var wipeCapable = []string{"ACCEPTANCE_KUBECONFIG_A", "ACCEPTANCE_KUBECONFIG_B", "ACCEPTANCE_OWNER_ADDRESS", "ACCEPTANCE_OWNER_MAILBOX", "ACCEPTANCE_PARENT_KUBECONFIG", "CATALYST_MOTHERSHIP_KEY"}

// What push-secrets.txt hands a dispatch of the flight, of the gate and of the standing one: exactly their named
// secrets, plus the two "*" names every workflow without a line of its own receives.
var flightAndGateSecrets = map[string]string{
	flightWorkflow:   "ACCEPTANCE_OWNER_ADDRESS ACCEPTANCE_PARENT_KUBECONFIG BASTION_HARBOR_ROBOT_TOKEN CATALYST_MOTHERSHIP_KEY GITHUB_TOKEN OWNCI_REGISTRY_TOKEN",
	gateWorkflow:     "ACCEPTANCE_KUBECONFIG_A ACCEPTANCE_KUBECONFIG_B ACCEPTANCE_OWNER_MAILBOX ACCEPTANCE_PARENT_KUBECONFIG BASTION_HARBOR_ROBOT_TOKEN GITHUB_TOKEN OWNCI_REGISTRY_TOKEN RELEASE_WRITER_KEY",
	nightWorkflow:    "CATALYST_MOTHERSHIP_KEY GITHUB_TOKEN OWNCI_REGISTRY_TOKEN",
	standingWorkflow: "ACCEPTANCE_KUBECONFIG_A ACCEPTANCE_KUBECONFIG_B ACCEPTANCE_PARENT_KUBECONFIG BASTION_HARBOR_ROBOT_TOKEN GITHUB_TOKEN OWNCI_REGISTRY_TOKEN RELEASE_WRITER_KEY",
}

func TestTheFlightAndTheGateArePlannedWithTheirNamedSecrets(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	all := func(string) bool { return true }
	for wf, want := range flightAndGateSecrets {
		plan, left, err := planSecrets(lines, wf, nil, all)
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
		// The standing installation: its three kubeconfigs alone, from the folder no flight fills.
		standing := l.workflow == standingWorkflow && strings.Contains(l.name, "_KUBECONFIG")
		night := l.workflow == nightWorkflow && l.name == "CATALYST_MOTHERSHIP_KEY"
		if l.workflow != flightWorkflow && l.workflow != gateWorkflow && !standing && !night {
			t.Errorf("push-secrets.txt gives %s to %q: only %s and %s may receive it", l.name, l.workflow, flightWorkflow, gateWorkflow)
		}
		if standing != strings.HasPrefix(l.file, "/dev/shm/ownci-train/standing/") {
			t.Errorf("push-secrets.txt reads %s of %s from %s: the folder standing is for %s, and it reads no other", l.name, l.workflow, l.file, standingWorkflow)
		}
		if !strings.HasPrefix(l.file, "/dev/shm/ownci-train/") {
			t.Errorf("push-secrets.txt reads %s of %s from %s: a wipe-capable secret is a file of one run under /dev/shm/ownci-train", l.name, l.workflow, l.file)
		}
		// The parent's login may be left out of part two of the gate, and the mailbox file out of a whole
		// run: nothing reads them there. The mailbox file reaches the flight as its address alone.
		want := map[string]string{gateWorkflow + " ACCEPTANCE_PARENT_KUBECONFIG": unlessPartTwo, gateWorkflow + " ACCEPTANCE_OWNER_MAILBOX": unlessWhole, flightWorkflow + " ACCEPTANCE_OWNER_ADDRESS": addressOnly}[l.workflow+" "+l.name]
		if l.workflow == flightWorkflow && strings.HasSuffix(l.file, "/owner-mailbox") != (l.mark == addressOnly) {
			t.Errorf("%s reads %s with the mark %q: the flight is handed the address of the mailbox file alone", l.name, l.file, l.mark)
		}
		if l.mark != want {
			t.Errorf("%s of %s carries the mark %q, want %q", l.name, l.workflow, l.mark, want)
		}
	}
}

// Through the command, with the list's lines of the two workflows and every file in a folder of
// the test: a dispatch with every file is planned with exactly the named secrets; with any one
// file missing or empty it is refused, by name, before a job starts (exit 2, "is missing"). The gate
// is dispatched as part one, the one that needs every file.
func TestTheFlightAndTheGateAreRefusedWhenAFileIsMissing(t *testing.T) {
	lines := readSecretsList(t, "push-secrets.txt")
	dir := t.TempDir()
	local := func(f string) string {
		return filepath.Join(dir, strings.ReplaceAll(strings.TrimPrefix(f, "/"), "/", "_"))
	}
	var list []string
	for _, l := range lines {
		if l.workflow == "*" || flightAndGateSecrets[l.workflow] != "" {
			list = append(list, strings.TrimSpace(l.workflow+" "+l.name+" "+local(l.file)+" "+l.mark))
		}
	}
	listFile := filepath.Join(dir, "push-secrets.txt")
	writeFile(t, listFile, strings.Join(list, "\n")+"\n")
	for _, l := range lines {
		writeFile(t, local(l.file), secretText(l.file))
	}
	event := filepath.Join(dir, "event.json")
	writeFile(t, event, `{"inputs":{"confirm_wipe":"","part":"one"}}`)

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
		plan, _, err := planSecrets(lines, wf, nil, func(string) bool { return true })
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
			writeFile(t, f, secretText(p.file))
		}
	}
}

// secretText is what a test writes for the secret of file: any text, but a whole mailbox for the
// gate's mailbox file, the one whose content is judged before a run starts.
func secretText(file string) string {
	if strings.HasSuffix(file, "/owner-mailbox") {
		return base64.StdEncoding.EncodeToString([]byte(`{"address":"gate@mail.test","imap":"mail.test:993","password":"p"}`))
	}
	return "x"
}

// Part two of a judgment is dispatched after part one has shredded the parent's login: it starts
// without that file, is not handed the secret when the file is there, and needs every other file.
// Part one, a whole run and any other value of the input need it.
func TestPartTwoOfTheGateNeedsNoLoginOfTheParent(t *testing.T) {
	const parent = "ACCEPTANCE_PARENT_KUBECONFIG"
	lines := readSecretsList(t, "push-secrets.txt")
	without := func(name string) func(string) bool {
		return func(f string) bool {
			for _, l := range lines {
				if l.workflow == gateWorkflow && l.name == name && l.file == f {
					return false
				}
			}
			return true
		}
	}
	want := strings.Replace(flightAndGateSecrets[gateWorkflow], parent+" ", "", 1)
	for _, gone := range []string{parent, ""} {
		plan, left, err := planSecrets(lines, gateWorkflow, inputs{"part": "two"}, without(gone))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(plannedNames(plan), " "); got != want || strings.Join(left, " ") != parent {
			t.Errorf("part two without %q receives %q and leaves %q; want %q", gone, got, left, want)
		}
	}
	for _, part := range []string{"", "one", "Two", "two "} {
		if _, _, err := planSecrets(lines, gateWorkflow, inputs{"part": part}, without(parent)); err == nil || !strings.HasSuffix(err.Error(), "/parent-kubeconfig is missing") {
			t.Errorf("part %q starts without the login of the parent: %v", part, err)
		}
	}
	for _, name := range strings.Fields(want) {
		if name == "GITHUB_TOKEN" || name == "OWNCI_REGISTRY_TOKEN" {
			continue // of the "*" lines
		}
		if _, _, err := planSecrets(lines, gateWorkflow, inputs{"part": "two"}, without(name)); err == nil {
			t.Errorf("part two starts without the file of %s", name)
		}
	}
	// Through the command, as run-workflow.sh calls it: the file is not there, and the run is told so.
	dir := t.TempDir()
	list, event := filepath.Join(dir, "push-secrets.txt"), filepath.Join(dir, "event.json")
	writeFile(t, list, gateWorkflow+" "+parent+" "+filepath.Join(dir, "gone")+" "+unlessPartTwo+"\n")
	for part, rc := range map[string]int{"two": 0, "one": 2} {
		writeFile(t, event, `{"inputs":{"part":"`+part+`"}}`)
		var out, errOut bytes.Buffer
		got := runSecrets([]string{"-file", list, "-workflow", gateWorkflow, "-event", event}, &out, &errOut)
		if got != rc || out.Len() != 0 || part == "two" && errOut.String() != "run-workflow: "+gateWorkflow+" runs as part two and is not handed "+parent+"\n" {
			t.Errorf("part %s without the file: exit %d, stdout %q, stderr %q; want exit %d", part, got, out.String(), errOut.String(), rc)
		}
	}
}

// A gate alone is a whole run: its dispatch names no part, and it starts without the mailbox file, which
// nothing in it reads. Either part needs the file, and so does a run whose event cannot be read. Every
// other file a whole run needs, the login of the parent too.
func TestAWholeRunOfTheGateNeedsNoMailboxFile(t *testing.T) {
	const box = "ACCEPTANCE_OWNER_MAILBOX"
	lines := readSecretsList(t, "push-secrets.txt")
	files := map[string]string{}
	for _, l := range lines {
		if l.workflow == gateWorkflow {
			files[l.name] = l.file
		}
	}
	without := func(name string) func(string) bool {
		return func(f string) bool { return f != files[name] }
	}
	want := strings.Replace(flightAndGateSecrets[gateWorkflow], box+" ", "", 1)
	for _, in := range []inputs{{"part": ""}, {}} {
		for _, gone := range []string{box, ""} {
			plan, left, err := planSecrets(lines, gateWorkflow, in, without(gone))
			if err != nil {
				t.Fatalf("a whole run %v without %q: %v", in, gone, err)
			}
			if got := strings.Join(plannedNames(plan), " "); got != want || strings.Join(left, " ") != box {
				t.Errorf("a whole run %v without %q receives %q and leaves %q; want %q", in, gone, got, left, want)
			}
		}
		for name := range files {
			if _, _, err := planSecrets(lines, gateWorkflow, in, without(name)); name != box && err == nil {
				t.Errorf("a whole run %v starts without the file of %s", in, name)
			}
		}
	}
	for _, in := range []inputs{{"part": "one"}, {"part": "two"}, {"part": " "}, {"part": "whole"}, nil} {
		if _, _, err := planSecrets(lines, gateWorkflow, in, without(box)); err == nil || !strings.HasSuffix(err.Error(), "/owner-mailbox is missing") {
			t.Errorf("a dispatch %v starts without the mailbox file: %v", in, err)
		}
	}
	// Through the command, as run-workflow.sh calls it.
	dir := t.TempDir()
	list, event := filepath.Join(dir, "push-secrets.txt"), filepath.Join(dir, "event.json")
	writeFile(t, list, gateWorkflow+" "+box+" "+filepath.Join(dir, "gone")+" "+unlessWhole+"\n")
	for text, rc := range map[string]int{`{"inputs":{"part":""}}`: 0, `{"inputs":{"part":"one"}}`: 2, `{"inputs":{"part":"two"}}`: 2, `no event`: 2} {
		writeFile(t, event, text)
		var out, errOut bytes.Buffer
		got := runSecrets([]string{"-file", list, "-workflow", gateWorkflow, "-event", event}, &out, &errOut)
		if got != rc || out.Len() != 0 || rc == 0 && errOut.String() != "run-workflow: "+gateWorkflow+" runs whole and is not handed "+box+"\n" {
			t.Errorf("%s without the file: exit %d, stdout %q, stderr %q; want exit %d", text, got, out.String(), errOut.String(), rc)
		}
	}
}

// The flight is told the address of the gate's mailbox and nothing else of its file, by the plan, by
// the command that reads it and by the lines of run-workflow.sh that hand it to act.
func TestTheFlightIsHandedTheAddressOfTheMailboxAlone(t *testing.T) {
	const doc = `{"address":"gate@mail.test","imap":"mail.test:993","password":"s3cret"}`
	dir := t.TempDir()
	box, list := filepath.Join(dir, "box"), filepath.Join(dir, "push-secrets.txt")
	writeFile(t, box, base64.StdEncoding.EncodeToString([]byte(doc))+"\n")
	writeFile(t, list, flightWorkflow+" ACCEPTANCE_OWNER_ADDRESS "+box+" address-only\n")
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		rc := runSecrets(args, &out, &errOut)
		return rc, out.String(), errOut.String()
	}
	if rc, out, errs := run("-file", list, "-workflow", flightWorkflow); rc != 0 || out != "ACCEPTANCE_OWNER_ADDRESS "+box+" address\n" || errs != "" {
		t.Errorf("the plan: exit %d, %q, %q", rc, out, errs)
	}
	if rc, out, errs := run("-address-of", box); rc != 0 || out != "gate@mail.test\n" || errs != "" {
		t.Errorf("the address: exit %d, %q, %q", rc, out, errs)
	}
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	// What part two of the gate would refuse a day later is refused here, of the flight and of either part of the gate.
	gateList := filepath.Join(dir, "gate.txt")
	writeFile(t, gateList, gateWorkflow+" ACCEPTANCE_OWNER_MAILBOX "+box+"\n")
	if rc, out, errs := run("-file", gateList, "-workflow", gateWorkflow); rc != 0 || out != "ACCEPTANCE_OWNER_MAILBOX "+box+"\n" || errs != "" {
		t.Errorf("the plan of the gate: exit %d, %q, %q", rc, out, errs)
	}
	full := func(address, imap, password string) string {
		return b64(`{"address":"` + address + `","imap":"` + imap + `","password":` + password + `}`)
	}
	const a, i, p = "gate@mail.test", "mail.test:993", `"s3cret"`
	for text, want := range map[string]string{
		"": "", doc: "is not base64", b64("s3cret"): "JSON", full(a, i, "7"): "JSON", b64(doc + doc): "JSON", b64(`{"address":7,"password":"s3cret"}`): "JSON",
		b64(`{"address":"gate@mail.test","imap":"mail.test:993","password":"s3cret","pass":"s3cret"}`): "JSON",
		b64(`{"imap":"mail.test:993","password":"s3cret"}`):                                            "no address", full("", i, p): "no address", full("s3cret", i, p): "no address",
		full(a+`\nX=s3cret`, i, p): "no address", full(a+" ", i, p): "no address",
		b64(`{"address":"gate@mail.test","imap":"mail.test:993"}`): "no password of one line", full(a, i, `""`): "no password of one line", full(a, i, `"s3cret\nx"`): "no password of one line",
		b64(`{"address":"gate@mail.test","password":"s3cret"}`): "no mail server", full(a, "mail.test", p): "no mail server", full(a, ":993", p): "no mail server",
		b64(`{"address":"gate@mail.test","imap":"mail.test:993","password":"s3cret","folder":"a\nb"}`): "not one line",
	} {
		writeFile(t, box, text)
		for _, args := range [][]string{{"-address-of", box}, {"-file", gateList, "-workflow", gateWorkflow}} {
			if rc, out, errs := run(args...); rc != 2 || out != "" || strings.Contains(errs, "s3cret") || strings.Contains(errs, "mail.test") || !strings.Contains(errs, box) || !strings.Contains(errs, want) {
				t.Errorf("%q with %s: exit %d, %q, %q; want a refusal (%s) that prints nothing of the file", text, args[0], rc, out, errs, want)
			}
		}
	}
	if _, err := parseSecrets(strings.NewReader(gateWorkflow+" NAME /c address-only\n"), "l"); err == nil || !strings.Contains(err.Error(), "only a line of "+flightWorkflow+" may") {
		t.Errorf("the mark on a line of the gate: %v", err)
	}

	// run-workflow.sh: its own loop over a plan, with a stand-in for ownci that prints the address.
	b, err := os.ReadFile("../run-workflow.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, loop, ok := strings.Cut(string(b), "\nwhile read -r name src how; do\n")
	loop, _, ok2 := strings.Cut(loop, "\ndone <<EOF\n")
	if !ok || !ok2 {
		t.Fatal("run-workflow.sh has no loop over the plan of its secrets")
	}
	writeFile(t, box, "whole-file")
	script := "set -eu\nsecret_flags= leak_pairs= token_src=-\nownci() { [ \"$1 $2 $3\" = \"secrets -address-of " + box + "\" ] || return 2; echo gate@mail.test; }\n" +
		"while read -r name src how; do\n" + loop + "\ndone <<EOF\nACCEPTANCE_OWNER_ADDRESS " + box + " address\nOTHER " + box + "\nEOF\n" +
		"echo \"$(printenv ACCEPTANCE_OWNER_ADDRESS) $(printenv OTHER)$secret_flags\"\n"
	got, err := exec.Command("/bin/sh", "-c", script).CombinedOutput() // #nosec G204 -- the loop of run-workflow.sh of this tree
	if want := "gate@mail.test whole-file -s ACCEPTANCE_OWNER_ADDRESS -s OTHER\n"; err != nil || string(got) != want {
		t.Errorf("run-workflow.sh hands over %q (%v), want %q", got, err, want)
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
