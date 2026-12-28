package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/commercial"
	"github.com/openova-io/openova/products/chargeback/internal/settle"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// emptyOrganizations is a Kubernetes client that lists no Organization.
func emptyOrganizations() dynamic.Interface {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{openova.OrganizationGVR: "OrganizationList"})
}

// creditedOrder is a wallet credited event of one order.
var creditedOrder = bus.Message{ID: "01CREDIT", Subject: openova.WalletCreditedSubject,
	Data: []byte(`{"orderIds":["o1"],"amountMicro":5000000,"balanceAfterMicro":5000000,"cause":"voucher"}`)}

// TestBusConsumers_AdapterOff: without the adapter the bus runs only the
// model usage consumer and no Kubernetes client is built.
func TestBusConsumers_AdapterOff(t *testing.T) {
	st := store.New(nil)
	built := 0
	got := busConsumers(false, st, settle.NewRegistry(), commercial.NewSelector(st, nil),
		func() (dynamic.Interface, error) { built++; return emptyOrganizations(), nil })
	if len(got) != 1 || got[0].subject != openova.ModelUsageSubject || got[0].durable != openova.ModelUsageDurable {
		t.Fatalf("consumers %+v, want only the model usage consumer", got)
	}
	if built != 0 {
		t.Fatalf("Kubernetes client built %d times with the adapter off, want 0", built)
	}
}

// TestBusConsumers_AdapterOn: with the adapter the wallet credit consumer
// follows the model usage one, on the wallet credited subject and durable.
func TestBusConsumers_AdapterOn(t *testing.T) {
	st := store.New(nil)
	got := busConsumers(true, st, settle.NewRegistry(), commercial.NewSelector(st, nil),
		func() (dynamic.Interface, error) { return emptyOrganizations(), nil })
	if len(got) != 3 {
		t.Fatalf("consumers %d, want the model usage, the wallet credit and the erasure consumers", len(got))
	}
	if e := got[2]; e.subject != openova.ErasureRequestedSubject || e.durable != openova.ErasureRequestedDurable {
		t.Errorf("third consumer on subject %q durable %q, want the erasure request", e.subject, e.durable)
	}
	if got[0].subject != openova.ModelUsageSubject {
		t.Errorf("first consumer on %q, want the model usage subject", got[0].subject)
	}
	w := got[1]
	if w.subject != openova.WalletCreditedSubject || w.durable != openova.WalletCreditedDurable {
		t.Fatalf("wallet consumer on subject %q durable %q, want %q and %q", w.subject, w.durable, openova.WalletCreditedSubject, openova.WalletCreditedDurable)
	}
	// An event whose orders no Organization carries is done: acknowledged.
	if ack := w.handle(context.Background(), []bus.Message{creditedOrder}); !reflect.DeepEqual(ack, []int{0}) {
		t.Fatalf("ack %v, want [0]: the consumer must read the Organizations through the built client", ack)
	}
}

// TestWalletCredit_Wiring: the settlement reads the Organizations through
// the built client, books in the engine's store, routes by its settlement
// registry, and collects through the commercial intents of the same store,
// selector and registry.
func TestWalletCredit_Wiring(t *testing.T) {
	st := store.New(nil)
	reg := settle.NewRegistry()
	sel := commercial.NewSelector(st, nil)
	dyn := emptyOrganizations()
	w := walletCredit(st, reg, sel, func() (dynamic.Interface, error) { return dyn, nil })
	orgs, ok := w.Organizations.(openova.OrganizationsByOrder)
	if !ok || orgs.Dyn != dyn {
		t.Fatalf("Organizations %#v, want OrganizationsByOrder on the built client", w.Organizations)
	}
	if w.Book != st {
		t.Error("Book is not the engine's store")
	}
	if w.Route != reg {
		t.Error("Route is not the engine's settlement registry")
	}
	in, ok := w.Collector.(*commercial.Intents)
	if !ok || in.Store != st || in.Commercial != sel || in.Settlement != reg {
		t.Fatalf("Collector %#v, want commercial intents on the engine's store, selector and registry", w.Collector)
	}
}

// TestWalletCredit_NoClientLeavesCreditsOnTheBus: a Kubernetes client that
// cannot be built leaves every credit unacknowledged, never acknowledged.
func TestWalletCredit_NoClientLeavesCreditsOnTheBus(t *testing.T) {
	st := store.New(nil)
	w := walletCredit(st, settle.NewRegistry(), commercial.NewSelector(st, nil),
		func() (dynamic.Interface, error) { return nil, errors.New("no in-cluster config") })
	if orgs := w.Organizations.(openova.OrganizationsByOrder); orgs.Dyn != nil {
		t.Fatalf("Dyn %v, want nil after a failed build", orgs.Dyn)
	}
	if ack := walletCreditConsumer(w).handle(context.Background(), []bus.Message{creditedOrder}); len(ack) != 0 {
		t.Fatalf("ack %v, want none: the credit waits on the bus", ack)
	}
}
