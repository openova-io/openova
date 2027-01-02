package auth

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store/supportsessions"
)

// standingDesk is the sign-in server of a test: its answer, and what it was
// asked.
type standingDesk struct {
	refusal string
	err     error
	asked   []Person
	clock   time.Time
}

func (d *standingDesk) standing(t *testing.T) *Standing {
	d.clock = time.Now()
	st := NewStanding(func(_ context.Context, p Person) (string, error) {
		d.asked = append(d.asked, p)
		return d.refusal, d.err
	}, nil, nil, supportsessions.Directory(t.TempDir()))
	st.now = func() time.Time { return d.clock }
	return atRest(t, st)
}

func ownPayload(changes payload) payload {
	now := time.Now().Unix()
	return payload{"iss": testOwnIssuer, "sub": "a@b.example", "email": "A@b.example", "typ": "session",
		"tier": "admin", "pin_uid": "u-1", "iat": now - 60, "exp": now + 8*3600, "jti": "j-1"}.with(changes)
}

// TestValidateToken_RefusesAPersonWithoutStanding: a session is refused within
// a minute after its person lost it, and stays refused.
func TestValidateToken_RefusesAPersonWithoutStanding(t *testing.T) {
	key := rsaKey(t)
	desk := &standingDesk{}
	store := endedsessionstest.NewMemory()
	cfg := &Config{LocalPublicKey: &key.PublicKey, LocalKeyID: "own-kid", LocalIssuer: testOwnIssuer,
		Ended: endedsessions.New(store), Standing: desk.standing(t)}
	raw := signedJWT(t, key, `{"alg":"RS256","kid":"own-kid"}`, ownPayload(nil).json(t))
	validate := func() error {
		_, err := cfg.ValidateToken(t.Context(), raw)
		return err
	}

	for range 3 {
		if err := validate(); err != nil {
			t.Fatalf("a person in good standing: %v", err)
		}
	}
	if len(desk.asked) != 1 {
		t.Errorf("asked %d times for three requests; want once", len(desk.asked))
	}
	desk.refusal = "the user was deleted"
	desk.clock = desk.clock.Add(59 * time.Second)
	if err := validate(); !errors.Is(err, ErrNoStanding) {
		t.Fatalf("a deleted person after 59 seconds: %v; want ErrNoStanding", err)
	}
	// Another replica, which never asked, finds the session in the record.
	cfg.Standing = nil
	if err := validate(); !errors.Is(err, endedsessions.ErrEnded) {
		t.Errorf("on another replica: %v; want ErrEnded", err)
	}
	// The person's next sign-in is another session.
	next := signedJWT(t, key, `{"alg":"RS256","kid":"own-kid"}`, ownPayload(payload{"jti": "j-2"}).json(t))
	if _, err := cfg.ValidateToken(t.Context(), next); err != nil {
		t.Errorf("the next sign-in: %v", err)
	}
}

// TestCheckStanding_AnOutageChangesNothing: while the sign-in server cannot be
// asked, the last answer stands and a session without one is admitted.
func TestCheckStanding_AnOutageChangesNothing(t *testing.T) {
	key := rsaKey(t)
	token := func(id string) string {
		return signedJWT(t, key, `{"alg":"RS256"}`, ownPayload(payload{"jti": id}).json(t))
	}
	desk := &standingDesk{err: errors.New("down")}
	st := desk.standing(t)
	if err := CheckStanding(t.Context(), st, nil, token("j-1")); err != nil {
		t.Errorf("never answered about: %v; want admitted", err)
	}
	desk.refusal, desk.err = "the user is disabled", nil
	if err := CheckStanding(t.Context(), st, nil, token("j-2")); !errors.Is(err, ErrNoStanding) {
		t.Fatalf("a disabled person: %v; want ErrNoStanding", err)
	}
	desk.refusal, desk.err = "", errors.New("down")
	desk.clock = desk.clock.Add(time.Minute)
	if err := CheckStanding(t.Context(), st, nil, token("j-2")); !errors.Is(err, ErrNoStanding) {
		t.Errorf("a refused session in an outage: %v; want still refused", err)
	}
}

// TestCheckStanding_ARealmTokenIsRefusedNotEnded: the record names a realm
// token by the browser's sign-in, and the next token of it may be good.
func TestCheckStanding_ARealmTokenIsRefusedNotEnded(t *testing.T) {
	now := time.Now().Unix()
	raw := signedJWT(t, rsaKey(t), `{"alg":"RS256"}`, payload{"iss": testRealmIssuer, "sub": "u-1", "email": "a@b.example",
		"typ": "Bearer", "azp": testClient, "sid": "browser", "iat": now, "exp": now + 900,
		"realm_access": map[string]any{"roles": []string{"offline_access", "catalyst-owner", "catalyst-admin"}}}.json(t))
	desk := &standingDesk{refusal: "the user lost the role"}
	store := endedsessionstest.NewMemory()
	if err := CheckStanding(t.Context(), desk.standing(t), endedsessions.New(store), raw); !errors.Is(err, ErrNoStanding) {
		t.Fatalf("%v; want ErrNoStanding", err)
	}
	if n := store.Len(); n != 0 {
		t.Errorf("%d entries in the record; want none", n)
	}
	want := Person{Email: "a@b.example", RealmUser: "u-1", RealmToken: true, Roles: "catalyst-admin catalyst-owner"}
	if len(desk.asked) != 1 || desk.asked[0] != want {
		t.Errorf("asked about %+v; want %+v", desk.asked, want)
	}
}

func TestStampPerson(t *testing.T) {
	key := rsaKey(t)
	for name, tc := range map[string]struct {
		claims payload
		want   Person
		ok     bool
	}{
		"by code, admin":           {nil, Person{Email: "a@b.example", CodeUser: "u-1", Admin: true}, true},
		"by code, viewer":          {payload{"tier": "viewer"}, Person{Email: "a@b.example", CodeUser: "u-1"}, true},
		"admin on an Organization": {payload{"tier": "org-admin", "sovereign_tier": "admin"}, Person{Email: "a@b.example", CodeUser: "u-1", Admin: true}, true},
		"hand-over":                {payload{"tier": "owner", "pin_uid": nil, "keycloak_uid": "k-1"}, Person{Email: "a@b.example", RealmUser: "k-1", Admin: true}, true},
		"names no user":            {payload{"tier": "owner", "pin_uid": nil}, Person{Email: "a@b.example"}, true},
		"support session": {payload{"tier": "owner", "pin_uid": nil, "keycloak_uid": "k-1", "support_session": true, "initiated_by": " Ada@B.example"},
			Person{Email: "a@b.example", RealmUser: "k-1", Admin: true, Initiator: "ada@b.example"}, true},
		"support session, no user": {payload{"tier": "owner", "pin_uid": nil, "support_session": true, "initiated_by": "ada@b.example"},
			Person{Email: "a@b.example", Initiator: "ada@b.example"}, true},
		"realm token without a subject": {payload{"typ": "Bearer", "sub": nil, "realm_access": map[string]any{"roles": []string{"catalyst-admin"}}},
			Person{Email: "a@b.example", RealmToken: true, Roles: "catalyst-admin"}, true},
		"an agent":             {payload{"typ": "agent"}, Person{Email: "a@b.example"}, false},
		"the operator's tools": {payload{"typ": nil, "tier": "owner"}, Person{Email: "a@b.example"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := readPersonStamp(signedJWT(t, key, `{"alg":"RS256"}`, ownPayload(tc.claims).json(t)))
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := s.person(); got != tc.want || ok != tc.ok {
				t.Errorf("person() = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// TestStanding_AsksOnceForManyRequests: the requests of one page ask together,
// a browser that went away does not cut the question, and the answers of
// sessions nobody uses are dropped.
func TestStanding_AsksOnceForManyRequests(t *testing.T) {
	var asked atomic.Int32
	st := NewStanding(func(ctx context.Context, _ Person) (string, error) {
		asked.Add(1)
		return "", ctx.Err()
	}, nil, nil, supportsessions.Directory(t.TempDir()))
	atRest(t, st)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { st.refusal(gone, standingKey{session: "s"}) })
	}
	wg.Wait()
	if n := asked.Load(); n != 1 {
		t.Errorf("asked %d times; want once", n)
	}
	st.now = func() time.Time { return time.Now().Add(2 * standingForget) }
	st.refusal(t.Context(), standingKey{session: "other"})
	if n := len(st.answers); n != 1 {
		t.Errorf("%d answers kept; want only the used one", n)
	}
}
