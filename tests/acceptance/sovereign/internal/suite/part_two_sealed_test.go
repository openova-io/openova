package suite

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// flightStoreStub keeps the facts of a flight as files, as `ownci flight` does.
const flightStoreStub = `#!/bin/sh
verb=$2; shift 2
while [ $# -gt 1 ]; do
  case $1 in -store) store=$2 ;; -name) name=$2 ;; -to) to=$2 ;; esac
  shift 2
done
case $verb in
  put) cat > "$store/$name" ;;
  get) [ -e "$store/$name" ] || exit 3; cp "$store/$name" "$to" ;;
esac
`

// The way of the partial record through the real tools: the suite writes it, the
// workflow adds the rows of the checks outside the suite, the last step of part
// one seals it, part two opens it, joins its own results, and the joined record
// is accepted against the partial one.
func TestPartTwoTakesTheRecordThatTheWorkflowSealed(t *testing.T) {
	root, err := filepath.Abs("../../../../..")
	if err != nil {
		t.Fatal(err)
	}
	w := newPartTwoWorld(t)
	dir := t.TempDir()
	store, bin := filepath.Join(dir, "store"), filepath.Join(dir, "bin")
	for _, d := range []string{store, bin} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	laid := os.WriteFile(filepath.Join(bin, "ownci"), []byte(flightStoreStub), 0o700) // #nosec G306 -- a program
	if laid != nil {
		t.Fatal(laid)
	}
	tool := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...) // #nosec G204 -- the repository's own tools
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "ACCEPT_PART=one", "GATE_DISCOVERY=", "PATH="+bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	at := time.Now().UTC().Format(time.RFC3339)
	for id, status := range map[string]string{"FND-G07": Pass, "CLD-G12": Pass, "ACC-G04": Pass, "ACC-G02": Fail} {
		result := filepath.Join(dir, id+".json")
		w.file(result, map[string]any{"id": id, "status": status, "steps": []any{map[string]any{"journey": id, "id": "a", "name": "n",
			"status": status, "started_at": at, "finished_at": at, "duration_ms": 1}}})
		tool("python3", "scripts/acceptance-gate.py", "merge-check", w.cfg.Partial, result, "--check", id)
	}
	tool("bash", "scripts/gate-parent-job.sh", "not-run", "--record", w.cfg.Partial, "--result", filepath.Join(dir, "none"),
		"--check", "ACC-G06", "--reason", "the browser did not start")
	flight := []string{"--store", store, "--run", "flight-1"}
	tool(append([]string{"bash", "scripts/gate-parent-job.sh", "seal", "--record", w.cfg.Partial,
		"--until", time.Now().UTC().Add(9 * time.Hour).Format(time.RFC3339)}, flight...)...)
	open := filepath.Join(dir, "two")
	w.cfg.Partial = tool(append([]string{"bash", "scripts/gate-parent-job.sh", "unseal", "--out", open,
		"--deployment", worldDep, "--candidate", w.cfg.CandidateID}, flight...)...)
	seal, err := os.ReadFile(filepath.Join(open, "partial_sha256")) // #nosec G304 -- a file of the test
	if err != nil {
		t.Fatal(err)
	}
	w.cfg.PartialSHA256 = strings.TrimSpace(string(seal))

	run, _, err := w.run()
	if err != nil {
		t.Fatalf("part two refuses the record that part one sealed: %v", err)
	}
	got := map[string]string{}
	for _, c := range run.Checks {
		got[c.ID] = c.Status
	}
	for id, want := range map[string]string{"SOV-G01": Pass, "FND-G07": Pass, "CLD-G12": Pass, "ACC-G04": Pass, "ACC-G02": Fail, "ACC-G06": Skip, "FND-G04": Pass} {
		if got[id] != want {
			t.Errorf("%s is %q in the record, want %s", id, got[id], want)
		}
	}
	files := w.records()
	if len(files) != 1 {
		t.Fatalf("records %v, want one", files)
	}
	tool("bash", "scripts/gate-parent-job.sh", "joined", w.cfg.Partial, files[0])

	// The reader of the joined record is not blind: a result turned better is refused.
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, c := range doc["checks"].([]any) {
		if c := c.(map[string]any); c["id"] == "ACC-G02" {
			c["status"] = Skip
		}
	}
	better := filepath.Join(dir, "better.json")
	w.file(better, doc)
	if out, err := exec.Command("bash", filepath.Join(root, "scripts/gate-parent-job.sh"), "joined", w.cfg.Partial, better).CombinedOutput(); err == nil || // #nosec G204 -- the repository's own tool
		!strings.Contains(string(out), "ACC-G02 was FAIL in part one and is SKIP in the record") {
		t.Errorf("a FAIL turned SKIP: %v\n%s", err, out)
	}
}
