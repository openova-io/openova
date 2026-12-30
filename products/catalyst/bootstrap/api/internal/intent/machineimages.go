package intent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// A virtual machine is an Application whose Blueprint declares its parameter
// image with the install dialog's machine-image hint (bp-virtual-machine does;
// the writer reads the declaration, never the Blueprint's name). Its image is
// a NAME of the machine-image catalogue: ConfigMap machine-images of
// namespace catalyst-infra, whose file every region folder of the fleet
// repository holds. The writer is the only reader of that catalogue: when it
// writes a machine it resolves the name and writes the image's data
// (spec.parameters.resolvedImage) beside it, so the machine's Composition
// takes the data from its own spec, in whatever namespace the machine lives,
// and a machine keeps the image data it was created with.
const (
	// UIHintKey is the configSchema keyword that names a parameter's widget in the install dialog.
	UIHintKey = "x-catalyst-ui-hint"
	// MachineImageHint is the hint of the parameter image of a virtual machine's Blueprint.
	MachineImageHint = "machine-image"
	// MachineImagesModule is the module of the catalogue's file in each region folder.
	MachineImagesModule = "machine-ops"
	// MachineImagesFile is the catalogue's file, relative to a region folder.
	MachineImagesFile = "platform/" + MachineImagesModule + "/machine-images.yaml"
	// MachineImagesConfigMap is the name of the catalogue's ConfigMap.
	MachineImagesConfigMap = "machine-images"
	// MachineImagesNamespace is the namespace of the catalogue's ConfigMap.
	MachineImagesNamespace = "catalyst-infra"
	// MachineImagesDataKey is the key of the catalogue's document in the ConfigMap.
	MachineImagesDataKey = "machine-images.auto.tfvars.json"
)

// MachineImagesRepo is the fleet repository that holds the catalogue.
var MachineImagesRepo = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main"}

// MachineImage is one image of the catalogue.
type MachineImage struct {
	Refs        map[string]string `json:"refs"`
	OSFamily    string            `json:"os_family"`
	OSVersion   string            `json:"os_version"`
	Arch        string            `json:"arch"`
	DefaultUser string            `json:"default_user"`
}

var (
	// errNoCatalogue is returned by MachineImages when no region folder holds the catalogue.
	errNoCatalogue = errors.New("intent: no region folder holds the machine-image catalogue")
	// ErrMachineImages is wrapped when the catalogue cannot be used: regions that differ, a file that is not it.
	ErrMachineImages = errors.New("intent: the machine-image catalogue cannot be used")
	// ErrCloudProfile is wrapped when the cloud profile that gives the flavors of a virtual machine cannot be read.
	ErrCloudProfile = errors.New("intent: the cloud profile cannot be read")
)

// MachineImages reads the catalogue from the fleet repository: the file of
// every region folder, which must be the same. Regions that differ, a region
// folder or file that cannot be read (the repository or its folders missing,
// no FQDN, Git refusing or down), or a file that is not the catalogue wrap
// ErrMachineImages, and only it: the Git error is kept as text, so Refusal
// answers 503 machine-images-unusable, never the Git error's own code. A
// region folder without the file is skipped; no catalogue at all returns
// errNoCatalogue.
func MachineImages(ctx context.Context, d Deps) (map[string]MachineImage, error) {
	if d.Git == nil {
		return nil, fmt.Errorf("%w: no Git writer", ErrNotConfigured)
	}
	regions, err := gitwrite.Regions(ctx, d.Git, MachineImagesRepo, d.FQDN)
	if err != nil {
		return nil, fmt.Errorf("%w: the region folders of %s/%s cannot be listed: %v", ErrMachineImages, MachineImagesRepo.Owner, MachineImagesRepo.Name, err)
	}
	scope := gitwrite.RegionPlatform(d.FQDN, []string{MachineImagesModule}, regions)
	var content []byte
	sha := ""
	for _, region := range regions {
		path := "clusters/" + d.FQDN + "/regions/" + region + "/" + MachineImagesFile
		b, s, err := d.Git.Read(ctx, scope, MachineImagesRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %s cannot be read: %v", ErrMachineImages, path, err)
		}
		if sha != "" && s != sha {
			return nil, fmt.Errorf("%w: the region folders hold different catalogues", ErrMachineImages)
		}
		content, sha = b, s
	}
	if sha == "" {
		return nil, errNoCatalogue
	}
	return parseCatalogue(content)
}

// parseCatalogue decodes the catalogue's ConfigMap file.
func parseCatalogue(content []byte) (map[string]MachineImage, error) {
	var cm struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(content, &cm); err != nil {
		return nil, fmt.Errorf("%w: its file is not YAML: %v", ErrMachineImages, err)
	}
	doc, ok := cm.Data[MachineImagesDataKey]
	if cm.APIVersion != "v1" || cm.Kind != "ConfigMap" || cm.Metadata.Name != MachineImagesConfigMap || !ok {
		return nil, fmt.Errorf("%w: the file %s is not ConfigMap %s with key %s", ErrMachineImages, MachineImagesFile, MachineImagesConfigMap, MachineImagesDataKey)
	}
	var images struct {
		Images *map[string]MachineImage `json:"machine_images"`
	}
	if err := json.Unmarshal([]byte(doc), &images); err != nil {
		return nil, fmt.Errorf("%w: its document is not JSON: %v", ErrMachineImages, err)
	}
	if images.Images == nil {
		return nil, fmt.Errorf("%w: its document holds no object machine_images", ErrMachineImages)
	}
	// The catalogue's schema (machine-images.schema.json) requires every
	// field of an image: an image without one is not of the catalogue.
	for name, im := range *images.Images {
		if len(im.Refs) == 0 || im.OSFamily == "" || im.OSVersion == "" || im.Arch == "" || im.DefaultUser == "" {
			return nil, fmt.Errorf("%w: image %q lacks refs, os_family, os_version, arch or default_user", ErrMachineImages, name)
		}
	}
	return *images.Images, nil
}

var (
	imagePath    = field.NewPath("spec", "parameters", "image")
	flavorPath   = field.NewPath("spec", "parameters", "flavor")
	resolvedPath = []string{"spec", "parameters", "resolvedImage"}
)

// isVirtualMachine tells whether obj is an Application of a Blueprint, as the
// cache holds it, that declares its parameter image with MachineImageHint.
func isVirtualMachine(d Deps, obj *unstructured.Unstructured) bool {
	if d.Cache == nil || obj == nil {
		return false
	}
	name, _, _ := unstructured.NestedString(obj.Object, "spec", "blueprintRef", "name")
	bp := d.Cache.Get(d.ClusterID, "blueprint", "", name)
	if bp == nil {
		return false
	}
	hint, _, _ := unstructured.NestedString(bp.Object, "spec", "configSchema", "properties", "image", UIHintKey)
	return hint == MachineImageHint
}

// resolveMachine completes a virtual machine before it is written; any other
// Application is left as it is. old is the machine's file before an edit, nil
// on a create.
//
// On a create, when the image changes, or when old holds no resolved image or
// an empty one, it reads the catalogue and sets spec.parameters.resolvedImage to the image's
// data, over any value the caller gave; otherwise it keeps old's data. A name
// the catalogue does not hold, or an image with no native reference, is a
// *SchemaError (422) and nothing is written. An image whose data the
// definition of a virtual machine would refuse wraps ErrMachineImages (503)
// and names the image: the catalogue is at fault, not the caller, who never
// writes that data. On a create or when the flavor
// changes, the flavor must be one the cloud profile gives role
// virtual-machine.
func resolveMachine(ctx context.Context, d Deps, obj, old *unstructured.Unstructured) error {
	if !isVirtualMachine(d, obj) {
		return nil
	}
	image, _, _ := unstructured.NestedString(obj.Object, "spec", "parameters", "image")
	flavor, _, _ := unstructured.NestedString(obj.Object, "spec", "parameters", "flavor")
	var oldImage, oldFlavor string
	var oldResolved map[string]interface{}
	if old != nil {
		oldImage, _, _ = unstructured.NestedString(old.Object, "spec", "parameters", "image")
		oldFlavor, _, _ = unstructured.NestedString(old.Object, "spec", "parameters", "flavor")
		oldResolved, _, _ = unstructured.NestedMap(old.Object, resolvedPath...)
	}
	if old == nil || flavor != oldFlavor {
		if err := checkFlavor(ctx, d, obj, flavor); err != nil {
			return err
		}
	}
	if old != nil && image == oldImage && len(oldResolved) > 0 {
		return unstructured.SetNestedField(obj.Object, runtime.DeepCopyJSONValue(oldResolved), resolvedPath...)
	}
	refuse := func(detail string) error {
		return &SchemaError{Kind: obj.GetKind(), Name: obj.GetName(), Errors: field.ErrorList{field.Invalid(imagePath, image, detail)}}
	}
	images, err := MachineImages(ctx, d)
	if errors.Is(err, errNoCatalogue) {
		return refuse("there is no machine-image catalogue in " + MachineImagesNamespace)
	}
	if err != nil {
		return err
	}
	im, ok := images[image]
	if !ok {
		return refuse("the machine-image catalogue in " + MachineImagesNamespace + " holds no image of this name")
	}
	if im.Refs["native"] == "" {
		return refuse("the image has no native reference in the machine-image catalogue")
	}
	if name, value := definitionRefuses(im); name != "" {
		return fmt.Errorf("%w: image %q: its %s %q is not a value the definition of a virtual machine accepts", ErrMachineImages, image, name, value)
	}
	return unstructured.SetNestedField(obj.Object, map[string]interface{}{
		"refs":        map[string]interface{}{"native": im.Refs["native"]},
		"osFamily":    im.OSFamily,
		"osVersion":   im.OSVersion,
		"arch":        im.Arch,
		"defaultUser": im.DefaultUser,
	}, resolvedPath...)
}

// The definition of a virtual machine (the XRD of bp-crossplane-claims and the
// configSchema of bp-virtual-machine) accepts the resolved image's native
// reference and its four OS fields only in these shapes.
var (
	nativeRefShape = regexp.MustCompile(`^[A-Za-z0-9][-A-Za-z0-9._:/@+]*$`)
	osFieldShape   = regexp.MustCompile(`^[A-Za-z0-9_][-A-Za-z0-9._]*$`)
)

const (
	nativeRefMaxLength = 255
	osFieldMaxLength   = 63
)

// definitionRefuses names the first field of im, with its value, that the
// definition of a virtual machine would refuse; an empty name when it accepts
// them all.
func definitionRefuses(im MachineImage) (string, string) {
	if v := im.Refs["native"]; len(v) > nativeRefMaxLength || !nativeRefShape.MatchString(v) {
		return "refs.native", v
	}
	for _, f := range []struct{ name, value string }{
		{"os_family", im.OSFamily}, {"os_version", im.OSVersion}, {"arch", im.Arch}, {"default_user", im.DefaultUser},
	} {
		if len(f.value) > osFieldMaxLength || !osFieldShape.MatchString(f.value) {
			return f.name, f.value
		}
	}
	return "", ""
}

// checkFlavor refuses a flavor the cloud profile does not give role virtual-machine.
func checkFlavor(ctx context.Context, d Deps, obj *unstructured.Unstructured, flavor string) error {
	if d.MachineFlavors == nil {
		return fmt.Errorf("%w: no cloud profile to check the flavor of a virtual machine", ErrNotConfigured)
	}
	flavors, err := d.MachineFlavors(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCloudProfile, err)
	}
	if !slices.Contains(flavors, flavor) {
		return &SchemaError{Kind: obj.GetKind(), Name: obj.GetName(), Errors: field.ErrorList{field.NotSupported(flavorPath, flavor, flavors)}}
	}
	return nil
}

// sameResolvedImage makes resolved carry stored's resolved image, as the
// writer would keep it, so a virtual machine asked again is the same record.
func sameResolvedImage(resolved, stored map[string]interface{}) {
	v, ok, _ := unstructured.NestedFieldNoCopy(stored, resolvedPath...)
	if !ok {
		unstructured.RemoveNestedField(resolved, resolvedPath...)
		return
	}
	_ = unstructured.SetNestedField(resolved, runtime.DeepCopyJSONValue(v), resolvedPath...)
}
