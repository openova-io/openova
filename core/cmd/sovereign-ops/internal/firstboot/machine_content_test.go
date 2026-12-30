package firstboot

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
)

type layerFile struct {
	path, data string
	kind       byte
}

func sumOf(data string) string {
	s := sha256.Sum256([]byte(data))
	return hex.EncodeToString(s[:])
}

func goodLayer() []layerFile {
	files := []layerFile{
		{path: "etc/node-content/version", data: "v9-k3s1-1\n"},
		{path: "usr/local/bin/k3s", data: "the engine"},
		{path: "usr/local/bin/sovereign-ops", data: "the program of the release"},
		{path: "var/lib/rancher/k3s/agent/images/images.tar.zst", data: "images"},
	}
	list := ""
	for _, f := range files {
		list += sumOf(f.data) + "  " + f.path + "\n"
	}
	return append(files, layerFile{path: "usr/local/share/node-content/SHA256SUMS", data: list})
}

func packed(t *testing.T, files []layerFile) (string, string) {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for _, f := range files {
		h := &tar.Header{Name: f.path, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(f.data))}
		if f.kind != 0 {
			h.Typeflag, h.Linkname, h.Size = f.kind, f.data, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if f.kind == 0 {
			if _, err := tw.Write([]byte(f.data)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String(), sumOf(b.String())
}

func TestContentThatIsNotWholeLeavesNoMark(t *testing.T) {
	good := goodLayer()
	other := slices.Clone(good)
	other[1].data = "another engine"
	outside := append(slices.Clone(good), layerFile{path: "etc/passwd", data: "x"})
	upwards := append(slices.Clone(good), layerFile{path: "usr/local/bin/../../../etc/shadow", data: "x"})
	extra := append(slices.Clone(good), layerFile{path: "usr/local/bin/ctr", data: "x"})
	link := append(slices.Clone(good), layerFile{path: "usr/local/bin/kubectl", data: "/bin/sh", kind: tar.TypeSymlink})
	whole, sum := packed(t, good)
	for name, c := range map[string]struct {
		files     []layerFile
		raw       string
		sum, want string
	}{
		"broken off":              {raw: whole[:len(whole)/2], sum: sum},
		"another layer":           {raw: whole, sum: sumOf("x")},
		"a changed file":          {files: other},
		"a file outside":          {files: outside},
		"a path upwards":          {files: upwards},
		"a file nobody listed":    {files: extra},
		"a link":                  {files: link},
		"a missing file":          {files: good[:1]},
		"another version":         {raw: whole, sum: sum, want: "v8-k3s1-1"},
		"no list, only a version": {files: good[:0]},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.ready(testPlan(diskA, diskB))
			passwd := s.read("/etc/passwd")
			if c.raw == "" {
				c.raw, c.sum = packed(t, c.files)
			}
			if c.want == "" {
				c.want = "v9-k3s1-1"
			}
			out, err := s.m.content(context.Background(), strings.NewReader(c.raw), c.want, c.sum)
			if err == nil {
				t.Fatalf("taken: %v", out)
			}
			if s.m.exists(contentVersion) || s.read("/etc/passwd") != passwd || s.m.exists("/etc/shadow") {
				t.Fatal("the mark is there or a file lies outside")
			}
			if _, err := s.m.content(context.Background(), strings.NewReader(whole), "v9-k3s1-1", sum); err != nil {
				t.Fatalf("the next run did not finish it: %v", err)
			}
		})
	}
}

func TestContentArguments(t *testing.T) {
	for _, args := range [][]string{
		{"machine-content"},
		{"machine-content", "--want=v1"},
		{"machine-content", "--want=v1", "--layer-sha256=short"},
		{"machine-content", "--want=v1", "--layer-sha256=" + sumOf("x"), "--plan=x"},
		{"machine-check", "--want=v1", "--plan=x"},
	} {
		if _, err := Main(context.Background(), append(args, "--root="+t.TempDir()), &bytes.Buffer{}); err == nil || err.Error() != machineUsage {
			t.Errorf("%v: %v", args, fmt.Sprint(err))
		}
	}
}
