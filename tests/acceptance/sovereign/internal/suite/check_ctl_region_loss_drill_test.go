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

// lossTimes runs check CTL-G13 after the discovery step the name of the
// Sovereign comes from, and leaves that step out of the run.
func lossTimes(t *testing.T, kubectl kubectlFunc) *runner {
	t.Helper()
	r := runCheck(t, "none", regionLossTimesCheck{kubectl: kubectl}, &CheckContext{},
		&Step{Journey: "D0", ID: "D0.1", Status: Pass, Evidence: Evidence{"sovereignFQDN": "sovereign.example"}})
	r.run.Steps = r.run.Steps[1:]
	return r
}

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
	expired := strings.Replace(change(`"recovered"`, `"expired","reason":"the period ended"`), "10:06:41Z", "11:06:41Z", 1)
	for name, c := range map[string]struct {
		a, b   string // the answers of region-a and region-b
		steps  string // the status of each step
		want   string // a part of the check's reason
		status string
	}{
		"no drill":                 {"", "", "SKIP", regionLossNoDrill, Skip},
		"declared, never recorded": {lossDeclared, "", "SKIP", "not judged: a loss drill is declared and no region recorded it", Skip},
		"Git within the numbers, the rest not measured": {"", good, "PASS PASS SKIP SKIP SKIP", regionLossNotMeasured, Skip},
		"armed": {change(`"recovered"`, `"armed"`), "", "SKIP",
			`d1 is "armed" and measured nothing: it has not ended; its last write is of 2026-12-28T10:06:41Z`, Skip},
		"failed":  {"", change(`"recovered"`, `"failed","reason":"nothing was lost"`), "SKIP", `d1 is "failed" and measured nothing: nothing was lost`, Skip},
		"expired": {"", expired, "SKIP", `d1 is "expired" and measured nothing: the period ended`, Skip},
		"a newer drill that expired takes no failure away": {expired, change("10:06:40Z", "10:39:41Z"), "PASS FAIL SKIP SKIP SKIP",
			"accepted commits after 39m1s, more than 10m0s", Fail},
		"a newer drill that expired takes no result away": {expired, good, "PASS PASS SKIP SKIP SKIP", regionLossNotMeasured, Skip},
		"the newest measured record decides": {"", change("10:06:40Z", "10:39:41Z") + strings.ReplaceAll(good, "2026-12-28", "2026-12-29"),
			"PASS PASS SKIP SKIP SKIP", regionLossNotMeasured, Skip},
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
		r := lossTimes(t, f.kubectl)
		steps := []string{}
		for _, s := range r.run.Steps {
			steps = append(steps, s.Status)
		}
		if newer, _ := r.run.Steps[0].Evidence["newer_drill"].(string); len(steps) > 1 && (newer != "") != strings.HasPrefix(name, "a newer drill") {
			t.Errorf("%s: the evidence names the newer drill %q", name, newer)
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
	_, why, err := regionLossTimesCheck{kubectl: f.kubectl}.newest(context.Background(), []kube.Region{{ID: "region-a"}}, "sovereign.example")
	if err != nil || !strings.HasPrefix(why, "not judged: the run has 1 region(s)") || len(f.calls) != 0 {
		t.Errorf("want not judged and no call, got %q, %v and %v", why, err, f.calls)
	}
	gone := func(kube.Region, context.Context, io.Reader, ...string) ([]byte, error) {
		return nil, errors.New("no route")
	}
	r := lossTimes(t, gone)
	if got := r.run.Checks[0]; got.Status != Fail || !strings.Contains(got.Reason, "region region-a: reading the drills") {
		t.Errorf("want FAIL for a region that cannot be read, got %s %q", got.Status, got.Reason)
	}
}

// The check asks for the drills of the Sovereign of the run by its name, and
// without a name it fails and reads nothing.
func TestRegionLossTimesCheckReadsItsOwnSovereign(t *testing.T) {
	f := lossGood()
	lossTimes(t, f.kubectl)
	asked := 0
	for _, call := range f.calls {
		if strings.HasSuffix(call, regionLossDrills+" sh sovereign.example") {
			asked++
		}
	}
	if asked != 2 {
		t.Errorf("want both regions asked for sovereign.example, got %v", f.calls)
	}
	f = lossGood()
	r := runCheck(t, "none", regionLossTimesCheck{kubectl: f.kubectl}, &CheckContext{})
	if got := r.run.Checks[0]; got.Status != Fail || !strings.Contains(got.Reason, "did not learn the name of the Sovereign") || len(f.calls) != 0 {
		t.Errorf("want FAIL without a call, got %s %q and %v", got.Status, got.Reason, f.calls)
	}
}

// A region repository that cannot be read fails, whatever the other region holds.
func TestRegionLossTimesCheckFailsOnADamagedRepository(t *testing.T) {
	f := lossGood()
	f.drills = map[string]string{"region-a": "record " + lossRecord + "\n"}
	f.drillsErr = map[string]error{"region-b": errors.New("exit status 3: fatal: not a tree object")}
	r := lossTimes(t, f.kubectl)
	if got := r.run.Checks[0]; got.Status != Fail || !strings.Contains(got.Reason, "region region-b: reading the drills") {
		t.Errorf("want FAIL, got %s %q", got.Status, got.Reason)
	}
}

// lossRepository makes a bare repository as the Git server stores it, with a
// drill and its record under the path of each Sovereign.
func lossRepository(t *testing.T, repos, owner string, sovereigns ...string) string {
	t.Helper()
	work, bare := t.TempDir(), filepath.Join(repos, owner, "sovereign-regions.git")
	for _, fqdn := range sovereigns {
		dir := filepath.Join(work, "clusters", fqdn, "continuum")
		if err := os.MkdirAll(filepath.Join(dir, "drills", "d1"), 0o750); err != nil {
			t.Fatal(err)
		}
		for f, body := range map[string]string{"writer.yaml": "region: region-a\n", "drill.yaml": "name: d1\n",
			"drills/d1/region-b.json": strings.Replace(lossRecord, `"d1"`, `"`+fqdn+`"`, 1) + "\n"} {
			if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, args := range [][]string{
		{"init", "-q", work},
		{"-C", work, "add", "."},
		{"-C", work, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "x"},
		{"clone", "-q", "--bare", work, bare},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil { //nolint:gosec // G204: git, with arguments this test composes
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return bare
}

// The script reads this Sovereign's drills in the platform's own region
// repository, and ends with an error when it cannot read them.
func TestRegionLossDrillsScript(t *testing.T) {
	run := func(repos string) (string, error) {
		script := strings.Replace(regionLossDrills, "/data/git/gitea-repositories", repos, 1)
		out, err := exec.Command("sh", "-c", script, "sh", "sovereign.example").Output() //nolint:gosec // G204: the check's own script
		return string(out), err
	}
	want := lossDeclared + "record " + strings.Replace(lossRecord, `"d1"`, `"sovereign.example"`, 1) + "\n"
	repos := t.TempDir()
	bare := lossRepository(t, repos, "openova", "other.example", "sovereign.example", "sovereign.example.org")
	lossRepository(t, repos, "acme", "sovereign.example")
	if out, err := run(repos); err != nil || out != want {
		t.Errorf("want the drills of this Sovereign alone %q, got %q (%v)", want, out, err)
	}
	record, err := exec.Command("git", "--git-dir", bare, "rev-parse", "HEAD:clusters/sovereign.example/continuum/drills/d1/region-b.json").Output() //nolint:gosec // G204: this test's own repository
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(record))
	if err := os.Remove(filepath.Join(bare, "objects", id[:2], id[2:])); err != nil {
		t.Fatal(err)
	}
	if out, err := run(repos); err == nil {
		t.Errorf("a record that cannot be read gives no error: %q", out)
	}
	if err := os.RemoveAll(filepath.Join(bare, "objects")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bare, "objects"), 0o750); err != nil {
		t.Fatal(err)
	}
	if out, err := run(repos); err == nil {
		t.Errorf("a damaged repository gives no error: %q", out)
	}
	if out, err := run(t.TempDir()); err == nil {
		t.Errorf("a Git server without the region repository gives no error: %q", out)
	}
	repos = t.TempDir()
	lossRepository(t, repos, "openova")
	if out, err := run(repos); err != nil || out != "" {
		t.Errorf("want nothing from a repository without a drill, got %q (%v)", out, err)
	}
}
