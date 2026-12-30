package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The image-tag freshness check (scripts/check-controller-image-tag-freshness.sh, run by
// check-controller-image-tag-freshness.yaml) judges the pin the next cut WILL USE: the workflow
// first writes the pins held on release/pending onto the tree with `release-cut pending-pins`,
// then the script compares each pin with the newest image. These tests run the two steps as the
// workflow runs them, on a scratch repository and a stand-in for `gh` (no network):
//
//	main stale, fresh pin held   -> pass, naming the held pin
//	main stale, nothing held     -> fail, as before release/pending existed
//	main stale, held pin stale   -> fail
//	release/pending unreadable   -> the pending step fails with its reason; the check never runs

const freshnessValues = "products/catalyst/chart/values.yaml"

// freshnessRepo is a work repository with four commits c1..c4 (the newest image is built from
// c4) and a values file whose pins all name c4 except images.catalystApi.tag, which names c1:
// three commits behind. held is the commit release/pending holds for that line ("" = no
// release/pending at all). It returns the work folder and the short commits c1..c4.
func freshnessRepo(t *testing.T, held int) (string, []string) {
	t.Helper()
	setGitEnv(t)
	_, work := scratchRemote(t)
	var short, full []string
	for i := 1; i <= 4; i++ {
		writeFile(t, work, "code.txt", fmt.Sprintf("commit %d\n", i))
		full = append(full, commitAll(t, work, fmt.Sprintf("c%d", i)))
		short = append(short, mustGit(t, work, "rev-parse", "--short=7", "HEAD"))
	}
	newest, stale := short[3], short[0]
	var b strings.Builder
	b.WriteString("controllers:\n")
	for _, c := range []string{"application", "environment", "organization", "useraccess"} {
		fmt.Fprintf(&b, "  %s:\n    image:\n      tag: %q\n", c, newest)
	}
	b.WriteString("images:\n")
	for _, k := range []string{"console", "admin"} {
		fmt.Fprintf(&b, "  %s:\n    tag: %q\n", k, newest)
	}
	fmt.Fprintf(&b, "  catalystApi:\n    tag: %q\n", stale)
	fmt.Fprintf(&b, "  catalystUi:\n    tag: %q\n", newest)
	fmt.Fprintf(&b, "  marketplaceTag: %q\n  orgTag: %q\n", newest, newest)
	writeFile(t, work, freshnessValues, b.String())
	commitAll(t, work, "values")
	mustGit(t, work, "push", "--quiet", "origin", "main")
	if held > 0 {
		line, err := json.Marshal(pin{
			Site:   freshnessValues,
			Key:    "images: > catalystApi: > tag: <v>",
			From:   fmt.Sprintf("    tag: %q", stale),
			Value:  fmt.Sprintf("    tag: %q", short[held-1]),
			Source: full[held-1],
			Time:   "2026-12-20T12:34:21Z",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := writePending(gitRepo{dir: work}, "origin", "", string(line)+"\n", "catalyst-api pin", false); err != nil {
			t.Fatal(err)
		}
	}
	return work, short
}

// runFreshness runs the workflow's two steps in work: `release-cut pending-pins -repo`, and,
// only when that step succeeds, the freshness script with MAX_LAG_COMMITS=1 and a `gh` that
// answers every package with one image built from newest.
func runFreshness(t *testing.T, work, newest string) (pendingCode int, pendingErr string, checkCode int, checkOut string) {
	t.Helper()
	pendingCode, _, pendingErr = runBuf("pending-pins", "-repo", work)
	if pendingCode != 0 {
		return pendingCode, pendingErr, -1, ""
	}
	bin := t.TempDir()
	versions := filepath.Join(bin, "versions.json")
	writeFile(t, bin, "versions.json", fmt.Sprintf(
		`[{"created_at":"2026-12-01T00:00:00Z","metadata":{"package_type":"container","container":{"tags":[%q]}}}]`, newest))
	writeFile(t, bin, "gh", "#!/bin/sh\ncat \"$FAKE_GH_VERSIONS\"\n")
	if err := os.Chmod(filepath.Join(bin, "gh"), 0o700); err != nil { //nolint:gosec // G302: the stand-in gh the check runs, so executable
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(t), "scripts", "check-controller-image-tag-freshness.sh")) //nolint:gosec // G204: the repository's own check script, a fixed path
	cmd.Dir = work
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_GH_VERSIONS="+versions,
		"GH_TOKEN=test",
		"MAX_LAG_COMMITS=1",
		"VALUES_YAML="+freshnessValues,
		"GHCR_ORG=openova-io",
		"SKIP_GHCR=",
	)
	out, err := cmd.CombinedOutput()
	checkCode = 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("run the freshness check: %v\n%s", err, out)
		}
		checkCode = exit.ExitCode()
	}
	return pendingCode, pendingErr, checkCode, string(out)
}

func TestFreshnessJudgesThePinTheCutWillUse(t *testing.T) {
	needTools(t, "git", "bash", "python3", "awk")

	t.Run("main stale, fresh pin held: pass naming the held pin", func(t *testing.T) {
		work, c := freshnessRepo(t, 4)
		pCode, pErr, code, out := runFreshness(t, work, c[3])
		if pCode != 0 || code != 0 {
			t.Fatalf("pending-pins %d (%s), check %d, want 0 and 0:\n%s", pCode, pErr, code, out)
		}
		for _, want := range []string{
			"Pins held on release/pending",
			fmt.Sprintf("-    tag: %q", c[0]),
			fmt.Sprintf("+    tag: %q", c[3]),
			fmt.Sprintf("OK         catalyst-api:%s (lag=0", c[3]),
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
	})

	t.Run("main stale, nothing held: fail as before", func(t *testing.T) {
		work, c := freshnessRepo(t, 0)
		pCode, pErr, code, out := runFreshness(t, work, c[3])
		if pCode != 0 || code != 1 {
			t.Fatalf("pending-pins %d (%s), check %d, want 0 and 1:\n%s", pCode, pErr, code, out)
		}
		want := fmt.Sprintf("catalyst-api: pinned %s is 3 commits behind latest GHCR %s (threshold: 1)", c[0], c[3])
		if !strings.Contains(out, want) || strings.Contains(out, "Pins held on release/pending") {
			t.Errorf("output lacks %q or names a held pin:\n%s", want, out)
		}
	})

	t.Run("main stale, held pin itself stale: fail on the held pin", func(t *testing.T) {
		work, c := freshnessRepo(t, 2)
		pCode, pErr, code, out := runFreshness(t, work, c[3])
		if pCode != 0 || code != 1 {
			t.Fatalf("pending-pins %d (%s), check %d, want 0 and 1:\n%s", pCode, pErr, code, out)
		}
		want := fmt.Sprintf("catalyst-api: pinned %s is 2 commits behind latest GHCR %s (threshold: 1)", c[1], c[3])
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	})

	t.Run("release/pending unreadable: fail with the reason, never a silent pass", func(t *testing.T) {
		work, c := freshnessRepo(t, 4)
		mustGit(t, work, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
		pCode, pErr, code, out := runFreshness(t, work, c[3])
		if pCode != 2 || code != -1 {
			t.Fatalf("pending-pins %d, check %d (want 2, check not run):\n%s\n%s", pCode, code, pErr, out)
		}
		if !strings.Contains(pErr, "release-cut pending-pins:") || !strings.Contains(pErr, "gone.git") {
			t.Errorf("the pending step does not name its reason: %q", pErr)
		}
	})
}

// The workflow runs the pending step before the check, and runs again when release-cut changes.
func TestFreshnessWorkflowAppliesThePendingPinsFirst(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "check-controller-image-tag-freshness.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	wf := string(b)
	pending := strings.Index(wf, `"$RUNNER_TEMP/release-cut" pending-pins -repo "$GITHUB_WORKSPACE"`)
	check := strings.Index(wf, "run: bash scripts/check-controller-image-tag-freshness.sh")
	if pending < 0 || check < 0 || pending > check {
		t.Errorf("the workflow must run release-cut pending-pins before the freshness script (at %d and %d)", pending, check)
	}
	if n := strings.Count(wf, "- 'tools/guards/cmd/release-cut/**'"); n != 2 {
		t.Errorf("release-cut is in %d of the workflow's two path lists, want 2", n)
	}
}
