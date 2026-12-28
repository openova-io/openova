// real_store_test.go — what the outbox and the inbox promise, on the stand-in
// in memory and on a document store. The document store is used when
// PROVISIONING_TEST_MONGO_URI names one (FerretDB on PostgreSQL, as installed);
// each test takes a database of its own there.

package handlers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

const (
	testMongoURI = "PROVISIONING_TEST_MONGO_URI"
	testDatabase = "PROVISIONING_TEST_DATABASE" // set only for the other process
	testNumbers  = "PROVISIONING_TEST_NUMBERS"  // set only for the other process that takes numbers
)

// testStore is one store that several processes (Handlers) share.
type testStore struct {
	process     func(pub *refusingPublisher) *Handler
	backdate    func(t *testing.T, eventID string, by time.Duration)
	backdateJob func(t *testing.T, id string, by time.Duration)
	database    string // of the document store; empty in memory
}

func documentStore(t *testing.T, name string) (*store.Store, *mongo.Database) {
	t.Helper()
	client, err := mongo.Connect(options.Client().ApplyURI(os.Getenv(testMongoURI)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	s := store.New(client, name)
	if err := errors.Join(s.EnsureProvisionIndexes(context.Background()), s.EnsureJobIndexes(context.Background()),
		s.EnsureOutgoingIndexes(context.Background())); err != nil {
		t.Fatal(err)
	}
	return s, client.Database(name)
}

func eachStore(t *testing.T, test func(t *testing.T, s testStore)) {
	t.Run("memory", func(t *testing.T) {
		jobs, provisions := newMemJobs(), newMemProvisions()
		out := withOutbox(&Handler{Jobs: jobs, Provisions: provisions}).Outbox.(*memOutbox)
		test(t, testStore{
			process: func(pub *refusingPublisher) *Handler {
				return &Handler{Jobs: jobs, Provisions: provisions, Outbox: out, Producer: pub}
			},
			backdate: func(_ *testing.T, id string, by time.Duration) {
				out.mu.Lock()
				defer out.mu.Unlock()
				out.incoming[id].ReceivedAt = time.Now().Add(-by)
			},
			backdateJob: func(_ *testing.T, id string, by time.Duration) {
				jobs.mu.Lock()
				defer jobs.mu.Unlock()
				jobs.find(id).UpdatedAt = time.Now().Add(-by)
			},
		})
	})
	t.Run("documents", func(t *testing.T) {
		if os.Getenv(testMongoURI) == "" {
			t.Skip(testMongoURI + " names no document store")
		}
		name := fmt.Sprintf("test_%d", time.Now().UnixNano())
		s, db := documentStore(t, name)
		test(t, testStore{
			database: name,
			process: func(pub *refusingPublisher) *Handler {
				return &Handler{Store: s, Producer: pub}
			},
			backdate: func(t *testing.T, id string, by time.Duration) {
				t.Helper()
				r, err := db.Collection("incoming_events").UpdateByID(context.Background(), id,
					bson.D{{Key: "$set", Value: bson.D{{Key: "received_at", Value: time.Now().Add(-by).UTC()}}}})
				if err != nil || r.MatchedCount != 1 {
					t.Fatalf("backdate %s: %v %+v", id, err, r)
				}
			},
			backdateJob: func(t *testing.T, id string, by time.Duration) {
				t.Helper()
				r, err := db.Collection("jobs").UpdateByID(context.Background(), id,
					bson.D{{Key: "$set", Value: bson.D{{Key: "updated_at", Value: time.Now().Add(-by).UTC()}}}})
				if err != nil || r.MatchedCount != 1 {
					t.Fatalf("backdate the job %s: %v %+v", id, err, r)
				}
			},
		})
	})
}

var errReply = errors.New("the reply is lost")

// flakyOutbox loses writes (lost) or only their replies (unanswered).
type flakyOutbox struct {
	outboxStore
	lost, unanswered int
}

func (f *flakyOutbox) EndIncoming(ctx context.Context, id string, answer *store.Outgoing) error {
	if f.lost > 0 {
		f.lost--
		return errReply
	}
	err := f.outboxStore.EndIncoming(ctx, id, answer)
	if err == nil && f.unanswered > 0 {
		f.unanswered--
		return errReply
	}
	return err
}

type flakyJobs struct {
	jobStore
	unanswered int
}

func (f *flakyJobs) EndJob(ctx context.Context, id string, j *store.Job, out store.Outgoing) error {
	err := f.jobStore.EndJob(ctx, id, j, out)
	if err == nil && f.unanswered > 0 {
		f.unanswered--
		return errReply
	}
	return err
}

// arrivals lists the types in the order a consumer sees them: the broker drops
// a second copy of an event id.
func arrivals(p *refusingPublisher) []string {
	var types []string
	seen := map[string]bool{}
	for _, e := range p.events() {
		if !seen[e.ID] {
			seen[e.ID] = true
			types = append(types, strings.TrimPrefix(e.Type, "provision."))
		}
	}
	return types
}

func incomingEvent(t *testing.T, id, eventType, org string, data any) *events.Event {
	t.Helper()
	e, err := events.NewEvent(eventType, "tenant", org, data)
	if err != nil {
		t.Fatal(err)
	}
	e.ID = id
	return e
}

func createdEvent(t *testing.T, id, org, slug string) *events.Event {
	t.Helper()
	order := orderPayload
	order.ID, order.Slug = org, slug
	return incomingEvent(t, id, "tenant.created", org, order)
}

func deletedEvent(t *testing.T, id, org, slug string) *events.Event {
	t.Helper()
	return incomingEvent(t, id, "tenant.deleted", org, map[string]string{"id": org, "slug": slug})
}

// organizations gives h a catalyst-api that holds the given Organizations.
func organizations(t *testing.T, h *Handler, existing map[string]string) *organizationsFake {
	t.Helper()
	rig, api := organizationsRig(t, startBroker(t), existing)
	h.OrganizationAPI, h.AppsParentDomain, h.SovereignFQDN = rig.OrganizationAPI, rig.AppsParentDomain, rig.SovereignFQDN
	return api
}

func (f *organizationsFake) holder(slug string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exists[slug]
}

func endAJob(t *testing.T, h *Handler, key, event string) {
	t.Helper()
	ctx := context.Background()
	job := day2Fresh(key)
	job.ID = key
	if err := h.jobs().CreateJobIfAbsent(ctx, job); err != nil {
		t.Fatal(err)
	}
	e, err := events.NewEvent(event, "provisioning", "t-1", map[string]string{"job": key})
	h.finishJob(ctx, job, "succeeded", "", e, err)
}

// TestStored_ARemovalThatComesAgainLeavesTheNextOrganization — the name was
// taken again meanwhile. Once with the answer stored and refused by the
// broker, once with the end of the event lost, so that its effect runs again.
func TestStored_ARemovalThatComesAgainLeavesTheNextOrganization(t *testing.T) {
	for name, lost := range map[string]int{"the answer is refused": 0, "the end is lost": 1} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s testStore) {
				ctx, pub := context.Background(), &refusingPublisher{refusals: 1}
				h := s.process(pub)
				h.Outbox = &flakyOutbox{outboxStore: h.outboxStore(), lost: lost}
				api := organizations(t, h, map[string]string{"globex": "org-first"})

				removal := deletedEvent(t, "e-del", "org-first", "globex")
				if err := h.handle(ctx, removal); (err != nil) != (lost > 0) {
					t.Fatalf("first delivery: %v", err)
				}
				if api.holder("globex") != "" {
					t.Fatal("the Organization is not removed")
				}
				if err := h.handle(ctx, createdEvent(t, "e-new", "org-second", "globex")); err != nil {
					t.Fatal(err)
				}
				if err := h.handle(ctx, removal); err != nil {
					t.Fatalf("second delivery: %v", err)
				}
				if got := api.holder("globex"); got != "org-second" {
					t.Errorf("globex belongs to %q, want org-second", got)
				}
				runSender(t, h)
				pub.arrivesOnce(t, "provision.tenant_removed")
			})
		})
	}
}

// TestStored_ACreationThatComesAgainAfterTheRemovalCreatesNothing — the same
// two ways, for the Organization its owner deleted meanwhile.
func TestStored_ACreationThatComesAgainAfterTheRemovalCreatesNothing(t *testing.T) {
	for name, lost := range map[string]int{"the answer is refused": 0, "the end is lost": 1} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s testStore) {
				ctx, pub := context.Background(), &refusingPublisher{refusals: 1}
				h := s.process(pub)
				h.Outbox = &flakyOutbox{outboxStore: h.outboxStore(), lost: lost}
				api := organizations(t, h, nil)

				creation := createdEvent(t, "e-new", "org-new", "globex")
				if err := h.handle(ctx, creation); (err != nil) != (lost > 0) {
					t.Fatalf("first delivery: %v", err)
				}
				if err := h.handle(ctx, deletedEvent(t, "e-del", "org-new", "globex")); err != nil {
					t.Fatal(err)
				}
				if err := h.handle(ctx, creation); err != nil {
					t.Fatalf("second delivery: %v", err)
				}
				if got := api.holder("globex"); got != "" {
					t.Errorf("globex exists again, for %q", got)
				}
				if created, removed, _ := api.counts(); created != 1 || removed != 1 {
					t.Errorf("created %d, removed %d, want 1 and 1", created, removed)
				}
			})
		})
	}
}

// TestStored_AnEventWhoseReplyIsLostLeavesWithoutARestart — the write arrived
// and only its reply did not.
func TestStored_AnEventWhoseReplyIsLostLeavesWithoutARestart(t *testing.T) {
	t.Run("a Job", func(t *testing.T) {
		eachStore(t, func(t *testing.T, s testStore) {
			pub := &refusingPublisher{}
			h := s.process(pub)
			h.Jobs = &flakyJobs{jobStore: h.jobs(), unanswered: 1}
			runSender(t, h)
			endAJob(t, h, "job-1", "provision.app_ready")
			pub.arrivesOnce(t, "provision.app_ready")
		})
	})
	t.Run("an answer", func(t *testing.T) {
		eachStore(t, func(t *testing.T, s testStore) {
			pub := &refusingPublisher{}
			h := s.process(pub)
			h.Outbox = &flakyOutbox{outboxStore: h.outboxStore(), unanswered: 1}
			organizations(t, h, nil)
			runSender(t, h)
			creation := createdEvent(t, "e-new", "org-new", "globex")
			if err := h.handle(context.Background(), creation); err == nil {
				t.Fatal("acknowledged although nothing says that the answer is stored")
			}
			if err := h.handle(context.Background(), creation); err != nil {
				t.Fatal(err)
			}
			pub.arrivesOnce(t, "provision.org_created")
		})
	})
}

// TestStored_TheOtherProcessEndsWithAnUnsentEvent — a rolling update: the new
// process made its first pass before the old one stored its event and ended.
func TestStored_TheOtherProcessEndsWithAnUnsentEvent(t *testing.T) {
	eachStore(t, func(t *testing.T, s testStore) {
		if testing.Short() {
			t.Skip("waits for the sender's pass")
		}
		t.Parallel()
		pub := &refusingPublisher{}
		h := s.process(pub)
		runSender(t, h)
		<-time.After(2 * time.Second)

		stored := func() bool {
			waiting, err := h.outboxStore().ListOutgoing(context.Background(), "")
			return err == nil && len(waiting) == 1
		}
		if s.database == "" {
			endAJob(t, s.process(&refusingPublisher{refusals: 1 << 30}), "job-1", "provision.app_ready")
			if !stored() {
				t.Fatal("the other process stored no event")
			}
		} else {
			old := otherProcess(s.database)
			if err := old.Start(); err != nil {
				t.Fatal(err)
			}
			ok := eventually(30*time.Second, stored)
			_ = old.Process.Kill()
			_ = old.Wait()
			if !ok {
				t.Fatal("the other process stored no event")
			}
		}
		if !eventually(senderIdle+15*time.Second, func() bool { return pub.byType("provision.app_ready") != nil }) {
			t.Fatal("the event of the ended process does not leave")
		}
		pub.arrivesOnce(t, "provision.app_ready")
	})
}

// otherProcess runs TestStored_IsTheOtherProcess on the named database.
func otherProcess(database string) *exec.Cmd {
	c := exec.Command(os.Args[0], "-test.run=^TestStored_IsTheOtherProcess$") // #nosec G204 -- this test binary itself
	c.Env = append(os.Environ(), testDatabase+"="+database)
	return c
}

// takeNumbers records one event of acme after the other, tells each number the
// store gave, and ends when `enough` says so.
func takeNumbers(h *Handler, took func(int64), enough func() bool) error {
	for !enough() {
		err := h.record(context.Background(), &announcement{
			out:   store.Outgoing{Org: "acme"},
			write: func(_ context.Context, out store.Outgoing) error { took(out.Seq); return nil },
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// TestStored_TwoProcessesNeverTakeTheSameNumber — the second process takes
// numbers for the same Organization before, while and after this one does.
func TestStored_TwoProcessesNeverTakeTheSameNumber(t *testing.T) {
	eachStore(t, func(t *testing.T, s testStore) {
		const each = 300
		theirs := make(chan int64, 100*each)
		var stop func()
		if s.database == "" {
			ended, failed := make(chan struct{}), make(chan error, 1)
			go func() {
				defer close(theirs)
				failed <- takeNumbers(s.process(&refusingPublisher{}), func(n int64) { theirs <- n }, func() bool {
					select {
					case <-ended:
						return true
					default:
						return len(theirs) > 50*each // far ahead already
					}
				})
			}()
			stop = func() {
				close(ended)
				if err := <-failed; err != nil {
					t.Errorf("the other process: %v", err)
				}
			}
		} else {
			other := otherProcess(s.database)
			other.Env = append(other.Env, testNumbers+"=1")
			in, inErr := other.StdinPipe()
			out, outErr := other.StdoutPipe()
			if err := errors.Join(inErr, outErr, other.Start()); err != nil {
				t.Fatal(err)
			}
			said := make(chan string, 1)
			go func() {
				defer close(theirs)
				rest := ""
				for lines := bufio.NewScanner(out); lines.Scan(); {
					var n int64
					if _, err := fmt.Sscanf(lines.Text(), "number %d", &n); err == nil {
						theirs <- n
					} else {
						rest += lines.Text() + "\n"
					}
				}
				said <- rest
			}()
			stop = func() {
				_ = in.Close()
				rest := <-said
				if err := other.Wait(); err != nil {
					t.Errorf("the other process: %v\n%s", err, rest)
				}
			}
		}

		var all []int64
		if n, ok := <-theirs; ok { // it is at work
			all = append(all, n)
		}
		var ours []int64
		err := takeNumbers(s.process(&refusingPublisher{}), func(n int64) { ours = append(ours, n) },
			func() bool { return len(ours) == each })
		if err != nil {
			t.Errorf("this process, after %d numbers: %v", len(ours), err)
		}
		stop()
		for n := range theirs {
			all = append(all, n)
		}
		for _, one := range [][]int64{ours, all} {
			if len(one) == 0 || !slices.IsSorted(one) {
				t.Errorf("the numbers of one process do not rise: %v", one)
			}
		}

		all = append(all, ours...)
		slices.Sort(all)
		twice := 0
		for i := 1; i < len(all); i++ {
			if all[i] == all[i-1] {
				twice++
			}
		}
		if twice > 0 {
			t.Errorf("%d of %d numbers were given twice", twice, len(all))
		}
	})
}

// TestStored_IsTheOtherProcess is the second process of the two tests above. It
// takes numbers until its standard input ends, or it stores one event and is
// ended from there.
func TestStored_IsTheOtherProcess(t *testing.T) {
	name := os.Getenv(testDatabase)
	if name == "" {
		t.Skip("runs only as the second process of another test")
	}
	s, _ := documentStore(t, name)
	if os.Getenv(testNumbers) != "" {
		var ended atomic.Bool
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			ended.Store(true)
		}()
		if err := takeNumbers(&Handler{Store: s}, func(n int64) { fmt.Printf("number %d\n", n) }, ended.Load); err != nil {
			t.Fatal(err)
		}
		return
	}
	endAJob(t, &Handler{Store: s, Producer: &refusingPublisher{refusals: 1 << 30}}, "job-1", "provision.app_ready")
	<-time.After(time.Minute)
}

// TestStored_OneOrganizationsEventsLeaveInTheOrderOfTheirWrites — over Jobs, a
// Provision and an answer, from two processes, with the first sends refused.
func TestStored_OneOrganizationsEventsLeaveInTheOrderOfTheirWrites(t *testing.T) {
	eachStore(t, func(t *testing.T, s testStore) {
		ctx, pub := context.Background(), &refusingPublisher{refusals: 6}
		one, two := s.process(pub), s.process(pub)
		organizations(t, two, map[string]string{"globex": "t-1"})

		endAJob(t, one, "job-1", "provision.app_ready")
		endAJob(t, two, "job-2", "provision.app_removed")
		endAJob(t, one, "job-3", "provision.app_ready")
		endAJob(t, one, "job-4", "provision.app_failed")
		if err := two.handle(ctx, deletedEvent(t, "e-del", "t-1", "globex")); err != nil {
			t.Fatal(err)
		}
		runSender(t, one)
		want := []string{"app_ready", "app_removed", "app_ready", "app_failed", "tenant_removed"}
		eventually(30*time.Second, func() bool { return len(arrivals(pub)) == len(want) })
		if got := arrivals(pub); !slices.Equal(got, want) {
			t.Errorf("order %v, want %v", got, want)
		}
		if !eventually(5*time.Second, func() bool {
			left, err := one.outboxStore().ListOutgoing(ctx, "")
			return err == nil && len(left) == 0
		}) {
			t.Error("a sent event is still stored")
		}
	})
}

// TestStored_AnEventPastItsDeliveriesIsGoneOnWith — a removal that catalyst-api
// refuses for longer than the broker delivers ends only when it is done.
func TestStored_AnEventPastItsDeliveriesIsGoneOnWith(t *testing.T) {
	eachStore(t, func(t *testing.T, s testStore) {
		ctx, pub := context.Background(), &refusingPublisher{}
		h := s.process(pub)
		api := organizations(t, h, map[string]string{"globex": "org-first"})
		works := h.OrganizationAPI
		h.OrganizationAPI = &OrganizationAPI{URL: "http://127.0.0.1:1", TokenFile: works.TokenFile}

		removal := deletedEvent(t, "e-del", "org-first", "globex")
		if err := h.handle(ctx, removal); err == nil || errors.Is(err, errResumed) {
			t.Fatalf("a young event: %v, want an error that the broker delivers again", err)
		}
		s.backdate(t, "e-del", Day2GiveUpAfter+time.Hour)
		if err := h.handle(ctx, removal); !errors.Is(err, errResumed) {
			t.Fatalf("an old event: %v, want errResumed", err)
		}
		if err := h.resumeOpen(ctx); err == nil {
			t.Fatal("resumeOpen says that all is done")
		}
		h.OrganizationAPI = works
		if err := h.resumeOpen(ctx); err != nil {
			t.Fatal(err)
		}
		if got := api.holder("globex"); got != "" {
			t.Errorf("globex still belongs to %q", got)
		}
		pub.arrivesOnce(t, "provision.tenant_removed")
		_, _, before := api.counts()
		if err := h.resumeOpen(ctx); err != nil {
			t.Fatal(err)
		}
		if _, _, after := api.counts(); after != before {
			t.Error("the removal ran again after it was done")
		}
	})
}

// TestStored_ACreationWhoseRemovalFailedOnceLeavesNothing — the deletion comes
// to another process during the create, and the delete that makes up for it
// fails once: the next delivery of the creation deletes, and one more finds
// nothing to do.
func TestStored_ACreationWhoseRemovalFailedOnceLeavesNothing(t *testing.T) {
	eachStore(t, func(t *testing.T, s testStore) {
		ctx := context.Background()
		one, two := s.process(&refusingPublisher{}), s.process(&refusingPublisher{})
		api := organizations(t, one, nil)

		var posts, deletes atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && posts.Add(1) == 1:
				if err := two.handle(ctx, deletedEvent(t, "e-del", "org-new", "globex")); err != nil {
					t.Errorf("the deletion: %v", err)
				}
			case r.Method == http.MethodDelete && deletes.Add(1) == 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			api.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		one.OrganizationAPI = &OrganizationAPI{URL: srv.URL, TokenFile: one.OrganizationAPI.TokenFile}
		two.OrganizationAPI = one.OrganizationAPI

		creation := createdEvent(t, "e-new", "org-new", "globex")
		if err := one.handle(ctx, creation); err == nil {
			t.Fatal("the creation is done although its removal failed")
		}
		if err := one.handle(ctx, creation); err != nil {
			t.Fatalf("the second delivery: %v", err)
		}
		if got := api.holder("globex"); got != "" {
			t.Errorf("globex still belongs to %q, whose deletion is done", got)
		}
		_, _, before := api.counts()
		if err := one.handle(ctx, creation); err != nil {
			t.Fatalf("the third delivery: %v", err)
		}
		if _, _, after := api.counts(); after != before {
			t.Error("the third delivery asked catalyst-api again")
		}
	})
}

// TestStored_ARefusedEventHoldsBackTheLaterOnes — the first event of an
// Organization is refused once: none of the later ones leaves before it.
func TestStored_ARefusedEventHoldsBackTheLaterOnes(t *testing.T) {
	eachStore(t, func(t *testing.T, s testStore) {
		ctx := context.Background()
		old := s.process(&refusingPublisher{refusals: 1 << 30})
		if err := old.handle(ctx, incomingEvent(t, "e-1", "order.placed", "t-1",
			map[string]string{"tenant_id": "t-1", "order_id": "o", "subdomain": "Not a name"})); err != nil {
			t.Fatal(err)
		}
		endAJob(t, old, "job-1", "provision.app_ready")
		endAJob(t, old, "job-2", "provision.app_removed")

		pub := &refusingPublisher{refusals: 1}
		h := s.process(pub)
		if err := h.sendAll(ctx); err == nil {
			t.Error("the pass with the refused event says that all is sent")
		}
		if got := arrivals(pub); len(got) != 0 {
			t.Errorf("%v passed the refused event", got)
		}
		if err := h.sendAll(ctx); err != nil {
			t.Fatal(err)
		}
		if got, want := arrivals(pub), []string{"tenant_failed", "app_ready", "app_removed"}; !slices.Equal(got, want) {
			t.Errorf("the events left as %v, want %v", got, want)
		}
	})
}

// oneDelivery is a subscriber that delivers its event, if it has one, once.
type oneDelivery struct {
	event    *events.Event
	returned error
}

func (d *oneDelivery) Subscribe(ctx context.Context, fn func(*events.Event) error) error {
	if d.event != nil {
		d.returned = fn(d.event)
		return nil
	}
	<-ctx.Done()
	return nil
}

func (d *oneDelivery) Close() {}

// TestStored_TheNextProcessGoesOnWithWhatIsLeft — an old removal that still
// fails is acknowledged to the broker. The next process, to which the broker
// delivers nothing, ends that removal and sends the event that was refused.
func TestStored_TheNextProcessGoesOnWithWhatIsLeft(t *testing.T) {
	eachStore(t, func(t *testing.T, s testStore) {
		old := s.process(&refusingPublisher{refusals: 1 << 30})
		api := organizations(t, old, map[string]string{"globex": "org-first"})
		works := old.OrganizationAPI
		old.OrganizationAPI = &OrganizationAPI{URL: "http://127.0.0.1:1", TokenFile: works.TokenFile}
		deliver := func() error {
			d := &oneDelivery{event: deletedEvent(t, "e-del", "org-first", "globex")}
			if err := old.StartConsumer(context.Background(), d); err != nil {
				t.Fatal(err)
			}
			return d.returned
		}
		if deliver() == nil {
			t.Fatal("a young removal that failed is acknowledged")
		}
		s.backdate(t, "e-del", Day2GiveUpAfter+time.Hour)
		if err := deliver(); err != nil {
			t.Errorf("an old removal: %v, want it acknowledged", err)
		}
		endAJob(t, old, "job-1", "provision.app_ready")

		pub := &refusingPublisher{}
		h := s.process(pub)
		h.OrganizationAPI = works
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); h.Run(ctx, &oneDelivery{}) }()
		t.Cleanup(func() { cancel(); <-done })
		if !eventually(10*time.Second, func() bool { return slices.Contains(arrivals(pub), "app_ready") }) {
			t.Error("the refused event never left")
		}
		if !eventually(10*time.Second, func() bool { return slices.Contains(arrivals(pub), "tenant_removed") }) {
			t.Error("the removal was never announced")
		}
		if got := api.holder("globex"); got != "" {
			t.Errorf("globex still belongs to %q", got)
		}
	})
}

// TestStored_AFinishedJobGoesAfterItsTimeUnlessItsEventWaits — a Job that is
// young or has not ended stays too.
func TestStored_AFinishedJobGoesAfterItsTimeUnlessItsEventWaits(t *testing.T) {
	eachStore(t, func(t *testing.T, s testStore) {
		ctx := context.Background()
		sent := s.process(&refusingPublisher{})
		endAJob(t, sent, "old", "provision.app_ready")
		endAJob(t, sent, "young", "provision.app_ready")
		open := day2Fresh("open")
		open.ID = "open"
		if err := sent.jobs().CreateJobIfAbsent(ctx, open); err != nil {
			t.Fatal(err)
		}
		pub := &refusingPublisher{refusals: 1 << 20}
		refused := s.process(pub)
		endAJob(t, refused, "waiting", "provision.app_ready")
		for _, id := range []string{"old", "open", "waiting"} {
			s.backdateJob(t, id, keepJobs+time.Hour)
		}
		s.backdateJob(t, "young", keepJobs-time.Hour)

		left := func() (ids []string) {
			if err := sent.forgetJobs(ctx); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"old", "open", "waiting", "young"} {
				if j, err := sent.jobs().GetJobByIdempotencyKey(ctx, id); err != nil {
					t.Fatal(err)
				} else if j != nil {
					ids = append(ids, id)
				}
			}
			return ids
		}
		if got, want := left(), []string{"open", "waiting", "young"}; !slices.Equal(got, want) {
			t.Fatalf("the jobs that stay: %v, want %v", got, want)
		}
		// Once its event has left, nothing holds the job any more.
		if err := sent.sendAll(ctx); err != nil {
			t.Fatal(err)
		}
		if got, want := left(), []string{"open", "young"}; !slices.Equal(got, want) {
			t.Errorf("the jobs that stay after the event left: %v, want %v", got, want)
		}
	})
}

// TestStored_ARefusalForGoodIsKnownAfterOldJobsAreRemoved — a later order of the
// same Organization asks for it, and without it waits for the product and fails
// as a whole. Any other old failed Job goes, one without a key too.
func TestStored_ARefusalForGoodIsKnownAfterOldJobsAreRemoved(t *testing.T) {
	eachStore(t, func(t *testing.T, s testStore) {
		ctx := context.Background()
		h := s.process(&refusingPublisher{})
		answer := map[string]any{"applications": map[string]any{"refused": []any{
			map[string]any{"name": "stalwart-tenant", "reason": "placement-mode-not-allowed: not allowed"},
		}}}
		if err := h.recordRefusedApplications(ctx, tenantCreatedPayload{ID: "t-1", Slug: "acme"}, answer); err != nil {
			t.Fatal(err)
		}
		create := h.jobs().CreateJobIfAbsent
		if h.Store != nil {
			create = h.Store.CreateJob // CreateJobIfAbsent takes no Job without a key
		}
		for id, key := range map[string]string{"failed": "order-1", "no-key": ""} {
			job := day2Fresh(key)
			job.ID, job.Status = id, "failed"
			if err := create(ctx, job); err != nil {
				t.Fatal(err)
			}
		}
		jobs, err := h.jobs().ListJobsByTenant(ctx, "t-1", 10)
		if err != nil || len(jobs) != 3 {
			t.Fatalf("jobs before: %d, %v, want 3", len(jobs), err)
		}
		for _, j := range jobs {
			s.backdateJob(t, j.ID, keepJobs+time.Hour)
		}

		if err := h.forgetJobs(ctx); err != nil {
			t.Fatal(err)
		}
		waiting, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		sentence, err := h.waitForOrderedApp(waiting, "t-1", "acme", "stalwart-mail", time.Millisecond)
		if err != nil || !strings.Contains(sentence, "cannot be installed") {
			t.Errorf("a later order is told %q, %v; want the sentence of the refusal", sentence, err)
		}
		if jobs, err = h.jobs().ListJobsByTenant(ctx, "t-1", 10); err != nil || len(jobs) != 1 {
			t.Errorf("jobs after: %d, %v, want only the refusal", len(jobs), err)
		}
	})
}

// TestStored_EveryStoredEventIsListedUntilItLeft — an event that is stored
// without its mark would never be sent, and a mark that stays behind its event
// would be read at every pass.
func TestStored_EveryStoredEventIsListedUntilItLeft(t *testing.T) {
	t.Run("documents", func(t *testing.T) {
		if os.Getenv(testMongoURI) == "" {
			t.Skip(testMongoURI + " names no document store")
		}
		ctx := context.Background()
		s, db := documentStore(t, fmt.Sprintf("test_%d", time.Now().UnixNano()))
		seq := int64(0)
		event := func(id string) *store.Outgoing {
			seq++
			return &store.Outgoing{ID: id, Org: "org-1", Seq: seq, Body: []byte("{}")}
		}
		provision := func(id string) *store.Provision {
			return &store.Provision{ID: id, TenantID: id, OrderID: id, Status: "provisioning", OutgoingStart: event(id + "-start")}
		}
		job := func(id string) *store.Job {
			j := day2Fresh(id)
			j.ID, j.TenantID, j.Outgoing = id, id, event(id+"-insert")
			return j
		}
		first, second := provision("p-1"), provision("p-2")
		ended := day2Fresh("j-3")
		ended.ID, ended.TenantID = "j-3", "j-3"
		_, taken := s.TakeIncoming(ctx, store.Incoming{ID: "in-1", Org: "org-1", Type: "tenant.deleted"})
		if err := errors.Join(taken,
			s.CreateProvision(ctx, first), s.CreateProvisionIfAbsent(ctx, second),
			s.EndProvision(ctx, first.ID, first, *event("p-1-end")),
			s.CreateJob(ctx, job("j-1")), s.CreateJobIfAbsent(ctx, job("j-2")),
			s.CreateJobIfAbsent(ctx, ended), s.EndJob(ctx, ended.ID, ended, *event("j-3-end")),
			s.EndIncoming(ctx, "in-1", event("in-1-answer")),
		); err != nil {
			t.Fatal(err)
		}

		waiting, err := s.ListOutgoing(ctx, "org-1")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, p := range waiting {
			ids = append(ids, p.Event.ID)
			if err := s.ClearOutgoing(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		slices.Sort(ids)
		if want := []string{"in-1-answer", "j-1-insert", "j-2-insert", "j-3-end", "p-1-end", "p-1-start", "p-2-start"}; !slices.Equal(ids, want) {
			t.Errorf("the events that wait: %v, want %v", ids, want)
		}
		for _, name := range []string{"provisions", "jobs", "incoming_events"} {
			cursor, err := db.Collection(name).Find(ctx, bson.D{})
			if err != nil {
				t.Fatal(err)
			}
			var records []bson.M
			if err := cursor.All(ctx, &records); err != nil {
				t.Fatal(err)
			}
			for _, r := range records {
				for field := range r {
					if strings.HasSuffix(field, "_waits") {
						t.Errorf("%s %v still has the mark %s", name, r["_id"], field)
					}
				}
			}
		}
	})
}

// TestStored_FinishedJobsDoNotSlowTheListOfWaitingEvents — measured on the
// document store with few and with many finished Jobs. Only the size of the
// step matters: reading every Job takes a hundred times as long with many.
func TestStored_FinishedJobsDoNotSlowTheListOfWaitingEvents(t *testing.T) {
	t.Run("documents", func(t *testing.T) {
		if os.Getenv(testMongoURI) == "" {
			t.Skip(testMongoURI + " names no document store")
		}
		ctx := context.Background()
		s, db := documentStore(t, fmt.Sprintf("test_%d", time.Now().UnixNano()))
		pub := &refusingPublisher{refusals: 1 << 20}
		endAJob(t, &Handler{Store: s, Producer: pub}, "waiting", "provision.app_ready")

		finished := 0
		finish := func(upTo int) {
			for finished < upTo {
				var some []any
				for ; finished < upTo && len(some) < 1000; finished++ {
					j := day2Fresh(fmt.Sprintf("finished-%d", finished))
					j.ID, j.Status, j.UpdatedAt = j.IdempotencyKey, "succeeded", time.Now().UTC()
					some = append(some, j)
				}
				if _, err := db.Collection("jobs").InsertMany(ctx, some); err != nil {
					t.Fatal(err)
				}
			}
		}
		// The fastest of 20 passes: what else runs on the machine only adds.
		measure := func() time.Duration {
			best := time.Hour
			for range 20 {
				start := time.Now()
				waiting, err := s.ListOutgoing(ctx, "")
				best = min(best, time.Since(start))
				if err != nil || len(waiting) != 1 {
					t.Fatalf("%d events wait, want 1 (%v)", len(waiting), err)
				}
			}
			return best
		}
		finish(200)
		few := measure()
		finish(20000)
		many := measure()
		t.Logf("the list takes %v with 200 finished jobs and %v with 20000", few, many)
		if many > 5*few+20*time.Millisecond {
			t.Errorf("the list takes %v with 200 finished jobs and %v with 20000", few, many)
		}
	})
}
