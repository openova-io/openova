package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/openova-io/openova/core/services/auth/store"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

const lin = "lin@example.com"

// emptyDatabase is a schema of its own on the server AUTH_TEST_PG_URL names.
// The check round sets the variable and lets no test be skipped.
func emptyDatabase(t *testing.T) *sql.DB {
	t.Helper()
	base := os.Getenv("AUTH_TEST_PG_URL")
	if base == "" {
		t.Skip("AUTH_TEST_PG_URL names no PostgreSQL (with-postgres)")
	}
	server, err := sql.Open("postgres", base)
	if err != nil {
		t.Fatal(err)
	}
	schema := "auth_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := server.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	db, err := sql.Open("postgres", base+sep+"options=-c%20search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = server.Exec("DROP SCHEMA " + schema + " CASCADE")
		_ = server.Close()
	})
	return db
}

type erasureRig struct {
	*testing.T
	h      *Handler
	db     *sql.DB
	memory *endedsessionstest.Memory
}

func newErasureRig(t *testing.T) *erasureRig {
	t.Helper()
	db := emptyDatabase(t)
	memory := endedsessionstest.NewMemory()
	return &erasureRig{T: t, db: db, memory: memory, h: &Handler{
		Store: store.New(db), JWTSecret: []byte("test-secret"), Ended: endedsessions.New(memory),
	}}
}

// signIn is what every way to sign in ends with.
func (r *erasureRig) signIn(email string) *tokenResponse {
	r.Helper()
	user, err := r.h.findOrCreateUser(context.Background(), email, "Lin", "")
	if err != nil {
		r.Fatal(err)
	}
	pair, err := r.h.issueTokens(context.Background(), user, uuid.NewString())
	if err != nil {
		r.Fatal(err)
	}
	return pair
}

// use presents the access token to a service.
func (r *erasureRig) use(access string) int {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	w := httptest.NewRecorder()
	middleware.JWTAuth(r.h.JWTSecret, r.h.Ended)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(w, req)
	return w.Code
}

func (r *erasureRig) refresh(token string) int {
	body, _ := json.Marshal(map[string]string{"refresh_token": token})
	w := httptest.NewRecorder()
	r.h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/auth/refresh", strings.NewReader(string(body))))
	return w.Code
}

func (r *erasureRig) count(query string, args ...any) (n int) {
	r.Helper()
	if err := r.db.QueryRow(query, args...).Scan(&n); err != nil {
		r.Fatal(err)
	}
	return n
}

func (r *erasureRig) want(what string, got, want any) {
	r.Helper()
	if got != want {
		r.Errorf("%s: got %v, want %v", what, got, want)
	}
}

// answers are the answers that wait in the outbox, oldest first.
func (r *erasureRig) answers() (out []string) {
	r.Helper()
	due, err := r.h.Store.Outbox().ListDueOutbox(context.Background(), 100)
	if err != nil {
		r.Fatal(err)
	}
	for _, e := range due {
		r.want("subject", e.Subject, store.ErasureAnsweredSubject)
		var a struct {
			Removed, Kept []struct {
				What, Reason string
				Count        int
				Until        *string
			}
		}
		if err := json.Unmarshal(e.Payload, &a); err != nil || a.Removed == nil || a.Kept == nil {
			r.Fatalf("the answer %s: %v", e.Payload, err)
		}
		line := ""
		for _, x := range a.Removed {
			line += fmt.Sprintf("-%d %s;", x.Count, x.What)
		}
		for _, x := range a.Kept {
			line += fmt.Sprintf("+%d %s;", x.Count, x.What)
			r.want("the reason", x.Reason != "", true)
		}
		out = append(out, line)
	}
	return out
}

// erase hands the consumer the request as the bus delivers it.
func (r *erasureRig) erase(id, userID, email string) error {
	sum := sha256.Sum256([]byte(id + ":" + email))
	data, _ := json.Marshal(map[string]any{"erasureId": id, "userId": userID, "addressDigest": hex.EncodeToString(sum[:]), "keepMonths": 12})
	c := &ErasureRequestConsumer{Store: r.h.Store, Ended: r.h.Ended}
	return c.handle(context.Background(), &events.Event{ID: "ev", Type: store.ErasureRequestedSubject, Data: data})
}

func (r *erasureRig) mustErase(id, userID, email string) {
	r.Helper()
	if err := r.erase(id, userID, email); err != nil {
		r.Fatal(err)
	}
}

func TestErasedPersonSignsInAgainAsANewUser(t *testing.T) {
	r := newErasureRig(t)
	first, second, other := r.signIn(lin), r.signIn(lin), r.signIn("other@example.com")
	if err := r.h.Store.UpsertAuthProvider(context.Background(), first.User.ID, "google", "g-1"); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	r.mustErase(id, first.User.ID, lin)

	for what, pair := range map[string]*tokenResponse{"first": first, "second": second} {
		r.want(what+" session", r.use(pair.AccessToken), http.StatusUnauthorized)
		r.want(what+" refresh", r.refresh(pair.RefreshToken), http.StatusUnauthorized)
	}
	r.want("another person's session", r.use(other.AccessToken), http.StatusOK)
	linked, err := r.h.Store.FindUserByProvider(context.Background(), "google", "g-1")
	if err != nil || linked != nil {
		t.Errorf("the link to the provider still finds %v, %v", linked, err)
	}
	// Nothing of the person is left, also not in the record of the erasure.
	r.want("rows that name the person", r.count(`SELECT (SELECT count(*) FROM users WHERE email = $1) +
		(SELECT count(*) FROM erasures WHERE answer::text LIKE '%' || $1 || '%' OR answer::text LIKE '%' || $2 || '%') +
		(SELECT count(*) FROM event_outbox WHERE payload::text LIKE '%' || $1 || '%' OR payload::text LIKE '%' || $2 || '%')`, lin, first.User.ID), 0)

	back := r.signIn(lin)
	if back.User.ID == first.User.ID {
		t.Fatal("the person has the former id again")
	}
	r.want("the new session", r.use(back.AccessToken), http.StatusOK)

	// The bus delivers the request again: the new account is not met.
	r.mustErase(id, first.User.ID, lin)
	r.want("the new session after it", r.use(back.AccessToken), http.StatusOK)
	r.want("the new refresh after it", r.refresh(back.RefreshToken), http.StatusOK)
	line := "-2 " + erasedSessionsText + ";-1 " + erasedProvidersText + ";-1 " + erasedAccountText + ";"
	r.want("the answers", strings.Join(r.answers(), "|"), line+"|"+line)

	// The new account is erased by a request of its own.
	r.mustErase(uuid.NewString(), back.User.ID, lin)
	r.want("the new session at last", r.use(back.AccessToken), http.StatusUnauthorized)
}

// What the report says, as the person who reads it sees it.
const (
	erasedAccountText   = "sign-in account (mail address, name, picture, password)"
	erasedProvidersText = "links to an account at an identity provider"
	erasedSessionsText  = "open sign-ins"
	keptAccountText     = "another sign-in account with the same mail address"
)

func TestErasureDeliveredManyTimesAtOnceIsOne(t *testing.T) {
	r := newErasureRig(t)
	user := r.signIn(lin).User
	id := uuid.NewString()
	var all sync.WaitGroup
	for range 12 {
		all.Add(1)
		go func() {
			defer all.Done()
			if err := r.erase(id, user.ID, lin); err != nil {
				t.Error(err)
			}
		}()
	}
	all.Wait()
	answers := r.answers()
	r.want("answers", len(answers), 12)
	for _, a := range answers {
		r.want("an answer", a, "-1 "+erasedSessionsText+";-1 "+erasedAccountText+";")
	}
}

// The sessions cannot be ended: nothing is erased and nothing is answered, so
// the report goes on naming this service, and the next delivery does it all.
func TestErasureWithoutTheRecordOfEndedSessionsIsTriedAgain(t *testing.T) {
	r := newErasureRig(t)
	pair := r.signIn(lin)
	id := uuid.NewString()
	r.memory.SetDown(true)
	if err := r.erase(id, pair.User.ID, lin); err == nil {
		t.Error("the delivery is taken as done")
	}
	r.want("account and sign-in", r.count(`SELECT (SELECT count(*) FROM users) + (SELECT count(*) FROM refresh_tokens)`), 2)
	r.want("answers", len(r.answers()), 0)
	r.memory.SetDown(false)
	r.mustErase(id, pair.User.ID, lin)
	r.want("account after the next delivery", r.count(`SELECT count(*) FROM users`), 0)
	r.want("the session", r.use(pair.AccessToken), http.StatusUnauthorized)
}

func TestErasureOfAnAccountThatIsNotHere(t *testing.T) {
	r := newErasureRig(t)
	r.mustErase(uuid.NewString(), "an-id-of-another-sign-in-server", lin)
	// The same address in another account: it stays, and the report says so.
	pair := r.signIn("LIN@example.com")
	r.mustErase(uuid.NewString(), uuid.NewString(), lin)
	r.want("the other account's session", r.use(pair.AccessToken), http.StatusOK)
	r.want("the answers", strings.Join(r.answers(), "|"), "|+1 "+keptAccountText+";")
}

func TestErasureRequestThatCannotBeRead(t *testing.T) {
	r := newErasureRig(t)
	pair := r.signIn(lin)
	digest := strings.Repeat("0", 64)
	for _, data := range []string{``, `"text"`, `{}`,
		`{"erasureId":"x","userId":"` + pair.User.ID + `","addressDigest":"` + digest + `"}`,
		`{"erasureId":"` + uuid.NewString() + `","userId":"","addressDigest":"` + digest + `"}`,
		`{"erasureId":"` + uuid.NewString() + `","userId":"` + pair.User.ID + `","addressDigest":""}`,
	} {
		c := &ErasureRequestConsumer{Store: r.h.Store, Ended: r.h.Ended}
		if err := c.handle(context.Background(), &events.Event{ID: "ev", Data: json.RawMessage(data)}); err != nil {
			t.Errorf("request %s is delivered again for ever: %v", data, err)
		}
	}
	r.want("the session", r.use(pair.AccessToken), http.StatusOK)
	r.want("answers", len(r.answers()), 0)
}

// Sign-ins under way while the account goes: none of them leaves a session
// under the former id.
func TestErasureAgainstSignInsUnderWay(t *testing.T) {
	r := newErasureRig(t)
	ctx := context.Background()
	for round := range 5 {
		email := fmt.Sprintf("p%d@example.com", round)
		user := r.signIn(email).User
		var all sync.WaitGroup
		pairs := make([]*tokenResponse, 16)
		for i := range pairs {
			all.Add(1)
			go func() {
				defer all.Done()
				pairs[i], _ = r.h.issueTokens(ctx, user, uuid.NewString()) // an error after the account is gone
			}()
		}
		r.mustErase(uuid.NewString(), user.ID, email)
		all.Wait()
		for _, pair := range pairs {
			if pair != nil {
				r.want("a session under the former id", r.use(pair.AccessToken), http.StatusUnauthorized)
			}
		}
		r.want("sign-ins left", r.count(`SELECT count(*) FROM refresh_tokens WHERE user_id::text = $1`, user.ID), 0)
	}
}

// A database of the earlier release, with a person in it, and several copies
// of this one that start at the same moment.
func TestMigrationOfADatabaseWithRowsByManyCopies(t *testing.T) {
	r := newErasureRig(t)
	pair := r.signIn(lin)
	if _, err := r.db.Exec(`DROP TABLE erasures, event_outbox`); err != nil {
		t.Fatal(err)
	}
	start := func(db *sql.DB) {
		var all sync.WaitGroup
		for range 8 {
			all.Add(1)
			go func() {
				defer all.Done()
				defer func() {
					if p := recover(); p != nil {
						t.Errorf("a copy did not start: %v", p)
					}
				}()
				store.New(db)
			}()
		}
		all.Wait()
	}
	start(r.db)
	r.mustErase(uuid.NewString(), pair.User.ID, lin)
	r.want("accounts", r.count(`SELECT count(*) FROM users`), 0)
	for range 5 {
		start(emptyDatabase(t))
	}
}

// The superadmin of the configuration is there again at once: Afterwards runs
// for a request that is done, and only for one.
func TestErasedSuperadminIsSeededAgain(t *testing.T) {
	r := newErasureRig(t)
	runs := 0
	seed := func(ctx context.Context) {
		r.h.Store.SeedSuperadmin(ctx, lin, "Admin", "a-password")
		runs++
	}
	seed(context.Background())
	admin := r.signIn(lin).User
	c := &ErasureRequestConsumer{Store: r.h.Store, Ended: r.h.Ended, Afterwards: seed}
	data := fmt.Sprintf(`{"erasureId":%q,"userId":%q,"addressDigest":"%064d"}`, uuid.NewString(), admin.ID, 0)
	r.memory.SetDown(true)
	if err := c.handle(context.Background(), &events.Event{ID: "ev", Data: json.RawMessage(data)}); err == nil {
		t.Error("a failed erasure is taken as done")
	}
	r.want("runs after a failure", runs, 1)
	r.memory.SetDown(false)
	if err := c.handle(context.Background(), &events.Event{ID: "ev", Data: json.RawMessage(data)}); err != nil {
		t.Fatal(err)
	}
	r.want("runs", runs, 2)
	again := r.signIn(lin).User
	r.want("a new account of the role", again.ID != admin.ID && again.Role == "superadmin", true)
}
