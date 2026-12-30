package inventory

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/source"
)

func TestRule7IdentityOf(t *testing.T) {
	machine := func(providerID, sourceName, externalID string) *v1alpha1.Machine {
		return &v1alpha1.Machine{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps"},
			Spec:       v1alpha1.MachineSpec{SourceRef: v1alpha1.SourceRef{Name: sourceName}, ExternalID: externalID},
			Status:     v1alpha1.MachineStatus{ProviderID: providerID, Fingerprint: &v1alpha1.Fingerprint{FirmwareUUID: "u-1", MachineID: "m"}},
		}
	}
	for _, c := range []struct {
		name string
		m    *v1alpha1.Machine
		want string
	}{
		{"rule7: the provider id comes first", machine(" hetzner:101 ", "cloud", "101"), "provider:hetzner:101"},
		{"rule7: otherwise the source and the external id", machine("", "declared", "uid-1"), "source:apps/declared/uid-1"},
		{"rule7: the fingerprint is no identity", machine("  ", "declared", ""), ""},
	} {
		if got := IdentityOf(c.m); got != c.want {
			t.Errorf("%s: IdentityOf = %q, want %q", c.name, got, c.want)
		}
	}
}

// vm is a Machine of the source declared; every one shares the firmware uuid
// u-1, which is no identity (rule 7).
func vm(name, class, phase, providerID, address string) *v1alpha1.Machine {
	return &v1alpha1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.MachineSpec{Class: class, SourceRef: v1alpha1.SourceRef{Name: "declared"}, ExternalID: "uid-" + name},
		Status:     v1alpha1.MachineStatus{Phase: phase, ProviderID: providerID, Fingerprint: &v1alpha1.Fingerprint{FirmwareUUID: "u-1"}, PrimaryAddress: address},
	}
}

func TestRules8And10Quarantine(t *testing.T) {
	const v, n, active, stale = v1alpha1.ClassVirtualMachine, v1alpha1.ClassNode, v1alpha1.PhaseActive, v1alpha1.PhaseStale
	for _, c := range []struct {
		name     string
		machines []*v1alpha1.Machine
		want     map[string]string // Machine name to reason
	}{
		{"rule 8: two declared machines with one provider id quarantine both",
			[]*v1alpha1.Machine{vm("a", v, active, "p-1", "10.0.0.1"), vm("b", v, active, "p-1", "10.0.0.2"), vm("c", v, active, "p-2", "10.0.0.3")},
			map[string]string{"a": v1alpha1.ReasonDuplicateIdentity, "b": v1alpha1.ReasonDuplicateIdentity}},
		{"rule 8: nodes of one image with their own provider ids are no duplicates",
			[]*v1alpha1.Machine{vm("a", n, active, "kind://a", ""), vm("b", n, active, "kind://b", "")},
			map[string]string{}},
		{"rule 8: a machine that is not Active counts for nothing",
			[]*v1alpha1.Machine{vm("a", v, active, "p-1", "10.0.0.1"), vm("b", v, stale, "p-1", "10.0.0.2")},
			map[string]string{}},
		{"rule 8: machines with no provider id are told apart by their external ids",
			[]*v1alpha1.Machine{vm("a", v, active, "", "10.0.0.1"), vm("b", v, active, "", "10.0.0.2")},
			map[string]string{}},
		{"rule 10: two machines with one primary address quarantine both",
			[]*v1alpha1.Machine{vm("a", v, active, "u-1", "10.0.0.1"), vm("b", v, active, "u-2", "10.0.0.1")},
			map[string]string{"a": v1alpha1.ReasonAddressConflict, "b": v1alpha1.ReasonAddressConflict}},
		{"rule 10: nodes that share an address are exempt",
			[]*v1alpha1.Machine{vm("a", n, active, "u-1", "10.0.0.1"), vm("b", n, active, "u-2", "10.0.0.1")},
			map[string]string{}},
		{"rule 10: a machine with no primary address conflicts with none",
			[]*v1alpha1.Machine{vm("a", v, active, "u-1", ""), vm("b", v, active, "u-2", "")},
			map[string]string{}},
		{"rules 8 and 10: a duplicate identity wins over an address conflict",
			[]*v1alpha1.Machine{vm("a", v, active, "u-1", "10.0.0.1"), vm("b", v, active, "u-1", "10.0.0.1"), vm("c", v, active, "u-3", "10.0.0.1")},
			map[string]string{"a": v1alpha1.ReasonDuplicateIdentity, "b": v1alpha1.ReasonDuplicateIdentity, "c": v1alpha1.ReasonAddressConflict}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := map[string]string{}
			for k, f := range Quarantine(c.machines) {
				got[k.Name] = f.Reason
				if f.Message == "" {
					t.Errorf("%s: a finding without a message", k)
				}
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("Quarantine = %v, want %v", got, c.want)
			}
		})
	}
	other := vm("c", v, active, "u-1", "")
	other.Namespace = "elsewhere"
	f := Quarantine([]*v1alpha1.Machine{vm("b", v, active, "u-1", ""), vm("a", v, active, "u-1", ""), other})[types.NamespacedName{Name: "a"}]
	if !strings.Contains(f.Message, "provider:u-1") || !strings.HasSuffix(f.Message, " a, b and 1 of another namespace") {
		t.Errorf("rule 8: the message names the identity and the Machines of the namespace that share it, and counts the others: %q", f.Message)
	}
}

func TestSetQuarantine(t *testing.T) {
	var st v1alpha1.MachineStatus
	f := &Finding{Reason: v1alpha1.ReasonDuplicateIdentity, Message: "shared"}
	if !SetQuarantine(&st, f, t0) {
		t.Fatal("setting a finding changed nothing")
	}
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionQuarantined)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonDuplicateIdentity || c.Message != "shared" || !c.LastTransitionTime.Time.Equal(t0) {
		t.Fatalf("condition %+v", c)
	}
	if SetQuarantine(&st, f, t0.Add(time.Hour)) {
		t.Error("the same finding again is a change")
	}
	if !SetQuarantine(&st, nil, t0) || len(st.Conditions) != 0 {
		t.Errorf("no finding must remove the condition: %+v", st.Conditions)
	}
	if SetQuarantine(&st, nil, t0) {
		t.Error("removing an absent condition is a change")
	}
}

func TestRule11QuarantinedNoRun(t *testing.T) {
	eligible := func(m *v1alpha1.Machine) bool {
		u, err := v1alpha1.MachineToUnstructured(m)
		if err != nil {
			t.Fatal(err)
		}
		return operations.Eligible(u, m)
	}
	for _, class := range []string{v1alpha1.ClassNode, v1alpha1.ClassVirtualMachine} {
		m := vm("a", class, v1alpha1.PhaseActive, "u-1", "10.0.0.1")
		SetQuarantine(&m.Status, &Finding{Reason: v1alpha1.ReasonAddressConflict, Message: "x"}, t0)
		if Targetable(m) || eligible(m) {
			t.Errorf("rule11: a quarantined machine of class %s is a target", class)
		}
		SetQuarantine(&m.Status, nil, t0)
		if !Targetable(m) {
			t.Errorf("rule11: a machine of class %s whose quarantine ended is not a target", class)
		}
		// The runs reader is the one that targets: it runs node mode only.
		if eligible(m) != (class == v1alpha1.ClassNode) {
			t.Errorf("rule11: the runs reader takes a machine of class %s whose quarantine ended: %v", class, eligible(m))
		}
	}
}

func owned(name, phase, providerID string, owner *v1alpha1.OwnerRef) *v1alpha1.Machine {
	return &v1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1alpha1.MachineStatus{Phase: phase, ProviderID: providerID, OwnerRef: owner}}
}

func TestRule2DeclaredOnce(t *testing.T) {
	byVM := &v1alpha1.OwnerRef{APIVersion: "compose.openova.io/v1alpha1", Kind: "VirtualMachine", Namespace: "acme", Name: "web"}
	byNode := &v1alpha1.OwnerRef{APIVersion: "v1", Kind: "Node", Name: "cp-1"}
	got := DeclaredProviderIDs([]*v1alpha1.Machine{
		owned("a", v1alpha1.PhaseActive, "huawei:1", byVM),
		owned("b", v1alpha1.PhaseStale, "huawei:2", byVM),
		owned("c", v1alpha1.PhaseActive, "huawei:3", byNode),
		owned("d", v1alpha1.PhaseActive, "", byVM),
		owned("e", v1alpha1.PhaseActive, "huawei:5", nil),
	})
	if !reflect.DeepEqual(got, map[string]bool{"huawei:1": true}) {
		t.Fatalf("rule2: DeclaredProviderIDs = %v, want only the Active machine a VirtualMachine owns", got)
	}
	for _, c := range []struct {
		name, sourceType, providerID string
		want                         bool
	}{
		{"rule 2: a sighting whose providerId equals a declared machine's creates no second object", v1alpha1.SourceTypeCloudAccount, "huawei:1", true},
		{"rule2: another provider id is its own machine", v1alpha1.SourceTypeCloudAccount, "huawei:9", false},
		{"rule2: a sighting without a provider id is its own machine", v1alpha1.SourceTypeCloudAccount, "", false},
		{"rule2: the declared source itself is never shadowed", v1alpha1.SourceTypeDeclared, "huawei:1", false},
		{"rule2: the nodes source is exempt", v1alpha1.SourceTypeNodes, "huawei:1", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := ShadowedByDeclared(c.sourceType, c.providerID, map[string]bool{"huawei:1": true}); got != c.want {
				t.Errorf("ShadowedByDeclared = %v, want %v", got, c.want)
			}
		})
	}
}

func TestRule13Ownership(t *testing.T) {
	sight := source.Sighting{ExternalID: "id-1", DisplayName: "web"}
	vmOwner := v1alpha1.OwnerRef{APIVersion: "compose.openova.io/v1alpha1", Kind: "VirtualMachine", Namespace: "acme", Name: "web"}
	for _, c := range []struct {
		name, sourceType string
		annotations      map[string]string
		ownership        string
		owner            *v1alpha1.OwnerRef
	}{
		{"rule13: a node is declared and owned by its Node", v1alpha1.SourceTypeNodes, nil, v1alpha1.OwnershipDeclared, &v1alpha1.OwnerRef{APIVersion: "v1", Kind: "Node", Name: "id-1"}},
		{"rule13: a declared machine is owned by its VirtualMachine", v1alpha1.SourceTypeDeclared, nil, v1alpha1.OwnershipDeclared, &vmOwner},
		{"rule13: a cloud machine is unmanaged", v1alpha1.SourceTypeCloudAccount, nil, v1alpha1.OwnershipUnmanaged, nil},
		{"rule13: a cloud machine a person adopted is adopted", v1alpha1.SourceTypeCloudAccount, map[string]string{v1alpha1.AnnotationAdopted: "true"}, v1alpha1.OwnershipAdopted, nil},
		{"rule13: only the value true adopts", v1alpha1.SourceTypeCloudAccount, map[string]string{v1alpha1.AnnotationAdopted: "yes"}, v1alpha1.OwnershipUnmanaged, nil},
		{"rule13: the annotation does not adopt a declared machine", v1alpha1.SourceTypeDeclared, map[string]string{v1alpha1.AnnotationAdopted: "true"}, v1alpha1.OwnershipDeclared, &vmOwner},
	} {
		ownership, owner := OwnershipOf(c.sourceType, sight, c.annotations, "acme")
		if ownership != c.ownership || !reflect.DeepEqual(owner, c.owner) {
			t.Errorf("%s: OwnershipOf = %s, %+v", c.name, ownership, owner)
		}
	}
}

func TestRule15Labels(t *testing.T) {
	m := &v1alpha1.Machine{
		Spec:   v1alpha1.MachineSpec{SourceRef: v1alpha1.SourceRef{Name: "cloud"}, Class: v1alpha1.ClassVirtualMachine},
		Status: v1alpha1.MachineStatus{Phase: v1alpha1.PhaseActive, Ownership: v1alpha1.OwnershipUnmanaged, DisplayName: "acme-web-1"},
	}
	rules := []v1alpha1.LabelRule{
		{Match: v1alpha1.LabelMatch{Class: v1alpha1.ClassVirtualMachine}, Labels: map[string]string{"team": "a", v1alpha1.LabelRing: "1"}},
		{Match: v1alpha1.LabelMatch{DisplayNamePrefix: "acme-web"}, Labels: map[string]string{"team": "web", v1alpha1.LabelExposure: "public", "machines.openova.io/other": "x"}},
		{Match: v1alpha1.LabelMatch{OSFamily: "unknown"}, Labels: map[string]string{v1alpha1.LabelPhase: "retired", "bad key": "x", "tier": "front"}},
		{Match: v1alpha1.LabelMatch{DisplayNamePrefix: "other-"}, Labels: map[string]string{"tier": "back"}},
		{Match: v1alpha1.LabelMatch{Class: v1alpha1.ClassNode}, Labels: map[string]string{"tier": "node"}},
	}
	tags := map[string]string{"env": "prod", "team": "tagged", v1alpha1.LabelClass: "host", "machines.openova.io/x": "y", "cost": strings.Repeat("x", 64)}
	want := map[string]string{
		"env": "prod", "team": "web", "tier": "front", v1alpha1.LabelRing: "1", v1alpha1.LabelExposure: "public",
		v1alpha1.LabelClass: "virtual-machine", v1alpha1.LabelOwnership: "unmanaged", v1alpha1.LabelOSFamily: "unknown",
		v1alpha1.LabelPhase: "active", v1alpha1.LabelSource: "cloud",
	}
	if got := LabelsOf(m, rules, tags); !reflect.DeepEqual(got, want) {
		t.Errorf("rule15: LabelsOf =\n%v\nwant\n%v", got, want)
	}
	if got := LabelsOf(m, nil, nil); len(got) != 5 {
		t.Errorf("rule15: without tags or rules a Machine has its five labels: %v", got)
	}
	ubuntu := &v1alpha1.Machine{Spec: v1alpha1.MachineSpec{Class: v1alpha1.ClassNode}, Status: v1alpha1.MachineStatus{OS: &v1alpha1.OS{Family: "ubuntu"}, DisplayName: "cp-1"}}
	for _, c := range []struct {
		name  string
		match v1alpha1.LabelMatch
		want  bool
	}{
		{"rule15: an empty match selects every machine", v1alpha1.LabelMatch{}, true},
		{"rule15: the class must be equal", v1alpha1.LabelMatch{Class: v1alpha1.ClassVirtualMachine}, false},
		{"rule15: the family must be equal", v1alpha1.LabelMatch{OSFamily: "ubuntu"}, true},
		{"rule15: another family does not match", v1alpha1.LabelMatch{OSFamily: "unknown"}, false},
		{"rule15: the display name must start with the prefix", v1alpha1.LabelMatch{DisplayNamePrefix: "cp-"}, true},
		{"rule15: every field must hold", v1alpha1.LabelMatch{Class: v1alpha1.ClassNode, DisplayNamePrefix: "w-"}, false},
	} {
		if got := Matches(v1alpha1.LabelRule{Match: c.match}, ubuntu); got != c.want {
			t.Errorf("%s: Matches = %v", c.name, got)
		}
	}
}

func TestRule16Refresh(t *testing.T) {
	for _, c := range []struct {
		name, previous, current string
		want                    bool
	}{
		{"rule16: a first time asks", "", "2026-12-01T09:00:00Z", true},
		{"rule16: a new time asks", "2026-12-01T09:00:00Z", "2026-12-01T10:00:00+04:00", true},
		{"rule16: the same time asks nothing", "2026-12-01T09:00:00Z", "2026-12-01T09:00:00Z", false},
		{"rule16: a value that is not a time asks nothing", "", "now", false},
		{"rule16: removing the annotation asks nothing", "2026-12-01T09:00:00Z", "", false},
	} {
		if got := RefreshRequested(c.previous, c.current); got != c.want {
			t.Errorf("%s: RefreshRequested = %v", c.name, got)
		}
	}
}

func TestIntervalOf(t *testing.T) {
	for _, c := range []struct {
		name, sourceType, interval string
		want                       time.Duration
		bad                        bool
	}{
		{"a cloud account is read every 6h by default", v1alpha1.SourceTypeCloudAccount, "", 6 * time.Hour, false},
		{"the nodes have no interval by default", v1alpha1.SourceTypeNodes, "", 0, false},
		{"the declared machines have no interval by default", v1alpha1.SourceTypeDeclared, "", 0, false},
		{"an interval given is taken", v1alpha1.SourceTypeCloudAccount, "30m", 30 * time.Minute, false},
		{"zero is refused", v1alpha1.SourceTypeCloudAccount, "0s", 0, true},
		{"a negative interval is refused", v1alpha1.SourceTypeNodes, "-1h", 0, true},
		{"a value that is not a duration is refused", v1alpha1.SourceTypeCloudAccount, "daily", 0, true},
	} {
		got, err := IntervalOf(v1alpha1.MachineSourceSpec{Type: c.sourceType, Interval: c.interval})
		if got != c.want || (err != nil) != c.bad {
			t.Errorf("%s: IntervalOf = %v, %v", c.name, got, err)
		}
	}
}
