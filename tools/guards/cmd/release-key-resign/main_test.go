package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func dg(c string) string { return "sha256:" + strings.Repeat(c, 64) }

type art struct {
	Path   string   `json:"path"`
	Digest string   `json:"digest,omitempty"`
	Kind   string   `json:"kind"`
	Tags   []string `json:"tags,omitempty"`
}

// release writes a release.yaml in the JSON form the release builder writes.
func release(t *testing.T, schema string, arts []art) string {
	b, _ := json.Marshal(map[string]any{"schemaVersion": schema, "version": "0.0.0-resign", "channel": "edge", "artifacts": arts})
	return write(t, "release.yaml", string(b))
}

func write(t *testing.T, name, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func call(args ...string) (int, string, string) {
	var out, errw bytes.Buffer
	code := run(args, &out, &errw)
	return code, out.String(), errw.String()
}

func TestListKeepsTheChartsAndImagesOfGhcrOpenova(t *testing.T) {
	file := release(t, schemaVersion, []art{
		{"openova-io/bp-alpha", dg("a"), "chart", []string{"1.0.0"}},
		{"openova-io/bp-beta", dg("b"), "chart", []string{"1.10.0", "latest", "1.9.0"}},
		{"openova-io/openova/catalyst-api", dg("1"), "image", []string{"abc1234"}},
		{"openova-io/openova/pack", dg("d"), "provider-pack", nil},
		{"openova-io/openova/sovereign-ops", dg("8"), "image", nil},
		// An image of another registry that the proxy projects do not map: not of ghcr.io.
		{"openova-io/other", dg("0"), "image", nil},
		{"openova-io/provider-packs/example", dg("2"), "provider-pack", []string{"1.4.0"}},
		{"other/bp-gamma", dg("9"), "chart", []string{"0.1.0"}},
		{"proxy-dockerhub/library/nginx", dg("3"), "image", []string{"1.27"}},
		{"proxy-ghcr/fixture/other", dg("4"), "image", nil},
		{"proxy-ghcr/openova-io/agenity", dg("5"), "image", []string{"0.1.0"}},
		{"proxy-ghcr/openova-io/provider-z", dg("e"), "xpkg", nil},
		{"proxy-xpkg/crossplane-contrib/provider-x", dg("6"), "xpkg", nil},
		{"tofu-providers/hashicorp/random", dg("7"), "tofu-provider", nil},
	})
	code, out, errw := call("list", "-release", file)
	want := `{"include":[` +
		`{"kind":"chart","name":"ghcr.io/openova-io/bp-alpha","digest":"` + dg("a") + `","version":"1.0.0"},` +
		`{"kind":"chart","name":"ghcr.io/openova-io/bp-beta","digest":"` + dg("b") + `","version":"1.9.0"},` +
		`{"kind":"image","name":"ghcr.io/openova-io/openova/catalyst-api","digest":"` + dg("1") + `"},` +
		`{"kind":"image","name":"ghcr.io/openova-io/openova/sovereign-ops","digest":"` + dg("8") + `"},` +
		`{"kind":"image","name":"ghcr.io/openova-io/agenity","digest":"` + dg("5") + `"}]}` + "\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d, stdout:\n%s\nwant:\n%s\nstderr: %s", code, out, want, errw)
	}
	summary := "release-key-resign: 5 rows (2 charts, 3 images) of 14 artifacts; 0 of one address with a row merged into it; left out, not a chart or image under ghcr.io/openova-io: " +
		"[chart 1, image 3, provider-pack 2, tofu-provider 1, xpkg 2]\n"
	if errw != summary {
		t.Fatalf("stderr %q, want %q", errw, summary)
	}
}

func TestListRefuses(t *testing.T) {
	chart := art{"openova-io/bp-alpha", dg("a"), "chart", []string{"1.0.0"}}
	image := func(i int) art { return art{fmt.Sprintf("openova-io/openova/i%d", i), dg("c"), "image", nil} }
	images := func(n int) []art {
		var out []art
		for i := 0; i < n; i++ {
			out = append(out, image(i))
		}
		return out
	}
	for _, c := range []struct {
		name, schema string
		arts         []art
		want         string
	}{
		{"another schema", "release.catalyst.openova.io/v2", []art{chart}, `schemaVersion is "release.catalyst.openova.io/v2"`},
		{"no schema", "", []art{chart}, `schemaVersion is ""`},
		{"a kept chart without a digest", schemaVersion, []art{image(0), {"openova-io/bp-alpha", "", "chart", []string{"1.0.0"}}},
			`artifacts[1] openova-io/bp-alpha has the digest ""`},
		{"a short digest", schemaVersion, []art{{"openova-io/openova/api", "sha256:abc", "image", nil}, chart},
			`artifacts[0] openova-io/openova/api has the digest "sha256:abc"`},
		{"a digest of 65 hex characters", schemaVersion, []art{chart, {"openova-io/openova/api", dg("a") + "b", "image", nil}}, `artifacts[1] openova-io/openova/api has the digest`},
		{"a digest of 64 hex characters and a suffix", schemaVersion, []art{chart, {"openova-io/openova/api", dg("a") + ":x", "image", nil}}, `artifacts[1] openova-io/openova/api has the digest`},
		{"an upper-case digest on an artifact left out", schemaVersion, []art{chart, {"proxy-xpkg/p", "sha256:" + strings.Repeat("A", 64), "xpkg", nil}},
			`artifacts[1] proxy-xpkg/p has the digest`},
		{"a chart without a version tag", schemaVersion, []art{image(0), {"openova-io/bp-alpha", dg("a"), "chart", nil}},
			"the chart openova-io/bp-alpha@" + dg("a") + " has no tag that is a semantic version"},
		{"a chart whose only tag is not a semantic version", schemaVersion, []art{image(0), {"openova-io/bp-alpha", dg("a"), "chart", []string{"latest", "1.0"}}},
			"the chart openova-io/bp-alpha@" + dg("a") + " has no tag that is a semantic version"},
		{"nothing under ghcr.io/openova-io", schemaVersion, []art{{"proxy-dockerhub/library/nginx", dg("3"), "image", nil}},
			"lists no chart and no image under ghcr.io/openova-io"},
		{"no artifact", schemaVersion, nil, "lists no chart and no image under ghcr.io/openova-io"},
		{"257 rows", schemaVersion, images(257), "lists 257 charts and images under ghcr.io/openova-io, more than the 256 legs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out, errw := call("list", "-release", release(t, c.schema, c.arts))
			if code != 1 || out != "" || !strings.HasPrefix(errw, "::error::release-key-resign: ") || !strings.Contains(errw, c.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want exit 1, no matrix and %q", code, out, errw, c.want)
			}
		})
	}
	t.Run("256 rows are one full matrix", func(t *testing.T) {
		code, out, errw := call("list", "-release", release(t, schemaVersion, images(256)))
		var m struct{ Include []map[string]string }
		if err := json.Unmarshal([]byte(out), &m); code != 0 || err != nil || len(m.Include) != 256 || m.Include[255]["name"] != "ghcr.io/openova-io/openova/i255" {
			t.Fatalf("exit %d, %d rows, error %v, stderr %q", code, len(m.Include), err, errw)
		}
	})
}

// script writes an executable shell script.
func script(t *testing.T, name, body string) string {
	p := write(t, name, "#!/bin/sh\n"+body)
	b, err := exec.Command("chmod", "u+x", p).CombinedOutput() // #nosec G204 -- chmod of a file the test wrote
	if err != nil {
		t.Fatalf("chmod u+x %s: %v: %s", p, err, b)
	}
	return p
}

// standIn writes a cosign that logs its arguments, one call a line, and fails
// for every reference that holds $FAIL.
func standIn(t *testing.T) (program, log string) {
	program = script(t, "cosign", "printf '%s\\n' \"$*\" >> \"$COSIGN_LOG\"\n"+
		"case \"$*\" in *\"$FAIL\"*) echo 'error: no matching signatures' >&2; exit 1 ;; esac\n")
	log = filepath.Join(t.TempDir(), "calls.txt")
	t.Setenv("COSIGN_LOG", log)
	return program, log
}

func TestVerify(t *testing.T) {
	three := `{"include":[{"kind":"chart","name":"ghcr.io/openova-io/bp-alpha","digest":"` + dg("a") + `","version":"1.0.0"},` +
		`{"kind":"image","name":"ghcr.io/openova-io/openova/api","digest":"` + dg("b") + `"},` +
		`{"kind":"image","name":"ghcr.io/openova-io/agenity","digest":"` + dg("c") + `"}]}`
	calls := "verify --key /keys/release-cosign.pub --insecure-ignore-tlog=true ghcr.io/openova-io/bp-alpha@" + dg("a") + "\n" +
		"verify --key /keys/release-cosign.pub --insecure-ignore-tlog=true ghcr.io/openova-io/openova/api@" + dg("b") + "\n" +
		"verify --key /keys/release-cosign.pub --insecure-ignore-tlog=true ghcr.io/openova-io/agenity@" + dg("c") + "\n"
	for _, c := range []struct {
		name, matrix, fail string
		code               int
		calls              string
		says               []string
	}{
		{"every row verifies", three, "none", 0, calls, []string{"ok chart ghcr.io/openova-io/bp-alpha@" + dg("a") + "\n", "\nverified 3 of 3\n"}},
		{"one row does not verify, the others are still verified", three, dg("b"), 1, calls,
			[]string{"::error::not verified with the release key: image ghcr.io/openova-io/openova/api@" + dg("b"), "\nverified 2 of 3\n"}},
		{"no row verifies", three, "ghcr.io/openova-io/", 1, calls, []string{"\nverified 0 of 3\n"}},
		{"an empty matrix", `{"include":[]}`, "none", 1, "", nil},
		{"a matrix without include", `{}`, "none", 1, "", nil},
		{"a row with a bad digest", `{"include":[{"kind":"image","name":"ghcr.io/openova-io/openova/api","digest":"sha256:b"}]}`, "none", 1, "", nil},
		{"a row without a name", `{"include":[{"kind":"image","name":"","digest":"` + dg("b") + `"}]}`, "none", 1, "", nil},
		{"a bad last row is refused before cosign runs", strings.Replace(three, dg("c"), "sha256:c", 1), "none", 1, "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			cosign, log := standIn(t)
			t.Setenv("FAIL", c.fail)
			code, out, errw := call("verify", "-matrix", write(t, "matrix.json", c.matrix), "-key", "/keys/release-cosign.pub", "-cosign", cosign)
			got, _ := os.ReadFile(filepath.Clean(log))
			if code != c.code || string(got) != c.calls {
				t.Fatalf("exit %d (want %d), cosign calls:\n%s\nwant:\n%s\nstdout: %s\nstderr: %s", code, c.code, got, c.calls, out, errw)
			}
			for _, s := range c.says {
				if !strings.Contains(out, s) {
					t.Fatalf("stdout does not say %q:\n%s", s, out)
				}
			}
			if c.code == 1 && !strings.HasPrefix(errw, "::error::release-key-resign: ") {
				t.Fatalf("stderr %q names no refusal", errw)
			}
		})
	}
}

// TestUsage gives a rule other than the file one a readable file and a cosign that verifies, so only that rule exits 2.
func TestUsage(t *testing.T) {
	cosign, _ := standIn(t)
	t.Setenv("FAIL", "none")
	missing, garbage := filepath.Join(t.TempDir(), "absent.yaml"), write(t, "garbage.json", "{not json")
	rel := release(t, schemaVersion, []art{{"openova-io/openova/api", dg("a"), "image", nil}})
	m := write(t, "matrix.json", `{"include":[{"kind":"image","name":"ghcr.io/openova-io/openova/api","digest":"`+dg("a")+`"}]}`)
	for _, args := range [][]string{nil, {"sign"}, {"list"}, {"list", "-release", missing}, {"list", "-release", garbage}, {"list", "-release", rel, "extra"},
		{"verify", "-matrix", m, "-cosign", cosign}, {"verify", "-matrix", missing, "-key", "k"}, {"verify", "-matrix", garbage, "-key", "k", "-cosign", cosign},
		{"verify", "-matrix", m, "-key", "k", "-cosign", cosign, "extra"}, {"on-main", "-ref", "refs/heads/main", "extra"},
		{"chart", "-name", "n", "-version", "1.0.0", "-digest", dg("a")}, {"chart", "-name", "n", "-version", "1.0.0", "-digest", dg("a"), "-dest", rel + "/x"}} {
		if code, out, _ := call(args...); code != 2 || out != "" {
			t.Fatalf("%q: exit %d, stdout %q; want exit 2 and nothing", args, code, out)
		}
	}
}

func TestLowestVersion(t *testing.T) {
	for _, p := range [][2]string{{"1.9.0", "1.10.0"}, {"1.10.0", "2.0.0"}, {"0.9.9", "0.10.0"}, {"1.0.0-rc.1", "1.0.0"}, {"1.0.0-rc.2", "1.0.0-rc.10"},
		{"1.0.0-alpha", "1.0.0-alpha.1"}, {"1.0.0-1", "1.0.0-alpha"}, {"1.0.0-beta", "1.0.0-rc"}, {"v1.2.3", "1.2.4"}} {
		if !lessVersion(p[0], p[1]) || lessVersion(p[1], p[0]) {
			t.Errorf("%s is not ordered before %s", p[0], p[1])
		}
	}
}

// TestListMergesOneAddress: every combination of the kinds of two artifacts of one address.
func TestListMergesOneAddress(t *testing.T) {
	x := map[string]art{"chart": {"openova-io/x", dg("5"), "chart", []string{"1.0.0"}}, "image": {"proxy-ghcr/openova-io/x", dg("5"), "image", nil}}
	row := func(kind, version string) string {
		return `{"kind":"` + kind + `","name":"ghcr.io/openova-io/x","digest":"` + dg("5") + map[bool]string{true: `","version":"` + version}[version != ""] + `"}`
	}
	for _, c := range []struct{ first, second, kept string }{
		{"image", "image", row("image", "")}, {"image", "chart", row("chart", "2.0.0")}, {"chart", "image", row("chart", "1.0.0")}, {"chart", "chart", row("chart", "1.0.0")},
	} {
		t.Run(c.first+" then "+c.second, func(t *testing.T) {
			b := x[c.second]
			b.Tags = map[bool][]string{true: {"2.0.0"}}[c.second == "chart"]
			code, out, errw := call("list", "-release", release(t, schemaVersion,
				[]art{{"openova-io/openova/api", dg("1"), "image", nil}, x[c.first], b, {"proxy-ghcr/openova-io/x", dg("9"), "image", nil}}))
			want := `{"include":[{"kind":"image","name":"ghcr.io/openova-io/openova/api","digest":"` + dg("1") + `"},` + c.kept +
				`,{"kind":"image","name":"ghcr.io/openova-io/x","digest":"` + dg("9") + `"}]}` + "\n"
			if code != 0 || out != want || !strings.Contains(errw, ": 3 rows") || !strings.Contains(errw, "; 1 of one address with a row merged into it;") {
				t.Fatalf("exit %d, stdout:\n%s\nwant:\n%s\nstderr: %s", code, out, want, errw)
			}
		})
	}
}

func TestOnMain(t *testing.T) {
	for _, ref := range []string{"refs/heads/main", "refs/heads/feature", "refs/heads/main-x", "refs/tags/main", "main", ""} {
		t.Run(ref, func(t *testing.T) {
			code, out, errw := call("on-main", "-ref", ref)
			want := map[bool]string{false: `::error::release-key-resign: this run is on "` + ref + `"; it signs with the release key, which is used on refs/heads/main only. Start it on main.` + "\n"}[ref == "refs/heads/main"]
			if code != map[bool]int{false: 1}[want == ""] || out != "" || errw != want {
				t.Fatalf("exit %d, stdout %q, stderr %q; want %q", code, out, errw, want)
			}
		})
	}
}

// TestChart: every combination of how helm ends, the Digest lines it prints and the packaged
// charts it writes: only a pull that ends well, prints the listed digest once and writes one
// packaged chart, not empty, passes.
func TestChart(t *testing.T) {
	helm := script(t, "helm", "printf '%s\\n' \"$*\" >> \"$HELM_LOG\"\ncase $CHARTS in one|two|empty) printf x > \"$6/x-1.0.0.tgz\" ;; esac\n"+
		"case $CHARTS in two) printf x > \"$6/x-2.0.0.tgz\" ;; empty) : > \"$6/x-1.0.0.tgz\" ;; esac\n"+
		"echo 'Pulled: ghcr.io/openova-io/x:1.0.0'\nprintf '%s' \"$DIGEST_LINES\"\nexit \"$HELM_EXIT\"\n")
	listed := dg("a")
	lines := map[string]string{"listed": "Digest: " + listed + "\n", "other": "Digest: " + dg("b") + "\n", "none": "",
		"malformed": "Digest: sha256:abc\n", "twice": "Digest: " + listed + "\nDigest: " + listed + "\n"}
	for _, exit := range []string{"0", "1"} {
		for _, digest := range []string{"listed", "other", "none", "malformed", "twice"} {
			for _, charts := range []string{"one", "none", "two", "empty"} {
				t.Run(fmt.Sprintf("helm exits %s, digest %s, charts %s", exit, digest, charts), func(t *testing.T) {
					dest, log := filepath.Join(t.TempDir(), "chart"), filepath.Join(t.TempDir(), "calls.txt")
					for k, v := range map[string]string{"HELM_LOG": log, "HELM_EXIT": exit, "CHARTS": charts, "DIGEST_LINES": lines[digest]} {
						t.Setenv(k, v)
					}
					code, out, errw := call("chart", "-name", "ghcr.io/openova-io/x", "-version", "1.0.0", "-digest", listed, "-dest", dest, "-helm", helm)
					says := map[bool]string{true: "helm pull of ghcr.io/openova-io/x:1.0.0 failed: exit status 1"}[exit != "0"]
					switch {
					case says != "":
					case digest == "other":
						says = "ghcr.io/openova-io/x:1.0.0 has the digest " + dg("b") + ", and the release lists " + listed
					case digest != "listed":
						says = "Digest lines, not one sha256: and 64 hex characters, so the digest it pulled is not known; the release lists " + listed
					case charts != "one":
						says = map[string]string{"none": "wrote 0 packaged charts into " + dest + ", want one", "two": "wrote 2 packaged charts into " + dest + ", want one",
							"empty": "wrote an empty packaged chart " + dest + "/x-1.0.0.tgz"}[charts]
					}
					got, _ := os.ReadFile(filepath.Clean(log))
					if string(got) != "pull oci://ghcr.io/openova-io/x --version 1.0.0 --destination "+dest+"\n" || !strings.HasPrefix(errw, "Pulled: ghcr.io/openova-io/x:1.0.0\n") {
						t.Fatalf("helm calls %q, stderr %q", got, errw)
					}
					if says == "" && (code != 0 || out != "sbom-source=file:"+dest+"/x-1.0.0.tgz\n") ||
						says != "" && (code != 1 || out != "" || !strings.Contains(errw, "::error::release-key-resign: ") || !strings.Contains(errw, says)) {
						t.Fatalf("exit %d, stdout %q, stderr %q; want %q", code, out, errw, says)
					}
				})
			}
		}
	}
}
