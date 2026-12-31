package natstest

import (
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// CatalystOrg is the stream CATALYST_ORG as the chart declares it. A test that
// needs it creates it: the server starts without a stream.
var CatalystOrg = jetstream.StreamConfig{
	Name:      natsbus.StreamCatalystOrg,
	Subjects:  []string{"catalyst.>"},
	Storage:   jetstream.FileStorage,
	Retention: jetstream.LimitsPolicy,
	MaxAge:    336 * time.Hour,
	Replicas:  1,
	Discard:   jetstream.DiscardOld,
}

// JetStream returns a JetStream client of the server. It closes with the test.
func (s *Server) JetStream(t testing.TB) jetstream.JetStream {
	t.Helper()
	nc, err := nats.Connect(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return js
}
