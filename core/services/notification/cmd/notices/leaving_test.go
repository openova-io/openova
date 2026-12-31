package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/quota"
	"github.com/openova-io/openova/core/services/notification/internal/store"
	"github.com/openova-io/openova/core/services/shared/db"
	"github.com/openova-io/openova/core/services/shared/events"
)

// An Organization registers and sends, is deleted, and another one takes its
// name: the same service account finds nothing of the first.
func TestANewOrganizationInheritsNothing(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR is not set: run under with-valkey")
	}
	database, dsn := testDatabase(t)
	signals, err := store.Listen(func() (string, error) { return dsn, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signals.Close() }()
	texts, err := catalogue.New()
	if err != nil {
		t.Fatal(err)
	}
	kv := quota.NewValkey(func() (valkey.Client, error) { return db.ConnectValkey(addr) })
	defer kv.Close()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := kv.Eval(context.Background(), `return {1}`, nil, nil); err == nil {
			break
		} else if time.Now().After(end) {
			t.Fatal(err)
		}
	}
	few := quota.Rate{Burst: 5, Every: time.Hour}
	limits := quota.New(kv, quota.Limits{Notices: few, Credentials: few, Recipient: quota.Rate{Burst: 100, Every: time.Second}, Local: few}, clock.System{})
	out := &outlet{name: "mail"}
	channels := []channel.Channel{out}
	s := newService(database, parts{
		Callers: testCallers{}, Registry: caller.NewPostgres(database, clock.System{}), Quota: limits,
		Catalogue: texts, Vault: testVault{}, Channels: channels, Events: testEvents{}, Signals: signals, Clock: clock.System{},
	})
	gone := newLeaving(database, clock.System{}, "", limits, channels)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- s.serve(ctx, l) }()
	defer func() {
		stop()
		if err := <-ended; err != nil {
			t.Errorf("stop: %v", err)
		}
	}()

	base := "http://" + l.Addr().String()
	register := func() {
		t.Helper()
		if status, answer := call(t, http.MethodPut, base+"/v1/notice-types/welcome", "shop", "",
			`{"defaultLanguage":"en","texts":{"en":{"subject":"Welcome to {{caller}}","text":"Hello"}}}`); status != http.StatusNoContent {
			t.Fatalf("type: %d %s", status, answer)
		}
	}
	key, err := store.NewID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	send := func() (int, string) {
		t.Helper()
		status, answer := call(t, http.MethodPost, base+"/v1/notices", "shop", key, `{"notice":"welcome","to":{"mail":"owner@example.org"},"language":"en"}`)
		var sent struct {
			ID string `json:"id"`
		}
		if status/100 == 2 {
			if err := json.Unmarshal([]byte(answer), &sent); err != nil || sent.ID == "" {
				t.Fatalf("answer %s, %v", answer, err)
			}
		}
		return status, sent.ID
	}
	untouched := func() bool {
		t.Helper()
		_, answer := call(t, http.MethodGet, base+"/v1/quota", "shop", "", "")
		return strings.Count(answer, `"remaining":5`) == 2
	}

	register()
	if status, answer := call(t, http.MethodPut, base+"/v1/caller", "shop", "", `{"displayName":"The First Shop"}`); status != http.StatusNoContent {
		t.Fatalf("name: %d %s", status, answer)
	}
	status, first := send()
	if status/100 != 2 || untouched() {
		t.Fatalf("the first Organization sends: %d, and its counter does not move", status)
	}

	deletion := &events.Event{ID: "e1", Type: "tenant.deleted", Timestamp: time.Now().UTC(), Data: json.RawMessage(`{"id":"acme","slug":"acme"}`)}
	for range 2 {
		if err := gone.organizationDeleted(deletion); err != nil {
			t.Fatal(err)
		}
	}

	if _, answer := call(t, http.MethodGet, base+"/v1/notice-types", "shop", "", ""); strings.Contains(answer, "welcome") {
		t.Errorf("the new Organization finds a type: %s", answer)
	}
	if !untouched() {
		t.Error("the new Organization finds a used counter")
	}
	if status, _ := call(t, http.MethodGet, base+"/v1/notices/"+first, "shop", "", ""); status != http.StatusNotFound {
		t.Errorf("the new Organization reads the older notice: %d", status)
	}
	if status, _ := send(); status != http.StatusUnprocessableEntity {
		t.Errorf("the new Organization sends the older type: %d", status)
	}
	register()
	if status, second := send(); status/100 != 2 || second == first {
		t.Errorf("the older key answers for the new Organization: %d, same notice %t", status, second == first)
	}
	// The event comes once more, after the new Organization has spoken.
	if err := gone.organizationDeleted(deletion); err != nil {
		t.Fatal(err)
	}
	if _, answer := call(t, http.MethodGet, base+"/v1/notice-types", "shop", "", ""); !strings.Contains(answer, "welcome") {
		t.Errorf("the late event took the new Organization's type: %s", answer)
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	if len(out.sent) != 2 || out.sent[0].CallerName != "The First Shop" || out.sent[1].CallerName != "shop" {
		t.Errorf("%d messages sent, or the new one under the older name", len(out.sent))
	}
}

type deaf struct{}

func (deaf) Forget(context.Context, []string, []string) error { return errors.New("away") }

// What cannot be read is done, what failed comes again.
func TestLeavingAnswersTheBroker(t *testing.T) {
	database, _ := testDatabase(t)
	gone := newLeaving(database, clock.System{}, "", deaf{}, nil)
	now := time.Now().UTC()
	const id = "0b9f8a52-6a0e-4c43-9d53-0f6c2f4e7a10"
	for name, tc := range map[string]struct {
		handle func(*events.Event) error
		event  events.Event
		again  bool
	}{
		"no slug":           {gone.organizationDeleted, events.Event{Timestamp: now, Data: json.RawMessage(`{"id":"x"}`)}, false},
		"no time":           {gone.organizationDeleted, events.Event{Data: json.RawMessage(`{"slug":"acme"}`)}, false},
		"not an object":     {gone.organizationDeleted, events.Event{Timestamp: now, Data: json.RawMessage(`"acme"`)}, false},
		"nothing held":      {gone.organizationDeleted, events.Event{Timestamp: now, Data: json.RawMessage(`{"slug":"other"}`)}, false},
		"counters away":     {gone.organizationDeleted, events.Event{Timestamp: now, Data: json.RawMessage(`{"slug":"acme"}`)}, true},
		"no digest":         {gone.erasureRequested, events.Event{Data: json.RawMessage(`{"erasureId":"` + id + `"}`)}, false},
		"erasure of nobody": {gone.erasureRequested, events.Event{Data: json.RawMessage(`{"erasureId":"` + id + `","userId":"u","addressDigest":"` + strings.Repeat("a", 64) + `","keepMonths":1}`)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := database.Exec(`INSERT INTO product_callers (id, organization, display_name, created_at, updated_at, named_at)
				VALUES ('organization/acme/shop', 'acme', 'shop', $1, $1, $1) ON CONFLICT DO NOTHING`, now); err != nil {
				t.Fatal(err)
			}
			if err := tc.handle(&tc.event); (err != nil) != tc.again {
				t.Errorf("err = %v, comes again %t", err, tc.again)
			}
		})
	}
	var answers int
	if err := database.QueryRow(`SELECT count(*) FROM outbox WHERE subject = 'catalyst.erasure.answered.v1'`).Scan(&answers); err != nil || answers != 1 {
		t.Errorf("%d answers, %v", answers, err)
	}
}

// The service serves while the broker is away, and ends when it is told to.
func TestFollowEndsWithoutABroker(t *testing.T) {
	database, _ := testDatabase(t)
	away := &broker{url: "nats://127.0.0.1:1"}
	defer away.Close()
	ctx, stop := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer stop()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		newLeaving(database, clock.System{}, "", deaf{}, nil).follow(ctx, away)
	}()
	select {
	case <-ended:
		if ctx.Err() == nil {
			t.Error("it gave up while the service runs")
		}
	case <-time.After(10 * time.Second):
		t.Error("it did not end")
	}
}
