package releasebuild

import (
	"path/filepath"
	"strings"
	"testing"
)

// packK3sVersion reads the default of variable k3s_version line by line, apart
// from the builder's expression.
func packK3sVersion(text string) string {
	in := false
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, `variable "k3s_version"`):
			in = true
		case strings.HasPrefix(line, "}"):
			in = false
		case in && strings.HasPrefix(strings.TrimSpace(line), "default"):
			_, v, _ := strings.Cut(line, "=")
			return strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return ""
}

// k3s names the images that k3s itself starts on a node of each provider pack.
func (p *pullable) k3s(t *testing.T) {
	packs, err := filepath.Glob(filepath.Join(realTree, "infra", "providers", "*", "pack.yaml"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("the tree has no provider pack (%v): nothing was judged", err)
	}
	for _, pack := range packs {
		dir := filepath.Dir(pack)
		version := packK3sVersion(string(readFile(filepath.Join(dir, "variables.tf"))))
		if version == "" {
			t.Errorf("the pack %s names no k3s version in variable k3s_version: the images of its Kubernetes are not judged", filepath.Base(dir))
			continue
		}
		images := anyRef.FindAllString(stripCommentLines(string(readFile(filepath.Join(realTree, filepath.FromSlash(k3sImagesDir), version+".txt")))), -1)
		if len(images) == 0 {
			t.Errorf("%s has no list of the images of k3s %s, which the pack %s installs", k3sImagesDir, version, filepath.Base(dir))
		}
		for _, im := range images {
			p.name(t, im, "k3s "+version+" of the provider packs")
		}
	}
}

func TestTheImagesOfK3s(t *testing.T) {
	const pack, vars, list = "infra/providers/a/pack.yaml", "infra/providers/a/variables.tf", k3sImagesDir + "/v1.2.3+k3s1.txt"
	pinned := "variable \"other\" {\n  default = \"v9.9.9+k3s9\"\n}\n\nvariable \"k3s_version\" {\n  type        = string\n\n  description = \"the release {x}\"\n  default     = \"v1.2.3+k3s1\"\n}\n"
	for name, c := range map[string]struct {
		files   map[string]string
		images  string
		problem string
	}{
		"the list of the pack's version": {map[string]string{pack: "", vars: pinned, list: "# docker.io/x/comment:1\ndocker.io/x/dns:1\n\ndocker.io/x/pause:2\n"}, "docker.io/x/dns:1 docker.io/x/pause:2", ""},
		"a version without a list":       {map[string]string{pack: "", vars: pinned}, "", "installs k3s v1.2.3+k3s1, whose images " + list + " should list"},
		"an empty list":                  {map[string]string{pack: "", vars: pinned, list: "# none\n"}, "", "names no image"},
		"a version without a default": {map[string]string{pack: "", vars: "variable \"k3s_version\" {\n  type = string\n}\n\nvariable \"b\" {\n  default = \"v1.2.3+k3s1\"\n}\n",
			list: "docker.io/x/dns:1\n"}, "", "has no default"},
		"a pack without k3s":           {map[string]string{pack: "", vars: "variable \"b\" {}\n"}, "", ""},
		"a tree without provider pack": {map[string]string{"README": ""}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			images, problems, err := k3sImages(writeTree(t, c.files))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, f := range images {
				got = append(got, f.value)
			}
			if strings.Join(got, " ") != c.images {
				t.Errorf("images %v, want %q", got, c.images)
			}
			if text := strings.Join(problems, "\n"); !strings.Contains(text, c.problem) || (c.problem == "") != (text == "") {
				t.Errorf("problems %q, want %q", text, c.problem)
			}
		})
	}
}
