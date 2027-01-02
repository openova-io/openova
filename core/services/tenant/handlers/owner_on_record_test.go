package handlers

import (
	"encoding/json"
	"net/http"
	"testing"
)

// The creation of an Organization is two writes, the owner's row and the
// Organization. Whichever of them fails once, the customer gets an error and
// nothing he can see is there; the same request again makes the Organization,
// and its owner passes what the checkout asks: his role in the list of members.
func TestACreationThatFailedOnceIsCompletedByTheSameRequest(t *testing.T) {
	const order = `{"slug":"acme","name":"Acme","plan_id":"s"}`
	for _, failing := range []string{"members", "tenants"} {
		t.Run(failing, func(t *testing.T) {
			db := &fakeDatabase{}
			db.refuseInsert = func(collection string) bool {
				if collection != failing {
					return false
				}
				db.refuseInsert = nil
				return true
			}
			service, _ := serviceOver(t, db, false)
			if code, answer := send(service, http.MethodPost, "/organizations", order); code != http.StatusServiceUnavailable {
				t.Fatalf("the first request answered %d %s, want an error", code, answer)
			}
			if db.refuseInsert != nil {
				t.Fatal("no write failed: this test proves nothing")
			}
			if n := len(db.all("tenants")); n != 0 {
				t.Fatalf("%d Organizations stay from the failed request", n)
			}
			if code, answer := send(service, http.MethodGet, "/organizations", ""); code != http.StatusOK || listed(t, answer) != 0 {
				t.Fatalf("the customer's list after the failed request: %d %s, want none", code, answer)
			}

			code, answer := send(service, http.MethodPost, "/organizations", order)
			if code != http.StatusCreated {
				t.Fatalf("the repeated request answered %d %s", code, answer)
			}
			var made struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal([]byte(answer), &made); err != nil || made.ID == "" {
				t.Fatalf("the repeated request answered %s (%v)", answer, err)
			}
			code, answer = send(service, http.MethodGet, "/organizations/"+made.ID+"/members", "")
			var members []struct {
				UserID string `json:"user_id"`
				Role   string `json:"role"`
			}
			if err := json.Unmarshal([]byte(answer), &members); code != http.StatusOK || err != nil {
				t.Fatalf("the members: %d %s (%v)", code, answer, err)
			}
			if len(members) != 1 || members[0].UserID != "u-1" || members[0].Role != roleOwner {
				t.Errorf("the members are %+v, want the owner alone", members)
			}
		})
	}
}

// listed counts the entries of a list that may be absent.
func listed(t *testing.T, answer string) int {
	t.Helper()
	var list []any
	if err := json.Unmarshal([]byte(answer), &list); err != nil {
		t.Fatalf("%s: %v", answer, err)
	}
	return len(list)
}
