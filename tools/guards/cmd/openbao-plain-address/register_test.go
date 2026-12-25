package main

import (
	"bytes"
	"strings"
	"testing"
)

// kitAddress is the plain address of the Service openbao, split so that no
// line of this folder holds it whole.
const kitAddress = scheme + "openbao.openbao.svc.cluster.local" + port

// useRegister swaps the register for one test.
func useRegister(t *testing.T, reg []entry) {
	t.Helper()
	saved := register
	register = reg
	t.Cleanup(func() { register = saved })
}

func TestRegister(t *testing.T) {
	slot := func(version, stage string) string {
		return "kind: HelmRelease\nmetadata:\n  labels:\n    version: 0.0.1\nspec:\n  chart:\n    spec:\n      chart: bp-openbao\n      # version: 9.9.9\n      version: " + version + "\n  values:\n    listenerStage: \"${OPENBAO_LISTENER_STAGE:=" + stage + "}\"\n    baoAddress: " + kitAddress + "\n"
	}
	reg := []entry{
		{Path: "kit/08.yaml", Text: "baoAddress: " + kitAddress, Count: 1, Slot: "kit/08.yaml", Chart: "bp-openbao", Version: "1.2.126"},
		{Path: "raw/job.yaml", Text: "- --openbao-addr=" + kitAddress, Count: 2, Slot: "kit/08.yaml", Chart: "bp-openbao", Version: "1.2.126"},
	}
	job := "args:\n  - --openbao-addr=" + kitAddress + "\nmore:\n    -   --openbao-addr=" + kitAddress + "\n"
	cases := []struct {
		name  string
		files map[string]string
		code  int
		want  string
	}{
		{"the registered values of the pinned chart", map[string]string{"kit/08.yaml": slot("1.2.126", stagePlain), "raw/job.yaml": job}, 0,
			`3 plain lines allowed by 2 register entries for the pinned charts (register.go), default stage "both-clients-plain"`},
		{"the pin moved past the entry's version", map[string]string{"kit/08.yaml": slot("1.2.127", stagePlain), "raw/job.yaml": job}, 1,
			"FAIL register kit/08.yaml: kit/08.yaml now pins bp-openbao 1.2.127, past 1.2.126"},
		{"a stale entry", map[string]string{"kit/08.yaml": slot("1.2.126", stagePlain), "raw/job.yaml": "args:\n  - --openbao-addr=" + kitAddress + "\n"}, 1,
			"FAIL register raw/job.yaml: the entry allows 2 lines"},
		{"one more line of the registered value", map[string]string{"kit/08.yaml": slot("1.2.126", stagePlain), "raw/job.yaml": job + "  - --openbao-addr=" + kitAddress + "\n"}, 1,
			"and the file holds 3"},
		{"the registered value in a file the register does not name", map[string]string{"kit/08.yaml": slot("1.2.126", stagePlain), "raw/job.yaml": job, "raw/other.yaml": "  - --openbao-addr=" + kitAddress + "\n"}, 1,
			"FAIL plain raw/other.yaml:1"},
		{"another plain line in a registered file", map[string]string{"kit/08.yaml": slot("1.2.126", stagePlain), "raw/job.yaml": job + "x: " + kitAddress + "/v1\n"}, 1,
			"FAIL plain raw/job.yaml:5"},
		{"the default past the first stage while entries live", map[string]string{"kit/08.yaml": slot("1.2.126", stageBoth), "raw/job.yaml": job}, 1,
			`FAIL stage: the kit's default stage "both-clients-tls" tells every client to dial https, and 2 register entries`},
		{"no default stage while entries live", map[string]string{"kit/08.yaml": strings.Replace(slot("1.2.126", stagePlain), "${OPENBAO_LISTENER_STAGE:=both-clients-plain}", "x", 1), "raw/job.yaml": job}, 1,
			`FAIL stage: the kit's default stage ""`},
		{"two default stages", map[string]string{"kit/08.yaml": slot("1.2.126", stagePlain), "raw/job.yaml": job, "c/hr.yaml": "s: ${OPENBAO_LISTENER_STAGE:=tls}\n"}, 1,
			"FAIL stage: the kit names 2 default stages"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useRegister(t, reg)
			dir := repo(t, c.files)
			var out, errw bytes.Buffer
			if code := run([]string{"--root", dir}, &out, &errw); code != c.code || !strings.Contains(out.String(), c.want) {
				t.Errorf("exit %d, want %d with %q:\n%s%s", code, c.code, c.want, out.String(), errw.String())
			}
		})
	}
}

// TestRegisterPattern: an entry names its files by a path.Match pattern, so
// the register names no provider folder.
func TestRegisterPattern(t *testing.T) {
	kit := "spec:\n  chart:\n    spec:\n      chart: bp-openbao\n      version: 1.2.126\n  values:\n    listenerStage: \"${OPENBAO_LISTENER_STAGE:=both-clients-plain}\"\n"
	tf := `address = "` + kitAddress + `"` + "\n"
	for _, c := range []struct {
		name    string
		pattern string
		files   map[string]string
		code    int
		want    string
	}{
		{"a file the pattern matches", "tf/*/day2/versions.tf", map[string]string{"kit/08.yaml": kit, "tf/a/day2/versions.tf": tf}, 0, "1 plain lines allowed by 1 register entries"},
		{"a file outside the pattern", "tf/*/day2/versions.tf", map[string]string{"kit/08.yaml": kit, "tf/a/day2/versions.tf": tf, "tf/a/day3/versions.tf": tf}, 1, "FAIL plain tf/a/day3/versions.tf:1"},
		{"the pattern matches one file more than the entry allows", "tf/*/day2/versions.tf", map[string]string{"kit/08.yaml": kit, "tf/a/day2/versions.tf": tf, "tf/b/day2/versions.tf": tf}, 1, "and the file holds 2"},
		{"a malformed pattern matches nothing", "tf/[/day2/versions.tf", map[string]string{"kit/08.yaml": kit, "tf/a/day2/versions.tf": tf}, 1, "FAIL register tf/[/day2/versions.tf: the entry allows 1 lines"},
	} {
		t.Run(c.name, func(t *testing.T) {
			useRegister(t, []entry{{Path: c.pattern, Text: `address = "` + kitAddress + `"`, Count: 1, Slot: "kit/08.yaml", Chart: "bp-openbao", Version: "1.2.126"}})
			dir := repo(t, c.files)
			var out, errw bytes.Buffer
			if code := run([]string{"--root", dir}, &out, &errw); code != c.code || !strings.Contains(out.String(), c.want) {
				t.Errorf("exit %d, want %d with %q:\n%s%s", code, c.code, c.want, out.String(), errw.String())
			}
		})
	}
}

func TestStageGate(t *testing.T) {
	for _, c := range []struct {
		stage string
		live  int
		fails bool
	}{
		{stagePlain, 7, false}, {stageBoth, 7, true}, {stageTLS, 7, true}, {"", 7, true},
		{stageBoth, 0, false}, {stageTLS, 0, false}, {"tls-only", 0, true},
	} {
		if err := stageGate(c.stage, c.live); (err != nil) != c.fails {
			t.Errorf("stage %q with %d entries: %v, want a failure %v", c.stage, c.live, err, c.fails)
		}
	}
}

// TestTheRegisterOfTheTree runs the guard on this tree: the register is empty
// and no plain address stands outside the helpers.
func TestTheRegisterOfTheTree(t *testing.T) {
	var out, errw bytes.Buffer
	if code := run(nil, &out, &errw); code != 0 {
		t.Fatalf("exit %d:\n%s%s", code, out.String(), errw.String())
	}
	if want := "0 plain lines allowed by 0 register entries"; !strings.Contains(out.String(), want) {
		t.Fatalf("the output lacks %q:\n%s", want, out.String())
	}
}
