package recordoverlap

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/tenant/handlers"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// People change Organizations another process has claimed, and that change does
// not end while they wait. Every one of them is told so in the same words. The
// end of the wait reaches some of them through the database, as an error of a
// read, and others as the end of their own time: that makes no difference. Nor
// does it matter whether they waited for the other process, or for somebody in
// this one who waits for it.
func TestAWaitInVainIsAlwaysToldTheSameWay(t *testing.T) {
	t.Run("one person each", func(t *testing.T) { waitInVain(t, 120, 1) })
	t.Run("four people each", func(t *testing.T) { waitInVain(t, 40, 4) })
}

// waitInVain lets people change each of the Organizations, one shortly after
// the other.
func waitInVain(t *testing.T, organizations, people int) {
	db := newDatabase(t)
	s := store.New(client, db)
	h := &handlers.Handler{Store: s, Producer: &broker{created: map[string]int{}}}
	waiting := organizations * people
	answers := make([]*httptest.ResponseRecorder, waiting)
	var changes []func()
	for i := range organizations {
		o := newOrganization(t, s, active)
		must(t, s.AddMember(t.Context(), &store.Member{TenantID: o.ID, UserID: "owner", Role: "owner"}))
		_, err := client.Database(db).Collection("tenant_changes").InsertOne(t.Context(),
			bson.D{{Key: "_id", Value: o.ID + "|1"}, {Key: "tenant_id", Value: o.ID}, {Key: "n", Value: int64(1)},
				{Key: "at", Value: time.Now().UTC()}})
		must(t, err)
		for j := range people {
			changes = append(changes, func() {
				time.Sleep(time.Duration(8*j) * time.Millisecond)
				answers[i*people+j] = edit.send(t.Context(), h, o.ID)
			})
		}
	}
	atOnce(changes...)
	other := 0
	for _, a := range answers {
		if a.Code != http.StatusServiceUnavailable || !strings.Contains(a.Body.String(), "still running, try again") {
			other++
			t.Logf("answered %d %s", a.Code, a.Body)
		}
	}
	if other > 0 {
		t.Errorf("of %d people who waited in vain, %d were not told that another change runs", waiting, other)
	}
}
