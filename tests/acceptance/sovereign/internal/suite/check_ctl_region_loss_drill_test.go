package suite

import (
	"context"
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

func TestRegionLossDrillStep(t *testing.T) {
	change := func(old, new string) string {
		if !strings.Contains(lossRecord, old) {
			t.Fatalf("the record holds no %s", old)
		}
		return lossDeclared + "record " + strings.Replace(lossRecord, old, new, 1) + "\n"
	}
	good := change("d1", "d1")
	for name, c := range map[string]struct {
		a, b string // the answers of region-a and region-b
		want string // a part of the reason
		not  string // what the reason must not say
	}{
		"no drill":                 {"", "", regionLossNoDrill, ""},
		"declared, never recorded": {lossDeclared, "", "is declared and no region recorded it", ""},
		"Git within the numbers, the rest not measured": {"", good, regionLossUnmeasured, "drill d1"},
		"armed":                     {change(`"recovered"`, `"armed"`), "", "d1 is armed and measured nothing", ""},
		"failed":                    {"", change(`"recovered"`, `"failed","reason":"nothing was lost"`), "d1 is failed and measured nothing: nothing was lost", ""},
		"the newest record decides": {strings.Replace(change(`"recovered"`, `"expired"`), "10:06:41Z", "11:06:41Z", 1), good, "is expired", ""},
		"an older copy on the returned region": {strings.Replace(change(`"recovered"`, `"armed"`), "10:06:41Z", "10:00:40Z", 1), good,
			regionLossUnmeasured, "armed"},
		"Git too late":                   {"", change("10:06:40Z", "10:10:41Z"), "accepted commits after 10m1s, more than 10m0s", ""},
		"no commit reached the survivor": {"", change(`"found":{"seq":3,"writtenAt":"2026-12-28T10:00:40Z"`, `"found":{"seq":0,"writtenAt":"0001-01-01T00:00:00Z"`), "the survivor holds none of the drill's commits", ""},
		"commits lost for 61 s":          {"", change(`"lostAt":"2026-12-28T10:01:00Z"`, `"lostAt":"2026-12-28T10:01:41Z"`), "up to 1m1s of commits are lost, more than 1m0s", ""},
		"accepted before the loss":       {"", change("10:06:40Z", "10:00:50Z"), "not in the order of a loss", ""},
		"no confirmed write":             {"", change(`{"seq":3`, `{"seq":0`), "not in the order of a loss", ""},
		"Git is not measured":            {"", change(`"git"`, `"other"`), "the record holds no times of Git", ""},
		"the script prints an error":     {"", "fatal: bad object\n", `printed "fatal: bad object", not a drill`, ""},
	} {
		f := lossGood()
		f.drills = map[string]string{"region-a": c.a, "region-b": c.b}
		ev := Evidence{}
		err := regionLossCheck{kubectl: f.kubectl}.drilled(context.Background(), []kube.Region{{ID: "region-a"}, {ID: "region-b"}}, ev)
		if err == nil {
			t.Errorf("%s: step 7 passes with services no drill measures", name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) || c.not != "" && strings.Contains(err.Error(), c.not) {
			t.Errorf("%s: want a reason with %q and without %q, got %q", name, c.want, c.not, err)
		}
		if name == "Git within the numbers, the rest not measured" {
			// Computed from the times; the record's own numbers say 1.
			if g, _ := ev["git"].(Evidence); g["recovery_seconds"] != 360.0 || g["data_loss_seconds"] != 20.0 {
				t.Errorf("want 360 s and 20 s, got %v", ev["git"])
			}
		}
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
