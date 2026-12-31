package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fixture is a file that holds places a ratchet counts, and its entry in the
// ratchet's baseline.
type fixture struct {
	ratchet string
	file    string
	head    string // the first lines of the file
	comment string // the start of a comment line, or of a line that never counts
	place   string // one place; %d is its number
	entry   func(t *testing.T, root string, places int)
	slack   string // the entry in the slack line
}

// text is the file with the places given, each at a distance from the next, so
// that two changes of two places do not touch neighbouring lines.
func (f fixture) text(places ...int) string {
	var b strings.Builder
	b.WriteString(f.head)
	for i := 1; i <= 4; i++ {
		for n := 1; n <= 8; n++ {
			fmt.Fprintf(&b, "%s filler %d.%d\n", f.comment, i, n)
		}
		if slices.Contains(places, i) {
			b.WriteString(strings.ReplaceAll(f.place, "%d", strconv.Itoa(i)) + "\n")
		}
	}
	return b.String()
}

const (
	goHead     = "package handlers\n"
	services   = "core/services/domain/handlers/"
	apiHandler = "products/catalyst/bootstrap/api/internal/handler"
	c9         = "docs/contracts/C9-mutating-routes.yaml"
)

// counts adds places to counts.<metric>.<path> of a guard baseline.
func counts(file, metric, path string) func(*testing.T, string, int) {
	return func(t *testing.T, root string, places int) {
		t.Helper()
		editJSON(t, root, file, func(doc map[string]any) {
			of := doc["counts"].(map[string]any)[metric].(map[string]any)
			old, _ := of[path].(float64)
			of[path] = int(old) + places
		})
	}
}

// allowed adds an entry to the allow list of a baseline that counts per rule.
func allowed(file, path, rule string) func(*testing.T, string, int) {
	return func(t *testing.T, root string, places int) {
		t.Helper()
		editJSON(t, root, file, func(doc map[string]any) {
			doc["allow"] = append(doc["allow"].([]any), map[string]any{
				"path": path, "rule": rule, "count": places, "owner": "#1", "reason": "a fixture of the test"})
		})
	}
}

func editJSON(t *testing.T, root, file string, change func(map[string]any)) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(get(t, root, file)), &doc); err != nil {
		t.Fatal(err)
	}
	change(doc)
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, file, string(b)+"\n")
}

// one is a fixture whose entry is one count of a guard baseline.
func one(ratchet, baseline, metric, file, head, comment, place string) fixture {
	return fixture{ratchet: ratchet, file: file, head: head, comment: comment, place: place,
		entry: counts("scripts/baselines/"+baseline, metric, file), slack: metric + ": " + file}
}

func fixtures() []fixture {
	api := fixture{ratchet: "check-api-structure", file: apiHandler + "/ratchet_fixture.go", head: "package handler\n",
		comment: "//", place: "func (h *Handler) ratchetFixture%d() {}", slack: "handler_methods: " + apiHandler}
	api.entry = func(t *testing.T, root string, places int) {
		t.Helper()
		const file = "scripts/baselines/api-structure.json"
		counts(file, "handler_files", api.file)(t, root, 1)
		counts(file, "handler_methods", apiHandler)(t, root, places)
		counts(file, "handler_lines", apiHandler)(t, root, strings.Count(get(t, root, api.file), "\n"))
	}
	model := fixture{ratchet: "check-service-model", file: "core/controllers/ratchet_fixture.go", head: "package controllers\n",
		comment: "//", place: `var ratchetFixture%d = "bp-fixture"`, slack: "G4.bp-literal-lines-controllers"}
	model.entry = func(t *testing.T, root string, places int) {
		t.Helper()
		const file = "scripts/service-model-baseline.yaml"
		line := regexp.MustCompile(`(?m)^(\s*G4\.bp-literal-lines-controllers: )(\d+)$`)
		m := line.FindStringSubmatch(get(t, root, file))
		if m == nil {
			t.Fatalf("%s has no line of the metric", file)
		}
		n, err := strconv.Atoi(m[2])
		if err != nil {
			t.Fatal(err)
		}
		put(t, root, file, line.ReplaceAllString(get(t, root, file), "${1}"+strconv.Itoa(n+places)))
	}
	network := fixture{ratchet: "check-network-guards", file: "platform/ratchet/policies.yaml", comment: "#",
		place: "---\nkind: NetworkPolicy", slack: "G2: platform/ratchet/policies.yaml"}
	network.entry = func(t *testing.T, root string, places int) {
		t.Helper()
		const file = "scripts/network-guards-baseline.tsv"
		lines := strings.Split(strings.TrimSpace(get(t, root, file)), "\n")
		lines = slices.DeleteFunc(lines, func(s string) bool { return s == "" })
		lines = append(lines, fmt.Sprintf("G2\t%s\t%d", network.file, places))
		slices.Sort(lines)
		put(t, root, file, strings.Join(lines, "\n")+"\n")
	}
	// The literal is an installation's name, put together here so that this file holds none.
	// The guard reads every file of its tree, about 20 seconds here, so it gets a tree of its own
	// in the folder literals/, with an empty register.
	literals := fixture{ratchet: "installation-literals", file: "literals/docs/ratchet-fixture.md", comment: "-",
		place: "- place %d names " + "h" + "w999", slack: "docs/ratchet-fixture.md"}
	literals.entry = func(t *testing.T, root string, places int) {
		t.Helper()
		const of = "literals/tools/guards/cmd/installation-literals/"
		put(t, root, of+"register.yaml", "# No entry.\n")
		put(t, root, of+"baseline.yaml", fmt.Sprintf("%q: %d\n", literals.slack, places))
	}
	// Three routes of a component whose entries only the table states, kept apart by routes
	// that change no cluster.
	const row = `  - {component: marketplace-api, method: POST, path: "/ratchet/%d", today: K, writeClass: external, operation: "", disposition: keep, batch: "-", package: SOV, done: false}`
	routes := fixture{ratchet: "mutating-routes", file: c9, place: row, slack: "open_cluster_writers: " + c9,
		entry: counts("scripts/baselines/mutating-routes.json", "open_cluster_writers", c9)}
	secret := "platform/harbor/chart/templates/ratchet-fixture.yaml"
	pipe := "platform/harbor/chart/tests/ratchet-fixture.sh"
	live := "products/catalyst/bootstrap/api/internal/compliance/ratchet_fixture.go"
	return []fixture{
		api, model, network, literals, routes,
		one("check-no-direct-cluster-write", "direct-cluster-writes.json", "K", services+"ratchet_write.go", goHead, "//",
			"func write%d() { c.Update(ctx, x) }"),
		one("check-products", "products.json", "G-P3", "platform/vllm/chart/templates/ratchet-fixture.yaml", "", "#",
			"secretKeyRef: {name: a%d}"),
		one("check-machine-plane", "machine-plane.json", "moving-image-tag", "infra/providers/ratchet/main.tf", "", "#",
			`image = "ubuntu-24.0%d"`),
		one("check-no-new-polling", "polling.json", "go_sleep", services+"ratchet_sleep.go", goHead, "//",
			"func sleep%d() { time.Sleep(1) }"),
		one("check-event-subjects", "streams.json", "stream_create_calls", services+"ratchet_stream.go", goHead, "//",
			"func stream%d() { js.AddStream(c) }"),
		one("check-access-guards", "access.json", "ACC-GD1", "platform/guacamole/chart/templates/ratchet-fixture.yaml", "", "#",
			"---\nkind: CronJob"),
		one("check-kyverno-legacy-policies", "kyverno-legacy.json", "legacy_policy_objects", "platform/ratchet/chart/templates/policies.yaml", "", "#",
			"---\napiVersion: kyverno.io/v1\nkind: ClusterPolicy"),
		{ratchet: "compliance-live-reads", file: live, head: "package compliance\n", comment: "//",
			place: "func read%d() { c.Resource(x).List(ctx) }",
			entry: counts("scripts/baselines/compliance-live-reads.json", "compliance_live_reads", live), slack: live},
		one("check-git-writers", "git-writers.json", "git_exec", services+"ratchet_git.go", goHead, "//",
			`func push%d() { exec.Command("git", "push") }`),
		{ratchet: "secret-arguments", file: secret, comment: "#", place: `curl -H "Authorization: Bearer ${token}" x%d`,
			entry: allowed("scripts/baselines/secret-arguments.json", secret, "header"), slack: secret + " header"},
		{ratchet: "pipe-cannot-break", file: pipe, head: "#!/usr/bin/env bash\nset -euo pipefail\n", comment: "#", place: "list%d | grep -q x",
			entry: allowed("scripts/baselines/pipe-cannot-break.json", pipe, "grep-q"), slack: pipe + " grep-q"},
	}
}

// write puts the file of a fixture with the places given. The table of the
// routes is a file of the repository, so its places are lines in it.
func (f fixture) write(t *testing.T, root string, places ...int) {
	t.Helper()
	if f.file != c9 {
		put(t, root, f.file, f.text(places...))
		return
	}
	var kept []string
	for _, line := range strings.Split(strings.TrimSuffix(get(t, root, c9), "\n"), "\n") {
		if !strings.Contains(line, `"/ratchet/`) {
			kept = append(kept, line)
		}
	}
	for i := 1; i <= 4; i++ {
		if slices.Contains(places, i) {
			kept = append(kept, strings.ReplaceAll(f.place, "%d", strconv.Itoa(i)))
		}
		for n := 1; n <= 3; n++ {
			kept = append(kept, fmt.Sprintf(`  - {component: marketplace-api, method: POST, path: "/ratchet/%d/%d", today: N, writeClass: none, operation: "", disposition: keep, batch: "-", package: "-", done: true}`, i, n))
		}
	}
	put(t, root, c9, strings.Join(kept, "\n")+"\n")
	// The guard sorts the table and writes its form; its verdict is read later.
	if res := call(root, goTools, []string{"go", "run", "./cmd/mutating-routes"}); res.code != 0 && res.code != 1 {
		t.Fatalf("the table was not written: exit %d\n%s", res.code, res.text)
	}
}

func get(t *testing.T, root, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))) // #nosec G304 -- a file of the test's own tree
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func put(t *testing.T, root, name, text string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// gitAt runs git in root with an identity of its own and the commit date given.
func gitAt(t *testing.T, root string, at time.Time, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	date := at.Format(time.RFC3339)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date,
		"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_2=core.compression", "GIT_CONFIG_VALUE_2=0", "GIT_CONFIG_KEY_0=commit.gpgsign", "GIT_CONFIG_VALUE_0=false", "GIT_CONFIG_KEY_1=core.autocrlf", "GIT_CONFIG_VALUE_1=false")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// copyTree copies the files git lists of this repository, as they are now, without
// the pictures: no ratchet reads one, and they are two thirds of the tree.
func copyTree(t *testing.T) string {
	t.Helper()
	top, err := git(".", "rev-parse", "--show-toplevel")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = top
	listed, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, name := range strings.Split(strings.TrimSuffix(string(listed), "\x00"), "\x00") {
		if strings.HasSuffix(name, ".png") {
			continue
		}
		copyFile(t, filepath.Join(top, name), filepath.Join(root, name))
	}
	return root
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	info, err := os.Lstat(from)
	if os.IsNotExist(err) || (err == nil && info.IsDir()) {
		return // deleted in the work tree, or another repository
	}
	if err == nil {
		err = os.MkdirAll(filepath.Dir(to), 0o750)
	}
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(from)
		if err == nil {
			err = os.Symlink(target, to)
		}
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	in, err := os.Open(from) // #nosec G304 -- a file git lists in this repository
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm()) // #nosec G304 -- in the test's folder
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(out, in); err == nil {
		err = out.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Every ratchet of the table, on a copy of this repository with a file of its
// own and an entry of three places: the exact count passes; four places fail;
// two changes that each remove one place, neither of them touching a baseline,
// join without a conflict and pass with a line that names a room of two; and
// -lower takes that room from every ratchet that has a writer.
func TestTwoChangesOfOneCountJoin(t *testing.T) {
	all := fixtures()
	of := map[string]fixture{}
	for _, f := range all {
		of[f.ratchet] = f
	}
	if len(all) != len(ratchets) || len(of) != len(ratchets) {
		t.Fatalf("%d fixtures of %d ratchets for a table of %d", len(all), len(of), len(ratchets))
	}
	root, now := copyTree(t), time.Now()
	table := slices.Clone(ratchets)
	for i, r := range table {
		if r.name == "installation-literals" {
			own := []string{"-root", filepath.Join(root, "literals")}
			table[i].check, table[i].lower = slices.Concat(r.check, own), slices.Concat(r.lower, own)
		}
	}
	// Under an engine of 1.20 or later no legacy policy may stand at all, so its count is a
	// ratchet only below it.
	const engine = "platform/kyverno/chart/Chart.yaml"
	put(t, root, engine, regexp.MustCompile(`(?m)^appVersion:.*$`).ReplaceAllString(get(t, root, engine), `appVersion: "v1.19.0"`))
	for _, f := range all {
		f.write(t, root, 1, 2, 3)
		f.entry(t, root, 3)
	}
	gitAt(t, root, now, "init", "-q", "-b", "main")
	commit := func(message string) {
		gitAt(t, root, now, "add", "-A", "-f")
		gitAt(t, root, now, "commit", "-q", "-m", message)
	}
	commit("three places of each ratchet")

	each := func(step string, code int, want func(fixture) string) {
		t.Helper()
		began := time.Now()
		defer func() { t.Logf("%s: %s", step, time.Since(began).Round(time.Second)) }()
		for i, res := range judge(root, table) {
			f := of[table[i].name]
			if res.code != code || !strings.Contains(res.text, want(f)) {
				t.Errorf("%s: %s: exit %d, want %d and %q:\n%s", step, f.ratchet, res.code, code, want(f), res.text)
			}
			roomy := slices.ContainsFunc(res.room, func(s slack) bool { return s.entry == f.slack && s.room >= 2 })
			if code == 0 && roomy != (want(f) != "") {
				t.Errorf("%s: %s: room of two for %q is %v:\n%s", step, f.ratchet, f.slack, roomy, res.text)
			}
		}
	}
	nothing := func(fixture) string { return "" }
	each("the exact count", 0, nothing)

	for _, f := range all {
		f.write(t, root, 1, 2, 3, 4)
	}
	gitAt(t, root, now, "add", "-A", "-f")
	each("one place more", 1, nothing)
	gitAt(t, root, now, "reset", "-q", "--hard")

	for branch, places := range map[string][]int{"first": {2, 3}, "last": {1, 2}} {
		gitAt(t, root, now, "checkout", "-q", "-b", branch, "main")
		for _, f := range all {
			f.write(t, root, places...)
		}
		commit("remove one place of each ratchet: " + branch)
		if changed := gitAt(t, root, now, "diff", "--name-only", "main"); strings.Contains(changed, "baseline") {
			t.Fatalf("the change touches a baseline:\n%s", changed)
		}
	}
	gitAt(t, root, now, "checkout", "-q", "main")
	gitAt(t, root, now, "merge", "-q", "--no-ff", "--no-edit", "first")
	gitAt(t, root, now, "merge", "-q", "--no-ff", "--no-edit", "last")
	each("the two changes joined", 0, func(f fixture) string { return f.slack + ": at " })

	// -lower runs each ratchet again after its writer, and fails when one is red or has room.
	writers := slices.DeleteFunc(slices.Clone(table), func(r ratchet) bool { return r.lower == nil })
	var out bytes.Buffer
	if code := run([]string{"-root", root, "-lower"}, writers, &out, &out); code != 0 || strings.Count(out.String(), " lowered ") != len(writers) {
		t.Fatalf("-lower: exit %d, want 0 and %d ratchets lowered\n%s", code, len(writers), out.String())
	}
	for _, name := range strings.Fields(gitAt(t, root, now, "diff", "--name-only")) {
		if !strings.Contains(name, "baseline") && !strings.HasSuffix(name, "installation-literals/register.yaml") {
			t.Errorf("-lower changed %s", name)
		}
	}
}

// small is a ratchet that prints the file said and ends with the code in the
// file code; its writer empties said.
func small(t *testing.T) (string, []ratchet) {
	t.Helper()
	root := t.TempDir()
	put(t, root, "check.sh", "cat said\nexit \"$(cat code)\"\n")
	put(t, root, "lower.sh", ": > said\n")
	put(t, root, "said", "")
	put(t, root, "code", "0")
	gitAt(t, root, time.Now(), "init", "-q", "-b", "main")
	return root, []ratchet{{name: "small", check: []string{"bash", "check.sh"}, lower: []string{"bash", "lower.sh"}}}
}

func TestRoomThatStands(t *testing.T) {
	const a, b = "small: slack b.json: m: a.go: at 1, baseline 3, room 2\n", "slack b.json: m: b.go: at 0, baseline 1, room 1\n"
	for _, c := range []struct {
		name     string
		old, now string
		age      time.Duration // of the older commit
		code     int
		want     string
	}{
		{"no room", "", "", 48 * time.Hour, 0, "OK"},
		{"room that came today passes", "", a, 48 * time.Hour, 0, "OK"},
		{"room that stands for two days fails", a, a, 48 * time.Hour, 1, "FAIL room for more than 24h0m0s"},
		{"room that grew since still stands", strings.Replace(a, "at 1, baseline 3, room 2", "at 2, baseline 3, room 1", 1), a, 48 * time.Hour, 1, "b.json: m: a.go: at 1, baseline 3, room 2"},
		{"room that was taken away passes", a, "", 48 * time.Hour, 0, "OK"},
		{"room of another entry passes", a, b, 48 * time.Hour, 0, "OK"},
		{"a history that is too short judges nothing", a, a, time.Hour, 2, "fetch more of it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, table := small(t)
			put(t, root, "said", c.old)
			gitAt(t, root, time.Now(), "add", "-A")
			gitAt(t, root, time.Now().Add(-c.age), "commit", "-q", "-m", "old")
			put(t, root, "said", c.now)
			gitAt(t, root, time.Now(), "add", "-A")
			gitAt(t, root, time.Now(), "commit", "-q", "--allow-empty", "-m", "new")
			var out bytes.Buffer
			if code := run([]string{"-root", root, "-max-age", "24h"}, table, &out, &out); code != c.code || !strings.Contains(out.String(), c.want) {
				t.Errorf("exit %d, want %d and %q:\n%s", code, c.code, c.want, out.String())
			}
			if trees := gitAt(t, root, time.Now(), "worktree", "list"); strings.Count(trees, "\n") != 1 {
				t.Errorf("a work tree was left:\n%s", trees)
			}
		})
	}
}

func TestReportAndLower(t *testing.T) {
	const line = "small: slack b.json: m: a.go: at 1, baseline 3, room 2\n"
	for _, c := range []struct {
		name string
		said string
		exit string
		args []string
		code int
		want string
	}{
		{"the report passes and prints the room", line, "0", nil, 0, "1 ratchets, 1 entries with room"},
		{"a red ratchet does not make the report red", line, "1", nil, 0, "small is red"},
		{"a ratchet that cannot judge is no pass", "", "2", nil, 2, "could not judge"},
		{"-lower writes", line, "0", []string{"-lower"}, 0, "small lowered 1 entries"},
		{"-lower leaves a red ratchet alone", line, "1", []string{"-lower"}, 1, "its baseline is left alone"},
		{"-lower with -max-age is wrong usage", line, "0", []string{"-lower", "-max-age", "1h"}, 2, "usage"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, table := small(t)
			put(t, root, "said", c.said)
			put(t, root, "code", c.exit)
			var out bytes.Buffer
			if code := run(append([]string{"-root", root}, c.args...), table, &out, &out); code != c.code || !strings.Contains(out.String(), c.want) {
				t.Errorf("exit %d, want %d and %q:\n%s", code, c.code, c.want, out.String())
			}
		})
	}
	root, table := small(t)
	table[0].lower = nil
	put(t, root, "said", line)
	var out bytes.Buffer
	if code := run([]string{"-root", root, "-lower"}, table, &out, &out); code != 0 || !strings.Contains(out.String(), "lower its 1 entries by hand") {
		t.Errorf("a ratchet without a writer: exit %d\n%s", code, out.String())
	}
}
