package domainoverlap

// A registered domain is announced to the services that wait for it, also when
// the message system is away at the registration.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/openova-io/openova/core/services/domain/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/shared/outbox"
)

type message struct {
	subject, id string
	body        []byte
}

// bus stands for the message system; while it is away it takes nothing.
type bus struct {
	away bool
	sent []message
}

func (b *bus) PublishRaw(_ context.Context, subject, id string, body []byte) error {
	if b.away {
		return errors.New("the bus is away")
	}
	b.sent = append(b.sent, message{subject, id, body})
	return nil
}

// eachPlace runs the test for both requests that register a domain. The own
// domain has one label: a name with a dot would be looked up in the public WHOIS.
func eachPlace(t *testing.T, test func(s *service, domain string)) {
	for name, place := range map[string]struct {
		body, domain string
		call         func(*service) http.HandlerFunc
	}{
		"a free subdomain": {`{"tenant_id":"org-0001","subdomain":"shop","tld":"omani.homes"}`, "shop.omani.homes",
			func(s *service) http.HandlerFunc { return s.RegisterSubdomain }},
		"an own domain": {`{"tenant_id":"org-0001","domain":"shop"}`, "shop",
			func(s *service) http.HandlerFunc { return s.RegisterBYOD }},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(t, nil)
			s.Pool = orgpool.New("omani.homes")
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(place.body))
			claims := jwt.MapClaims{"sub": "admin", "role": "superadmin"}
			w := httptest.NewRecorder()
			place.call(s)(w, r.WithContext(middleware.WithClaims(context.Background(), claims)))
			if w.Code != http.StatusCreated {
				t.Fatalf("the registration answers %d %s", w.Code, w.Body)
			}
			test(s, place.domain)
		})
	}
}

// due is what the relay still has to send.
func (s *service) due() []outbox.Event {
	s.Helper()
	due, err := s.Store.ListDueOutbox(context.Background(), 10)
	if err != nil {
		s.Fatal(err)
	}
	return due
}

func TestARegisteredDomainIsAnnouncedAfterTheBusWasAway(t *testing.T) {
	eachPlace(t, func(s *service, domain string) {
		ctx := context.Background()
		b := &bus{away: true}
		if n, err := (&outbox.Relay{Store: s.Store, Publisher: b, Source: "domain-service"}).Sweep(ctx); err == nil || n != 0 {
			s.Fatalf("a pass while the bus is away sent %d, error %v", n, err)
		}
		if due := s.due(); len(due) != 1 || due[0].Attempts != 1 {
			s.Fatalf("after the failure is due: %+v, want one event with one attempt", due)
		}

		// The bus is back, and the process that took the registration is not: the
		// next one has a relay of its own.
		b.away = false
		relay := &outbox.Relay{Store: s.Store, Publisher: b, Source: "domain-service"}
		for pass, want := range []int{1, 0} {
			if n, err := relay.Sweep(ctx); err != nil || n != want {
				s.Fatalf("pass %d after the bus is back sent %d, %v, want %d", pass+1, n, err, want)
			}
		}
		if len(b.sent) != 1 {
			s.Fatalf("the bus has %d messages, want 1", len(b.sent))
		}

		got := b.sent[0]
		var e events.Event
		if err := json.Unmarshal(got.body, &e); err != nil {
			s.Fatal(err)
		}
		if got.subject != "catalyst.domain.registered" || got.id == "" || e.ID != got.id ||
			e.Type != "domain.registered" || e.Source != "domain-service" || e.TenantID != "org-0001" {
			s.Errorf("on %s with id %q: %s", got.subject, got.id, got.body)
		}
		var announced store.Domain
		if err := json.Unmarshal(e.Data, &announced); err != nil {
			s.Fatal(err)
		}
		if d := s.stored(announced.ID); d == nil || d.Domain != domain || announced.Domain != domain {
			s.Errorf("announced %+v, registered %+v, want %s", announced, d, domain)
		}
	})
}

// failingMark is the store of a relay that ends between the acknowledgement of
// the bus and its mark.
type failingMark struct{ *store.Store }

func (failingMark) MarkOutboxPublished(context.Context, string) error {
	return errors.New("the store is away")
}

// The bus drops a repeated message by its identifier.
func TestAnEventSentTwiceKeepsItsIdentifier(t *testing.T) {
	eachPlace(t, func(s *service, _ string) {
		b := &bus{}
		if _, err := (&outbox.Relay{Store: failingMark{s.Store}, Publisher: b}).Sweep(context.Background()); err == nil {
			s.Fatal("the failed mark was not reported")
		}
		if _, err := (&outbox.Relay{Store: s.Store, Publisher: b}).Sweep(context.Background()); err != nil {
			s.Fatal(err)
		}
		if len(b.sent) != 2 || b.sent[0].id != b.sent[1].id {
			s.Fatalf("sent %+v, want the same event twice", b.sent)
		}
	})
}

// An event the bus can never take would hold up every later one, so it is
// refused together with its domain.
func TestADomainThatCannotBeAnnouncedIsNotRegistered(t *testing.T) {
	s := newService(t, nil)
	d := &store.Domain{TenantID: "org-0001", Domain: strings.Repeat("a", outbox.MaxPayload)}
	if err := s.Store.CreateDomain(context.Background(), d); err == nil {
		t.Error("the domain was registered")
	}
	if kept := s.stored(d.ID); kept != nil {
		t.Error("the domain is stored")
	}
	if n := len(s.due()); n != 0 {
		t.Errorf("%d events are due", n)
	}
}

// The event lies in the document of its domain. When the relay notes that it is
// sent, or that the bus refused it, a change of the domain at the same moment
// stays, and the note too.
func TestTheRelayAndAChangeOfTheDomainKeepEachOther(t *testing.T) {
	ctx := context.Background()
	for name, away := range map[string]bool{"sent": false, "refused": true} {
		t.Run(name, func(t *testing.T) {
			s := newService(t, nil)
			checks, notes, back := 0, 0, 0
			for range rounds {
				checked := s.stored(s.customDomain("org"))
				due := s.due()
				if len(due) != 1 {
					t.Fatalf("%d events are due, want 1", len(due))
				}
				note := func() error { return s.Store.MarkOutboxPublished(ctx, due[0].ID) }
				if away {
					note = func() error { return s.Store.RecordOutboxFailure(ctx, due[0].ID, "the bus is away") }
				}
				atOnce(
					func() {
						if err := note(); err != nil {
							t.Error(err)
						}
					},
					func() {
						if err := s.Store.RecordCheck(ctx, checked, true); err != nil {
							t.Error(err)
						}
					},
				)
				if d := s.stored(checked.ID); d.DNSStatus != "verified" || !d.TLSReady {
					checks++
				}
				left := s.due()
				noted := len(left) == 0
				if away {
					noted = len(left) == 1 && left[0].Attempts == 1
				}
				if !noted {
					notes++
				}

				atOnce(
					func() {
						if err := note(); err != nil {
							t.Error(err)
						}
					},
					func() {
						if err := s.Store.DeleteDomain(ctx, checked.ID); err != nil {
							t.Error(err)
						}
					},
				)
				if s.stored(checked.ID) != nil || len(s.due()) != 0 {
					back++
				}
			}
			if checks > 0 || notes > 0 || back > 0 {
				t.Errorf("of %d rounds, %d lost the check, %d lost the relay's note, %d brought a removed domain back",
					rounds, checks, notes, back)
			}
		})
	}
}
