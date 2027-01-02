package givenserver

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
)

// notAnotherMachine are the ranges that hold no machine of an owner.
var notAnotherMachine = map[string]string{
	"loopback": "127.0.0.1", "loopback, another": "127.8.8.8", "link-local": "169.254.10.10", "unspecified": "0.0.0.0", "multicast": "224.0.0.5",
	"the Pods": "10.244.0.5", "the Services": "10.43.0.1", "a node": "192.168.1.10",
}

// own are the networks of the installation in these tests.
var own = []string{"127.0.0.0/8", "10.244.0.0/16", "10.43.0.0/16", "192.168.1.10/32"}

// TestNoPathReachesTheInstallationItself: the try, the look before the plan,
// the first boot, a retry of it, the wipe and every later look open no
// connection to an address of the installation.
func TestNoPathReachesTheInstallationItself(t *testing.T) {
	ctx := context.Background()
	answerWithin(t, 300*time.Millisecond)
	m := newStandIn(t)
	outboundtest.StandIns(t, own...)
	p := adapter(t, newRegistry(t, "amd64", false))
	ways := map[string]func(providers.ProvisionSpec) error{
		"try": func(s providers.ProvisionSpec) error { return p.ValidateCreds(ctx, s.Creds) },
		"probe": func(s providers.ProvisionSpec) error {
			_, err := p.ProbeKey(ctx, s.Creds)
			return err
		},
		"live": func(s providers.ProvisionSpec) error {
			_, err := p.HasLiveInfrastructure(ctx, testID, "", s.Creds)
			return err
		},
		"list": func(s providers.ProvisionSpec) error {
			_, err := p.ListServers(ctx, testID, "sov.example.test", s.Creds)
			return err
		},
		"before the plan": func(s providers.ProvisionSpec) error {
			_, err := p.Preflight(ctx, providers.PreflightInput{Spec: s, Progress: func(string) {}})
			return err
		},
		"first boot": func(s providers.ProvisionSpec) error {
			_, err := p.PostApply(ctx, providers.PostApplyInput{Spec: s, Progress: func(string) {}, Outputs: map[string]any{outputDocument: map[string]any{"site-1": testDoc}}})
			return err
		},
	}
	listener := outboundtest.Listen(t)
	_, port, _ := net.SplitHostPort(listener.Addr)
	for where, address := range notAnotherMachine {
		s := m.spec()
		s.Creds.Raw[fieldAddress] = address + ":" + port
		for way, run := range ways {
			if err := run(s); !errors.Is(err, outbound.ErrRefused) {
				t.Errorf("%s, %s: %v", way, where, err)
			}
		}
		out, err := p.Wipe(ctx, providers.WipeSpec{DeploymentID: testID, SovereignFQDN: "sov.example.test", Creds: s.Creds}, nil)
		if err == nil && (out.VerifiedZeroOrphans || len(out.Errors) == 0) {
			t.Errorf("wipe, %s: %+v", where, out)
		}
		_, err = dial(ctx, login{addr: address + ":" + port})
		if !errors.Is(err, outbound.ErrRefused) {
			t.Errorf("dial, %s: %v", where, err)
		}
		raw := owner(t)
		raw[fieldAddress], raw[fieldNodeIP] = address, "192.0.2.10"
		if got := fieldOf(p.Normalize(&providers.ProvisionSpec{Regions: []providers.RegionSpec{{}}, Creds: providers.ProviderCreds{Raw: raw}}, packProfile(t))); got != "credentials."+fieldAddress {
			t.Errorf("create, %s: refused on %q", where, got)
		}
	}
	if _, err := dial(ctx, login{addr: "localhost:" + port}); !errors.Is(err, outbound.ErrRefused) {
		t.Errorf("a name: %v", err)
	}
	listener.Untouched(t)
	if m.commands() != nil {
		t.Errorf("commands ran: %v", m.commands())
	}
}
