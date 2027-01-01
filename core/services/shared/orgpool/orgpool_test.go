package orgpool

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestFromEnv(t *testing.T) {
	cases := []struct {
		name, parent, domains string
		want                  Pool
	}{
		{"nothing set", "", "", Pool{}},
		{"only the first domain", "shops.example", "", Pool{"shops.example"}},
		{"only the list", "", "shops.example,trade.example", Pool{"shops.example", "trade.example"}},
		{"the first domain leads the list", "trade.example", "shops.example,trade.example", Pool{"trade.example", "shops.example"}},
		{"written untidily", " .Shops.Example ", " shops.example, ,.TRADE.example,", Pool{"shops.example", "trade.example"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvParentDomain, tc.parent)
			t.Setenv(EnvPoolDomains, tc.domains)
			if got := FromEnv(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("pool = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolve_AServedChoiceIsKept(t *testing.T) {
	pool := New("shops.example", "trade.example")
	for _, chosen := range []string{"trade.example", ".trade.example", " Trade.Example "} {
		got, err := pool.Resolve(chosen)
		if err != nil || got != "trade.example" {
			t.Errorf("Resolve(%q) = %q, %v; want trade.example", chosen, got, err)
		}
	}
}

func TestResolve_NoChoiceGetsTheFirstDomain(t *testing.T) {
	if got, err := New("shops.example", "trade.example").Resolve(""); err != nil || got != "shops.example" {
		t.Errorf("Resolve(\"\") = %q, %v; want shops.example", got, err)
	}
}

// An address without a domain is none: an empty pool refuses also the order that
// chose nothing, with a sentence that names no domain.
func TestResolve_AnEmptyPoolRefusesAlsoNoChoice(t *testing.T) {
	for _, chosen := range []string{"", " ", "."} {
		got, err := New("").Resolve(chosen)
		if got != "" || !errors.Is(err, ErrNotServed) {
			t.Fatalf("Resolve(%q) = %q, %v; want ErrNotServed", chosen, got, err)
		}
		if want := "An address cannot be made here: this installation offers no domains."; err.Error() != want {
			t.Errorf("Resolve(%q): reason %q, want %q", chosen, err, want)
		}
	}
}

func TestResolve_AChoiceOutsideThePoolIsRefusedNotReplaced(t *testing.T) {
	got, err := New("shops.example", "trade.example").Resolve("elsewhere.example")
	if got != "" || !errors.Is(err, ErrNotServed) {
		t.Fatalf("Resolve = %q, %v; want no domain and ErrNotServed", got, err)
	}
	for _, part := range []string{"elsewhere.example", "shops.example", "trade.example"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the reason %q does not name %s", err, part)
		}
	}
	if got, err := New("").Resolve("shops.example"); got != "" || !errors.Is(err, ErrNotServed) {
		t.Errorf("an empty pool resolved %q, %v; want ErrNotServed", got, err)
	}
}

func TestServes_ASubdomainOfAPoolDomainIsNotThePoolDomain(t *testing.T) {
	pool := New("shops.example")
	if pool.Serves("a.shops.example") || pool.Serves("") {
		t.Error("the pool serves exactly its own domains")
	}
}
