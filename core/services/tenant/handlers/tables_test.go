package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
	"github.com/openova-io/openova/core/services/tenant/store/storetest"
)

// The service after the move: it starts, finds the marker and works on the
// tables. An order, its payment, an installation and an invitation, through the
// routes. No other service is asked while the Organization is held, the events
// wait beside the record, and the store brings them to the broker. Nobody
// answers for the documents.
func TestTheServiceOverTheTables(t *testing.T) {
	address := storetest.Database(t)
	db := storetest.Pool(t, address)
	tables := store.NewTables(db)
	if err := tables.CreateSchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO organizations_moved (moved_at) VALUES (now())`); err != nil {
		t.Fatal(err)
	}
	documents, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = documents.Disconnect(context.Background()) })
	h, _ := handlerOver(t, &fakeDatabase{}, true)
	platform, err := url.Parse(h.ProvisioningURL)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	asked := map[string]int{}
	proxy := httputil.NewSingleHostReverseProxy(platform)
	watched := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.URL.Path]++
		mu.Unlock()
		if err := free(r, db); err != nil {
			t.Errorf("%s is asked while the Organization is held: %v", r.URL.Path, err)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(watched.Close)
	broker := &recordingProducer{}
	inUse, err := store.ChooseStore(t.Context(), documents, "tenants", broker, func() (*sql.DB, error) { return sql.Open("postgres", address) }, boot.DefaultWait)
	if err != nil {
		t.Fatal(err)
	}
	h.Store, h.Producer, h.Rehearsal = nil, broker, inUse.Rehearsal()
	consumer, _ := h.WorkOn(inUse)
	if !store.WithRecord(h.Producer) {
		t.Error("the handler gives its events to the broker, past the record")
	}
	h.ProvisioningURL, h.Catalog, h.Offer = watched.URL, catalog.New(watched.URL), catalog.NewOffer(watched.URL)
	service := h.Routes()

	code, answer := send(service, http.MethodPost, "/organizations", `{"slug":"acme","name":"Acme","plan_id":"s"}`)
	var made struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(answer), &made); code != http.StatusCreated || err != nil {
		t.Fatalf("the order answered %d %s (%v)", code, answer, err)
	}
	waiting := func() (subjects []string) {
		t.Helper()
		rows, err := db.QueryContext(t.Context(), `SELECT subject FROM event_outbox WHERE ce_subject = $1 ORDER BY created_at`, made.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			subjects = append(subjects, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return subjects
	}
	for range 2 { // billing offers the order until it is told
		// naming-guard: alias (the route that billing calls)
		code, answer = send(service, http.MethodPost, "/tenant/internal/tenants/"+made.ID+"/launch",
			`{"order_id":"o-1","package_sku":"plan.s","cart":{"plan_id":"s","apps":["ghost"],"addons":[]}}`)
		if code != http.StatusOK {
			t.Fatalf("the payment answered %d %s", code, answer)
		}
	}
	if got := waiting(); len(got) != 2 || got[0] != "catalyst.tenant.created" || got[1] != "catalyst.tenant.app_install_requested" {
		t.Errorf("after the payment wait %v", got)
	}
	if ended, err := store.LaunchEnded(t.Context(), tables, made.ID, "", statusActive, "", statusProvisioning); err != nil || !ended {
		t.Fatalf("the launch ended: %v, %v", ended, err)
	}

	code, answer = send(service, http.MethodPost, "/organizations/"+made.ID+"/apps", `{"slug":"wordpress"}`)
	if code != http.StatusOK {
		t.Fatalf("the installation answered %d %s", code, answer)
	}
	if got := waiting(); len(got) != 3 || got[2] != "catalyst.tenant.app_install_requested" {
		t.Errorf("after the installation wait %v", got)
	}
	if asked["/provisioning/apps/install"] != 1 || asked["/catalog/apps"] == 0 {
		t.Errorf("the other services were asked %v", asked)
	}
	got, err := tables.GetTenant(t.Context(), made.ID)
	if err != nil || got == nil || len(got.Apps) != 2 || len(got.AppUndos) != 0 || got.AppStates["app-wp"] != "installing" {
		t.Errorf("the record: %+v, %v", got, err)
	}

	// The result of the installation waits on the record until the broker has it,
	// and its reader knows it by its own ID. So it is no row of the outbox: the
	// consumer's producer is the broker itself.
	e := appEvent("provision.app_ready", newerTime, "app-wp")
	e.TenantID = made.ID
	if err := (&ConsumerHandler{Store: tables, Producer: deadProducer{}}).Start(t.Context(), feed{e}); err == nil {
		t.Error("the result was not taken and the event is not delivered again")
	}
	for range 2 {
		if err := consumer.Start(t.Context(), feed{e}); err != nil {
			t.Fatal(err)
		}
	}
	if len(broker.published) != 1 || broker.published[0].Type != "tenant.app_result.v1" || broker.published[0].ID != "app-result:"+made.ID+":"+e.ID+":app-wp" {
		t.Errorf("told %+v, want the one result with its own ID", broker.published)
	}
	got, err = tables.GetTenant(t.Context(), made.ID)
	if err != nil || got == nil || len(got.AppResults) != 0 || got.AppStates["app-wp"] != "" {
		t.Errorf("the record after the installation: %+v, %v", got, err)
	}
	if got := waiting(); len(got) != 3 {
		t.Errorf("after the result wait %v", got)
	}

	members := "/organizations/" + made.ID + "/members"
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"email":"new@example.com","role":"member","user_id":"u-3"}`, http.StatusCreated},
		{`{"email":"new@example.com","role":"admin","user_id":"u-3"}`, http.StatusConflict},
	} {
		if code, answer := send(service, http.MethodPost, members, c.body); code != c.want {
			t.Errorf("the invitation %s answered %d %s, want %d", c.body, code, answer, c.want)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	bus := &onTheBus{want: 3, end: cancel}
	inUse.SendEvents(ctx, bus)
	if want := []string{"catalyst.tenant.created", "catalyst.tenant.app_install_requested", "catalyst.tenant.app_install_requested"}; !slices.Equal(bus.subjects, want) {
		t.Errorf("the broker got %v, want %v", bus.subjects, want)
	}
}

// onTheBus is the broker as the store's outbox sees it. It ends the relay after
// the number of messages that the test waits for.
type onTheBus struct {
	subjects []string
	want     int
	end      context.CancelFunc
}

func (b *onTheBus) PublishRaw(_ context.Context, subject, _ string, _ []byte) error {
	if b.subjects = append(b.subjects, subject); len(b.subjects) == b.want {
		b.end()
	}
	return nil
}

// free says whether no change holds an Organization.
func free(r *http.Request, db *sql.DB) error {
	tx, err := db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(r.Context(), `SELECT 1 FROM organizations FOR UPDATE NOWAIT`)
	return err
}
