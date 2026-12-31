package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
)

//go:embed models.json
var listJSON []byte

const imagePrefix = "ghcr.io/openova-io/openova/model-"

// file is one file of a model at its revision.
type file struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// model is one entry of the list.
type model struct {
	Name       string `json:"name"`
	Repository string `json:"repository"`
	Revision   string `json:"revision"`
	License    string `json:"license"`
	Digest     string `json:"digest"`
	Files      []file `json:"files"`
}

// copyProgram is the program an init container runs out of a model image: one
// regular file of one gzip layer of the public busybox image.
type copyProgram struct {
	Layer  string `json:"layer"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type list struct {
	CopyProgram copyProgram `json:"copyProgram"`
	Models      []model     `json:"models"`
}

func parseList(b []byte) (list, error) {
	var l list
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	err := d.Decode(&l)
	return l, err
}

func (l list) model(name string) (model, bool) {
	for _, m := range l.Models {
		if m.Name == name {
			return m, true
		}
	}
	return model{}, false
}

func (m model) image() string { return imagePrefix + m.Name }

// tag names the revision and the content, so a changed entry gets a new tag and
// a published tag is never moved.
func (m model) tag() string {
	return m.Revision[:12] + "-" + strings.TrimPrefix(m.Digest, "sha256:")[:12]
}

var (
	nameForm       = regexp.MustCompile(`^[a-z0-9]+([.-][a-z0-9]+)*$`)
	repositoryForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	revisionForm   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hexForm        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	digestForm     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func safePath(p string) bool {
	return p != "" && path.Clean(p) == p && !path.IsAbs(p) && p != ".." && !strings.HasPrefix(p, "../")
}

// wellFormed is rule M1.
func wellFormed(l list) []string {
	var out []string
	bad := func(format string, args ...any) { out = append(out, "M1 models.json: "+fmt.Sprintf(format, args...)) }
	if c := l.CopyProgram; !digestForm.MatchString(c.Layer) || !safePath(c.Path) || c.Size <= 0 || !hexForm.MatchString(c.SHA256) {
		bad("copyProgram needs layer, path, size and sha256")
	}
	if len(l.Models) == 0 {
		bad("it lists no model")
	}
	names := map[string]bool{}
	for _, m := range l.Models {
		if names[m.Name] {
			bad("%s is listed twice", m.Name)
		}
		names[m.Name] = true
		if !nameForm.MatchString(m.Name) || !repositoryForm.MatchString(m.Repository) || !revisionForm.MatchString(m.Revision) ||
			m.License == "" || !digestForm.MatchString(m.Digest) || len(m.Files) == 0 {
			bad("%q needs name, repository, a 40-digit revision, license, digest and files", m.Name)
		}
		paths := map[string]bool{}
		for _, f := range m.Files {
			if !safePath(f.Path) || f.Size <= 0 || !hexForm.MatchString(f.SHA256) || paths[f.Path] {
				bad("%s: the file %q needs a path inside the model, once, its size and its sha256", m.Name, f.Path)
			}
			paths[f.Path] = true
		}
	}
	return out
}
