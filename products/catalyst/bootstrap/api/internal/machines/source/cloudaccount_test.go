package source

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The source reads the ConfigMap the post-hand-over step writes.
func TestFactsLocationIsTheLifecycles(t *testing.T) {
	if factsNamespace != lifecycle.InfrastructureFactsNamespace || factsName != lifecycle.InfrastructureFactsName || factsEntry != lifecycle.InfrastructureFactsKey {
		t.Fatalf("facts %s/%s[%s], lifecycle writes %s/%s[%s]", factsNamespace, factsName, factsEntry,
			lifecycle.InfrastructureFactsNamespace, lifecycle.InfrastructureFactsName, lifecycle.InfrastructureFactsKey)
	}
}

func factsMap() map[string]string {
	return map[string]string{"region_code": "fsn", "name_prefix": "sov1", "network_ids_json": `{"fsn":"net-a","nbg":"net-b"}`}
}

func factsReader(t *testing.T, facts map[string]string) client.Reader {
	t.Helper()
	b := fake.NewClientBuilder().WithScheme(newScheme(t))
	if facts != nil {
		raw, err := json.Marshal(facts)
		if err != nil {
			t.Fatal(err)
		}
		b = b.WithObjects(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: factsNamespace, Name: factsName},
			Data:       map[string]string{factsEntry: string(raw)},
		})
	}
	return b.Build()
}

func inputsDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

var wantScope = providers.InventoryScope{CloudRegion: "fsn1", NamePrefix: "sov1", NetworkIDs: []string{"net-a"}}

func TestCloudAccountScope(t *testing.T) {
	c := &CloudAccount{Reader: factsReader(t, factsMap()), Provider: "hetzner", CloudRegion: "fsn1"}
	got, err := c.Scope(context.Background())
	if err != nil || !reflect.DeepEqual(got, wantScope) {
		t.Fatalf("scope %+v, err %v", got, err)
	}
}

func TestCloudAccountScopeRefuses(t *testing.T) {
	with := func(k, v string) map[string]string {
		f := factsMap()
		if v == "" {
			delete(f, k)
		} else {
			f[k] = v
		}
		return f
	}
	failing := fake.NewClientBuilder().WithScheme(newScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("forbidden")
		},
	}).Build()
	empty := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: factsNamespace, Name: factsName},
	}).Build()
	notJSON := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: factsNamespace, Name: factsName},
		Data:       map[string]string{factsEntry: "region_code=fsn"},
	}).Build()
	cases := map[string]struct {
		reader client.Reader
		region string
	}{
		"read fails":                 {failing, "fsn1"},
		"no ConfigMap":               {factsReader(t, nil), "fsn1"},
		"no entry":                   {empty, "fsn1"},
		"entry not JSON":             {notJSON, "fsn1"},
		"no region_code":             {factsReader(t, with("region_code", "")), "fsn1"},
		"no network_ids_json":        {factsReader(t, with("network_ids_json", "")), "fsn1"},
		"network_ids_json not JSON":  {factsReader(t, with("network_ids_json", "net-a")), "fsn1"},
		"no network for region":      {factsReader(t, with("network_ids_json", `{"nbg":"net-b"}`)), "fsn1"},
		"no name prefix":             {factsReader(t, with("name_prefix", "")), "fsn1"},
		"prefix ends with separator": {factsReader(t, with("name_prefix", "sov1-")), "fsn1"},
		"no cloud region":            {factsReader(t, factsMap()), ""},
	}
	for name, tc := range cases {
		c := &CloudAccount{Reader: tc.reader, Provider: "hetzner", CloudRegion: tc.region}
		if got, err := c.Scope(context.Background()); err == nil || got.NetworkIDs != nil {
			t.Errorf("%s: scope %+v, err %v", name, got, err)
		}
	}
}

func TestReadInputs(t *testing.T) {
	dir := inputsDir(t, map[string]string{"access_key": " ak \n", "secret_key": "sk", "..data": "link"})
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := ReadInputs(dir)
	if err != nil || !reflect.DeepEqual(got.Raw, map[string]string{"access_key": "ak", "secret_key": "sk"}) {
		t.Fatalf("inputs %v, err %v", got.Raw, err)
	}
	for name, dir := range map[string]string{
		"only dot files": inputsDir(t, map[string]string{".hidden": "x"}),
		"no directory":   filepath.Join(t.TempDir(), "absent"),
	} {
		if got, err := ReadInputs(dir); err == nil || got.Raw != nil {
			t.Errorf("%s: inputs %v, err %v", name, got.Raw, err)
		}
	}
}

type fakeLister struct {
	result providers.InventoryResult
	err    error
	inputs providers.ProviderCreds
	scope  providers.InventoryScope
	calls  int
}

func (f *fakeLister) ListMachines(_ context.Context, in providers.ProviderCreds, scope providers.InventoryScope) (providers.InventoryResult, error) {
	f.calls++
	f.inputs, f.scope = in, scope
	return f.result, f.err
}

func machine(id, name, region, network string) providers.InventoryMachine {
	return providers.InventoryMachine{ID: id, Name: name, Region: region, Network: network, Status: providers.StatusRunning}
}

func TestCloudAccountEnumerate(t *testing.T) {
	ms := []providers.InventoryMachine{
		machine("9", "sov1-b", "fsn1", "net-a"),
		machine("1", "sov1-a", "fsn1", "net-a"),
		machine("2", "sov10-x", "fsn1", "net-a"), // another Sovereign's prefix
		machine("3", "sov1-c", "nbg1", "net-a"),  // another cloud region
		machine("4", "sov1-d", "fsn1", "net-b"),  // a network outside the scope
		machine("", "sov1-e", "fsn1", "net-a"),   // no id
	}
	l := &fakeLister{result: providers.InventoryComplete(wantScope, ms)}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c := &CloudAccount{Reader: factsReader(t, factsMap()), Provider: "hetzner", CloudRegion: "fsn1",
		Dir: inputsDir(t, map[string]string{"hcloud_token": "t"}), Lister: l, Now: func() time.Time { return at }}
	if c.Type() != TypeCloudAccount {
		t.Fatalf("type %q", c.Type())
	}
	e, err := c.Enumerate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(l.scope, wantScope) || l.inputs.Get("hcloud_token") != "t" {
		t.Fatalf("listed with scope %+v, inputs %v", l.scope, l.inputs.Raw)
	}
	var ids []string
	for _, s := range e.Sightings {
		ids = append(ids, s.ExternalID)
	}
	if !e.Complete || !reflect.DeepEqual(ids, []string{"1", "9"}) || !e.StartedAt.Equal(at) || !e.FinishedAt.Equal(at) {
		t.Fatalf("enumeration complete %v, sightings %v", e.Complete, ids)
	}
	if want := []ScopeResult{{Name: "net-a", Readable: true, Count: 5}}; !reflect.DeepEqual(e.Scopes, want) {
		t.Fatalf("scopes %+v", e.Scopes)
	}
}

// A network of the scope that was not read makes the enumeration incomplete, so
// nothing is marked stale from it.
func TestCloudAccountEnumerateIncomplete(t *testing.T) {
	for name, scopes := range map[string][]providers.InventoryScopeResult{
		"not readable": {{Name: "net-a", Error: "rate limited"}},
		"not answered": nil,
		"another one":  {{Name: "net-b", Readable: true}},
	} {
		l := &fakeLister{result: providers.InventoryResult{Machines: []providers.InventoryMachine{machine("1", "sov1-a", "fsn1", "net-a")}, Scopes: scopes}}
		c := &CloudAccount{Reader: factsReader(t, factsMap()), Provider: "hetzner", CloudRegion: "fsn1",
			Dir: inputsDir(t, map[string]string{"hcloud_token": "t"}), Lister: l}
		e, err := c.Enumerate(context.Background())
		if err != nil || e.Complete {
			t.Errorf("%s: complete %v, err %v", name, e.Complete, err)
		}
	}
}

func TestCloudAccountEnumerateRefuses(t *testing.T) {
	notKnown, notKnownErr := providers.InventoryNotKnown(wantScope, errors.New("timeout"))
	inputs := inputsDir(t, map[string]string{"hcloud_token": "t"})
	cases := map[string]*CloudAccount{
		"list fails":     {Reader: factsReader(t, factsMap()), Provider: "hetzner", CloudRegion: "fsn1", Dir: inputs, Lister: &fakeLister{result: notKnown, err: notKnownErr}},
		"no facts":       {Reader: factsReader(t, nil), Provider: "hetzner", CloudRegion: "fsn1", Dir: inputs, Lister: &fakeLister{}},
		"no inputs":      {Reader: factsReader(t, factsMap()), Provider: "hetzner", CloudRegion: "fsn1", Dir: t.TempDir(), Lister: &fakeLister{}},
		"unknown pack":   {Reader: factsReader(t, factsMap()), Provider: "nope", CloudRegion: "fsn1", Dir: inputs},
		"pack not lists": {Reader: factsReader(t, factsMap()), Provider: "hetzner", CloudRegion: "fsn1", Dir: inputs},
	}
	for name, c := range cases {
		e, err := c.Enumerate(context.Background())
		if err == nil || e.Complete || e.Sightings != nil {
			t.Errorf("%s: err %v, enumeration %+v", name, err, e)
		}
		if l, ok := c.Lister.(*fakeLister); ok && name != "list fails" && l.calls != 0 {
			t.Errorf("%s: listed before the scope and the inputs were read", name)
		}
	}
	if _, err := cases["list fails"].Enumerate(context.Background()); !errors.Is(err, providers.ErrInventoryNotKnown) {
		t.Errorf("a failed listing loses its cause: %v", err)
	}
}

type pushed struct {
	gone bool
	m    providers.InventoryMachine
}

type fakeWatcher struct{ changes []pushed }

func (f *fakeWatcher) WatchMachines(_ context.Context, _ providers.ProviderCreds, _ providers.InventoryScope, sink func(bool, providers.InventoryMachine)) error {
	for _, c := range f.changes {
		sink(c.gone, c.m)
	}
	return nil
}

func TestCloudAccountWatch(t *testing.T) {
	inputs := inputsDir(t, map[string]string{"hcloud_token": "t"})
	if err := (&CloudAccount{Reader: factsReader(t, factsMap()), Provider: "hetzner", CloudRegion: "fsn1", Dir: inputs}).Watch(context.Background(), func(Change) {}); !errors.Is(err, ErrNoWatcher) {
		t.Fatalf("a pack that does not push: %v", err)
	}
	if err := (&CloudAccount{Reader: factsReader(t, factsMap()), Provider: "nope", CloudRegion: "fsn1", Dir: inputs}).Watch(context.Background(), func(Change) {}); err == nil || errors.Is(err, ErrNoWatcher) {
		t.Fatalf("an unknown pack: %v", err)
	}
	w := &fakeWatcher{changes: []pushed{
		{false, machine("1", "sov1-a", "fsn1", "net-a")},
		{true, machine("2", "sov1-b", "fsn1", "net-a")},
		{false, machine("3", "other-c", "fsn1", "net-a")},
	}}
	var got []string
	c := &CloudAccount{Reader: factsReader(t, factsMap()), Provider: "hetzner", CloudRegion: "fsn1", Dir: inputs, Watcher: w}
	if err := c.Watch(context.Background(), func(ch Change) { got = append(got, string(ch.Type)+":"+ch.Sighting.ExternalID) }); err != nil {
		t.Fatal(err)
	}
	if want := []string{string(ChangeUpsert) + ":1", string(ChangeGone) + ":2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changes %v, want %v", got, want)
	}
	c.Reader = factsReader(t, nil)
	if err := c.Watch(context.Background(), func(Change) {}); err == nil {
		t.Fatal("a watch without facts started")
	}
}

func TestInScope(t *testing.T) {
	m := providers.InventoryMachine{
		ID: "42", Name: "sov1-db", Region: "fsn1", Network: "net-a", Status: providers.StatusStopped,
		Flavor: "cx22", VCPU: 2, MemoryMiB: 4096, PrivateIPs: []string{"10.0.0.5"}, PublicIPs: []string{"203.0.113.5"},
		MACs: []string{"aa:bb"}, InstanceUUID: "uuid-42", Tags: map[string]string{"team": "data"},
	}
	want := Sighting{
		ExternalID: "42", DisplayName: "sov1-db", Class: ClassVirtualMachine, PowerState: PowerStopped,
		ProviderID: "hetzner:42", Flavor: "cx22", VCPU: 2, MemoryMiB: 4096,
		Fingerprint: Fingerprint{InstanceUUID: "uuid-42"},
		Addresses:   []Address{{Type: "Private", IP: "10.0.0.5", Network: "net-a"}, {Type: "Public", IP: "203.0.113.5"}},
		Tags:        map[string]string{"team": "data"},
	}
	got, ok := InScope("hetzner", wantScope, m)
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("sighting\n got %+v\nwant %+v", got, want)
	}
	// What the cloud does not give is not read, even when a value is present.
	m.NotKnown = append([]string(nil), providers.InventoryFields...)
	got, ok = InScope("hetzner", wantScope, m)
	bare := Sighting{ExternalID: "42", DisplayName: "sov1-db", Class: ClassVirtualMachine, PowerState: PowerUnknown, ProviderID: "hetzner:42"}
	if !ok || !reflect.DeepEqual(got, bare) {
		t.Fatalf("not-known fields read: %+v", got)
	}
	m.NotKnown, m.Status = nil, providers.StatusOther
	if got, _ := InScope("hetzner", wantScope, m); got.PowerState != PowerUnknown {
		t.Fatalf("status other gives %q", got.PowerState)
	}
	for _, name := range []string{"sov1", "sov1-x"} {
		if _, ok := InScope("hetzner", wantScope, machine("1", name, "fsn1", "net-a")); !ok {
			t.Errorf("%s is the Sovereign's", name)
		}
	}
	for _, out := range []providers.InventoryMachine{
		machine("1", "sov10", "fsn1", "net-a"), machine("1", "x-sov1", "fsn1", "net-a"),
		machine("1", "sov1-a", "FSN1", "net-a"), machine("1", "sov1-a", "fsn1", ""), machine("", "sov1-a", "fsn1", "net-a"),
	} {
		if s, ok := InScope("hetzner", wantScope, out); ok || s.ExternalID != "" {
			t.Errorf("%+v is outside the scope", out)
		}
	}
}
