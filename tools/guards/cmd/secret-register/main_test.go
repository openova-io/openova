package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// tree makes a work tree with the platform's own register in both copies and
// the open lines given.
func tree(t *testing.T, open string) string {
	t.Helper()
	root := t.TempDir()
	for _, c := range copies {
		b, err := os.ReadFile(filepath.Join("../../../..", c)) // #nosec G304 -- the paths are the constants of the guard
		if err != nil {
			t.Fatal(err)
		}
		put(t, filepath.Join(root, c), string(b))
	}
	put(t, filepath.Join(root, openFile), open)
	return root
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// takeOut removes the entry id from one copy of the register.
func takeOut(t *testing.T, root, registerCopy, id string) {
	t.Helper()
	path := filepath.Join(root, registerCopy)
	b, err := os.ReadFile(path) // #nosec G304 -- a file of the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	less := regexp.MustCompile(`(?m)^  - id: `+id+`\n(    .*\n)+`).ReplaceAllString(string(b), "")
	if less == string(b) {
		t.Fatalf("%s holds no entry %s", registerCopy, id)
	}
	put(t, path, less)
}

func object(kind, name, spec string) string {
	return `{"kind":"` + kind + `","metadata":{"name":"` + name + `"},"spec":` + spec + "}\n"
}

const reader = `{"template":{"spec":{"volumes":[{"name":"p","secret":{"secretName":"provider-pack-reader"}}]}}}`

// judged runs the guard over the Git server's function test and the files given.
func judged(t *testing.T, root string, more map[string]string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	put(t, filepath.Join(dir, "1.bp-gitea.gitea.jsonl"), object("Job", "gitea-function-test", reader))
	for name, text := range more {
		put(t, filepath.Join(dir, name), text)
	}
	var out, errw bytes.Buffer
	rc := run([]string{"-render", dir, "-root", root}, &out, &errw)
	return rc, out.String() + errw.String()
}

func want(t *testing.T, what string, rc, wantRC int, out string, texts ...string) {
	t.Helper()
	for _, s := range texts {
		if !strings.Contains(out, s) {
			t.Errorf("%s: the output lacks %q:\n%s", what, s, out)
		}
	}
	if rc != wantRC {
		t.Errorf("%s: exit %d, want %d:\n%s", what, rc, wantRC, out)
	}
}

func TestTheEntryTakenOutOfTheRegister(t *testing.T) {
	root := tree(t, "")
	rc, out := judged(t, root, nil)
	want(t, "the entry in both copies", rc, 0, out, "1 of them by bp-gitea; 0 open, 0 findings")
	finding := "FAIL chart bp-gitea: Job gitea-function-test mounts Secret gitea/provider-pack-reader, which has no entry in "
	takeOut(t, root, copies[1], "gitea-provider-pack-reader")
	rc, out = judged(t, root, nil)
	want(t, "out of one copy", rc, 1, out, finding+copies[1])
	takeOut(t, root, copies[0], "gitea-provider-pack-reader")
	rc, out = judged(t, root, nil)
	want(t, "out of both copies", rc, 1, out, finding+copies[0]+" nor in "+copies[1])
	put(t, filepath.Join(root, openFile), "bp-gitea gitea/provider-pack-reader: later\n")
	rc, out = judged(t, root, nil)
	want(t, "an open line for the Git server", rc, 1, out, finding, "take it out")
}

// Each way a workload can take a Secret is seen, whatever its other keys say.
func TestEveryMountIsSeen(t *testing.T) {
	root := tree(t, "")
	for what, o := range map[string]string{
		"an optional volume": object("Deployment", "w", `{"template":{"spec":{"volumes":[{"secret":{"secretName":"new","optional":true}}]}}}`),
		"a renamed key":      object("StatefulSet", "w", `{"template":{"spec":{"volumes":[{"secret":{"secretName":"new","items":[{"key":"other","path":"x"}]}}]}}}`),
		"a projected source": object("Pod", "w", `{"volumes":[{"projected":{"sources":[{"configMap":{"name":"c"}},{"secret":{"name":"new","optional":true}}]}}]}`),
		"a CronJob":          object("CronJob", "w", `{"jobTemplate":{"spec":{"template":{"spec":{"volumes":[{"secret":{"secretName":"new"}}]}}}}}`),
		"a database cluster": object("Cluster", "w", `{"projectedVolumeTemplate":{"sources":[{"secret":{"name":"new"}}]}}`),
	} {
		rc, out := judged(t, root, map[string]string{"2.bp-x.x.jsonl": o})
		want(t, what, rc, 1, out, "FAIL chart bp-x: ", " w mounts Secret x/new, which has no entry in ")
	}
	env := object("Deployment", "w", `{"template":{"spec":{"containers":[{"env":[{"valueFrom":{"secretKeyRef":{"name":"new","key":"k"}}}],"envFrom":[{"secretRef":{"name":"newer"}}]}]}}}`)
	rc, out := judged(t, root, map[string]string{"2.bp-gitea.gitea.jsonl": env})
	want(t, "the Git server's environment", rc, 1, out, "w reads into its environment Secret gitea/new,", "Secret gitea/newer,")
	rc, out = judged(t, root, map[string]string{"2.bp-x.x.jsonl": env + object("PushSecret", "p", `{"selector":{"secret":{"name":"new"}}}`)})
	want(t, "no mount", rc, 0, out, "0 findings")
	// The pattern matches the whole name, in the entry's own namespace.
	near := object("Pod", "a", `{"volumes":[{"secret":{"secretName":"provider-pack-reader-2"}}]}`)
	rc, out = judged(t, root, map[string]string{"2.bp-x.gitea.jsonl": near, "3.bp-x.x.jsonl": object("Job", "b", reader)})
	want(t, "a near name and another namespace", rc, 1, out, "gitea/provider-pack-reader-2,", "x/provider-pack-reader,")
}

func TestTheOpenFileOnlyGetsShorter(t *testing.T) {
	mount := map[string]string{"2.bp-x.x.jsonl": object("Pod", "w", `{"volumes":[{"secret":{"secretName":"new"}}]}`)}
	root := tree(t, "# a comment\nbp-x x/new: written by the chart itself\n")
	rc, out := judged(t, root, mount)
	want(t, "an open mount", rc, 0, out, "OPEN bp-x x/new: written by the chart itself", "1 open, 0 findings")
	rc, out = judged(t, root, nil)
	want(t, "an open line without its mount", rc, 1, out, `the line "bp-x x/new" holds nothing open`)
	rc, out = judged(t, tree(t, "bp-x x/new:\n"), mount)
	want(t, "a line without a reason", rc, 2, out, openFile+":1:")
}

func TestNothingToJudgeStops(t *testing.T) {
	root := tree(t, "")
	var out, errw bytes.Buffer
	dir := t.TempDir()
	if rc := run([]string{"-render", dir, "-root", root}, &out, &errw); rc != 2 {
		t.Errorf("no render: exit %d", rc)
	}
	put(t, filepath.Join(dir, "1.bp-x.x.jsonl"), object("Job", "w", `{}`))
	if rc := run([]string{"-render", dir, "-root", root}, &out, &errw); rc != 2 {
		t.Errorf("a render without the Git server: exit %d", rc)
	}
	rc, text := judged(t, root, map[string]string{"2.bp-x.x.jsonl": "{not json\n"})
	want(t, "a line that is not JSON", rc, 2, text, "nothing was judged")
	put(t, filepath.Join(root, copies[1]), "entries: []\n")
	rc, text = judged(t, root, nil)
	want(t, "an empty copy of the register", rc, 2, text, "holds no entry")
}
