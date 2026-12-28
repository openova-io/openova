package handlers

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// scriptedDatabase holds one document per collection. A find returns it when it
// meets the filter; an update changes it when it meets the condition, and says
// so. It knows the operators the tenant store sends and panics on any other, so
// that a new one is never taken for a match.
type scriptedDatabase struct {
	mu   sync.Mutex
	docs map[string]bson.Raw
	// failsToSet names a field: every update that sets it answers with an error.
	failsToSet string
}

func (db *scriptedDatabase) find(collection string, command bson.Raw) bson.A {
	db.mu.Lock()
	defer db.mu.Unlock()
	doc, held := db.docs[collection]
	filter, filtered := command.Lookup("filter").DocumentOK()
	if !held || (filtered && !meets(doc, filter)) {
		return bson.A{}
	}
	return bson.A{doc}
}

func (db *scriptedDatabase) update(collection string, statement bson.Raw) bson.D {
	db.mu.Lock()
	defer db.mu.Unlock()
	change := statement.Lookup("u").Document()
	if set, ok := change.Lookup("$set").DocumentOK(); ok && db.failsToSet != "" && !set.Lookup(db.failsToSet).IsZero() {
		return bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 2}, {Key: "errmsg", Value: "the write failed"}}
	}
	doc, held := db.docs[collection]
	if !held || !meets(doc, statement.Lookup("q").Document()) {
		return bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 0}, {Key: "nModified", Value: 0}}
	}
	db.docs[collection] = changed(doc, change)
	return bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "nModified", Value: 1}}
}

// organization is the record as the database holds it now.
func (db *scriptedDatabase) organization(t *testing.T) store.Tenant {
	t.Helper()
	db.mu.Lock()
	defer db.mu.Unlock()
	var row store.Tenant
	if err := bson.Unmarshal(db.docs["tenants"], &row); err != nil {
		t.Fatal(err)
	}
	return row
}

// theStatement is the one statement of an update command: in the command's own
// document, or in the document sequence behind it (a one byte, 4 bytes of size,
// the name with its zero byte, the documents).
func theStatement(command bson.Raw, rest []byte) bson.Raw {
	if one, err := command.LookupErr("updates", "0"); err == nil {
		return one.Document()
	}
	first := rest[5+bytes.IndexByte(rest[5:], 0)+1:]
	return first[:binary.LittleEndian.Uint32(first)]
}

// meets says whether doc meets the filter.
func meets(doc, filter bson.Raw) bool {
	for _, term := range must(filter.Elements()) {
		if term.Key() == "$or" {
			any := false
			for _, branch := range must(term.Value().Array().Values()) {
				any = any || meets(doc, branch.Document())
			}
			if !any {
				return false
			}
			continue
		}
		held := doc.Lookup(term.Key())
		operators, ok := term.Value().DocumentOK()
		if !ok {
			if !held.Equal(term.Value()) {
				return false
			}
			continue
		}
		for _, operator := range must(operators.Elements()) {
			met := false
			switch operator.Key() {
			case "$exists":
				met = !held.IsZero() == operator.Value().Boolean()
			case "$lt":
				met = !held.IsZero() && held.Time().Before(operator.Value().Time())
			case "$nin":
				met = true
				for _, value := range must(operator.Value().Array().Values()) {
					met = met && !held.Equal(value)
				}
			default:
				panic("scripted database: operator " + operator.Key())
			}
			if !met {
				return false
			}
		}
	}
	return true
}

// changed is doc after the update.
func changed(doc, update bson.Raw) bson.Raw {
	var fields bson.M
	if err := bson.Unmarshal(doc, &fields); err != nil {
		panic(err)
	}
	for _, operator := range must(update.Elements()) {
		for _, field := range must(operator.Value().Document().Elements()) {
			switch operator.Key() {
			case "$set":
				fields[field.Key()] = field.Value()
			case "$unset":
				delete(fields, field.Key())
			case "$addToSet":
				list, _ := fields[field.Key()].(bson.A)
				for _, value := range must(field.Value().Document().Lookup("$each").Array().Values()) {
					list = append(list, value.StringValue())
				}
				fields[field.Key()] = list
			default:
				panic("scripted database: operator " + operator.Key())
			}
		}
	}
	return must(bson.Marshal(fields))
}

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

// settle sends the settled order in body to the launch endpoint of org-1, as
// billing does.
func settle(h *Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/tenant/internal/tenants/org-1/launch", strings.NewReader(body))
	req.SetPathValue("id", "org-1")
	rec := httptest.NewRecorder()
	h.InternalLaunchTenant(rec, req.WithContext(context.Background()))
	return rec
}

const laterPlanOrder = `{"order_id":"ord-2","package_sku":"plan.m","ordered_at":"2026-11-02T09:30:00Z",
 "apps":["ghost"],"addons":["addon.backup","addon.dedicated-ip"]}`

// runningOrg is boughtOrg with the order it was launched with.
func runningOrg() *store.Tenant {
	row := boughtOrg()
	at := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	row.OrderID, row.OrderedAt = "ord-1", &at
	return row
}

// A later order changes the plan of an Organization that runs and adds its
// add-ons; the apps stay, and the Organization is not launched a second time.
// The same holds for an Organization from before orders carried their time.
func TestInternalLaunchTenant_ALaterOrderReachesARunningOrganization(t *testing.T) {
	for name, row := range map[string]*store.Tenant{"with an order": runningOrg(), "without a time": boughtOrg()} {
		t.Run(name, func(t *testing.T) {
			h, db, _ := overScriptedDatabase(t, row)
			producer := &recordingProducer{}
			h.Producer = producer
			rec := settle(h, laterPlanOrder)
			if body := decode(t, rec); rec.Code != http.StatusOK || body["launched"] != false {
				t.Fatalf("answer = %d %v, want 200 and not launched", rec.Code, body)
			}
			got := db.organization(t)
			if got.PlanID != "m" || got.PackageSKU != "plan.m" || got.OrderID != "ord-2" || got.OrderedAt == nil ||
				!got.OrderedAt.Equal(time.Date(2026, 11, 2, 9, 30, 0, 0, time.UTC)) {
				t.Errorf("the record does not carry the order: %+v", got)
			}
			if !reflect.DeepEqual(got.Apps, []string{"wordpress"}) || !reflect.DeepEqual(got.AddOns, []string{"addon.backup", "addon.dedicated-ip"}) {
				t.Errorf("apps = %v, add-ons = %v", got.Apps, got.AddOns)
			}
			if got.Status != "active" || !reflect.DeepEqual(eventTypes(producer), []string{"tenant.order_applied"}) {
				t.Errorf("status = %q, events %v, want only the applied order", got.Status, eventTypes(producer))
			}
		})
	}
}

// An order that is not newer than the one on the record, and any order of a
// deleted Organization, changes nothing.
func TestInternalLaunchTenant_AnOrderThatIsNotLaterChangesNothing(t *testing.T) {
	deleted := runningOrg()
	deleted.Status = "deleted"
	for name, tc := range map[string]struct {
		row       *store.Tenant
		orderedAt string
	}{
		"an older order":         {runningOrg(), "2026-10-30T09:30:00Z"},
		"the order of that time": {runningOrg(), "2026-11-01T08:00:00Z"},
		"a deleted Organization": {deleted, "2026-11-02T09:30:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			h, db, _ := overScriptedDatabase(t, tc.row)
			producer := &recordingProducer{}
			h.Producer = producer
			before := db.organization(t)
			rec := settle(h, strings.Replace(laterPlanOrder, "2026-11-02T09:30:00Z", tc.orderedAt, 1))
			if rec.Code != http.StatusOK {
				t.Errorf("status = %d %s, want 200", rec.Code, rec.Body)
			}
			if got := db.organization(t); !reflect.DeepEqual(got, before) {
				t.Errorf("the record changed:\n%+v\nwas\n%+v", got, before)
			}
			if len(producer.published) != 0 {
				t.Errorf("events = %v, want none", eventTypes(producer))
			}
		})
	}
}

// An order that could not be written answers 500, so that billing offers it
// again; offered again, it is applied.
func TestInternalLaunchTenant_AnOrderThatCouldNotBeWrittenIsOfferedAgain(t *testing.T) {
	h, db, _ := overScriptedDatabase(t, runningOrg())
	h.Producer = &recordingProducer{}
	db.failsToSet = "order_id"
	if rec := settle(h, laterPlanOrder); rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d %s, want 500", rec.Code, rec.Body)
	}
	if got := db.organization(t); got.PlanID != "s" {
		t.Fatalf("plan = %q after the failed write, want s", got.PlanID)
	}
	db.failsToSet = ""
	if rec := settle(h, laterPlanOrder); rec.Code != http.StatusOK {
		t.Errorf("offered again: status = %d %s, want 200", rec.Code, rec.Body)
	}
	if got := db.organization(t); got.PlanID != "m" {
		t.Errorf("offered again: plan = %q, want m", got.PlanID)
	}
}

// The first order launches the waiting Organization once, and what was ordered
// replaces what the create request wished, in the database and in the event.
func TestInternalLaunchTenant_TheFirstOrderIsStoredAndLaunches(t *testing.T) {
	row := boughtOrg()
	row.Status, row.PlanID, row.PackageSKU = statusPendingPayment, "xl", "plan.xl"
	h, db, _ := overScriptedDatabase(t, row)
	producer := &recordingProducer{}
	h.Producer = producer
	rec := settle(h, `{"order_id":"ord-1","package_sku":"plan.m","ordered_at":"2026-11-02T09:30:00Z",
	 "apps":["ghost"],"addons":["addon.dedicated-ip"]}`)
	if body := decode(t, rec); rec.Code != http.StatusOK || body["launched"] != true {
		t.Fatalf("answer = %d %v, want 200 and launched", rec.Code, body)
	}
	got := db.organization(t)
	if got.Status != "provisioning" || got.PlanID != "m" || got.PackageSKU != "plan.m" || got.OrderID != "ord-1" || got.OrderedAt == nil ||
		!reflect.DeepEqual(got.Apps, []string{"ghost"}) || !reflect.DeepEqual(got.AddOns, []string{"addon.dedicated-ip"}) {
		t.Errorf("the record does not hold what was ordered: %+v", got)
	}
	created := eventsByType(producer.published, "tenant.created")
	if len(created) != 1 || !strings.Contains(string(created[0].Data), `"plan.m"`) {
		t.Errorf("tenant.created = %v, want one that names plan.m", created)
	}
}
