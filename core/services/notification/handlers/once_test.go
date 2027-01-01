package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"

	"github.com/openova-io/openova/core/services/notification/internal/quota"
	"github.com/openova-io/openova/core/services/shared/db"
	"github.com/openova-io/openova/core/services/shared/events"
)

// memoryLedger is a Ledger without Valkey. err, when set, answers every call.
type memoryLedger struct {
	state map[string]Claim
	err   error
}

func newMemoryLedger() *memoryLedger { return &memoryLedger{state: map[string]Claim{}} }

func (m *memoryLedger) Claim(_ context.Context, id string) (Claim, error) {
	if m.err != nil {
		return ClaimBusy, m.err
	}
	if state, known := m.state[id]; known {
		return state, nil
	}
	m.state[id] = ClaimBusy
	return ClaimMine, nil
}

func (m *memoryLedger) Done(_ context.Context, id string) error {
	if m.err == nil {
		m.state[id] = ClaimDone
	}
	return m.err
}

func (m *memoryLedger) Release(_ context.Context, id string) error {
	if m.err == nil {
		delete(m.state, id)
	}
	return m.err
}

// deliver gives StartConsumer the event once and returns the handler's answer:
// nil is an acknowledgement, an error brings the event back.
func deliver(t *testing.T, h *Handler, evt *events.Event) error {
	t.Helper()
	sub := &answerSubscriber{event: evt}
	if err := h.StartConsumer(context.Background(), sub); err != nil {
		t.Fatalf("StartConsumer: %v", err)
	}
	return sub.answer
}

type answerSubscriber struct {
	event  *events.Event
	answer error
}

func (s *answerSubscriber) Subscribe(_ context.Context, handler func(*events.Event) error) error {
	s.answer = handler(s.event)
	return nil
}

// orderEnds are the events that say how an order ended, with the data their
// producers in the provisioning service really send: none has an address.
func orderEnds(t *testing.T) map[string]*events.Event {
	t.Helper()
	ends := map[string]*events.Event{}
	for name, end := range map[string]struct {
		eventType string
		data      map[string]string
	}{
		"completed":         {"provision.completed", map[string]string{"provision_id": "prov-1"}},
		"completed again":   {"provision.completed", map[string]string{"provision_id": "prov-1", "launch_run": "2"}},
		"failed":            {"provision.failed", map[string]string{"provision_id": "prov-1", "error": "no room"}},
		"org create failed": {"provision.org_create_failed", map[string]string{"slug": "acme", "reason": "no room"}},
	} {
		evt, err := events.NewEvent(end.eventType, "provisioning", "tenant-abc", end.data)
		if err != nil {
			t.Fatal(err)
		}
		ends[name] = evt
	}
	return ends
}

func TestOrderEndGivesOneMail(t *testing.T) {
	for name, evt := range orderEnds(t) {
		t.Run(name, func(t *testing.T) {
			h, mails, tenantSvc, authSvc := handlerWithMocks(t)
			defer tenantSvc.Close()
			defer authSvc.Close()
			for i := 0; i < 3; i++ {
				if err := deliver(t, h, evt); err != nil {
					t.Fatalf("delivery %d: %v", i+1, err)
				}
			}
			if len(mails.sent) != 1 || mails.sent[0].To != "owner@acme.example" {
				t.Fatalf("three deliveries of one event: want one mail to the owner, got %+v", mails.sent)
			}

			next := *evt
			next.ID = evt.ID + "-next"
			if err := deliver(t, h, &next); err != nil {
				t.Fatal(err)
			}
			if len(mails.sent) != 2 {
				t.Fatalf("another event of the same tenant: want its own mail, got %d mails", len(mails.sent))
			}
		})
	}
}

func TestMailThatFailedIsSentAtTheNextDelivery(t *testing.T) {
	h, mails, tenantSvc, authSvc := handlerWithMocks(t)
	defer tenantSvc.Close()
	defer authSvc.Close()
	evt := orderEnds(t)["completed"]

	mails.fail = true
	if err := deliver(t, h, evt); !errors.Is(err, errTransient) {
		t.Fatalf("a mail that was not accepted must bring the event back, got %v", err)
	}
	mails.fail = false
	for i := 0; i < 2; i++ {
		if err := deliver(t, h, evt); err != nil {
			t.Fatal(err)
		}
	}
	if len(mails.sent) != 1 {
		t.Fatalf("want one mail, got %d", len(mails.sent))
	}
}

func TestEventComesBackWhileItCannotBeClaimed(t *testing.T) {
	away := errors.New("valkey away")
	noID := orderEnds(t)["completed"]
	noID.ID = ""
	taken := newMemoryLedger()
	claimed := orderEnds(t)["completed"]
	taken.state[claimed.ID] = ClaimBusy

	for name, tc := range map[string]struct {
		ledger *memoryLedger
		event  *events.Event
	}{
		"ledger away":      {&memoryLedger{err: away}, orderEnds(t)["completed"]},
		"another delivery": {taken, claimed},
		"no id":            {newMemoryLedger(), noID},
	} {
		t.Run(name, func(t *testing.T) {
			h, mails, tenantSvc, authSvc := handlerWithMocks(t)
			defer tenantSvc.Close()
			defer authSvc.Close()
			h.Ledger = tc.ledger
			if err := deliver(t, h, tc.event); err == nil {
				t.Error("the event was acknowledged without a mail")
			}
			if len(mails.sent) != 0 {
				t.Errorf("a mail went out without a claim: %+v", mails.sent)
			}
		})
	}
}

// doneFails is a ledger that goes away while the mail is sent.
type doneFails struct{ *memoryLedger }

func (doneFails) Done(context.Context, string) error { return errors.New("valkey away") }

func TestMailThatWentOutIsAcknowledgedWithoutARecord(t *testing.T) {
	h, mails, tenantSvc, authSvc := handlerWithMocks(t)
	defer tenantSvc.Close()
	defer authSvc.Close()
	h.Ledger = doneFails{newMemoryLedger()}
	if err := deliver(t, h, orderEnds(t)["completed"]); err != nil {
		t.Errorf("the mail went out, but the event comes back: %v", err)
	}
	if len(mails.sent) != 1 {
		t.Errorf("want one mail, got %d", len(mails.sent))
	}
}

func TestMissingAddressIsAnErrorInTheLog(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(before)

	// The tenant is known, its owner has no address.
	h, mails, tenantSvc, authSvc := handlerWithMocks(t)
	defer tenantSvc.Close()
	authSvc.Close()
	noMail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"id": "user-1", "email": ""}})
	}))
	defer noMail.Close()
	h.Enricher = NewEnricher(tenantSvc.URL, noMail.URL, "omani.homes", []byte("test-secret"))

	cases := orderEnds(t)
	for _, eventType := range []string{"payment.received", "order.placed", "provision.started", "member.invited"} {
		cases[eventType] = mkEventTenant(t, eventType, "tenant-abc", map[string]any{})
	}
	cases["user.login"] = mkEvent(t, "user.login", map[string]any{"is_first": true})
	for name, evt := range cases {
		t.Run(name, func(t *testing.T) {
			log.Reset()
			if err := deliver(t, h, evt); err != nil {
				t.Fatalf("an address that is missing does not come with the next delivery: %v", err)
			}
			if !strings.Contains(log.String(), `"level":"ERROR"`) || !strings.Contains(log.String(), evt.ID) {
				t.Errorf("no error that names the event in the log:\n%s", log.String())
			}
		})
	}
	if len(mails.sent) != 0 {
		t.Errorf("mails without an address: %+v", mails.sent)
	}
}

func TestValkeyLedger(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR is not set: run under with-valkey")
	}
	client, err := db.ConnectValkey(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	script := quota.NewValkey(func() (valkey.Client, error) { return db.ConnectValkey(addr) })
	defer script.Close()
	ledger := ValkeyLedger{Script: script}
	ctx := context.Background()
	id := t.Name() + strconv.FormatInt(time.Now().UnixNano(), 36)

	claim := func(want Claim) {
		t.Helper()
		got, err := ledger.Claim(ctx, id)
		if err != nil || got != want {
			t.Fatalf("Claim = %v, %v, want %v", got, err, want)
		}
	}
	keeps := func(want time.Duration) {
		t.Helper()
		ms, err := client.Do(ctx, client.B().Pttl().Key(ledgerPrefix+id).Build()).AsInt64()
		got := time.Duration(ms) * time.Millisecond
		if err != nil || got > want || got < want-time.Minute {
			t.Fatalf("the key lives %v, %v, want %v", got, err, want)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// The connection is made in the background.
	for end := time.Now().Add(10 * time.Second); ledger.Release(ctx, id) != nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no connection")
		}
	}
	claim(ClaimMine)
	keeps(claimLease)
	claim(ClaimBusy)
	must(ledger.Release(ctx, id))
	claim(ClaimMine)
	must(ledger.Done(ctx, id))
	keeps(doneFor)
	claim(ClaimDone)
	must(ledger.Release(ctx, id))
	claim(ClaimDone)
}

// Two replicas get one result at once, each until it is acknowledged: the owner
// gets one mail.
func TestOneResultAtTwoReplicasIsOneMail(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR is not set: run under with-valkey")
	}
	h, mails, tenantSvc, authSvc := handlerWithMocks(t)
	defer tenantSvc.Close()
	defer authSvc.Close()
	var replicas [2]*Handler
	for i := range replicas {
		script := quota.NewValkey(func() (valkey.Client, error) { return db.ConnectValkey(addr) })
		defer script.Close()
		replicas[i] = &Handler{Mailer: h.Mailer, Enricher: h.Enricher, Ledger: ValkeyLedger{Script: script}}
	}
	for round := range 60 {
		evt := mkEventTenant(t, "tenant.app_result.v1", "tenant-abc", map[string]any{"outcome": "ready", "app_slug": "ghost"})
		evt.ID = t.Name() + strconv.FormatInt(time.Now().UnixNano(), 36)
		var wg sync.WaitGroup
		for _, replica := range replicas {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
					sub := &answerSubscriber{event: evt}
					if err := replica.StartConsumer(context.Background(), sub); err != nil {
						t.Error(err)
						return
					}
					if sub.answer == nil {
						return
					}
					if time.Now().After(end) {
						t.Errorf("never acknowledged: %v", sub.answer)
						return
					}
				}
			}()
		}
		wg.Wait()
		if len(mails.sent) != round+1 {
			t.Fatalf("round %d: %d mails, want one per result", round+1, len(mails.sent))
		}
	}
}
