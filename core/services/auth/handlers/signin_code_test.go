package handlers

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/valkey-io/valkey-go"
)

// atOnce presents the same code n times at the same moment and counts the
// answers by status and by body.
func atOnce(h *Handler, email, code string, n int) (map[int]int, map[string]int) {
	answers := make([]*httptest.ResponseRecorder, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range answers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			answers[i] = present(h, email, code)
		}(i)
	}
	close(start)
	wg.Wait()
	byStatus, byBody := map[int]int{}, map[string]int{}
	for _, a := range answers {
		byStatus[a.Code]++
		byBody[a.Body.String()]++
	}
	return byStatus, byBody
}

// The database would open a session for every request: only the code decides.
func TestACodeOpensOneSession(t *testing.T) {
	const requests = 40
	onEachStore(t, func(t *testing.T, c valkey.Client) {
		r := newSignOutRig(t)
		r.h.Valkey = c
		r.db.MatchExpectationsInOrder(false)
		for range requests {
			r.db.ExpectQuery("SELECT id, email").WillReturnRows(
				sqlmock.NewRows([]string{"id", "email", "name", "avatar_url", "role", "created_at", "updated_at"}).
					AddRow(ada.ID, ada.Email, ada.Name, "", ada.Role, time.Now(), time.Now()))
			r.db.ExpectExec("INSERT INTO refresh_tokens").WillReturnResult(sqlmock.NewResult(1, 1))
		}
		email := waitingCode(t, c)

		got, _ := atOnce(r.h, email, "123456", requests)
		if got[http.StatusOK] != 1 || got[http.StatusUnauthorized] != requests-1 {
			t.Errorf("answers by status %v, want one session and %d refusals", got, requests-1)
		}
		if again := refusalOf(t, present(r.h, email, "123456")); again["error"] != "invalid or expired code" {
			t.Errorf("the used code answered %v", again)
		}
	})
}

// Wrong codes that arrive together are counted one by one: no more of them are
// compared than a code allows.
func TestWrongCodesAtTheSameMomentAreAllCounted(t *testing.T) {
	onEachStore(t, func(t *testing.T, c valkey.Client) {
		h, email := &Handler{Valkey: c}, waitingCode(t, c)
		_, got := atOnce(h, email, "000000", 40)
		gone := got[`{"error":"invalid or expired code"}`+"\n"]
		if compared := 40 - gone; compared != magicMaxAttempts {
			t.Errorf("%d wrong codes were compared, want %d: %v", compared, magicMaxAttempts, got)
		}
	})
}

// A store that does not answer is not reported as a wrong code.
func TestAStoreThatFailsIsNoWrongCode(t *testing.T) {
	c := fakeClient(t)
	h, email := &Handler{Valkey: c}, waitingCode(t, c)
	c.Close()
	if rec := present(h, email, "123456"); rec.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500: %s", rec.Code, rec.Body)
	}
}
