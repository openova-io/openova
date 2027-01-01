// replaced_request_test.go: a request that comes again after a later one for
// the same application asks catalyst-api for nothing.

package handlers

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

var (
	busy = answer{http.StatusServiceUnavailable, `{"error":"intent-not-ready"}`}
	done = answer{http.StatusOK, `{}`}
)

// ask delivers one numbered request, as runInstallJob and runUninstallJob do.
func (r *day2Rig) ask(op, app string, n int64, deps ...string) error {
	data := appChangeData{TenantID: "t-1", TenantSlug: "acme", AppSlug: app, AppID: "id-" + app, AppRequest: n, IdempotencyKey: requestKey(n)}
	fresh := r.h.newUninstallJob(context.Background(), data, nil, nil)
	if op == "install" {
		data.DeploySlugs = append([]string{app}, deps...)
		fresh = r.h.newInstallJob(context.Background(), data)
	}
	return r.h.runDay2Job(context.Background(), data, op, fresh, day2Outcome(data, op), func(*store.Job) { r.tails++ })
}

func requestKey(n int64) string { return "request-" + string(rune('a'+n)) }

func (r *day2Rig) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for _, c := range r.api.calls() {
		got = append(got, c.method)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("catalyst-api was asked %v, want %v", got, want)
	}
}

func (r *day2Rig) wantReplaced(t *testing.T, n int64) {
	t.Helper()
	if j := r.jobs.get(requestKey(n)); j.Status != "failed" || !strings.Contains(j.Steps[0].Message, "a later request for wordpress") {
		t.Fatalf("the Job of request %d is %s with %q, want it ended by the later request", n, j.Status, j.Steps[0].Message)
	}
}

func TestReplacedRequest_AnInstallThatComesAgainAfterItsRemoval(t *testing.T) {
	r := newDay2Rig(t, busy, done)
	if err := r.ask("install", "wordpress", 5); err == nil {
		t.Fatal("503: the install was acknowledged")
	}
	if err := r.ask("uninstall", "wordpress", 8); err != nil {
		t.Fatal(err)
	}
	if err := r.ask("install", "wordpress", 5); err != nil {
		t.Fatalf("the replaced install: %v, want it acknowledged", err)
	}
	r.wantCalls(t, http.MethodPost, http.MethodDelete)
	r.wantReplaced(t, 5)
	if r.tails != 1 || len(r.pub.events()) != 0 {
		t.Fatalf("%d waits and %d events, want the wait of the removal and no event", r.tails, len(r.pub.events()))
	}
}

func TestReplacedRequest_ARemovalThatComesAgainAfterTheNextInstall(t *testing.T) {
	r := newDay2Rig(t, busy, done)
	if err := r.ask("uninstall", "wordpress", 8); err == nil {
		t.Fatal("503: the removal was acknowledged")
	}
	if err := r.ask("install", "wordpress", 10); err != nil {
		t.Fatal(err)
	}
	if err := r.ask("uninstall", "wordpress", 8); err != nil {
		t.Fatalf("the replaced removal: %v, want it acknowledged", err)
	}
	r.wantCalls(t, http.MethodDelete, http.MethodPost)
	r.wantReplaced(t, 8)
}

// The later request is for a dependency only: the app itself hears that its
// install ended, also when the store does not keep that at first.
func TestReplacedRequest_ADependencyWasRemovedSince(t *testing.T) {
	r := newDay2Rig(t, busy, done)
	away := &awayStore{outboxStore: r.h.Outbox}
	r.h.Outbox = away
	if err := r.ask("install", "agenity", 5, "wordpress"); err == nil {
		t.Fatal("503: the install was acknowledged")
	}
	if err := r.ask("uninstall", "wordpress", 8); err != nil {
		t.Fatal(err)
	}
	away.away.Store(true)
	if err := r.ask("install", "agenity", 5, "wordpress"); err == nil {
		t.Fatal("nobody kept the end of the install, and it was acknowledged")
	}
	away.away.Store(false)
	if err := r.ask("install", "agenity", 5, "wordpress"); err != nil {
		t.Fatal(err)
	}
	r.wantCalls(t, http.MethodPost, http.MethodDelete)
	r.wantReplaced(t, 5)
	e := r.pub.byType("provision.app_failed")
	if e == nil || requestOf(t, e) != 5 || !strings.Contains(string(e.Data), `"app_slug":"agenity"`) {
		t.Fatalf("announced %v, want the end of request 5 for agenity", e)
	}
}

// removalMeanwhile lets the removal of wordpress come in after the first look.
type removalMeanwhile struct {
	*memJobs
	looks int
}

func (m *removalMeanwhile) JobsBesideAppRequest(ctx context.Context, tenantID string, n int64) ([]store.Job, error) {
	if m.looks++; m.looks == 2 {
		j := day2Fresh("removal")
		j.ID, j.Kind, j.AppRequest = "removal", "uninstall", 8
		m.put(j)
	}
	return m.memJobs.JobsBesideAppRequest(ctx, tenantID, n)
}

func TestReplacedRequest_BetweenTwoProductsOfOneInstall(t *testing.T) {
	r := newDay2Rig(t, done)
	r.h.Jobs = &removalMeanwhile{memJobs: r.jobs}
	if err := r.ask("install", "wordpress", 5, "agenity", "stalwart-mail"); err != nil {
		t.Fatal(err)
	}
	r.wantCalls(t, http.MethodPost) // the one before the removal
	r.wantReplaced(t, 5)
}

// The later request does not overtake an earlier one that is asking now: the
// earlier answer would be the last word.
func TestReplacedRequest_TheLaterOneWaitsForTheOneThatAsks(t *testing.T) {
	r := newDay2Rig(t, done)
	asking := day2Fresh(requestKey(5))
	asking.ID, asking.Status, asking.AppRequest, asking.UpdatedAt = "job-5", "running", 5, time.Now()
	asking.Steps[0].Status = "running"
	r.jobs.put(asking)
	if err := r.ask("uninstall", "wordpress", 8); err == nil {
		t.Fatal("the removal overtook the install that is asking")
	}
	r.wantCalls(t)

	asking.UpdatedAt = time.Now().Add(-day2AttemptLease - time.Minute) // its process died
	r.jobs.put(asking)
	if err := r.ask("uninstall", "wordpress", 8); err != nil {
		t.Fatal(err)
	}
	r.wantCalls(t, http.MethodDelete)
}

func TestReplacedRequest_OthersGoOn(t *testing.T) {
	for name, other := range map[string]func(*store.Job){
		"a later request for another app":           func(j *store.Job) { j.AppSlug = "agenity" },
		"a later request of another Organization":   func(j *store.Job) { j.TenantID = "t-2" },
		"an earlier request that is committed":      func(j *store.Job) { j.AppRequest, j.Steps[0].Status = 5, "completed" },
		"a running request without a number before": func(j *store.Job) { j.AppRequest = 0 },
	} {
		r := newDay2Rig(t, done)
		j := day2Fresh("other")
		j.ID, j.Status, j.AppRequest, j.UpdatedAt = "other", "running", 9, time.Now()
		j.Steps[0].Status = "running"
		other(j)
		r.jobs.put(j)
		if err := r.ask("install", "wordpress", 7); err != nil || len(r.api.calls()) != 1 {
			t.Errorf("%s: %v after %d calls, want the install carried out", name, err, len(r.api.calls()))
		}
	}
}

// blindJobs cannot say what else was asked for.
type blindJobs struct{ *memJobs }

func (blindJobs) JobsBesideAppRequest(context.Context, string, int64) ([]store.Job, error) {
	return nil, errors.New("no database")
}

func TestReplacedRequest_UnknownComesAgain(t *testing.T) {
	r := newDay2Rig(t, done)
	r.h.Jobs = blindJobs{r.jobs}
	if err := r.ask("install", "wordpress", 5); err == nil {
		t.Fatal("acknowledged without knowing the other requests")
	}
	r.wantCalls(t)
}
