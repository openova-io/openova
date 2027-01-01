package main

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

// The whole way of a product: its own service account registers a type and a
// name, sends, and another service account cannot send the same.
func TestAProductSendsItsOwnNotice(t *testing.T) {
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
	out := &outlet{name: "mail"}
	s := newService(database, parts{
		Callers: testCallers{}, Registry: caller.NewPostgres(database, clock.System{}), Quota: openQuota{},
		Domains:   testDomains(database, noDNS{}),
		Catalogue: texts, Vault: testVault{}, Channels: []channel.Channel{out}, Events: testEvents{}, Signals: signals, Clock: clock.System{},
	})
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
	for path, body := range map[string]string{
		"/v1/notice-types/welcome": `{"defaultLanguage":"en","values":{"name":{"type":"string","pattern":"[A-Za-z]+"}},
			"texts":{"en":{"subject":"Welcome to {{caller}}","text":"Hello {{name}}"}}}`,
		"/v1/caller": `{"displayName":"Acme Shop"}`,
	} {
		if status, answer := call(t, http.MethodPut, base+path, "shop", "", body); status != http.StatusNoContent {
			t.Fatalf("%s: %d %s", path, status, answer)
		}
	}
	const body = `{"notice":"welcome","to":{"mail":"owner@example.org"},"language":"en","values":{"name":"Ann"}}`
	key := func() string {
		t.Helper()
		id, err := store.NewID(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if status, answer := call(t, http.MethodPost, base+"/v1/notices", "shop", key(), body); status/100 != 2 || !strings.Contains(answer, `"sent"`) {
		t.Fatalf("%d %s", status, answer)
	}
	if status, answer := call(t, http.MethodPost, base+"/v1/notices", "stall", key(), body); status != http.StatusUnprocessableEntity || !strings.Contains(answer, "unknown-notice") {
		t.Errorf("another service account of the Organization: %d %s", status, answer)
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	if len(out.sent) != 1 || out.sent[0].CallerName != "Acme Shop" || out.sent[0].Texts == nil {
		t.Fatalf("%d messages sent, or without the caller's name and texts", len(out.sent))
	}
	page, err := out.sent[0].Texts.Render("mail", out.sent[0])
	if err != nil || page.Subject != "Welcome to Acme Shop" || !strings.HasPrefix(page.Text, "Hello Ann") {
		t.Errorf("%q %q, %v", page.Subject, page.Text, err)
	}
}
