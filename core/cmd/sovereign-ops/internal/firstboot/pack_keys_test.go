package firstboot

import (
	"bytes"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// substitutesFile is the file of a pack with its lines of the variables
// document.
const substitutesFile = "provider-substitutes.yaml.tftpl"

var (
	// textKey is a key a text of a .tf file writes: at the start of the text,
	// after a line break in it, or on a line of its own (a heredoc).
	textKey = regexp.MustCompile(`(?m)(?:^[ \t]*|"|\\n)([A-Z][A-Z0-9_]{2,}):[ \t]`)
	// mapKey is a key of a map of a .tf file.
	mapKey = regexp.MustCompile(`(?m)(?:^|[{,])[ \t]*"?([A-Z][A-Z0-9_]{2,})"?[ \t]+=[ \t]`)
	// lineKey is a line of a substitutes file.
	lineKey = regexp.MustCompile(`^([A-Z][A-Z0-9_]*): `)
	// sharedKey is an entry of the data of the ConfigMap sovereign-variables
	// in the shared template, twelve spaces in.
	sharedKey = regexp.MustCompile(`(?m)^ {12}([A-Z][A-Z0-9_]*): `)

	tfComment = regexp.MustCompile(`(?m)^[ \t]*(?:#|//).*$`)
)

// packKeys reads the keys each pack of repo writes into the variables
// document, from the pack's own files: by pack, the key and the file it stands
// in. A pack writes a key as a line of its substitutes file, inside a text of
// a .tf file of its root module (the one that renders the first boot), or as a
// key of a map there (the local pack).
func packKeys(t *testing.T, repo fs.FS) map[string]map[string]string {
	t.Helper()
	files, err := packFiles(repo)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]map[string]string{}
	add := func(file, key string) {
		pack, _, _ := strings.Cut(strings.TrimPrefix(file, packsDir+"/"), "/")
		if keys[pack] == nil {
			keys[pack] = map[string]string{}
		}
		keys[pack][key] = file
	}
	packs, err := fs.ReadDir(repo, packsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range packs {
		if !p.IsDir() || strings.HasPrefix(p.Name(), "_") {
			continue
		}
		keys[p.Name()] = map[string]string{}
		file := path.Join(packsDir, p.Name(), substitutesFile)
		data, err := fs.ReadFile(repo, file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if s := strings.TrimSpace(line); s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "%{") {
				continue
			}
			m := lineKey.FindStringSubmatch(line)
			if m == nil {
				t.Errorf("%s:%d: %q is no line KEY: value; this test cannot read its key", file, i+1, line)
				continue
			}
			add(file, m[1])
		}
	}
	for _, file := range files {
		if path.Dir(path.Dir(file)) != packsDir {
			continue // a module of its own (day2, workspaces): no first boot
		}
		data, err := fs.ReadFile(repo, file)
		if err != nil {
			t.Fatal(err)
		}
		data = tfComment.ReplaceAll(data, nil)
		for _, form := range []*regexp.Regexp{textKey, mapKey} {
			for _, m := range form.FindAllSubmatch(data, -1) {
				add(file, string(m[1]))
			}
		}
	}
	return keys
}

// contractKeys is every key contract C5 takes: the keys of the schema and the
// kit keys, from the copies the programs carry.
func contractKeys() map[string]bool {
	known := map[string]bool{}
	for k := range (upstream.Variables{}).ToMap() {
		known[k] = true
	}
	for _, k := range upstream.KitKeys() {
		known[k] = true
	}
	return known
}

// TestEveryKeyAPackWritesIsInTheContract: contract C5 refuses the whole
// variables document for one key that is neither in its schema nor in the list
// of the kit keys, so a pack that writes such a key leaves its regions without
// what is made from the document, the node registry file first of all.
func TestEveryKeyAPackWritesIsInTheContract(t *testing.T) {
	repo := os.DirFS("../../../../..")
	known := contractKeys()
	refuse := func(pack, key, file string) {
		t.Errorf("the pack %s writes %s into the variables document (%s), a key of neither list of contract C5; "+
			"a key only the kit reads belongs in c5-kit-keys.txt, any other in c5-upstream-variables.schema.json, each in the contract's folder and in its copy beside the package upstream", pack, key, file)
	}
	packs := packKeys(t, repo)
	if len(packs) == 0 {
		t.Fatal("no pack found")
	}
	for _, pack := range slices.Sorted(maps.Keys(packs)) {
		// Every pack writes its storage driver (rule 16 of the pack contract): a
		// pack without it writes its keys in a form this test does not read.
		if packs[pack]["CLOUD_STORAGE_DRIVER"] == "" {
			t.Errorf("the pack %s: CLOUD_STORAGE_DRIVER is not among the keys read, %v", pack, slices.Sorted(maps.Keys(packs[pack])))
		}
		for _, key := range slices.Sorted(maps.Keys(packs[pack])) {
			if !known[key] {
				refuse(pack, key, packs[pack][key])
			}
		}
	}

	const shared = packsDir + "/_shared/cloudinit-control-plane.tftpl"
	template, err := fs.ReadFile(repo, shared)
	if err != nil {
		t.Fatal(err)
	}
	found := sharedKey.FindAllSubmatch(template, -1)
	if len(found) == 0 {
		t.Errorf("%s: no key of the ConfigMap sovereign-variables found", shared)
	}
	for _, m := range found {
		if key := string(m[1]); !known[key] {
			refuse("template of every cloud", key, shared)
		}
	}
}

// renderedKeysAreRead: the pack aws, evaluated by OpenTofu, writes no key that
// packKeys does not find in its files, and the ConfigMap the program renders
// from its values holds contract keys only.
func renderedKeysAreRead(t *testing.T, values string) {
	t.Helper()
	v, err := parseValues(stagedValues, []byte(values))
	if err != nil {
		t.Fatal(err)
	}
	written := map[string]any{}
	if err := yaml.Unmarshal([]byte(v.Str("provider_substitutes_yaml")), &written); err != nil || len(written) == 0 {
		t.Fatalf("provider_substitutes_yaml holds no keys: %v", err)
	}
	read := packKeys(t, os.DirFS("../../../../.."))["aws"]
	for key := range written {
		if read[key] == "" {
			t.Errorf("the pack writes %s and packKeys does not find it", key)
		}
	}
	flux, err := renderFlux(v)
	if err != nil {
		t.Fatal(err)
	}
	docs := bytes.Split([]byte(flux), []byte("\n---\n"))
	var cm struct {
		Kind string         `json:"kind"`
		Data map[string]any `json:"data"`
	}
	if err := yaml.Unmarshal(docs[len(docs)-1], &cm); err != nil || cm.Kind != "ConfigMap" || len(cm.Data) == 0 {
		t.Fatalf("the last document of the Flux bootstrap is no ConfigMap with data: %v", err)
	}
	known := contractKeys()
	for _, key := range slices.Sorted(maps.Keys(cm.Data)) {
		if !known[key] {
			t.Errorf("the ConfigMap sovereign-variables of the region holds %s, a key of neither list of contract C5", key)
		}
	}
}
