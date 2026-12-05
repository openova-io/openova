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

// The wiring of main: ENFORCEMENT_TRANSPORT, the bus (the adapter AND
// NATS_URL) and PLATFORM_API_URL choose the client, and the store it is
// given records the decisions of both transports.
func TestEnforcementWiring(t *testing.T) {
	st := &nopDecisions{name: "the engine's store"}
	cases := []struct {
		name      string
		cfg       config.Config
		adapterOn bool
		want      string
		recorded  bool
	}{
		{"http with a URL (the default on a Sovereign)", config.Config{EnforcementTransport: "http", PlatformAPIURL: "http://catalyst-api:8080", NATSURL: "nats://bus:4222"}, true, "http", true},
		{"http without a URL", config.Config{EnforcementTransport: "http", NATSURL: "nats://bus:4222"}, true, "nop", false},
		{"events with the adapter and the bus", config.Config{EnforcementTransport: "events", PlatformAPIURL: "http://catalyst-api:8080", NATSURL: "nats://bus:4222"}, true, "events", true},
		{"events with the adapter off", config.Config{EnforcementTransport: "events", PlatformAPIURL: "http://catalyst-api:8080", NATSURL: "nats://bus:4222"}, false, "nop", false},
		{"events without NATS_URL", config.Config{EnforcementTransport: "events", PlatformAPIURL: "http://catalyst-api:8080"}, true, "nop", false},
		{"none", config.Config{EnforcementTransport: "none", PlatformAPIURL: "http://catalyst-api:8080", NATSURL: "nats://bus:4222"}, true, "nop", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := enforcement(c.cfg, c.adapterOn, st)
			kind, recorded := "nop", false
			switch v := got.(type) {
			case *platform.HTTP:
				kind, recorded = "http", v.Decisions == st && v.BaseURL == c.cfg.PlatformAPIURL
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
