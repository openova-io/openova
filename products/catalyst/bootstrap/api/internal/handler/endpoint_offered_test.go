package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/typedparams"
)

// CTL-849: a create asks the card first. An Application that is not listed, or
// whose images are not built, gets a sentence, and nothing is made for it.

var offerAdmin = &testClaimsSpec{Email: "admin@example.com", Tier: "admin", Org: "acme"}

// offerCard is the Blueprint name as the catalog gives it.
func offerCard(name, visibility string, notBuilt bool) *CatalogBlueprint {
	bp := typedTestBlueprint(name, visibility)
	if notBuilt {
		bp.Raw["metadata"] = map[string]interface{}{"annotations": map[string]interface{}{"catalyst.openova.io/image-state": "not-built"}}
	}
	return bp
}

// offerBench is one Sovereign whose cluster holds the Blueprint objects of
// every card the tests ask for, so that only the card can refuse.
type offerBench struct {
	h   *Handler
	dyn dynamic.Interface
}

func newOfferBench(t *testing.T, cards CatalogClient) offerBench {
	t.Helper()
	h, dyn := newTestHandlerWithEndpoint(t, refTestBlueprint("bp-web"), refTestBlueprint("bp-hidden"), refTestBlueprint("bp-planned"),
		refTestBlueprint("bp-arsvp"), refTestBlueprint("bp-postgres-managed"), refTestBlueprint("bp-nowhere"))
	h.tenants = orgRegistry(t, orgConsoleHost4937, "acme")
	if cards != nil {
		h.SetCatalogClient(cards)
	}
	return offerBench{h, dyn}
}

// create asks for blueprint under name; claims nil is a request without claims.
func (b offerBench) create(t *testing.T, claims *testClaimsSpec, blueprint, name, more string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances",
		strings.NewReader(`{"blueprint":"`+blueprint+`","org":"acme","name":"`+name+`","topology":"singleton"`+more+`}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Host", "console.t01.omani.works")
	rec := httptest.NewRecorder()
	newTestRouter(b.h).ServeHTTP(rec, withTestClaims(req, claims))
	return rec
}

// createAsOrg is the same request from the Organization's own console.
func (b offerBench) createAsOrg(t *testing.T, blueprint, name string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances",
		strings.NewReader(`{"blueprint":"`+blueprint+`","org":"acme","name":"`+name+`","topology":"singleton"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	newTestRouter(b.h).ServeHTTP(rec, withOrgConsole(req, orgConsoleHost4937, "acme"))
	return rec
}

// made names the Applications that exist and counts the commits that made
// them: every database, address and charge of an Application follows from one.
func (b offerBench) made(t *testing.T) (string, int) {
	t.Helper()
	list, err := b.dyn.Resource(ApplicationGVR()).Namespace("acme").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, item := range list.Items {
		names = append(names, item.GetName())
	}
	d, err := b.h.appIntent(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(names, ","), len(d.Git.(*fluxSim).Commits())
}

func (b offerBench) wantMade(t *testing.T, names string, commits int) {
	t.Helper()
	if got, n := b.made(t); got != names || n != commits {
		t.Fatalf("made %q in %d commits, want %q in %d", got, n, names, commits)
	}
}

func wantOfferAnswer(t *testing.T, what string, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if got := errorCode(t, rec); rec.Code != status || got != code {
		t.Errorf("%s: %d %q, want %d %q: %s", what, rec.Code, got, status, code, rec.Body.String())
	}
}

// The task's proof: of an unlisted card, one that is not built and a listed
// one, only the last becomes an instance. The caller has no claims, as the
// signup has none; the Organization's own console follows.
func TestCreateInstance_OnlyAListedAndBuiltCardBecomesAnInstance(t *testing.T) {
	cards := newFakeCatalog(offerCard("bp-hidden", "unlisted", false), offerCard("bp-planned", "listed", true), offerCard("bp-web", "listed", false))
	b := newOfferBench(t, cards)
	wantOfferAnswer(t, "unlisted", b.create(t, nil, "bp-hidden", "hidden", ""), http.StatusForbidden, typedparams.CodeNotOffered)
	rec := b.create(t, nil, "bp-planned", "planned", "")
	wantOfferAnswer(t, "not built", rec, http.StatusConflict, instances.CodeNotBuilt)
	if !strings.Contains(rec.Body.String(), "the images it runs are not built; nothing was created") {
		t.Errorf("no plain sentence: %s", rec.Body.String())
	}
	wantOfferAnswer(t, "unlisted a second time", b.create(t, nil, "bp-hidden", "hidden", ""), http.StatusForbidden, typedparams.CodeNotOffered)
	b.wantMade(t, "", 0)
	wantOfferAnswer(t, "listed", b.create(t, nil, "bp-web", "web", ""), http.StatusCreated, "")
	b.wantMade(t, "web", 1)

	b = newOfferBench(t, cards)
	wantOfferAnswer(t, "Organization, unlisted", b.createAsOrg(t, "bp-hidden", "hidden"), http.StatusForbidden, typedparams.CodeNotOffered)
	wantOfferAnswer(t, "Organization, not built", b.createAsOrg(t, "bp-planned", "planned"), http.StatusConflict, instances.CodeNotBuilt)
	b.wantMade(t, "", 0)
	wantOfferAnswer(t, "Organization, listed", b.createAsOrg(t, "bp-web", "web"), http.StatusCreated, "")
	b.wantMade(t, "web", 1)
}

// A sovereign-admin installs an unlisted card on purpose, by role or as the
// registered operator; images that do not exist help nobody.
func TestCreateInstance_SovereignAdminAndTheCard(t *testing.T) {
	t.Setenv("OPERATOR_EMAIL", "operator@example.com")
	for _, c := range []struct {
		who    string
		claims *testClaimsSpec
	}{
		{"admin", offerAdmin},
		{"registered operator", &testClaimsSpec{Email: "operator@example.com", Org: "acme"}},
	} {
		b := newOfferBench(t, newFakeCatalog(offerCard("bp-hidden", "unlisted", false), offerCard("bp-planned", "unlisted", true)))
		wantOfferAnswer(t, c.who+", not built", b.create(t, c.claims, "bp-planned", "planned", ""), http.StatusConflict, instances.CodeNotBuilt)
		b.wantMade(t, "", 0)
		wantOfferAnswer(t, c.who+", unlisted", b.create(t, c.claims, "bp-hidden", "hidden", ""), http.StatusCreated, "")
		b.wantMade(t, "hidden", 1)
	}
}

// Without a catalog, with an empty one or with an object that says nothing, the
// cards inside this program decide; one that does not answer refuses all.
func TestCreateInstance_CatalogThatSaysNothing(t *testing.T) {
	silent := newFakeCatalog()
	silent.getErr = errors.New("no answer")
	bare := offerCard("bp-arsvp", "", false)
	delete(bare.Raw["spec"].(map[string]interface{}), "visibility")
	for what, cards := range map[string]CatalogClient{"no catalog": nil, "an empty catalog": newFakeCatalog(), "an object without the fields": newFakeCatalog(bare)} {
		b := newOfferBench(t, cards)
		wantOfferAnswer(t, what+", not built", b.create(t, offerAdmin, "bp-arsvp", "reader", ""), http.StatusConflict, instances.CodeNotBuilt)
		wantOfferAnswer(t, what+", not built, no prefix", b.create(t, offerAdmin, "arsvp", "reader", ""), http.StatusConflict, instances.CodeNotBuilt)
		wantOfferAnswer(t, what+", unlisted", b.create(t, nil, "bp-postgres-managed", "db", ""), http.StatusForbidden, typedparams.CodeNotOffered)
		b.wantMade(t, "", 0)
	}
	b := newOfferBench(t, silent)
	wantOfferAnswer(t, "no answer", b.create(t, offerAdmin, "bp-web", "web", ""), http.StatusServiceUnavailable, "blueprint-unavailable")
	b.wantMade(t, "", 0)
}

// turningCatalog gives the first card once and the second from then on.
type turningCatalog struct {
	*fakeCatalogClient
	mu    sync.Mutex
	cards []*CatalogBlueprint
}

func (c *turningCatalog) Get(context.Context, string, string) (*CatalogBlueprint, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	card := c.cards[0]
	if len(c.cards) > 1 {
		c.cards = c.cards[1:]
	}
	return card, nil
}

// The card may change between the two reads of one request, and between two
// requests: the create itself reads it, so the newest word counts.
func TestCreateInstance_TheCardChanges(t *testing.T) {
	listed, unlisted := offerCard("bp-web", "listed", false), offerCard("bp-web", "unlisted", false)
	b := newOfferBench(t, &turningCatalog{fakeCatalogClient: newFakeCatalog(), cards: []*CatalogBlueprint{listed, unlisted}})
	wantOfferAnswer(t, "unlisted after the first read", b.createAsOrg(t, "bp-web", "web"), http.StatusForbidden, typedparams.CodeNotOffered)
	b.wantMade(t, "", 0)

	b = newOfferBench(t, newFakeCatalog(offerCard("bp-web", "listed", true)))
	wantOfferAnswer(t, "before the build", b.createAsOrg(t, "bp-web", "web"), http.StatusConflict, instances.CodeNotBuilt)
	b.h.SetCatalogClient(newFakeCatalog(listed))
	wantOfferAnswer(t, "after the build", b.createAsOrg(t, "bp-web", "web"), http.StatusCreated, "")
	b.wantMade(t, "web", 1)
}

func TestCreateInstance_TwoRefusedAtTheSameMoment(t *testing.T) {
	b := newOfferBench(t, newFakeCatalog(offerCard("bp-hidden", "unlisted", false), offerCard("bp-planned", "listed", true)))
	var wg sync.WaitGroup
	recs := make([]*httptest.ResponseRecorder, 8)
	for i := range recs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recs[i] = b.create(t, nil, []string{"bp-hidden", "bp-planned"}[i%2], "same", "")
		}()
	}
	wg.Wait()
	for i, rec := range recs {
		if want := []int{http.StatusForbidden, http.StatusConflict}[i%2]; rec.Code != want {
			t.Errorf("request %d: %d, want %d", i, rec.Code, want)
		}
	}
	b.wantMade(t, "", 0)
}

// A backing Application that the create would make beside its consumer follows
// the same rule for its images; an unlisted data service stays possible there.
func TestCreateInstance_BackingCard(t *testing.T) {
	for _, notBuilt := range []bool{true, false} {
		pg := *shareablePostgresCatalog().byKey["bp-postgres@0.1.6"]
		spec := pg.Raw["spec"].(map[string]interface{})
		spec["visibility"] = "unlisted"
		if notBuilt {
			pg.Raw["metadata"] = offerCard("bp-postgres", "", true).Raw["metadata"]
		}
		b := newOfferBench(t, newFakeCatalog(offerCard("bp-web", "listed", false), &pg))
		rec := b.create(t, offerAdmin, "bp-web", "web", `,"backing":[{"blueprint":"bp-postgres","mode":"create"}]`)
		names, commits := b.made(t)
		if notBuilt {
			wantOfferAnswer(t, "backing not built", rec, http.StatusConflict, instances.CodeNotBuilt)
			b.wantMade(t, "", 0)
		} else if rec.Code != http.StatusCreated || commits == 0 || !strings.Contains(names, "web") {
			t.Errorf("an unlisted data service behind a listed Application: %d %s, made %q", rec.Code, rec.Body.String(), names)
		}
	}
}

// The signup: an initial Application that its card does not offer is reported
// with its reason and the Organization does not wait for it.
func TestInstallInitialApplications_ACardThatIsNotOffered(t *testing.T) {
	f := newIntakeFixture(t)
	f.h.SetCatalogClient(newFakeCatalog(offerCard("bp-stalwart-tenant", "listed", true), offerCard("bp-wordpress-tenant", "unlisted", false)))
	rec := d31TestRec()
	rec.Subdomain, rec.PlanSlug = "acme", "s"
	apps, err := f.h.InstallInitialApplications(context.Background(), rec, orgintake.InitialApplicationsOf)
	if err != nil || len(apps.Refused) != 2 || len(apps.Waiting) != 0 || len(apps.Committed) != 1 || f.appCommits("acme") != 1 {
		t.Fatalf("%+v %v, %d commits; want two refused and one committed", apps, err, f.appCommits("acme"))
	}
	for _, r := range apps.Refused {
		if want := map[string]string{"stalwart-tenant": instances.CodeNotBuilt, "wordpress-tenant": typedparams.CodeNotOffered}[r.Name]; want == "" || !strings.HasPrefix(r.Reason, want+": ") {
			t.Errorf("refused %+v, want the code %q", r, want)
		}
	}
}
