package operations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// MigrationSubject is the subject on which the migration product announces each phase a
// migrated machine enters (products/vm-migration/internal/events).
const MigrationSubject = "catalyst.migration.vm_phase_changed.v1"

// MessageMigrationInProgress is the message of a target that got no Job because its machine
// is under migration. The outcome is Refused: the outcomes of a target have no skip.
const MessageMigrationInProgress = "migration-in-progress"

// ErrMigrationHoldNotSynced: the hold has not read the stream up to its newest migration
// phase, so it cannot tell whether a machine is under migration. No Job starts until it has.
var ErrMigrationHoldNotSynced = errors.New("the machines under migration are not known: the stream of migration phases is not read yet")

// phaseLanded starts the hold: the machine runs on its new server, which the event names.
const phaseLanded = "Landed"

// terminalPhases end the hold. They are the phases after which the migration product does
// nothing more to a machine: terminalMachine in products/vm-migration/internal/controller/migration.
var terminalPhases = map[string]bool{"Accepted": true, "RolledBack": true, "Failed": true, "Canceled": true}

// phaseChange is the part of the data of MigrationSubject the hold reads.
type phaseChange struct {
	Migration string `json:"migration"`
	VMID      string `json:"vmId"`
	To        string `json:"to"`
	ServerID  string `json:"serverId"`
}

// MigrationHold knows the machines under migration from the events on MigrationSubject: from
// the change to Landed until the change to a terminal phase, the server the event names is
// held, rehearsal or not. It is a runnable of the manager: Start reads the stream from its
// first event, and again from the first after a lost connection.
type MigrationHold struct {
	URL   string        // the NATS server
	Log   logr.Logger   // where a failed reading and a skipped event are reported
	Retry time.Duration // the wait between two readings; zero: 5 s

	mu      sync.Mutex
	held    map[string]string // the server of each machine under migration, by migration and machine
	synced  bool              // whether the stream is read up to its newest phase
	reading uint64            // the number of the current reading; an event of an ended one is dropped

	lookedUp func(newest uint64)     // called after the newest phase is looked up; a test's hook
	recheck  func() <-chan time.Time // the wait before the newest phase is looked up again; nil: 5 s
}

// Held reports whether the machine with the provider identifier providerID is under
// migration. A nil hold holds nothing, and neither does any hold a machine without a provider
// identifier: no server is named by it, so it is never held and never waits on the hold.
func (h *MigrationHold) Held(providerID string) (bool, error) {
	if h == nil || providerID == "" {
		return false, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.synced {
		return false, ErrMigrationHoldNotSynced
	}
	for _, server := range h.held {
		if sameServer(providerID, server) {
			return true, nil
		}
	}
	return false, nil
}

// sameServer: the provider identifier of a Machine is the server's identifier itself, or
// ends with it after a colon or a slash, as "<pack>:<id>" and a node's "<cloud>:///<id>" do.
// Apply holds no empty server.
func sameServer(providerID, server string) bool {
	return providerID == server || strings.HasSuffix(providerID, ":"+server) || strings.HasSuffix(providerID, "/"+server)
}

// Apply reads one message of MigrationSubject: a change to Landed holds its server, a change to
// a terminal phase releases the machine, and any other change leaves the hold as it is.
func (h *MigrationHold) Apply(body []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.apply(body)
}

// apply is Apply with h.mu held.
func (h *MigrationHold) apply(body []byte) error {
	ce, err := natsbus.DecodeCloudEvent(body)
	if err != nil {
		return err
	}
	if ce.Type != "io.openova."+MigrationSubject {
		return fmt.Errorf("the event type is %q, not that of %s", ce.Type, MigrationSubject)
	}
	var p phaseChange
	if err := json.Unmarshal(ce.Data, &p); err != nil {
		return fmt.Errorf("the data of event %s: %w", ce.ID, err)
	}
	if p.Migration == "" || p.VMID == "" {
		return fmt.Errorf("event %s names no migration or no machine", ce.ID)
	}
	key := p.Migration + "/" + p.VMID
	switch {
	case p.To == phaseLanded && p.ServerID == "":
		return fmt.Errorf("event %s lands machine %s on no server", ce.ID, key)
	case p.To == phaseLanded:
		if h.held == nil {
			h.held = map[string]string{}
		}
		h.held[key] = p.ServerID
	case terminalPhases[p.To]:
		delete(h.held, key)
	}
	return nil
}

// NeedLeaderElection is false: every replica reads the stream, so the one elected leader
// knows the hold when it starts to reconcile.
func (h *MigrationHold) NeedLeaderElection() bool { return false }

// Start reads the stream until ctx ends. A reading that fails forgets the hold, so no Job
// starts until the next reading has read the stream again.
func (h *MigrationHold) Start(ctx context.Context) error {
	retry := h.Retry
	if retry <= 0 {
		retry = 5 * time.Second
	}
	for {
		err := h.read(ctx)
		h.forget()
		if ctx.Err() != nil {
			return nil
		}
		h.Log.Error(err, "reading the migration phases; no Job starts until they are read again", "subject", MigrationSubject)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retry):
		}
	}
}

// forget drops the hold and ends the current reading: an event it still delivers is dropped.
func (h *MigrationHold) forget() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held, h.synced = nil, false
	h.reading++
}

// read connects without reconnecting, so a lost connection ends the reading, and applies every
// event of MigrationSubject in stream CATALYST_ORG; the hold is known once it applied the newest.
func (h *MigrationHold) read(ctx context.Context) error {
	live, end := context.WithCancelCause(ctx)
	defer end(nil)
	nc, err := nats.Connect(h.URL, nats.Name("machine-controller/migration-hold"), nats.Timeout(10*time.Second), nats.NoReconnect(),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) { end(fmt.Errorf("disconnected: %w", err)) }),
		nats.ClosedHandler(func(*nats.Conn) { end(errors.New("the connection is closed")) }))
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return fmt.Errorf("jetstream: %w", err)
	}
	stream, err := js.Stream(live, natsbus.StreamCatalystOrg)
	if err != nil {
		return fmt.Errorf("stream %s: %w", natsbus.StreamCatalystOrg, err)
	}
	var newest uint64
	switch last, err := stream.GetLastMsgForSubject(live, MigrationSubject); {
	case err == nil:
		newest = last.Sequence
	case !errors.Is(err, jetstream.ErrMsgNotFound):
		return fmt.Errorf("the newest event of %s: %w", MigrationSubject, err)
	}
	if h.lookedUp != nil {
		h.lookedUp(newest)
	}
	cons, err := js.OrderedConsumer(live, natsbus.StreamCatalystOrg, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{MigrationSubject}, DeliverPolicy: jetstream.DeliverAllPolicy,
	})
	if err != nil {
		return fmt.Errorf("consumer of stream %s: %w", natsbus.StreamCatalystOrg, err)
	}
	h.mu.Lock()
	reading := h.reading
	h.mu.Unlock()
	h.known(reading, newest == 0)
	// A callback, not an iterator: the iterator's Next does not return when the connection is
	// lost, so the reading waits on the connection instead.
	consuming, err := cons.Consume(func(msg jetstream.Msg) {
		if err := h.take(reading, newest, msg); err != nil {
			end(err)
		}
	})
	if err != nil {
		return fmt.Errorf("consume stream %s: %w", natsbus.StreamCatalystOrg, err)
	}
	defer consuming.Stop()
	// The newest phase can age out of the stream after it was looked up and before it is
	// delivered; no delivery then marks the hold known, so it is looked up again until the
	// hold is known, and a subject left without any phase is known to hold nothing.
	wait := h.recheck
	if wait == nil {
		wait = func() <-chan time.Time { return time.After(5 * time.Second) }
	}
	for !h.isKnown(reading) {
		select {
		case <-live.Done():
			return context.Cause(live)
		case <-wait():
		}
		switch _, err := stream.GetLastMsgForSubject(live, MigrationSubject); {
		case errors.Is(err, jetstream.ErrMsgNotFound):
			h.known(reading, true)
		case err != nil:
			return fmt.Errorf("the newest event of %s: %w", MigrationSubject, err)
		}
	}
	<-live.Done()
	return context.Cause(live)
}

// isKnown reports whether the hold is known and reading is still the current reading.
func (h *MigrationHold) isKnown(reading uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.synced && reading == h.reading
}

// take applies msg to the hold, unless its reading has ended, and marks the hold known once the
// reading reached the newest phase, or the last pending one when the newest has aged out since.
func (h *MigrationHold) take(reading, newest uint64, msg jetstream.Msg) error {
	md, err := msg.Metadata()
	if err != nil {
		return fmt.Errorf("metadata: %w", err)
	}
	h.mu.Lock()
	if reading != h.reading {
		h.mu.Unlock()
		return nil
	}
	if err := h.apply(msg.Data()); err != nil {
		h.Log.Error(err, "an event of a migration phase is skipped", "subject", MigrationSubject)
	}
	h.mu.Unlock()
	h.Log.V(1).Info("a migration phase is read", "sequence", md.Sequence.Stream)
	h.known(reading, md.Sequence.Stream >= newest || md.NumPending == 0)
	return nil
}

// known marks the hold known when reached, unless its reading has ended.
func (h *MigrationHold) known(reading uint64, reached bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if reached && reading == h.reading && !h.synced {
		h.synced = true
		h.Log.Info("the migration phases are read", "held", len(h.held))
	}
}

// migrating refuses target t with MessageMigrationInProgress when machine m is under
// migration. It reports whether the target must not start: held, or the hold not known yet,
// which is then the error the reconcile is retried on.
func (r *RunReconciler) migrating(m *v1alpha1.Machine, t *v1alpha1.RunTarget, at metav1.Time) (bool, error) {
	held, err := r.Settings.Migration.Held(m.Status.ProviderID)
	if held {
		t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), MessageMigrationInProgress, &at
	}
	return held || err != nil, err
}
