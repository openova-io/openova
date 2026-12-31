package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindings(t *testing.T) {
	for _, c := range []struct{ line, rule string }{
		{`curl -sS -H "Authorization: Bearer ${token}" "${url}"`, "header"},
		{`  -H "Authorization: Bearer $(cat /t)" \`, "header"},
		{`curl -H "Authorization: token $T" u`, "header"},
		{`wget --header="Authorization: Basic ${auth}" u`, "header"},
		{`curl -H "X-Vault-Token: ${BAO_TOKEN}" u`, "header"},
		{`curl -u "admin:${PASS}" u`, "basic"},
		{`curl -u "${USER}:${PASS}" u`, "basic"},
		{`curl --user $U:$P u`, "basic"},
		{`kubectl --token="${T}" get pods`, "flag"},
		{`  --token="$(cat "${SA}/token")" >/dev/null`, "flag"},
		{`helm registry login --password "$P"`, "flag"},
		{`curl -d "client_secret=${S}" u`, "field"},
		{`curl --data-urlencode "password=$P" u`, "field"},
		{`curl -d "grant_type=x&client_secret=${S}" u`, "field"},
		{`# curl -H "Authorization: Bearer ${token}"`, ""},
		{`printf 'header = "Authorization: Bearer %s"\n' "${t}" | curl -K - u`, ""},
		{`curl -K <(printf 'header = "Authorization: Bearer %s"\n' "${t}") u`, ""},
		{`curl -K <(curl_header "Authorization: Bearer ${t}") u`, ""},
		{`curl -d @<(printf 'client_secret=%s' "${S}") u`, ""},
		{`helm registry login --password-stdin -u x`, ""},
		{`curl -H "Content-Type: ${ct}" u`, ""},
		{`sort -u "${f}"; id -u`, ""},
	} {
		got := findings(c.line)
		if c.rule == "" && len(got) != 0 {
			t.Errorf("%s: refused by %v", c.line, got)
		}
		if c.rule != "" && (len(got) != 1 || len(got[c.rule]) != 1) {
			t.Errorf("%s: want one finding of %s, got %v", c.line, c.rule, got)
		}
	}
}

func write(t *testing.T, root, rel, text string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A planted place in a chart is refused, the same text in a chart's tests or
// outside a chart is not read, and a baseline neither hides one more place nor
// stays above the tree.
func TestTreeAndBaseline(t *testing.T) {
	root, bad := t.TempDir(), "x\ncurl -H \"Authorization: Bearer ${t}\" u\n"
	write(t, root, "platform/a/chart/templates/job.yaml", bad)
	write(t, root, "products/b/c/chart/files/run.sh", "curl -u \"a:$P\" u\n")
	write(t, root, "platform/a/chart/tests/x.sh", bad)
	write(t, root, "platform/a/chart/charts/v/templates/x.yaml", bad)
	write(t, root, "platform/a/README.yaml", bad)
	found, files, err := scan(root)
	if err != nil || files != 2 || len(found) != 2 {
		t.Fatalf("files %d, found %v, err %v", files, found, err)
	}
	if got, _ := judge(found, nil); len(got) != 2 || !strings.Contains(got[0], "platform/a/chart/templates/job.yaml") || !strings.Contains(got[0], "[2]") {
		t.Fatalf("without a baseline: %v", got)
	}
	allow := []allowance{{Path: "platform/a/chart/templates/job.yaml", Rule: "header", Count: 1}, {Path: "products/b/c/chart/files/run.sh", Rule: "basic", Count: 1}}
	if got, slack := judge(found, allow); len(got)+len(slack) != 0 {
		t.Fatalf("with the baseline: %v %v", got, slack)
	}
	allow[0].Count = 2
	const room = "job.yaml header: at 1, baseline 2, room 1"
	if got, slack := judge(found, allow); len(got) != 0 || len(slack) != 1 || !strings.Contains(slack[0], room) {
		t.Fatalf("a baseline above the tree passes and names its room: %v %v", got, slack)
	}
}

func TestBaselineEntries(t *testing.T) {
	root := t.TempDir()
	write(t, root, "ok.json", `{"allow":[{"path":"p","rule":"basic","count":1,"owner":"#1","reason":"r"}]}`)
	write(t, root, "no-reason.json", `{"allow":[{"path":"p","rule":"basic","count":1,"owner":"#1","reason":""}]}`)
	if _, err := readBaseline(filepath.Join(root, "ok.json")); err != nil {
		t.Error(err)
	}
	if _, err := readBaseline(filepath.Join(root, "no-reason.json")); err == nil {
		t.Error("an entry without a reason was accepted")
	}
}
