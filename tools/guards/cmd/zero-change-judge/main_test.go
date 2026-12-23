package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	t0  = "2026-11-18T10:00:00Z"
	t1  = "2026-11-18T10:00:01Z"
	now = "2026-11-18T11:00:00Z"
)

// ran is the transcript of one finished step.
func ran(id, code string, lines ...string) string {
	text := "CLD-G12 begin " + id + " " + t0 + "\n"
	for _, l := range lines {
		text += "CLD-G12 line " + id + " " + l + "\n"
	}
	return text + "CLD-G12 end " + id + " " + code + " " + t1 + "\n"
}

const (
	noChange = "No changes. Your infrastructure matches the configuration."
	pair     = "CLD-G12 group r1 cloud-b\n"
)

func upToInit() string {
	return ran("copy", "0") + ran("regenerate", "0", "changed regions") + ran("init", "0")
}

func TestJudge(t *testing.T) {
	first := upToInit() + ran("plan", "0", noChange)
	for _, c := range []struct {
		name, text, status string
		steps              string // id=status of every step
		why                string // in the error of the last failed step
	}{
		{"one group without a change", first, pass, "copy=PASS regenerate=PASS init=PASS plan=PASS", ""},
		{"two groups without a change", pair + first + ran("init-r1", "0") + ran("plan-r1", "0", noChange), pass,
			"copy=PASS regenerate=PASS init=PASS plan=PASS init-r1=PASS plan-r1=PASS", ""},
		{"a group stated twice counts once", pair + pair + first + ran("init-r1", "0") + ran("plan-r1", "0", noChange), pass,
			"copy=PASS regenerate=PASS init=PASS plan=PASS init-r1=PASS plan-r1=PASS", ""},
		{"a stated group without a step", pair + first, fail,
			"copy=PASS regenerate=PASS init=PASS plan=PASS init-r1=FAIL", "the step did not start"},
		{"a stated group without a plan", pair + first + ran("init-r1", "0"), fail,
			"copy=PASS regenerate=PASS init=PASS plan=PASS init-r1=PASS plan-r1=FAIL", "the step did not start"},
		{"a change in the second group alone", pair + first + ran("init-r1", "0") + ran("plan-r1", "2", "Plan: 1 to add"), fail,
			"copy=PASS regenerate=PASS init=PASS plan=PASS init-r1=PASS plan-r1=FAIL", "the plan shows changes: Plan: 1 to add"},
		{"a change in the first group, the second still judged",
			pair + upToInit() + ran("plan", "2") + ran("init-r1", "0") + ran("plan-r1", "0", noChange), fail,
			"copy=PASS regenerate=PASS init=PASS plan=FAIL init-r1=PASS plan-r1=PASS", "the plan shows changes: no Plan line was printed"},
		{"a failed init of the first group ends that group",
			pair + ran("copy", "0") + ran("regenerate", "0") + ran("init", "1", "Error: x", "Error: y") + ran("init-r1", "0") + ran("plan-r1", "0", noChange), fail,
			"copy=PASS regenerate=PASS init=FAIL init-r1=PASS plan-r1=PASS", "exit code 1: Error: x; Error: y"},
		{"a failed regenerate ends every group", pair + ran("copy", "0") + ran("regenerate", "3"), fail,
			"copy=PASS regenerate=FAIL", "exit code 3: nothing was printed"},
		{"a failed copy ends every group", pair + ran("copy", "1", "holds no file"), fail, "copy=FAIL", "exit code 1: holds no file"},
		{"ends after a passing step", ran("copy", "0"), fail, "copy=PASS regenerate=FAIL", "the step did not start"},
		{"first step missing", ran("plan", "0", noChange), fail, "copy=FAIL", "the step did not start"},
		{"a plan that did not finish", upToInit() + "CLD-G12 begin plan " + t0 + "\nCLD-G12 line plan   # a will be created\n", fail,
			"copy=PASS regenerate=PASS init=PASS plan=FAIL", "the step did not finish:   # a will be created"},
		{"exit 0 without the line", upToInit() + ran("plan", "0", "nothing"), fail,
			"copy=PASS regenerate=PASS init=PASS plan=FAIL", "exited 0 without the line No changes."},
		{"the line with another exit code", upToInit() + ran("plan", "1", noChange), fail,
			"copy=PASS regenerate=PASS init=PASS plan=FAIL", "tofu plan exit code 1: no error was printed"},
		{"a code that is no number", ran("copy", "x"), fail, "copy=FAIL", "the step did not finish"},
		{"no step", "", fail, "reach=FAIL", "no step of the check ran: the transcript holds no step"},
		{"an abort and what was printed", "1\n2\n3\n4\n5\nkubectl: refused\nCLD-G12 abort no Pod\n", fail,
			"reach=FAIL", "no step of the check ran: no Pod; 2; 3; 4; 5; kubectl: refused"},
		{"a step the check does not know", "CLD-G12 begin other " + t0 + "\n", fail, "reach=FAIL", "holds no step"},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := judge(read(c.text), now)
			var got []string
			var why string
			for _, s := range res.Steps {
				got = append(got, s.ID+"="+s.Status)
				if s.Status == fail {
					why = s.Error
				}
				if (s.Status == fail) != (s.Error != "") {
					t.Errorf("step %s is %s with the error %q", s.ID, s.Status, s.Error)
				}
			}
			if res.Status != c.status || strings.Join(got, " ") != c.steps {
				t.Errorf("got %s: %v\nwant %s: %s", res.Status, got, c.status, c.steps)
			}
			if !strings.Contains(why, c.why) {
				t.Errorf("error %q does not hold %q", why, c.why)
			}
		})
	}
}

func TestStepFields(t *testing.T) {
	drift := `  # a.b["c"] differs outside OpenTofu: the state holds 192.0.2.1, the cloud 192.0.2.2`
	res := judge(read(pair+upToInit()+ran("plan", "2", drift, "Plan: 1 to add")+ran("init-r1", "0")+ran("plan-r1", "0", noChange)), now)
	keys, _ := res.Steps[1].Evidence["keys"].([]string)
	if len(keys) != 1 || keys[0] != "changed regions" {
		t.Errorf("keys of regenerate: %v", keys)
	}
	actions, _ := res.Steps[3].Evidence["actions"].([]string)
	if len(actions) != 1 || actions[0] != strings.TrimSpace(drift) {
		t.Errorf("actions of plan: %v", actions)
	}
	if s := res.Steps[5]; s.Evidence["provider"] != "cloud-b" || s.Evidence["plan"] != "No changes." ||
		s.Name != "tofu plan -detailed-exitcode shows no change, provider group r1 (cloud-b)" {
		t.Errorf("the second group's plan: %+v", s)
	}
	if s := res.Steps[0]; s.StartedAt != t0 || s.FinishedAt != t1 || s.DurationMS != 1000 {
		t.Errorf("times of copy: %+v", s)
	}
	bad := judge(read("CLD-G12 begin copy soon\nCLD-G12 end copy 1 "+t0+"\nCLD-G12 line copy "+strings.Repeat("é", 5000)+"\n"), now)
	if s := bad.Steps[0]; s.StartedAt != now || s.DurationMS != 0 || len([]rune(s.Error)) != maxError {
		t.Errorf("a stamp of another form, an end before the start or a long error: %s %d %d", s.StartedAt, s.DurationMS, len([]rune(s.Error)))
	}
}

func TestRunWritesTheResult(t *testing.T) {
	dir := t.TempDir()
	in, out := filepath.Join(dir, "transcript"), filepath.Join(dir, "result.json")
	at, err := time.Parse(stampLayout, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in, []byte(upToInit()+ran("plan", "2", `  # a["b"] <x> & y`)+"\xff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ in, inFile, inLog string }{
		{in, `"# a[\"b\"] <x> & y"`, "CLD-G12 plan       FAIL: the plan shows changes: no Plan line was printed\n    # a[\"b\"] <x> & y\nCLD-G12 FAIL\n"},
		{filepath.Join(dir, "absent"), "the transcript could not be read", "CLD-G12 reach      FAIL: no step of the check ran: the transcript could not be read"},
	} {
		var log bytes.Buffer
		if err := run([]string{c.in, out}, at, &log); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(out) // #nosec G304 -- a file of the test's own folder
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid(b) || !strings.Contains(string(b), c.inFile) || !strings.Contains(string(b), "\n  \"status\": \"FAIL\"") {
			t.Errorf("the result file:\n%s", b)
		}
		if !strings.Contains(log.String(), c.inLog) {
			t.Errorf("the log:\n%s", log.String())
		}
	}
	if err := run([]string{in, filepath.Join(dir, "absent", "r.json")}, at, &bytes.Buffer{}); err == nil {
		t.Error("a result that cannot be written is no error")
	}
}
