package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// runBlocks returns the text of every `run: |` block of a workflow's steps, in order.
func runBlocks(t *testing.T, workflow string) []string {
	t.Helper()
	b, err := os.ReadFile(workflow) // #nosec G304 -- a workflow of this repository
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		if line == "        run: |" {
			blocks, in = append(blocks, ""), true
			continue
		}
		text, deeper := strings.CutPrefix(line, "          ")
		in = in && (deeper || strings.TrimSpace(line) == "")
		if in {
			blocks[len(blocks)-1] += text + "\n"
		}
	}
	return blocks
}

// meshUpList runs the steps of test-mesh-hermetic.yaml that make or use the list of changed paths,
// in a checkout of the given commit whose scripts/local-pack.sh only keeps the list it is given,
// and returns the list that `local-pack.sh up --changed` gets.
func meshUpList(t *testing.T, origin, commit string, withCommands bool) string {
	t.Helper()
	dir := t.TempDir()
	work, temp := filepath.Join(dir, "work"), filepath.Join(dir, "temp")
	if err := os.MkdirAll(temp, 0o750); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "init", "--quiet", "-b", "main", work)
	mustGit(t, work, "remote", "add", "origin", origin)
	mustGit(t, work, "fetch", "--quiet", "--depth", "1", "origin", commit)
	mustGit(t, work, "checkout", "--quiet", "--detach", commit)
	writeFile(t, work, "scripts/local-pack.sh", `[ "$1" = up ] || exit 9
while [ "$#" -gt 0 ]; do [ "$1" != --changed ] || cp "$2" "$RUNNER_TEMP/up-list.txt"; shift; done
`)
	if withCommands {
		if err := os.MkdirAll(filepath.Join(work, "tools"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(repoRoot(t), "tools", "guards"), filepath.Join(work, "tools", "guards")); err != nil {
			t.Fatal(err)
		}
	}
	ran := 0
	for _, block := range runBlocks(t, filepath.Join(repoRoot(t), ".github", "workflows", "test-mesh-hermetic.yaml")) {
		if !strings.Contains(block, "changed-paths.txt") && !strings.Contains(block, "release-cut") {
			continue
		}
		ran++
		cmd := command(work, "bash", "-e", "-c", block)
		cmd.Env = append(os.Environ(), "RUNNER_TEMP="+temp, "GITHUB_WORKSPACE="+work, "COMMIT="+commit, "BRANCH=main", "GOFLAGS=-buildvcs=false")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("a step of test-mesh-hermetic.yaml: %v\n%s\n%s", err, block, out)
		}
	}
	list, err := os.ReadFile(filepath.Join(temp, "up-list.txt")) // #nosec G304 -- a file this test made
	if err != nil {
		t.Fatalf("no step gave local-pack.sh up a list (--changed); %d steps ran: %v", ran, err)
	}
	return string(list)
}

// packPlan is what the pack would install for a list of changed paths: one line for each chart of
// the local kit, TREE or published.
func packPlan(t *testing.T, changed string) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, dir, "kubeconfig", "")
	writeFile(t, dir, "changed-paths.txt", changed)
	cmd := command(repoRoot(t), "bash", filepath.Join(repoRoot(t), "scripts", "local-pack.sh"), "charts", "--changed", filepath.Join(dir, "changed-paths.txt"))
	cmd.Env = append(os.Environ(), "KUBECONFIG="+filepath.Join(dir, "kubeconfig"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("local-pack.sh charts --changed: %v\n%s", err, out)
	}
	return string(out)
}

// The mesh test installs the kit's slots of the commit under test, so it installs every chart that
// changed since the newest candidate from that commit too. Slot 08 grants the store paths that
// bp-keycloak of the same commit writes: with the published, older bp-keycloak the seed Job of
// Keycloak is refused and no region comes up.
func TestMeshUpTakesEveryChartSinceTheCandidateFromTheTree(t *testing.T) {
	t.Parallel()
	needTools(t, "bash", "kubectl", "yq")
	origin, work, _ := sinceFixture(t)
	writeFile(t, work, "platform/keycloak/chart/values.yaml", "readers: []\n")
	writeFile(t, work, "clusters/_template/bootstrap-kit/08-openbao.yaml", "birthReaders: []\n")
	head := commitAll(t, work, "a reader leaves the chart and the slot")
	mustGit(t, work, "push", "--quiet", "origin", "main:refs/heads/main")

	plan := packPlan(t, meshUpList(t, origin, head, true))
	for _, chart := range []string{"platform/cilium/chart", "platform/gateway-api/chart", "platform/keycloak/chart", "platform/kyverno-policies/chart"} {
		if !strings.Contains(plan, "TREE ./"+chart+" at the commit under test") {
			t.Errorf("%s is not taken from the tree:\n%s", chart, plan)
		}
	}
	// A chart that did not change is the published one.
	if !regexp.MustCompile(`(?m)^.*bp-gitea.*published oci://.*$`).MatchString(plan) {
		t.Errorf("bp-gitea did not change and is not taken as published:\n%s", plan)
	}
}

// A head without the commands still gives Up the two charts that the mesh test is about.
func TestMeshUpOfAnOlderHeadTakesCiliumAndGatewayAPI(t *testing.T) {
	t.Parallel()
	needTools(t, "bash")
	origin, _, base := sinceFixture(t)
	want := "platform/cilium/chart/Chart.yaml\nplatform/gateway-api/chart/Chart.yaml\n"
	if got := meshUpList(t, origin, base, false); got != want {
		t.Fatalf("the list is %q, want %q", got, want)
	}
}
