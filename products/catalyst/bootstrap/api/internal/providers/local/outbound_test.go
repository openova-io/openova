package local

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
)

// TestNoPathReachesTheInstallationItself: no call of this adapter opens a
// connection to an address of the installation, and neither does the module,
// which connects by itself: a create and a wipe refuse before it runs.
func TestNoPathReachesTheInstallationItself(t *testing.T) {
	outboundtest.StandIns(t, "127.0.0.0/8", "::1/128", "10.244.0.0/16", "10.43.0.0/16", "192.168.1.10/32")
	ctx := context.Background()
	l := outboundtest.Listen(t)
	_, port, _ := net.SplitHostPort(l.Addr)
	profile := packProfile(t)
	p := New()
	destroyed := &fakeDestroy{}
	p.destroy = destroyed.run
	create := func(socket string) error {
		return p.Normalize(&providers.ProvisionSpec{Regions: []providers.RegionSpec{{}}, Creds: creds(socket)}, profile)
	}
	field := func(err error) string {
		var fe *providers.FieldError
		if errors.As(err, &fe) {
			return fe.Field
		}
		return ""
	}
	ways := map[string]func(providers.ProviderCreds) error{
		"try": func(c providers.ProviderCreds) error { return p.ValidateCreds(ctx, c) },
		"probe": func(c providers.ProviderCreds) error {
			_, err := p.ProbeKey(ctx, c)
			return err
		},
		"list": func(c providers.ProviderCreds) error {
			_, err := p.ListServers(ctx, testID, testFQDN, c)
			return err
		},
		"live": func(c providers.ProviderCreds) error {
			_, err := p.HasLiveInfrastructure(ctx, testID, testFQDN, c)
			return err
		},
		"mint": func(c providers.ProviderCreds) error {
			_, err := p.MintIdentity(ctx, mintIn(c, "r1"))
			return err
		},
	}
	for _, host := range []string{"127.0.0.1", "169.254.10.10", "0.0.0.0", "224.0.0.5", "10.244.0.5", "10.43.0.1", "192.168.1.10",
		"[::1]", "[fe80::1]", "[::ffff:127.0.0.1]", "[::ffff:10.43.0.1]", "localhost"} {
		socket := "tcp://" + host + ":" + port
		for way, run := range ways {
			if err := run(creds(socket)); !errors.Is(err, outbound.ErrRefused) {
				t.Errorf("%s, %s: %v", way, host, err)
			}
		}
		if got := field(create(socket)); got != "credentials."+credRunnerSocket {
			t.Errorf("create, %s: refused on %q", host, got)
		}
		if _, err := p.Wipe(ctx, providers.WipeSpec{DeploymentID: testID, SovereignFQDN: testFQDN, Creds: creds(socket)}, nil); field(err) != "credentials."+credRunnerSocket {
			t.Errorf("wipe, %s: %v", host, err)
		}
	}
	for _, socket := range []string{"ssh://203.0.113.7", "http://203.0.113.7:2375", "tcp://machines.example.test:2375", "tcp://"} {
		if got := field(create(socket)); got != "credentials."+credRunnerSocket {
			t.Errorf("create, %s: refused on %q", socket, got)
		}
		if _, err := p.Wipe(ctx, providers.WipeSpec{DeploymentID: testID, SovereignFQDN: testFQDN, Creds: creds(socket)}, nil); field(err) != "credentials."+credRunnerSocket {
			t.Errorf("wipe, %s: %v", socket, err)
		}
	}
	if destroyed.called != 0 {
		t.Errorf("the module ran %d times", destroyed.called)
	}
	l.Untouched(t)
	for _, socket := range []string{"", "unix:///run/x.sock", "tcp://203.0.113.7:2375", "tcp://10.9.9.9:2375"} {
		if err := create(socket); err != nil {
			t.Errorf("create, %q: %v", socket, err)
		}
	}
}
