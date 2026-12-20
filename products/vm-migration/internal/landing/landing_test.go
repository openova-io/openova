package landing_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/landing/landingtest"
)

const (
	moduleSource = "git::https://gitea.example.test/catalog/infra.git//providers/local/day2/virtualmachine?ref=main"
	factsFile    = `{"source":"ConfigMapKey","format":"JSON","configMapKeyRef":{"name":"infrastructure-facts","key":"facts.json"}}`
)

func migration() *migrationv1alpha1.Migration {
	return &migrationv1alpha1.Migration{ObjectMeta: metav1.ObjectMeta{Name: "wave-1", Namespace: "acme-prod", UID: "uid-wave-1"}}
}

func inputs() landing.Inputs {
	return landing.Inputs{
		Migration:        migration(),
		VMID:             "vm-17",
		ModuleSource:     moduleSource,
		VarFiles:         []json.RawMessage{json.RawMessage(factsFile)},
		MachineName:      "web-01",
		MachineNamespace: "acme-apps",
		Flavor:           "m.large",
		Zone:             "zone-a",
		PrivateAddress:   "10.0.1.20",
		SubnetID:         "subnet-1",
		SecurityGroupIDs: []string{"sg-1", "sg-2"},
		RootDiskGiB:      40,
	}
}

func render(t *testing.T, in landing.Inputs) *unstructured.Unstructured {
	t.Helper()
	ws, err := landing.Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	return ws
}

func expectedName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "land-" + hex.EncodeToString(sum[:])[:10]
}

// vars returns the vars of the Workspace in order; a value that is not a
// string fails the test, because the provider takes string values only.
func vars(t *testing.T, ws *unstructured.Unstructured) [][2]string {
	t.Helper()
	list, _, err := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "vars")
	if err != nil {
		t.Fatalf("vars: %v", err)
	}
	out := make([][2]string, 0, len(list))
	for _, item := range list {
		m, _ := item.(map[string]interface{})
		key, keyOK := m["key"].(string)
		value, valueOK := m["value"].(string)
		if !keyOK || !valueOK {
			t.Fatalf("var %v is not a pair of strings", item)
		}
		out = append(out, [2]string{key, value})
	}
	return out
}

func portVars() [][2]string {
	return [][2]string{
		{"machine_name", "web-01"},
		{"machine_namespace", "acme-apps"},
		{"flavor", "m.large"},
		{"image", ""},
		{"power_state", "Stopped"},
		{"zone", "zone-a"},
		{"root_disk_gib", "40"},
		{"private_address", "10.0.1.20"},
		{"implementation", "native"},
		{"machine_images", "{}"},
		{"landing_stage", "port"},
		{"subnet_id", "subnet-1"},
		{"security_group_ids", `["sg-1","sg-2"]`},
	}
}

func TestNameIsTheHashOfMigrationAndMachine(t *testing.T) {
	cases := []struct {
		migration, vm string
		rehearsal     bool
		want          string
	}{
		{"wave-1", "vm-17", false, expectedName("wave-1/vm-17")},
		{"wave-1", "vm-17", true, expectedName("wave-1/vm-17") + "-r"},
		{"wave-1", "vm-18", false, expectedName("wave-1/vm-18")},
		{"wave-2", "vm-17", false, expectedName("wave-2/vm-17")},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		got := landing.Name(c.migration, c.vm, c.rehearsal)
		if got != c.want {
			t.Errorf("Name(%q, %q, %v) = %q, want %q", c.migration, c.vm, c.rehearsal, got, c.want)
		}
		if seen[got] {
			t.Errorf("Name(%q, %q, %v) = %q collides with another machine", c.migration, c.vm, c.rehearsal, got)
		}
		seen[got] = true
	}
}

func TestRenderWritesTheWorkspaceAtStagePort(t *testing.T) {
	ws := render(t, inputs())
	name := expectedName("wave-1/vm-17")
	isController := true
	var facts map[string]interface{}
	if err := json.Unmarshal([]byte(factsFile), &facts); err != nil {
		t.Fatal(err)
	}
	nested := func(fields ...string) interface{} {
		v, _, _ := unstructured.NestedFieldNoCopy(ws.Object, fields...)
		return v
	}
	_, hasPolicies, _ := unstructured.NestedFieldNoCopy(ws.Object, "spec", "managementPolicies")
	_, hasSecretRef, _ := unstructured.NestedFieldNoCopy(ws.Object, "spec", "writeConnectionSecretToRef")

	checks := []struct {
		field     string
		got, want interface{}
	}{
		{"apiVersion", ws.GetAPIVersion(), "opentofu.m.upbound.io/v1beta1"},
		{"kind", ws.GetKind(), "Workspace"},
		{"name", ws.GetName(), name},
		{"namespace", ws.GetNamespace(), "acme-prod"},
		{"labels", ws.GetLabels(), map[string]string{
			"compose.openova.io/workspace-class": "unit",
			"migration.openova.io/migration":     "wave-1",
			"migration.openova.io/vm":            "vm-17",
		}},
		{"annotations", ws.GetAnnotations(), map[string]string{"crossplane.io/external-name": "acme-prod-" + name}},
		{"owner", ws.GetOwnerReferences(), []metav1.OwnerReference{{
			APIVersion: "migration.openova.io/v1alpha1", Kind: "Migration", Name: "wave-1", UID: "uid-wave-1",
			Controller: &isController, BlockOwnerDeletion: &isController,
		}}},
		{"providerConfigRef", nested("spec", "providerConfigRef"), map[string]interface{}{"kind": "ClusterProviderConfig", "name": "cloud"}},
		{"source", nested("spec", "forProvider", "source"), "Remote"},
		{"module", nested("spec", "forProvider", "module"), moduleSource},
		{"varFiles", nested("spec", "forProvider", "varFiles"), []interface{}{facts}},
		{"vars", vars(t, ws), portVars()},
		{"has managementPolicies", hasPolicies, false},
		{"has writeConnectionSecretToRef", hasSecretRef, false},
		{"stage", landing.Stage(ws), "port"},
	}
	for _, c := range checks {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s = %#v, want %#v", c.field, c.got, c.want)
		}
	}
}

func TestRenderRehearsalHasItsOwnNameAndNoAddress(t *testing.T) {
	in := inputs()
	in.Rehearsal = true
	ws := render(t, in)
	name := expectedName("wave-1/vm-17") + "-r"
	if ws.GetName() != name {
		t.Errorf("name = %q, want %q", ws.GetName(), name)
	}
	if got := ws.GetAnnotations()["crossplane.io/external-name"]; got != "acme-prod-"+name {
		t.Errorf("external name = %q, want %q", got, "acme-prod-"+name)
	}
	want := portVars()
	want[7] = [2]string{"private_address", ""}
	if got := vars(t, ws); !reflect.DeepEqual(got, want) {
		t.Errorf("vars = %v, want %v", got, want)
	}
}

func TestRenderWritesTheImageCatalogue(t *testing.T) {
	in := inputs()
	in.Image = "ubuntu-22.04"
	in.MachineImages = map[string]landing.MachineImage{
		"ubuntu-22.04": {Refs: map[string]string{"native": "img-ubuntu"}, OSFamily: "linux", OSVersion: "22.04", Arch: "x86_64", DefaultUser: "ubuntu"},
		"rocky-9":      {OSFamily: "linux", OSVersion: "9", Arch: "x86_64", DefaultUser: "rocky"},
	}
	ws := render(t, in)
	got := map[string]string{}
	for _, v := range vars(t, ws) {
		got[v[0]] = v[1]
	}
	if got["image"] != "ubuntu-22.04" {
		t.Errorf("image = %q, want ubuntu-22.04", got["image"])
	}
	var catalogue map[string]interface{}
	if err := json.Unmarshal([]byte(got["machine_images"]), &catalogue); err != nil {
		t.Fatalf("machine_images %q: %v", got["machine_images"], err)
	}
	want := map[string]interface{}{
		"ubuntu-22.04": map[string]interface{}{"refs": map[string]interface{}{"native": "img-ubuntu"}, "os_family": "linux", "os_version": "22.04", "arch": "x86_64", "default_user": "ubuntu"},
		"rocky-9":      map[string]interface{}{"refs": map[string]interface{}{}, "os_family": "linux", "os_version": "9", "arch": "x86_64", "default_user": "rocky"},
	}
	if !reflect.DeepEqual(catalogue, want) {
		t.Errorf("machine_images = %v, want %v", catalogue, want)
	}
}

func TestRenderRejectsIncompleteInputs(t *testing.T) {
	cases := []struct {
		name   string
		change func(*landing.Inputs)
		want   string
	}{
		{"no migration", func(in *landing.Inputs) { in.Migration = nil }, "no Migration"},
		{"no migration name", func(in *landing.Inputs) { in.Migration.Name = "" }, "migration name is empty"},
		{"no migration namespace", func(in *landing.Inputs) { in.Migration.Namespace = " " }, "migration namespace is empty"},
		{"no migration uid", func(in *landing.Inputs) { in.Migration.UID = "" }, "migration uid is empty"},
		{"no vm id", func(in *landing.Inputs) { in.VMID = "" }, "vm id is empty"},
		{"no module", func(in *landing.Inputs) { in.ModuleSource = "" }, "module source is empty"},
		{"no machine name", func(in *landing.Inputs) { in.MachineName = "" }, "machine name is empty"},
		{"no machine namespace", func(in *landing.Inputs) { in.MachineNamespace = "" }, "machine namespace is empty"},
		{"no flavor", func(in *landing.Inputs) { in.Flavor = "" }, "flavor is empty"},
		{"vm id not a label value", func(in *landing.Inputs) { in.VMID = "vm/17" }, "vm id \"vm/17\" is not a valid label value"},
		{"vm id too long", func(in *landing.Inputs) { in.VMID = strings.Repeat("v", 64) }, "is not a valid label value"},
		{"migration name not a label value", func(in *landing.Inputs) { in.Migration.Name = "wave 1" }, "migration name \"wave 1\" is not a valid label value"},
		{"no root disk", func(in *landing.Inputs) { in.RootDiskGiB = 0 }, "root disk size 0 GiB"},
		{"negative root disk", func(in *landing.Inputs) { in.RootDiskGiB = -1 }, "root disk size -1 GiB"},
		{"image outside the catalogue", func(in *landing.Inputs) { in.Image = "ubuntu-22.04" }, "image \"ubuntu-22.04\" is not in the image catalogue"},
		{"catalogue entry without a name", func(in *landing.Inputs) {
			in.MachineImages = map[string]landing.MachineImage{"": {}}
		}, "entry with an empty name"},
		{"catalogue entry named by a space", func(in *landing.Inputs) {
			in.MachineImages = map[string]landing.MachineImage{" ": {}}
		}, "entry with an empty name"},
		{"var file is a list", func(in *landing.Inputs) { in.VarFiles = []json.RawMessage{json.RawMessage(`[1]`)} }, "var file 0 is not a JSON object"},
		{"var file is null", func(in *landing.Inputs) {
			in.VarFiles = []json.RawMessage{json.RawMessage(factsFile), json.RawMessage(`null`)}
		}, "var file 1 is not a JSON object"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := inputs()
			c.change(&in)
			ws, err := landing.Render(in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Render error = %v, want one containing %q", err, c.want)
			}
			if ws != nil {
				t.Errorf("Render returned a Workspace with its error")
			}
		})
	}
	t.Run("root disk of one GiB", func(t *testing.T) {
		in := inputs()
		in.RootDiskGiB = 1
		got := ""
		for _, v := range vars(t, render(t, in)) {
			if v[0] == "root_disk_gib" {
				got = v[1]
			}
		}
		if got != "1" {
			t.Errorf("root_disk_gib = %q, want \"1\"", got)
		}
	})
}

// TestRenderWritesTheVariablesOfEveryLandingModule reads the virtualmachine
// module of every provider pack that takes the landing stage and compares
// the variables stage by stage. Every variable without a default comes from
// Render alone or from the facts var file, so stage port can apply; every
// variable Render or ToServer writes is declared; the variables only stage
// server needs are unset at stage port and carry the values ToServer was
// given at stage server; landing_stage and power_state move from port and
// Stopped to server and Running; every other variable keeps its value.
//
// The test checks names against the module and values against the inputs;
// it does not check that the values satisfy the module. Render writes image
// "" and machine_images "{}" when the Migration names no image, and with
// those the local module cannot boot a machine at stage server: choosing an
// image from the catalogue is the caller's duty.
func TestRenderWritesTheVariablesOfEveryLandingModule(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "..", "infra", "providers", "*", "day2", "virtualmachine", "variables.tf"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no virtualmachine module found under infra/providers")
	}
	fromFacts := map[string]bool{"region_code": true, "network_ids_json": true, "name_prefix": true}
	ws := render(t, inputs())
	port := map[string]string{}
	for _, v := range vars(t, ws) {
		port[v[0]] = v[1]
	}
	patch, err := landing.ToServer(ws, "vol-boot", []string{"vol-data"}, "linux", "bios", false)
	if err != nil || patch == nil {
		t.Fatalf("ToServer: %v", err)
	}
	server := map[string]string{}
	for _, v := range vars(t, ws) {
		server[v[0]] = v[1]
	}
	serverOnly := map[string]string{
		"boot_volume_id":  "vol-boot",
		"data_volume_ids": `["vol-data"]`,
		"guest":           `{"family":"linux","firmware":"bios"}`,
	}
	moved := map[string][2]string{
		"landing_stage": {"port", "server"},
		"power_state":   {"Stopped", "Running"},
	}
	for name, want := range serverOnly {
		if value, ok := port[name]; ok {
			t.Errorf("stage port sets %s = %q, want it unset", name, value)
		}
		if server[name] != want {
			t.Errorf("stage server sets %s = %q, want %q", name, server[name], want)
		}
	}
	for name, want := range moved {
		if port[name] != want[0] || server[name] != want[1] {
			t.Errorf("%s = %q at port and %q at server, want %q and %q", name, port[name], server[name], want[0], want[1])
		}
	}
	for name, value := range port {
		if _, ok := moved[name]; !ok && server[name] != value {
			t.Errorf("%s = %q at port and %q at server, want it kept", name, value, server[name])
		}
	}
	if len(server) != len(port)+len(serverOnly) {
		t.Errorf("stage server writes %d variables, want the %d of stage port and %d more", len(server), len(port), len(serverOnly))
	}
	start := regexp.MustCompile(`(?m)^variable "([a-z0-9_]+)" \{`)
	hasDefault := regexp.MustCompile(`(?m)^\s+default\s*=`)
	landingModules := 0
	for _, file := range files {
		body, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		if !strings.Contains(text, `variable "landing_stage" {`) {
			continue
		}
		landingModules++
		declared := map[string]bool{}
		spans := start.FindAllStringSubmatchIndex(text, -1)
		for i, span := range spans {
			name := text[span[2]:span[3]]
			end := len(text)
			if i+1 < len(spans) {
				end = spans[i+1][0]
			}
			declared[name] = true
			if _, ok := port[name]; !ok && !hasDefault.MatchString(text[span[0]:end]) && !fromFacts[name] {
				t.Errorf("%s: the required variable %s is not written by Render", file, name)
			}
		}
		if len(declared) == 0 {
			t.Errorf("%s declares no variable", file)
		}
		for name := range server {
			if !declared[name] {
				t.Errorf("%s does not declare the variable %s Render or ToServer writes", file, name)
			}
		}
	}
	if landingModules == 0 {
		t.Fatal("no virtualmachine module under infra/providers takes the landing stage")
	}
}

// newClient returns the test client with the provider that plays the OpenTofu
// provider on it.
func newClient(t *testing.T, objs ...client.Object) (client.WithWatch, *landingtest.Provider) {
	t.Helper()
	c, err := landingtest.NewClient(objs...)
	if err != nil {
		t.Fatal(err)
	}
	return c, &landingtest.Provider{Client: c}
}

func get(t *testing.T, c client.Client, key client.ObjectKey) *unstructured.Unstructured {
	t.Helper()
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	if err := c.Get(context.Background(), key, ws); err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	return ws
}

func gone(t *testing.T, c client.Client, key client.ObjectKey) bool {
	t.Helper()
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	err := c.Get(context.Background(), key, ws)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get %s: %v", key, err)
	}
	return apierrors.IsNotFound(err)
}

// landed creates the rendered Workspace and lets the provider apply it once.
func landed(t *testing.T, c client.Client, p *landingtest.Provider) client.ObjectKey {
	t.Helper()
	ws := render(t, inputs())
	if err := c.Create(context.Background(), ws); err != nil {
		t.Fatalf("create: %v", err)
	}
	key := client.ObjectKeyFromObject(ws)
	reconcile(t, p, key)
	return key
}

func reconcile(t *testing.T, p *landingtest.Provider, key client.ObjectKey) {
	t.Helper()
	if err := p.Reconcile(context.Background(), key); err != nil {
		t.Fatalf("provider reconcile %s: %v", key, err)
	}
}

func cond(conditionType, status string, generation int64, message string) map[string]interface{} {
	c := map[string]interface{}{"type": conditionType, "status": status}
	if generation != 0 {
		c["observedGeneration"] = generation
	}
	if message != "" {
		c["message"] = message
	}
	return c
}

// withStatus sets the status by assigning the maps, not through the
// unstructured setters: those deep-copy the value and panic on an int or an
// int32, which the rows of TestObserve put there on purpose.
func withStatus(t *testing.T, ws *unstructured.Unstructured, generation int64, outputs map[string]interface{}, conditions ...map[string]interface{}) *unstructured.Unstructured {
	t.Helper()
	ws.SetGeneration(generation)
	list := make([]interface{}, 0, len(conditions))
	for _, c := range conditions {
		list = append(list, c)
	}
	status := map[string]interface{}{"conditions": list}
	if outputs != nil {
		status["atProvider"] = map[string]interface{}{"outputs": outputs}
	}
	ws.Object["status"] = status
	return ws
}

func TestObserve(t *testing.T) {
	portOutputs := func() map[string]interface{} {
		return map[string]interface{}{"port_id": "port-1", "mac_address": "fa:16:3e:00:00:01"}
	}
	serverOutputs := func() map[string]interface{} {
		out := portOutputs()
		out["cloud_id"] = "server-1"
		return out
	}
	atServer := func(t *testing.T) *unstructured.Unstructured {
		ws := render(t, inputs())
		if _, err := landing.ToServer(ws, "vol-boot", nil, "linux", "bios", false); err != nil {
			t.Fatal(err)
		}
		return ws
	}
	withoutStage := func(t *testing.T) *unstructured.Unstructured {
		ws := render(t, inputs())
		list, _, _ := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "vars")
		kept := []interface{}{}
		for _, item := range list {
			if item.(map[string]interface{})["key"] != "landing_stage" {
				kept = append(kept, item)
			}
		}
		if err := unstructured.SetNestedSlice(ws.Object, kept, "spec", "forProvider", "vars"); err != nil {
			t.Fatal(err)
		}
		return ws
	}
	port := func(t *testing.T) *unstructured.Unstructured { return render(t, inputs()) }
	deleting := func(t *testing.T) *unstructured.Unstructured {
		ws := render(t, inputs())
		now := metav1.Now()
		ws.SetDeletionTimestamp(&now)
		return ws
	}
	noMAC := portOutputs()
	delete(noMAC, "mac_address")
	emptyPort := portOutputs()
	emptyPort["port_id"] = " "
	// at puts a generation of any Go type on a condition: the API server
	// decodes it as int64 or float64, a decoder with UseNumber as json.Number,
	// and code that builds the map in memory may put an int or an int32.
	at := func(conditionType string, generation interface{}) map[string]interface{} {
		return map[string]interface{}{"type": conditionType, "status": "True", "observedGeneration": generation}
	}

	cases := []struct {
		name        string
		ws          func(*testing.T) *unstructured.Unstructured
		generation  int64
		outputs     map[string]interface{}
		conditions  []map[string]interface{}
		wantReady   bool
		wantMessage string
	}{
		{"applied at stage port", port, 1, portOutputs(), []map[string]interface{}{cond("Synced", "True", 1, ""), cond("Ready", "True", 1, "")}, true, ""},
		{"not reconciled yet", port, 1, nil, nil, false, ""},
		{"synced for an older generation", port, 2, portOutputs(), []map[string]interface{}{cond("Synced", "True", 1, ""), cond("Ready", "True", 1, "")}, false, ""},
		{"ready for an older generation", port, 2, portOutputs(), []map[string]interface{}{cond("Synced", "True", 2, ""), cond("Ready", "True", 1, "")}, false, ""},
		{"ready without a generation", port, 2, portOutputs(), []map[string]interface{}{cond("Synced", "True", 2, ""), cond("Ready", "True", 0, "")}, true, ""},
		{"synced for an older generation, ready without one", port, 2, portOutputs(), []map[string]interface{}{cond("Synced", "True", 1, ""), cond("Ready", "True", 0, "")}, false, ""},
		{"no ready condition", port, 1, portOutputs(), []map[string]interface{}{cond("Synced", "True", 1, "")}, false, ""},
		{"not ready", port, 1, portOutputs(), []map[string]interface{}{cond("Synced", "True", 1, ""), cond("Ready", "False", 1, "")}, false, ""},
		{"provider error", port, 1, nil, []map[string]interface{}{cond("Synced", "False", 1, "apply: quota exceeded"), cond("Ready", "False", 1, "")}, false, "apply: quota exceeded"},
		{"provider error of an older generation", port, 2, portOutputs(), []map[string]interface{}{cond("Synced", "False", 1, "apply: quota exceeded")}, false, ""},
		{"synced with a message", port, 1, portOutputs(), []map[string]interface{}{cond("Synced", "True", 1, "drift corrected"), cond("Ready", "True", 1, "")}, true, ""},
		{"synced unknown with a message", port, 1, portOutputs(), []map[string]interface{}{cond("Synced", "Unknown", 1, "reconciling"), cond("Ready", "True", 1, "")}, false, ""},
		{"generation as float64", port, 1, portOutputs(), []map[string]interface{}{at("Synced", float64(1)), cond("Ready", "True", 1, "")}, true, ""},
		{"generation as int", port, 1, portOutputs(), []map[string]interface{}{at("Synced", int(1)), cond("Ready", "True", 1, "")}, true, ""},
		{"generation as int32", port, 1, portOutputs(), []map[string]interface{}{at("Synced", int32(1)), cond("Ready", "True", 1, "")}, true, ""},
		{"generation as json number", port, 1, portOutputs(), []map[string]interface{}{at("Synced", json.Number("1")), cond("Ready", "True", 1, "")}, true, ""},
		{"generation as a string", port, 1, portOutputs(), []map[string]interface{}{at("Synced", "1"), cond("Ready", "True", 1, "")}, false, ""},
		{"ready generation beyond int64 reads as none", port, 1, portOutputs(), []map[string]interface{}{cond("Synced", "True", 1, ""), at("Ready", json.Number("99999999999999999999"))}, true, ""},
		{"no MAC address", port, 1, noMAC, []map[string]interface{}{cond("Synced", "True", 1, ""), cond("Ready", "True", 1, "")}, false, ""},
		{"blank port id", port, 1, emptyPort, []map[string]interface{}{cond("Synced", "True", 1, ""), cond("Ready", "True", 1, "")}, false, ""},
		{"server without its cloud id", atServer, 2, portOutputs(), []map[string]interface{}{cond("Synced", "True", 2, ""), cond("Ready", "True", 2, "")}, false, ""},
		{"server applied", atServer, 2, serverOutputs(), []map[string]interface{}{cond("Synced", "True", 2, ""), cond("Ready", "True", 2, "")}, true, ""},
		{"no stage", withoutStage, 1, portOutputs(), []map[string]interface{}{cond("Synced", "True", 1, ""), cond("Ready", "True", 1, "")}, false, ""},
		{"being deleted", deleting, 1, portOutputs(), []map[string]interface{}{cond("Synced", "True", 1, ""), cond("Ready", "True", 1, "")}, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws := withStatus(t, c.ws(t), c.generation, c.outputs, c.conditions...)
			ready, outputs, message := landing.Observe(ws)
			if ready != c.wantReady || message != c.wantMessage {
				t.Errorf("Observe = ready %v message %q, want ready %v message %q", ready, message, c.wantReady, c.wantMessage)
			}
			for name, value := range c.outputs {
				if outputs[name] != value {
					t.Errorf("output %s = %q, want %q", name, outputs[name], value)
				}
			}
			if len(outputs) != len(c.outputs) {
				t.Errorf("outputs = %v, want the %d outputs of the status", outputs, len(c.outputs))
			}
		})
	}
}

func TestObserveReturnsOutputsThatAreNotStringsAsJSON(t *testing.T) {
	ws := withStatus(t, render(t, inputs()), 1,
		map[string]interface{}{
			"port_id": "port-1", "mac_address": "fa:16:3e:00:00:01", "fixed_ips": []interface{}{"10.0.1.20"}, "mtu": int64(1500),
			"floating_ip": nil, "weight": math.Inf(1),
		},
		cond("Synced", "True", 1, ""), cond("Ready", "True", 1, ""))
	ready, outputs, _ := landing.Observe(ws)
	if !ready {
		t.Fatal("Observe: not ready")
	}
	want := map[string]string{"port_id": "port-1", "mac_address": "fa:16:3e:00:00:01", "fixed_ips": `["10.0.1.20"]`, "mtu": "1500"}
	if !reflect.DeepEqual(outputs, want) {
		t.Errorf("outputs = %v, want %v: a null output and one JSON cannot write are left out", outputs, want)
	}
	if ready, outputs, message := landing.Observe(nil); ready || len(outputs) != 0 || message != "" {
		t.Errorf("Observe(nil) = %v %v %q, want not ready and nothing", ready, outputs, message)
	}

	// A null cloud id is no cloud id: stage server is not ready.
	server := render(t, inputs())
	if _, err := landing.ToServer(server, "vol-boot", nil, "linux", "bios", false); err != nil {
		t.Fatal(err)
	}
	server = withStatus(t, server, 2,
		map[string]interface{}{"port_id": "port-1", "mac_address": "fa:16:3e:00:00:01", "cloud_id": nil},
		cond("Synced", "True", 2, ""), cond("Ready", "True", 2, ""))
	ready, outputs, _ = landing.Observe(server)
	if _, ok := outputs["cloud_id"]; ready || ok {
		t.Errorf("Observe with a null cloud id = ready %v outputs %v, want not ready and no cloud_id", ready, outputs)
	}
}

func TestToServerMovesTheSameWorkspaceToStageServer(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)
	ws := get(t, c, key)
	if ready, outputs, _ := landing.Observe(ws); !ready || outputs["port_id"] == "" {
		t.Fatalf("stage port: ready %v outputs %v", ready, outputs)
	}
	external := ws.GetAnnotations()["crossplane.io/external-name"]

	patch, err := landing.ToServer(ws, "vol-boot", []string{"vol-data-1", "vol-data-2"}, "windows", "efi", true)
	if err != nil {
		t.Fatalf("ToServer: %v", err)
	}
	if err := c.Patch(ctx, ws, patch); err != nil {
		t.Fatalf("patch: %v", err)
	}

	moved := get(t, c, key)
	want := portVars()
	want[4] = [2]string{"power_state", "Running"}
	want[10] = [2]string{"landing_stage", "server"}
	want = append(want,
		[2]string{"boot_volume_id", "vol-boot"},
		[2]string{"data_volume_ids", `["vol-data-1","vol-data-2"]`},
		[2]string{"guest", `{"family":"windows","firmware":"efi"}`},
	)
	if got := vars(t, moved); !reflect.DeepEqual(got, want) {
		t.Errorf("vars = %v, want %v", got, want)
	}
	if moved.GetName() != key.Name || moved.GetAnnotations()["crossplane.io/external-name"] != external {
		t.Errorf("the move changed the name or the state: %s %v", moved.GetName(), moved.GetAnnotations())
	}
	if got, want := landing.ManagementPolicies(moved), []string{"Observe", "Create", "Update", "LateInitialize"}; !reflect.DeepEqual(got, want) {
		t.Errorf("management policies = %v, want %v: the server is kept when the Workspace is deleted", got, want)
	}
	if moved.GetGeneration() != 2 {
		t.Errorf("generation = %d, want 2", moved.GetGeneration())
	}
	if ready, _, _ := landing.Observe(moved); ready {
		t.Error("ready at stage server before the provider applied it")
	}

	reconcile(t, p, key)
	ready, outputs, message := landing.Observe(get(t, c, key))
	if !ready || outputs["cloud_id"] == "" || message != "" {
		t.Errorf("stage server: ready %v outputs %v message %q", ready, outputs, message)
	}
	if outputs["provider_id"] != "cloud://server-"+key.Name || outputs["power_state"] != "Running" {
		t.Errorf("stage server: provider_id %q power_state %q, want %q and Running", outputs["provider_id"], outputs["power_state"], "cloud://server-"+key.Name)
	}

	// Moving again replaces the values and adds no second var.
	again := get(t, c, key)
	if _, err := landing.ToServer(again, "vol-boot-2", nil, "linux", "bios", false); err != nil {
		t.Fatalf("ToServer again: %v", err)
	}
	count := map[string]int{}
	for _, v := range vars(t, again) {
		count[v[0]]++
	}
	for name, n := range count {
		if n != 1 {
			t.Errorf("var %s appears %d times", name, n)
		}
	}
	got := map[string]string{}
	for _, v := range vars(t, again) {
		got[v[0]] = v[1]
	}
	if got["boot_volume_id"] != "vol-boot-2" || got["data_volume_ids"] != "[]" || got["guest"] != `{"family":"linux","firmware":"bios"}` {
		t.Errorf("second move vars = %v", got)
	}

	// A deletion Release did not start, as the garbage collector's, keeps the server.
	if err := c.Delete(ctx, get(t, c, key)); err != nil {
		t.Fatal(err)
	}
	reconcile(t, p, key)
	if len(p.Destroyed) > 0 || !reflect.DeepEqual(p.Orphaned, []string{key.Name}) {
		t.Errorf("the deleted Workspace destroyed %v and kept %v, want %s kept", p.Destroyed, p.Orphaned, key.Name)
	}
}

func TestToServerRejectsBadInputs(t *testing.T) {
	cases := []struct {
		name     string
		boot     string
		data     []string
		family   string
		firmware string
		noStage  bool
		want     string
	}{
		{"no boot volume", "", nil, "linux", "bios", false, "boot volume id is empty"},
		{"blank data volume", "vol-boot", []string{"vol-1", " "}, "linux", "bios", false, "data volume id 1 is empty"},
		{"unknown family", "vol-boot", nil, "plan9", "bios", false, "guest family \"plan9\""},
		{"unknown firmware", "vol-boot", nil, "linux", "uefi", false, "firmware \"uefi\""},
		{"no stage", "vol-boot", nil, "linux", "bios", true, "not port or server"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws := render(t, inputs())
			if c.noStage {
				ws.Object["spec"].(map[string]interface{})["forProvider"].(map[string]interface{})["vars"] = []interface{}{}
			}
			before := ws.DeepCopy()
			patch, err := landing.ToServer(ws, c.boot, c.data, c.family, c.firmware, false)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("ToServer error = %v, want one containing %q", err, c.want)
			}
			if patch != nil {
				t.Error("ToServer returned a patch with its error")
			}
			if !reflect.DeepEqual(ws.Object, before.Object) {
				t.Error("ToServer changed the Workspace it rejected")
			}
		})
	}
	if _, err := landing.ToServer(nil, "vol-boot", nil, "linux", "bios", false); err == nil {
		t.Error("ToServer(nil) = nil error")
	}
}

func TestToServerPatchFailsWhenTheWorkspaceChanged(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)
	stale := get(t, c, key)
	reconcile(t, p, key) // the provider writes the status: a new resource version
	if get(t, c, key).GetResourceVersion() == stale.GetResourceVersion() {
		t.Fatal("the provider's reconcile left the resource version as it was")
	}
	patch, err := landing.ToServer(stale, "vol-boot", nil, "linux", "bios", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Patch(ctx, stale, patch); !apierrors.IsConflict(err) {
		t.Errorf("patch of a stale Workspace = %v, want a conflict", err)
	}
	if landing.Stage(get(t, c, key)) != landing.StagePort {
		t.Error("the stale patch moved the Workspace")
	}
}

// TestReleaseKeepsTheMachineOnAcceptance walks the release without destroy:
// observe only first, the deletion only after the provider accepted it, and
// the provider forgets the machine and keeps it.
func TestReleaseKeepsTheMachineOnAcceptance(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)
	applied := p.Applied[key.Name]

	if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("first Release = %v, want pending", err)
	}
	ws := get(t, c, key)
	if got := landing.ManagementPolicies(ws); !reflect.DeepEqual(got, []string{"Observe"}) {
		t.Fatalf("policies = %v, want [Observe]", got)
	}
	if ws.GetDeletionTimestamp() != nil || ws.GetGeneration() != 2 {
		t.Fatalf("after the first step: deleting %v generation %d, want not deleting at generation 2", ws.GetDeletionTimestamp(), ws.GetGeneration())
	}

	// The provider has not reconciled generation 2: no deletion yet.
	if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("second Release = %v, want pending", err)
	}
	if get(t, c, key).GetDeletionTimestamp() != nil {
		t.Fatal("deleted before the provider accepted observe only")
	}

	reconcile(t, p, key)
	if p.Applied[key.Name] != applied {
		t.Errorf("the provider applied the module %d times under observe only", p.Applied[key.Name]-applied)
	}
	if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("third Release = %v, want pending", err)
	}
	if get(t, c, key).GetDeletionTimestamp() == nil {
		t.Fatal("not deleted after the provider accepted observe only")
	}
	if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("Release while deleting = %v, want pending", err)
	}

	reconcile(t, p, key)
	if !reflect.DeepEqual(p.Orphaned, []string{key.Name}) || len(p.Destroyed) != 0 {
		t.Errorf("orphaned %v destroyed %v, want only %s orphaned", p.Orphaned, p.Destroyed, key.Name)
	}
	if got := p.PoliciesAtDeletion[key.Name]; !reflect.DeepEqual(got, []string{"Observe"}) {
		t.Errorf("policies at the deletion = %v, want [Observe]", got)
	}
	if err := landing.Release(ctx, c, key, false); err != nil {
		t.Errorf("Release of the deleted Workspace = %v, want nil", err)
	}
	if !gone(t, c, key) {
		t.Error("the Workspace is still there")
	}
}

func TestReleaseWaitsWhileTheProviderRefusesObserveOnly(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)
	if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("first Release = %v, want pending", err)
	}
	p.Fail = map[string]string{key.Name: "management policies are not enabled"}
	reconcile(t, p, key)
	for i := 0; i < 2; i++ {
		err := landing.Release(ctx, c, key, false)
		if !errors.Is(err, landing.ErrReleasePending) || !strings.Contains(err.Error(), "management policies are not enabled") {
			t.Fatalf("Release = %v, want pending with the provider's message", err)
		}
	}
	if get(t, c, key).GetDeletionTimestamp() != nil {
		t.Error("deleted although the provider refused observe only")
	}

	// Only a Synced False of the current generation is the provider's answer
	// to observe only: an older refusal, or a Synced that is not False, is
	// reported as not reconciled yet and without its message.
	rows := []struct {
		name   string
		synced []map[string]interface{}
		want   string
		absent string
	}{
		{"refused at an older generation", []map[string]interface{}{cond("Synced", "False", 1, "management policies are not enabled")}, "not reconciled observe only", "management policies are not enabled"},
		{"unknown at the current generation", []map[string]interface{}{cond("Synced", "Unknown", 2, "reconciling")}, "not reconciled observe only", "reconciling"},
		{"accepted at an older generation", []map[string]interface{}{cond("Synced", "True", 1, "")}, "not reconciled observe only", ""},
		{"no synced condition", nil, "not reconciled observe only", ""},
		{"refused at the current generation", []map[string]interface{}{cond("Synced", "False", 2, "denied by policy")}, "denied by policy", "not reconciled"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			c, p := newClient(t)
			key := landed(t, c, p)
			if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
				t.Fatalf("first Release = %v, want pending", err)
			}
			ws := get(t, c, key)
			if ws.GetGeneration() != 2 {
				t.Fatalf("generation %d after observe only, want 2", ws.GetGeneration())
			}
			conditions := append(append([]map[string]interface{}{}, row.synced...), cond("Ready", "True", 1, ""))
			withStatus(t, ws, 2, nil, conditions...)
			if err := c.Status().Update(ctx, ws); err != nil {
				t.Fatalf("status update: %v", err)
			}
			err := landing.Release(ctx, c, key, false)
			if !errors.Is(err, landing.ErrReleasePending) || !strings.Contains(err.Error(), row.want) {
				t.Fatalf("Release = %v, want pending with %q", err, row.want)
			}
			if row.absent != "" && strings.Contains(err.Error(), row.absent) {
				t.Errorf("Release = %v, want no %q in it", err, row.absent)
			}
			if get(t, c, key).GetDeletionTimestamp() != nil {
				t.Error("deleted before the provider accepted observe only")
			}
		})
	}
}

func TestReleaseDestroys(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)

	if err := landing.Release(ctx, c, key, true); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("Release = %v, want pending", err)
	}
	ws := get(t, c, key)
	if ws.GetDeletionTimestamp() == nil {
		t.Fatal("not deleted")
	}
	if got := landing.ManagementPolicies(ws); len(got) != 0 {
		t.Errorf("policies = %v, want none", got)
	}
	if err := landing.Release(ctx, c, key, true); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("Release while destroying = %v, want pending", err)
	}
	reconcile(t, p, key)
	if !reflect.DeepEqual(p.Destroyed, []string{key.Name}) || len(p.Orphaned) != 0 {
		t.Errorf("destroyed %v orphaned %v, want only %s destroyed", p.Destroyed, p.Orphaned, key.Name)
	}
	if err := landing.Release(ctx, c, key, true); err != nil {
		t.Errorf("Release of the destroyed Workspace = %v, want nil", err)
	}
}

// TestReleaseDestroysAfterObserveOnly is the rollback of a landing whose
// acceptance had begun: the policies go back to all before the deletion.
func TestReleaseDestroysAfterObserveOnly(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)
	if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("Release without destroy = %v, want pending", err)
	}
	reconcile(t, p, key)

	if err := landing.Release(ctx, c, key, true); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("Release = %v, want pending", err)
	}
	ws := get(t, c, key)
	if got := landing.ManagementPolicies(ws); !reflect.DeepEqual(got, []string{"*"}) || ws.GetDeletionTimestamp() != nil {
		t.Fatalf("policies %v deleting %v, want [*] and not deleting yet", got, ws.GetDeletionTimestamp())
	}
	if err := landing.Release(ctx, c, key, true); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("second Release = %v, want pending", err)
	}
	reconcile(t, p, key)
	if !reflect.DeepEqual(p.Destroyed, []string{key.Name}) || len(p.Orphaned) != 0 {
		t.Errorf("destroyed %v orphaned %v, want only %s destroyed", p.Destroyed, p.Orphaned, key.Name)
	}
	if got := p.PoliciesAtDeletion[key.Name]; !reflect.DeepEqual(got, []string{"*"}) {
		t.Errorf("policies at the deletion = %v, want [*]", got)
	}
	if !gone(t, c, key) {
		t.Error("the Workspace is still there")
	}
}

func TestReleaseOfAnAbsentWorkspace(t *testing.T) {
	c, _ := newClient(t)
	key := client.ObjectKey{Namespace: "acme-prod", Name: landing.Name("wave-1", "vm-17", false)}
	for _, destroy := range []bool{false, true} {
		if err := landing.Release(context.Background(), c, key, destroy); err != nil {
			t.Errorf("Release(destroy %v) = %v, want nil", destroy, err)
		}
	}
}

func TestReleaseDoesNotDeleteAWorkspaceThatChanged(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)
	raced := interceptor.NewClient(c, interceptor.Funcs{
		Delete: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			// Another writer changes the Workspace between the read and the deletion.
			ws := get(t, inner, key)
			ws.SetLabels(map[string]string{"changed": "true"})
			if err := inner.Update(ctx, ws); err != nil {
				t.Fatal(err)
			}
			return inner.Delete(ctx, obj, opts...)
		},
	})
	if err := landing.Release(ctx, raced, key, true); !errors.Is(err, landing.ErrReleasePending) || !strings.Contains(err.Error(), "changed before its deletion") {
		t.Fatalf("Release = %v, want pending because the Workspace changed", err)
	}
	if get(t, c, key).GetDeletionTimestamp() != nil {
		t.Error("deleted a Workspace that changed after it was read")
	}
}

// TestReleaseOfADeletionThatFails: a Workspace that went between the read and
// the deletion is released; any other failure of the deletion is an error, not
// a pending release.
func TestReleaseOfADeletionThatFails(t *testing.T) {
	notFound := func(name string) error {
		return apierrors.NewNotFound(landing.GVK.GroupVersion().WithResource("workspaces").GroupResource(), name)
	}
	for _, destroy := range []bool{true, false} {
		t.Run(fmt.Sprintf("gone, destroy %v", destroy), func(t *testing.T) {
			ctx := context.Background()
			c, p := newClient(t)
			key := landed(t, c, p)
			if !destroy {
				withPolicies(t, c, p, key, "Observe")
			}
			failing := interceptor.NewClient(c, interceptor.Funcs{
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					return notFound(key.Name)
				},
			})
			if err := landing.Release(ctx, failing, key, destroy); err != nil {
				t.Errorf("Release = %v, want nil for a Workspace that went", err)
			}
		})
	}
	t.Run("api server down", func(t *testing.T) {
		ctx := context.Background()
		c, p := newClient(t)
		key := landed(t, c, p)
		failing := interceptor.NewClient(c, interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return apierrors.NewServiceUnavailable("api server down")
			},
		})
		err := landing.Release(ctx, failing, key, true)
		if err == nil || errors.Is(err, landing.ErrReleasePending) || !strings.Contains(err.Error(), "delete Workspace") || !strings.Contains(err.Error(), "api server down") {
			t.Errorf("Release = %v, want the failure of the deletion", err)
		}
	})
}

func TestReleaseReportsAReadFailure(t *testing.T) {
	c, _ := newClient(t)
	broken := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return apierrors.NewServiceUnavailable("api server down")
		},
	})
	key := client.ObjectKey{Namespace: "acme-prod", Name: "land-x"}
	err := landing.Release(context.Background(), broken, key, false)
	if err == nil || errors.Is(err, landing.ErrReleasePending) || !strings.Contains(err.Error(), "api server down") {
		t.Errorf("Release = %v, want the read failure", err)
	}
}

// withPolicies sets the management policies of the Workspace key, and the
// provider reconciles the new generation.
func withPolicies(t *testing.T, c client.Client, p *landingtest.Provider, key client.ObjectKey, policies ...string) {
	t.Helper()
	ws := get(t, c, key)
	if err := unstructured.SetNestedStringSlice(ws.Object, policies, "spec", "managementPolicies"); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(context.Background(), ws); err != nil {
		t.Fatalf("update: %v", err)
	}
	reconcile(t, p, key)
}

// TestReleaseKeepsTheMachineUnderPoliciesThatAllowDelete: observe and delete,
// all, or delete alone is not observe only, so the deletion waits for observe
// only alone.
func TestReleaseKeepsTheMachineUnderPoliciesThatAllowDelete(t *testing.T) {
	for _, policies := range [][]string{{"Observe", "Delete"}, {"*"}, {"Delete"}} {
		t.Run(strings.Join(policies, " "), func(t *testing.T) {
			ctx := context.Background()
			c, p := newClient(t)
			key := landed(t, c, p)
			withPolicies(t, c, p, key, policies...)

			if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
				t.Fatalf("Release = %v, want pending", err)
			}
			ws := get(t, c, key)
			if got := landing.ManagementPolicies(ws); !reflect.DeepEqual(got, []string{"Observe"}) || ws.GetDeletionTimestamp() != nil {
				t.Fatalf("policies %v deleting %v, want [Observe] and not deleting yet", got, ws.GetDeletionTimestamp())
			}
			reconcile(t, p, key)
			if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
				t.Fatalf("second Release = %v, want pending", err)
			}
			reconcile(t, p, key)
			if !reflect.DeepEqual(p.Orphaned, []string{key.Name}) || len(p.Destroyed) != 0 {
				t.Errorf("orphaned %v destroyed %v, want only %s orphaned", p.Orphaned, p.Destroyed, key.Name)
			}
		})
	}
}

// TestReleaseDestroysUnderPoliciesThatAllowDelete: policies that allow Delete
// are kept as they are and the Workspace is deleted at once.
func TestReleaseDestroysUnderPoliciesThatAllowDelete(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)
	withPolicies(t, c, p, key, "Observe", "Delete")

	if err := landing.Release(ctx, c, key, true); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("Release = %v, want pending", err)
	}
	ws := get(t, c, key)
	if got := landing.ManagementPolicies(ws); !reflect.DeepEqual(got, []string{"Observe", "Delete"}) || ws.GetDeletionTimestamp() == nil {
		t.Fatalf("policies %v deleting %v, want [Observe Delete] and deleting", got, ws.GetDeletionTimestamp())
	}
	reconcile(t, p, key)
	if !reflect.DeepEqual(p.Destroyed, []string{key.Name}) || len(p.Orphaned) != 0 {
		t.Errorf("destroyed %v orphaned %v, want only %s destroyed", p.Destroyed, p.Orphaned, key.Name)
	}
}

// TestReleaseWithoutDestroyLeavesADestroyInProgress: once the destroy has
// begun, a release without destroy does not turn it into observe only.
func TestReleaseWithoutDestroyLeavesADestroyInProgress(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)
	if err := landing.Release(ctx, c, key, true); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("Release with destroy = %v, want pending", err)
	}
	if err := landing.Release(ctx, c, key, false); !errors.Is(err, landing.ErrReleasePending) {
		t.Fatalf("Release without destroy = %v, want pending", err)
	}
	if got := landing.ManagementPolicies(get(t, c, key)); len(got) != 0 {
		t.Errorf("policies = %v, want none", got)
	}
	reconcile(t, p, key)
	if !reflect.DeepEqual(p.Destroyed, []string{key.Name}) || len(p.Orphaned) != 0 {
		t.Errorf("destroyed %v orphaned %v, want only %s destroyed", p.Destroyed, p.Orphaned, key.Name)
	}
}

// TestReleaseDeletesOnce: a Workspace being deleted is not deleted again.
func TestReleaseDeletesOnce(t *testing.T) {
	for _, destroy := range []bool{true, false} {
		t.Run(fmt.Sprintf("destroy %v", destroy), func(t *testing.T) {
			ctx := context.Background()
			c, p := newClient(t)
			key := landed(t, c, p)
			deletes := 0
			counted := interceptor.NewClient(c, interceptor.Funcs{
				Delete: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return inner.Delete(ctx, obj, opts...)
				},
			})
			for i := 0; i < 4; i++ {
				if err := landing.Release(ctx, counted, key, destroy); !errors.Is(err, landing.ErrReleasePending) {
					t.Fatalf("Release %d = %v, want pending", i, err)
				}
				if i == 0 && !destroy {
					reconcile(t, p, key) // the provider accepts observe only
				}
			}
			if deletes != 1 || get(t, c, key).GetDeletionTimestamp() == nil {
				t.Errorf("%d deletions, deleting %v; want one deletion", deletes, get(t, c, key).GetDeletionTimestamp())
			}
		})
	}
}

func TestReleaseDoesNotSetPoliciesOnAWorkspaceThatChanged(t *testing.T) {
	ctx := context.Background()
	c, p := newClient(t)
	key := landed(t, c, p)
	raced := interceptor.NewClient(c, interceptor.Funcs{
		Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			// Another writer changes the Workspace between the read and the patch.
			ws := get(t, inner, key)
			ws.SetLabels(map[string]string{"changed": "true"})
			if err := inner.Update(ctx, ws); err != nil {
				t.Fatal(err)
			}
			return inner.Patch(ctx, obj, patch, opts...)
		},
	})
	for _, destroy := range []bool{false, true} {
		if destroy {
			withPolicies(t, c, p, key, "Observe")
		}
		before := landing.ManagementPolicies(get(t, c, key))
		if err := landing.Release(ctx, raced, key, destroy); !errors.Is(err, landing.ErrReleasePending) || !apierrors.IsConflict(err) {
			t.Errorf("Release(destroy %v) = %v, want pending and a conflict", destroy, err)
		}
		if got := landing.ManagementPolicies(get(t, c, key)); !reflect.DeepEqual(got, before) {
			t.Errorf("Release(destroy %v) set the policies %v on a Workspace that changed, want %v", destroy, got, before)
		}
	}
}

// TestReleaseOfAPolicyPatchThatFails: a Workspace that went between the read
// and the patch of its policies is released; any other failure of the patch is
// an error, not a pending release. A conflict is pending (the test above).
func TestReleaseOfAPolicyPatchThatFails(t *testing.T) {
	notFound := func(name string) error {
		return apierrors.NewNotFound(landing.GVK.GroupVersion().WithResource("workspaces").GroupResource(), name)
	}
	down := func(string) error { return apierrors.NewServiceUnavailable("api server down") }
	rows := []struct {
		name    string
		destroy bool
		err     func(name string) error
		want    string // "" for nil
	}{
		{"gone before observe only", false, notFound, ""},
		{"gone before the destroy is allowed", true, notFound, ""},
		{"api server down", false, down, "api server down"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			c, p := newClient(t)
			key := landed(t, c, p)
			if row.destroy {
				withPolicies(t, c, p, key, "Observe")
			}
			before := landing.ManagementPolicies(get(t, c, key))
			failing := interceptor.NewClient(c, interceptor.Funcs{
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return row.err(key.Name)
				},
			})
			err := landing.Release(ctx, failing, key, row.destroy)
			switch {
			case row.want == "" && err != nil:
				t.Errorf("Release = %v, want nil for a Workspace that went", err)
			case row.want != "" && (err == nil || errors.Is(err, landing.ErrReleasePending) || !strings.Contains(err.Error(), "set the policies") || !strings.Contains(err.Error(), row.want)):
				t.Errorf("Release = %v, want the failure of the patch with %q", err, row.want)
			}
			if got := landing.ManagementPolicies(get(t, c, key)); !reflect.DeepEqual(got, before) {
				t.Errorf("policies %v after a failed patch, want %v", got, before)
			}
		})
	}
}

// TestReleaseOfEachRequestAfterEachStart walks the table of the package
// comment: a release asked as keep or destroy, when no release has begun, when
// the keep has begun (the Workspace is being deleted under observe only) and
// when the destroy has begun (it is being deleted under policies that allow
// Delete). A begun release is final: the cells after a start write nothing.
func TestReleaseOfEachRequestAfterEachStart(t *testing.T) {
	type begun int
	const (
		none begun = iota
		keep
		destroy
	)
	names := map[begun]string{none: "none", keep: "keep", destroy: "destroy"}
	for _, start := range []begun{none, keep, destroy} {
		for _, asked := range []bool{false, true} {
			t.Run(fmt.Sprintf("asked destroy %v, begun %s", asked, names[start]), func(t *testing.T) {
				ctx := context.Background()
				c, p := newClient(t)
				key := landed(t, c, p)

				// Begin the release: one step a call with the provider
				// reconciling between them, and no reconcile once the deletion
				// is marked, which would finish it.
				if start != none {
					for i := 0; get(t, c, key).GetDeletionTimestamp() == nil; i++ {
						if i == 3 {
							t.Fatalf("the release as %s did not begin in 3 steps", names[start])
						}
						if err := landing.Release(ctx, c, key, start == destroy); !errors.Is(err, landing.ErrReleasePending) {
							t.Fatalf("Release while beginning = %v, want pending", err)
						}
						if get(t, c, key).GetDeletionTimestamp() == nil {
							reconcile(t, p, key)
						}
					}
				}
				before := get(t, c, key)
				writes := 0
				counted := interceptor.NewClient(c, interceptor.Funcs{
					Update: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						writes++
						return inner.Update(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, inner client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						writes++
						return inner.Patch(ctx, obj, patch, opts...)
					},
					Delete: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						writes++
						return inner.Delete(ctx, obj, opts...)
					},
				})

				if start == none {
					if err := landing.Release(ctx, counted, key, asked); !errors.Is(err, landing.ErrReleasePending) {
						t.Fatalf("Release = %v, want pending", err)
					}
					ws := get(t, c, key)
					policies, deleting := landing.ManagementPolicies(ws), ws.GetDeletionTimestamp() != nil
					if asked && (len(policies) != 0 || !deleting) {
						t.Errorf("destroy: policies %v deleting %v, want the default and deleting", policies, deleting)
					}
					if !asked && (!reflect.DeepEqual(policies, []string{"Observe"}) || deleting) {
						t.Errorf("keep: policies %v deleting %v, want [Observe] and not deleting", policies, deleting)
					}
					return
				}

				for i := 0; i < 2; i++ {
					err := landing.Release(ctx, counted, key, asked)
					if asked && start == keep {
						if !errors.Is(err, landing.ErrKeptNotDestroyed) || errors.Is(err, landing.ErrReleasePending) {
							t.Fatalf("Release %d = %v, want ErrKeptNotDestroyed and not pending", i, err)
						}
						if err.Error() != "the Workspace is being released as kept; a kept machine is not destroyed through its Workspace" {
							t.Errorf("message %q", err.Error())
						}
					} else if !errors.Is(err, landing.ErrReleasePending) {
						t.Fatalf("Release %d = %v, want pending", i, err)
					}
				}
				after := get(t, c, key)
				if got, want := landing.ManagementPolicies(after), landing.ManagementPolicies(before); !reflect.DeepEqual(got, want) {
					t.Errorf("policies %v after the begun release, want %v", got, want)
				}
				if writes != 0 || after.GetResourceVersion() != before.GetResourceVersion() {
					t.Errorf("%d writes, resource version %s then %s; want none", writes, before.GetResourceVersion(), after.GetResourceVersion())
				}

				reconcile(t, p, key)
				var orphaned, destroyed []string
				if start == keep {
					orphaned = []string{key.Name}
				} else {
					destroyed = []string{key.Name}
				}
				if !reflect.DeepEqual(p.Orphaned, orphaned) || !reflect.DeepEqual(p.Destroyed, destroyed) {
					t.Errorf("orphaned %v destroyed %v, want %v and %v", p.Orphaned, p.Destroyed, orphaned, destroyed)
				}
				if err := landing.Release(ctx, counted, key, asked); err != nil {
					t.Errorf("Release of the deleted Workspace = %v, want nil", err)
				}
				if !gone(t, c, key) {
					t.Error("the Workspace is still there")
				}
			})
		}
	}
}
