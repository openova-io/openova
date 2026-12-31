package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// fakeSkopeo puts a skopeo first on PATH that logs its arguments and the
// credentials file it is given, then runs body.
func fakeSkopeo(t *testing.T, body string) (calls func() []string, auth string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	auth = filepath.Join(dir, "auth")
	script := "#!/bin/sh\necho \"$*\" >>'" + log + "'\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = --authfile ]; then cp -p \"$2\" '" + auth + "'; fi\n  shift\ndone\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "skopeo"), []byte(script), 0o700); err != nil { //nolint:gosec // G306: a stand-in skopeo the test runs
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []string {
		b, err := os.ReadFile(log) //nolint:gosec // G304: the path is a file in the test's own temporary folder
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}, auth
}

func TestOriginCopy(t *testing.T) {
	const name, firstParty = "openova-io/openova/", "ghcr.io/openova-io/openova/"
	const user, pw = "robot$openova-warmup", "origin-pw"
	index := map[string]bool{name + "sovereign-ops": true, name + "half": true}
	ghcr := httptest.NewServer(newStub(stubOptions{indexed: index, absent: map[string]bool{name + "unpublished": true}}))
	t.Cleanup(ghcr.Close)
	base, _ := origin(t, stubOptions{user: user, password: pw,
		absent:    map[string]bool{name + "continuum-controller": true, name + "sovereign-ops": true, name + "unpublished": true},
		stale:     map[string]bool{name + "catalyst-ui": true},
		childless: map[string]bool{name + "half": true}})
	env := map[string]string{"ORIGIN_USER": user, "ORIGIN_TOKEN": pw, "GHCR_USER": "", "GHCR_TOKEN": ""}
	args := []string{"origin-copy", "-origin", base, "-ghcr", ghcr.URL}
	from, to := "docker://"+strings.TrimPrefix(ghcr.URL, "http://")+"/", "docker://"+strings.TrimPrefix(base, "http://")+"/"

	// Only what is absent is copied, whole, from the digest that was read.
	for _, c := range []struct{ label, image string }{
		{"an absent image", "continuum-controller"},
		{"an absent index", "sovereign-ops"},
		{"ghcr's index at the origin without its image", "half"},
	} {
		calls, auth := fakeSkopeo(t, "exit 0")
		rc, out := runWith(t, env, firstParty+c.image+":920753e\n"+firstParty+"catalyst-api:1\n", args...)
		want(t, c.label, rc, 0, out, `(?m)^COPIED `+firstParty+c.image+`:920753e sha256:[0-9a-f]{64}$`)
		want(t, "  counted once", rc, 0, out, `(?m)^ORIGIN-COPY 2 first-party image\(s\): 1 copied to `)
		got := calls()
		pattern := ` copy .*--preserve-digests --multi-arch all .* ` + regexp.QuoteMeta(from+name+c.image) + `@sha256:[0-9a-f]{64} ` + regexp.QuoteMeta(to+name+c.image) + `:920753e$`
		if len(got) != 1 || !regexp.MustCompile(pattern).MatchString(got[0]) {
			t.Fatalf("%s: skopeo was called as %q, want one call matching %q", c.label, got, pattern)
		}
		if strings.Contains(got[0], pw) {
			t.Errorf("%s: the credential is on skopeo's command line", c.label)
		}
		if st, err := os.Stat(auth); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: the credentials file: %v, %v, want mode 0600", c.label, st, err)
		}
		// The digest copied is the one ghcr serves under the tag.
		have, err := pull(newClient(context.Background(), 0, "", ""), ghcr.URL, name+c.image, "920753e")
		digest := have.index
		if digest == "" {
			digest = have.image
		}
		if err != nil || !strings.Contains(got[0], "@"+digest+" ") {
			t.Errorf("%s: copied %q, ghcr serves %s (%v)", c.label, got[0], digest, err)
		}
	}

	// Nothing to write: skopeo is never started.
	calls, _ := fakeSkopeo(t, "exit 0")
	rc, out := runWith(t, env, firstParty+"catalyst-api:1\n", args...)
	want(t, "an image already there", rc, 0, out, `^ORIGIN-COPY 1 first-party image\(s\): 0 copied to `)
	rc, out = runWith(t, env, firstParty+"catalyst-ui:1\n", args...)
	want(t, "another digest under the tag is never overwritten", rc, 0, out, `(?m)^LEFT .*catalyst-ui:1: the origin's tag carries another digest`)
	rc, out = runWith(t, env, firstParty+"unpublished:1\n", args...)
	want(t, "an image ghcr lacks", rc, 0, out, `(?m)^LEFT .*unpublished:1: ghcr does not serve it whole`)
	rc, out = runWith(t, env, firstParty+"catalyst-api:1\n", "origin-copy", "-origin", "http://127.0.0.1:1", "-ghcr", ghcr.URL, "-retry-pause", "0s")
	want(t, "an origin that cannot be reached", rc, 2, out, `(?m)^CANNOT READ `)
	rc, out = runWith(t, env, "docker.io/library/busybox:1\n", args...)
	want(t, "an image that is not first-party", rc, 2, out, `(?m)^CANNOT READ docker.io/library/busybox:1: not a first-party image`)
	if got := calls(); got != nil {
		t.Errorf("nothing was to be copied, skopeo was called as %q", got)
	}

	// A copy that fails says the registry's words. Its retries are skopeo's own.
	calls, _ = fakeSkopeo(t, "echo 'level=fatal msg=\"writing manifest: denied: quota exceeded\"' >&2\nexit 1")
	rc, out = runWith(t, env, firstParty+"continuum-controller:920753e\n", args...)
	want(t, "a refused copy", rc, 1, out, `(?m)^COPY FAILED .*continuum-controller:920753e: exit status 1: .*denied: quota exceeded`)
	if got := calls(); len(got) != 1 || !strings.Contains(got[0], " --retry-times 5 ") {
		t.Errorf("a refused copy: skopeo was called as %q, want once with --retry-times 5", got)
	}

	t.Setenv("PATH", t.TempDir())
	rc, out = runWith(t, env, firstParty+"continuum-controller:920753e\n", args...)
	want(t, "no skopeo and an image to copy", rc, 1, out, `(?m)^COPY FAILED .*"skopeo": executable file not found`)
	rc, out = runWith(t, env, firstParty+"catalyst-api:1\n", args...)
	want(t, "no skopeo and nothing to copy", rc, 0, out, `^ORIGIN-COPY 1 `)

	env["ORIGIN_TOKEN"] = ""
	rc, out = runWith(t, env, firstParty+"catalyst-api:1\n", args...)
	want(t, "no origin credential", rc, 2, out, `(?m)^ORIGIN-COPY CANNOT READ: no origin credential`)
}

// TestOriginCopyBlobs: the origin has ghcr's manifest and not every blob of it.
func TestOriginCopyBlobs(t *testing.T) {
	const user, pw = "robot$openova-warmup", "origin-pw"
	const hosted, through = "ghcr.io/openova-io/openova/", "ghcr.io/openova-io/"
	broken := map[string]bool{"openova-io/openova/no-config": true, "openova-io/agenity": true}
	holed := map[string]bool{"openova-io/openova/no-layer": true, "openova-io/openova-mcp": true}
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	st, base, _ := originStub(t, stubOptions{user: user, password: pw, noConfig: broken, noLayer: holed, absent: map[string]bool{"openova-io/ops-records": true}})
	env := map[string]string{"ORIGIN_USER": user, "ORIGIN_TOKEN": pw, "GHCR_USER": "", "GHCR_TOKEN": ""}
	args := []string{"origin-copy", "-origin", base, "-ghcr", ghcr.URL, "-settle-every", "10ms"}

	// The hosted project: the copy runs again, and the blob it left out is sent.
	for _, image := range []string{"no-config", "no-layer"} {
		calls, _ := fakeSkopeo(t, "exit 0")
		rc, out := runWith(t, env, hosted+image+":1\n", args...)
		want(t, image+" is copied again", rc, 0, out, `(?m)^COPIED `+hosted+image+`:1 sha256:[0-9a-f]{64} \(1 blob\(s\) sent again\)$`)
		if got := calls(); len(got) != 1 || !strings.HasSuffix(got[0], "/openova-io/openova/"+image+":1") {
			t.Errorf("%s: skopeo was called as %q, want once", image, got)
		}
	}

	// The pull-through project: nobody pushes, a GET fills.
	calls, _ := fakeSkopeo(t, "exit 0")
	rc, out := runWith(t, env, through+"openova-mcp:1\n", args...)
	want(t, "an absent layer is fetched through the project", rc, 0, out, `(?m)^COPIED `+through+`openova-mcp:1 sha256:[0-9a-f]{64} \(1 layer\(s\) fetched through the pull-through project\)$`)
	_, log := st.record()
	if get := "GET /v2/proxy-ghcr/openova-io/openova-mcp/blobs/" + stubLayer1; !slices.Contains(log, get) {
		t.Errorf("the origin was not asked %q", get)
	}
	rc, out = runWith(t, env, through+"openova-mcp:1\n", args...)
	want(t, "and then it is there", rc, 0, out, `^ORIGIN-COPY 1 first-party image\(s\): 0 copied to `)
	rc, out = runWith(t, env, through+"agenity:1\n", args...)
	want(t, "a config the project does not serve is not hidden", rc, 1, out, `(?m)^COPY FAILED `+through+`agenity:1: the origin's pull-through project does not serve 1 of its 2 blobs, first the config `)
	rc, out = runWith(t, env, through+"ops-records:1\n", args...)
	want(t, "an image the project does not serve", rc, 0, out, `(?m)^LEFT `+through+`ops-records:1: the origin's pull-through project does not serve it`)
	if got := calls(); got != nil {
		t.Errorf("skopeo was started for the pull-through project: %q", got)
	}
}

// TestOneSkopeo: the cut and the warm-up write to the same project, so they
// install the same skopeo, by version and checksum.
func TestOneSkopeo(t *testing.T) {
	pin := regexp.MustCompile(`(?m)^ +(SKOPEO_(?:VERSION|URL|SHA256): '[^']+')$`)
	read := func(file string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", ".github", "workflows", file)) //nolint:gosec // G304: a workflow of this repository
		if err != nil {
			t.Fatal(err)
		}
		var pins []string
		for _, m := range pin.FindAllStringSubmatch(string(b), -1) {
			pins = append(pins, m[1])
		}
		if len(pins) != 3 {
			t.Fatalf("%s pins %q, want one SKOPEO_VERSION, SKOPEO_URL and SKOPEO_SHA256", file, pins)
		}
		return strings.Join(pins, "\n")
	}
	if cut, warm := read("cut-release-candidate.yaml"), read("warmup-bastion-harbor.yaml"); cut != warm {
		t.Errorf("the cut pins\n%s\nthe warm-up pins\n%s", cut, warm)
	}
}
