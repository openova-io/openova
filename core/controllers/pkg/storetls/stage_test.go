package storetls

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// planeIsolationValues is platform/plane-isolation/chart/values.yaml, whose
// ingress to the store admits the labelled namespaces on
// portsByListenerStage[stage].
const planeIsolationValues = "../../../../platform/plane-isolation/chart/values.yaml"

// portsByListenerStage finds the map portsByListenerStage anywhere in v.
func portsByListenerStage(v any) (map[string]any, bool) {
	switch n := v.(type) {
	case map[string]any:
		if p, ok := n["portsByListenerStage"].(map[string]any); ok {
			return p, true
		}
		for _, c := range n {
			if p, ok := portsByListenerStage(c); ok {
				return p, true
			}
		}
	case []any:
		for _, c := range n {
			if p, ok := portsByListenerStage(c); ok {
				return p, true
			}
		}
	}
	return nil, false
}

// TestServedPortsIsThePlaneIsolationTable: the egress an Organization's
// namespace gets to the store and the ingress the store admits it on are one
// table, so the two cannot drift: each stage's ports equal the chart's.
func TestServedPortsIsThePlaneIsolationTable(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(planeIsolationValues)
	if err != nil {
		t.Fatal(err)
	}
	var values any
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	table, ok := portsByListenerStage(values)
	if !ok {
		t.Fatalf("%s holds no portsByListenerStage", planeIsolationValues)
	}
	stages := []string{StageBothClientsPlain, StageBothClientsTLS, StageTLS}
	if len(table) != len(stages) {
		t.Fatalf("the chart's table has %d stages, want %d: %v", len(table), len(stages), table)
	}
	for _, stage := range stages {
		got, err := ServedPorts(stage)
		if err != nil {
			t.Fatalf("ServedPorts(%s): %v", stage, err)
		}
		var want []int
		list, _ := table[stage].([]any)
		for _, p := range list {
			f, _ := p.(float64)
			want = append(want, int(f))
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("stage %s: ServedPorts = %v, the chart admits %v", stage, got, want)
		}
	}
	if got, err := ServedPorts(""); err == nil {
		t.Errorf(`ServedPorts("") = %v, want an error: an empty stage has no default`, got)
	}
	if _, err := ServedPorts("plain"); err == nil {
		t.Error("ServedPorts accepted an unknown stage")
	}
}

const (
	plainAddr = "http://openbao.openbao.svc.cluster.local:8200"
	tlsAddr   = "https://openbao.openbao.svc.cluster.local:8202"
)

// TestNeitherStageNorAddressIsRefused: a controller given neither value
// takes no default; the refusal names both missing values.
func TestNeitherStageNorAddressIsRefused(t *testing.T) {
	t.Parallel()
	stage, err := StageOf("", "")
	if !errors.Is(err, ErrNoListener) {
		t.Fatalf(`StageOf("", "") = %q, %v; want ErrNoListener`, stage, err)
	}
	for _, name := range []string{"OPENBAO_LISTENER_STAGE", "OPENBAO_ADDR"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the refusal %q does not name %s", err, name)
		}
	}
	if s, a, err := Listener("", ""); !errors.Is(err, ErrNoListener) {
		t.Errorf(`Listener("", "") = %q, %q, %v; want ErrNoListener`, s, a, err)
	}
}

// TestStageAloneGivesItsAddress: a stage without an address is kept and
// dials the address of the chart helper openova.openbao.address.
func TestStageAloneGivesItsAddress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ stage, addr string }{
		{StageBothClientsPlain, plainAddr},
		{StageBothClientsTLS, tlsAddr},
		{StageTLS, tlsAddr},
	} {
		stage, addr, err := Listener(c.stage, "")
		if err != nil || stage != c.stage || addr != c.addr {
			t.Errorf("Listener(%s, \"\") = %q, %q, %v; want %q, %q", c.stage, stage, addr, err, c.stage, c.addr)
		}
	}
	if s, a, err := Listener("plain", ""); err == nil {
		t.Errorf(`Listener("plain", "") = %q, %q; want an error`, s, a)
	}
}

// TestAddressAloneGivesItsStage: an address without a stage, the chart of
// a platform pinned before the stage, is kept and gives the stage.
func TestAddressAloneGivesItsStage(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ addr, stage string }{
		{plainAddr, StageBothClientsPlain},
		{tlsAddr, StageTLS},
	} {
		stage, addr, err := Listener("", c.addr)
		if err != nil || stage != c.stage || addr != c.addr {
			t.Errorf("Listener(\"\", %s) = %q, %q, %v; want %q, %q", c.addr, stage, addr, err, c.stage, c.addr)
		}
	}
}

// TestStageOf: the stage agrees with the address derived from it, and an
// empty stage is read from the address.
func TestStageOf(t *testing.T) {
	t.Parallel()
	const plain = plainAddr
	const tls = tlsAddr
	for _, c := range []struct {
		stage, addr, want string
	}{
		{"", plain, StageBothClientsPlain},
		{"", tls, StageTLS},
		{StageBothClientsPlain, plain, StageBothClientsPlain},
		{StageBothClientsTLS, tls, StageBothClientsTLS},
		{StageTLS, tls, StageTLS},
		{StageTLS, "", StageTLS},
	} {
		got, err := StageOf(c.stage, c.addr)
		if err != nil || got != c.want {
			t.Errorf("StageOf(%q, %s) = %q, %v; want %q", c.stage, c.addr, got, err, c.want)
		}
	}
	for _, c := range []struct{ stage, addr string }{
		{StageBothClientsPlain, tls},
		{StageBothClientsTLS, plain},
		{StageTLS, plain},
		{"plain", plain},
		{StageTLS, "://"},
	} {
		if got, err := StageOf(c.stage, c.addr); err == nil {
			t.Errorf("StageOf(%q, %s) = %q, want an error", c.stage, c.addr, got)
		}
	}
}
