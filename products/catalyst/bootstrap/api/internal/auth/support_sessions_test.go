package auth

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openova-io/openova/core/services/shared/sessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store/supportsessions"
)

// supportDesk is the sign-in server of a support session.
type supportDesk struct {
	mu      sync.Mutex
	refusal string
	failing bool // ends no session
	away    bool // answers no question
	asked   int
	ended   []string
	users   map[string]string // address by user id
}

func (d *supportDesk) UserEmail(_ context.Context, userID string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.away {
		return "", errors.New("no answer")
	}
	return d.users[userID], nil
}

func (d *supportDesk) UserIDByEmail(_ context.Context, email string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.away {
		return "", errors.New("no answer")
	}
	for id, address := range d.users {
		if address == email {
			return id, nil
		}
	}
	return "", nil
}

// rename gives the user another address; "" deletes the user.
func (d *supportDesk) rename(userID, email string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if email == "" {
		delete(d.users, userID)
		return
	}
	d.users[userID] = email
}

// standing is one replica of the API over the register in dir.
func (d *supportDesk) standing(t *testing.T, dir string) *Standing {
	return atRest(t, NewStanding(func(context.Context, Person) (string, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.asked++
		if d.away {
			return "", errors.New("no answer")
		}
		return d.refusal, nil
	}, func(ctx context.Context, email string) error {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.failing {
			return errors.New("no answer")
		}
		d.ended = append(d.ended, email)
		return ctx.Err()
	}, d, supportsessions.Directory(dir)))
}

// atRest lets the test wait at its end for the sweep that st may still run: it
// writes into the register, whose folder is removed then.
func atRest(t *testing.T, st *Standing) *Standing {
	t.Cleanup(func() {
		for busy := true; busy; time.Sleep(time.Millisecond) {
			st.mu.Lock()
			busy = st.sweeping
			st.mu.Unlock()
		}
	})
	return st
}

func (d *supportDesk) set(refusal string, failing bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refusal, d.failing = refusal, failing
}

func (d *supportDesk) seen() (asked int, ended []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.asked, slices.Clone(d.ended)
}

var supportClaims = payload{"typ": sessions.TypSession, "jti": "s-1", "support_session": true, "keycloak_uid": "u-9", "pin_uid": nil,
	"email": "Support+a@org.example", "initiated_by": "a@b.example"}

// TestStanding_EndsTheSupportUsersSessions: the support session sends no
// request after the removal; those of a colleague carry the ending.
func TestStanding_EndsTheSupportUsersSessions(t *testing.T) {
	const support = "support+a@org.example"
	for name, tc := range map[string]struct {
		claims  payload
		remove  bool
		failing time.Duration
		want    []string
	}{
		"a removed administrator":            {supportClaims, true, 0, []string{support, support}},
		"while the sign-in server is away":   {supportClaims, true, time.Hour, []string{support, support}},
		"an administrator who stays":         {supportClaims, false, 0, nil},
		"a removed person's own session":     {nil, true, 0, nil},
		"a support session without its name": {supportClaims.with(payload{"initiated_by": nil}), true, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			key := rsaKey(t)
			synctest.Test(t, func(t *testing.T) {
				raw := signedJWT(t, key, `{"alg":"RS256"}`, ownPayload(tc.claims).json(t))
				colleague := signedJWT(t, key, `{"alg":"RS256"}`, ownPayload(payload{"jti": "s-2", "email": "colleague@b.example"}).json(t))
				desk := &supportDesk{failing: tc.failing > 0}
				standing := desk.standing(t, t.TempDir())
				// The colleague works on: a request each ten seconds.
				work := func(d time.Duration) {
					for range d / (10 * time.Second) {
						time.Sleep(10 * time.Second)
						browser, closed := context.WithCancel(t.Context())
						_ = CheckStanding(browser, standing, nil, colleague)
						closed()
						synctest.Wait()
					}
				}
				for range 3 {
					if err := CheckStanding(t.Context(), standing, nil, raw); err != nil {
						t.Fatalf("before the removal: %v", err)
					}
				}
				work(time.Hour)
				if _, ended := desk.seen(); len(ended) != 0 {
					t.Fatalf("ended %v before the removal", ended)
				}
				if tc.remove {
					desk.set("the administrator was deleted", tc.failing > 0)
				}
				work(tc.failing)
				if tc.remove {
					desk.set("the administrator was deleted", false)
				}
				work(90 * time.Second)
				if _, ended := desk.seen(); !slices.Equal(ended, tc.want) {
					t.Errorf("ended %v within 90 seconds; want %v", ended, tc.want)
				}
				// Without a request nothing is asked.
				asked, _ := desk.seen()
				time.Sleep(24 * time.Hour)
				synctest.Wait()
				if now, _ := desk.seen(); now != asked {
					t.Error("asked without a request")
				}
				// The session and each sign-in made with it are over.
				work(10 * time.Second)
				if left, _, err := standing.register.Open(time.Now()); len(left) != 0 || err != nil {
					t.Errorf("%d support sessions still kept (%v); want none", len(left), err)
				}
			})
		})
	}
}

// TestStanding_ARefusedSupportSessionEndsAtOnce: its own refused request ends
// the support user's sessions, without a wait for the next look.
func TestStanding_ARefusedSupportSessionEndsAtOnce(t *testing.T) {
	raw := signedJWT(t, rsaKey(t), `{"alg":"RS256"}`, ownPayload(supportClaims).json(t))
	synctest.Test(t, func(t *testing.T) {
		desk := &supportDesk{refusal: "the administrator was deleted"}
		if err := CheckStanding(t.Context(), desk.standing(t, t.TempDir()), nil, raw); !errors.Is(err, ErrNoStanding) {
			t.Fatalf("the session: %v; want ErrNoStanding", err)
		}
		synctest.Wait()
		if _, ended := desk.seen(); !slices.Equal(ended, []string{"support+a@org.example"}) {
			t.Errorf("ended %v; want the support user's", ended)
		}
	})
}
