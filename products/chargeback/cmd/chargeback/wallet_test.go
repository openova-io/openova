package main

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/settle"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The wiring of the wallet debit: only WALLET_PROVIDER=commerce builds it,
// it needs the adapter (an Organization's order is read from the cluster),
// and it carries the URL and the token file the chart sets.
func TestWalletGatewayWiring(t *testing.T) {
	fake := func() (dynamic.Interface, error) { return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), nil }
	broken := func() (dynamic.Interface, error) { return nil, errors.New("no in-cluster config") }
	commerce := config.Config{WalletProvider: config.WalletCommerce, BillingHookURL: "http://billing.org-services.svc.cluster.local:8085", BillingHookBearerFile: "/var/run/secrets/billing-wallet/token"}
	cases := []struct {
		name      string
		cfg       config.Config
		adapterOn bool
		newDyn    func() (dynamic.Interface, error)
		want      string // "none" | "wallet" | the refusal sentence
	}{
		{"no provider: no wallet debit", config.Config{}, true, fake, "none"},
		{"internal: no wallet debit", config.Config{WalletProvider: config.WalletInternal}, true, fake, "none"},
		{"internal without the adapter: no wallet debit", config.Config{WalletProvider: config.WalletInternal}, false, broken, "none"},
		{"commerce with the adapter: the wallet debit", commerce, true, fake, "wallet"},
		{"commerce without the adapter: refuse", commerce, false, fake, "WALLET_PROVIDER is commerce but the OpenOva adapter is off: the wallet debit reads each Organization's order from the cluster"},
		{"commerce, no cluster client: refuse", commerce, true, broken, "WALLET_PROVIDER is commerce: build the Kubernetes client: no in-cluster config"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := metrics.New()
			got, err := walletGateway(tc.cfg, tc.adapterOn, reg, tc.newDyn)
			switch tc.want {
			case "none":
				if err != nil || got != nil {
					t.Fatalf("got %+v, %v; want no wallet debit", got, err)
				}
			case "wallet":
				if err != nil || got == nil {
					t.Fatalf("got %+v, %v; want the wallet debit", got, err)
				}
				if got.URL != "http://billing.org-services.svc.cluster.local:8085" || got.BearerFile != "/var/run/secrets/billing-wallet/token" || got.Metrics != reg {
					t.Fatalf("wallet debit = %+v", got)
				}
				if o, ok := got.Orders.(*openova.OrgSync); !ok || o.Dyn == nil {
					t.Fatalf("orders lookup = %#v, want the Organization reader with a cluster client", got.Orders)
				}
			default:
				if got != nil || err == nil || err.Error() != tc.want {
					t.Fatalf("got %+v, %v; want the refusal %q", got, err, tc.want)
				}
			}
		})
	}
}

// The registry main settles through, built by the function main calls:
// under commerce the ONE wallet debit answers for "wallet" and for "stripe"
// (the name a synced Organization carries by default), so a synced
// Organization paying by gateway reaches it; under internal neither name is
// registered. Removing either Register call fails this test.
func TestSettlementRegistryWiring(t *testing.T) {
	fake := func() (dynamic.Interface, error) { return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), nil }
	synced := store.Customer{Kind: "organization", Charging: store.ChargingBilled, PaymentMethod: settle.MethodGateway, GatewayName: "stripe"}

	commerce := config.Config{WalletProvider: config.WalletCommerce, BillingHookURL: "http://billing.org-services.svc.cluster.local:8085"}
	reg, err := settlementRegistry(commerce, true, metrics.New(), fake)
	if err != nil {
		t.Fatalf("commerce: %v", err)
	}
	wallet, ok := reg.Gateway(settle.GatewayWallet)
	hook, isHook := wallet.(*openova.BillingHook)
	if !ok || !isHook {
		t.Fatalf("commerce: gateway %q = %#v, want the wallet debit", settle.GatewayWallet, wallet)
	}
	if stripe, ok := reg.Gateway(settle.GatewayStripe); !ok || stripe != settle.Gateway(hook) {
		t.Fatalf("commerce: gateway %q = %#v, want the same wallet debit as %q", settle.GatewayStripe, stripe, settle.GatewayWallet)
	}
	if g, route := reg.For(synced); g != settle.Gateway(hook) || route != "stripe" {
		t.Fatalf("commerce: a synced Organization resolves to %#v via %q, want the wallet debit via stripe", g, route)
	}

	for _, cfg := range []config.Config{{}, {WalletProvider: config.WalletInternal}} {
		reg, err := settlementRegistry(cfg, true, metrics.New(), fake)
		if err != nil {
			t.Fatalf("provider %q: %v", cfg.WalletProvider, err)
		}
		for _, name := range []string{settle.GatewayWallet, settle.GatewayStripe} {
			if g, ok := reg.Gateway(name); ok {
				t.Fatalf("provider %q: gateway %q registered (%#v), want none", cfg.WalletProvider, name, g)
			}
		}
		if g, _ := reg.For(synced); g != nil {
			t.Fatalf("provider %q: a synced Organization resolves to %#v, want nothing", cfg.WalletProvider, g)
		}
	}

	if _, err := settlementRegistry(commerce, false, metrics.New(), fake); err == nil {
		t.Fatal("commerce without the adapter: want the refusal to start")
	}
}
