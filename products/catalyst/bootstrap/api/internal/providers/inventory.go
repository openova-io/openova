// inventory.go — the optional capability InventoryLister: the machines that a
// cloud account holds of one Sovereign, read with read requests only.
//
// Four rules bind every adapter that implements it; the conformance test
// (conformance/conformance_test.go) holds each adapter to them:
//
//  1. Read only. ListMachines sends GET or HEAD requests, and nothing else,
//     each through the transport of InventoryTransport.
//  2. Not known is not empty. A request that fails (an error of the cloud, a
//     rate limit, a timeout) or an answer that cannot be read makes the whole
//     inventory not known: ListMachines returns ErrInventoryNotKnown with the
//     reason, no machine, and a scope result per network that is not
//     Readable. It follows the pages of a list to the end.
//  3. This Sovereign's machines only. The scope names the contract's name
//     prefix (the fact name_prefix); a machine is listed only when its name is
//     the prefix, or the prefix and a dash, so prefix "sov1" never lists
//     "sov10". A scope without a cloud region, a prefix or a network is
//     refused before any request. Every machine carries the cloud region it
//     was read from and the network of its scope.
//  4. What the cloud does not give is not known. Such a field is named in
//     InventoryMachine.NotKnown and holds no value; it is never a zero
//     reading of the cloud or a guessed default.
package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// InventoryLister is an optional capability: the machines of one Sovereign
// that the credential can see in the networks of one scope. A caller reaches
// it with As[InventoryLister](name).
type InventoryLister interface {
	ListMachines(ctx context.Context, creds ProviderCreds, scope InventoryScope) (InventoryResult, error)
}

// InventoryWatcher is optional: an adapter whose cloud pushes the changes of
// its machines implements it, so a caller need not wait for its interval.
// WatchMachines blocks until ctx ends; a returned error makes the caller fall
// back to ListMachines on its interval. No adapter implements it yet.
type InventoryWatcher interface {
	WatchMachines(ctx context.Context, creds ProviderCreds, scope InventoryScope, sink func(gone bool, m InventoryMachine)) error
}

// InventoryScope is what one ListMachines call reads.
type InventoryScope struct {
	CloudRegion string   `json:"cloudRegion"` // the cloud's region identifier
	NamePrefix  string   `json:"namePrefix"`  // the contract's name prefix of the Sovereign (fact name_prefix)
	NetworkIDs  []string `json:"networkIds"`  // the networks of the Sovereign in that region (fact network_ids_json)
}

// ErrScopeRequired is the refusal of an incomplete scope, before any request.
var ErrScopeRequired = errors.New("providers: the inventory scope needs a cloud region, a name prefix and at least one network")

// ErrInventoryNotKnown is the error of a listing that could not be read to
// its end. Its text names the reason.
var ErrInventoryNotKnown = errors.New("providers: the inventory is not known")

// Check refuses, with ErrScopeRequired, a scope whose cloud region or name
// prefix is empty or blank, whose prefix has blanks around it or ends with
// the separator "-", or whose networks are none, hold an empty one or name
// one twice.
func (s InventoryScope) Check() error {
	switch {
	case strings.TrimSpace(s.CloudRegion) == "":
		return fmt.Errorf("%w: no cloud region", ErrScopeRequired)
	case strings.TrimSpace(s.NamePrefix) == "":
		return fmt.Errorf("%w: no name prefix; the whole account is never listed", ErrScopeRequired)
	case strings.TrimSpace(s.NamePrefix) != s.NamePrefix || strings.HasSuffix(s.NamePrefix, "-"):
		return fmt.Errorf("%w: the name prefix %q has blanks around it or ends with the separator", ErrScopeRequired, s.NamePrefix)
	case len(s.NetworkIDs) == 0:
		return fmt.Errorf("%w: no network", ErrScopeRequired)
	}
	seen := map[string]bool{}
	for _, n := range s.NetworkIDs {
		if strings.TrimSpace(n) == "" || seen[n] {
			return fmt.Errorf("%w: the networks %q hold an empty one or name one twice", ErrScopeRequired, s.NetworkIDs)
		}
		seen[n] = true
	}
	return nil
}

// Owns is true when name belongs to the Sovereign of the scope: the name is
// the prefix, or the prefix and the separator "-" and more. The match ends
// at the separator, so prefix "sov1" does not own "sov10".
func (s InventoryScope) Owns(name string) bool {
	return s.NamePrefix != "" && (name == s.NamePrefix || strings.HasPrefix(name, s.NamePrefix+"-"))
}

// Machine states of InventoryMachine.Status.
const (
	StatusRunning = "running"
	StatusStopped = "stopped"
	StatusOther   = "other"
)

// The fields of InventoryMachine that a cloud may not give, by the name
// InventoryMachine.NotKnown lists them under (their JSON name). ID, Name,
// Region and Network are always known.
const (
	FieldStatus       = "status"
	FieldFlavor       = "flavor"
	FieldVCPU         = "vcpu"
	FieldMemoryMiB    = "memoryMiB"
	FieldImageID      = "imageID"
	FieldPrivateIPs   = "privateIPs"
	FieldPublicIPs    = "publicIPs"
	FieldMACs         = "macs"
	FieldInstanceUUID = "instanceUUID"
	FieldTags         = "tags"
)

// InventoryFields are the fields NotKnown may name, in the order of the type.
var InventoryFields = []string{FieldStatus, FieldFlavor, FieldVCPU, FieldMemoryMiB, FieldImageID,
	FieldPrivateIPs, FieldPublicIPs, FieldMACs, FieldInstanceUUID, FieldTags}

// InventoryMachine is one machine of the Sovereign as the cloud gives it. A
// field named in NotKnown holds no value (the empty string, 0 or nil) and is
// not to be read; a field not named there is what the cloud answered, so an
// empty PublicIPs that is not named means the machine has no public address.
type InventoryMachine struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Region       string            `json:"region"`  // the cloud region it was read from (InventoryScope.CloudRegion)
	Network      string            `json:"network"` // the network of the scope it was read under
	Status       string            `json:"status"`  // StatusRunning, StatusStopped or StatusOther
	Flavor       string            `json:"flavor"`
	VCPU         int               `json:"vcpu"`
	MemoryMiB    int               `json:"memoryMiB"`
	ImageID      string            `json:"imageID"`
	PrivateIPs   []string          `json:"privateIPs"`
	PublicIPs    []string          `json:"publicIPs"`
	MACs         []string          `json:"macs"`
	InstanceUUID string            `json:"instanceUUID"`
	Tags         map[string]string `json:"tags"`
	NotKnown     []string          `json:"notKnown"` // sorted; names of InventoryFields
}

// Known is false when field is named in NotKnown.
func (m InventoryMachine) Known(field string) bool {
	for _, f := range m.NotKnown {
		if f == field {
			return false
		}
	}
	return true
}

// InventoryResult is the answer of ListMachines.
type InventoryResult struct {
	Machines []InventoryMachine     `json:"machines"`
	Scopes   []InventoryScopeResult `json:"scopes"` // one per network of the scope, in its order
}

// InventoryScopeResult is the reading of one network of the scope.
type InventoryScopeResult struct {
	Name     string `json:"name"` // the network
	Readable bool   `json:"readable"`
	Error    string `json:"error"` // the reason when not Readable
	Count    int    `json:"count"` // the machines listed in the network
}

// InventoryComplete is the result of a listing read to its end: the machines
// sorted by name and then id, each network of the scope Readable with the
// count of its machines.
func InventoryComplete(scope InventoryScope, machines []InventoryMachine) InventoryResult {
	sort.Slice(machines, func(i, j int) bool {
		if machines[i].Name != machines[j].Name {
			return machines[i].Name < machines[j].Name
		}
		return machines[i].ID < machines[j].ID
	})
	count := map[string]int{}
	for _, m := range machines {
		count[m.Network]++
	}
	out := InventoryResult{Machines: machines, Scopes: make([]InventoryScopeResult, 0, len(scope.NetworkIDs))}
	for _, n := range scope.NetworkIDs {
		out.Scopes = append(out.Scopes, InventoryScopeResult{Name: n, Readable: true, Count: count[n]})
	}
	return out
}

// InventoryNotKnown is the answer of a listing that could not be read to its
// end: no machine, every network of the scope not Readable with the reason,
// and an error that wraps ErrInventoryNotKnown and names the reason.
func InventoryNotKnown(scope InventoryScope, reason error) (InventoryResult, error) {
	out := InventoryResult{Scopes: make([]InventoryScopeResult, 0, len(scope.NetworkIDs))}
	for _, n := range scope.NetworkIDs {
		out.Scopes = append(out.Scopes, InventoryScopeResult{Name: n, Error: reason.Error()})
	}
	return out, fmt.Errorf("%w: %w", ErrInventoryNotKnown, reason)
}

type inventoryTransportKey struct{}

// WithInventoryTransport returns ctx carrying wrap. The conformance test
// uses it to put its recording transport under every request of
// ListMachines.
func WithInventoryTransport(ctx context.Context, wrap func(http.RoundTripper) http.RoundTripper) context.Context {
	return context.WithValue(ctx, inventoryTransportKey{}, wrap)
}

// InventoryTransport is the transport an adapter sends every request of
// ListMachines through: base, wrapped by the wrap ctx carries, if any. base
// nil is the default transport.
func InventoryTransport(ctx context.Context, base http.RoundTripper) http.RoundTripper {
	if wrap, ok := ctx.Value(inventoryTransportKey{}).(func(http.RoundTripper) http.RoundTripper); ok && wrap != nil {
		return wrap(base)
	}
	return base
}
