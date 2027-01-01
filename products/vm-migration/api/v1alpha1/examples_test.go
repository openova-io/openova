package v1alpha1

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/install"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// The tests in this file read the committed definitions in platform/vm-migration-kinds/chart/crds, the
// files the chart installs, and put objects through the steps the API server
// runs on a create or an update: pruning of unknown fields, defaulting, the
// OpenAPI schema, the list keys and the CEL rules with the server's cost limits.

const crdDir = "../../../../platform/vm-migration-kinds/chart/crds"

// ruleCount is the number of x-kubernetes-validations rules in the six
// definitions. A new rule changes it and needs its own cases below.
const ruleCount = 29

// admission holds what the API server builds from one definition.
type admission struct {
	crd        *apiextensions.CustomResourceDefinition
	structural *structuralschema.Structural
	schema     apiservervalidation.SchemaValidator
	cel        *cel.Validator
}

// outcome is what one create or update produced.
type outcome struct {
	errs   field.ErrorList
	pruned []string
	cost   int64
}

// loadDefinitions reads every file of that folder, defaults and converts it as
// the server does, and returns the definitions by kind.
func loadDefinitions(t *testing.T) map[string]*apiextensions.CustomResourceDefinition {
	t.Helper()
	scheme := runtime.NewScheme()
	install.Install(scheme)
	dir := os.DirFS(crdDir)
	names, err := fs.Glob(dir, "*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*apiextensions.CustomResourceDefinition{}
	for _, name := range names {
		data, err := fs.ReadFile(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		external := &apiextv1.CustomResourceDefinition{}
		if err := yaml.UnmarshalStrict(data, external); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		scheme.Default(external)
		internal := &apiextensions.CustomResourceDefinition{}
		if err := scheme.Convert(external, internal, nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// The server records the storage version on create before it validates.
		for _, v := range internal.Spec.Versions {
			if v.Storage {
				internal.Status.StoredVersions = []string{v.Name}
			}
		}
		if _, dup := out[internal.Spec.Names.Kind]; dup {
			t.Fatalf("%s: kind %s defined twice", name, internal.Spec.Names.Kind)
		}
		out[internal.Spec.Names.Kind] = internal
	}
	return out
}

// openAPISchema returns the schema of the only version. The internal form keeps
// a schema shared by every version at the top of the spec, not in the version.
func openAPISchema(t *testing.T, crd *apiextensions.CustomResourceDefinition) *apiextensions.JSONSchemaProps {
	t.Helper()
	if len(crd.Spec.Versions) != 1 {
		t.Fatalf("%s: %d versions, want one", crd.Name, len(crd.Spec.Versions))
	}
	validation := crd.Spec.Validation
	if crd.Spec.Versions[0].Schema != nil {
		validation = crd.Spec.Versions[0].Schema
	}
	if validation == nil || validation.OpenAPIV3Schema == nil {
		t.Fatalf("%s: no schema", crd.Name)
	}
	return validation.OpenAPIV3Schema
}

// loadAdmissions builds the validators of every kind.
func loadAdmissions(t *testing.T) map[string]*admission {
	t.Helper()
	out := map[string]*admission{}
	for kind, crd := range loadDefinitions(t) {
		props := openAPISchema(t, crd)
		ss, err := structuralschema.NewStructural(props)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		sv, _, err := apiservervalidation.NewSchemaValidator(props)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		cv := cel.NewValidator(ss, true, celconfig.PerCallLimit)
		if cv == nil {
			t.Fatalf("%s: no CEL rules found", kind)
		}
		out[kind] = &admission{crd: crd, structural: ss, schema: sv, cel: cv}
	}
	return out
}

// prepare prunes and defaults one object in place and returns the pruned paths.
func (a *admission) prepare(obj map[string]interface{}) []string {
	pruned := pruning.PruneWithOptions(obj, a.structural, true, structuralschema.UnknownFieldPathOptions{TrackUnknownFieldPaths: true})
	structuraldefaulting.Default(obj, a.structural)
	return pruned
}

// admit runs a create (old is nil) or an update of obj, both changed in place.
func (a *admission) admit(t *testing.T, obj, old map[string]interface{}) outcome {
	t.Helper()
	pruned := a.prepare(obj)
	var oldObj interface{}
	if old != nil {
		a.prepare(old)
		oldObj = old
	}
	errs := apiservervalidation.ValidateCustomResource(nil, obj, a.schema)
	errs = append(errs, listtype.ValidateListSetsAndMaps(nil, a.structural, obj)...)
	celErrs, remaining := a.cel.Validate(t.Context(), nil, a.structural, obj, oldObj, celconfig.RuntimeCELCostBudget)
	errs = append(errs, celErrs...)
	return outcome{errs: errs, pruned: pruned, cost: celconfig.RuntimeCELCostBudget - remaining}
}

// readExamples returns the documents of testdata/examples.yaml and
// testdata/migrationwave.yaml by kind.
func readExamples(t *testing.T) map[string]map[string]interface{} {
	t.Helper()
	out := map[string]map[string]interface{}{}
	for _, name := range []string{"examples.yaml", "migrationwave.yaml"} {
		readExampleFile(t, name, out)
	}
	return out
}

// readExampleFile adds the documents of one file of testdata to out.
func readExampleFile(t *testing.T, name string, out map[string]map[string]interface{}) {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS("testdata"), name)
	if err != nil {
		t.Fatal(err)
	}
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		js, err := yaml.YAMLToJSON(doc)
		if err != nil {
			t.Fatal(err)
		}
		obj := map[string]interface{}{}
		// The apimachinery decoder keeps whole numbers as int64, as the server does.
		if err := utiljson.Unmarshal(js, &obj); err != nil {
			t.Fatal(err)
		}
		if len(obj) == 0 {
			continue
		}
		kind, _ := obj["kind"].(string)
		out[kind] = obj
	}
}

// edit changes one object of a case.
type edit func(t *testing.T, obj map[string]interface{})

// walkTo returns the map or list that holds the last segment of path.
func walkTo(t *testing.T, obj map[string]interface{}, path string) (interface{}, string) {
	t.Helper()
	segs := strings.Split(path, ".")
	var node interface{} = obj
	for _, seg := range segs[:len(segs)-1] {
		switch n := node.(type) {
		case map[string]interface{}:
			next, ok := n[seg]
			if !ok {
				next = map[string]interface{}{}
				n[seg] = next
			}
			node = next
		case []interface{}:
			i, err := strconv.Atoi(seg)
			if err != nil || i >= len(n) {
				t.Fatalf("path %s: no item %s", path, seg)
			}
			node = n[i]
		default:
			t.Fatalf("path %s: %s is not a map or a list", path, seg)
		}
	}
	return node, segs[len(segs)-1]
}

func set(path string, v interface{}) edit {
	return func(t *testing.T, obj map[string]interface{}) {
		t.Helper()
		node, last := walkTo(t, obj, path)
		switch n := node.(type) {
		case map[string]interface{}:
			n[last] = runtime.DeepCopyJSONValue(v)
		case []interface{}:
			i, err := strconv.Atoi(last)
			if err != nil || i >= len(n) {
				t.Fatalf("path %s: no item %s", path, last)
			}
			n[i] = runtime.DeepCopyJSONValue(v)
		default:
			t.Fatalf("path %s: not a map or a list", path)
		}
	}
}

func del(path string) edit {
	return func(t *testing.T, obj map[string]interface{}) {
		t.Helper()
		node, last := walkTo(t, obj, path)
		n, ok := node.(map[string]interface{})
		if !ok {
			t.Fatalf("path %s: not a map", path)
		}
		if _, ok := n[last]; !ok {
			t.Fatalf("path %s: nothing to delete", path)
		}
		delete(n, last)
	}
}

// get returns the value at path.
func get(t *testing.T, obj map[string]interface{}, path string) interface{} {
	t.Helper()
	var node interface{} = obj
	for _, seg := range strings.Split(path, ".") {
		switch n := node.(type) {
		case map[string]interface{}:
			node = n[seg]
		case []interface{}:
			i, err := strconv.Atoi(seg)
			if err != nil || i >= len(n) {
				return nil
			}
			node = n[i]
		default:
			return nil
		}
	}
	return node
}

func strs(v ...string) []interface{} {
	out := make([]interface{}, len(v))
	for i, s := range v {
		out[i] = s
	}
	return out
}

// label is a DNS label of n characters, a, b..., c.
func label(n int) string {
	if n == 1 {
		return "a"
	}
	return "a" + strings.Repeat("b", n-2) + "c"
}

// build applies edits to a copy of the example of kind.
func build(t *testing.T, examples map[string]map[string]interface{}, kind string, edits []edit) map[string]interface{} {
	t.Helper()
	ex, ok := examples[kind]
	if !ok {
		t.Fatalf("no example of kind %s", kind)
	}
	obj := runtime.DeepCopyJSON(ex)
	for _, e := range edits {
		e(t, obj)
	}
	return obj
}

func join(groups ...[]edit) []edit {
	var out []edit
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// ruleCase is one create or update. refuse is empty for an accepted object;
// otherwise one error must contain it. For a CEL rule it is the rule's message.
type ruleCase struct {
	name   string
	kind   string
	edits  []edit
	update bool   // the example with old is the stored object
	old    []edit // edits of the stored object of an update
	refuse string
}

// asImage turns the vsphere example into a provider of type image.
var asImage = []edit{
	set("spec.type", "image"),
	del("spec.url"), del("spec.thumbprint"), del("spec.credentials"),
	del("spec.readPath"), del("spec.diskLibrary"), del("spec.networkCIDRs"),
}

const nameMessage = "metadata.name must match ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"

func ruleCases() []ruleCase {
	var cases []ruleCase
	for _, kind := range []string{"SourceProvider", "NetworkMap", "StorageMap", "MigrationPlan", "Migration", "MigrationWave"} {
		cases = append(cases,
			ruleCase{name: "name of one character", kind: kind, edits: []edit{set("metadata.name", "a")}},
			ruleCase{name: "name of 63 characters", kind: kind, edits: []edit{set("metadata.name", label(63))}},
			ruleCase{name: "name of 64 characters", kind: kind, edits: []edit{set("metadata.name", label(64))}, refuse: nameMessage},
			ruleCase{name: "name with a dot", kind: kind, edits: []edit{set("metadata.name", "app.tier-1")}, refuse: nameMessage},
			ruleCase{name: "name ending in a hyphen", kind: kind, edits: []edit{set("metadata.name", "app-")}, refuse: nameMessage},
		)
	}
	cases = append(cases, sourceProviderCases()...)
	cases = append(cases, mapCases()...)
	cases = append(cases, planCases()...)
	cases = append(cases, migrationCases()...)
	return append(cases, waveCases()...)
}

func waveCases() []ruleCase {
	const wv = "MigrationWave"
	const windowMessage = "spec.window.notAfter must be later than spec.window.notBefore"
	members := func(n int) []interface{} {
		out := make([]interface{}, n)
		for i := range out {
			out[i] = "run-" + strconv.Itoa(i)
		}
		return out
	}
	return []ruleCase{
		{name: "window of one second", kind: wv, edits: []edit{set("spec.window.notAfter", "2026-12-05T20:00:01Z")}},
		{name: "window closing when it opens", kind: wv, edits: []edit{set("spec.window.notAfter", "2026-12-05T20:00:00Z")}, refuse: windowMessage},
		{name: "window closing before it opens", kind: wv, edits: []edit{set("spec.window.notAfter", "2026-12-05T19:00:00Z")}, refuse: windowMessage},
		{name: "window without notBefore", kind: wv, edits: []edit{del("spec.window.notBefore")}, refuse: "spec.window.notBefore: Required value"},
		{name: "window without notAfter", kind: wv, edits: []edit{del("spec.window.notAfter")}, refuse: "spec.window.notAfter: Required value"},
		{name: "without a window", kind: wv, edits: []edit{del("spec.window")}, refuse: "spec.window: Required value"},
		{name: "notBefore not a time", kind: wv, edits: []edit{set("spec.window.notBefore", "tonight")}, refuse: "spec.window.notBefore"},
		{name: "notBefore empty", kind: wv, edits: []edit{set("spec.window.notBefore", "")}, refuse: "spec.window.notBefore in body must be of type date-time"},
		{name: "notAfter empty", kind: wv, edits: []edit{set("spec.window.notAfter", "")}, refuse: "spec.window.notAfter in body must be of type date-time"},
		{name: "one machine in flight", kind: wv, edits: []edit{set("spec.maxInFlight", int64(1))}},
		{name: "fifty machines in flight", kind: wv, edits: []edit{set("spec.maxInFlight", int64(50))}},
		{name: "no machine in flight", kind: wv, edits: []edit{set("spec.maxInFlight", int64(0))}, refuse: "spec.maxInFlight"},
		{name: "fifty-one machines in flight", kind: wv, edits: []edit{set("spec.maxInFlight", int64(51))}, refuse: "spec.maxInFlight"},
		{name: "order of 200 Migrations", kind: wv, edits: []edit{set("spec.order", members(200))}},
		{name: "order of 201 Migrations", kind: wv, edits: []edit{set("spec.order", members(201))}, refuse: "spec.order: Too many: 201"},
		{name: "order naming a Migration twice", kind: wv, edits: []edit{set("spec.order", strs("db-tier-run1", "db-tier-run1"))}, refuse: "spec.order[1]: Duplicate value"},
		{name: "order naming a Migration with a dot", kind: wv, edits: []edit{set("spec.order", strs("db.tier"))}, refuse: "spec.order[0]"},
		{name: "without an extension", kind: wv, edits: []edit{del("spec.extensionRef")}},
		{name: "extension of 64 characters", kind: wv, edits: []edit{set("spec.extensionRef", label(64))}, refuse: "spec.extensionRef"},
		{name: "Migration in a wave", kind: "Migration", edits: []edit{set("spec.wave", "vlan210-wave2")}},
		{name: "Migration moved to another wave", kind: "Migration", update: true, old: []edit{set("spec.wave", "vlan210-wave2")}, edits: []edit{set("spec.wave", "vlan210-wave3")}},
		{name: "Migration in a wave with a dot", kind: "Migration", edits: []edit{set("spec.wave", "vlan210.wave2")}, refuse: "spec.wave"},
		{name: "Migration in a wave of 64 characters", kind: "Migration", edits: []edit{set("spec.wave", label(64))}, refuse: "spec.wave"},
	}
}

func sourceProviderCases() []ruleCase {
	const sp = "SourceProvider"
	return append([]ruleCase{
		{name: "vsphere with every field", kind: sp},
		{name: "vsphere without readPath, which means vddk, with diskLibrary", kind: sp, edits: []edit{del("spec.readPath")}},
		{name: "image with no vsphere field", kind: sp, edits: asImage},
		{name: "vsphere without url", kind: sp, edits: []edit{del("spec.url")}, refuse: "spec.url is required when spec.type is vsphere"},
		{name: "image with url", kind: sp, edits: join(asImage, []edit{set("spec.url", "https://files.example.test/")}), refuse: "spec.url is forbidden when spec.type is image"},
		{name: "vsphere without thumbprint", kind: sp, edits: []edit{del("spec.thumbprint")}, refuse: "spec.thumbprint is required when spec.type is vsphere"},
		{name: "image with thumbprint", kind: sp, edits: join(asImage, []edit{set("spec.thumbprint", strings.Repeat("AA:", 19)+"AA")}), refuse: "spec.thumbprint is forbidden when spec.type is image"},
		{name: "image with diskLibrary", kind: sp, edits: join(asImage, []edit{set("spec.diskLibrary.image", "r.example.test/l@sha256:"+strings.Repeat("0", 64))}), refuse: "spec.diskLibrary is forbidden when spec.type is image"},
		{name: "vsphere without credentials", kind: sp, edits: []edit{del("spec.credentials")}, refuse: "spec.credentials is required when spec.type is vsphere"},
		{name: "image with readPath", kind: sp, edits: join(asImage, []edit{set("spec.readPath", "vddk")}), refuse: "spec.readPath is forbidden when spec.type is image"},
		{name: "vsphere with readPath vddk and no diskLibrary", kind: sp, edits: []edit{del("spec.diskLibrary")}, refuse: "spec.diskLibrary is required when spec.readPath is vddk (the value an absent readPath means for type vsphere)"},
		{name: "vsphere with no readPath and no diskLibrary", kind: sp, edits: []edit{del("spec.readPath"), del("spec.diskLibrary")}, refuse: "spec.diskLibrary is required when spec.readPath is vddk (the value an absent readPath means for type vsphere)"},
		{name: "vsphere without networkCIDRs", kind: sp, edits: []edit{del("spec.networkCIDRs")}, refuse: "spec.networkCIDRs is required when spec.type is vsphere"},
		// Schema bounds.
		{name: "thumbprint in lower case", kind: sp, edits: []edit{set("spec.thumbprint", strings.Repeat("ab:", 19)+"ab")}},
		{name: "thumbprint of 19 pairs", kind: sp, edits: []edit{set("spec.thumbprint", strings.Repeat("AA:", 18)+"AA")}, refuse: "spec.thumbprint"},
		{name: "thumbprint of 21 pairs", kind: sp, edits: []edit{set("spec.thumbprint", strings.Repeat("AA:", 20)+"AA")}, refuse: "spec.thumbprint"},
		{name: "url over http", kind: sp, edits: []edit{set("spec.url", "http://vcenter.example.test/sdk")}, refuse: "spec.url"},
		{name: "credentials epoch 0", kind: sp, edits: []edit{set("spec.credentials.epoch", int64(0))}, refuse: "spec.credentials.epoch"},
		{name: "credentials name of 63 characters", kind: sp, edits: []edit{set("spec.credentials.name", label(63))}},
		{name: "credentials name of 64 characters", kind: sp, edits: []edit{set("spec.credentials.name", label(64))}, refuse: "spec.credentials.name"},
		{name: "credentials name with a slash", kind: sp, edits: []edit{set("spec.credentials.name", "dc1/x")}, refuse: "spec.credentials.name"},
		{name: "disk library image by tag", kind: sp, edits: []edit{set("spec.diskLibrary.image", "r.example.test/vddk:8.0")}, refuse: "spec.diskLibrary.image"},
		{name: "disk library image with a digest of 63 characters", kind: sp, edits: []edit{set("spec.diskLibrary.image", "r.example.test/vddk@sha256:"+strings.Repeat("0", 63))}, refuse: "spec.diskLibrary.image"},
		{name: "disk library image with an upper-case digest", kind: sp, edits: []edit{set("spec.diskLibrary.image", "r.example.test/vddk@sha256:"+strings.Repeat("A", 64))}, refuse: "spec.diskLibrary.image"},
		{name: "readPath other than vddk", kind: sp, edits: []edit{set("spec.readPath", "nbd")}, refuse: "spec.readPath"},
		{name: "type other than vsphere and image", kind: sp, edits: []edit{set("spec.type", "hyperv")}, refuse: "spec.type"},
		{name: "limits at their maximum", kind: sp, edits: []edit{set("spec.limits.connectionsPerHost", int64(8)), set("spec.limits.machinesInFlight", int64(50))}},
		{name: "limits at their minimum", kind: sp, edits: []edit{set("spec.limits.connectionsPerHost", int64(1)), set("spec.limits.machinesInFlight", int64(1))}},
		{name: "connectionsPerHost 9", kind: sp, edits: []edit{set("spec.limits.connectionsPerHost", int64(9))}, refuse: "spec.limits.connectionsPerHost"},
		{name: "connectionsPerHost 0", kind: sp, edits: []edit{set("spec.limits.connectionsPerHost", int64(0))}, refuse: "spec.limits.connectionsPerHost"},
		{name: "machinesInFlight 51", kind: sp, edits: []edit{set("spec.limits.machinesInFlight", int64(51))}, refuse: "spec.limits.machinesInFlight"},
		{name: "networkCIDRs empty", kind: sp, edits: []edit{set("spec.networkCIDRs", []interface{}{})}, refuse: "spec.networkCIDRs"},
		{name: "networkCIDRs not a range", kind: sp, edits: []edit{set("spec.networkCIDRs", strs("192.0.2.300/32"))}, refuse: "spec.networkCIDRs"},
	}, networkCIDRCases()...)
}

func mapCases() []ruleCase {
	const nm, sm = "NetworkMap", "StorageMap"
	const unique = "spec.map source.id values must be unique"
	// Entry 0 of the network example is of type extension, entry 1 of type subnet.
	return []ruleCase{
		{name: "one extension and one subnet destination", kind: nm},
		{name: "subnet without subnetId", kind: nm, edits: []edit{del("spec.map.1.destination.subnetId")}, refuse: "destination.subnetId is required when destination.type is subnet"},
		{name: "subnet without cidr", kind: nm, edits: []edit{del("spec.map.1.destination.cidr")}, refuse: "destination.cidr is required when destination.type is subnet"},
		{name: "subnet with extensionRef", kind: nm, edits: []edit{set("spec.map.1.destination.extensionRef", "vlan300")}, refuse: "destination.extensionRef is forbidden when destination.type is subnet"},
		{name: "extension with cidr", kind: nm, edits: []edit{set("spec.map.0.destination.cidr", "10.21.0.0/24")}, refuse: "destination.cidr is forbidden when destination.type is extension"},
		{name: "extension with subnetId", kind: nm, edits: []edit{set("spec.map.0.destination.subnetId", "s-1")}, refuse: "destination.subnetId is forbidden when destination.type is extension"},
		{name: "extension without extensionRef", kind: nm, edits: []edit{del("spec.map.0.destination.extensionRef")}, refuse: "destination.extensionRef is required when destination.type is extension"},
		{name: "network source ids repeated", kind: nm, edits: []edit{set("spec.map.1.source.id", "dvportgroup-88")}, refuse: unique},
		{name: "network source ids differing in case", kind: nm, edits: []edit{set("spec.map.1.source.id", "DVPORTGROUP-88")}},
		{name: "cidr without a prefix", kind: nm, edits: []edit{set("spec.map.1.destination.cidr", "10.30.0.0")}, refuse: "spec.map[1].destination.cidr"},
		{name: "cidr of IPv6", kind: nm, edits: []edit{set("spec.map.1.destination.cidr", "fd00::/64")}, refuse: "spec.map[1].destination.cidr"},
		{name: "destination type other than subnet and extension", kind: nm, edits: []edit{set("spec.map.0.destination.type", "vpc")}, refuse: "spec.map[0].destination.type"},
		{name: "network map without entries", kind: nm, edits: []edit{set("spec.map", []interface{}{})}, refuse: "spec.map"},
		{name: "network source id of 81 characters", kind: nm, edits: []edit{set("spec.map.0.source.id", strings.Repeat("x", 81))}, refuse: "spec.map[0].source.id"},
		{name: "one storage entry", kind: sm},
		{name: "storage source ids repeated", kind: sm, edits: []edit{set("spec.map", []interface{}{storageEntry("datastore-55"), storageEntry("datastore-55")})}, refuse: unique},
		{name: "two storage entries", kind: sm, edits: []edit{set("spec.map", []interface{}{storageEntry("datastore-55"), storageEntry("datastore-56")})}},
		{name: "storage class empty", kind: sm, edits: []edit{set("spec.map.0.destination.storageClass", "")}, refuse: "spec.map[0].destination.storageClass"},
		{name: "storage provider not a DNS label", kind: sm, edits: []edit{set("spec.provider", "DC1")}, refuse: "spec.provider"},
	}
}

func storageEntry(id string) map[string]interface{} {
	return map[string]interface{}{"source": map[string]interface{}{"id": id}, "destination": map[string]interface{}{"storageClass": "evs-ssd"}}
}

func planCases() []ruleCase {
	const mp = "MigrationPlan"
	vm := func(id string) map[string]interface{} {
		return map[string]interface{}{"id": id, "flavor": "example.large.4"}
	}
	hook := map[string]interface{}{"name": "smoke", "phase": "PreCutover", "image": "r.example.test/h@sha256:" + strings.Repeat("2", 64)}
	disks := func(url, sum string) []interface{} {
		return []interface{}{map[string]interface{}{"url": url, "sha256": sum}}
	}
	return []ruleCase{
		{name: "warm plan of two machines", kind: mp},
		{name: "cold plan without warm settings", kind: mp, edits: []edit{set("spec.type", "cold"), del("spec.warm")}},
		{name: "machine identifier repeated", kind: mp, edits: []edit{set("spec.vms.1.id", "vm-4711")}, refuse: "Duplicate value"},
		{name: "hook name repeated", kind: mp, edits: []edit{set("spec.hooks", []interface{}{hook, hook})}, refuse: "Duplicate value"},
		{name: "hook image by tag", kind: mp, edits: []edit{set("spec.hooks.0.image", "r.example.test/h:1")}, refuse: "spec.hooks[0].image"},
		{name: "hook image with a digest of 63 characters", kind: mp, edits: []edit{set("spec.hooks.0.image", "r.example.test/h@sha256:"+strings.Repeat("2", 63))}, refuse: "spec.hooks[0].image"},
		{name: "machine with a disk image file", kind: mp, edits: []edit{set("spec.vms.0.disks", disks("https://files.example.test/a.qcow2", strings.Repeat("a", 64)))}},
		{name: "disk digest of 63 characters", kind: mp, edits: []edit{set("spec.vms.0.disks", disks("https://files.example.test/a.qcow2", strings.Repeat("a", 63)))}, refuse: "spec.vms[0].disks[0].sha256"},
		{name: "disk url over http", kind: mp, edits: []edit{set("spec.vms.0.disks", disks("http://files.example.test/a.qcow2", strings.Repeat("a", 64)))}, refuse: "spec.vms[0].disks[0].url"},
		{name: "hook timeout 7201", kind: mp, edits: []edit{set("spec.hooks.0.timeoutSeconds", int64(7201))}, refuse: "spec.hooks[0].timeoutSeconds"},
		{name: "route other than cloud-server", kind: mp, edits: []edit{set("spec.target.route", "image")}, refuse: "spec.target.route"},
		{name: "shutdown grace 0", kind: mp, edits: []edit{set("spec.shutdownGraceSeconds", int64(0))}},
		{name: "shutdown grace 3601", kind: mp, edits: []edit{set("spec.shutdownGraceSeconds", int64(3601))}, refuse: "spec.shutdownGraceSeconds"},
		{name: "precopy interval 4 minutes", kind: mp, edits: []edit{set("spec.warm.precopyIntervalMinutes", int64(4))}, refuse: "spec.warm.precopyIntervalMinutes"},
		{name: "no machine", kind: mp, edits: []edit{set("spec.vms", []interface{}{})}, refuse: "spec.vms"},
		{name: "200 machines", kind: mp, edits: []edit{set("spec.vms", machines(vm, 200))}},
		{name: "201 machines", kind: mp, edits: []edit{set("spec.vms", machines(vm, 201))}, refuse: "spec.vms"},
		{name: "machine without flavor", kind: mp, edits: []edit{del("spec.vms.0.flavor")}, refuse: "spec.vms[0].flavor"},
		{name: "probe port 65536", kind: mp, edits: []edit{set("spec.vms.0.probes", []interface{}{int64(65536)})}, refuse: "spec.vms[0].probes[0]"},
	}
}

func machines(vm func(string) map[string]interface{}, n int) []interface{} {
	out := make([]interface{}, n)
	for i := range out {
		out[i] = vm("vm-" + strconv.Itoa(i))
	}
	return out
}

func migrationCases() []ruleCase {
	const mg = "Migration"
	const vmsMessage = "spec.vms is immutable"
	withVMs := []edit{set("spec.vms", strs("vm-4711"))}
	return []ruleCase{
		{name: "create with a subset of machines", kind: mg, edits: withVMs},
		{name: "update moving the cutover", kind: mg, update: true, edits: []edit{set("spec.cutover", "2026-12-06T21:00:00Z")}},
		{name: "update removing the cutover", kind: mg, update: true, edits: []edit{del("spec.cutover")}},
		{name: "update keeping the subset", kind: mg, update: true, old: withVMs, edits: join(withVMs, []edit{set("spec.accept", true)})},
		{name: "update adding a subset", kind: mg, update: true, edits: withVMs, refuse: vmsMessage},
		{name: "update removing the subset", kind: mg, update: true, old: withVMs, refuse: vmsMessage},
		{name: "update changing the subset", kind: mg, update: true, old: withVMs, edits: []edit{set("spec.vms", strs("vm-4712"))}, refuse: vmsMessage},
		{name: "update changing the plan", kind: mg, update: true, edits: []edit{set("spec.plan", "app-tier-2")}, refuse: "spec.plan is immutable"},
		{name: "create as a rehearsal", kind: mg, edits: []edit{set("spec.rehearsal", true)}},
		{name: "update keeping the rehearsal", kind: mg, update: true, old: []edit{set("spec.rehearsal", true)}, edits: []edit{set("spec.rehearsal", true)}},
		{name: "update turning on the rehearsal", kind: mg, update: true, edits: []edit{set("spec.rehearsal", true)}, refuse: "spec.rehearsal is immutable"},
		{name: "update turning off the rehearsal", kind: mg, update: true, old: []edit{set("spec.rehearsal", true)}, edits: []edit{set("spec.rehearsal", false)}, refuse: "spec.rehearsal is immutable"},
		{name: "rollback requested with a reason of 200 characters", kind: mg, edits: []edit{set("spec.rollback", map[string]interface{}{"requested": true, "reason": strings.Repeat("r", 200)})}},
		{name: "rollback not requested without a reason", kind: mg, edits: []edit{set("spec.rollback", map[string]interface{}{"requested": false})}},
		{name: "rollback requested without a reason", kind: mg, edits: []edit{set("spec.rollback", map[string]interface{}{"requested": true})}, refuse: "spec.rollback.reason is required when spec.rollback.requested is true"},
		{name: "rollback reason of 201 characters", kind: mg, edits: []edit{set("spec.rollback", map[string]interface{}{"requested": true, "reason": strings.Repeat("r", 201)})}, refuse: "spec.rollback.reason"},
		{name: "rollback reason empty", kind: mg, edits: []edit{set("spec.rollback", map[string]interface{}{"requested": true, "reason": ""})}, refuse: "spec.rollback.reason"},
		{name: "cutover not a time", kind: mg, edits: []edit{set("spec.cutover", "tomorrow")}, refuse: "spec.cutover"},
		{name: "subset of 201 machines", kind: mg, edits: []edit{set("spec.vms", strs(strings.Split(strings.Repeat("v,", 201), ",")[:201]...))}, refuse: "spec.vms: Too many: 201"},
		{name: "cancel of 200 machines", kind: mg, edits: []edit{set("spec.cancel", strs(strings.Split(strings.Repeat("v,", 200), ",")[:200]...))}},
		{name: "cancel of 201 machines", kind: mg, edits: []edit{set("spec.cancel", strs(strings.Split(strings.Repeat("v,", 201), ",")[:201]...))}, refuse: "spec.cancel: Too many: 201"},
	}
}

// ruleMessages walks a schema and returns the message of every rule.
func ruleMessages(s *apiextensions.JSONSchemaProps) []string {
	if s == nil {
		return nil
	}
	var out []string
	for _, r := range s.XValidations {
		out = append(out, r.Message)
	}
	for _, p := range s.Properties {
		p := p
		out = append(out, ruleMessages(&p)...)
	}
	if s.Items != nil {
		out = append(out, ruleMessages(s.Items.Schema)...)
	}
	if s.AdditionalProperties != nil {
		out = append(out, ruleMessages(s.AdditionalProperties.Schema)...)
	}
	return out
}

func TestDefinitionsPassTheServersValidation(t *testing.T) {
	defs := loadDefinitions(t)
	kinds := make([]string, 0, len(defs))
	for kind := range defs {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	if got := strings.Join(kinds, ","); got != "Migration,MigrationPlan,MigrationWave,NetworkMap,SourceProvider,StorageMap" {
		t.Fatalf("kinds in %s: %s", crdDir, got)
	}
	rules := 0
	for _, kind := range kinds {
		crd := defs[kind]
		// This compiles every CEL rule and refuses one whose estimated cost
		// exceeds the per-call limit, as the server does on create.
		if errs := crdvalidation.ValidateCustomResourceDefinition(t.Context(), crd); len(errs) > 0 {
			t.Errorf("%s: %v", kind, errs.ToAggregate())
		}
		if crd.Spec.Group != GroupVersion.Group || crd.Spec.Scope != apiextensions.NamespaceScoped {
			t.Errorf("%s: group %s scope %s", kind, crd.Spec.Group, crd.Spec.Scope)
		}
		schema := openAPISchema(t, crd)
		v := crd.Spec.Versions[0]
		subresources := crd.Spec.Subresources
		if v.Subresources != nil {
			subresources = v.Subresources
		}
		if v.Name != GroupVersion.Version || !v.Served || !v.Storage || subresources == nil || subresources.Status == nil {
			t.Errorf("%s: version %s must be served, stored and have the status subresource", kind, v.Name)
		}
		rules += len(ruleMessages(schema))
	}
	if rules != ruleCount {
		t.Errorf("rules in the definitions: %d, want %d", rules, ruleCount)
	}
}

func TestEveryRuleHasARefusedCase(t *testing.T) {
	refused := map[string]bool{}
	for _, c := range ruleCases() {
		refused[c.kind+"|"+c.refuse] = true
	}
	for kind, crd := range loadDefinitions(t) {
		for _, msg := range ruleMessages(openAPISchema(t, crd)) {
			if !refused[kind+"|"+msg] {
				t.Errorf("%s: rule %q has no refused case", kind, msg)
			}
		}
	}
}

func TestExamplesAreAccepted(t *testing.T) {
	adm := loadAdmissions(t)
	examples := readExamples(t)
	if len(examples) != len(adm) {
		t.Fatalf("examples of %d kinds, definitions of %d", len(examples), len(adm))
	}
	for kind, ex := range examples {
		a, ok := adm[kind]
		if !ok {
			t.Fatalf("example of kind %s has no definition", kind)
		}
		got := a.admit(t, runtime.DeepCopyJSON(ex), nil)
		if len(got.errs) > 0 {
			t.Errorf("%s: %v", kind, got.errs.ToAggregate())
		}
		if len(got.pruned) > 0 {
			t.Errorf("%s: fields the definition does not know: %v", kind, got.pruned)
		}
	}
}

func TestRulesAcceptAndRefuse(t *testing.T) {
	adm := loadAdmissions(t)
	examples := readExamples(t)
	for _, c := range ruleCases() {
		t.Run(c.kind+"/"+c.name, func(t *testing.T) {
			obj := build(t, examples, c.kind, c.edits)
			var old map[string]interface{}
			if c.update {
				old = build(t, examples, c.kind, c.old)
			}
			got := adm[c.kind].admit(t, obj, old)
			if c.refuse == "" {
				if len(got.errs) > 0 {
					t.Fatalf("refused: %v", got.errs.ToAggregate())
				}
				return
			}
			for _, e := range got.errs {
				if strings.Contains(e.Error(), c.refuse) {
					t.Logf("refused: %s", e.Error())
					return
				}
			}
			t.Fatalf("want an error containing %q, got %v", c.refuse, got.errs.ToAggregate())
		})
	}
}

// TestUnknownFieldsArePruned shows the server drops a spec field the
// definition does not name and keeps the object, rather than refusing it.
func TestUnknownFieldsArePruned(t *testing.T) {
	adm := loadAdmissions(t)
	examples := readExamples(t)
	checks := []struct {
		kind, nested, want string
	}{
		{"SourceProvider", "spec.limits.unknownField", "spec.limits.unknownField,spec.unknownField"},
		{"MigrationPlan", "spec.vms.0.unknownField", "spec.unknownField,spec.vms[0].unknownField"},
	}
	for _, c := range checks {
		obj := build(t, examples, c.kind, []edit{set("spec.unknownField", "x"), set(c.nested, "x")})
		got := adm[c.kind].admit(t, obj, nil)
		if len(got.errs) > 0 {
			t.Fatalf("%s: %v", c.kind, got.errs.ToAggregate())
		}
		sort.Strings(got.pruned)
		if strings.Join(got.pruned, ",") != c.want {
			t.Errorf("%s: pruned %v, want %s", c.kind, got.pruned, c.want)
		}
		if get(t, obj, "spec.unknownField") != nil || get(t, obj, c.nested) != nil {
			t.Errorf("%s: an unknown field was kept", c.kind)
		}
	}
}

// TestDefaultsAreWritten shows the server writes the defaults of absent fields.
func TestDefaultsAreWritten(t *testing.T) {
	adm := loadAdmissions(t)
	examples := readExamples(t)
	checks := []struct {
		kind  string
		edits []edit
		want  map[string]interface{}
	}{
		{"SourceProvider", []edit{del("spec.limits")}, map[string]interface{}{"spec.limits.connectionsPerHost": int64(2), "spec.limits.machinesInFlight": int64(4)}},
		{"MigrationPlan", []edit{del("spec.warm"), del("spec.shutdownGraceSeconds"), del("spec.hooks.0.onFailure"), del("spec.hooks.0.scope"), del("spec.hooks.0.timeoutSeconds")}, map[string]interface{}{
			"spec.warm.precopyIntervalMinutes": int64(60), "spec.warm.lagAlarmFactor": int64(3), "spec.shutdownGraceSeconds": int64(300),
			"spec.hooks.0.onFailure": "Abort", "spec.hooks.0.scope": "PerVM", "spec.hooks.0.timeoutSeconds": int64(600), "spec.target.zone": "", "spec.vms.0.group": "app",
		}},
		{"Migration", nil, map[string]interface{}{"spec.accept": false, "spec.rehearsal": false}},
		{"MigrationWave", []edit{del("spec.maxInFlight")}, map[string]interface{}{"spec.maxInFlight": int64(5)}},
	}
	for _, c := range checks {
		obj := build(t, examples, c.kind, c.edits)
		if got := adm[c.kind].admit(t, obj, nil); len(got.errs) > 0 {
			t.Fatalf("%s: %v", c.kind, got.errs.ToAggregate())
		}
		for path, want := range c.want {
			if got := get(t, obj, path); got != want {
				t.Errorf("%s %s = %v (%T), want %v", c.kind, path, got, got, want)
			}
		}
		if c.kind == "Migration" {
			if cancel, ok := get(t, obj, "spec.cancel").([]interface{}); !ok || len(cancel) != 0 {
				t.Errorf("Migration spec.cancel = %v, want []", get(t, obj, "spec.cancel"))
			}
		}
	}
}

// TestUniquenessRuleCostAtTheBound runs the uniqueness rule of both maps at
// their largest legal input: 256 entries with 80-character identifiers. The
// rule must finish under the server's per-call cost limit, refuse a repeated
// identifier at that size, and the schema must refuse a 257th entry.
func TestUniquenessRuleCostAtTheBound(t *testing.T) {
	adm := loadAdmissions(t)
	examples := readExamples(t)
	entry := map[string]func(id string) map[string]interface{}{
		"NetworkMap": func(id string) map[string]interface{} {
			return map[string]interface{}{"source": map[string]interface{}{"id": id}, "destination": map[string]interface{}{"type": "extension", "extensionRef": "vlan210"}}
		},
		"StorageMap": func(id string) map[string]interface{} {
			return map[string]interface{}{"source": map[string]interface{}{"id": id}, "destination": map[string]interface{}{"storageClass": "evs-ssd"}}
		},
	}
	for kind, mk := range entry {
		entries := func(n int) []interface{} {
			out := make([]interface{}, n)
			for i := range out {
				// Identifiers of 80 characters that share a 77-character prefix.
				out[i] = mk(strings.Repeat("d", 77) + strconv.Itoa(100+i))
			}
			return out
		}
		full := entries(256)
		if id := get(t, map[string]interface{}{"m": full}, "m.255.source.id").(string); len(id) != 80 {
			t.Fatalf("identifier of %d characters", len(id))
		}
		got := adm[kind].admit(t, build(t, examples, kind, []edit{set("spec.map", full)}), nil)
		if len(got.errs) > 0 {
			t.Fatalf("%s at 256 entries: %v", kind, got.errs.ToAggregate())
		}
		if got.cost <= 0 || got.cost >= int64(celconfig.PerCallLimit) {
			t.Fatalf("%s at 256 entries: cost %d, want above 0 and under %d", kind, got.cost, celconfig.PerCallLimit)
		}
		t.Logf("%s: cost of the rules at 256 entries: %d of the per-call limit %d", kind, got.cost, celconfig.PerCallLimit)

		dup := entries(256)
		dup[255] = mk(get(t, map[string]interface{}{"m": dup}, "m.0.source.id").(string))
		got = adm[kind].admit(t, build(t, examples, kind, []edit{set("spec.map", dup)}), nil)
		if !hasDetail(got.errs, "spec.map source.id values must be unique") {
			t.Fatalf("%s: repeated identifier at 256 entries: %v", kind, got.errs.ToAggregate())
		}

		got = adm[kind].admit(t, build(t, examples, kind, []edit{set("spec.map", entries(257))}), nil)
		if !strings.Contains(got.errs.ToAggregate().Error(), "spec.map: Too many: 257") {
			t.Fatalf("%s at 257 entries: %v", kind, got.errs.ToAggregate())
		}
	}
}

func hasDetail(errs field.ErrorList, detail string) bool {
	for _, e := range errs {
		if e.Detail == detail {
			return true
		}
	}
	return false
}
