package suite

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// lossRecord is a drill in which region-a was lost at 10:01:00, 20 s after its
// last confirmed write, and region-b accepted commits at 10:06:40.
const lossRecord = `{"drill":"d1","lostRegion":"region-a","measuredBy":"region-b","phase":"recovered","armedAt":"2026-12-28T10:00:00Z",` +
	`"seq":5,"writtenAt":"2026-12-28T10:06:41Z","services":{"git":{"lastAcknowledged":{"seq":3,"writtenAt":"2026-12-28T10:00:40Z"},` +
	`"lostAt":"2026-12-28T10:01:00Z","found":{"seq":3,"writtenAt":"2026-12-28T10:00:40Z"},"firstAcceptedAt":"2026-12-28T10:06:40Z",` +
	`"recoverySeconds":1,"lostWrites":0,"dataLossSeconds":1}}}`

const lossDeclared = "declared clusters/sovereign.example/continuum/drill.yaml\n"

func TestRegionLossTimesCheck(t *testing.T) {
	if _, ok := registry[regionLossTimesID]; !ok || regionLossTimesID != "CTL-G13" {
		t.Fatalf("check %s is not registered", regionLossTimesID)
	}
	change := func(old, new string) string {
		if !strings.Contains(lossRecord, old) {
			t.Fatalf("the record holds no %s", old)
		}
		return lossDeclared + "record " + strings.Replace(lossRecord, old, new, 1) + "\n"
	}
	good := change("d1", "d1")
	for name, c := range map[string]struct {
		a, b   string // the answers of region-a and region-b
		steps  string // the status of each step
		want   string // a part of the check's reason
		status string
	}{
		"no drill":                 {"", "", "SKIP", regionLossNoDrill, Skip},
		"declared, never recorded": {lossDeclared, "", "SKIP", "not judged: a loss drill is declared and no region recorded it", Skip},
		"Git within the numbers, the rest not measured": {"", good, "PASS PASS SKIP SKIP SKIP", regionLossNotMeasured, Skip},
		"armed":                     {change(`"recovered"`, `"armed"`), "", "SKIP", `d1 is "armed" and measured nothing`, Skip},
		"failed":                    {"", change(`"recovered"`, `"failed","reason":"nothing was lost"`), "SKIP", `d1 is "failed" and measured nothing: nothing was lost`, Skip},
		"the newest record decides": {strings.Replace(change(`"recovered"`, `"expired"`), "10:06:41Z", "11:06:41Z", 1), good, "SKIP", `is "expired"`, Skip},
		"an older copy on the returned region": {strings.Replace(change(`"recovered"`, `"armed"`), "10:06:41Z", "10:00:40Z", 1), good,
			"PASS PASS SKIP SKIP SKIP", regionLossNotMeasured, Skip},
		"Git at the limit": {"", change("10:06:40Z", "10:10:40Z"), "PASS PASS SKIP SKIP SKIP", regionLossNotMeasured, Skip},
		"Git too late":     {"", change("10:06:40Z", "10:10:41Z"), "PASS FAIL SKIP SKIP SKIP", "accepted commits after 10m1s, more than 10m0s", Fail},
		"no commit reached the survivor": {"", change(`"found":{"seq":3,"writtenAt":"2026-12-28T10:00:40Z"`, `"found":{"seq":0,"writtenAt":"0001-01-01T00:00:00Z"`),
			"PASS FAIL SKIP SKIP SKIP", "the survivor holds none of the drill's commits", Fail},
		"commits lost for 61 s": {"", change(`"lostAt":"2026-12-28T10:01:00Z"`, `"lostAt":"2026-12-28T10:01:41Z"`),
			"PASS FAIL SKIP SKIP SKIP", "up to 1m1s of commits are lost, more than 1m0s", Fail},
		"accepted before the loss":   {"", change("10:06:40Z", "10:00:50Z"), "PASS FAIL SKIP SKIP SKIP", "not in the order of a loss", Fail},
		"no confirmed write":         {"", change(`{"seq":3`, `{"seq":0`), "PASS FAIL SKIP SKIP SKIP", "not in the order of a loss", Fail},
		"Git is not measured":        {"", change(`"git"`, `"other"`), "PASS FAIL SKIP SKIP SKIP", "the record holds no times of Git", Fail},
		"the record does not parse":  {"", "record {\n", "FAIL", "region region-b: a drill's record does not parse", Fail},
		"the script prints an error": {"", "fatal: bad object\n", "FAIL", `printed "fatal: bad object", not a drill`, Fail},
	} {
		f := lossGood()
		f.drills = map[string]string{"region-a": c.a, "region-b": c.b}
		r := runCheck(t, "none", regionLossTimesCheck{kubectl: f.kubectl}, &CheckContext{})
		steps := []string{}
		for _, s := range r.run.Steps {
			steps = append(steps, s.Status)
		}
		got := r.run.Checks[0]
		if strings.Join(steps, " ") != c.steps || got.Status != c.status || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: want the steps %s, the check %s and a reason with %q, got %v, %s, %q", name, c.steps, c.status, c.want, steps, got.Status, got.Reason)
		}
		if got.Status == Pass {
			t.Errorf("%s: the check passes with services no drill measures", name)
		}
		if name == "Git within the numbers, the rest not measured" {
			// Computed from the times; the record's own numbers say 1.
			if g, _ := r.run.Steps[1].Evidence["git"].(Evidence); g["recovery_seconds"] != 360.0 || g["data_loss_seconds"] != 20.0 {
				t.Errorf("want 360 s and 20 s, got %v", r.run.Steps[1].Evidence)
			}
		}
	}
}

// Without a surviving region there is nothing to judge, and nothing is read; a
// region that cannot be read fails.
func TestRegionLossTimesCheckNeedsEveryRegion(t *testing.T) {
	f := lossGood()
	_, why, err := regionLossTimesCheck{kubectl: f.kubectl}.newest(context.Background(), []kube.Region{{ID: "region-a"}})
	if err != nil || !strings.HasPrefix(why, "not judged: the run has 1 region(s)") || len(f.calls) != 0 {
		t.Errorf("want not judged and no call, got %q, %v and %v", why, err, f.calls)
	}
	gone := func(kube.Region, context.Context, io.Reader, ...string) ([]byte, error) {
		return nil, errors.New("no route")
	}
	r := runCheck(t, "none", regionLossTimesCheck{kubectl: gone}, &CheckContext{})
	if got := r.run.Checks[0]; got.Status != Fail || !strings.Contains(got.Reason, "region region-a: reading the drills") {
		t.Errorf("want FAIL for a region that cannot be read, got %s %q", got.Status, got.Reason)
	}
}

// The script reads a bare repository as the Git server stores it.
func TestRegionLossDrillsScript(t *testing.T) {
	root := t.TempDir()
	work, bare := filepath.Join(root, "work"), filepath.Join(root, "repos", "openova", "sovereign-regions.git")
	dir := filepath.Join(work, "clusters", "sovereign.example", "continuum")
	if err := os.MkdirAll(filepath.Join(dir, "drills", "d1"), 0o750); err != nil {
		t.Fatal(err)
	}
	for f, body := range map[string]string{"writer.yaml": "region: region-a\n", "drill.yaml": "name: d1\n", "drills/d1/region-b.json": lossRecord + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q", work},
		{"-C", work, "add", "."},
		{"-C", work, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "x"},
		{"clone", "-q", "--bare", work, bare},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil { //nolint:gosec // G204: git, with arguments this test composes
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	script := strings.Replace(regionLossDrills, "/data/git/gitea-repositories", filepath.Join(root, "repos"), 1)
	out, err := exec.Command("sh", "-c", script).CombinedOutput() //nolint:gosec // G204: the check's own script
	if want := lossDeclared + "record " + lossRecord + "\n"; err != nil || string(out) != want {
		t.Errorf("want %q, got %q (%v)", want, out, err)
	}
}
