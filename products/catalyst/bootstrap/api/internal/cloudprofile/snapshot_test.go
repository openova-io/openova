package cloudprofile

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// snapshotContract is the unit contract of spec.day2.contracts whose module
// is day2/virtualmachinesnapshot (INF-470).
const snapshotContract = "virtualmachinesnapshot"

// snapshotCaptureVariable is the variable of day2/virtualmachinesnapshot that
// names the machine whose disk is captured. A module that cannot capture
// lists it in its file UNSUPPORTED.
const snapshotCaptureVariable = "machine_cloud_id"

// unsupportedNames reads the names a module lists in its file UNSUPPORTED,
// one per line; a module without the file lists none.
func unsupportedNames(t *testing.T, module string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(filepath.Join(module, "UNSUPPORTED")))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			names = append(names, line)
		}
	}
	return names
}

// snapshotModuleProblem judges one pack: listed says whether profile.yaml
// lists the contract virtualmachinesnapshot, hasModule whether
// day2/virtualmachinesnapshot exists, machines is spec.machines and
// unsupported the names of the module's file UNSUPPORTED. It returns "" when
// they agree.
func snapshotModuleProblem(listed, hasModule bool, machines *Machines, unsupported []string) string {
	switch {
	case listed && !hasModule:
		return "profile.yaml lists the contract " + snapshotContract + " and day2/" + snapshotContract + " does not exist"
	case !listed && hasModule:
		return "day2/" + snapshotContract + " exists and profile.yaml does not list the contract " + snapshotContract + " in spec.day2.contracts"
	case !listed && machines != nil:
		return "profile.yaml sets spec.machines and does not list the contract " + snapshotContract
	case !listed:
		return ""
	case machines == nil:
		return "profile.yaml lists the contract " + snapshotContract + " and does not set spec.machines.snapshot"
	}
	captures := !slices.Contains(unsupported, snapshotCaptureVariable)
	if machines.Snapshot && !captures {
		return "spec.machines.snapshot is true and day2/" + snapshotContract + "/UNSUPPORTED lists " + snapshotCaptureVariable
	}
	if !machines.Snapshot && captures {
		return "spec.machines.snapshot is false and day2/" + snapshotContract + "/UNSUPPORTED does not list " + snapshotCaptureVariable
	}
	return ""
}

// TestSnapshotModules is the reader of spec.machines.snapshot: a pack that
// lists the contract virtualmachinesnapshot has the module
// day2/virtualmachinesnapshot and sets spec.machines; snapshot is false
// exactly when the module lists machine_cloud_id as UNSUPPORTED, that is when
// it returns no snapshot id.
func TestSnapshotModules(t *testing.T) {
	dir := providersDir()
	profiles, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	names := make([]string, 0, len(profiles))
	for n := range profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	implementing := 0
	for _, name := range names {
		module := filepath.Join(dir, name, "day2", snapshotContract)
		_, statErr := os.Stat(module)
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal(statErr)
		}
		hasModule := statErr == nil
		listed := slices.Contains(profiles[name].Spec.Day2.Contracts, snapshotContract)
		var unsupported []string
		if hasModule {
			unsupported = unsupportedNames(t, module)
		}
		if p := snapshotModuleProblem(listed, hasModule, profiles[name].Spec.Machines, unsupported); p != "" {
			t.Errorf("%s: %s", name, p)
		}
		if listed {
			implementing++
		}
	}
	if implementing == 0 {
		t.Errorf("no pack below %s lists the contract %s: the test checked nothing", dir, snapshotContract)
	}
}

// TestSnapshotModuleProblem: each disagreement between the profile and the
// module is reported, and the two agreeing shapes are not.
func TestSnapshotModuleProblem(t *testing.T) {
	yes, no := &Machines{Snapshot: true}, &Machines{Snapshot: false}
	cant := []string{"zone", snapshotCaptureVariable}
	for _, c := range []struct {
		name              string
		listed, hasModule bool
		machines          *Machines
		unsupported       []string
		want              string
	}{
		{"captures", true, true, yes, []string{"zone"}, ""},
		{"cannot capture", true, true, no, cant, ""},
		{"not implemented", false, false, nil, nil, ""},
		{"listed without module", true, false, yes, nil, "does not exist"},
		{"module not listed", false, true, nil, nil, "does not list the contract"},
		{"machines not listed", false, false, yes, nil, "sets spec.machines"},
		{"listed without machines", true, true, nil, nil, "does not set spec.machines.snapshot"},
		{"true but unsupported", true, true, yes, cant, "is true"},
		{"false but captures", true, true, no, nil, "is false"},
	} {
		got := snapshotModuleProblem(c.listed, c.hasModule, c.machines, c.unsupported)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: problem %q, want one containing %q", c.name, got, c.want)
		}
	}
}

// The Composition of the default of VirtualMachineSnapshot in each pack that
// lists the contract is checked against the definition (INF-470): it composes
// the definition's kind and is its default, reads every field of spec and no
// other, writes every field of status and no other from an output of its
// module, and composes only variables its module declares (OpenTofu ignores an
// undeclared variable with a warning, so a misspelt key would compose the
// module's default instead).
const (
	snapshotDefinitionFile = "platform/crossplane-claims/chart/templates/xrds/virtualmachinesnapshot.yaml"
	claimsValuesFile       = "platform/crossplane-claims/chart/values.yaml"
	moduleOutputPrefix     = "status.atProvider.outputs."
)

// repoDir is the root of this repository.
func repoDir() string {
	return filepath.Join("..", "..", "..", "..", "..", "..")
}

// snapshotDefinition is what the definition VirtualMachineSnapshot fixes for
// a Composition of it.
type snapshotDefinition struct {
	Spec struct {
		Group string `json:"group"`
		Names struct {
			Kind string `json:"kind"`
		} `json:"names"`
		DefaultCompositionRef struct {
			Name string `json:"name"`
		} `json:"defaultCompositionRef"`
		Versions []struct {
			Name          string `json:"name"`
			Referenceable bool   `json:"referenceable"`
			Schema        struct {
				OpenAPIV3Schema struct {
					Properties struct {
						Spec   schemaFields `json:"spec"`
						Status schemaFields `json:"status"`
					} `json:"properties"`
				} `json:"openAPIV3Schema"`
			} `json:"schema"`
		} `json:"versions"`
	} `json:"spec"`
}

// schemaFields is an object of a schema; only the names of its fields count.
type schemaFields struct {
	Properties map[string]any `json:"properties"`
}

// snapshotComposition is what a Composition of VirtualMachineSnapshot says
// about the definition and its module.
type snapshotComposition struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		CompositeTypeRef struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
		} `json:"compositeTypeRef"`
		Pipeline []struct {
			Input struct {
				Resources []struct {
					Base struct {
						Spec struct {
							ForProvider struct {
								Vars []struct {
									Key string `json:"key"`
								} `json:"vars"`
							} `json:"forProvider"`
						} `json:"spec"`
					} `json:"base"`
					Patches []compositionPatch `json:"patches"`
				} `json:"resources"`
			} `json:"input"`
		} `json:"pipeline"`
	} `json:"spec"`
}

// compositionPatch is one patch of a composed resource.
type compositionPatch struct {
	Type          string `json:"type"`
	FromFieldPath string `json:"fromFieldPath"`
	ToFieldPath   string `json:"toFieldPath"`
	Combine       struct {
		Variables []struct {
			FromFieldPath string `json:"fromFieldPath"`
		} `json:"variables"`
	} `json:"combine"`
}

// readRepoFile reads a file of this repository by its path from the root.
func readRepoFile(t *testing.T, root, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(filepath.Join(root, filepath.FromSlash(path))))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// renderSnapshotDefinition renders the definition's template as the chart
// does with the default def: the lines of template logic go and
// {{ $default }} becomes def.
func renderSnapshotDefinition(template, def string) string {
	var lines []string
	for _, line := range strings.Split(template, "\n") {
		if strings.HasPrefix(line, "{{-") {
			continue
		}
		lines = append(lines, strings.ReplaceAll(line, "{{ $default }}", def))
	}
	return strings.Join(lines, "\n")
}

// readSnapshotDefinition reads the definition with the default the chart's
// values set. Template text the render leaves fails the test, so the test never
// reads a definition it did not render.
func readSnapshotDefinition(t *testing.T, root string) snapshotDefinition {
	t.Helper()
	var values struct {
		Defaults map[string]any `json:"defaults"`
	}
	if err := yaml.Unmarshal(readRepoFile(t, root, claimsValuesFile), &values); err != nil {
		t.Fatalf("%s: %v", claimsValuesFile, err)
	}
	def, _ := values.Defaults[snapshotContract].(string)
	if def == "" {
		t.Fatalf("%s sets no defaults.%s", claimsValuesFile, snapshotContract)
	}
	text := renderSnapshotDefinition(string(readRepoFile(t, root, snapshotDefinitionFile)), def)
	if strings.Contains(text, "{{") {
		t.Fatalf("%s holds template text the test does not render", snapshotDefinitionFile)
	}
	var d snapshotDefinition
	if err := yaml.Unmarshal([]byte(text), &d); err != nil {
		t.Fatalf("%s: %v", snapshotDefinitionFile, err)
	}
	return d
}

// declaredNames are the names of the blocks of one kind (output, variable)
// the .tf files of a module declare.
func declaredNames(t *testing.T, module, block string) map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(module, "*.tf"))
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^` + block + ` "([A-Za-z0-9_-]+)" \{`)
	names := map[string]bool{}
	for _, f := range files {
		data, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(data), -1) {
			names[m[1]] = true
		}
	}
	return names
}

// topField is the first field of a path: machineRef of machineRef.cloudId,
// vars of vars[0].
func topField(path string) string {
	if i := strings.IndexFunc(path, func(r rune) bool {
		return r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	}); i >= 0 {
		return path[:i]
	}
	return path
}

// sameFields compares the fields a Composition uses with the fields the
// definition has; it returns "" when they are the same.
func sameFields(what string, used map[string]bool, defined map[string]any) string {
	var u, d []string
	for f := range used {
		u = append(u, f)
	}
	for f := range defined {
		d = append(d, f)
	}
	sort.Strings(u)
	sort.Strings(d)
	if slices.Equal(u, d) {
		return ""
	}
	return "the fields of " + what + " are [" + strings.Join(u, " ") + "], the definition's are [" + strings.Join(d, " ") + "]"
}

// snapshotCompositionProblems judges one Composition against the definition
// and the outputs and variables its module declares; it returns nothing when
// they agree.
func snapshotCompositionProblems(d snapshotDefinition, c snapshotComposition, outputs, variables map[string]bool) []string {
	version := ""
	var spec, status map[string]any
	for _, v := range d.Spec.Versions {
		if v.Referenceable {
			version = v.Name
			spec = v.Schema.OpenAPIV3Schema.Properties.Spec.Properties
			status = v.Schema.OpenAPIV3Schema.Properties.Status.Properties
		}
	}
	if version == "" || len(spec) == 0 || len(status) == 0 {
		return []string{"the definition has no referenceable version with fields of spec and of status"}
	}
	var problems []string
	got := c.Spec.CompositeTypeRef.APIVersion + " " + c.Spec.CompositeTypeRef.Kind
	if want := d.Spec.Group + "/" + version + " " + d.Spec.Names.Kind; got != want {
		problems = append(problems, "the Composition composes "+got+", the definition is "+want)
	}
	if c.Metadata.Name != d.Spec.DefaultCompositionRef.Name {
		problems = append(problems, "the Composition is "+c.Metadata.Name+", the definition's default is "+d.Spec.DefaultCompositionRef.Name)
	}
	reads, writes := map[string]bool{}, map[string]bool{}
	read := func(path string) {
		if field, ok := strings.CutPrefix(path, "spec."); ok {
			reads[topField(field)] = true
		}
	}
	copied := func(path string) {
		if out, ok := strings.CutPrefix(path, moduleOutputPrefix); !ok || !outputs[out] {
			problems = append(problems, "the Composition copies "+path+", which is not an output of its module")
		}
	}
	var keys []string
	for _, step := range c.Spec.Pipeline {
		for _, res := range step.Input.Resources {
			for _, v := range res.Base.Spec.ForProvider.Vars {
				keys = append(keys, v.Key)
			}
			for _, p := range res.Patches {
				switch p.Type {
				case "FromCompositeFieldPath":
					read(p.FromFieldPath)
				case "CombineFromComposite":
					for _, v := range p.Combine.Variables {
						read(v.FromFieldPath)
					}
				case "ToCompositeFieldPath", "CombineToComposite":
					field, ok := strings.CutPrefix(p.ToFieldPath, "status.")
					if !ok {
						problems = append(problems, "the Composition writes "+p.ToFieldPath+", outside status")
						continue
					}
					writes[topField(field)] = true
					if p.Type == "ToCompositeFieldPath" {
						copied(p.FromFieldPath)
					}
					for _, v := range p.Combine.Variables {
						copied(v.FromFieldPath)
					}
				}
			}
		}
	}
	if p := sameFields("spec read", reads, spec); p != "" {
		problems = append(problems, p)
	}
	if p := sameFields("status written", writes, status); p != "" {
		problems = append(problems, p)
	}
	if len(keys) == 0 {
		problems = append(problems, "the Composition composes no variable of its module")
	}
	for _, k := range keys {
		if !variables[k] {
			problems = append(problems, "the Composition composes the variable "+k+", which its module does not declare")
		}
	}
	return problems
}

// TestSnapshotCompositions: in every pack that lists the contract
// virtualmachinesnapshot, the Composition of the definition's default agrees
// with the definition and with the module day2/virtualmachinesnapshot.
func TestSnapshotCompositions(t *testing.T) {
	root := repoDir()
	d := readSnapshotDefinition(t, root)
	packs := filepath.Join(root, "infra", "providers")
	profiles, err := Load(packs)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	names := make([]string, 0, len(profiles))
	for n := range profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	checked := 0
	for _, name := range names {
		if !slices.Contains(profiles[name].Spec.Day2.Contracts, snapshotContract) {
			continue
		}
		file := "clusters/_template/providers/" + name + "/compositions/" + d.Spec.DefaultCompositionRef.Name + ".yaml"
		var c snapshotComposition
		if err := yaml.Unmarshal(readRepoFile(t, root, file), &c); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		module := filepath.Join(packs, name, "day2", snapshotContract)
		for _, p := range snapshotCompositionProblems(d, c, declaredNames(t, module, "output"), declaredNames(t, module, "variable")) {
			t.Errorf("%s: %s", file, p)
		}
		checked++
	}
	if checked == 0 {
		t.Errorf("no pack below %s lists the contract %s: the test checked nothing", packs, snapshotContract)
	}
}

// goodSnapshotDefinition and goodSnapshotComposition agree with each other and
// with a module that declares snapshotOutputs and snapshotVariables.
const goodSnapshotDefinition = `
spec:
  group: compose.openova.io
  names: {kind: VirtualMachineSnapshot}
  defaultCompositionRef: {name: virtualmachinesnapshot-native}
  versions:
    - name: v1alpha1
      referenceable: true
      schema:
        openAPIV3Schema:
          properties:
            spec:
              properties: {machineRef: {}, retainDays: {}}
            status:
              properties: {snapshotIds: {}, takenAt: {}}
`

const goodSnapshotComposition = `
metadata: {name: virtualmachinesnapshot-native}
spec:
  compositeTypeRef: {apiVersion: compose.openova.io/v1alpha1, kind: VirtualMachineSnapshot}
  pipeline:
    - input:
        resources:
          - base:
              spec:
                forProvider:
                  vars: [{key: snapshot_name}, {key: machine_cloud_id}]
            patches:
              - {type: FromCompositeFieldPath, fromFieldPath: spec.machineRef.cloudId, toFieldPath: 'spec.forProvider.vars[1].value'}
              - {type: CombineFromComposite, combine: {variables: [{fromFieldPath: metadata.namespace}, {fromFieldPath: spec.retainDays}]}, toFieldPath: metadata.name}
              - {type: ToCompositeFieldPath, fromFieldPath: status.atProvider.outputs.snapshot_ids, toFieldPath: status.snapshotIds}
              - {type: ToCompositeFieldPath, fromFieldPath: status.atProvider.outputs.taken_at, toFieldPath: status.takenAt}
`

// TestSnapshotCompositionProblems: each way a Composition can disagree with
// the definition or its module is reported, and an agreeing one is not.
func TestSnapshotCompositionProblems(t *testing.T) {
	takenAt := "{type: ToCompositeFieldPath, fromFieldPath: status.atProvider.outputs.taken_at, toFieldPath: status.takenAt}"
	outputs := map[string]bool{"snapshot_ids": true, "taken_at": true}
	variables := map[string]bool{"snapshot_name": true, "machine_cloud_id": true}
	for _, c := range []struct {
		name               string
		inDefinition       bool
		from, to, wantPart string
	}{
		{"agrees", false, "", "", ""},
		{"another kind", false, "kind: VirtualMachineSnapshot}", "kind: VirtualMachine}", "composes compose.openova.io/v1alpha1 VirtualMachine,"},
		{"another version", false, "openova.io/v1alpha1", "openova.io/v1beta1", "composes compose.openova.io/v1beta1"},
		{"not the default", false, "metadata: {name: virtualmachinesnapshot-native}", "metadata: {name: virtualmachinesnapshot-other}", "the definition's default is"},
		{"a field of spec not read", false, "fromFieldPath: spec.machineRef.cloudId", "fromFieldPath: metadata.uid", "the fields of spec read are [retainDays]"},
		{"a field of spec the definition lacks", false, "spec.machineRef.cloudId", "spec.machine.cloudId", "the fields of spec read are [machine retainDays]"},
		{"the combined read counts", false, "{fromFieldPath: spec.retainDays}", "{fromFieldPath: metadata.uid}", "the fields of spec read are [machineRef]"},
		{"a field of status not written", false, "{type: ToCompositeFieldPath, fromFieldPath: status.atProvider.outputs.taken_at", "{type: FromCompositeFieldPath, fromFieldPath: status.atProvider.outputs.taken_at", "the fields of status written are [snapshotIds]"},
		{"a write outside status", false, "toFieldPath: status.takenAt}", "toFieldPath: status.takenAt}\n              - {type: ToCompositeFieldPath, fromFieldPath: status.atProvider.outputs.taken_at, toFieldPath: metadata.takenAt}", "writes metadata.takenAt, outside status"},
		{"an output the module lacks", false, "outputs.taken_at", "outputs.taken", "copies status.atProvider.outputs.taken,"},
		{"a copy that is not an output", false, "status.atProvider.outputs.taken_at", "status.atProvider.taken_at", "copies status.atProvider.taken_at,"},
		{"a combined write from outputs", false, takenAt, "{type: CombineToComposite, combine: {variables: [{fromFieldPath: status.atProvider.outputs.taken_at}]}, toFieldPath: status.takenAt}", ""},
		{"a combined write from no output", false, takenAt, "{type: CombineToComposite, combine: {variables: [{fromFieldPath: status.atProvider.outputs.taken}]}, toFieldPath: status.takenAt}", "copies status.atProvider.outputs.taken,"},
		{"an undeclared variable", false, "{key: machine_cloud_id}", "{key: machine_id}", "the variable machine_id,"},
		{"no variable", false, "vars: [{key: snapshot_name}, {key: machine_cloud_id}]", "vars: []", "composes no variable"},
		{"no referenceable version", true, "referenceable: true", "referenceable: false", "no referenceable version"},
		{"a definition without spec", true, "properties: {machineRef: {}, retainDays: {}}", "properties: {}", "no referenceable version"},
		{"a definition without status", true, "properties: {snapshotIds: {}, takenAt: {}}", "properties: {}", "no referenceable version"},
	} {
		def, comp := goodSnapshotDefinition, goodSnapshotComposition
		edited := &comp
		if c.inDefinition {
			edited = &def
		}
		if c.from != "" {
			if !strings.Contains(*edited, c.from) {
				t.Fatalf("%s: the fixture has no %q", c.name, c.from)
			}
			*edited = strings.Replace(*edited, c.from, c.to, 1)
		}
		var d snapshotDefinition
		var sc snapshotComposition
		if err := yaml.Unmarshal([]byte(def), &d); err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal([]byte(comp), &sc); err != nil {
			t.Fatal(err)
		}
		problems := snapshotCompositionProblems(d, sc, outputs, variables)
		if c.wantPart == "" {
			if len(problems) != 0 {
				t.Errorf("%s: problems %q, want none", c.name, problems)
			}
			continue
		}
		if len(problems) != 1 || !strings.Contains(problems[0], c.wantPart) {
			t.Errorf("%s: problems %q, want exactly one containing %q", c.name, problems, c.wantPart)
		}
	}
}

// TestRenderSnapshotDefinition: the template's logic lines go and the default
// is put in, and nothing else changes.
func TestRenderSnapshotDefinition(t *testing.T) {
	template := "# a {{ $default }}\n{{- $default := 1 }}\n  name: {{ $default }}\n{{- end }}\nx: 1"
	want := "# a native\n  name: native\nx: 1"
	if got := renderSnapshotDefinition(template, "native"); got != want {
		t.Errorf("renderSnapshotDefinition = %q, want %q", got, want)
	}
}
