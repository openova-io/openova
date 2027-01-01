package recordoverlap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	provisions "github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// atOnceRounds is how often two processes meet.
const atOnceRounds = 60

// told are the results that were sent about the app: what the owner's mail is
// made of, one mail per event ID.
func (a *appChanges) told() map[string][]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	outcomes := map[string][]string{}
	for _, e := range a.sent {
		if e.Type != "tenant.app_result.v1" {
			continue
		}
		var p events.AppResultPayload
		must(a.t, json.Unmarshal(e.Data, &p))
		if p.AppSlug != a.slug || p.AppID != paidApp || e.TenantID != a.org {
			a.t.Fatalf("the result %s names %+v of %s", e.ID, p, e.TenantID)
		}
		outcomes[e.ID] = append(outcomes[e.ID], p.Outcome)
	}
	return outcomes
}

func (a *appChanges) wantTold(when string, want int) {
	a.t.Helper()
	if told := a.told(); len(told) != want {
		a.t.Fatalf("%s: results %v, want %d", when, told, want)
	}
	if o := read(a.t, a.s, a.org); len(o.AppResults) != 0 {
		a.t.Fatalf("%s: %v still waits on the record", when, o.AppResults)
	}
}

// One install has one end. Its first outcome stays, whatever is said about the
// same install afterwards, and it is told once.
func TestALateOutcomeOfTheSameInstallChangesNothing(t *testing.T) {
	for name, c := range map[string]struct{ first, late, state string }{
		"failed, ready": {"provision.app_failed", "provision.app_ready", "failed"},
		"ready, failed": {"provision.app_ready", "provision.app_failed", ""},
		"ready, ready":  {"provision.app_ready", "provision.app_ready", ""},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAppChanges(t)
			a.install()
			request := a.requested("tenant.app_install_requested")
			first := a.outcome(c.first, request)
			a.deliver(first)
			a.wantTold("after the first outcome", 1)
			version := read(t, a.s, a.org).Version
			a.deliver(a.outcome(c.late, request), first)
			a.want("after the late one", true, c.state)
			a.wantTold("after the late one", 1)
			if v := read(t, a.s, a.org).Version; v != version {
				t.Fatalf("the record was written %d times by outcomes that change nothing", v-version)
			}
		})
	}
}

// Two processes get two different outcomes of one install at once: the record
// says what the owner is told, and he is told once.
func TestTwoOutcomesAtOnceAreOneResult(t *testing.T) {
	a := newAppChanges(t)
	must(t, a.s.EnsureIndexes(t.Context()))
	other := store.New(client, a.dbName)
	for round := range atOnceRounds {
		a.sent = nil
		a.install()
		request := a.requested("tenant.app_install_requested")
		deliver := func(s *store.Store, e *events.Event) func() {
			return func() {
				// The broker delivers again until it is acknowledged.
				c := &handlers.ConsumerHandler{Store: s, Producer: a}
				for n := 0; c.Start(context.Background(), oneByOne{e}) != nil; n++ {
					if n == 100 {
						t.Error("the outcome is never taken")
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
		}
		atOnce(deliver(a.s, a.outcome("provision.app_ready", request)),
			deliver(other, a.outcome("provision.app_failed", request)))
		a.wantTold("after both", 1)
		says := map[string]string{"": "ready", "failed": "failed"}[read(t, a.s, a.org).AppStates[paidApp]]
		for _, outcomes := range a.told() {
			if slices.ContainsFunc(outcomes, func(o string) bool { return o != says }) {
				t.Fatalf("round %d: the record says %s and the owner is told %v", round, says, outcomes)
			}
		}
		a.uninstall()
		a.deliver(a.outcome("provision.app_removed", a.requested("tenant.app_uninstall_requested")))
	}
}

// failingBroker does not take the first `left` events of its type.
type failingBroker struct {
	*appChanges
	eventType string
	left      atomic.Int64
	taken     bool // it took them all the same: only its answer was lost
}

func (b *failingBroker) Publish(ctx context.Context, topic string, e *events.Event) error {
	if e.Type == b.eventType && b.left.Add(-1) >= 0 {
		if b.taken {
			_ = b.appChanges.Publish(ctx, topic, e)
		}
		return errors.New("the broker does not answer")
	}
	return b.appChanges.Publish(ctx, topic, e)
}

// The process ends, or the broker is away, between the write of a result and
// its event. The next delivery sends it: not lost, and never a second one.
func TestAResultThatWasNotSentIsSentOnce(t *testing.T) {
	for name, taken := range map[string]bool{"not taken": false, "only the answer lost": true} {
		t.Run(name, func(t *testing.T) {
			a := newAppChanges(t)
			a.install()
			ready := a.outcome("provision.app_ready", a.requested("tenant.app_install_requested"))
			b := &failingBroker{appChanges: a, eventType: "tenant.app_result.v1", taken: taken}
			b.left.Store(1)
			c := &handlers.ConsumerHandler{Store: a.s, Producer: b}
			if err := c.Start(t.Context(), oneByOne{ready}); err == nil {
				t.Fatal("the outcome was acknowledged although its result was not sent")
			}
			a.want("written although not told", true, "")
			must(t, c.Start(t.Context(), oneByOne{ready}))
			must(t, c.Start(t.Context(), oneByOne{ready}))
			a.wantTold("after the next delivery", 1)
		})
	}
}

// An order that is launched again asks for its installs with a new number, and
// the record has it: what is still said about the first try changes nothing.
func TestALaunchAgainReplacesTheTryBefore(t *testing.T) {
	a := newAppChanges(t)
	o := &store.Tenant{Slug: "ordered", OwnerID: "owner", Status: unpaid, Subdomain: "ordered"}
	must(t, a.s.CreateTenant(t.Context(), o))
	a.org = o.ID
	a.ask(a.h.InternalLaunchTenant, `{"order_id":"order-1","cart":{"apps":["`+paidApp+`"]}}`)
	first := a.requested("tenant.app_install_requested")
	a.deliver(a.outcome("provision.app_failed", first))
	a.want("the first try failed", true, "failed")

	done, err := a.s.EndLaunch(t.Context(), a.org, launched, "", failed, "refused")
	must(t, err)
	again, err := a.s.LaunchTenant(t.Context(), a.org, failed, launched, "2", store.Commerce{})
	must(t, err)
	if !done || again == nil {
		t.Fatal("the order was not launched again")
	}
	n := again.LaunchAppRequest()
	if got := read(t, a.s, a.org); got.AppRequests[paidApp] != n || n <= got.AppEnded[paidApp] {
		t.Fatalf("the record has the numbers %v and the end %v, want %d", got.AppRequests, got.AppEnded, n)
	}
	a.deliver(a.outcome("provision.app_removed", first), a.outcome("provision.app_ready", first))
	a.want("after late outcomes of the first try", true, "failed")
	a.wantTold("after late outcomes of the first try", 1)

	number, err := json.Marshal(map[string]int64{"app_request": n})
	must(t, err)
	a.deliver(a.outcome("provision.app_ready", &events.Event{Data: number}))
	a.want("after the second try", true, "")
	a.wantTold("after the second try", 2)
}

// The install of a day-2 request got lost on the way: it ends by itself, tells
// nobody anything, and the next one works.
func TestARequestThatGotLost(t *testing.T) {
	a := newAppChanges(t)
	_, err := a.s.UpdateTenant(t.Context(), a.org, func(o *store.Tenant) error {
		o.BeginAppRequest("installing", paidApp)
		return nil
	})
	must(t, err)
	a.undoTimePasses()
	a.want("after its time", false, "")
	a.wantTold("after its time", 0)
	a.install()
	a.deliver(a.outcome("provision.app_ready", a.requested("tenant.app_install_requested")))
	a.want("after the next one", true, "")
	a.wantTold("after the next one", 1)
}

// The list of installs of an order got lost on the way, after the Organization
// was announced: the launch stays, billing is told, and its next offers send the
// list with the same keys and number.
func TestAListOfInstallsThatGotLost(t *testing.T) {
	a := newAppChanges(t)
	var ahead atomic.Int64
	a.s.SetClock(func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) })
	o := &store.Tenant{Slug: "ordered", OwnerID: "owner", Status: unpaid, Subdomain: "ordered"}
	must(t, a.s.CreateTenant(t.Context(), o))
	a.org = o.ID
	b := &failingBroker{appChanges: a, eventType: "tenant.app_install_requested"}
	b.left.Store(1)
	a.h.Producer = b
	offer := func() {
		a.ask(a.h.InternalLaunchTenant, `{"order_id":"order-1","cart":{"apps":["`+paidApp+`"]}}`)
	}
	offer()
	before := read(t, a.s, a.org)
	if before.Status != launched || before.AnnounceBy == nil {
		t.Fatalf("status %q, due %v, want the launch with its announcement still due", before.Status, before.AnnounceBy)
	}
	offer()
	ahead.Store(int64(2 * store.AnnounceLimit))
	offer()
	request := a.requested("tenant.app_install_requested")
	var asked struct {
		AppRequest int64 `json:"app_request"`
	}
	must(t, json.Unmarshal(request.Data, &asked))
	after := read(t, a.s, a.org)
	if after.AnnounceBy != nil || asked.AppRequest != before.LaunchAppRequest() {
		t.Fatalf("still due %v, number %d, want the number %d of the launch", after.AnnounceBy, asked.AppRequest, before.LaunchAppRequest())
	}
	a.deliver(a.outcome("provision.app_ready", request))
	a.want("after the install", true, "")
	a.wantTold("after the install", 1)
}

// aJob is a Job whose change is committed and whose wait runs.
func aJob(t *testing.T, st *provisions.Store, id string) *provisions.Job {
	t.Helper()
	j := &provisions.Job{ID: id, IdempotencyKey: id, Status: "running", AppRequest: 7,
		Steps: []provisions.JobStep{{Status: "completed"}, {Status: "running"}}}
	must(t, st.CreateJob(t.Context(), j))
	j, err := st.GetJob(t.Context(), id)
	must(t, err)
	return j
}

// Two workers that want one Job at once: one gets it, and nothing of the claim
// stays.
func TestTwoWorkersTakeOneJobOnce(t *testing.T) {
	db := newDatabase(t)
	stores := [2]*provisions.Store{provisions.New(client, db), provisions.New(client, db)}
	for name, take := range map[string]func(*provisions.Store, *provisions.Job) (bool, error){
		"claim": func(st *provisions.Store, j *provisions.Job) (bool, error) {
			return st.ClaimJob(context.Background(), j.ID, j.UpdatedAt)
		},
		"take over": func(st *provisions.Store, j *provisions.Job) (bool, error) {
			got, err := st.TakeAbandonedJob(context.Background(), j.UpdatedAt.Add(time.Millisecond))
			return got != nil && got.ID == j.ID, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			for range atOnceRounds {
				id := name + time.Now().Format(time.RFC3339Nano)
				j := aJob(t, stores[0], id)
				var got atomic.Int64
				worker := func(st *provisions.Store) func() {
					return func() {
						taken, err := take(st, j)
						if err != nil {
							t.Error(err)
						}
						if taken {
							got.Add(1)
						}
					}
				}
				atOnce(worker(stores[0]), worker(stores[1]), worker(stores[0]), worker(stores[1]))
				if got.Load() != 1 {
					t.Fatalf("%d workers have the Job, want 1", got.Load())
				}
				j.Status = "succeeded" // the next round has a Job of its own
				must(t, stores[0].UpdateJob(t.Context(), j.ID, j))
			}
		})
	}
}

// A worker that ended between its claim and its write does not keep the Job.
func TestTheClaimOfAnEndedWorkerGivesWay(t *testing.T) {
	db := newDatabase(t)
	st := provisions.New(client, db)
	j := aJob(t, st, "job")
	turn, rows := fmt.Sprintf("job|%d", j.UpdatedAt.UnixMilli()), client.Database(db).Collection("job_claims")
	for n, at := range []time.Time{time.Now().Add(-time.Hour), time.Now()} {
		_, err := rows.InsertOne(t.Context(), map[string]any{"_id": fmt.Sprintf("%s|%d", turn, n), "turn": turn, "at": at})
		must(t, err)
	}
	if taken, err := st.ClaimJob(t.Context(), j.ID, j.UpdatedAt); err != nil || taken {
		t.Fatalf("taken %v, %v while another worker is at its write", taken, err)
	}
	_, err := rows.DeleteOne(t.Context(), map[string]any{"_id": turn + "|1"})
	must(t, err)
	if taken, err := st.ClaimJob(t.Context(), j.ID, j.UpdatedAt); err != nil || !taken {
		t.Fatalf("taken %v, %v after the worker ended, want the Job", taken, err)
	}
	if n := claims(t, db); n != 0 {
		t.Fatalf("%d claims stay", n)
	}
}

// Two workers end one Job at once, in different ways: it has the end of one of
// them, whole, and nothing that comes later changes it.
func TestAJobEndsOnce(t *testing.T) {
	db := newDatabase(t)
	one, other := provisions.New(client, db), provisions.New(client, db)
	for range atOnceRounds {
		j := aJob(t, one, time.Now().Format(time.RFC3339Nano))
		end := func(st *provisions.Store, status string) func() {
			return func() {
				mine := *j
				mine.Status = status
				mine.Steps = []provisions.JobStep{{Status: "completed"}, {Status: status}}
				if err := st.UpdateJob(context.Background(), j.ID, &mine); err != nil {
					t.Error(err)
				}
			}
		}
		read := func() *provisions.Job {
			got, err := one.GetJob(t.Context(), j.ID)
			must(t, err)
			return got
		}
		atOnce(end(one, "succeeded"), end(other, "failed"))
		first := read()
		if first.Status == "running" || first.Steps[1].Status != first.Status {
			t.Fatalf("the Job says %q and its step %q", first.Status, first.Steps[1].Status)
		}
		end(one, "succeeded")()
		end(other, "failed")()
		must(t, one.UpdateJobStep(t.Context(), j.ID, 1, provisions.JobStep{Status: "running"}))
		if got := read(); got.Status != first.Status || got.Steps[1].Status != first.Status || !got.UpdatedAt.Equal(first.UpdatedAt) {
			t.Fatalf("the ended Job %+v became %+v", first, got)
		}
	}
	if n := claims(t, db); n != 0 {
		t.Fatalf("%d claims stay", n)
	}
}

func claims(t *testing.T, db string) int64 {
	t.Helper()
	n, err := client.Database(db).Collection("job_claims").CountDocuments(t.Context(), map[string]any{})
	must(t, err)
	return n
}
