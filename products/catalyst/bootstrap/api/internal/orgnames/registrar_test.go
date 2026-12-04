package orgnames

// registrar_test.go — SOV-330: the parent sets an Organization pool domain's
// name servers through the pool-domain manager with its own Dynadot
// credential, and refuses a registrar or a call it holds no credential for.

import (
	"context"
	"reflect"
	"testing"
)

type setter struct{ calls []string }

func (s *setter) SetNameServers(_ context.Context, registrar, domain, token string, nameServers []string, glueIP string) error {
	s.calls = append(s.calls, registrar+" "+domain+" "+token+" "+nameServers[0]+" "+glueIP)
	return nil
}

func TestTheRegistrarSignsInWithTheParentsDynadotCredential(t *testing.T) {
	s := &setter{}
	reg := RegistrarOf(s, "key", "secret")
	if err := reg.SetNameServers(context.Background(), "dynadot", "omani.homes", []string{"ns1.t1.omani.works"}, "203.0.113.1"); err != nil {
		t.Fatalf("SetNameServers: %v", err)
	}
	if err := reg.SetNameServers(context.Background(), "namecheap", "omani.rest", []string{"ns1.t1.omani.works"}, ""); err == nil {
		t.Error("a pool domain of a registrar the parent holds no credential for is set")
	}
	if err := RegistrarOf(s, "key", "").SetNameServers(context.Background(), "dynadot", "omani.trade", []string{"ns1.t1.omani.works"}, ""); err == nil {
		t.Error("a call without the parent's credential is sent")
	}
	if want := []string{"dynadot omani.homes key:secret ns1.t1.omani.works 203.0.113.1"}; !reflect.DeepEqual(s.calls, want) {
		t.Fatalf("requests %q, want %q", s.calls, want)
	}
	if RegistrarOf(struct{}{}, "key", "secret") != nil {
		t.Fatal("a client that cannot set name servers gives a registrar")
	}
}
