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
// and an update go to db, everything else is acknowledged. Messages are OP_MSG
// (a 16-byte header, 4 bytes of flags, a zero byte, then the command), the only
// form a load-balanced client sends.
func serveDatabase(conn net.Conn, db *scriptedDatabase) {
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
		command := bson.Raw(message[5 : 5+binary.LittleEndian.Uint32(message[5:])])
		first, err := command.IndexErr(0)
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
		if first.Key() == "find" || first.Key() == "aggregate" {
			collection := first.Value().StringValue()
			batch := bson.A{} // of an aggregate, the count of a slug: not taken
			if first.Key() == "find" {
				batch = db.find(collection, command)
			}
			answer = bson.D{{Key: "ok", Value: 1}, {Key: "cursor", Value: bson.D{
				{Key: "id", Value: int64(0)},
				{Key: "ns", Value: "test." + collection},
				{Key: "firstBatch", Value: batch},
			}}}
		}
		if first.Key() == "update" {
			answer = db.update(first.Value().StringValue(), theStatement(command, message[5+len(command):]))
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
	h, commands := overDatabase(t, row)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /organizations/{id}", h.UpdateOrg)
	mux.HandleFunc("PUT /tenant/orgs/{id}", deprecatedAlias("/api/organizations/{id}", h.UpdateOrg))

	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	req = req.WithContext(middleware.WithClaims(req.Context(), map[string]any{"sub": row.OwnerID}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec, commands("update")
}

// overDatabase is a handler over the real store and a scripted database that
// holds row and its owner. commands returns every command of that name that was
// sent to the database.
func overDatabase(t *testing.T, row *store.Tenant) (h *Handler, commands func(name string) []bson.Raw) {
	t.Helper()
	h, _, commands = overScriptedDatabase(t, row)
	return h, commands
}

// overScriptedDatabase is overDatabase that also gives the database, to read
// what a request left in it or to let a write fail.
func overScriptedDatabase(t *testing.T, row *store.Tenant) (h *Handler, db *scriptedDatabase, commands func(name string) []bson.Raw) {
	t.Helper()
	db = &scriptedDatabase{docs: map[string]bson.Raw{}}
	for collection, doc := range map[string]any{
		"members": store.Member{ID: "m-1", TenantID: row.ID, UserID: row.OwnerID, Role: "owner"},
		"tenants": row,
	} {
		raw, err := bson.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		db.docs[collection] = raw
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
			go serveDatabase(conn, db)
		}
	}()

	sent := map[string][]bson.Raw{}
	client, err := mongo.Connect(options.Client().
		ApplyURI("mongodb://" + listener.Addr().String() + "/?loadBalanced=true").
		SetTimeout(10 * time.Second).
		SetMonitor(&event.CommandMonitor{
			Started: func(_ context.Context, e *event.CommandStartedEvent) {
				sent[e.CommandName] = append(sent[e.CommandName], append(bson.Raw{}, e.Command...))
			},
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	return &Handler{Store: store.New(client, "tenants")}, db, func(name string) []bson.Raw { return sent[name] }
}

// theSet is the $set of the one statement of an update command, without its
// updated_at.
func theSet(t *testing.T, command bson.Raw) bson.M {
	t.Helper()
	var cmd struct {
		Updates []struct {
			U struct {
				Set bson.M `bson:"$set"`
			} `bson:"u"`
		} `bson:"updates"`
	}
	if err := bson.Unmarshal(command, &cmd); err != nil {
		t.Fatal(err)
	}
	if len(cmd.Updates) != 1 {
		t.Fatalf("update command holds %d updates, want 1", len(cmd.Updates))
	}
	set := cmd.Updates[0].U.Set
	delete(set, "updated_at")
	return set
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
// changes the name and sends everything back keeps working. What an order
// decides (plan, apps, add-ons) is not in the write at all, so it cannot undo an
// order that was settled between the read and the write.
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
	want := bson.M{"name": "Acme Two", "org_type": "", "industry": "", "custom_domains": bson.A{}}
	if got := theSet(t, updates[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("written = %+v\nwant      %+v", got, want)
	}
}

// TestApplyOrgUpdate_AFixedFieldIsRefusedAndNothingIsApplied: apps, add-ons and
// a bought plan reach provisioning and the commerce block as the row holds
// them, so the update may not change them.
func TestApplyOrgUpdate_AFixedFieldIsRefusedAndNothingIsApplied(t *testing.T) {
	cases := map[string]orgUpdate{
		"subdomain":            {Subdomain: ptr("victim")},
		"apps, one more":       {Apps: []string{"wordpress", "odoo"}},
		"apps, none":           {Apps: []string{}},
		"addons, one more":     {AddOns: []string{"addon.backup", "addon.support"}},
		"addons, none":         {AddOns: []string{}},
		"bought plan, larger":  {PlanID: ptr("xl")},
		"bought plan, by sku":  {PlanID: ptr("plan.xl")},
		"bought plan, removed": {PlanID: ptr("")},
		"bought plan, smaller": {PlanID: ptr("xs")},
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			row := boughtOrg()
			body.Name = ptr("New")
			rec := httptest.NewRecorder()
			if (&Handler{}).applyOrgUpdate(context.Background(), rec, row, body) {
				t.Error("the update was accepted")
			}
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d %s, want 400", rec.Code, rec.Body)
			}
			if !reflect.DeepEqual(row, boughtOrg()) {
				t.Errorf("the row changed: %+v", row)
			}
		})
	}
}

// TestApplyOrgUpdate_TheOwnersFieldsAreApplied: what no other service trusts
// stays the owner's to set, and an equal fixed value beside it passes. The nil
// Offer shows that an echoed bought plan is not looked up.
func TestApplyOrgUpdate_TheOwnersFieldsAreApplied(t *testing.T) {
	row := boughtOrg()
	rec := httptest.NewRecorder()
	if !(&Handler{}).applyOrgUpdate(context.Background(), rec, row, orgUpdate{
		Name: ptr("New"), OrgType: ptr("company"), Industry: ptr("retail"), CustomDomains: []string{"shop.example.com"},
		Subdomain: ptr("acme"), PlanID: ptr("plan.s"), Apps: []string{"wordpress"}, AddOns: []string{"addon.backup"},
	}) {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body)
	}
	want := boughtOrg()
	want.Name, want.OrgType, want.Industry, want.CustomDomains = "New", "company", "retail", []string{"shop.example.com"}
	if !reflect.DeepEqual(row, want) {
		t.Errorf("row = %+v\nwant  %+v", row, want)
	}
}
