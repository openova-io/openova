// Package landing renders, reads, moves and releases the landing Workspace of
// one machine of a Migration.
//
// The landing Workspace is an OpenTofu Workspace of the virtualmachine module
// of the target cloud. It is created at stage port, where the module creates
// only the machine's network port and returns its id and MAC address, and it
// is moved to stage server, where the module creates the machine on that port
// from the converted volumes. This package makes no cloud call: it writes the
// Workspace object, the provider applies the module, and the package reads the
// provider's conditions and outputs back.
//
// When the landing ends, the Workspace is released in one of two ways. With
// destroy the Workspace is deleted under the default management policies, so
// the provider destroys what the module created (rollback, cancel, the end of
// a rehearsal). Without destroy the Workspace is first set to observe only;
// once the provider has accepted that, the Workspace is deleted and the
// provider forgets the machine and keeps it (acceptance).
//
// A release that has begun is final: the deletion of the Workspace starts it,
// and the policies the Workspace has then decide between keep and destroy. A
// later call asking for the other way does not change the policies. Release
// answers each request after each start as follows:
//
//	asked \ begun | none                  | keep                  | destroy
//	keep          | steps toward the keep | pending, then nil     | pending, then nil
//	destroy       | steps toward destroy  | ErrKeptNotDestroyed   | pending, then nil
//
// A keep asked after a destroy has begun is pending until the provider has
// destroyed the machine, then released: the machine is gone and nothing is
// left to keep. A destroy asked after a keep has begun returns
// ErrKeptNotDestroyed at every call: the machine stays, and the caller reports
// it rather than retries.
package landing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
)

// GVK is the kind of the landing Workspace.
var GVK = schema.GroupVersionKind{Group: "opentofu.m.upbound.io", Version: "v1beta1", Kind: "Workspace"}

// The metadata a landing Workspace carries.
const (
	// LabelWorkspaceClass marks a Workspace that holds one unit of the cloud.
	LabelWorkspaceClass = "compose.openova.io/workspace-class"
	// WorkspaceClassUnit is the value of LabelWorkspaceClass.
	WorkspaceClassUnit = "unit"
	// AnnotationExternalName names the OpenTofu state of the Workspace.
	AnnotationExternalName = "crossplane.io/external-name"
)

// The provider configuration every landing Workspace uses.
const (
	ProviderConfigKind = "ClusterProviderConfig"
	ProviderConfigName = "cloud"
)

// The stages of the landing.
const (
	// StagePort creates the machine's network port alone.
	StagePort = "port"
	// StageServer creates the machine on that port from the converted volumes.
	StageServer = "server"
)

// The management policies the package writes.
const (
	PolicyAll            = "*"
	PolicyObserve        = "Observe"
	PolicyCreate         = "Create"
	PolicyUpdate         = "Update"
	PolicyLateInitialize = "LateInitialize"
	PolicyDelete         = "Delete"
)

// The module variables the package writes, in the order Render writes them.
const (
	VarMachineName      = "machine_name"
	VarMachineNamespace = "machine_namespace"
	VarFlavor           = "flavor"
	VarImage            = "image"
	VarPowerState       = "power_state"
	VarZone             = "zone"
	VarRootDiskGiB      = "root_disk_gib"
	VarPrivateAddress   = "private_address"
	VarImplementation   = "implementation"
	VarMachineImages    = "machine_images"
	VarLandingStage     = "landing_stage"
	VarSubnetID         = "subnet_id"
	VarSecurityGroupIDs = "security_group_ids"
	VarBootVolumeID     = "boot_volume_id"
	VarDataVolumeIDs    = "data_volume_ids"
	VarGuest            = "guest"
)

// The fixed values of the module variables.
const (
	PowerStopped         = "Stopped"
	PowerRunning         = "Running"
	ImplementationNative = "native"
)

// The module outputs the package reads.
const (
	OutputPortID     = "port_id"
	OutputMACAddress = "mac_address"
	OutputCloudID    = "cloud_id"
)

// The outputs a stage must return before the landing Workspace is ready.
var stageOutputs = map[string][]string{
	StagePort:   {OutputPortID, OutputMACAddress},
	StageServer: {OutputPortID, OutputMACAddress, OutputCloudID},
}

// MachineImage is one entry of the module's image catalogue.
type MachineImage struct {
	// Refs maps an implementation to the image reference it boots.
	Refs        map[string]string `json:"refs"`
	OSFamily    string            `json:"os_family"`
	OSVersion   string            `json:"os_version"`
	Arch        string            `json:"arch"`
	DefaultUser string            `json:"default_user"`
}

// Inputs are what Render needs to write the landing Workspace of one machine.
type Inputs struct {
	// Migration owns the Workspace; the Workspace lives in its namespace.
	Migration *migrationv1alpha1.Migration
	// VMID is the source id of the machine.
	VMID string
	// Rehearsal renders the rehearsal Workspace: its own name, and no
	// private address, so the rehearsal never takes the machine's address.
	Rehearsal bool
	// ModuleSource is the address of the virtualmachine module.
	ModuleSource string
	// VarFiles are the var-file entries of the Workspace, written verbatim.
	VarFiles []json.RawMessage
	// MachineName and MachineNamespace name the machine in the target
	// Organization.
	MachineName      string
	MachineNamespace string
	Flavor           string
	Zone             string
	// PrivateAddress is the address the port takes; ignored for a rehearsal.
	PrivateAddress   string
	SubnetID         string
	SecurityGroupIDs []string
	// Image is the key of MachineImages the module boots when it cannot boot
	// the converted volume; empty when the module boots the volume.
	Image string
	// MachineImages is the module's image catalogue. Render refuses an Image
	// that is not one of its keys; the catalogue may hold entries when Image
	// is empty, and the module then uses them only if it boots an image.
	MachineImages map[string]MachineImage
	// RootDiskGiB is the size of the machine's system disk.
	RootDiskGiB int
}

// Name is the name of the landing Workspace of one machine of a Migration:
// land-<h>, with -r for the rehearsal, where h is the first 10 hexadecimal
// characters of the SHA-256 of "<migration>/<vm id>".
func Name(migration, vmID string, rehearsal bool) string {
	name := "land-" + jobs.Hash(migration+"/"+vmID)
	if rehearsal {
		name += "-r"
	}
	return name
}

// Render writes the landing Workspace of one machine at stage port. The
// Workspace starts managed (no management policies), with power state
// Stopped.
//
// The object is for Create only. Applied to an existing Workspace (an update,
// CreateOrUpdate or a server-side apply), it moves the Workspace back to stage
// port and drops the variables ToServer wrote. To move an existing Workspace,
// read it and use ToServer.
func Render(in Inputs) (*unstructured.Unstructured, error) {
	if err := validate(in); err != nil {
		return nil, err
	}
	mig := in.Migration
	name := Name(mig.Name, in.VMID, in.Rehearsal)

	varFiles := make([]interface{}, 0, len(in.VarFiles))
	for i, raw := range in.VarFiles {
		var entry map[string]interface{}
		if err := json.Unmarshal(raw, &entry); err != nil || entry == nil {
			return nil, fmt.Errorf("landing: var file %d is not a JSON object", i)
		}
		varFiles = append(varFiles, entry)
	}

	privateAddress := in.PrivateAddress
	if in.Rehearsal {
		privateAddress = ""
	}
	images, err := machineImagesJSON(in.MachineImages)
	if err != nil {
		return nil, err
	}
	groups, err := jsonList(in.SecurityGroupIDs)
	if err != nil {
		return nil, err
	}
	vars := []interface{}{
		variable(VarMachineName, in.MachineName),
		variable(VarMachineNamespace, in.MachineNamespace),
		variable(VarFlavor, in.Flavor),
		variable(VarImage, in.Image),
		variable(VarPowerState, PowerStopped),
		variable(VarZone, in.Zone),
		variable(VarRootDiskGiB, strconv.Itoa(in.RootDiskGiB)),
		variable(VarPrivateAddress, privateAddress),
		variable(VarImplementation, ImplementationNative),
		variable(VarMachineImages, images),
		variable(VarLandingStage, StagePort),
		variable(VarSubnetID, in.SubnetID),
		variable(VarSecurityGroupIDs, groups),
	}

	ws := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"providerConfigRef": map[string]interface{}{
				"kind": ProviderConfigKind,
				"name": ProviderConfigName,
			},
			"forProvider": map[string]interface{}{
				"source":   "Remote",
				"module":   in.ModuleSource,
				"varFiles": varFiles,
				"vars":     vars,
			},
		},
	}}
	ws.SetGroupVersionKind(GVK)
	ws.SetName(name)
	ws.SetNamespace(mig.Namespace)
	ws.SetLabels(map[string]string{
		LabelWorkspaceClass: WorkspaceClassUnit,
		jobs.LabelMigration: mig.Name,
		jobs.LabelVM:        in.VMID,
	})
	ws.SetAnnotations(map[string]string{AnnotationExternalName: mig.Namespace + "-" + name})
	ws.SetOwnerReferences([]metav1.OwnerReference{
		*metav1.NewControllerRef(mig, migrationv1alpha1.GroupVersion.WithKind("Migration")),
	})
	return ws, nil
}

func validate(in Inputs) error {
	if in.Migration == nil {
		return errors.New("landing: no Migration")
	}
	// The uid goes into the controller reference; the API server refuses a
	// reference without one only at create time, so Render refuses it first.
	required := []struct{ field, value string }{
		{"migration name", in.Migration.Name},
		{"migration namespace", in.Migration.Namespace},
		{"migration uid", string(in.Migration.UID)},
		{"vm id", in.VMID},
		{"module source", in.ModuleSource},
		{"machine name", in.MachineName},
		{"machine namespace", in.MachineNamespace},
		{"flavor", in.Flavor},
	}
	for _, r := range required {
		if strings.TrimSpace(r.value) == "" {
			return fmt.Errorf("landing: the %s is empty", r.field)
		}
	}
	for _, label := range []struct{ field, value string }{
		{"migration name", in.Migration.Name},
		{"vm id", in.VMID},
	} {
		if msgs := validation.IsValidLabelValue(label.value); len(msgs) > 0 {
			return fmt.Errorf("landing: the %s %q is not a valid label value: %s", label.field, label.value, strings.Join(msgs, "; "))
		}
	}
	if in.RootDiskGiB < 1 {
		return fmt.Errorf("landing: the root disk size %d GiB is not a positive whole number", in.RootDiskGiB)
	}
	if in.Image != "" {
		if _, ok := in.MachineImages[in.Image]; !ok {
			return fmt.Errorf("landing: the image %q is not in the image catalogue", in.Image)
		}
	}
	for key := range in.MachineImages {
		if strings.TrimSpace(key) == "" {
			return errors.New("landing: the image catalogue has an entry with an empty name")
		}
	}
	return nil
}

func variable(name, value string) map[string]interface{} {
	return map[string]interface{}{"key": name, "value": value}
}

func machineImagesJSON(images map[string]MachineImage) (string, error) {
	catalogue := make(map[string]MachineImage, len(images))
	for key, image := range images {
		if image.Refs == nil {
			image.Refs = map[string]string{}
		}
		catalogue[key] = image
	}
	out, err := json.Marshal(catalogue)
	if err != nil {
		return "", fmt.Errorf("landing: image catalogue: %w", err)
	}
	return string(out), nil
}

func jsonList(items []string) (string, error) {
	if items == nil {
		items = []string{}
	}
	out, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("landing: list: %w", err)
	}
	return string(out), nil
}

// Stage is the landing stage the Workspace asks the module for.
func Stage(ws *unstructured.Unstructured) string {
	value, _ := varValue(ws, VarLandingStage)
	return value
}

// Observe reads the landing Workspace. It is ready when the provider has
// reconciled the current generation (Synced True), the module is applied
// (Ready True) and the outputs of the stage are not empty. The outputs are
// returned as strings: a string output as it is, any other output as JSON; a
// null output, or one JSON cannot write, is left out.
// The message is the provider's error for the current generation, empty when
// there is none.
func Observe(ws *unstructured.Unstructured) (ready bool, outputs map[string]string, message string) {
	outputs = map[string]string{}
	if ws == nil {
		return false, outputs, ""
	}
	// The fields are read without a copy: a copy refuses values of a Go type
	// JSON does not decode to (an int put there in memory) by panicking.
	field, _, _ := unstructured.NestedFieldNoCopy(ws.Object, "status", "atProvider", "outputs")
	raw, _ := field.(map[string]interface{})
	for name, value := range raw {
		// A null output is no output: the module has not set it.
		if value == nil {
			continue
		}
		if s, ok := value.(string); ok {
			outputs[name] = s
			continue
		}
		out, err := json.Marshal(value)
		if err != nil {
			continue
		}
		outputs[name] = string(out)
	}

	generation := ws.GetGeneration()
	synced := condition(ws, "Synced")
	if synced.observedGeneration == generation && synced.status == string(metav1.ConditionFalse) {
		message = synced.message
	}
	if ws.GetDeletionTimestamp() != nil {
		return false, outputs, message
	}
	if synced.observedGeneration != generation || synced.status != string(metav1.ConditionTrue) {
		return false, outputs, message
	}
	// The provider stamps Ready with the generation too; a Ready of an older
	// generation is stale. A Ready without a generation is read as current,
	// because Synced True above already pins the generation.
	readyCond := condition(ws, "Ready")
	if readyCond.status != string(metav1.ConditionTrue) {
		return false, outputs, message
	}
	if readyCond.observedGeneration != 0 && readyCond.observedGeneration != generation {
		return false, outputs, message
	}
	required, known := stageOutputs[Stage(ws)]
	if !known {
		return false, outputs, message
	}
	for _, name := range required {
		if strings.TrimSpace(outputs[name]) == "" {
			return false, outputs, message
		}
	}
	return true, outputs, message
}

type conditionState struct {
	status             string
	message            string
	observedGeneration int64
}

// condition returns the condition of ws of the type named. An absent condition
// has the empty status, which is neither True nor False, so a caller needs no
// second test for its absence.
func condition(ws *unstructured.Unstructured, conditionType string) conditionState {
	field, _, _ := unstructured.NestedFieldNoCopy(ws.Object, "status", "conditions")
	list, _ := field.([]interface{})
	for _, item := range list {
		c, _ := item.(map[string]interface{})
		if c["type"] != conditionType {
			continue
		}
		state := conditionState{}
		state.status, _ = c["status"].(string)
		state.message, _ = c["message"].(string)
		state.observedGeneration = toInt64(c["observedGeneration"])
		return state
	}
	return conditionState{}
}

func toInt64(value interface{}) int64 {
	switch v := value.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case int32:
		return int64(v)
	case float64:
		return int64(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0
		}
		return n
	}
	return 0
}

// ToServer moves the landing Workspace to stage server: the module creates
// the machine on the port of stage port, from the converted boot volume and
// the data volumes in order, and starts it. It changes ws in place and
// returns the patch to send with it; the name, and so the state, stay the
// same. The patch carries the resource version, so it fails if the Workspace
// changed since it was read.
//
// With keep the same patch sets every management policy but Delete: the
// provider still applies the module, and a deletion Release did not start,
// such as the garbage collector's once the Migration is deleted, keeps the
// server, which is then the only running copy of a fenced source. Release
// still destroys it on request: it allows Delete first.
func ToServer(ws *unstructured.Unstructured, bootVolumeID string, dataVolumeIDs []string, family, firmware string, keep bool) (client.Patch, error) {
	if ws == nil {
		return nil, errors.New("landing: no Workspace")
	}
	if strings.TrimSpace(bootVolumeID) == "" {
		return nil, errors.New("landing: the boot volume id is empty")
	}
	for i, id := range dataVolumeIDs {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("landing: data volume id %d is empty", i)
		}
	}
	if family != "linux" && family != "windows" {
		return nil, fmt.Errorf("landing: the guest family %q is not linux or windows", family)
	}
	if firmware != "bios" && firmware != "efi" {
		return nil, fmt.Errorf("landing: the firmware %q is not bios or efi", firmware)
	}
	if stage := Stage(ws); stage != StagePort && stage != StageServer {
		return nil, fmt.Errorf("landing: the Workspace %s is at stage %q, not port or server", ws.GetName(), stage)
	}
	dataVolumes, err := jsonList(dataVolumeIDs)
	if err != nil {
		return nil, err
	}
	guest, err := json.Marshal(map[string]string{"family": family, "firmware": firmware})
	if err != nil {
		return nil, fmt.Errorf("landing: guest: %w", err)
	}
	orig := ws.DeepCopy()
	for _, v := range []struct{ name, value string }{
		{VarLandingStage, StageServer},
		{VarBootVolumeID, bootVolumeID},
		{VarDataVolumeIDs, dataVolumes},
		{VarGuest, string(guest)},
		{VarPowerState, PowerRunning},
	} {
		if err := setVar(ws, v.name, v.value); err != nil {
			return nil, err
		}
	}
	if keep {
		policies := []interface{}{PolicyObserve, PolicyCreate, PolicyUpdate, PolicyLateInitialize}
		if err := unstructured.SetNestedSlice(ws.Object, policies, "spec", "managementPolicies"); err != nil {
			return nil, fmt.Errorf("landing: the policies of %s: %w", ws.GetName(), err)
		}
	}
	return client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}), nil
}

func varValue(ws *unstructured.Unstructured, name string) (string, bool) {
	if ws == nil {
		return "", false
	}
	list, _, _ := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "vars")
	for _, item := range list {
		v, _ := item.(map[string]interface{})
		if v["key"] == name {
			value, _ := v["value"].(string)
			return value, true
		}
	}
	return "", false
}

func setVar(ws *unstructured.Unstructured, name, value string) error {
	list, _, err := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "vars")
	if err != nil {
		return fmt.Errorf("landing: the vars of %s: %w", ws.GetName(), err)
	}
	found := false
	for i, item := range list {
		v, _ := item.(map[string]interface{})
		if v["key"] == name {
			v["value"] = value
			list[i] = v
			found = true
		}
	}
	if !found {
		list = append(list, variable(name, value))
	}
	return unstructured.SetNestedSlice(ws.Object, list, "spec", "forProvider", "vars")
}

// ManagementPolicies are the management policies of the Workspace; nil when
// the field is absent, which the provider reads as all.
func ManagementPolicies(ws *unstructured.Unstructured) []string {
	policies, _, _ := unstructured.NestedStringSlice(ws.Object, "spec", "managementPolicies")
	return policies
}

func allowsDelete(policies []string) bool {
	if len(policies) == 0 {
		return true
	}
	for _, p := range policies {
		if p == PolicyAll || p == PolicyDelete {
			return true
		}
	}
	return false
}

func observeOnly(policies []string) bool {
	return len(policies) == 1 && policies[0] == PolicyObserve
}

// ErrReleasePending says the Workspace is not gone yet: call Release again
// when the Workspace changes.
var ErrReleasePending = errors.New("landing: the release of the Workspace is pending")

// ErrKeptNotDestroyed says a destroy was asked of a Workspace whose release as
// kept has begun: the machine stays. It is final; calling Release again
// returns it again until the Workspace is gone.
var ErrKeptNotDestroyed = errors.New("the Workspace is being released as kept; a kept machine is not destroyed through its Workspace")

// Release ends the landing Workspace named key. It takes one step a call and
// returns ErrReleasePending until the Workspace is gone, then nil.
//
// With destroy the Workspace is deleted under policies that allow Delete, so
// the provider destroys what the module created. Without destroy the
// management policies are first set to observe only, the Workspace is deleted
// only once the provider has reconciled that generation (Synced True), and the
// provider then forgets the machine and keeps it. Once the deletion has begun
// the policies are not changed again: a destroy asked of a Workspace being
// released as kept returns ErrKeptNotDestroyed (see the package comment).
//
// An absent Workspace is released, so c must read from the API server, not
// from a cache that may not hold the Workspace yet.
func Release(ctx context.Context, c client.Client, key client.ObjectKey, destroy bool) error {
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(GVK)
	if err := c.Get(ctx, key, ws); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("landing: get Workspace %s: %w", key, err)
	}
	policies := ManagementPolicies(ws)
	deleting := ws.GetDeletionTimestamp() != nil

	if destroy {
		if deleting {
			if !allowsDelete(policies) {
				return ErrKeptNotDestroyed
			}
			return fmt.Errorf("%w: %s is being destroyed", ErrReleasePending, key)
		}
		if !allowsDelete(policies) {
			return setPolicies(ctx, c, ws, []string{PolicyAll}, "now allow the destroy")
		}
		return deleteWorkspace(ctx, c, ws)
	}

	if deleting {
		return fmt.Errorf("%w: %s is being deleted", ErrReleasePending, key)
	}
	if !observeOnly(policies) {
		return setPolicies(ctx, c, ws, []string{PolicyObserve}, "are now observe only")
	}
	synced := condition(ws, "Synced")
	if synced.observedGeneration != ws.GetGeneration() || synced.status != string(metav1.ConditionTrue) {
		if synced.observedGeneration == ws.GetGeneration() && synced.status == string(metav1.ConditionFalse) {
			return fmt.Errorf("%w: the provider has not accepted observe only on %s: %s", ErrReleasePending, key, synced.message)
		}
		return fmt.Errorf("%w: the provider has not reconciled observe only on %s yet", ErrReleasePending, key)
	}
	return deleteWorkspace(ctx, c, ws)
}

// setPolicies sets the management policies of ws and returns ErrReleasePending
// saying the policies of ws then: the provider has the next step. A Workspace
// that went between the read and the patch is released, so its NotFound is
// nil; a Workspace that changed (Conflict) is pending for a fresh read.
func setPolicies(ctx context.Context, c client.Client, ws *unstructured.Unstructured, policies []string, then string) error {
	orig := ws.DeepCopy()
	values := make([]interface{}, 0, len(policies))
	for _, p := range policies {
		values = append(values, p)
	}
	if err := unstructured.SetNestedSlice(ws.Object, values, "spec", "managementPolicies"); err != nil {
		return fmt.Errorf("landing: the policies of %s: %w", ws.GetName(), err)
	}
	if err := c.Patch(ctx, ws, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		if apierrors.IsConflict(err) {
			return fmt.Errorf("%w: %s/%s changed before its policies were set: %w", ErrReleasePending, ws.GetNamespace(), ws.GetName(), err)
		}
		return fmt.Errorf("landing: set the policies of %s/%s to %v: %w", ws.GetNamespace(), ws.GetName(), policies, err)
	}
	return fmt.Errorf("%w: the policies of %s/%s %s", ErrReleasePending, ws.GetNamespace(), ws.GetName(), then)
}

func deleteWorkspace(ctx context.Context, c client.Client, ws *unstructured.Unstructured) error {
	rv := ws.GetResourceVersion()
	err := c.Delete(ctx, ws, client.Preconditions{ResourceVersion: &rv})
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case apierrors.IsConflict(err):
		return fmt.Errorf("%w: %s/%s changed before its deletion", ErrReleasePending, ws.GetNamespace(), ws.GetName())
	case err != nil:
		return fmt.Errorf("landing: delete Workspace %s/%s: %w", ws.GetNamespace(), ws.GetName(), err)
	}
	return fmt.Errorf("%w: %s/%s is deleted and waits for the provider", ErrReleasePending, ws.GetNamespace(), ws.GetName())
}
