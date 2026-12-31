// Package domainoverlap runs the domain service against the document database
// it is deployed with, FerretDB on PostgreSQL, and lets changes of one domain
// overlap. A stand-in in memory cannot show what this is about: how that
// database behaves when two changes meet.
//
// It is a module of its own, so that the database does not become a dependency
// of the service.
package domainoverlap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FerretDB/FerretDB/ferretdb"
	"github.com/golang-jwt/jwt/v5"
	"github.com/openova-io/openova/core/services/domain/handlers"
	"github.com/openova-io/openova/core/services/domain/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	dsnVariable = "DOMAIN_OVERLAP_TEST_DSN"

	// rounds is how often each test lets the changes meet.
	rounds = 300

	target = "target.example.com"
)

var (
	client *mongo.Client // nil without the variable
	dbSeq  atomic.Int64

	// onCommand, when set, is told the name of each command as it is sent.
	onCommand atomic.Pointer[func(name string)]
)

func TestMain(m *testing.M) {
	dsn := os.Getenv(dsnVariable)
	if dsn == "" {
		os.Exit(m.Run()) // every test skips
	}
	ctx, cancel := context.WithCancel(context.Background())
	f, err := ferretdb.New(&ferretdb.Config{
		Listener:      ferretdb.ListenerConfig{TCP: "127.0.0.1:0"},
		Handler:       "postgresql",
		PostgreSQLURL: dsn,
	})
	if err != nil {
		fmt.Println("the document database does not start:", err)
		os.Exit(1)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = f.Run(ctx)
	}()
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if f := onCommand.Load(); f != nil {
			(*f)(e.CommandName)
		}
	}}
	if client, err = mongo.Connect(options.Client().ApplyURI(f.MongoDBURI()).SetMonitor(monitor)); err != nil {
		fmt.Println("no connection to the document database:", err)
		os.Exit(1)
	}
	code := m.Run()
	cancel()
	<-ended
	os.Exit(code)
}

// service is the domain service of one test, with an empty database and a DNS
// that the test answers for.
type service struct {
	*testing.T
	handlers.Handler
}

func newService(t *testing.T, dns func(host string) (string, error)) *service {
	t.Helper()
	if client == nil {
		t.Skip(dsnVariable + " is not set")
	}
	return &service{T: t, Handler: handlers.Handler{
		Store:       store.New(client, fmt.Sprintf("overlap%d", dbSeq.Add(1))),
		CNAMETarget: target,
		LookupCNAME: dns,
	}}
}

// customDomain registers a customer's own domain.
func (s *service) customDomain(tenantID string) string {
	s.Helper()
	d := &store.Domain{TenantID: tenantID, Domain: "shop.example.org", Type: "byod", DNSStatus: "pending"}
	if err := s.Store.CreateDomain(context.Background(), d); err != nil {
		s.Fatal(err)
	}
	return d.ID
}

// stored is the record as the customer sees it; nil when it is removed.
func (s *service) stored(id string) *store.Domain {
	s.Helper()
	d, err := s.Store.GetDomain(context.Background(), id)
	if err != nil {
		s.Fatal(err)
	}
	return d
}

func request(ctx context.Context, method, id string) *http.Request {
	r := httptest.NewRequest(method, "/", nil)
	r.SetPathValue("id", id)
	claims := jwt.MapClaims{"sub": "admin", "role": "superadmin"}
	return r.WithContext(middleware.WithClaims(ctx, claims))
}

// check is POST /domain/verify/{id}: the code, and the status it tells.
func (s *service) check(ctx context.Context, id string) (code int, status string) {
	w := httptest.NewRecorder()
	s.VerifyDNS(w, request(ctx, http.MethodPost, id))
	var told struct {
		DNSStatus string `json:"dns_status"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &told)
	return w.Code, told.DNSStatus
}

// remove is DELETE /domain/domains/{id}.
func (s *service) remove(ctx context.Context, id string) int {
	w := httptest.NewRecorder()
	s.DeleteDomain(w, request(ctx, http.MethodDelete, id))
	return w.Code
}

// atOnce runs the changes at the same time and returns when all have ended.
func atOnce(changes ...func()) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, change := range changes {
		wg.Go(func() {
			<-start
			change()
		})
	}
	close(start)
	wg.Wait()
}

// heldDNS holds the first lookup until answer is closed. That lookup then says
// that the name does not exist; every other one finds the right target.
type heldDNS struct {
	asked, answer chan struct{}
	meet          bool // the second lookup closes answer, so that both end together
	lookups       atomic.Int64
}

func newHeldDNS() *heldDNS {
	return &heldDNS{asked: make(chan struct{}), answer: make(chan struct{})}
}

func (d *heldDNS) lookup(string) (string, error) {
	if n := d.lookups.Add(1); n > 1 {
		if n == 2 && d.meet {
			close(d.answer)
		}
		return target + ".", nil
	}
	close(d.asked)
	<-d.answer
	return "", errors.New("no such host")
}

// A check that waits long for its DNS answer must not undo what a check that
// began later has found.
func TestASlowCheckDoesNotUndoANewerOne(t *testing.T) {
	dns := newHeldDNS()
	s := newService(t, dns.lookup)
	id := s.customDomain("org")

	var slowCode int
	var slowStatus string
	atOnce(
		func() { slowCode, slowStatus = s.check(context.Background(), id) },
		func() {
			<-dns.asked
			if code, status := s.check(context.Background(), id); code != http.StatusOK || status != "verified" {
				t.Errorf("the newer check: %d %q", code, status)
			}
			close(dns.answer)
		},
	)
	if d := s.stored(id); d.DNSStatus != "verified" || !d.TLSReady {
		t.Errorf("the record says %q, TLS ready %v: the slow check undid the newer one", d.DNSStatus, d.TLSReady)
	}
	if slowCode != http.StatusOK || slowStatus != "verified" {
		t.Errorf("the slow check told its caller %d %q, which is not what the record says", slowCode, slowStatus)
	}
}

// A check of a domain that was removed meanwhile must say so and leave nothing.
func TestACheckDoesNotAnswerForARemovedDomain(t *testing.T) {
	dns := newHeldDNS()
	s := newService(t, dns.lookup)
	id := s.customDomain("org")

	atOnce(
		func() {
			if code, status := s.check(context.Background(), id); code != http.StatusNotFound {
				t.Errorf("the check of a removed domain answers %d %q", code, status)
			}
		},
		func() {
			<-dns.asked
			if code := s.remove(context.Background(), id); code != http.StatusNoContent {
				t.Errorf("the removal answers %d", code)
			}
			close(dns.answer)
		},
	)
	if d := s.stored(id); d != nil {
		t.Errorf("the removed domain is back: %+v", d)
	}
}

// A check whose result cannot be saved must not be answered as a good one.
func TestACheckThatCannotBeSavedFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newService(t, func(string) (string, error) {
		cancel() // the database takes no write of this request any more
		return target, nil
	})
	id := s.customDomain("org")
	if code, status := s.check(ctx, id); code != http.StatusInternalServerError {
		t.Errorf("a check that was not saved answers %d %q", code, status)
	}
	if d := s.stored(id); d.DNSStatus != "pending" {
		t.Errorf("the record says %q", d.DNSStatus)
	}
}

// The customer closes the page at the moment the change is written. The database
// may finish a write that nobody waits for any more, so the change must keep its
// turn until the write has ended, and not hand it to the next change before.
func TestAChangeThatHasBegunIsFinished(t *testing.T) {
	s := newService(t, func(string) (string, error) { return target, nil })
	during := func(command string, change func(ctx context.Context) int) int {
		ctx, leave := context.WithCancel(context.Background())
		defer leave()
		sent := false
		f := func(name string) {
			if name == command {
				sent = true
				leave()
			}
		}
		onCommand.Store(&f)
		defer onCommand.Store(nil)
		code := change(ctx)
		if !sent {
			t.Fatalf("no command %q was sent", command)
		}
		return code
	}

	id := s.customDomain("org")
	code := during("update", func(ctx context.Context) int { code, _ := s.check(ctx, id); return code })
	if d := s.stored(id); code != http.StatusOK || d.DNSStatus != "verified" {
		t.Errorf("the check answers %d and the record says %q", code, d.DNSStatus)
	}
	code = during("delete", func(ctx context.Context) int { return s.remove(ctx, id) })
	if d := s.stored(id); code != http.StatusNoContent || d != nil {
		t.Errorf("the removal answers %d and the record is %+v", code, d)
	}
}

// The customer corrects the DNS and checks again while an older check still
// runs, and both get their answers at the same moment. Whichever of the two
// writes first, the record ends with what the newer one found.
func TestTwoChecksAtTheSameMomentLeaveTheNewestResult(t *testing.T) {
	s := newService(t, nil)
	older, refused := 0, 0
	for range rounds {
		dns := newHeldDNS()
		dns.meet = true
		s.LookupCNAME = dns.lookup
		id := s.customDomain("org")
		var codes [2]int
		atOnce(
			func() { codes[0], _ = s.check(context.Background(), id) },
			func() {
				<-dns.asked
				codes[1], _ = s.check(context.Background(), id)
			},
		)
		if d := s.stored(id); d.DNSStatus != "verified" || !d.TLSReady {
			older++
		}
		if codes != [2]int{http.StatusOK, http.StatusOK} {
			refused++
		}
	}
	if older > 0 || refused > 0 {
		t.Errorf("of %d rounds, %d left an older result and %d refused a check", rounds, older, refused)
	}
}

// Two results that were decided on the same record: one is written, the other
// is told that the record changed. Never are both told that they are written.
func TestOneRecordTakesOneResult(t *testing.T) {
	s := newService(t, nil)
	both, wrong := 0, 0
	for range rounds {
		read := s.stored(s.customDomain("org"))
		var good, bad error // what the two writers are told
		atOnce(
			func() { good = s.Store.RecordCheck(context.Background(), read, true) },
			func() { bad = s.Store.RecordCheck(context.Background(), read, false) },
		)
		switch {
		case good == nil && bad == nil:
			both++
		case good == nil && errors.Is(bad, store.ErrDomainChanged):
			if s.stored(read.ID).DNSStatus != "verified" {
				wrong++
			}
		case bad == nil && errors.Is(good, store.ErrDomainChanged):
			if s.stored(read.ID).DNSStatus != "failed" {
				wrong++
			}
		default:
			t.Fatalf("unexpected errors: %v and %v", good, bad)
		}
	}
	if both > 0 || wrong > 0 {
		t.Errorf("of %d rounds, %d wrote both results over each other and %d kept the refused one", rounds, both, wrong)
	}
}

// Both ways to remove a domain, by the customer and with the Organization,
// against a check at the same moment.
func TestARemovedDomainStaysRemoved(t *testing.T) {
	found := func(string) (string, error) { return target, nil }
	for name, removal := range map[string]func(s *service, tenantID, id string) error{
		"by the customer": func(s *service, _, id string) error {
			if code := s.remove(context.Background(), id); code != http.StatusNoContent {
				return fmt.Errorf("the removal answers %d", code)
			}
			return nil
		},
		"with the Organization": func(s *service, tenantID, _ string) error {
			n, err := s.Store.DeleteDomainsByTenant(context.Background(), tenantID)
			if err == nil && n != 2 {
				err = fmt.Errorf("%d of 2 domains were removed", n)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(t, found)
			back, checked, gone := 0, 0, 0
			for round := range rounds {
				tenantID := fmt.Sprintf("org%d", round)
				id := s.customDomain(tenantID)
				s.customDomain(tenantID)
				other := s.customDomain("another")
				var code int
				var err error
				atOnce(
					func() { code, _ = s.check(context.Background(), id) },
					func() { err = removal(s, tenantID, id) },
				)
				if err != nil {
					t.Fatal(err)
				}
				switch code {
				case http.StatusOK:
					checked++
				case http.StatusNotFound:
					gone++
				default:
					t.Fatalf("the check answers %d", code)
				}
				if s.stored(id) != nil {
					back++
				}
				if s.stored(other) == nil {
					t.Fatal("the removal took another Organization's domain")
				}
			}
			t.Logf("%d checks came before the removal, %d after it", checked, gone)
			if back > 0 {
				t.Errorf("in %d of %d rounds the removed domain came back", back, rounds)
			}
		})
	}
}
