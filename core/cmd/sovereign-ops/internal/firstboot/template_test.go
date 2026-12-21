package firstboot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// templatePath is today's control-plane first-boot template, the source the
// goldens are cut from.
const templatePath = "../../../../../infra/providers/_shared/cloudinit-control-plane.tftpl"

type cloudConfig struct {
	WriteFiles []struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	} `json:"write_files"`
}

// tofuRender renders the template for every set of values the way the packs
// do (templatefile, then the comment lines removed) and returns the files
// each render writes, by path.
func tofuRender(t *testing.T, vals map[string]Values) map[string]map[string]string {
	t.Helper()
	tofu, err := exec.LookPath("tofu")
	if err != nil {
		if os.Getenv("FIRSTBOOT_TEMPLATE_CHECK") == "required" {
			t.Fatalf("tofu not on PATH but the template check is required: %v", err)
		}
		t.Skip("tofu not on PATH: the build workflow runs this comparison")
	}
	tpl, err := filepath.Abs(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var main strings.Builder
	for name, v := range vals {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&main, "output %q {\n  value = replace(templatefile(%q, jsondecode(file(\"${path.module}/%s.json\"))), \"/(?m)^[ ]*#( |$).*\\n/\", \"\")\n}\n", name, tpl, name)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(main.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1", "TF_DATA_DIR="+filepath.Join(dir, ".tofu"))
	run := func(args ...string) []byte {
		cmd := exec.Command(tofu, args...) // #nosec G204 -- tofu from PATH with the test's own arguments
		cmd.Dir, cmd.Env = dir, env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("tofu %v: %v\n%s", args, err, stderr.String())
		}
		return out
	}
	run("init", "-input=false", "-no-color")
	run("apply", "-auto-approve", "-input=false", "-no-color")
	var outs map[string]struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(run("output", "-json"), &outs); err != nil {
		t.Fatal(err)
	}
	res := map[string]map[string]string{}
	for name, o := range outs {
		var cc cloudConfig
		if err := yaml.Unmarshal([]byte(o.Value), &cc); err != nil {
			t.Fatalf("%s: the template's output is no cloud-config: %v", name, err)
		}
		files := map[string]string{}
		for _, f := range cc.WriteFiles {
			files[f.Path] = f.Content
		}
		res[name] = files
	}
	return res
}

// TestTemplateStillWritesWhatTheProgramRenders renders today's template for
// every golden layout, and for flags flipped on two of them, and holds both
// the program and the committed goldens to it: a template change the program
// does not follow fails here. FIRSTBOOT_WRITE_GOLDENS=1 rewrites the goldens
// from the template.
func TestTemplateStillWritesWhatTheProgramRenders(t *testing.T) {
	vals := map[string]Values{}
	for _, name := range layouts(t) {
		v, err := LoadValues(filepath.Join("testdata", name, "values.json"))
		if err != nil {
			t.Fatal(err)
		}
		vals[name] = v
	}
	variants := 0
	for _, base := range []string{"aws-6-secondary", "huawei-2-primary", "hetzner-2-secondary"} {
		for _, k := range []string{"gateway_host_network", "enable_shared_pg", "render_region_kustomization"} {
			v := maps.Clone(vals[base])
			switch x := v[k].(type) {
			case bool:
				v[k] = !x
			case string:
				if x != "true" && x != "false" {
					continue
				}
				v[k] = fmt.Sprint(x != "true")
			default:
				continue
			}
			vals[base+"-"+k] = v
			variants++
		}
	}
	if variants == 0 {
		t.Fatal("none of the flags to flip is in the values")
	}
	got := tofuRender(t, vals)
	write := os.Getenv("FIRSTBOOT_WRITE_GOLDENS") == "1"
	names := make([]string, 0, len(vals))
	for name := range vals {
		names = append(names, name)
	}
	sort.Strings(names)
	files := 0
	for _, name := range names {
		rendered, err := Render(vals[name])
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, f := range rendered {
			tpl, ok := got[name][f.Path]
			if !ok {
				t.Errorf("%s: the template writes no %s", name, f.Path)
				continue
			}
			files++
			if tpl != string(f.Data) {
				t.Errorf("%s: %s differs from the template's\n--- program\n%s\n--- template\n%s", name, f.Path, f.Data, tpl)
			}
			golden := filepath.Join("testdata", name, filepath.Base(f.Path))
			if _, err := os.Stat(filepath.Dir(golden)); err != nil {
				continue
			}
			if write {
				if err := os.WriteFile(golden, []byte(tpl), 0o600); err != nil {
					t.Fatal(err)
				}
				continue
			}
			want, _ := os.ReadFile(golden) // #nosec G304 -- a golden under testdata
			if string(want) != tpl {
				t.Errorf("%s is stale: regenerate with FIRSTBOOT_WRITE_GOLDENS=1", golden)
			}
		}
	}
	t.Logf("%d files compared over %d layouts (%d with a flag flipped)", files, len(vals), variants)
}
