package main

import (
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/platform"
)

// nopDecisions is a DecisionStore that records nothing.
type nopDecisions struct{ name string }

func (*nopDecisions) RecordDecision(context.Context, string, string, string, *time.Time, bool) (string, int64, error) {
	return "", 0, nil
}

// The wiring of main: ENFORCEMENT_TRANSPORT and the bus (the adapter AND
// NATS_URL) choose the client, and the store it is given records the
// decisions. The retired http transport reaches the Nop and no HTTP client:
// the engine makes no call to the sovereign-admin API whatever it is given.
func TestEnforcementWiring(t *testing.T) {
	st := &nopDecisions{name: "the engine's store"}
	cases := []struct {
		name      string
		cfg       config.Config
		adapterOn bool
		want      string
		recorded  bool
	}{
		{"events with the adapter and the bus (the default on a Sovereign)", config.Config{EnforcementTransport: "events", NATSURL: "nats://bus:4222"}, true, "events", true},
		{"events with the adapter off", config.Config{EnforcementTransport: "events", NATSURL: "nats://bus:4222"}, false, "nop", false},
		{"events without NATS_URL", config.Config{EnforcementTransport: "events"}, true, "nop", false},
		{"none", config.Config{EnforcementTransport: "none", NATSURL: "nats://bus:4222"}, true, "nop", false},
		{"the retired http", config.Config{EnforcementTransport: "http", NATSURL: "nats://bus:4222"}, true, "nop", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := enforcement(c.cfg, c.adapterOn, st)
			kind, recorded := "nop", false
			switch v := got.(type) {
			case *platform.Events:
				kind, recorded = "events", v.Store == st
			case platform.Nop:
			default:
				t.Fatalf("enforcement returned %T", got)
			}
			if kind != c.want || recorded != c.recorded {
				t.Fatalf("enforcement = %s (decisions recorded in the store: %v), want %s (%v)", kind, recorded, c.want, c.recorded)
			}
		})
	}
}
