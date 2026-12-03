package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	absent = "\x00absent"
	head   = `{"schema": "openova.io/guard-baseline/v1", `
	empty  = `{"gitea_calls": {}, "git_exec": {}, "git_push_templates": {}}`

	handler     = "products/catalyst/bootstrap/api/internal/handler/apps.go"
	ctrl        = "core/controllers/application/internal/controller/region_delivery.go"
	suite       = "tests/acceptance/sovereign/internal/suite/runner.go"
	job         = "platform/app/chart/templates/job.yaml"
	putFile     = "\tif _, _, err := r.Gitea.PutFile(ctx, org, repo, branch, path, data, msg); err != nil {\n"
	gitRun      = "\tcmd := exec.CommandContext(ctx, \"git\", args...)\n"
	gitPushText = "          git push origin main\n"
)

// baseline is a baseline with the given counts object and allow list.
func baseline(counts, allow string) string {
	return head + `"counts": ` + counts + `, "allow": [` + allow + `]}`
}

// counts is a counts object with one entry per metric ("" leaves the metric empty).
func counts(gitea, exec, push string) string {
	return `{"gitea_calls": {` + gitea + `}, "git_exec": {` + exec + `}, "git_push_templates": {` + push + `}}`
}

// base is the tree every case starts from: the commit library and the client, whose
// writes never count, one chart without a push, and a baseline that allows nothing.
func base() map[string]string {
	return map[string]string{
		Library + "/pullrequest.go":     "package gitwrite\n\nfunc f() {\n\tpr, err := gc.CreatePullRequest(ctx, o, r, b, base, s, m)\n\t_, _, _ = gc.PutFile(ctx)\n}\n",
		Client + "/client.go":           "package gitea\n\nfunc (c *Client) PutFile(ctx context.Context) error {\n\treturn c.PutFileIfMatch(ctx, o, r, b, p, d, m, \"\")\n}\n",
		"platform/app/chart/Chart.yaml": "apiVersion: v2\nname: app\nversion: 0.1.0\n",
		job:                             "kind: Job\nspec:\n  command: [sh, -c, 'git clone x']\n",
		Baseline:                        baseline(empty, ""),
	}
}

// TestRules runs one case per rule in a throw-away tree built from base and the case's
// files; a file whose content is absent is removed.
func TestRules(t *testing.T) {
	allowSuite := `{"metric": "git_exec", "path": "` + suite + `", "count": 1, "reason": "reads the commit under test", "owner": "FND"}`
	cases := []struct {
		name  string
		want  int
		text  []string // the output holds each text
		files map[string]string
	}{
		{"an exact baseline passes and prints the three totals", 0,
			[]string{"gitea_calls=3\ngit_exec=1\ngit_push_templates=1\n"},
			map[string]string{ctrl: "package controller\n" + putFile + putFile + "\t_, err := r.Gitea.DeleteFile(ctx, o, r, b, p, m)\n",
				handler: "package handler\n" + gitRun, job: gitPushText,
				Baseline: baseline(counts(`"`+ctrl+`": 3`, `"`+handler+`": 1`, `"`+job+`": 1`), "")}},
		{"nothing written: three totals of zero", 0, []string{"gitea_calls=0\ngit_exec=0\ngit_push_templates=0\n"}, nil},
		{"a new Gitea write call fails", 1,
			[]string{"FAIL, gitea_calls: " + handler + " has 1, the baseline allows 0 (lines 2)", "gitea_calls=1"},
			map[string]string{handler: "package handler\n" + putFile}},
		{"every Gitea write call counts, also broken after the dot", 1,
			[]string{"gitea_calls: " + handler + " has 5, the baseline allows 0 (lines 2, 3, 4, 5, 6)"},
			map[string]string{handler: "package handler\n" +
				"\t_, err := g.Client.PutFileIfMatch(ctx, o, r, b, p, d, m, sha)\n" +
				"\t_, err = r.Gitea.DeleteFile(ctx, o, r, b, p, m)\n" +
				"\terr = h.GitHubClient.CommitFilesWithPrune(ctx, b, m, files, nil)\n" +
				"\tpr, err := w.gitea.CreatePullRequest(ctx, o, r, b, base, t, body)\n" +
				"\t_, _, err = r.Gitea.\n\t\tPutFile(ctx, o, r, b, p, d, m)\n"}},
		{"a comment line, a test file and a method definition never count", 0, []string{"gitea_calls=0"},
			map[string]string{handler: "package handler\n\t// r.Gitea.PutFile(ctx)\nfunc (c *Client) PutFile(ctx context.Context) error { return nil }\n",
				"products/x/writer_test.go": "package x\n" + putFile}},
		{"a Gitea write call outside the two libraries counts in core/controllers/pkg too", 1,
			[]string{"gitea_calls: core/controllers/pkg/gitops/store.go has 1"},
			map[string]string{"core/controllers/pkg/gitops/store.go": "package gitops\n" + putFile}},
		{"a run of git fails", 1,
			[]string{"FAIL, git_exec: " + handler + " has 2, the baseline allows 0 (lines 2, 3)"},
			map[string]string{handler: "package handler\n" + gitRun + "\tout, err := exec.Command(\"git\", \"push\").Output()\n"}},
		{"another program and the repository's tooling do not count", 0, []string{"git_exec=0"},
			map[string]string{handler: "package handler\n\tcmd := exec.Command(\"gitleaks\", \"detect\")\n",
				"tools/guards/cmd/x/main.go": "package main\n" + gitRun}},
		{"a git push in a chart template fails, once per file", 1,
			[]string{"FAIL, git_push_templates: " + job + " has 1, the baseline allows 0 (lines 2)"},
			map[string]string{job: "script: |\n" + gitPushText + gitPushText}},
		{"git push after -c with a quoted value counts", 1,
			[]string{"git_push_templates: " + job + " has 1"},
			map[string]string{job: "  out=$(git -c http.extraHeader=\"Authorization: Basic ${a}\" push --mirror --force \"${u}\")\n"}},
		{"git -C <dir> push counts", 1, []string{"git_push_templates: " + job + " has 1"},
			map[string]string{job: "  git -C /work push origin HEAD:main\n"}},
		{"a push in a # line or a Helm comment does not count", 0, []string{"git_push_templates=0"},
			map[string]string{job: "  # git push origin main\n{{- /* the Job runs\n   git push --mirror --force */ -}}\n{{/* git push */}}\nkind: Job\n"}},
		{"a templates folder outside a chart and a file outside templates do not count", 0, []string{"git_push_templates=0"},
			map[string]string{"docs/templates/run.yaml": gitPushText, "platform/app/chart/values.yaml": gitPushText}},
		{"a node_modules folder is not read", 0, []string{"gitea_calls=0"},
			map[string]string{"products/ui/node_modules/x/a.go": "package x\n" + putFile}},
		{"an allow entry covers its matches and the total leaves them out", 0,
			[]string{"gitea_calls=0\ngit_exec=0\ngit_push_templates=0\n"},
			map[string]string{suite: "package suite\n\tout, err := exec.Command(\"git\", \"rev-parse\", \"HEAD\").Output()\n",
				Baseline: baseline(empty, allowSuite)}},
		{"an allow entry above the count fails", 1,
			[]string{"git_exec: " + suite + " has 0, its allow entry says 1; lower the allow entry in the same change"},
			map[string]string{Baseline: baseline(empty, allowSuite)}},
		{"a count below the baseline fails", 1,
			[]string{"gitea_calls: " + ctrl + " has 1, the baseline still says 2; lower the baseline in the same change"},
			map[string]string{ctrl: "package controller\n" + putFile, Baseline: baseline(counts(`"`+ctrl+`": 2`, "", ""), "")}},
		{"a deleted file still in the baseline fails", 1,
			[]string{"git_push_templates: " + job + " has 0, the baseline still says 1"},
			map[string]string{Baseline: baseline(counts("", "", `"`+job+`": 1`), "")}},
		{"an entry of zero fails", 1, []string{"a file at zero leaves the baseline"},
			map[string]string{Baseline: baseline(counts(`"`+ctrl+`": 0`, "", ""), "")}},
		{"an entry that is not a whole number fails", 1, []string{"every entry is a whole number"},
			map[string]string{Baseline: baseline(counts(`"`+ctrl+`": 1.0`, "", ""), "")}},
		{"a missing baseline", 1, []string{Baseline + " is missing"}, map[string]string{Baseline: absent}},
		{"a baseline that is not JSON", 1, []string{"cannot be read"}, map[string]string{Baseline: "counts: none"}},
		{"text after the JSON value", 1, []string{"text after the JSON value"}, map[string]string{Baseline: baseline(empty, "") + " {}"}},
		{"another schema", 1, []string{"has the schema"},
			map[string]string{Baseline: `{"schema": "other", "counts": ` + empty + `, "allow": []}`}},
		{"an unknown key", 1, []string{"exactly the keys allow, counts and schema"},
			map[string]string{Baseline: head + `"counts": ` + empty + `, "allow": [], "extra": 1}`}},
		{"a metric missing from counts", 1, []string{"counts for exactly the metrics"},
			map[string]string{Baseline: baseline(`{"gitea_calls": {}, "git_exec": {}}`, "")}},
		{"an allow entry with a short reason", 1, []string{"allow[0]: reason must be ten characters or more"},
			map[string]string{Baseline: baseline(empty, strings.Replace(allowSuite, "reads the commit under test", "a read", 1))}},
		{"an allow entry with a bad owner", 1, []string{"allow[0]: owner must be an area prefix"},
			map[string]string{Baseline: baseline(empty, strings.Replace(allowSuite, `"FND"`, `"fnd"`, 1))}},
		{"an allow entry of an unknown metric", 1, []string{"allow[0]: metric must be one of"},
			map[string]string{Baseline: baseline(empty, strings.Replace(allowSuite, `"git_exec"`, `"git_calls"`, 1))}},
		{"an allow entry with another key", 1, []string{"allow[0]: an entry has exactly the keys"},
			map[string]string{Baseline: baseline(empty, strings.Replace(allowSuite, `"owner"`, `"until": 1, "owner"`, 1))}},
		{"an allow entry with a count of zero", 1, []string{"allow[0]: count must be a whole number of 1 or more"},
			map[string]string{Baseline: baseline(empty, strings.Replace(allowSuite, `"count": 1`, `"count": 0`, 1))}},
		{"two allow entries for one path", 1, []string{"allow[1]: a second entry for git_exec " + suite},
			map[string]string{Baseline: baseline(empty, allowSuite+", "+allowSuite)}},
		{"no commit library: nothing can be judged", 1, []string{Library + " is not a directory; nothing can be judged"},
			map[string]string{Library + "/pullrequest.go": absent}},
		{"no chart: nothing can be judged", 1, []string{"0 charts; nothing can be judged"},
			map[string]string{"platform/app/chart/Chart.yaml": absent}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			files := base()
			for p, text := range tc.files {
				files[p] = text
			}
			for p, text := range files {
				if text == absent {
					continue
				}
				full := filepath.Join(root, filepath.FromSlash(p))
				if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out, errOut bytes.Buffer
			got := run([]string{"-root", root}, &out, &errOut)
			if got != tc.want {
				t.Errorf("exit %d, want %d\n%s%s", got, tc.want, out.String(), errOut.String())
			}
			for _, text := range tc.text {
				if !strings.Contains(out.String(), text) {
					t.Errorf("the output lacks %q:\n%s", text, out.String())
				}
			}
			if tc.want == 0 && strings.Contains(out.String(), "FAIL") {
				t.Errorf("a passing run printed a finding:\n%s", out.String())
			}
		})
	}
}

// TestUsage: an argument that is not a flag is wrong usage.
func TestUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if got := run([]string{"extra"}, &out, &errOut); got != 2 {
		t.Errorf("exit %d, want 2", got)
	}
	if got := run([]string{"-unknown"}, &out, &errOut); got != 2 {
		t.Errorf("exit %d, want 2 for an unknown flag", got)
	}
}
