package collector

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// fake is a collector whose kind and layer the test chooses.
type fake struct{ kind, layer string }

func (f fake) Kind() string                                            { return f.kind }
func (f fake) Layer() string                                           { return f.layer }
func (f fake) NeedsCredential() bool                                   { return false }
func (f fake) Verify(context.Context, Source, map[string]string) error { return nil }
func (f fake) Run(context.Context)                                     {}
func (f fake) ClassOf(string) string                                   { return "other" }

// emptyRegistry gives the test a registry of its own and puts the previous
// one back afterwards.
func emptyRegistry(t *testing.T) {
	t.Helper()
	mu.Lock()
	saved := registry
	registry = map[string]Collector{}
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		registry = saved
		mu.Unlock()
	})
}

// panicOf runs Register and returns what it panicked with, "" when it did not.
func panicOf(c Collector) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = r.(string)
		}
	}()
	Register(c)
	return ""
}

func TestRegisterRefusesABadCollector(t *testing.T) {
	cases := []struct {
		name string
		c    Collector
		want string // a part of the panic; "" = registered
	}{
		{"nil", nil, "Register(nil)"},
		{"empty kind", fake{"", LayerCloud}, `kind "" does not match`},
		{"one letter", fake{"a", LayerCloud}, `kind "a" does not match`},
		{"upper case", fake{"Acme-bill", LayerCloud}, `kind "Acme-bill" does not match`},
		{"underscore", fake{"acme_bill", LayerCloud}, `kind "acme_bill" does not match`},
		{"leading digit", fake{"1acme", LayerCloud}, `kind "1acme" does not match`},
		{"32 characters", fake{"a" + strings.Repeat("b", 31), LayerCloud}, "does not match"},
		{"empty layer", fake{"acme-bill", ""}, `kind "acme-bill" has layer ""`},
		{"other layer", fake{"acme-bill", "edge"}, `kind "acme-bill" has layer "edge"`},
		{"upper-case layer", fake{"acme-bill", "Cloud"}, `has layer "Cloud"`},
		{"two letters, cloud", fake{"ab", LayerCloud}, ""},
		{"31 characters, platform", fake{"a" + strings.Repeat("b", 30), LayerPlatform}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			emptyRegistry(t)
			got := panicOf(tc.c)
			switch {
			case tc.want == "" && got != "":
				t.Fatalf("Register panicked: %s", got)
			case tc.want != "" && !strings.Contains(got, tc.want):
				t.Fatalf("panic = %q, want it to contain %q", got, tc.want)
			}
			_, found := Get(kindOf(tc.c))
			if found != (tc.want == "") {
				t.Fatalf("after Register, Get found = %v; want %v", found, tc.want == "")
			}
		})
	}
}

func kindOf(c Collector) string {
	if c == nil {
		return ""
	}
	return c.Kind()
}

func TestRegisterRefusesASecondCollectorOfAKind(t *testing.T) {
	emptyRegistry(t)
	first := fake{"acme-bill", LayerCloud}
	Register(first)
	if got := panicOf(fake{"acme-bill", LayerPlatform}); !strings.Contains(got, `kind "acme-bill" registered twice`) {
		t.Fatalf("panic = %q, want the duplicate refused", got)
	}
	c, ok := Get("acme-bill")
	if !ok || c != Collector(first) {
		t.Fatalf("Get = %v %v; want the first collector kept", c, ok)
	}
}

func TestGetAndTheSortedKindLists(t *testing.T) {
	emptyRegistry(t)
	if k, ck := Kinds(), CloudKinds(); k == nil || ck == nil || len(k) != 0 || len(ck) != 0 {
		t.Fatalf("an empty registry: Kinds %#v CloudKinds %#v; want two empty, non-nil lists", k, ck)
	}
	for _, c := range []fake{
		{"zeta-cloud", LayerCloud},
		{"meter-k8s", LayerPlatform},
		{"acme-bill", LayerCloud},
		{"beta-org", LayerPlatform},
	} {
		Register(c)
	}
	if got, want := Kinds(), []string{"acme-bill", "beta-org", "meter-k8s", "zeta-cloud"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Kinds = %v, want %v", got, want)
	}
	if got, want := CloudKinds(), []string{"acme-bill", "zeta-cloud"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("CloudKinds = %v, want %v", got, want)
	}
	c, ok := Get("meter-k8s")
	if !ok || c.Layer() != LayerPlatform || c.Kind() != "meter-k8s" {
		t.Fatalf("Get(meter-k8s) = %v %v", c, ok)
	}
	if c, ok := Get("unserved"); ok || c != nil {
		t.Fatalf("Get(unserved) = %v %v; want nil, false", c, ok)
	}
}
