package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const kitFolder = "clusters/_template/bootstrap-kit"

var modelImageForm = regexp.MustCompile(regexp.QuoteMeta(imagePrefix) + `([a-z0-9.-]+)(@sha256:[0-9a-f]{64})?`)

// check holds the list and the bootstrap kit against each other.
func check(root string, l list) ([]string, error) {
	findings := wellFormed(l)
	files, err := filepath.Glob(filepath.Join(root, kitFolder, "*.yaml"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s holds no .yaml file", kitFolder)
	}
	named := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f) //nolint:gosec // G304: a file of the kit
		if err != nil {
			return nil, err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			where := fmt.Sprintf("%s/%s:%d", kitFolder, filepath.Base(f), i+1)
			if strings.Contains(line, "hf://") {
				findings = append(findings, "M2 "+where+": the kit names a model of the public hub; name its model image by digest")
			}
			for _, g := range modelImageForm.FindAllStringSubmatch(line, -1) {
				m, ok := l.model(g[1])
				if !ok || g[2] != "@"+m.Digest {
					findings = append(findings, "M3 "+where+": "+g[0]+" is not an image and digest of models.json")
					continue
				}
				named[m.Name] = true
			}
		}
	}
	for _, m := range l.Models {
		if !named[m.Name] {
			findings = append(findings, "M3 models.json: no file of "+kitFolder+" names "+m.image()+"@"+m.Digest)
		}
	}
	return findings, nil
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// kit writes one slot file into a repository tree.
func kit(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, kitFolder)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "42-test.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func exampleList() list {
	return list{
		CopyProgram: copyProgram{Layer: "sha256:" + strings.Repeat("c", 64), Path: "bin/[", Size: 1, SHA256: strings.Repeat("d", 64)},
		Models: []model{{
			Name: "example", Repository: "org/example", Revision: strings.Repeat("a", 40), License: "MIT",
			Digest: "sha256:" + strings.Repeat("b", 64),
			Files:  []file{{Path: "config.json", Size: 2, SHA256: strings.Repeat("e", 64)}},
		}},
	}
}

func TestCheckRules(t *testing.T) {
	good := "source: " + imagePrefix + "example@sha256:" + strings.Repeat("b", 64) + "\n"
	cases := []struct {
		name string
		kit  string
		edit func(*list)
		want string // the start of a finding; empty = no finding
	}{
		{name: "the kit names the listed digest", kit: "# before: hf://org/example\n" + good},
		{name: "M1 an entry without a digest", kit: good, edit: func(l *list) { l.Models[0].Digest = "" }, want: "M1 "},
		{name: "M1 an entry listed twice", kit: good, edit: func(l *list) { l.Models = append(l.Models, l.Models[0]) }, want: "M1 "},
		{name: "M1 a file outside the model", kit: good, edit: func(l *list) { l.Models[0].Files[0].Path = "../x" }, want: "M1 "},
		{name: "M1 no copy program", kit: good, edit: func(l *list) { l.CopyProgram = copyProgram{} }, want: "M1 "},
		{name: "M2 a model of the hub", kit: good + "other: hf://org/other\n", want: "M2 "},
		{name: "M3 another digest", kit: good + strings.ReplaceAll(good, "sha256:b", "sha256:f"), want: "M3 clusters/"},
		{name: "M3 no digest", kit: good + "x: oci://" + imagePrefix + "example:latest\n", want: "M3 clusters/"},
		{name: "M3 an image that is not listed", kit: good + strings.ReplaceAll(good, "model-example", "model-other"), want: "M3 clusters/"},
		{name: "M3 a listed image nobody names", kit: "source: none\n", want: "M3 models.json"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := exampleList()
			if c.edit != nil {
				c.edit(&l)
			}
			got, err := check(kit(t, c.kit), l)
			if err != nil {
				t.Fatal(err)
			}
			if c.want == "" {
				if len(got) != 0 {
					t.Fatalf("findings on a good tree: %q", got)
				}
				return
			}
			for _, f := range got {
				if strings.HasPrefix(f, c.want) {
					return
				}
			}
			t.Fatalf("no finding %q in %q", c.want, got)
		})
	}
}

// The committed list and the committed kit agree, and the kit names no model of the hub.
func TestCommittedTree(t *testing.T) {
	l, err := parseList(listJSON)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := check("../../../..", l)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Error(f)
	}
}

func TestCheckCannotReadATreeWithoutAKit(t *testing.T) {
	if _, err := check(t.TempDir(), exampleList()); err == nil {
		t.Fatal("a tree without a kit gave no error")
	}
}

// world serves one model and one busybox layer, and refuses a layer without the token.
func world(t *testing.T, files map[string][]byte) (source, copyProgram, model) {
	t.Helper()
	program := []byte("static cp")
	var layer bytes.Buffer
	z := gzip.NewWriter(&layer)
	tw := tar.NewWriter(z)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "bin/[", Mode: 0o755, Size: int64(len(program))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(program); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	c := copyProgram{Layer: "sha256:" + sum(layer.Bytes()), Path: "bin/[", Size: int64(len(program)), SHA256: sum(program)}
	m := exampleList().Models[0]
	m.Files = nil
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"token":"anonymous"}`) })
	mux.HandleFunc("/registry/blobs/"+c.Layer, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer anonymous" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(layer.Bytes())
	})
	for p, b := range files {
		m.Files = append(m.Files, file{Path: p, Size: int64(len(b)), SHA256: sum(b)})
		mux.HandleFunc("/hub/org/example/resolve/"+m.Revision+"/"+p, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(files[p]) })
	}
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return source{hub: s.URL + "/hub", registry: s.URL + "/registry", token: s.URL + "/token"}, c, m
}

func TestPackWritesTheModelAndIsRepeatable(t *testing.T) {
	files := map[string][]byte{"config.json": []byte("{}"), "onnx/model.onnx": []byte("weights"), "a.txt": []byte("a")}
	src, c, m := world(t, files)
	first := filepath.Join(t.TempDir(), "image")
	digest, err := pack(context.Background(), src, c, m, first)
	if err != nil {
		t.Fatal(err)
	}
	// The order of the list must not change the image.
	m.Files[0], m.Files[2] = m.Files[2], m.Files[0]
	again, err := pack(context.Background(), src, c, m, filepath.Join(t.TempDir(), "image"))
	if err != nil {
		t.Fatal(err)
	}
	if digest != again {
		t.Fatalf("the same files gave %s and %s", digest, again)
	}

	index, err := os.ReadFile(filepath.Join(first, "index.json")) //nolint:gosec // G304: a file in the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(index), digest) || !strings.Contains(string(index), m.tag()) {
		t.Fatalf("index.json names neither the digest nor the tag: %s", index)
	}
	got := map[string]string{}
	blobs, err := filepath.Glob(filepath.Join(first, "blobs", "sha256", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range blobs {
		body, err := os.ReadFile(b) //nolint:gosec // G304: a file in the test's own folder
		if err != nil {
			t.Fatal(err)
		}
		if sum(body) != filepath.Base(b) {
			t.Fatalf("the blob %s does not have its own digest", b)
		}
		if body[0] == '{' {
			continue
		}
		for tr := tar.NewReader(bytes.NewReader(body)); ; {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			content, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			got[h.Name] = string(content)
		}
	}
	for name, want := range map[string]string{"bin/cp": "static cp", "model/config.json": "{}", "model/onnx/model.onnx": "weights", "model/a.txt": "a"} {
		if got[name] != want {
			t.Errorf("%s holds %q, want %q", name, got[name], want)
		}
	}
}

func TestPackRefusesWhatIsNotListed(t *testing.T) {
	good := map[string][]byte{"config.json": []byte("{}")}
	cases := []struct {
		name string
		edit func(*copyProgram, *model, map[string][]byte)
	}{
		{"a file with other bytes", func(_ *copyProgram, _ *model, f map[string][]byte) { f["config.json"] = []byte("[]") }},
		{"a longer file", func(_ *copyProgram, _ *model, f map[string][]byte) { f["config.json"] = []byte("{} ") }},
		{"a shorter file", func(_ *copyProgram, _ *model, f map[string][]byte) { f["config.json"] = []byte("{") }},
		{"a file the hub does not have", func(_ *copyProgram, m *model, _ map[string][]byte) { m.Files[0].Path = "gone" }},
		{"another copy program", func(c *copyProgram, _ *model, _ map[string][]byte) { c.SHA256 = strings.Repeat("0", 64) }},
		{"a copy program the layer does not have", func(c *copyProgram, _ *model, _ map[string][]byte) { c.Path = "bin/gone" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string][]byte{"config.json": good["config.json"]}
			src, c, m := world(t, files)
			tc.edit(&c, &m, files)
			if digest, err := pack(context.Background(), src, c, m, filepath.Join(t.TempDir(), "image")); err == nil {
				t.Fatalf("pack gave %s and no error", digest)
			}
		})
	}
}

// A name the list does not hold is an error of the call, not of a file.
func TestPackOfAnUnknownModelIsAUsageError(t *testing.T) {
	if code := run(context.Background(), []string{"pack", "-out", t.TempDir(), "no-such-model"}, source{}, io.Discard, io.Discard); code != 2 {
		t.Fatalf("pack ended %d, want 2", code)
	}
}
