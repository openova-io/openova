package firstboot

import (
	"context"
	"encoding/base64"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestJoinFileIsTodaysTemplateFile renders today's template for every
// layout, and for tokens of every base64 padding and with the characters
// base64 maps to '+' and '/', and holds the program's join file to the
// template's byte for byte.
func TestJoinFileIsTodaysTemplateFile(t *testing.T) {
	vals := map[string]Values{}
	for _, name := range layouts(t) {
		v, err := LoadValues(filepath.Join("testdata", name, "values.json"))
		if err != nil {
			t.Fatal(err)
		}
		if v.Str("k3s_agent_token") == "" {
			t.Fatalf("%s: no k3s_agent_token in the values", name)
		}
		vals[name] = v
	}
	base := vals[layouts(t)[0]]
	for i, tok := range []string{"x", "xy", "xyz", "a?~", "???", "K10::server:0123456789abcdef"} {
		v := maps.Clone(base)
		v["k3s_agent_token"] = tok
		vals["token-"+string(rune('a'+i))] = v
	}
	got := tofuRender(t, vals)
	for name, v := range vals {
		tpl, ok := got[name][catalystDir+"/k3s-join.yaml"]
		if !ok {
			t.Errorf("%s: the template writes no join file", name)
			continue
		}
		if want := string(renderJoin(v.Str("k3s_agent_token"))); tpl != want {
			t.Errorf("%s: the program's join file differs from the template's:\n got %q\nwant %q", name, want, tpl)
		}
	}
}

// TestStagedBootWithoutJoinFileRendersIt: user data that hands no join file
// gets the program's, at today's path and mode, before the seed step applies
// it; the token is never logged.
func TestStagedBootWithoutJoinFileRendersIt(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, _, log := stageBoot(t, srv.URL, nil)
	if err := os.Remove(filepath.Join(b.root, stagingDir, "k3s-join.yaml")); err != nil {
		t.Fatal(err)
	}
	seen := false
	b.before = func(step string) error {
		if step != "seed" {
			return nil
		}
		p := filepath.Join(b.root, catalystDir, "k3s-join.yaml")
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("join file: %v %v, want mode 600", info, err)
			return nil
		}
		data, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			t.Fatal(err)
		}
		if want := renderJoin(b.v.Str("k3s_agent_token")); string(data) != string(want) {
			t.Errorf("join file %q, want %q", data, want)
		}
		seen = true
		return nil
	}
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("run: %v\n%s", err, log)
	}
	if !seen {
		t.Fatal("the seed step never ran")
	}
	if !strings.Contains(log.String(), "placed 5 staged files and rendered k3s-join.yaml") {
		t.Errorf("the log does not name the rendered file:\n%s", log)
	}
	tok := b.v.Str("k3s_agent_token")
	for _, s := range []string{tok, base64.StdEncoding.EncodeToString([]byte(tok))} {
		if strings.Contains(log.String(), s) {
			t.Errorf("the log holds the token")
		}
	}
	if exists(b.root, catalystDir+"/k3s-join.yaml") {
		t.Error("the rendered join file is left behind")
	}
}
