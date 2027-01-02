package intent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const ubuntuImage = `{"refs":{"native":"img-ubuntu-2404"},"os_family":"ubuntu","os_version":"24.04","arch":"x86_64","default_user":"ubuntu"}`

// ubuntuResolved is the data the writer writes for ubuntuImage.
var ubuntuResolved = map[string]interface{}{
	"refs": map[string]interface{}{"native": "img-ubuntu-2404"}, "osFamily": "ubuntu", "osVersion": "24.04",
	"arch": "x86_64", "defaultUser": "ubuntu",
}

// debianImage is a second image whose every field differs from ubuntuImage.
const debianImage = `{"refs":{"native":"img-debian-12"},"os_family":"debian","os_version":"12","arch":"arm64","default_user":"admin"}`

// debianResolved is the data the writer writes for debianImage.
var debianResolved = map[string]interface{}{
	"refs": map[string]interface{}{"native": "img-debian-12"}, "osFamily": "debian", "osVersion": "12",
	"arch": "arm64", "defaultUser": "admin",
}

// putCatalogue writes the catalogue holding images (a JSON object of name to
// image) into the region folder of each region of the fleet repository.
func putCatalogue(t *testing.T, f *flux, images string, regions ...string) {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(images), &v); err != nil {
		t.Fatal(err)
	}
	doc, err := json.Marshal(map[string]any{"machine_images": v})
	if err != nil {
		t.Fatal(err)
	}
	b, err := yaml.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": MachineImagesConfigMap, "namespace": MachineImagesNamespace},
		"data":     map[string]string{MachineImagesDataKey: string(doc)},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range regions {
		f.Put(MachineImagesRepo, "clusters/example.invalid/regions/"+r+"/"+MachineImagesFile, b)
	}
}

// vmBlueprint is the Blueprint of the machines of these tests.
const vmBlueprint = "bp-virtual-machine"

// vmBlueprintObj is Blueprint vmBlueprint declaring its parameter image with
// the machine-image hint, as platform/virtual-machine/blueprint.yaml does.
func vmBlueprintObj() *unstructured.Unstructured {
	return blueprint(vmBlueprint, map[string]interface{}{"type": "object", "additionalProperties": true, "properties": map[string]interface{}{
		"image": map[string]interface{}{"type": "string", UIHintKey: MachineImageHint}}})
}

// newMachineTest is newTest with Blueprint vmBlueprint in the cache,
// flavors s3.large and s3.xlarge of role virtual-machine, and the catalogue
// holding image ubuntu-24.04 in regions alpha and beta.
func newMachineTest(t *testing.T) (*flux, *fakeCache, Deps) {
	t.Helper()
	f, c, d := newTest(t)
	c.set(vmBlueprintObj())
	d.MachineFlavors = func(context.Context) ([]string, error) { return []string{"s3.large", "s3.xlarge"}, nil }
	putCatalogue(t, f, `{"ubuntu-24.04":`+ubuntuImage+`}`, "alpha", "beta")
	return f, c, d
}

// machine is Application name of Blueprint vmBlueprint with this image and flavor.
func machine(t *testing.T, name, image, flavor string) *unstructured.Unstructured {
	t.Helper()
	obj := app(t, name)
	_ = unstructured.SetNestedField(obj.Object, vmBlueprint, "spec", "blueprintRef", "name")
	_ = unstructured.SetNestedMap(obj.Object, map[string]interface{}{"image": image, "flavor": flavor}, "spec", "parameters")
	return obj
}

func resolvedOf(obj *unstructured.Unstructured) map[string]interface{} {
	m, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters", "resolvedImage")
	return m
}

func TestCreateOfAVirtualMachineCommitsTheImageResolvedFromTheCatalogue(t *testing.T) {
	f, _, d := newMachineTest(t)
	vm := machine(t, "vm1", "ubuntu-24.04", "s3.large")
	// A value the caller gives is never written: the catalogue's data is.
	_ = unstructured.SetNestedMap(vm.Object, map[string]interface{}{"refs": map[string]interface{}{"native": "forged"}}, "spec", "parameters", "resolvedImage")
	if _, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{vm}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if n := len(f.Commits()); n != 1 {
		t.Fatalf("%d commits; want one", n)
	}
	file, _ := fileOf(t, f, "vm1")
	if got := resolvedOf(file); !reflect.DeepEqual(got, ubuntuResolved) {
		t.Fatalf("committed resolvedImage %v; want %v", got, ubuntuResolved)
	}
	if image, _, _ := unstructured.NestedString(file.Object, "spec", "parameters", "image"); image != "ubuntu-24.04" {
		t.Fatalf("committed image %q; want the name kept beside its data", image)
	}

	// A region folder without the file is skipped, before and after the one
	// that holds it.
	f, c, d := newTest(t)
	c.set(vmBlueprintObj())
	d.MachineFlavors = func(context.Context) ([]string, error) { return []string{"s3.large"}, nil }
	for _, r := range []string{"alpha", "gamma"} {
		f.Put(MachineImagesRepo, "clusters/example.invalid/regions/"+r+"/platform/other/x.yaml", []byte("a: b\n"))
	}
	putCatalogue(t, f, `{"ubuntu-24.04":`+ubuntuImage+`}`, "beta")
	if _, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{machine(t, "vm2", "ubuntu-24.04", "s3.large")}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatalf("one region of three holds the catalogue: %v", err)
	}
	if file, _ := fileOf(t, f, "vm2"); !reflect.DeepEqual(resolvedOf(file), ubuntuResolved) {
		t.Fatalf("committed resolvedImage %v; want %v", resolvedOf(file), ubuntuResolved)
	}
}

// failingGit is a Writer whose listing of the fleet repository or reading of
// its machine images fails as Git does: a missing repository, Gitea down, a robot with no token.
type failingGit struct {
	gitwrite.Writer
	list, read error
}

func (g failingGit) List(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, dir string) ([]gitwrite.Entry, error) {
	if g.list != nil && r == MachineImagesRepo {
		return nil, g.list
	}
	return g.Writer.List(ctx, s, r, dir)
}

func (g failingGit) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	if g.read != nil && r == MachineImagesRepo && strings.HasSuffix(path, "/"+MachineImagesFile) {
		return nil, "", g.read
	}
	return g.Writer.Read(ctx, s, r, path)
}

func TestCreateOfAVirtualMachineRefusesWhatItCannotResolve(t *testing.T) {
	cases := []struct {
		name, image, flavor, catalogue, field, code, message string
		status                                               int
		flavors                                              bool
	}{
		// An image whose data the definition of a virtual machine would refuse
		// is the catalogue's fault: 503 naming the image, never a 422 on a
		// field the caller does not write.
		{name: "an image the definition refuses", image: "u", flavor: "s3.large", catalogue: `{"u":{"refs":{"native":"img-1"},"os_family":"ubuntu","os_version":"24.04 LTS","arch":"x86_64","default_user":"ubuntu"}}`, status: 503, code: "machine-images-unusable", message: `image "u"`, flavors: true},
		{name: "unknown image", image: "debian-12", flavor: "s3.large", catalogue: `{"ubuntu-24.04":` + ubuntuImage + `}`, field: "spec.parameters.image", status: 422, code: "schema-invalid", flavors: true},
		{name: "no native reference", image: "u", flavor: "s3.large", catalogue: `{"u":{"refs":{"aws":"ami-1"},"os_family":"ubuntu","os_version":"24.04","arch":"x86_64","default_user":"ubuntu"}}`, field: "spec.parameters.image", status: 422, code: "schema-invalid", flavors: true},
		{name: "no catalogue", image: "ubuntu-24.04", flavor: "s3.large", field: "spec.parameters.image", status: 422, code: "schema-invalid", flavors: true},
		{name: "flavor of another role", image: "ubuntu-24.04", flavor: "s3.worker", catalogue: `{"ubuntu-24.04":` + ubuntuImage + `}`, field: "spec.parameters.flavor", status: 422, code: "schema-invalid", flavors: true},
		{name: "no cloud profile", image: "ubuntu-24.04", flavor: "s3.large", catalogue: `{"ubuntu-24.04":` + ubuntuImage + `}`, status: 503, code: "intent-not-configured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, c, d := newTest(t)
			c.set(vmBlueprintObj())
			if tc.flavors {
				d.MachineFlavors = func(context.Context) ([]string, error) { return []string{"s3.large"}, nil }
			}
			if tc.catalogue != "" {
				putCatalogue(t, f, tc.catalogue, "alpha")
			}
			_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{machine(t, "vm1", tc.image, tc.flavor)}, testUser, gitwrite.ViaAPI)
			status, body := Refusal(err)
			if status != tc.status || body["error"] != tc.code {
				t.Fatalf("%v: %d %v; want %d %s", err, status, body, tc.status, tc.code)
			}
			if tc.field != "" {
				fields, _ := body["fields"].([]map[string]string)
				if len(fields) != 1 || fields[0]["path"] != tc.field {
					t.Fatalf("fields %v; want one on %s", fields, tc.field)
				}
			} else if _, ok := body["fields"]; ok {
				t.Fatalf("fields %v; want none", body["fields"])
			}
			if msg, _ := body["message"].(string); !strings.Contains(msg, tc.message) {
				t.Fatalf("message %q; want it to name %s", msg, tc.message)
			}
			if n := len(f.Commits()); n != 0 {
				t.Fatalf("%d commits; want none", n)
			}
		})
	}
}

func TestCreateOfAVirtualMachineRefusesACatalogueItCannotUse(t *testing.T) {
	catalogue := func(t *testing.T, f *flux) { putCatalogue(t, f, `{"ubuntu-24.04":`+ubuntuImage+`}`, "alpha") }
	for name, set := range map[string]func(*testing.T, *flux, *Deps){
		"regions differ": func(t *testing.T, f *flux, _ *Deps) {
			putCatalogue(t, f, `{"ubuntu-24.04":`+ubuntuImage+`}`, "alpha")
			putCatalogue(t, f, `{"ubuntu-24.04":`+ubuntuImage+`,"other":`+ubuntuImage+`}`, "beta")
		},
		"not the ConfigMap": func(t *testing.T, f *flux, _ *Deps) {
			f.Put(MachineImagesRepo, "clusters/example.invalid/regions/alpha/"+MachineImagesFile, []byte("apiVersion: v1\nkind: Secret\n"))
		},
		"document not JSON": func(t *testing.T, f *flux, _ *Deps) {
			f.Put(MachineImagesRepo, "clusters/example.invalid/regions/alpha/"+MachineImagesFile,
				[]byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: machine-images}\ndata: {"+MachineImagesDataKey+": '{'}\n"))
		},
		"file not YAML": func(t *testing.T, f *flux, _ *Deps) {
			f.Put(MachineImagesRepo, "clusters/example.invalid/regions/alpha/"+MachineImagesFile, []byte("{"))
		},
		"document without machine_images": func(t *testing.T, f *flux, _ *Deps) {
			f.Put(MachineImagesRepo, "clusters/example.invalid/regions/alpha/"+MachineImagesFile,
				[]byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: machine-images}\ndata: {"+MachineImagesDataKey+": '{}'}\n"))
		},
		"an image without default_user": func(t *testing.T, f *flux, _ *Deps) {
			putCatalogue(t, f, `{"ubuntu-24.04":{"refs":{"native":"img-1"},"os_family":"ubuntu","os_version":"24.04","arch":"x86_64"}}`, "alpha")
		},
		"repository missing": func(t *testing.T, f *flux, d *Deps) {
			catalogue(t, f)
			d.Git = failingGit{Writer: f, list: fmt.Errorf("%w: repository openova/sovereign-regions", gitwrite.ErrNotFound)}
		},
		"no Sovereign FQDN": func(t *testing.T, f *flux, d *Deps) {
			catalogue(t, f)
			d.FQDN = ""
		},
		"Git down while listing": func(t *testing.T, f *flux, d *Deps) {
			catalogue(t, f)
			d.Git = failingGit{Writer: f, list: fmt.Errorf("%w: 502", gitwrite.ErrUnavailable)}
		},
		"file cannot be read": func(t *testing.T, f *flux, d *Deps) {
			catalogue(t, f)
			d.Git = failingGit{Writer: f, read: errors.New("no token for the robot")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, c, d := newTest(t)
			c.set(vmBlueprintObj())
			d.MachineFlavors = func(context.Context) ([]string, error) { return []string{"s3.large"}, nil }
			set(t, f, &d)
			_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{machine(t, "vm1", "ubuntu-24.04", "s3.large")}, testUser, gitwrite.ViaAPI)
			if status, body := Refusal(err); !errors.Is(err, ErrMachineImages) || status != http.StatusServiceUnavailable || body["error"] != "machine-images-unusable" || len(f.Commits()) != 0 {
				t.Fatalf("%v: %d %v, %d commits; want 503 machine-images-unusable and no commit", err, status, body, len(f.Commits()))
			}
		})
	}
	f, c, d := newTest(t)
	c.set(vmBlueprintObj())
	d.MachineFlavors = func(context.Context) ([]string, error) { return nil, errors.New("no installation document") }
	_ = f
	_, err := CreateApplications(context.Background(), d, "acme", []*unstructured.Unstructured{machine(t, "vm1", "ubuntu-24.04", "s3.large")}, testUser, gitwrite.ViaAPI)
	if status, body := Refusal(err); status != http.StatusServiceUnavailable || body["error"] != "cloud-profile-unreadable" {
		t.Fatalf("an unreadable cloud profile: %v (%d %v); want 503 cloud-profile-unreadable", err, status, body)
	}
}

func TestEditOfAVirtualMachineKeepsTheImageItWasCreatedWith(t *testing.T) {
	f, _, d := newMachineTest(t)
	vm := machine(t, "vm1", "ubuntu-24.04", "s3.large")
	kept := map[string]interface{}{"refs": map[string]interface{}{"native": "img-old"}, "osFamily": "ubuntu", "osVersion": "22.04", "arch": "x86_64", "defaultUser": "ubuntu"}
	_ = unstructured.SetNestedMap(vm.Object, kept, "spec", "parameters", "resolvedImage")
	putFile(t, f, vm)
	// The catalogue now resolves the name to other data, and the profile no
	// longer lists the flavor: neither touches an edit that keeps both.
	d.MachineFlavors = func(context.Context) ([]string, error) { return []string{"s3.xlarge"}, nil }
	if _, err := UpdateApplication(context.Background(), d, "acme", "vm1", "", func(o *unstructured.Unstructured) error {
		unstructured.RemoveNestedField(o.Object, "spec", "parameters", "resolvedImage")
		return unstructured.SetNestedField(o.Object, "Stopped", "spec", "parameters", "powerState")
	}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if file, _ := fileOf(t, f, "vm1"); !reflect.DeepEqual(resolvedOf(file), kept) {
		t.Fatalf("resolvedImage after an edit %v; want the data it was created with %v", resolvedOf(file), kept)
	}
	// A new flavor is checked; a new image is resolved again.
	if _, err := UpdateApplication(context.Background(), d, "acme", "vm1", "", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "s3.medium", "spec", "parameters", "flavor")
	}, testUser, gitwrite.ViaAPI); !errors.As(err, new(*SchemaError)) {
		t.Fatalf("a flavor the profile does not list: %v; want a schema error", err)
	}
	before := len(f.Commits())
	if _, err := UpdateApplication(context.Background(), d, "acme", "vm1", "", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "s3.xlarge", "spec", "parameters", "flavor")
	}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatalf("a flavor the profile lists: %v; want it written", err)
	}
	file, _ := fileOf(t, f, "vm1")
	if flavor, _, _ := unstructured.NestedString(file.Object, "spec", "parameters", "flavor"); flavor != "s3.xlarge" || len(f.Commits()) != before+1 || !reflect.DeepEqual(resolvedOf(file), kept) {
		t.Fatalf("after a flavor the profile lists: flavor %q, %d commits after %d, resolvedImage %v; want s3.xlarge in one commit with %v kept", flavor, len(f.Commits()), before, resolvedOf(file), kept)
	}
	putCatalogue(t, f, `{"ubuntu-24.04":`+ubuntuImage+`,"debian-12":`+debianImage+`}`, "alpha", "beta")
	if _, err := UpdateApplication(context.Background(), d, "acme", "vm1", "", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "debian-12", "spec", "parameters", "image")
	}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if file, _ := fileOf(t, f, "vm1"); !reflect.DeepEqual(resolvedOf(file), debianResolved) {
		t.Fatalf("resolvedImage after a new image %v; want %v", resolvedOf(file), debianResolved)
	}
	// A new image the catalogue does not hold is refused, and nothing is written.
	commits := len(f.Commits())
	_, err := UpdateApplication(context.Background(), d, "acme", "vm1", "", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "rocky-9", "spec", "parameters", "image")
	}, testUser, gitwrite.ViaAPI)
	status, body := Refusal(err)
	fields, _ := body["fields"].([]map[string]string)
	if status != http.StatusUnprocessableEntity || len(fields) != 1 || fields[0]["path"] != "spec.parameters.image" || len(f.Commits()) != commits {
		t.Fatalf("an unknown new image: %v (%d %v), %d commits after %d; want 422 on spec.parameters.image and no commit", err, status, body, len(f.Commits()), commits)
	}
	if file, _ := fileOf(t, f, "vm1"); !reflect.DeepEqual(resolvedOf(file), debianResolved) {
		t.Fatalf("resolvedImage after a refused edit %v; want %v", resolvedOf(file), debianResolved)
	}

	// A stored machine with no resolved image, or an empty one (a machine
	// written before the writer resolved images), takes the catalogue's data
	// at its next edit.
	for name, stored := range map[string]func(*unstructured.Unstructured){
		"no resolvedImage": func(*unstructured.Unstructured) {},
		"empty resolvedImage": func(o *unstructured.Unstructured) {
			_ = unstructured.SetNestedMap(o.Object, map[string]interface{}{}, resolvedPath...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, d := newMachineTest(t)
			vm := machine(t, "vm1", "ubuntu-24.04", "s3.large")
			stored(vm)
			putFile(t, f, vm)
			if _, err := UpdateApplication(context.Background(), d, "acme", "vm1", "", func(o *unstructured.Unstructured) error {
				return unstructured.SetNestedField(o.Object, "Stopped", "spec", "parameters", "powerState")
			}, testUser, gitwrite.ViaAPI); err != nil {
				t.Fatal(err)
			}
			if file, _ := fileOf(t, f, "vm1"); !reflect.DeepEqual(resolvedOf(file), ubuntuResolved) {
				t.Fatalf("resolvedImage after an edit %v; want the catalogue's %v", resolvedOf(file), ubuntuResolved)
			}
		})
	}
}

func TestSameRecordOfAVirtualMachineIgnoresTheResolvedImage(t *testing.T) {
	_, c, d := newMachineTest(t)
	stored := machine(t, "vm1", "ubuntu-24.04", "s3.large")
	_ = unstructured.SetNestedMap(stored.Object, ubuntuResolved, "spec", "parameters", "resolvedImage")
	asked := machine(t, "vm1", "ubuntu-24.04", "s3.large")
	if !SameRecord(d, stored, asked) {
		t.Fatal("a machine asked again without its resolved image is not the same record")
	}
	if SameRecord(d, stored, machine(t, "vm1", "ubuntu-24.04", "s3.xlarge")) {
		t.Fatal("a machine of another flavor is the same record")
	}
	// The data is the writer's: a value the caller gives is never compared.
	if !SameRecord(d, machine(t, "vm1", "ubuntu-24.04", "s3.large"), stored) {
		t.Fatal("a resolved image the caller gives makes another record")
	}
	other := app(t, "site")
	_ = unstructured.SetNestedMap(other.Object, ubuntuResolved, "spec", "parameters", "resolvedImage")
	if SameRecord(d, app(t, "site"), other) {
		t.Fatal("an Application of another Blueprint ignores spec.parameters.resolvedImage")
	}
	// The writer reads the Blueprint's declaration, never its name: without
	// the machine-image hint the same name is not a machine.
	c.set(blueprint(vmBlueprint, nil))
	if SameRecord(d, asked, stored) {
		t.Fatal("an Application of a Blueprint with no machine-image hint ignores spec.parameters.resolvedImage")
	}
}
