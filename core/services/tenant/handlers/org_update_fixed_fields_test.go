package handlers

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// boughtOrg is an Organization as it stands after its order settled.
func boughtOrg() *store.Tenant {
	return &store.Tenant{
		ID: "org-1", Slug: "acme", Subdomain: "acme", Name: "Acme", OwnerID: "user-1",
		PlanID: "s", PackageSKU: "plan.s", Status: "active",
		Apps: []string{"wordpress"}, AddOns: []string{"addon.backup"}, CustomDomains: []string{},
	}
}

// serveDatabase answers the driver's commands on conn until it closes: a find
// returns the one document docs holds for its collection, if any; everything else is
// acknowledged. Messages are OP_MSG (a 16-byte header, 4 bytes of flags, a zero
// byte, then the command), the only form a load-balanced client sends.
func serveDatabase(conn net.Conn, docs map[string]bson.Raw) {
	defer func() { _ = conn.Close() }()
	for {
		var header [16]byte
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			return
		}
		message := make([]byte, binary.LittleEndian.Uint32(header[0:4])-16)
		if _, err := io.ReadFull(conn, message); err != nil {
			return
		}
		command := message[5:]
		first, err := bson.Raw(command[:binary.LittleEndian.Uint32(command)]).IndexErr(0)
		if err != nil {
			return
		}
		answer := bson.D{
			{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "nModified", Value: 1},
			{Key: "isWritablePrimary", Value: true}, {Key: "maxWireVersion", Value: 21},
			{Key: "maxBsonObjectSize", Value: 16777216}, {Key: "maxMessageSizeBytes", Value: 48000000},
			{Key: "maxWriteBatchSize", Value: 100000}, {Key: "logicalSessionTimeoutMinutes", Value: 30},
			{Key: "serviceId", Value: bson.NewObjectID()},
		}
		if first.Key() == "find" {
			collection := first.Value().StringValue()
			found := bson.A{}
			if doc := docs[collection]; doc != nil {
				found = append(found, doc)
			}
			answer = bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.D{
				{Key: "id", Value: int64(0)},
				{Key: "ns", Value: "test." + collection},
				{Key: "firstBatch", Value: found},
			}}}
		}
		raw, err := bson.Marshal(answer)
		if err != nil {
			return
		}
		reply := make([]byte, 21, 21+len(raw))
		binary.LittleEndian.PutUint32(reply[0:4], 21+binary.LittleEndian.Uint32(raw)) // a document begins with its length
		copy(reply[8:12], header[4:8])                                                // responseTo = the request's id
		binary.LittleEndian.PutUint32(reply[12:16], 2013)
		if _, err := conn.Write(append(reply, raw...)); err != nil {
			return
		}
	}
}

// updateOverHTTP sends body as the owner of row to PUT path through the
// handler, over the real store and a scripted database. It returns the answer
// and every update command that was sent to the database.
func updateOverHTTP(t *testing.T, row *store.Tenant, path, body string) (*httptest.ResponseRecorder, []bson.Raw) {
	t.Helper()
	docs := map[string]bson.Raw{}
	for collection, doc := range map[string]any{
		"members": store.Member{ID: "m-1", TenantID: row.ID, UserID: row.OwnerID, Role: "owner"},
		"tenants": row,
	} {
		raw, err := bson.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		docs[collection] = raw
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveDatabase(conn, docs)
		}
	}()

	var updates []bson.Raw
	client, err := mongo.Connect(options.Client().
		ApplyURI("mongodb://" + listener.Addr().String() + "/?loadBalanced=true").
		SetTimeout(10 * time.Second).
		SetMonitor(&event.CommandMonitor{
			Started: func(_ context.Context, e *event.CommandStartedEvent) {
				if e.CommandName == "update" {
					updates = append(updates, append(bson.Raw{}, e.Command...))
				}
			},
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	h := &Handler{Store: store.New(client, "tenants")}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /organizations/{id}", h.UpdateOrg)
	mux.HandleFunc("PUT /tenant/orgs/{id}", deprecatedAlias("/api/organizations/{id}", h.UpdateOrg))

	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	req = req.WithContext(middleware.WithClaims(req.Context(), map[string]any{"sub": row.OwnerID}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec, updates
}

// TestUpdateOrg_AnotherOrganizationsSlugIsRefusedAndNothingIsWritten: every
// service that acts for an Organization finds it by its slug, so an owner who
// could store another Organization's slug would install into it, uninstall from
// it and delete it.
func TestUpdateOrg_AnotherOrganizationsSlugIsRefusedAndNothingIsWritten(t *testing.T) {
	for _, path := range []string{"/organizations/org-1", "/tenant/orgs/org-1"} {
		for _, slug := range []string{"victim", "ACME", ""} {
			t.Run(path+" "+slug, func(t *testing.T) {
				rec, updates := updateOverHTTP(t, boughtOrg(), path, `{"name":"New","subdomain":"`+slug+`"}`)
				if rec.Code != http.StatusBadRequest {
					t.Errorf("status = %d %s, want 400", rec.Code, rec.Body)
				}
				if len(updates) != 0 {
					t.Errorf("the refused update reached the database: %v", updates)
				}
			})
		}
	}
}

// TestUpdateOrg_TheWholeObjectSentBackPasses: a client that reads the object,
// changes the name and sends everything back keeps working. The handler has no
// offer: an echoed bought plan is not looked up.
func TestUpdateOrg_TheWholeObjectSentBackPasses(t *testing.T) {
	row := boughtOrg()
	row.CreatedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sent := *row
	sent.Name = "Acme Two"
	body, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	rec, updates := updateOverHTTP(t, row, "/organizations/org-1", string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", rec.Code, rec.Body)
	}
	if len(updates) != 1 {
		t.Fatalf("%d updates reached the database, want 1", len(updates))
	}
	var cmd struct {
		Updates []struct {
			U struct {
				Set   bson.M `bson:"$set"`
				Unset bson.M `bson:"$unset"`
			} `bson:"u"`
		} `bson:"updates"`
	}
	if err := bson.Unmarshal(updates[0], &cmd); err != nil {
		t.Fatal(err)
	}
	if len(cmd.Updates) != 1 {
		t.Fatalf("update command holds %d updates, want 1", len(cmd.Updates))
	}
	// The write names the fields that differ and nothing else, so what was bought
	// stays as the row holds it. The subdomain is always named (store.changedFields).
	got := cmd.Updates[0].U
	delete(got.Set, "updated_at")
	want := bson.M{"name": "Acme Two", "subdomain": "acme", "version": int64(1), "version_key": "org-1|1"}
	if !reflect.DeepEqual(got.Set, want) || len(got.Unset) != 0 {
		t.Errorf("written = %v, removed = %v\nwant      %v and nothing removed", got.Set, got.Unset, want)
	}
}

// TestUpdateOrganization_AFixedFieldIsRefusedAndNothingIsWritten: apps, add-ons and
// a bought plan reach provisioning and the commerce block as the row holds
// them, so the update may not change them.
func TestUpdateOrganization_AFixedFieldIsRefusedAndNothingIsWritten(t *testing.T) {
	cases := map[string]orgUpdate{
		"subdomain":            {Subdomain: ptr("victim")},
		"apps, one more":       {Apps: []string{"wordpress", "odoo"}},
		"apps, none":           {Apps: []string{}},
		"addons, one more":     {AddOns: []string{"addon.backup", "addon.support"}},
		"addons, none":         {AddOns: []string{}},
		"bought plan, larger":  {PlanID: ptr("xl")},
		"bought plan, by sku":  {PlanID: ptr("plan.xl")},
		"bought plan, removed": {PlanID: ptr("")},
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s := &oneTenantStore{t: *boughtOrg()}
			body.Name = ptr("New")
			rec := httptest.NewRecorder()
			updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "org-1", body, body.PlanID)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d %s, want 400", rec.Code, rec.Body)
			}
			if !reflect.DeepEqual(&s.t, boughtOrg()) {
				t.Errorf("the row changed: %+v", s.t)
			}
		})
	}
}

// TestUpdateOrganization_TheOwnersFieldsAreApplied: what no other service trusts
// stays the owner's to set, and an equal fixed value beside it passes.
func TestUpdateOrganization_TheOwnersFieldsAreApplied(t *testing.T) {
	s := &oneTenantStore{t: *boughtOrg()}
	rec := httptest.NewRecorder()
	updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "org-1", orgUpdate{
		Name: ptr("New"), OrgType: ptr("company"), Industry: ptr("retail"), CustomDomains: []string{"shop.example.com"},
		Subdomain: ptr("acme"), PlanID: ptr("plan.s"), Apps: []string{"wordpress"}, AddOns: []string{"addon.backup"},
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body)
	}
	want := boughtOrg()
	want.Name, want.OrgType, want.Industry, want.CustomDomains = "New", "company", "retail", []string{"shop.example.com"}
	if !reflect.DeepEqual(&s.t, want) {
		t.Errorf("row = %+v\nwant  %+v", s.t, *want)
	}
}
