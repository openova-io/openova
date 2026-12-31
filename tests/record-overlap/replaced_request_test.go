package recordoverlap

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	provisioning "github.com/openova-io/openova/core/services/provisioning/handlers"
	provisions "github.com/openova-io/openova/core/services/provisioning/store"
)

// installation is a catalyst-api that keeps what runs.
type installation struct {
	mu    sync.Mutex
	busy  bool // answers 503
	runs  bool
	asked []string // the method of each call
}

func (i *installation) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.asked = append(i.asked, r.Method)
	if i.busy {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	i.runs = r.Method == http.MethodPost
	_, _ = w.Write([]byte(`{}`))
}

func (i *installation) answers(busy bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.busy = busy
}

func (i *installation) calls() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return slices.Clone(i.asked)
}

func (i *installation) running() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.runs
}

// carriedOut is the provisioning service in front of inst, for the
// Organization of a.
func carriedOut(t *testing.T, a *appChanges, inst *installation) *provisioning.Handler {
	t.Helper()
	a.slug = "wordpress"
	_, err := client.Database(a.dbName).Collection("tenants").UpdateOne(t.Context(),
		bson.D{{Key: "_id", Value: a.org}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "subdomain", Value: "example"}}}})
	must(t, err)

	srv := httptest.NewServer(inst)
	t.Cleanup(srv.Close)
	identity := filepath.Join(t.TempDir(), "identity")
	must(t, os.WriteFile(identity, []byte("test"), 0o600))
	st := provisions.New(client, a.dbName)
	must(t, st.EnsureJobIndexes(t.Context())) // as the service does at its start: one Job per request
	return &provisioning.Handler{
		Store: st, Producer: a,
		OrganizationAPI: &provisioning.OrganizationAPI{URL: srv.URL, TokenFile: identity},
	}
}

// The removal has ended and the record no longer names the app when the install
// that catalyst-api could not take comes again: catalyst-api was asked for the
// install once and for the removal once, and the removal is the last word.
func TestAnInstallThatComesAgainAfterItsRemovalEnded(t *testing.T) {
	a, inst := newAppChanges(t), &installation{busy: true}
	p := carriedOut(t, a, inst)
	a.install()
	install := a.requested("tenant.app_install_requested")
	if err := p.StartConsumer(t.Context(), oneByOne{install}); err == nil {
		t.Fatal("the install was acknowledged although catalyst-api did not take it")
	}
	inst.answers(false)
	a.uninstall()
	removal := a.requested("tenant.app_uninstall_requested")
	must(t, p.StartConsumer(t.Context(), oneByOne{removal}))
	a.deliver(a.outcome("provision.app_removed", removal))
	a.want("the removal ended", false, "")

	must(t, p.StartConsumer(t.Context(), oneByOne{install, install}))
	a.deliver(a.outcome("provision.app_ready", install))
	a.want("the install came again", false, "")
	if got, want := inst.calls(), []string{http.MethodPost, http.MethodDelete}; !slices.Equal(got, want) {
		t.Fatalf("catalyst-api was asked %v, want %v: the app runs and the record does not name it", got, want)
	}
}

// An install that catalyst-api could not take comes again after the app was
// removed. It is not carried out: what runs is what the record names.
func TestAReplacedInstallIsNotCarriedOut(t *testing.T) {
	a, inst := newAppChanges(t), &installation{busy: true}
	p := carriedOut(t, a, inst)
	a.install()
	install := a.requested("tenant.app_install_requested")
	if err := p.StartConsumer(t.Context(), oneByOne{install}); err == nil {
		t.Fatal("the install was acknowledged although catalyst-api did not take it")
	}
	inst.answers(false)
	a.uninstall()
	removal := a.requested("tenant.app_uninstall_requested")
	must(t, p.StartConsumer(t.Context(), oneByOne{removal, install}))
	a.deliver(a.outcome("provision.app_removed", removal))
	a.want("after the removal", false, "")
	if inst.running() {
		t.Fatal("the app runs and the record does not name it")
	}

	a.install()
	must(t, p.StartConsumer(t.Context(), oneByOne{a.requested("tenant.app_install_requested"), removal, install}))
	a.want("installed again", true, "installing")
	if !inst.running() {
		t.Fatal("the next install was not carried out")
	}
}

// The document store gives a request every later one of its Organization and
// those earlier ones that are asking now.
func TestTheJobsBesideARequest(t *testing.T) {
	st := provisions.New(client, newDatabase(t))
	for _, j := range []struct {
		key, org, first string
		request         int64
	}{
		{"later, ended", "org", "failed", 9},
		{"later, committed", "org", "completed", 8},
		{"itself", "org", "running", 7},
		{"earlier, asking", "org", "running", 6},
		{"earlier, waiting", "org", "pending", 5},
		{"without a number", "org", "running", 0},
		{"of another", "another", "running", 9},
	} {
		must(t, st.CreateJob(t.Context(), &provisions.Job{
			TenantID: j.org, AppSlug: "shop", IdempotencyKey: j.key, AppRequest: j.request, DeploySlugs: []string{"shop"},
			Steps: []provisions.JobStep{{Name: "commit", Status: j.first}},
		}))
	}
	jobs, err := st.JobsBesideAppRequest(t.Context(), "org", 7)
	must(t, err)
	var got []string
	for _, j := range jobs {
		got = append(got, j.IdempotencyKey)
	}
	slices.Sort(got)
	if want := []string{"earlier, asking", "later, committed", "later, ended"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
