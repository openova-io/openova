package source

import (
	"context"
	"fmt"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TypeDeclared is the type of the source that lists the VirtualMachines of its namespace.
const TypeDeclared = "declared"

// VirtualMachineKind and VirtualMachineListKind are the kinds of the machines a
// person declares: compose.openova.io/v1alpha1 VirtualMachine.
var (
	VirtualMachineKind     = schema.GroupVersionKind{Group: "compose.openova.io", Version: "v1alpha1", Kind: "VirtualMachine"}
	VirtualMachineListKind = schema.GroupVersionKind{Group: "compose.openova.io", Version: "v1alpha1", Kind: "VirtualMachineList"}
)

// Declared lists the VirtualMachines of one namespace. Every VirtualMachine is one
// machine of class virtual-machine; its externalId is the object's uid.
type Declared struct {
	Reader    client.Reader
	Namespace string
	Now       func() time.Time
}

// Type returns "declared".
func (d *Declared) Type() string { return TypeDeclared }

// Enumerate lists the VirtualMachines of the namespace. The one scope is
// "virtualmachines"; a failed list, or an object without a uid, is an error and
// nothing is returned, so the listing is complete whenever it is returned.
func (d *Declared) Enumerate(ctx context.Context) (Enumeration, error) {
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	if d.Namespace == "" {
		return Enumeration{}, fmt.Errorf("declared: no namespace")
	}
	started := now()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(VirtualMachineListKind)
	if err := d.Reader.List(ctx, list, client.InNamespace(d.Namespace)); err != nil {
		return Enumeration{}, fmt.Errorf("declared: list: %w", err)
	}
	sightings := make([]Sighting, 0, len(list.Items))
	for i := range list.Items {
		vm := &list.Items[i]
		if vm.GetUID() == "" {
			return Enumeration{}, fmt.Errorf("declared: VirtualMachine %s/%s has no uid", vm.GetNamespace(), vm.GetName())
		}
		sightings = append(sightings, VirtualMachineSighting(vm))
	}
	sort.Slice(sightings, func(i, j int) bool { return sightings[i].ExternalID < sightings[j].ExternalID })
	return Enumeration{
		StartedAt:  started,
		FinishedAt: now(),
		Complete:   true,
		Scopes:     []ScopeResult{{Name: "virtualmachines", Readable: true, Count: len(sightings)}},
		Sightings:  sightings,
	}, nil
}

// VirtualMachineSighting turns one VirtualMachine into a Sighting of class
// virtual-machine. The provider id, the private address and the power state come
// from the VirtualMachine's status, the flavor from its spec and the tags from
// its labels. A status the module has not written yet gives an empty provider
// id, no address and power state Unknown.
func VirtualMachineSighting(vm *unstructured.Unstructured) Sighting {
	providerID, _, _ := unstructured.NestedString(vm.Object, "status", "providerId")
	address, _, _ := unstructured.NestedString(vm.Object, "status", "privateAddress")
	power, _, _ := unstructured.NestedString(vm.Object, "status", "powerState")
	flavor, _, _ := unstructured.NestedString(vm.Object, "spec", "flavor")
	s := Sighting{
		ExternalID:  string(vm.GetUID()),
		DisplayName: vm.GetName(),
		Class:       ClassVirtualMachine,
		PowerState:  powerStateOf(power),
		ProviderID:  providerID,
		Flavor:      flavor,
	}
	if address != "" {
		s.Addresses = []Address{{Type: "Private", IP: address}}
	}
	if labels := vm.GetLabels(); len(labels) > 0 {
		s.Tags = make(map[string]string, len(labels))
		for k, v := range labels {
			s.Tags[k] = v
		}
	}
	return s
}

// powerStateOf maps a reported power state to Running, Stopped or Unknown.
func powerStateOf(state string) PowerState {
	switch PowerState(state) {
	case PowerRunning:
		return PowerRunning
	case PowerStopped:
		return PowerStopped
	}
	return PowerUnknown
}
