package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pdb(name, spec string) string {
	return `{"apiVersion":"policy/v1","kind":"PodDisruptionBudget","metadata":{"name":"` + name + `"},"spec":{` + spec + `}}` + "\n"
}

const (
	allow   = `"maxUnavailable":1,"unhealthyPodEvictionPolicy":"AlwaysAllow"`
	healthy = `"maxUnavailable":1,"unhealthyPodEvictionPolicy":"IfHealthyBudget"`
	absent  = `"maxUnavailable":1`
)

func TestRun(t *testing.T) {
	const file = "1.bp-a.ns-a.jsonl"
	excuses := map[string]string{"bp-a server": "fixture"}
	for _, c := range []struct {
		name    string
		files   map[string]string
		excuses map[string]string
		rc      int
		says    string
		fails   int
	}{
		{"the field is stated", map[string]string{file: "null\n" + pdb("p", allow)}, nil, 0, "0 finding(s); 1 budgets", 0},
		{"the field is absent", map[string]string{file: pdb("p", absent)}, nil, 1, "bp-a PodDisruptionBudget ns-a/p: unhealthyPodEvictionPolicy is absent", 1},
		{"the default is written out", map[string]string{file: pdb("p", healthy)}, nil, 1, "is IfHealthyBudget", 1},
		{"two value sets are one finding", map[string]string{file: pdb("p", absent), "2.bp-a.ns-a.jsonl": pdb("p", absent)}, nil, 1, "2 budgets judged", 1},
		{"a named budget is excused", map[string]string{file: pdb("rel-server", absent)}, excuses, 0, "1 of them excused", 0},
		{"the name must end at a word", map[string]string{file: pdb("rel-server", absent) + pdb("webserver", absent)}, excuses, 1, "ns-a/webserver", 1},
		{"another chart is not excused", map[string]string{file: pdb("server", absent), "2.bp-b.ns-b.jsonl": pdb("server", absent)}, excuses, 1, "bp-b PodDisruptionBudget ns-b/server", 1},
		{"an entry that excuses nothing", map[string]string{file: pdb("server", allow)}, excuses, 1, `noValue names "bp-a server"`, 1},
		{"no budget", map[string]string{file: `{"apiVersion":"v1","kind":"Service","spec":{"x":1}}`}, nil, 2, "holds no PodDisruptionBudget", 0},
		{"no render", nil, nil, 2, "holds no release render", 0},
		{"not JSON", map[string]string{file: "x"}, nil, 2, "not a JSON object", 0},
		{"a file name without its parts", map[string]string{"a.jsonl": "null"}, nil, 2, "the name is not", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for n, body := range c.files {
				if err := os.WriteFile(filepath.Join(dir, n), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out, errw bytes.Buffer
			rc := run([]string{"-render", dir}, c.excuses, &out, &errw)
			all := out.String() + errw.String()
			if rc != c.rc || !strings.Contains(all, c.says) || strings.Count(all, "FAIL ") != c.fails {
				t.Fatalf("exit %d, want %d with %q and %d FAIL:\n%s", rc, c.rc, c.says, c.fails, all)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	var out, errw bytes.Buffer
	if rc := run(nil, nil, &out, &errw); rc != 2 || !strings.Contains(errw.String(), "usage:") {
		t.Fatalf("exit %d: %s", rc, errw.String())
	}
}
