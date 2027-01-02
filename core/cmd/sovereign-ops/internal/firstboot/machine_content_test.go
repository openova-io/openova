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
		{path: "etc/node-content/architecture", data: "arm64\n"}, // the stand-in's kind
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

func TestTheNodeContentIsLaidOnAPreparedMachineOnly(t *testing.T) {
	s := newStandIn(t)
	layer, sum := packed(t, goodLayer())
	before := s.state()
	if _, err := s.m.content(context.Background(), strings.NewReader(layer), "v9-k3s1-1", sum); err == nil || !strings.Contains(err.Error(), "not prepared") {
		t.Fatalf("a machine that is not prepared: %v", err)
	}
	if d := diff(before, s.state()); len(d) > 0 {
		t.Fatalf("changed: %v", d)
	}
	s.ready(testPlan(diskA, diskB))
	out, err := s.m.content(context.Background(), strings.NewReader(layer), "v9-k3s1-1", sum)
	if err != nil || len(out) != 1 || !strings.HasPrefix(out[0], contentReady) {
		t.Fatalf("%v, %v", out, err)
	}
	if s.read(contentVersion) != "v9-k3s1-1\n" || s.read("/usr/local/bin/k3s") != "the engine" {
		t.Fatal("the content is not there")
	}
	// Again, with the cluster running: nothing is written.
	s.units["k3s"] = true
	s.put("/usr/local/bin/k3s", "as it runs")
	if _, err := s.m.content(context.Background(), strings.NewReader(layer), "v9-k3s1-1", sum); err != nil || s.read("/usr/local/bin/k3s") != "as it runs" {
		t.Fatalf("a second run wrote the content again: %v", err)
	}
	if _, err := s.m.content(context.Background(), strings.NewReader(layer), "v10-k3s1-1", sum); err == nil || s.read(contentVersion) != "v9-k3s1-1\n" {
		t.Fatalf("a running cluster got other content: %v", err)
	}
	// The preparation finds its own content and a removal takes it away.
	s.units["k3s"] = false
	s.ready(testPlan(diskA, diskB))
	if _, err := s.m.remove(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	for _, f := range goodLayer() {
		if s.m.exists("/" + f.path) {
			t.Errorf("%s is left", f.path)
		}
	}
}

func TestContentThatIsNotWholeLeavesNoMark(t *testing.T) {
	good := goodLayer()
	other := slices.Clone(good)
	other[2].data = "another engine"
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
		"a missing file":          {files: good[:2]},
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

// laidAgain is the good layer with other marks and their sums.
func laidAgain(arch string) []layerFile {
	files := goodLayer()
	list := ""
	files[0].data = arch
	if arch == "" {
		files = files[1:]
	}
	for _, f := range files[:len(files)-1] {
		list += sumOf(f.data) + "  " + f.path + "\n"
	}
	files[len(files)-1].data = list
	return files
}

// The content of another processor kind is refused by name before one of its
// files is laid: also the program that reads it stays the one that runs.
func TestContentOfAnotherProcessorKindIsNotLaid(t *testing.T) {
	for name, c := range map[string]struct{ arch, want string }{
		"another kind": {"amd64\n", "the content is for amd64 and this machine is arm64"},
		"no kind":      {"", "does not name the processor kind"},
		"an empty one": {"\n", "the content is for  and this machine is arm64"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.ready(testPlan(diskA, diskB))
			s.put("/usr/local/bin/sovereign-ops", "the program that runs")
			before := s.state()
			layer, sum := packed(t, laidAgain(c.arch))
			out, err := s.m.content(context.Background(), strings.NewReader(layer), "v9-k3s1-1", sum)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, %v", out, err)
			}
			if s.m.exists(contentVersion) {
				t.Fatal("the mark that the content is whole is there")
			}
			if c.arch != "" {
				if d := diff(before, s.state()); len(d) > 0 {
					t.Fatalf("laid: %v", d)
				}
			}
			layer, sum = packed(t, goodLayer())
			if _, err := s.m.content(context.Background(), strings.NewReader(layer), "v9-k3s1-1", sum); err != nil {
				t.Fatalf("the right content after it: %v", err)
			}
		})
	}
}

func TestAMachineOfAnotherInstallationIsLeftAlone(t *testing.T) {
	s := newStandIn(t)
	p := testPlan(diskA, diskB)
	p.Installation = "one"
	s.ready(p)
	before := s.state()
	p.Installation = "two"
	if _, err := s.m.prepare(context.Background(), p); err == nil || !strings.Contains(err.Error(), "another installation") {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := Main(context.Background(), []string{"machine-remove", "--installation=two", "--erase-data", "--root=" + s.root}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "nothing was removed") {
		t.Fatalf("remove: %v", err)
	}
	if d := diff(before, s.state()); len(d) > 0 {
		t.Fatalf("changed: %v", d)
	}
	if _, err := s.m.remove(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if rec, err := s.m.loadRecord(); err != nil || rec == nil || rec.Installation != "one" {
		t.Fatalf("the kept data has no owner: %+v, %v", rec, err)
	}
}

// A caller whose variable is not set asked for the guard: it is no call without one.
func TestAnEmptyInstallationIsRefused(t *testing.T) {
	for _, installation := range []string{"one", ""} {
		for _, args := range [][]string{{"--installation="}, {"--installation", ""}, {"--installation= "}} {
			for _, more := range [][]string{nil, {"--erase-data"}} {
				s := newStandIn(t)
				p := testPlan(diskA)
				p.Installation = installation
				s.ready(p)
				before := s.state()
				call := slices.Concat([]string{"machine-remove", "--root=" + s.root}, args, more)
				if _, err := Main(context.Background(), call, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "--installation is empty, so nothing was removed") {
					t.Fatalf("%q: %v", call, err)
				}
				if d := diff(before, s.state()); d != nil {
					t.Fatalf("%q changed: %v", call, d)
				}
			}
		}
	}
	if _, err := Main(context.Background(), []string{"machine-check", "--installation=", "--plan=x"}, &bytes.Buffer{}); err == nil || err.Error() != machineUsage {
		t.Errorf("another action takes it: %v", err)
	}
}

// The data of an installation that has a name is erased only by its name, and
// the refusal gives the call that does it.
func TestDataIsErasedOnlyByTheInstallationsName(t *testing.T) {
	s := newStandIn(t)
	p := testPlan(diskA)
	p.Installation = "one"
	s.ready(p)
	s.install()
	refused := func() {
		t.Helper()
		before := s.state()
		s.cmds = nil
		out, err := s.m.remove(context.Background(), true)
		if err == nil || !strings.Contains(err.Error(), `"one"`) || !strings.Contains(strings.Join(out, ""), `machine-remove --installation=\"one\" --erase-data`) {
			t.Fatalf("%v, %v", out, err)
		}
		if d := diff(before, s.state()); d != nil || s.cmds != nil {
			t.Fatalf("changed: %v, ran: %v", d, s.cmds)
		}
	}
	refused()
	out, err := s.m.remove(context.Background(), false)
	s.must(err)
	if !strings.Contains(out[0], `"check":"installation"`) || !strings.Contains(out[0], `"subject":"one"`) {
		t.Errorf("the first finding does not name what is removed: %s", out[0])
	}
	refused() // also when only the data is left
	if _, err := s.m.prepare(context.Background(), p); err == nil || !strings.Contains(err.Error(), `machine-remove --installation="one" --erase-data`) {
		t.Errorf("the way out is not the one that works: %v", err)
	}
	if out, err := s.m.removeOf(context.Background(), "one", true); err != nil || s.m.exists(machineRecord) || !strings.Contains(out[0], `"subject":"one"`) {
		t.Errorf("%v, %v", out, err)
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
