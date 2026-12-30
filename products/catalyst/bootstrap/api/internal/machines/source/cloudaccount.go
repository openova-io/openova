package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	// The provider packs register themselves; a cloud-account source reaches
	// the pack of its spec.provider through the registry.
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
)

// TypeCloudAccount is the type of the source that lists the machines the cloud
// account of a provider pack sees in the networks of this Sovereign.
const TypeCloudAccount = "cloud-account"

// CloudDir is where the inventory controller finds the files of the CSI volume
// of the SecretProviderClass cloud-credential: one file per input of the pack,
// named as the pack names the input.
const CloudDir = "/var/run/secrets/openova/cloud"

// The ConfigMap of the facts and its one entry: a JSON object of strings that
// holds region_code, name_prefix and network_ids_json.
const (
	factsNamespace = "catalyst-infra"
	factsName      = "infrastructure-facts"
	factsEntry     = "facts.auto.tfvars.json"
)

// ErrNoWatcher: the provider pack does not push the changes of its machines, so
// the source is read again on its interval.
var ErrNoWatcher = errors.New("cloud-account: the provider pack does not push the changes of its machines")

// CloudAccount lists, through the provider pack Provider, the machines of the
// cloud region CloudRegion in the networks the facts give for this Sovereign's
// region, whose names carry the Sovereign's name prefix. Lister and Watcher
// replace the pack's own capabilities when set (tests).
type CloudAccount struct {
	Reader      client.Reader
	Provider    string
	CloudRegion string
	Dir         string
	Lister      providers.InventoryLister
	Watcher     providers.InventoryWatcher
	Now         func() time.Time
}

// Type returns "cloud-account".
func (c *CloudAccount) Type() string { return TypeCloudAccount }

// Enumerate reads the scope from the facts and the pack's inputs from Dir, and
// lists the machines. A missing fact, a missing input, a pack that cannot list
// or a failed listing is an error and nothing is returned. The enumeration is
// complete only when every network of the scope was read. A machine outside the
// scope's networks, region or name prefix is dropped.
func (c *CloudAccount) Enumerate(ctx context.Context) (Enumeration, error) {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	started := now()
	scope, err := c.Scope(ctx)
	if err != nil {
		return Enumeration{}, err
	}
	inputs, err := ReadInputs(c.dir())
	if err != nil {
		return Enumeration{}, err
	}
	lister := c.Lister
	if lister == nil {
		l, ok, err := providers.As[providers.InventoryLister](c.Provider)
		if err != nil {
			return Enumeration{}, fmt.Errorf("cloud-account: %w", err)
		}
		if !ok {
			return Enumeration{}, fmt.Errorf("cloud-account: the provider pack %q cannot list its machines", c.Provider)
		}
		lister = l
	}
	res, err := lister.ListMachines(ctx, inputs, scope)
	if err != nil {
		return Enumeration{}, fmt.Errorf("cloud-account: list: %w", err)
	}
	e := Enumeration{StartedAt: started, Complete: true}
	readable := map[string]bool{}
	for _, s := range res.Scopes {
		e.Scopes = append(e.Scopes, ScopeResult{Name: s.Name, Readable: s.Readable, Error: s.Error, Count: s.Count})
		readable[s.Name] = readable[s.Name] || s.Readable
	}
	for _, n := range scope.NetworkIDs {
		if !readable[n] {
			e.Complete = false
		}
	}
	for _, m := range res.Machines {
		if s, ok := InScope(c.Provider, scope, m); ok {
			e.Sightings = append(e.Sightings, s)
		}
	}
	sort.Slice(e.Sightings, func(i, j int) bool { return e.Sightings[i].ExternalID < e.Sightings[j].ExternalID })
	e.FinishedAt = now()
	return e, nil
}

// Watch blocks while the pack pushes the changes of the machines in the scope,
// and passes each change in the scope to sink. It returns ErrNoWatcher when the
// pack has no such capability, and an error when the scope or the inputs
// cannot be read.
func (c *CloudAccount) Watch(ctx context.Context, sink func(Change)) error {
	w := c.Watcher
	if w == nil {
		pw, ok, err := providers.As[providers.InventoryWatcher](c.Provider)
		if err != nil {
			return fmt.Errorf("cloud-account: %w", err)
		}
		if !ok {
			return ErrNoWatcher
		}
		w = pw
	}
	scope, err := c.Scope(ctx)
	if err != nil {
		return err
	}
	inputs, err := ReadInputs(c.dir())
	if err != nil {
		return err
	}
	return w.WatchMachines(ctx, inputs, scope, func(gone bool, m providers.InventoryMachine) {
		s, ok := InScope(c.Provider, scope, m)
		if !ok {
			return
		}
		if gone {
			sink(Change{Type: ChangeGone, Sighting: s})
			return
		}
		sink(Change{Type: ChangeUpsert, Sighting: s})
	})
}

// Pushes reports whether the pack pushes the changes of its machines, so that
// Watch has something to wait for.
func (c *CloudAccount) Pushes() bool {
	if c.Watcher != nil {
		return true
	}
	_, ok, err := providers.As[providers.InventoryWatcher](c.Provider)
	return err == nil && ok
}

func (c *CloudAccount) dir() string {
	if c.Dir != "" {
		return c.Dir
	}
	return CloudDir
}

// Scope reads the ConfigMap of the facts: the network of the region region_code
// and the name prefix name_prefix, in the cloud region CloudRegion. A failed
// read, or a fact that is absent or empty, is an error: the whole account is
// never listed.
func (c *CloudAccount) Scope(ctx context.Context) (providers.InventoryScope, error) {
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	if err := c.Reader.Get(ctx, types.NamespacedName{Namespace: factsNamespace, Name: factsName}, cm); err != nil {
		return providers.InventoryScope{}, fmt.Errorf("cloud-account: read ConfigMap %s/%s: %w", factsNamespace, factsName, err)
	}
	raw, _, err := unstructured.NestedString(cm.Object, "data", factsEntry)
	if err != nil || raw == "" {
		return providers.InventoryScope{}, fmt.Errorf("cloud-account: ConfigMap %s/%s has no entry %s", factsNamespace, factsName, factsEntry)
	}
	var facts map[string]string
	if err := json.Unmarshal([]byte(raw), &facts); err != nil {
		return providers.InventoryScope{}, fmt.Errorf("cloud-account: the facts are not a JSON object of strings: %w", err)
	}
	region := facts["region_code"]
	if region == "" {
		return providers.InventoryScope{}, fmt.Errorf("cloud-account: the facts have no region_code")
	}
	var networks map[string]string
	if err := json.Unmarshal([]byte(facts["network_ids_json"]), &networks); err != nil {
		return providers.InventoryScope{}, fmt.Errorf("cloud-account: fact network_ids_json is not a JSON object of strings: %w", err)
	}
	network := networks[region]
	if network == "" {
		return providers.InventoryScope{}, fmt.Errorf("cloud-account: fact network_ids_json has no network for region %s", region)
	}
	scope := providers.InventoryScope{CloudRegion: c.CloudRegion, NamePrefix: facts["name_prefix"], NetworkIDs: []string{network}}
	if err := scope.Check(); err != nil {
		return providers.InventoryScope{}, fmt.Errorf("cloud-account: %w", err)
	}
	return scope, nil
}

// ReadInputs reads every file of dir into the pack's inputs, by file name, with
// blanks around the value cut. Names that start with "." (the volume's own
// links) and directories are skipped. No file is an error.
func ReadInputs(dir string) (providers.ProviderCreds, error) {
	fsys := os.DirFS(dir)
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return providers.ProviderCreds{}, fmt.Errorf("cloud-account: read %s: %w", dir, err)
	}
	raw := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		info, err := fs.Stat(fsys, name)
		if err != nil {
			return providers.ProviderCreds{}, fmt.Errorf("cloud-account: read %s/%s: %w", dir, name, err)
		}
		if info.IsDir() {
			continue
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return providers.ProviderCreds{}, fmt.Errorf("cloud-account: read %s/%s: %w", dir, name, err)
		}
		raw[name] = strings.TrimSpace(string(b))
	}
	if len(raw) == 0 {
		return providers.ProviderCreds{}, fmt.Errorf("cloud-account: %s holds no file", dir)
	}
	return providers.ProviderCreds{Raw: raw}, nil
}

// InScope turns a machine of the pack into a Sighting of class virtual-machine,
// and is false when the machine is outside the scope: no id, another cloud
// region, a network not of the scope, or a name the scope does not own.
func InScope(provider string, scope providers.InventoryScope, m providers.InventoryMachine) (Sighting, bool) {
	inNetwork := false
	for _, n := range scope.NetworkIDs {
		inNetwork = inNetwork || n == m.Network
	}
	if m.ID == "" || m.Region != scope.CloudRegion || !inNetwork || !scope.Owns(m.Name) {
		return Sighting{}, false
	}
	s := Sighting{
		ExternalID:  m.ID,
		DisplayName: m.Name,
		Class:       ClassVirtualMachine,
		PowerState:  PowerUnknown,
		ProviderID:  provider + ":" + m.ID,
	}
	if m.Known(providers.FieldStatus) {
		switch m.Status {
		case providers.StatusRunning:
			s.PowerState = PowerRunning
		case providers.StatusStopped:
			s.PowerState = PowerStopped
		}
	}
	if m.Known(providers.FieldInstanceUUID) {
		s.Fingerprint.InstanceUUID = m.InstanceUUID
	}
	if m.Known(providers.FieldFlavor) {
		s.Flavor = m.Flavor
	}
	if m.Known(providers.FieldVCPU) {
		s.VCPU = m.VCPU
	}
	if m.Known(providers.FieldMemoryMiB) {
		s.MemoryMiB = m.MemoryMiB
	}
	if m.Known(providers.FieldPrivateIPs) {
		for _, ip := range m.PrivateIPs {
			s.Addresses = append(s.Addresses, Address{Type: "Private", IP: ip, Network: m.Network})
		}
	}
	if m.Known(providers.FieldPublicIPs) {
		for _, ip := range m.PublicIPs {
			s.Addresses = append(s.Addresses, Address{Type: "Public", IP: ip})
		}
	}
	if m.Known(providers.FieldTags) && len(m.Tags) > 0 {
		s.Tags = make(map[string]string, len(m.Tags))
		for k, v := range m.Tags {
			s.Tags[k] = v
		}
	}
	return s, true
}
