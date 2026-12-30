package firstboot

import (
	"bytes"
	"context"
	"encoding/base64"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"sigs.k8s.io/yaml"
)

// documentLayouts are the layouts of a control plane whose document is an
// object, and the regions each has in the pack
// (infra/providers/aws/user_data_worst_case.json, documents). A layout taken
// out there is missed here.
var documentLayouts = map[string]int{
	"single region":                      1,
	"single region without workers":      1,
	"two regions":                        2,
	"six regions":                        6,
	"first region of a pair of clouds":   1,
	"second region of a pair of clouds":  1,
	"second region of a pair, no worker": 1,
}

// realDocuments renders the document of every control plane in every layout:
// the pack's own expressions and the shared template, evaluated by OpenTofu
// (tools/guards/cmd/first-boot-size, mode documents). The result is by layout
// and region code.
func realDocuments(t *testing.T) map[string]map[string][]byte {
	t.Helper()
	if _, err := exec.LookPath("tofu"); err != nil {
		if os.Getenv("FIRSTBOOT_TEMPLATE_CHECK") == "required" {
			t.Fatalf("tofu not on PATH but the template check is required: %v", err)
		}
		t.Skip("tofu not on PATH: the build workflow runs this comparison")
	}
	dir := t.TempDir()
	cmd := exec.Command("go", "run", "./cmd/first-boot-size", "documents", "-provider", "aws", "-dir", dir) // #nosec G204 -- the repository's own guard, into the test's folder
	cmd.Dir = filepath.Join("..", "..", "..", "..", "..", "tools", "guards")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("render the documents: %v\n%s", err, stderr.String())
	}
	docs := map[string]map[string][]byte{}
	files := os.DirFS(dir)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			t.Fatalf("the line %q is not a layout, a region and a file", line)
		}
		data, err := fs.ReadFile(files, f[2])
		if err != nil {
			t.Fatal(err)
		}
		if docs[f[0]] == nil {
			docs[f[0]] = map[string][]byte{}
		}
		docs[f[0]][f[1]] = data
	}
	return docs
}

// cloudInitFile is a file of a cloud-config as cloud-init writes it.
type cloudInitFile struct {
	mode    os.FileMode
	owner   string
	content string
}

// asCloudInit reads a document as cloud-init does, with a plain YAML parser
// that takes every key: the files by path, with cloud-init's defaults (mode
// 0644, owner root:root), and the commands. It shares no code with the
// program's parser but the YAML library.
func asCloudInit(t *testing.T, doc []byte) (map[string]cloudInitFile, []any) {
	t.Helper()
	var all map[string]any
	if err := yaml.Unmarshal(doc, &all); err != nil {
		t.Fatalf("the document is no YAML: %v", err)
	}
	files := map[string]cloudInitFile{}
	entries, _ := all["write_files"].([]any)
	for _, e := range entries {
		m, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("an entry of write_files is no map: %T", e)
		}
		text := func(key, or string) string {
			v, there := m[key]
			if !there {
				return or
			}
			s, ok := v.(string)
			if !ok {
				t.Fatalf("%v: %s is no text: %T", m["path"], key, v)
			}
			return s
		}
		mode, err := strconv.ParseUint(text("permissions", "0644"), 8, 32)
		if err != nil {
			t.Fatalf("%v: %v", m["path"], err)
		}
		content := text("content", "")
		switch enc := text("encoding", "text/plain"); enc {
		case "text/plain":
		case "b64", "base64":
			data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(content))
			if err != nil {
				t.Fatalf("%v: %v", m["path"], err)
			}
			content = string(data)
		default:
			t.Fatalf("%v: this test does not read the encoding %q", m["path"], enc)
		}
		p := text("path", "")
		if _, twice := files[p]; twice {
			t.Fatalf("%s is written twice", p)
		}
		files[p] = cloudInitFile{mode: os.FileMode(mode), owner: text("owner", "root:root"), content: content}
	}
	commands, _ := all["runcmd"].([]any)
	return files, commands
}

// TestEveryRealDocumentIsPlaced: the document of every control plane, in every
// layout and rendered from the pack and the shared template, is taken by the
// program's strict parser, and every file is placed where cloud-init would
// have written it, with its mode, its owner and its bytes, and no other file.
// A directive the template gains and the parser does not know fails here and
// not at a first boot.
func TestEveryRealDocumentIsPlaced(t *testing.T) {
	docs := realDocuments(t)
	got := map[string]int{}
	for layout, regions := range docs {
		got[layout] = len(regions)
	}
	if !maps.Equal(got, documentLayouts) {
		t.Errorf("the layouts and their regions are %v, want %v", got, documentLayouts)
	}
	for layout, regions := range docs {
		for region, doc := range regions {
			t.Run(layout+"/"+region, func(t *testing.T) { placedAsCloudInit(t, doc) })
		}
	}
}

func placedAsCloudInit(t *testing.T, doc []byte) {
	want, commands := asCloudInit(t, doc)
	b, _, log, s := documentBoot(t)
	s.object = doc
	b.doc = s.document(t)
	version, err := b.placeDocument(context.Background())
	if err != nil {
		t.Fatalf("the program refuses the document the pack renders: %v", err)
	}
	if call := []any{"sovereign-ops", "firstboot", "run", "--want=" + version}; len(commands) != 1 || version == "" || !slices.Equal(anys(commands[0]), call) {
		t.Errorf("the program read the version %q from the commands %v", version, commands)
	}
	// What cloud-init runs as is root; the test's own user stands for it.
	placed := map[string]bool{}
	err = filepath.WalkDir(b.root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, err := filepath.Rel(b.root, p)
		if err != nil {
			return err
		}
		w, ok := want["/"+rel]
		if !ok {
			if rel = "/" + rel; strings.HasPrefix(rel, stagingDir+"/") || strings.HasPrefix(rel, sealStaged+"/") || rel == etcdBackup {
				t.Errorf("%s is placed and not in the document", rel)
			}
			return nil // what the image carries
		}
		placed["/"+rel] = true
		info, err := e.Info()
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("no owner in the file's status")
		}
		if w.owner != "root:root" || int(st.Uid) != os.Getuid() || int(st.Gid) != os.Getgid() {
			t.Errorf("/%s: owner %d:%d, want the program's own for %s", rel, st.Uid, st.Gid, w.owner)
		}
		if info.Mode() != w.mode {
			t.Errorf("/%s: mode %v, want %v", rel, info.Mode(), w.mode)
		}
		data, err := fs.ReadFile(os.DirFS(b.root), rel)
		if err != nil {
			return err
		}
		if string(data) != w.content {
			t.Errorf("/%s: %d bytes that are not the document's %d", rel, len(data), len(w.content))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for p := range want {
		if !placed[p] {
			t.Errorf("%s is in the document and not placed", p)
		}
	}
	// The seven files of the image form: fewer means the wrong form was read.
	if len(want) < 7 || want[stagedValues].content == "" {
		t.Fatalf("the document has %d files, want the 7 of the image form with the values", len(want))
	}
	renderedKeysAreRead(t, want[stagedValues].content)
	if strings.Contains(log.String(), want[stagedValues].content) {
		t.Error("the values are in the log")
	}
}

func anys(v any) []any {
	l, _ := v.([]any)
	return l
}
