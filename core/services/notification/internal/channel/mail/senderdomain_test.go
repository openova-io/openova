package mail

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	netmail "net/mail"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/dkim"
	"github.com/openova-io/openova/core/services/notification/internal/dkim/dkimtest"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// products are the callers with a sender domain of their own.
type products struct {
	domains map[string]*dkim.Signer
	err     error
	asked   []string
}

func (p *products) Sender(_ context.Context, callerID, account string) (*dkim.Signer, error) {
	p.asked = append(p.asked, callerID)
	if account != "uid" {
		return nil, p.err
	}
	return p.domains[callerID], p.err
}

func productMessage(callerID string) channel.Message {
	m := message()
	m.CallerID, m.Account, m.CallerName, m.Texts = callerID, "uid", "Acme Shop", productText{}
	return m
}

func sender(t *testing.T, raw string) string {
	t.Helper()
	got, err := netmail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	a, err := got.Header.AddressList("From")
	if err != nil || len(a) != 1 {
		t.Fatalf("From is %v (%v)", a, err)
	}
	return a[0].Address
}

func TestMailLeavesFromTheDomainOfItsOwnProductOnly(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	record, err := dkim.Record(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	known := &products{domains: map[string]*dkim.Signer{
		"organization/acme/shop": {Domain: "shop.example.net", Selector: "s1", Key: key},
	}}
	// The same caller id with a notice of the platform's catalogue: From is a
	// matter of what is sent, not only of who asks.
	platform := productMessage("organization/acme/shop")
	platform.Texts = nil
	for name, tc := range map[string]struct {
		m      channel.Message
		domain string
	}{
		"its product":            {productMessage("organization/acme/shop"), "shop.example.net"},
		"another product":        {productMessage("organization/acme/stall"), ""},
		"a notice of the parent": {platform, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			c, _ := adapter(t, s)
			c.senders = known
			res, err := c.Send(context.Background(), tc.m, rendered())
			if err != nil || res.State != notice.Sent {
				t.Fatalf("%+v, %v", res, err)
			}
			commands, raw, _ := s.seen()
			if envelope := strings.Join(commands, "\n"); !strings.Contains(envelope, "FROM:<"+noticeID+"@"+bounce+">") {
				t.Errorf("the envelope sender is not the service's own: %s", envelope)
			}
			if tc.domain == "" {
				if got := sender(t, raw); got != from || strings.Contains(raw, "DKIM-Signature") {
					t.Errorf("leaves from %s", got)
				}
				return
			}
			if got := sender(t, raw); got != from[:strings.Index(from, "@")+1]+tc.domain {
				t.Errorf("leaves from %s", got)
			}
			// What the mail server got is what was signed, dots at the start of
			// a line and all.
			signed, err := dkimtest.Verify(raw, func(name string) string {
				if name != "s1._domainkey."+tc.domain {
					t.Errorf("the key is looked for at %s", name)
				}
				return record
			})
			if err != nil || signed != tc.domain {
				t.Errorf("signed by %q: %v", signed, err)
			}
		})
	}
}

// Nobody can say which domain is right then: the notice waits.
func TestMailOfAProductWaitsWhileItsDomainCannotBeRead(t *testing.T) {
	s := newServer(t)
	c, _ := adapter(t, s)
	c.senders = &products{err: errors.New("no database")}
	_, err := c.Send(context.Background(), productMessage("organization/acme/shop"), rendered())
	if err == nil || refusedFor(err) != "" {
		t.Errorf("want a temporary failure, got %v", err)
	}
	if commands, _, _ := s.seen(); len(commands) != 0 {
		t.Errorf("the mail server was asked: %v", commands)
	}
}
