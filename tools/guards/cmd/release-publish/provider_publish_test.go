package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The registry the publish step meets: one file for each address and tag, REG its folder. A push
// of a layout is a line of the log.
const standInOras = `#!/bin/bash
at() { echo "$REG/$(tr '/:' '__' <<< "$1")"; }
last="${!#}"
case "$1 $2" in
"cp --from-oci-layout")
  layout="${3%:*}"
  digest="$(jq -r '.manifests[0].digest' "$layout/index.json")"
  cp "$layout/blobs/sha256/${digest#sha256:}" "$(at "$4")"
  echo "$4" >> "$REG.log" ;;
"manifest fetch")
  if [ -n "$UNREADABLE" ] && [[ $last == "$UNREADABLE"* ]]; then echo "Error: status 500" >&2; exit 1; fi
  [ -f "$(at "$last")" ] || { echo "Error: $last: not found" >&2; exit 1; }
  if [ "$3" = --output ]; then cp "$(at "$last")" "$4"; else
    sum="$(sha256sum "$(at "$last")")"; echo "{\"digest\":\"sha256:${sum%% *}\"}"; fi ;;
*) exit 9 ;;
esac
`

// The public provider registry and its download host: ZIPS holds the authors' zips.
const standInCurl = `#!/bin/bash
last="${!#}"
case "$last" in
*/download/linux/*)
  file="terraform-provider-random_3.9.1_linux_${last##*/}.zip"
  sum="$(sha256sum "$ZIPS/$file")"; sum="${sum%% *}"
  if [ "$OTHER_SUM" = "${last##*/}" ]; then sum=00; fi
  echo "{\"download_url\":\"https://files.test/$file\",\"shasum\":\"$sum\",\"filename\":\"$file\"}" ;;
*)
  while [ "$1" != -o ]; do shift; done
  cp "$ZIPS/${last##*/}" "$2"
  if [ -n "$OTHER_BYTES" ]; then echo x >> "$2"; fi ;;
esac
`

// The publish step of mirror-tofu-providers.yaml, as it stands in the file, run against a stand-in
// registry and a stand-in provider registry. A published tag never moves: the version tag of the
// path before stays as an earlier release reads it, the new bytes get there under the tag of their
// digest, and the path of the release gets the version tag. A refusal pushes nothing.
func TestTheProviderPublishStepNeverMovesATag(t *testing.T) {
	for _, tool := range []string{"bash", "git", "jq", "yq", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is not on PATH", tool)
		}
	}
	const (
		source, version = "registry.opentofu.org/hashicorp/random", "3.9.1"
		before, now     = "reg.test/tofu-providers", "reg.test/tofu-providers-2"
		oldTag, newTag  = before + "/hashicorp/random:" + version, now + "/hashicorp/random:" + version
	)
	_, step, found := strings.Cut(strings.Join(workflowFile(t, "mirror-tofu-providers.yaml"), "\n"),
		"\n      - name: Build each listed package, check its digest, push what the origin lacks\n        run: |\n")
	if !found || strings.Contains(step, "\n      - name:") {
		t.Fatal("the publish step is not the last step of mirror-tofu-providers.yaml")
	}
	dir := t.TempDir()
	bin, zips, repo := filepath.Join(dir, "bin"), filepath.Join(dir, "zips"), filepath.Join(dir, "repo")
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		err := os.WriteFile(path, []byte(text), 0o700) // #nosec G306 -- the stand-in programs are run
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).Output() // #nosec G204 -- the command of this module and git
		if err != nil {
			t.Fatalf("%s %q: %v", name, args, err)
		}
		return strings.TrimSpace(string(out))
	}
	write(filepath.Join(dir, "step.sh"), strings.ReplaceAll("\n"+step, "\n          ", "\n"))
	write(filepath.Join(bin, "oras"), standInOras)
	write(filepath.Join(bin, "curl"), standInCurl)
	tool := filepath.Join(bin, "tofu-providers")
	run("go", "build", "-o", tool, "../tofu-providers")

	var files []string
	facts := ""
	for _, arch := range []string{"amd64", "arm64"} {
		run(tool, "stub", "-out", zips, "-source", source, "-version", version, "-platform", "linux/"+arch)
		file := filepath.Join(zips, "terraform-provider-random_"+version+"_linux_"+arch+".zip")
		b, err := os.ReadFile(file) // #nosec G304 -- the zip made above
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
		facts += fmt.Sprintf("  linux/%s %d sha256:%x\n", arch, len(b), sha256.Sum256(b))
	}
	// pack returns the digest and the bytes of the index over the given zips.
	pack := func(name string, zips ...string) (string, string) {
		layout := filepath.Join(dir, name)
		digest := run(tool, append([]string{"pack", "-out", layout, "-version", version}, zips...)...)
		b, err := os.ReadFile(filepath.Join(layout, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))) // #nosec G304 -- the layout made above
		if err != nil {
			t.Fatal(err)
		}
		return digest, string(b)
	}
	_, one := pack("one", files[0])
	digest, both := pack("both", files...)
	digestTag := before + "/hashicorp/random:digest-" + strings.TrimPrefix(digest, "sha256:")
	run("git", "init", "-q", repo)
	write(filepath.Join(repo, "infra/providers/alpha/pack.yaml"), "spec:\n  tofuProviders: [{source: "+source+"}]\n")
	write(filepath.Join(repo, "infra/providers/alpha/tofu-providers.txt"), source+" "+version+" "+digest+"\n"+facts)
	write(filepath.Join(repo, "list.yaml"), "data:\n  providers: |\n    "+source+" "+version+" "+digest+"\n")
	other := `{"manifests":[{"digest":"sha256:00","size":1,"platform":{"os":"linux","architecture":"amd64"}}]}`

	for _, c := range []struct {
		name   string
		holds  map[string]string // what the origin holds before
		env    string
		pushed []string
		says   string // of a refusal
	}{
		{name: "after the release before", holds: map[string]string{oldTag: one}, pushed: []string{digestTag, newTag}},
		{name: "a package never published", pushed: []string{digestTag, newTag}},
		{name: "again", holds: map[string]string{oldTag: one, digestTag: both, newTag: both}},
		{name: "cut between the two pushes", holds: map[string]string{oldTag: one, digestTag: both}, pushed: []string{newTag}},
		{name: "the path before holds another zip", holds: map[string]string{oldTag: other}, says: "would get another zip"},
		{name: "the new tag names another index", holds: map[string]string{oldTag: one, newTag: one}, says: "A published tag never moves"},
		{name: "the digest tag names another index", holds: map[string]string{oldTag: one, digestTag: one}, says: "A published tag never moves"},
		{name: "the path before cannot be read", holds: map[string]string{oldTag: one}, env: "UNREADABLE=" + before + "/", says: "cannot be read"},
		{name: "the new path cannot be read", holds: map[string]string{oldTag: one}, env: "UNREADABLE=" + now + "/", says: "cannot be read"},
		{name: "the registry gives another sum", holds: map[string]string{oldTag: one}, env: "OTHER_SUM=arm64", says: "the registry gives the SHA-256 00"},
		{name: "the zip has other bytes", holds: map[string]string{oldTag: one}, env: "OTHER_BYTES=1", says: "the zip has SHA-256"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := t.TempDir()
			reg := filepath.Join(w, "reg")
			at := func(address string) string {
				return filepath.Join(reg, strings.NewReplacer("/", "_", ":", "_").Replace(address))
			}
			write(reg+".log", "")
			for address, text := range c.holds {
				write(at(address), text)
			}
			if err := os.MkdirAll(reg, 0o750); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", filepath.Join(dir, "step.sh")) // #nosec G204 -- the step of the workflow of this repository
			cmd.Dir = repo
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "RUNNER_TEMP="+w, "REG="+reg, "ZIPS="+zips,
				"LIST=list.yaml", "MIRROR="+now, "DIGESTS="+before, "UNREADABLE=", "OTHER_SUM=", "OTHER_BYTES=", c.env)
			out, err := cmd.CombinedOutput()
			if (err != nil) != (c.says != "") || !strings.Contains(string(out), c.says) {
				t.Fatalf("the step ended with %v, want a refusal with %q:\n%s", err, c.says, out)
			}
			log, err := os.ReadFile(reg + ".log") // #nosec G304 -- the log of the stand-in
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Fields(string(log)); strings.Join(got, " ") != strings.Join(c.pushed, " ") {
				t.Errorf("pushed %q, want %q", got, c.pushed)
			}
			want := map[string]string{}
			for address, text := range c.holds {
				want[address] = text
			}
			for _, address := range c.pushed {
				want[address] = both
			}
			for address, text := range want {
				if b, err := os.ReadFile(at(address)); err != nil || string(b) != text {
					t.Errorf("%s holds %q (%v), want %q", address, b, err, text)
				}
			}
		})
	}
}
