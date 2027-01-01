package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runTimeoutTest(t *testing.T, list string, args ...string) (int, string, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "push-run.txt")
	if err := os.WriteFile(p, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := runTimeout(append([]string{"-list", p}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

const timeoutList = "# runs\nci.yaml\nrelease-flight.yaml timeout=10h\nnightly.yml timeout=90m\n"

func TestTimeoutStatedForOneWorkflowOnly(t *testing.T) {
	for _, c := range []struct{ wf, event, want string }{
		{"release-flight.yaml", "workflow_dispatch", "10h"},
		{"release-flight.yaml", "push", "10h"},
		{"nightly.yml", "push", "90m"},
		{"ci.yaml", "push", "4h"},                  // a line that states none
		{"absent.yaml", "workflow_dispatch", "4h"}, // a workflow the list does not run
		{"release-flight.yaml", "pull_request", "4h"},
	} {
		code, out, _ := runTimeoutTest(t, timeoutList, "-workflow", c.wf, "-event-name", c.event, "-default", "4h")
		if code != 0 || out != c.want+"\n" {
			t.Errorf("%s %s: exit %d out %q, want %s", c.wf, c.event, code, out, c.want)
		}
	}
}

func TestTimeoutPullRequestDoesNotReadTheList(t *testing.T) {
	var out, errb bytes.Buffer
	code := runTimeout([]string{"-list", filepath.Join(t.TempDir(), "absent"), "-workflow", "release-flight.yaml", "-event-name", "pull_request", "-default", "4h"}, &out, &errb)
	if code != 0 || out.String() != "4h\n" {
		t.Fatalf("exit %d out %q err %q", code, out.String(), errb.String())
	}
}

// Every stated limit is refused at parse unless it is a whole number of s, m, h or d of at
// most maxTimeout (12h); the message names the line, the workflow and, above it, the bound.
func TestTimeoutBoundAndForm(t *testing.T) {
	const bound = "above the tool's bound of 12h"
	const form = "not a whole number followed by s, m, h or d"
	for _, c := range []struct{ v, want string }{
		{"12h", ""},
		{"720m", ""},
		{"43200s", ""},
		{"1h", ""},
		{"90m", ""},
		{"1s", ""},
		{"1000h", bound},
		{"999999d", bound},
		{"99999999999999999999h", bound}, // larger than an int64
		{"13h", bound},
		{"721m", bound},
		{"43201s", bound},
		{"1d", bound},
		{"0h", form},
		{"0", form},
		{"-1h", form},
		{"abc", form},
		{"1.5h", form},
		{"10", form},
		{"08h", form},
		{"1w", form},
		{"12H", form},
		{"", form},
	} {
		list := "ci.yaml\nrelease-flight.yaml timeout=" + c.v + "\n"
		code, out, errs := runTimeoutTest(t, list, "-workflow", "release-flight.yaml", "-event-name", "workflow_dispatch", "-default", "4h")
		if c.want == "" {
			if code != 0 || out != c.v+"\n" {
				t.Errorf("timeout=%s: exit %d out %q err %q, want it taken", c.v, code, out, errs)
			}
			continue
		}
		want := "run-workflow: push-run.txt line 2: timeout=" + c.v + " for release-flight.yaml: " + c.want
		if code != 2 || out != "" || !strings.HasPrefix(errs, want) {
			t.Errorf("timeout=%s: exit %d out %q err %q, want exit 2 and %q", c.v, code, out, errs, want)
		}
	}
}

func TestTimeoutRefusesABadLine(t *testing.T) {
	for _, c := range []struct{ list, want string }{
		{"release-flight.yaml retries=3\n", "push-run.txt line 1: \"release-flight.yaml retries=3\": a run line takes the workflow and at most one timeout="},
		{"release-flight.yaml timeout=1h timeout=2h\n", "push-run.txt line 1: \"release-flight.yaml timeout=1h timeout=2h\": a run line takes the workflow and at most one timeout="},
		{"release-flight.yaml # the flight\n", "at most one timeout="},
		// A workflow listed twice: neither line's limit is taken in silence.
		{"release-flight.yaml\nci.yaml\nrelease-flight.yaml timeout=10h\n", "push-run.txt line 3: release-flight.yaml is listed twice (lines 1 and 3)"},
		// Another workflow's bad line refuses this run too: the list is read whole, as the
		// publishes check reads it.
		{"other.yaml retries=3\nrelease-flight.yaml timeout=10h\n", "push-run.txt line 1"},
	} {
		code, out, errs := runTimeoutTest(t, c.list, "-workflow", "release-flight.yaml", "-event-name", "push", "-default", "4h")
		if code != 2 || out != "" || !strings.Contains(errs, c.want) {
			t.Errorf("%q: exit %d out %q err %q, want exit 2 and %q", c.list, code, out, errs, c.want)
		}
	}
	code, _, errs := runTimeoutTest(t, timeoutList, "-workflow", "ci.yaml", "-event-name", "push")
	if code != 2 || !strings.Contains(errs, "usage: ownci timeout") {
		t.Fatalf("no -default: exit %d err %q", code, errs)
	}
}

// The runner's own list parses, and every workflow it runs states no limit, so each keeps the
// machine's; only the flight and the gate (12h, flight_lists_test.go), the release train and the
// standing installation (12h, secrets_test.go) and the signing of everything a release lists (12h, below) state one.
func TestPushRunListKeepsTheMachinesLimit(t *testing.T) {
	f, err := os.Open("../push-run.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	l, err := parseRunList(f, "push-run.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.runs) == 0 {
		t.Fatal("push-run.txt runs no workflow")
	}
	resign := ""
	for _, r := range l.runs {
		if r.workflow == "release-key-resign.yaml" {
			resign = r.timeout
			continue
		}
		if r.workflow == flightWorkflow || r.workflow == gateWorkflow || r.workflow == "release-train.yaml" || r.workflow == standingWorkflow {
			continue
		}
		if r.timeout != "" {
			t.Errorf("push-run.txt line %d: %s states %s; this test says every listed workflow keeps the machine's limit", r.line, r.workflow, r.timeout)
		}
	}
	// 256 legs, 8 at once, do not end within the machine's 4 hours.
	if resign != "12h" {
		t.Errorf("push-run.txt gives release-key-resign.yaml the limit %q, want 12h", resign)
	}
}

// The limit reaches timeout(1) in run-workflow.sh from ownci timeout, in place of the machine's.
func TestRunWorkflowTakesTheWorkflowsLimit(t *testing.T) {
	b, err := os.ReadFile("../run-workflow.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{
		`wf_timeout="$(ownci timeout -list "$here/push-run.txt" -workflow "$wf" -event-name "$EVENT" -default "${OWNCI_WORKFLOW_TIMEOUT:-4h}")" || exit 2`,
		`timeout --kill-after=60 "$wf_timeout" \`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("run-workflow.sh lacks %s", want)
		}
	}
	if strings.Count(s, "timeout --kill-after") != 1 {
		t.Error("run-workflow.sh runs timeout(1) more than once or not at all")
	}
}
