package bootstrapkit

// TestVirtualMachineRules (INF-230) holds the definition VirtualMachine,
// platform/crossplane-claims/chart/templates/xrds/virtualmachine.yaml, to the
// rows of platform/crossplane-claims/chart/tests/virtualmachine-rules.yaml.
//
// Without an API server it renders the chart and lists the rules of the
// definition's schema in its order, each named "<path> <keyword>[ <value>]":
// the rules a create can break must be the rules of the refused rows, and the
// rules that compare a change with the stored machine (those that read
// oldSelf) the rules of the refused updates, in the same order. A rule added,
// removed or with another bound fails here; a keyword the list does not know
// fails too, so that no rule goes without a row.
//
// With $KUBECTL set (the job intent-lock-apiserver, a throwaway k3s) it
// installs the CustomResourceDefinition tests/xrd-crd.yq derives from the
// rendered definition and sends every row: a kept machine is created and
// stored with its defaults written out, a refused one is refused with the
// row's text and one cause, and each update is refused, leaving the machine
// unchanged, or admitted, leaving the stored spec merged with the patch. The
// API server, not a reading of the file, judges a pattern or a rule of CEL.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	vmChart = "platform/crossplane-claims/chart"
	vmLib   = "platform/kube-access-lib/chart"
	vmXRD   = "templates/xrds/virtualmachine.yaml"
	vmRows  = "platform/crossplane-claims/chart/tests/virtualmachine-rules.yaml"
	vmCRDYq = "platform/crossplane-claims/chart/tests/xrd-crd.yq"
	vmCRD   = "virtualmachines.compose.openova.io"
)

type vmRowsFile struct {
	Namespace string `yaml:"namespace"`
	Kept      []struct {
		Name   string `yaml:"name"`
		Spec   any    `yaml:"spec"`
		Stored any    `yaml:"stored"`
	} `yaml:"kept"`
	Refused []struct {
		Rule string `yaml:"rule"`
		Name string `yaml:"name"`
		Spec any    `yaml:"spec"`
		Text string `yaml:"text"`
	} `yaml:"refused"`
	Updates []struct {
		Of    string `yaml:"of"`
		Patch any    `yaml:"patch"`
		Rule  string `yaml:"rule"`
		Text  string `yaml:"text"`
	} `yaml:"updates"`
}

type vmRule struct {
	name       string
	transition bool
}

var vmRepeat = regexp.MustCompile(`\{\{(.)\*([0-9]+)\}\}`)

// vmExpand writes out the two short forms of the rows file: {{c*N}} in a
// string and {repeat: N, item: X} for a list.
func vmExpand(v any) any {
	switch x := v.(type) {
	case string:
		return vmRepeat.ReplaceAllStringFunc(x, func(m string) string {
			p := vmRepeat.FindStringSubmatch(m)
			n, _ := strconv.Atoi(p[2])
			return strings.Repeat(p[1], n)
		})
	case map[string]any:
		if n, ok := x["repeat"].(int); ok && len(x) == 2 {
			if item, ok := x["item"]; ok {
				out := make([]any, 0, n)
				for i := 1; i <= n; i++ {
					out = append(out, vmExpand(vmNumber(item, strconv.Itoa(i))))
				}
				return out
			}
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = vmExpand(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = vmExpand(e)
		}
		return out
	}
	return v
}

// vmNumber is a copy of v with %d in every string replaced by i.
func vmNumber(v any, i string) any {
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(x, "%d", i)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = vmNumber(e, i)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for j, e := range x {
			out[j] = vmNumber(e, i)
		}
		return out
	}
	return v
}

// vmJSON is v as encoding/json reads it back, so that values from YAML and
// from the API server compare equal.
func vmJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// vmMerge is the JSON merge patch of RFC 7386: patch merged into a copy of doc.
func vmMerge(doc, patch any) any {
	p, ok := patch.(map[string]any)
	if !ok {
		return patch
	}
	out := map[string]any{}
	if d, ok := doc.(map[string]any); ok {
		for k, v := range d {
			out[k] = v
		}
	}
	for k, v := range p {
		if v == nil {
			delete(out, k)
			continue
		}
		out[k] = vmMerge(out[k], v)
	}
	return out
}

func vmCollapse(in []string) []string {
	var out []string
	for _, s := range in {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}

func vmChild(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// vmWalk lists the rules of a schema node and of the nodes under it, in the
// order of its keys.
func vmWalk(t *testing.T, n *yaml.Node, path string, out *[]vmRule) {
	t.Helper()
	if n.Kind != yaml.MappingNode {
		t.Fatalf("schema node %q is not a mapping", path)
	}
	name := func(s string) string {
		if path == "" {
			return s
		}
		return path + " " + s
	}
	add := func(s string) { *out = append(*out, vmRule{name: name(s)}) }
	join := func(v *yaml.Node) string {
		var s []string
		for _, e := range v.Content {
			s = append(s, e.Value)
		}
		return strings.Join(s, ",")
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i].Value, n.Content[i+1]
		switch k {
		case "description", "default":
		case "type":
			if v.Value == "integer" || v.Value == "number" {
				add("type " + v.Value)
			}
		case "required":
			for _, f := range v.Content {
				add("required " + f.Value)
			}
		case "maxLength", "minLength", "minimum", "maximum", "maxItems", "minItems", "maxProperties", "minProperties":
			add(k + " " + v.Value)
		case "pattern":
			add(k)
		case "enum", "x-kubernetes-list-map-keys":
			add(k + " " + join(v))
		case "x-kubernetes-list-type":
			if v.Value != "map" && v.Value != "atomic" {
				t.Errorf("%s: x-kubernetes-list-type %s is a rule the runner does not list; name it here and give it a row", path, v.Value)
			}
		case "x-kubernetes-validations":
			for j, r := range v.Content {
				rule := vmChild(r, "rule")
				if rule == nil {
					t.Fatalf("%s: rule %d of x-kubernetes-validations has no rule", path, j+1)
				}
				*out = append(*out, vmRule{name: name(fmt.Sprintf("%s %d", k, j+1)), transition: strings.Contains(rule.Value, "oldSelf")})
			}
		case "properties":
			for j := 0; j+1 < len(v.Content); j += 2 {
				p := v.Content[j].Value
				if path != "" {
					p = path + "." + p
				}
				vmWalk(t, v.Content[j+1], p, out)
			}
		case "items":
			vmWalk(t, v, path+"[]", out)
		default:
			t.Errorf("%s: keyword %s is not one the runner lists; name its rule here and give it a row", path, k)
		}
	}
}

// vmRun runs argv with stdin and env added to the test's environment and
// returns its standard output and the two outputs together.
func vmRun(t *testing.T, env []string, stdin []byte, argv ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // helm, yq, bash and kubectl, named by the test or by HELM_BIN, YQ_BIN and KUBECTL
	cmd.Env = append(os.Environ(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, all bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &all
	err := cmd.Run()
	return out.String(), out.String() + all.String(), err
}

// vmRender renders the definition from a copy of the chart and of the chart it
// depends on, with the repository's dependency script.
func vmRender(t *testing.T, root string) []byte {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Fatalf("helm not on PATH (%v): the chart cannot be rendered", err)
	}
	tmp := t.TempDir()
	for _, c := range []string{vmChart, vmLib} {
		dst := filepath.Join(tmp, c)
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			t.Fatal(err)
		}
		if _, out, err := vmRun(t, nil, nil, "cp", "-r", filepath.Join(root, c), dst); err != nil {
			t.Fatalf("copy %s: %v %s", c, err, out)
		}
		for _, d := range []string{"charts", "tests"} {
			if err := os.RemoveAll(filepath.Join(dst, d)); err != nil {
				t.Fatal(err)
			}
		}
	}
	chart := filepath.Join(tmp, vmChart)
	if _, out, err := vmRun(t, []string{"HELM_BIN=" + helmBin}, nil, "bash", filepath.Join(root, "scripts", "helm-dep.sh"), "build", chart); err != nil {
		t.Fatalf("scripts/helm-dep.sh build: %v\n%s", err, out)
	}
	out, all, err := vmRun(t, nil, nil, helmBin, "template", "crossplane-claims", chart, "--show-only", vmXRD)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, all)
	}
	return []byte(out)
}

func TestVirtualMachineRules(t *testing.T) {
	root := repoRoot(t)

	raw, err := os.ReadFile(filepath.Join(root, vmRows)) //nolint:gosec // a file of the repository, named by the test
	if err != nil {
		t.Fatal(err)
	}
	var rows vmRowsFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&rows); err != nil {
		t.Fatalf("%s: %v", vmRows, err)
	}
	if rows.Namespace == "" || len(rows.Kept) == 0 || len(rows.Refused) == 0 || len(rows.Updates) == 0 {
		t.Fatalf("%s: namespace, kept, refused and updates must each hold something", vmRows)
	}
	names := map[string]bool{}
	for i := range rows.Kept {
		rows.Kept[i].Name = vmExpand(rows.Kept[i].Name).(string)
		rows.Kept[i].Spec = vmExpand(rows.Kept[i].Spec)
		rows.Kept[i].Stored = vmExpand(rows.Kept[i].Stored)
	}
	for i := range rows.Refused {
		rows.Refused[i].Name = vmExpand(rows.Refused[i].Name).(string)
		rows.Refused[i].Spec = vmExpand(rows.Refused[i].Spec)
	}
	kept := map[string]bool{}
	for _, k := range rows.Kept {
		if names[k.Name] {
			t.Errorf("name %q has two rows", k.Name)
		}
		names[k.Name], kept[k.Name] = true, true
		if k.Spec == nil || k.Stored == nil {
			t.Errorf("kept %q: spec and stored are both needed", k.Name)
		}
	}
	var refusedRules, unknown []string
	for _, r := range rows.Refused {
		if names[r.Name] {
			t.Errorf("name %q has two rows", r.Name)
		}
		names[r.Name] = true
		if r.Rule == "" || r.Text == "" || r.Spec == nil {
			t.Errorf("refused %q: rule, text and spec are all needed", r.Name)
		}
		if p, ok := strings.CutSuffix(r.Rule, " unknown"); ok {
			unknown = append(unknown, p)
		} else {
			refusedRules = append(refusedRules, r.Rule)
		}
	}
	var updateRules []string
	for i, u := range rows.Updates {
		if !kept[u.Of] {
			t.Errorf("update %d: %q is not a kept machine", i+1, u.Of)
		}
		if (u.Rule == "") != (u.Text == "") || u.Patch == nil {
			t.Errorf("update %d: a patch, and rule and text together or neither", i+1)
		}
		if u.Rule != "" {
			updateRules = append(updateRules, u.Rule)
		}
	}

	rendered := vmRender(t, root)
	var doc yaml.Node
	if err := yaml.Unmarshal(rendered, &doc); err != nil || len(doc.Content) == 0 {
		t.Fatalf("the rendered definition does not parse (%v):\n%s", err, rendered)
	}
	versions := vmChild(vmChild(doc.Content[0], "spec"), "versions")
	if versions == nil || len(versions.Content) != 1 {
		t.Fatalf("the rendered definition has not exactly one version:\n%s", rendered)
	}
	schema := vmChild(vmChild(versions.Content[0], "schema"), "openAPIV3Schema")
	if schema == nil {
		t.Fatalf("the rendered definition has no openAPIV3Schema:\n%s", rendered)
	}
	var rules []vmRule
	vmWalk(t, schema, "", &rules)
	// A refused row "<path> unknown" names a field the definition does not
	// declare; the API server refuses it as unknown, under no rule.
	for _, p := range unknown {
		if vmField(schema, p) != nil {
			t.Errorf("refused %s unknown: the definition declares %s", p, p)
		}
	}
	var create, change []string
	for _, r := range rules {
		if r.transition {
			change = append(change, r.name)
		} else {
			create = append(create, r.name)
		}
	}
	if got := vmCollapse(refusedRules); !reflect.DeepEqual(got, create) {
		t.Errorf("the refused rows break, in order:\n  %s\nthe definition's rules a create can break are, in order:\n  %s",
			strings.Join(got, "\n  "), strings.Join(create, "\n  "))
	}
	if got := vmCollapse(updateRules); !reflect.DeepEqual(got, change) {
		t.Errorf("the refused updates break, in order:\n  %s\nthe definition's rules that read oldSelf are, in order:\n  %s",
			strings.Join(got, "\n  "), strings.Join(change, "\n  "))
	}
	if t.Failed() {
		return
	}

	kube := strings.Fields(os.Getenv("KUBECTL"))
	if len(kube) == 0 {
		t.Log("KUBECTL is not set: the rows are not sent to an API server")
		return
	}
	k := func(stdin []byte, args ...string) (string, string, error) {
		t.Helper()
		return vmRun(t, nil, stdin, append(append([]string{}, kube...), args...)...)
	}
	yqBin := os.Getenv("YQ_BIN")
	if yqBin == "" {
		yqBin = "yq"
	}
	if _, err := exec.LookPath(yqBin); err != nil {
		t.Fatalf("yq not on PATH (%v): the CustomResourceDefinition cannot be derived", err)
	}
	crd, all, err := vmRun(t, nil, rendered, yqBin, "--from-file", filepath.Join(root, vmCRDYq))
	if err != nil {
		t.Fatalf("yq --from-file %s: %v\n%s", vmCRDYq, err, all)
	}
	ns := rows.Namespace
	nsDoc, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": ns}})
	for _, step := range []struct {
		stdin []byte
		args  []string
	}{
		{[]byte(crd), []string{"apply", "--server-side", "-f", "-"}},
		{nil, []string{"wait", "--for=condition=Established", "crd/" + vmCRD, "--timeout=60s"}},
		{nsDoc, []string{"apply", "-f", "-"}},
		{nil, []string{"-n", ns, "delete", vmCRD, "--all"}},
	} {
		if _, all, err := k(step.stdin, step.args...); err != nil {
			t.Fatalf("kubectl %s: %v\n%s", strings.Join(step.args, " "), err, all)
		}
	}
	object := func(name string, spec any) []byte {
		b, err := json.Marshal(map[string]any{
			"apiVersion": "compose.openova.io/v1alpha1",
			"kind":       "VirtualMachine",
			"metadata":   map[string]any{"name": name, "namespace": ns},
			"spec":       spec,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	stored := func(name string) any {
		t.Helper()
		out, all, err := k(nil, "-n", ns, "get", vmCRD, name, "-o", "json")
		if err != nil {
			t.Fatalf("get %s: %v\n%s", name, err, all)
		}
		var o map[string]any
		if err := json.Unmarshal([]byte(out), &o); err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		return o["spec"]
	}
	same := func(what string, want, got any) {
		t.Helper()
		if !reflect.DeepEqual(want, got) {
			w, _ := json.Marshal(want)
			g, _ := json.Marshal(got)
			t.Errorf("%s: the API server stores\n  %s\nthe rows expect\n  %s", what, g, w)
		}
	}
	oneCause := func(what, text, all string) {
		t.Helper()
		if !strings.Contains(all, text) {
			t.Errorf("%s: the answer does not hold %q:\n%s", what, text, all)
		}
		if strings.Contains(all, "is invalid: [") {
			t.Errorf("%s: the answer names more than one cause:\n%s", what, all)
		}
	}

	model := map[string]any{}
	for _, r := range rows.Kept {
		if _, all, err := k(object(r.Name, r.Spec), "create", "-f", "-"); err != nil {
			t.Errorf("kept %q is refused: %v\n%s", r.Name, err, all)
			continue
		}
		model[r.Name] = vmJSON(t, r.Stored)
		same("kept "+r.Name, model[r.Name], stored(r.Name))
	}
	for _, r := range rows.Refused {
		_, all, err := k(object(r.Name, r.Spec), "create", "-f", "-")
		if err == nil {
			t.Errorf("refused %q (%s) is created", r.Name, r.Rule)
			continue
		}
		oneCause(fmt.Sprintf("refused %q (%s)", r.Name, r.Rule), r.Text, all)
	}
	if t.Failed() {
		return
	}
	for i, u := range rows.Updates {
		what := fmt.Sprintf("update %d of %s", i+1, u.Of)
		patch := vmJSON(t, vmExpand(u.Patch))
		p, err := json.Marshal(map[string]any{"spec": patch})
		if err != nil {
			t.Fatal(err)
		}
		_, all, err := k(nil, "-n", ns, "patch", vmCRD, u.Of, "--type", "merge", "-p", string(p))
		switch {
		case u.Rule != "" && err == nil:
			t.Errorf("%s (%s) is admitted", what, u.Rule)
			model[u.Of] = vmJSON(t, vmMerge(model[u.Of], patch))
		case u.Rule != "":
			oneCause(what+" ("+u.Rule+")", u.Text, all)
		case err != nil:
			t.Errorf("%s is refused: %v\n%s", what, err, all)
		default:
			model[u.Of] = vmJSON(t, vmMerge(model[u.Of], patch))
		}
		same(what, model[u.Of], stored(u.Of))
	}
}

// vmField returns the schema of the field at path (a.b.c), or nil when the
// definition does not declare it.
func vmField(n *yaml.Node, path string) *yaml.Node {
	for _, f := range strings.Split(path, ".") {
		if n == nil {
			return nil
		}
		n = vmChild(vmChild(n, "properties"), f)
	}
	return n
}
