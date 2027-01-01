package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	netmail "net/mail"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel/mail"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/dkim/dkimtest"
	"github.com/openova-io/openova/core/services/notification/internal/product"
	"github.com/openova-io/openova/core/services/notification/internal/senderdomain"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

type noDNS struct{}

func (noDNS) LookupTXT(_ context.Context, name string) ([]string, error) {
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

type zone struct {
	mu  sync.Mutex
	txt map[string]string
}

func (z *zone) LookupTXT(ctx context.Context, name string) ([]string, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if value, ok := z.txt[strings.TrimSuffix(name, ".")]; ok {
		return []string{value}, nil
	}
	return noDNS{}.LookupTXT(ctx, name)
}

func testDomains(database *sql.DB, dns senderdomain.DNS) *senderdomain.Registry {
	return senderdomain.New(database, product.NewPostgres(database, clock.System{}), testVault{}, dns, clock.System{}, nil)
}

// The whole way of a sender domain: a product names it, its notices leave from
// the environment until the records are published, then from the domain with a
// signature that the published key confirms; the product beside it stays with
// the environment's sender.
func TestAProductSendsFromItsOwnDomain(t *testing.T) {
	texts, err := catalogue.New()
	if err != nil {
		t.Fatal(err)
	}
	database, dsn := testDatabase(t)
	signals, err := store.Listen(func() (string, error) { return dsn, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = signals.Close() })
	box, system, dns := newMailbox(t), clock.System{}, &zone{txt: map[string]string{}}
	domains := testDomains(database, dns)
	login := writeFiles(t, map[string]string{"user": "no-reply@example.org", "password": secret})
	l := listen(t)
	start(t, newService(database, parts{
		Callers: testCallers{}, Registry: caller.NewPostgres(database, system), Quota: openQuota{}, Catalogue: texts, Vault: testVault{},
		Channels: newChannels(config{Mode: modeOwn, Mail: mail.Config{
			Host: "127.0.0.1", Port: box.port, From: netmail.Address{Address: "no-reply@example.org"}, BounceDomain: "example.org",
			UserFile: filepath.Join(login, "user"), PasswordFile: filepath.Join(login, "password"),
		}}, texts, domains, system),
		Domains: domains, Events: testEvents{}, Signals: signals, Clock: system,
	}), l)

	base := "http://" + l.Addr().String()
	for _, bearer := range []string{"shop", "stall"} {
		if status, answer := call(t, http.MethodPut, base+"/v1/notice-types/welcome", bearer, "",
			`{"defaultLanguage":"en","texts":{"en":{"subject":"Welcome","text":"Hello"}}}`); status != http.StatusNoContent {
			t.Fatalf("%d %s", status, answer)
		}
	}
	// sent returns the mail that one notice of this product makes.
	sent := func(bearer string) string {
		t.Helper()
		key, err := store.NewID(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		status, answer := call(t, http.MethodPost, base+"/v1/notices", bearer, key,
			`{"notice":"welcome","to":{"mail":"owner@example.org"},"language":"en"}`)
		if status/100 != 2 || !strings.Contains(answer, `"sent"`) {
			t.Fatalf("%d %s", status, answer)
		}
		box.mu.Lock()
		defer box.mu.Unlock()
		return strings.ReplaceAll("\r\n"+box.text[len(box.text)-1], "\r\n.", "\r\n")[2:]
	}
	leavesFrom := func(raw, address string) {
		t.Helper()
		m, err := netmail.ReadMessage(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if from := m.Header.Get("From"); !strings.HasSuffix(from, "<"+address+">") {
			t.Errorf("the mail leaves from %s, want %s", from, address)
		}
	}

	status, answer := call(t, http.MethodPut, base+"/v1/sender-domain", "shop", "", `{"domain":"mail.example.com"}`)
	var named senderdomain.Status
	if err := json.Unmarshal([]byte(answer), &named); err != nil || status != http.StatusOK || named.State != senderdomain.Pending || len(named.Records) != 2 {
		t.Fatalf("%d %s", status, answer)
	}
	leavesFrom(sent("shop"), "no-reply@example.org")

	dns.mu.Lock()
	for _, r := range named.Records {
		dns.txt[r.Name] = r.Value
	}
	dns.mu.Unlock()
	// The pause between two checks is over for this test.
	if _, err := database.Exec(`UPDATE sender_domains SET claimed_at = claimed_at - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, base+"/v1/sender-domain", "shop", `"state":"verified"`)

	raw := sent("shop")
	leavesFrom(raw, "no-reply@mail.example.com")
	domain, err := dkimtest.Verify(raw, func(name string) string {
		dns.mu.Lock()
		defer dns.mu.Unlock()
		return dns.txt[name]
	})
	if err != nil || domain != "mail.example.com" {
		t.Errorf("signed by %q: %v", domain, err)
	}
	leavesFrom(sent("stall"), "no-reply@example.org")

	// The next key: the mail is signed with the one in use until its record was
	// there for a while, then with the next, and each signature is confirmed.
	pass := func(interval string) {
		t.Helper()
		if _, err := database.Exec(`UPDATE sender_domains SET claimed_at = claimed_at - $1::interval, next_seen_at = next_seen_at - $1::interval`, interval); err != nil {
			t.Fatal(err)
		}
	}
	confirmed := func(want string) {
		t.Helper()
		raw := sent("shop")
		if !strings.Contains(raw, "s="+want) {
			t.Errorf("not signed with %s", want)
		}
		if domain, err := dkimtest.Verify(raw, func(name string) string {
			dns.mu.Lock()
			defer dns.mu.Unlock()
			return dns.txt[name]
		}); err != nil || domain != "mail.example.com" {
			t.Errorf("signed by %q: %v", domain, err)
		}
	}
	selector := func(r senderdomain.Record) string { s, _, _ := strings.Cut(r.Name, "."); return s }
	// The pause between two new keys of an Organization is 10 seconds.
	waitUntil := time.Now().Add(20 * time.Second)
	for status = 0; status != http.StatusOK && time.Now().Before(waitUntil); time.Sleep(200 * time.Millisecond) {
		status, answer = call(t, http.MethodPut, base+"/v1/sender-domain/next-key", "shop", "", "")
	}
	var asked senderdomain.Status
	if err := json.Unmarshal([]byte(answer), &asked); err != nil || asked.NextKey == nil {
		t.Fatalf("%d %s", status, answer)
	}
	old, next := selector(named.Records[0]), selector(asked.NextKey.Record)
	confirmed(old)
	dns.mu.Lock()
	dns.txt[asked.NextKey.Record.Name] = asked.NextKey.Record.Value
	dns.mu.Unlock()
	pass("1 minute")
	waitFor(t, base+"/v1/sender-domain", "shop", `"nextKey":{`)
	confirmed(old)
	pass("11 minutes")
	waitFor(t, base+"/v1/sender-domain", "shop", `"oldKey":{`)
	confirmed(next)

	// A later Organization takes the name before the deletion is told.
	if status, answer := call(t, http.MethodGet, base+"/v1/sender-domain", "later shop", "", ""); status != http.StatusNotFound {
		t.Errorf("%d %s", status, answer)
	}
	leavesFrom(sent("later shop"), "no-reply@example.org")
	confirmed(next)
}
