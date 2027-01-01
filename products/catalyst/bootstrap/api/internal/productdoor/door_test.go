package productdoor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	authnv1 "k8s.io/api/authentication/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/usercredential"
)

const rightsFile = `{"products": [
  {"name": "shop", "organization": "acme", "environment": "acme-prod"},
  {"name": "maps", "organization": "acme", "environment": "acme-prod"},
  {"name": "wiki-app", "organization": "globex", "environment": "globex-prod"}
]}`

// fixture is a door whose cluster, store, create route and audit stream are
// fakes that record what reached them.
type fixture struct {
	router http.Handler

	reviewErr   error
	noAudiences bool
	recordErr   error
	itemStatus  int

	stored map[string]map[string]any
	orders []map[string]any
	claims []*auth.Claims
	seen   []*http.Request
	events []audit.Event
}

// Put is the fake of OpenBao.
func (f *fixture) Put(_ context.Context, path string, data map[string]any) error {
	f.stored[path] = data
	return nil
}

// Publish is the fake of the audit stream.
func (f *fixture) Publish(_ context.Context, ev audit.Event) error {
	if f.recordErr != nil {
		return f.recordErr
	}
	f.events = append(f.events, ev)
	return nil
}

// clients judges a token "<user>|<audience>" as the cluster does: it is good
// when it was made for an audience that the review asks for.
func (f *fixture) clients() (kubernetes.Interface, error) {
	cs := fakek8s.NewSimpleClientset()
	cs.PrependReactor("create", "tokenreviews", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
		if f.reviewErr != nil {
			return true, nil, f.reviewErr
		}
		tr := a.(clienttesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
		user, audience, _ := strings.Cut(tr.Spec.Token, "|")
		for _, asked := range tr.Spec.Audiences {
			if asked == audience {
				tr.Status = authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: user}, Audiences: []string{asked}}
			}
		}
		if f.noAudiences {
			tr.Status = authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: user}}
		}
		return true, tr, nil
	})
	return cs, nil
}

func newFixture(rights string) *fixture {
	f := &fixture{stored: map[string]map[string]any{}, itemStatus: http.StatusCreated}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := usercredential.New(log, "")
	store.Vault = f
	item := func(w http.ResponseWriter, r *http.Request) {
		var order map[string]any
		_ = json.NewDecoder(r.Body).Decode(&order)
		f.orders = append(f.orders, order)
		f.claims = append(f.claims, auth.ClaimsFromContext(r.Context()))
		f.seen = append(f.seen, r)
		w.WriteHeader(f.itemStatus)
	}
	d := New(log, f.clients, func(string) string { return rights }, audit.NewBus(audit.BusConfig{Publisher: f}), store.Put, item)
	r := chi.NewRouter()
	r.Put("/orgs/{org}/products/{product}/credentials/{name}", d.HandleCredential)
	r.Post("/orgs/{org}/products/{product}/items", d.HandleItem)
	f.router = r
	return f
}

func (f *fixture) do(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Cookie", "session=of-somebody-else")
	req.Header.Set("X-Forwarded-Host", "console.other.example")
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	return w
}

func (f *fixture) store(token string, p Product, name string) *httptest.ResponseRecorder {
	return f.do(http.MethodPut, "/orgs/"+p.Organization+"/products/"+p.Name+"/credentials/"+name, token, `{"value":"the-outside-key"}`)
}

func (f *fixture) order(token string, p Product, body string) *httptest.ResponseRecorder {
	return f.do(http.MethodPost, "/orgs/"+p.Organization+"/products/"+p.Name+"/items", token, body)
}

func (f *fixture) nothingDone(t *testing.T) {
	t.Helper()
	if len(f.stored) != 0 || len(f.orders) != 0 {
		t.Errorf("stored %v, ordered %v; want nothing done", f.stored, f.orders)
	}
}

func tokenFor(product string) string { return Account + "|" + Audience(product) }

func itemBody(name, namespace string) string {
	return `{"blueprint":"bp-postgres","name":"` + name + `","values":{"instance":{"name":"` + name + `","namespace":"` + namespace + `"}}}`
}

func products(t *testing.T) []Product {
	t.Helper()
	r, err := ParseRights(rightsFile)
	if err != nil {
		t.Fatal(err)
	}
	return r.Products
}

func want(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || !strings.Contains(w.Body.String(), code) {
		t.Errorf("answer = %d %s, want %d %s", w.Code, w.Body, status, code)
	}
}

// TestEachProductHasItsTwoRights: every product of the file stores its key and
// orders its item, and each use is on record with the product and the time.
func TestEachProductHasItsTwoRights(t *testing.T) {
	for _, p := range products(t) {
		t.Run(p.Name, func(t *testing.T) {
			f := newFixture(rightsFile)
			for _, name := range []string{p.Name, p.Name + "-billing"} {
				want(t, f.store(tokenFor(p.Name), p, name), http.StatusOK, name)
				if got := f.stored[usercredential.Path(p.Organization, name)]["value"]; got != "the-outside-key" {
					t.Errorf("stored under %s = %v; all: %v", name, got, f.stored)
				}
			}
			want(t, f.order(tokenFor(p.Name), p, itemBody(p.Name+"-db", p.Organization)), http.StatusCreated, "")
			if len(f.orders) != 1 {
				t.Fatalf("orders = %v, want one", f.orders)
			}
			for k, v := range map[string]string{"blueprint": "bp-postgres", "org": p.Organization, "environment": p.Environment, "name": p.Name + "-db"} {
				if f.orders[0][k] != v {
					t.Errorf("order[%s] = %v, want %s", k, f.orders[0][k], v)
				}
			}
			if c := f.claims[0]; c == nil || c.Sub != Account || c.Org != p.Organization || c.Email != "" {
				t.Errorf("claims = %+v, want the door's for %s", c, p.Organization)
			}
			r := f.seen[0]
			for _, h := range []string{"Authorization", "Cookie", "X-Forwarded-Host"} {
				if r.Header.Get(h) != "" {
					t.Errorf("the create route got the caller's %s", h)
				}
			}
			if r.Host != "" {
				t.Errorf("the create route got the host %q", r.Host)
			}

			if len(f.events) != 6 {
				t.Fatalf("%d events, want an intent and a result for each of 3 uses", len(f.events))
			}
			for i, ev := range f.events {
				phase := audit.PhaseIntent
				if i%2 == 1 {
					phase = audit.PhaseResult
				}
				if ev.AuditType != AuditType || ev.TargetApplication != p.Name || ev.Actor != Account || ev.Timestamp.IsZero() || ev.Phase != phase || ev.Result != "ok" {
					t.Errorf("event %d = %+v", i, ev)
				}
				if raw, _ := json.Marshal(ev); strings.Contains(string(raw), "the-outside-key") {
					t.Errorf("event %d holds the key", i)
				}
			}
		})
	}
}

// TestEachProductIsRefusedEverythingElse: with the token of one product
// nothing of another product can be reached, by its path or by its names.
func TestEachProductIsRefusedEverythingElse(t *testing.T) {
	all := products(t)
	for _, p := range all {
		for _, q := range all {
			if p == q {
				continue
			}
			t.Run(p.Name+" for "+q.Name, func(t *testing.T) {
				f := newFixture(rightsFile)
				tok := tokenFor(p.Name)
				// By the other product's path: the token is not for it.
				want(t, f.store(tok, q, q.Name), http.StatusUnauthorized, "unauthenticated")
				want(t, f.order(tok, q, itemBody(q.Name+"-db", q.Organization)), http.StatusUnauthorized, "unauthenticated")
				if len(f.events) != 0 {
					t.Errorf("events of an unauthenticated caller: %v", f.events)
				}
				// By the other product's names on its own path.
				want(t, f.store(tok, p, q.Name), http.StatusForbidden, "not-this-products-key")
				want(t, f.store(tok, p, q.Name+"-billing"), http.StatusForbidden, "not-this-products-key")
				want(t, f.order(tok, p, itemBody(q.Name+"-db", p.Organization)), http.StatusForbidden, "not-this-products-item")
				if len(f.events) != 3 {
					t.Fatalf("%d events, want one for each refusal", len(f.events))
				}
				for _, ev := range f.events {
					if ev.Result != "denied" || ev.TargetApplication != p.Name || !strings.Contains(ev.Detail, q.Name) {
						t.Errorf("event = %+v, want denied, the product and the asked name", ev)
					}
				}
				f.nothingDone(t)
			})
		}
	}
}

func TestWhoIsNotTheDoor(t *testing.T) {
	shop := products(t)[0]
	other := shop
	other.Organization = "globex"
	unlisted := Product{Name: "tool", Organization: "acme"}
	for name, c := range map[string]struct {
		p     Product
		token string
	}{
		"no token":                     {shop, ""},
		"another account":              {shop, "system:serviceaccount:catalyst-system:default|" + Audience("shop")},
		"the API server's audience":    {shop, Account + "|https://kubernetes.default.svc"},
		"another Organization":         {other, tokenFor("shop")},
		"a product that is not listed": {unlisted, tokenFor("tool")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(rightsFile)
			want(t, f.store(c.token, c.p, c.p.Name), http.StatusUnauthorized, "unauthenticated")
			want(t, f.order(c.token, c.p, itemBody(c.p.Name+"-db", c.p.Organization)), http.StatusUnauthorized, "unauthenticated")
			f.nothingDone(t)
		})
	}
}

func TestTheDoorFailsClosed(t *testing.T) {
	shop := products(t)[0]
	for name, c := range map[string]struct {
		rights string
		set    func(*fixture)
		status int
		code   string
	}{
		"no rights file":            {"", nil, 401, "unauthenticated"},
		"an empty list":             {`{"products":[]}`, nil, 401, "unauthenticated"},
		"a broken rights file":      {`{"products":[{"name":"shop"}]}`, nil, 503, "product-rights-misconfigured"},
		"no review":                 {rightsFile, func(f *fixture) { f.reviewErr = errors.New("down") }, 502, "token-review-failed"},
		"a review without audience": {rightsFile, func(f *fixture) { f.noAudiences = true }, 401, "unauthenticated"},
		"no record of the use":      {rightsFile, func(f *fixture) { f.recordErr = errors.New("down") }, 503, "audit-unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(c.rights)
			if c.set != nil {
				c.set(f)
			}
			want(t, f.store(tokenFor("shop"), shop, "shop"), c.status, c.code)
			want(t, f.order(tokenFor("shop"), shop, itemBody("shop-db", "acme")), c.status, c.code)
			f.nothingDone(t)
		})
	}
	// Without a bus nothing can be recorded.
	d := New(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, func(string) string { return "" }, nil, nil, nil)
	if err := d.audit.PublishStrict(context.Background(), audit.Event{AuditType: AuditType}); err == nil {
		t.Error("a door without a bus records a use")
	}
}

// TestTheRecordTellsHowTheUseEnded: the answer of the create route is on record.
func TestTheRecordTellsHowTheUseEnded(t *testing.T) {
	for status, result := range map[int]string{201: "ok", 409: "denied", 502: "error"} {
		f := newFixture(rightsFile)
		f.itemStatus = status
		want(t, f.order(tokenFor("shop"), products(t)[0], itemBody("shop-db", "acme")), status, "")
		if len(f.events) != 2 || f.events[1].Result != result {
			t.Errorf("status %d: events %+v, want result %s", status, f.events, result)
		}
	}
}

// fullOrder sets every part of an order that a product uses.
const fullOrder = `{"blueprint":"bp-postgres","name":"shop-db","values":{
	  "global":{"openbaoListenerStage":"tls"},
	  "instance":{"name":"shop-db","namespace":"acme","pgVersion":"16.4","storageSize":"10Gi","resources":{"requests":{"cpu":"100m"}},"parameters":{"max_connections":"100"}},
	  "databases":[{"name":"shop","owner":"shop","passwordSecret":"shop-login","alias":"shop",
	    "consumer":{"blueprint":"bp-shop","application":"shop","namespace":"acme"},
	    "binding":{"path":"mounted/data/acme/shop/database"},
	    "reflect":{"secretName":"shop-copy","namespaces":["acme"]}}],
	  "databaseCredentials":{"static":[{"serviceAccount":"shop","namespace":"acme","database":"shop","role":"shop_app"}],
	    "dynamic":[{"serviceAccount":"shop","database":"shop","mode":"ro","ttl":"24h"}],"functionTest":true},
	  "backup":{"schedule":"0 0 3 * * *","retentionPolicy":"14d"}}}`

func TestOrderBody(t *testing.T) {
	shop := products(t)[0]
	full := fullOrder
	f := newFixture(rightsFile)
	want(t, f.order(tokenFor("shop"), shop, full), http.StatusCreated, "")
	// An order with a backup orders its bucket, one without orders none.
	if got, want := f.orders[0]["backing"], []any{map[string]any{"capability": "object-storage", "alias": "backup"}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("backing = %v, want %v", got, want)
	}
	want(t, f.order(tokenFor("shop"), shop, itemBody("shop-db", "acme")), http.StatusCreated, "")
	if got, ok := f.orders[1]["backing"]; ok {
		t.Errorf("an order without a backup orders %v", got)
	}

	swap := func(old, new string) string {
		if !strings.Contains(full, old) {
			t.Fatalf("the full order does not hold %s", old)
		}
		return strings.Replace(full, old, new, 1)
	}
	for name, c := range map[string]struct {
		body   string
		status int
	}{
		"no object":                  {`[]`, 400},
		"a second object":            {full + `{}`, 400},
		"the Organization":           {swap(`"name":"shop-db",`, `"name":"shop-db","org":"globex",`), 400},
		"a placement":                {swap(`"name":"shop-db",`, `"name":"shop-db","topology":"active-active",`), 400},
		"an image":                   {swap(`"instance":{`, `"instance":{"imageName":"x",`), 400},
		"an unknown value":           {swap(`"global":{`, `"enableSuperuser":true,"global":{`), 400},
		"another Blueprint":          {swap(`"blueprint":"bp-postgres"`, `"blueprint":"bp-valkey"`), 403},
		"the product's Application":  {itemBody("shop", "acme"), 403},
		"another instance":           {swap(`"instance":{"name":"shop-db"`, `"instance":{"name":"maps-db"`), 403},
		"another namespace":          {swap(`"namespace":"acme","pgVersion"`, `"namespace":"globex","pgVersion"`), 403},
		"a version that is none":     {swap(`"16.4"`, `"16@sha256:0"`), 403},
		"a line break":               {swap(`"10Gi"`, `"10Gi\nimageName: x"`), 403},
		"a quote":                    {swap(`"10Gi"`, `"10Gi\""`), 403},
		"another password":           {swap(`"passwordSecret":"shop-login"`, `"passwordSecret":"maps-login"`), 403},
		"another alias":              {swap(`"alias":"shop"`, `"alias":"maps"`), 403},
		"a capability without alias": {swap(`"alias":"shop"`, `"capability":"sql"`), 403},
		"another consumer":           {swap(`"application":"shop"`, `"application":"maps"`), 403},
		"a consumer elsewhere":       {swap(`"namespace":"acme"},`, `"namespace":"globex"},`), 403},
		"another binding":            {swap(`acme/shop/database`, `acme/maps/database`), 403},
		"a binding that climbs":      {swap(`acme/shop/database`, `acme/shop/../maps`), 403},
		"a binding elsewhere":        {swap(`acme/shop/database`, `globex/shop/database`), 403},
		"another copy":               {swap(`"secretName":"shop-copy"`, `"secretName":"maps-login"`), 403},
		"a copy elsewhere":           {swap(`"namespaces":["acme"]`, `"namespaces":["globex"]`), 403},
		"a copy everywhere":          {swap(`"namespaces":["acme"]`, `"namespaces":[]`), 403},
		"another login":              {swap(`"serviceAccount":"shop"`, `"serviceAccount":"maps"`), 403},
		"a login elsewhere":          {swap(`"namespace":"acme","database"`, `"namespace":"globex","database"`), 403},
		"a backup's own login":       {swap(`"backup":{`, `"backup":{"objectStore":{"bucket":"b","endpoint":"https://s3.example","secretName":"shop-backup"},`), 400},
		"a backup's region":          {swap(`"backup":{`, `"backup":{"region":"region-a",`), 400},
		"too large":                  {`{"blueprint":"` + strings.Repeat("x", maxItemBody) + `"}`, 413},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(rightsFile)
			want(t, f.order(tokenFor("shop"), shop, c.body), c.status, "")
			f.nothingDone(t)
			if len(f.events) != 1 || f.events[0].Result != "denied" {
				t.Errorf("events = %+v, want one denied", f.events)
			}
		})
	}

	// What the platform sets for a backup is refused with what to send instead.
	for _, own := range []string{`"objectStore":{"bucket":"b"}`, `"objectStore":null`, `"region":"region-a"`} {
		want(t, newFixture(rightsFile).order(tokenFor("shop"), shop, swap(`"backup":{`, `"backup":{`+own+`,`)), http.StatusBadRequest,
			"leave out objectStore and region and give schedule and retentionPolicy only")
	}
}

func TestParseRights(t *testing.T) {
	line := func(name string) string {
		return `{"name":"` + name + `","organization":"acme","environment":"acme-prod"}`
	}
	for name, text := range map[string]string{
		"no object":             `[]`,
		"a third right":         `{"products":[{"name":"shop","organization":"acme","environment":"acme-prod","delete":true}]}`,
		"data after the object": `{"products":[]}{}`,
		"no Organization":       `{"products":[{"name":"shop","environment":"acme-prod"}]}`,
		"no Environment":        `{"products":[{"name":"shop","organization":"acme"}]}`,
		"a name with a slash":   `{"products":[` + line("shop/x") + `]}`,
		"twice":                 `{"products":[` + line("shop") + `,` + line("shop") + `]}`,
		"a prefix":              `{"products":[` + line("shop") + `,` + line("shop-pay") + `]}`,
		"a prefix, turned":      `{"products":[` + line("shop-pay") + `,` + line("shop") + `]}`,
	} {
		if r, err := ParseRights(text); err == nil || len(r.Products) != 0 {
			t.Errorf("%s: ParseRights = %v, %v; want an error and no rights", name, r, err)
		}
	}
	if r, err := ParseRights(`{"products":[` + line("shop") + `,` + line("shopping") + `]}`); err != nil || len(r.Products) != 2 {
		t.Errorf("two names without a common dash: %v, %v", r, err)
	}
}

// TestBackupBucketIsAnEntryOfTheItemsBlueprint: the bucket an order asks for is
// the one entry of the Blueprint that holds the backup of the item's database.
func TestBackupBucketIsAnEntryOfTheItemsBlueprint(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, "platform/postgres/blueprint.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var bp struct {
		Spec struct {
			Requires []capability.Requirement `json:"requires"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &bp); err != nil {
		t.Fatal(err)
	}
	want := []capability.Requirement{{Capability: backupBucket.Capability, Contract: "v1", Alias: backupBucket.Alias, BackupOf: "postgres", Optional: true}}
	if fmt.Sprintf("%+v", bp.Spec.Requires) != fmt.Sprintf("%+v", want) {
		t.Fatalf("spec.requires of the item's Blueprint = %+v, want %+v", bp.Spec.Requires, want)
	}
}

// TestItemBlueprintIsTheOneTheValuesAreFor: the type values lists what an order
// of bp-postgres may set. When the catalog names another default, that list has
// to be read again before an item is made of it.
func TestItemBlueprintIsTheOneTheValuesAreFor(t *testing.T) {
	if got, err := itemBlueprint(); err != nil || got != "bp-postgres" {
		t.Fatalf("itemBlueprint = %q, %v; the values an order may set are those of bp-postgres", got, err)
	}
}
