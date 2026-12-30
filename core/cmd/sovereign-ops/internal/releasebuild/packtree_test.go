package releasebuild

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// sourceTree writes files, by their path, under a new folder and returns it.
func sourceTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// SOV-714: the packed module reads the files of infra/providers/_shared, and a
// day2 unit those of its pack, from its own folder, and holds them; the source
// tree stays as it was.
func TestPackTreeCarriesWhatItsModulesRead(t *testing.T) {
	files := map[string]string{
		"_shared/a.tftpl": "a\n", "_shared/k3s/b.txt": "b\n", "_shared/unread.txt": "u\n",
		"x/pack.yaml": "x\n", "x/profile.yaml": "p\n", "x/image/f": "f\n",
		"x/main.tf": "# reads ${path.module}/../_shared/gone\nlocals {\n  a = templatefile(\"${path.module}/../_shared/a.tftpl\", { b = file(\"${path.module}/../_shared/k3s/b.txt\") })\n" +
			"  p = file(\"${path.module}/profile.yaml\")\n  i = [for f in fileset(\"${path.module}/image\", \"*\") : file(\"${path.module}/image/${f}\")]\n}\nmodule \"seal\" {\n  source = \"./seal\"\n}\n",
		"x/seal/main.tf":            "locals { p = file(\"${path.module}/../profile.yaml\") }\n",
		"x/day2/pool/main.tf":       "locals { p = file(\"${path.module}/../../profile.yaml\") }\n",
		"x/tests/main.tftest.hcl":   "# ${path.module}/../_shared/a.tftpl\n",
		"x/day2/pool/tests/keep.tf": "locals { p = file(\"${path.module}/../../../gone\") }\n",
	}
	root := sourceTree(t, files)
	out := filepath.Join(t.TempDir(), "x")
	if err := PackTree(filepath.Join(root, "x"), out); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"_shared/a.tftpl": "a\n", "_shared/k3s/b.txt": "b\n", "day2/pool/_shared/profile.yaml": "p\n",
		"main.tf":               strings.ReplaceAll(files["x/main.tf"], "(\"${path.module}/../_shared/", "(\"${path.module}/_shared/"),
		"seal/main.tf":          files["x/seal/main.tf"],
		"day2/pool/main.tf":     "locals { p = file(\"${path.module}/_shared/profile.yaml\") }\n",
		"tests/main.tftest.hcl": files["x/tests/main.tftest.hcl"], "_shared/unread.txt": "",
	} {
		if got := string(readFile(filepath.Join(out, p))); got != want {
			t.Errorf("%s holds %q, want %q", p, got, want)
		}
	}
	for p, want := range files {
		if got := string(readFile(filepath.Join(root, p))); got != want {
			t.Errorf("the source %s changed to %q", p, got)
		}
	}
}

// SOV-714: a pack whose module would not find a file, or whose reads cannot be
// followed, is refused with the file, the line and the read.
func TestPackTreeRefusesAReadThePackDoesNotCarry(t *testing.T) {
	for name, tc := range map[string]struct{ file, body, want string }{
		"a shared file that is not there": {"x/main.tf", "\nx = file(\"${path.module}/../_shared/gone\")", "infra/providers/x/main.tf:2: reads ../_shared/gone, which the source tree does not hold"},
		"a file of the pack not there":    {"x/main.tf", "x = file(\"${path.module}/gone\")", "main.tf:1: reads gone, which"},
		"a file of another pack":          {"x/main.tf", "x = file(\"${path.module}/../y/f\")", "reads ../y/f, outside the pack"},
		"a file outside the packs":        {"x/main.tf", "x = file(\"${path.module}/../../f\")", "reads ../../f, outside the pack"},
		"a shared file of an open name":   {"x/main.tf", "x = file(\"${path.module}/../_shared/${var.f}\")", "only a file with a fixed name"},
		"a shared folder":                 {"x/main.tf", "x = fileset(\"${path.module}/../_shared/d\", \"*\")", "only a file with a fixed name"},
		"a path put together":             {"x/main.tf", "x = file(join(\"/\", [path.module, \"..\", \"y\"]))", "cannot be followed"},
		"the working folder":              {"x/main.tf", "x = file(\"${path.cwd}/f\")", "cannot be followed"},
		"a read without a folder":         {"x/main.tf", "x = filesha256(\"../_shared/a\")", "reads ../_shared/a, which is not below"},
		"a module of the unit's pack":     {"x/day2/u/main.tf", "module \"m\" {\n  source = \"../../seal\"\n}", "day2/u/main.tf:2: the module ../../seal lies outside"},
		"a second file of one name":       {"x/day2/u/main.tf", "x = [file(\"${path.module}/../../../_shared/a\"),\n  file(\"${path.module}/../../a\")]", "already reads another file of the name a"},
		"a configuration in JSON":         {"x/main.tf.json", "{}", "x/main.tf.json: a configuration"},
		"a _shared of the source":         {"x/_shared/f", "", "x/_shared: the source of a pack"},
	} {
		t.Run(name, func(t *testing.T) {
			root := sourceTree(t, map[string]string{"_shared/a": "a", "_shared/d/f": "f", "x/a": "other", "x/seal/main.tf": "", "y/f": "f", tc.file: tc.body})
			if err := os.WriteFile(filepath.Join(filepath.Dir(root), "f"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := PackTree(filepath.Join(root, "x"), filepath.Join(t.TempDir(), "x")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want a refusal that says %q", err, tc.want)
			}
		})
	}
}

// SOV-714: every provider pack of this repository, packed as a release packs
// it, holds each file that a module in it reads, in the folder OpenTofu
// fetches for that module. The reads are found here by their text alone.
func TestEveryProviderPackCarriesTheFilesItsModulesRead(t *testing.T) {
	const tree = "../../../../.."
	lay := &layout{dir: filepath.Join(t.TempDir(), "oci")}
	if _, err := providerPacks(tree, map[string]string{"REGISTRY_PATH_PROVIDER_PACKS": "packs", "REGISTRY_PATH_TOFU_PROVIDERS": "tofu"}, "1.4.0", lay, nil); err != nil {
		t.Fatal(err)
	}
	read := regexp.MustCompile(`\$\{path\.module\}/([^"$]+)"`)
	shared := 0
	for _, m := range lay.index {
		name := m.Annotations[refAnnotation]
		files := packedFiles(t, lay.dir, m.Digest)
		for f, body := range files {
			if !strings.HasSuffix(f, ".tf") || strings.Contains("/"+f, "/tests/") {
				continue
			}
			for _, line := range strings.Split(body, "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "#") {
					continue
				}
				for _, r := range read.FindAllStringSubmatch(line, -1) {
					at := path.Join(path.Dir(f), r[1])
					_, there := files[at]
					for other := range files {
						there = there || strings.HasPrefix(other, at+"/")
					}
					unit := ""
					if p := strings.Split(f, "/"); p[0] == "day2" {
						unit = p[0] + "/" + p[1] + "/"
					}
					if !there || !strings.HasPrefix(at, unit) {
						t.Errorf("%s: %s reads %s, which the folder OpenTofu fetches does not hold", name, f, r[1])
					}
					if strings.Contains(at, sharedDir+"/") {
						shared++
					}
				}
			}
		}
	}
	if len(lay.index) < 4 || shared < 8 {
		t.Errorf("%d packs with %d reads of a shared file: this test no longer sees the packs", len(lay.index), shared)
	}
}

// packedFiles are the files of the artifact with the manifest digest in the
// OCI layout dir.
func packedFiles(t *testing.T, dir, digest string) map[string]string {
	t.Helper()
	blob := func(d string) []byte {
		return readFile(filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(d, "sha256:")))
	}
	var man struct{ Layers []descriptor }
	if err := json.Unmarshal(blob(digest), &man); err != nil || len(man.Layers) != 1 {
		t.Fatalf("the manifest %s: %v, %d layers", digest, err, len(man.Layers))
	}
	zr, err := gzip.NewReader(bytes.NewReader(blob(man.Layers[0].Digest)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = string(b)
	}
}
