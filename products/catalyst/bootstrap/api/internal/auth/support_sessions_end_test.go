package auth

import (
	"context"
	"crypto/rsa"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
)

// idOfA is the user id of a@b.example, by which the members list of the console
// gives access.
const idOfA = "9b2f-uuid-of-a"

// site is an installation: the volume of its API, its record of ended sessions
// and its sign-in server. Each replica, and each new start, is a new Standing.
type site struct {
	supportDesk
	t      *testing.T
	key    *rsa.PrivateKey
	dir    string
	store  *endedsessionstest.Memory
	record *endedsessions.Record
}

func newSite(t *testing.T, key *rsa.PrivateKey) *site {
	s := &site{t: t, key: key, dir: filepath.Join(t.TempDir(), "register"), store: endedsessionstest.NewMemory()}
	s.record = endedsessions.New(s.store)
	s.users = map[string]string{idOfA: "a@b.example", "id-of-c": "c@b.example"}
	return s
}

// start is a replica whose clock is ahead by the given time.
func (s *site) start(ahead time.Duration) *Standing {
	st := s.standing(s.t, s.dir)
	st.now = func() time.Time { return time.Now().Add(ahead) }
	return st
}

func (s *site) token(changes payload) string {
	s.t.Helper()
	return signedJWT(s.t, s.key, `{"alg":"RS256"}`, ownPayload(supportClaims).with(payload{"iat": time.Now().Unix()}).with(changes).json(s.t))
}

func (s *site) check(st *Standing, token string) error {
	s.t.Helper()
	return CheckStanding(s.t.Context(), st, s.record, token)
}

func (s *site) remove(st *Standing, person string) {
	s.t.Helper()
	settle, err := st.EndPerson(s.t.Context(), s.record, person)
	if err != nil {
		s.t.Fatal(err)
	}
	settle(s.t.Context(), true)
	synctest.Wait()
}

func (s *site) admitted(st *Standing, what, token string) {
	s.t.Helper()
	if err := s.check(st, token); err != nil {
		s.t.Errorf("%s: %v; want admitted", what, err)
	}
}

func (s *site) refused(st *Standing, what, token string) {
	s.t.Helper()
	if err := s.check(st, token); !errors.Is(err, ErrNoStanding) {
		s.t.Errorf("%s: %v; want ErrNoStanding", what, err)
	}
}

func inSite(t *testing.T, test func(t *testing.T, s *site)) {
	key := rsaKey(t)
	synctest.Test(t, func(t *testing.T) { test(t, newSite(t, key)) })
}

// TestRemoval_EndsEachSupportSessionForGood: the sign-in server never refuses
// anybody here (the person got the access back, or it never heard of the
// removal), so only the register says that the sessions ended.
func TestRemoval_EndsEachSupportSessionForGood(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		one, other := s.start(0), s.start(0)
		quiet := s.token(nil)
		unseen := s.token(payload{"jti": "s-unseen"}) // no replica saw it before the removal
		second := s.token(payload{"jti": "s-2", "email": "support+a@second.example"})
		colleague := s.token(payload{"jti": "s-3", "email": "support+c@org.example", "initiated_by": "c@b.example"})
		own := s.token(payload{"jti": "s-4", "support_session": nil, "initiated_by": nil, "email": "bob@b.example", "sub": "bob@b.example"})
		for what, token := range map[string]string{"quiet": quiet, "second": second, "colleague": colleague, "own": own} {
			s.admitted(one, what, token)
		}
		time.Sleep(time.Hour)
		s.remove(one, " A@b.example")
		for range 2 {
			s.remove(other, "a@b.example") // a second time, on another replica
		}
		for name, st := range map[string]*Standing{"the same replica": one, "another": other, "one that started later": s.start(0)} {
			s.refused(st, name, quiet)
			s.refused(st, name+", a session it never saw", unseen)
			s.refused(st, name+", another Organization", second)
			s.admitted(st, name+", a colleague's support session", colleague)
			s.admitted(st, name+", another person", own)
		}
		// The other services read the record.
		ids := []string{"jti:s-1", "jti:s-2"}
		for _, id := range ids {
			if err := s.record.Check(t.Context(), endedsessions.Session{ID: id, IssuedAt: time.Now()}); !errors.Is(err, endedsessions.ErrEnded) {
				t.Errorf("%s in the record: %v; want ErrEnded", id, err)
			}
		}
		if _, ended := s.seen(); !slices.Contains(ended, "support+a@org.example") || !slices.Contains(ended, "support+a@second.example") || slices.Contains(ended, "support+c@org.example") {
			t.Errorf("ended at the sign-in server: %v", ended)
		}
		// The person's own next sign-in is good, and stays good.
		time.Sleep(10 * time.Second)
		again := s.token(payload{"jti": "s-6", "support_session": nil, "initiated_by": nil, "email": "a@b.example", "sub": "a@b.example"})
		for range 3 {
			s.admitted(one, "the person's own sign-in after the removal", again)
			time.Sleep(time.Minute)
		}
		// A new grant: the next support session is good, the old ones are not.
		time.Sleep(5 * time.Minute)
		late := s.start(0)
		s.admitted(late, "a support session after the new grant", s.token(payload{"jti": "s-5"}))
		time.Sleep(6 * time.Hour)
		s.refused(s.start(0), "hours and a start later", quiet)
	})
}

// TestRemoval_ClocksMayDiffer: the replica that dated the session and the one
// that dates the removal are a minute apart, either way.
func TestRemoval_ClocksMayDiffer(t *testing.T) {
	for _, ahead := range []time.Duration{-time.Minute, time.Minute} {
		t.Run(ahead.String(), func(t *testing.T) {
			inSite(t, func(t *testing.T, s *site) {
				token := s.token(payload{"iat": time.Now().Add(ahead).Unix()})
				s.admitted(s.start(ahead), "before", token)
				s.remove(s.start(0), "a@b.example")
				s.refused(s.start(ahead), "the replica with the other clock", token)
				s.refused(s.start(0), "the replica of the removal", token)
			})
		})
	}
}

// TestRemoval_AtTheSignInServerIsSeenAfterAStart: the administrator was removed
// while the API was away and the support session sends no request any more.
func TestRemoval_AtTheSignInServerIsSeenAfterAStart(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		token := s.token(nil)
		s.admitted(s.start(0), "before", token)
		s.set("the administrator was deleted", true)
		later := s.start(0)
		later.Resume(s.record)
		synctest.Wait()
		// The first ending fails; those after it ride on a colleague's requests.
		s.set("", false) // and the administrator is back: the session stays ended
		colleague := s.token(payload{"jti": "s-3", "email": "support+c@org.example", "initiated_by": "c@b.example"})
		for range 9 {
			time.Sleep(10 * time.Second)
			s.admitted(later, "a colleague", colleague)
			synctest.Wait()
		}
		if _, ended := s.seen(); !slices.Equal(ended, []string{"support+a@org.example", "support+a@org.example"}) {
			t.Errorf("ended %v; want the support user's sessions twice", ended)
		}
		s.refused(later, "after the new grant", token)
		s.refused(s.start(0), "after another start", token)
	})
}

// TestRemoval_IsRefusedWithoutItsRegister: a removal that cannot be written
// down is none, and no session is admitted that nobody can judge.
func TestRemoval_IsRefusedWithoutItsRegister(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		st, token := s.start(0), s.token(nil)
		s.admitted(st, "before", token)
		if err := os.Rename(s.dir, s.dir+".away"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.EndPerson(s.t.Context(), s.record, "a@b.example"); !errors.Is(err, ErrSessionCheckUnavailable) {
			t.Errorf("the removal: %v; want ErrSessionCheckUnavailable", err)
		}
		if err := s.check(st, token); !errors.Is(err, ErrSessionCheckUnavailable) {
			t.Errorf("the session: %v; want ErrSessionCheckUnavailable", err)
		}
		if err := os.Rename(s.dir+".away", s.dir); err != nil {
			t.Fatal(err)
		}
		s.admitted(st, "once it is back, nothing was removed", token)
	})
}

// TestRemoval_SurvivesAnAwayRecord: the record of the other services is away
// during the removal and the program stops before it is back.
func TestRemoval_SurvivesAnAwayRecord(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		token := s.token(nil)
		own := endedsessions.Session{ID: "jti:own", Persons: []string{"a@b.example"}, IssuedAt: time.Now()}
		first := s.start(0)
		s.admitted(first, "before", token)
		if _, err := first.EndPerson(s.t.Context(), s.record, "a@b.example"); err != nil { // and stops here
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		later := s.start(0)
		s.refused(later, "after the start", token)
		s.store.SetDown(true)
		later.Resume(s.record)
		synctest.Wait()
		s.store.SetDown(false)
		if err := s.record.Check(t.Context(), own); err != nil {
			t.Fatalf("the record was away: %v", err)
		}
		time.Sleep(standingLife)
		s.refused(later, "its next request", token)
		synctest.Wait()
		if err := s.record.Check(t.Context(), own); !errors.Is(err, endedsessions.ErrEnded) {
			t.Errorf("once the record is back: %v; want ErrEnded", err)
		}
	})
}

// TestRemoval_WithoutAnOutcomeHolds: a removal that was not made ends nothing;
// one whose program stopped before it could say holds after a minute.
func TestRemoval_WithoutAnOutcomeHolds(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		st, token := s.start(0), s.token(nil)
		settle, err := st.EndPerson(s.t.Context(), s.record, "a@b.example")
		if err != nil {
			t.Fatal(err)
		}
		settle(t.Context(), false)
		time.Sleep(time.Hour)
		s.admitted(st, "after a removal that was not made", token)
		if _, err := st.EndPerson(s.t.Context(), s.record, "a@b.example"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(59 * time.Second)
		s.admitted(s.start(0), "while the outcome is open", token)
		time.Sleep(time.Second)
		s.refused(s.start(0), "a minute later", token)
	})
}

// TestSupportSession_WaitsForTheFirstAnswer: nobody can say after a start
// whether the administrator is still one while the sign-in server is away.
func TestSupportSession_WaitsForTheFirstAnswer(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		token := s.token(nil)
		st := s.start(0)
		s.away = true
		if err := s.check(st, token); !errors.Is(err, ErrSessionCheckUnavailable) {
			t.Errorf("never answered about: %v; want ErrSessionCheckUnavailable", err)
		}
		synctest.Wait()
		s.away = false
		time.Sleep(standingRetry)
		s.admitted(st, "answered", token)
		synctest.Wait()
		s.away = true
		time.Sleep(time.Hour)
		s.admitted(st, "the last answer stands", token)
	})
}

// TestRemoval_TogetherWithRequests: two removals and the requests of many
// sessions on two replicas at once.
func TestRemoval_TogetherWithRequests(t *testing.T) {
	s := newSite(t, rsaKey(t))
	replicas := []*Standing{s.start(0), s.start(0)}
	gone, stays := s.token(nil), s.token(payload{"jti": "s-3", "email": "support+c@org.example", "initiated_by": "c@b.example"})
	var wg sync.WaitGroup
	for i := range 40 {
		st := replicas[i%2]
		wg.Go(func() {
			_ = CheckStanding(t.Context(), st, s.record, gone)
			if err := CheckStanding(t.Context(), st, s.record, stays); err != nil {
				t.Errorf("a colleague: %v", err)
			}
		})
		if i%20 == 10 {
			wg.Go(func() {
				settle, err := st.EndPerson(s.t.Context(), s.record, "a@b.example")
				if err != nil {
					t.Error(err)
					return
				}
				settle(context.WithoutCancel(t.Context()), true)
				if err := CheckStanding(t.Context(), st, s.record, gone); !errors.Is(err, ErrNoStanding) {
					t.Errorf("after the removal: %v; want ErrNoStanding", err)
				}
			})
		}
	}
	wg.Wait()
	for _, st := range replicas {
		s.refused(st, "after both removals", gone)
	}
}

// TestCheckStanding_ARefusedSessionStaysRefused: the person was refused once,
// while the shared record could not be written. Neither a start nor a new grant
// brings the session back; the next sign-in is good.
func TestCheckStanding_ARefusedSessionStaysRefused(t *testing.T) {
	for name, claims := range map[string]payload{"support session": nil,
		"own session": {"support_session": nil, "initiated_by": nil, "email": "bob@b.example", "sub": "bob@b.example"}} {
		t.Run(name, func(t *testing.T) {
			inSite(t, func(t *testing.T, s *site) {
				s.store.SetDown(true)
				token := s.token(claims)
				s.set("the user is disabled", true)
				s.refused(s.start(0), "a disabled person", token)
				s.set("", true)
				later := s.start(0)
				s.refused(later, "enabled again, after a start", token)
				s.admitted(later, "the next sign-in", s.token(payload{"jti": "s-next"}.with(claims)))
			})
		})
	}
}

// ownOfA is a sign-in by code of the administrator a@b.example.
var ownOfA = payload{"jti": "own-a", "support_session": nil, "initiated_by": nil, "keycloak_uid": nil, "pin_uid": idOfA,
	"email": "a@b.example", "sub": "a@b.example"}

// TestRemoval_ByTheUserIDEndsTheSupportSessions: the access was given by the
// user id, as the members list of the console does, and a support session names
// its opener by address. The sign-in server never refuses anybody here.
func TestRemoval_ByTheUserIDEndsTheSupportSessions(t *testing.T) {
	for name, meanwhile := range map[string]func(s *site){
		"the user as it was":              func(*site) {},
		"the user has another address":    func(s *site) { s.rename(idOfA, "a-new@b.example") },
		"the user was deleted":            func(s *site) { s.rename(idOfA, "") },
		"another user has the address":    func(s *site) { s.rename(idOfA, ""); s.rename("id-of-d", "a@b.example") },
		"the user has an address no more": func(s *site) { s.users[idOfA] = " " },
	} {
		t.Run(name, func(t *testing.T) {
			inSite(t, func(t *testing.T, s *site) {
				st, other := s.start(0), s.start(0)
				own, support := s.token(ownOfA), s.token(nil)
				colleague := s.token(payload{"jti": "s-3", "email": "support+c@org.example", "initiated_by": "c@b.example"})
				for what, token := range map[string]string{"own": own, "support": support, "colleague": colleague} {
					s.admitted(st, what+", before", token)
				}
				time.Sleep(time.Hour)
				meanwhile(s)
				s.remove(st, idOfA)
				for range 2 {
					for what, st := range map[string]*Standing{"the same replica": st, "another": other, "one that started later": s.start(0)} {
						s.refused(st, what+", own session", own)
						s.refused(st, what+", support session", support)
						s.admitted(st, what+", a colleague's support session", colleague)
					}
					time.Sleep(time.Hour)
				}
			})
		})
	}
}

// TestRemoval_ByTheUserIDMeetsASessionNeverSeen: no replica saw the support
// session before the removal, and none knows the user id of its opener.
func TestRemoval_ByTheUserIDMeetsASessionNeverSeen(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		support, renamed := s.token(nil), s.token(payload{"jti": "s-7", "initiated_by": "a-old@b.example"})
		s.remove(s.start(0), idOfA)
		s.refused(s.start(0), "its first request", support)
		s.rename(idOfA, "a-old@b.example") // the address it was opened with
		s.refused(s.start(0), "the first request of one opened under another address", renamed)
		time.Sleep(5 * time.Minute)
		s.admitted(s.start(0), "one opened after the removal", s.token(payload{"jti": "s-8", "initiated_by": "a-old@b.example"}))
	})
}

// TestRemoval_ByTheUserIDEndsTheSignInsOfItsAddress: the other services and the
// sign-in server know the person by address.
func TestRemoval_ByTheUserIDEndsTheSignInsOfItsAddress(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		s.remove(s.start(0), idOfA)
		for _, person := range []string{idOfA, "a@b.example"} {
			if err := s.record.Check(t.Context(), endedsessions.Session{ID: "jti:x", Persons: []string{person}, IssuedAt: time.Now()}); !errors.Is(err, endedsessions.ErrEnded) {
				t.Errorf("a session of %s in the record: %v; want ErrEnded", person, err)
			}
		}
		if _, ended := s.seen(); !slices.Contains(ended, "a@b.example") {
			t.Errorf("ended at the sign-in server: %v; want a@b.example", ended)
		}
	})
}

// TestRemoval_ByTheUserIDWaitsForTheSignInServer: nobody can say whose support
// sessions end, so the removal is none and nothing ends. A removal by address
// asks nobody.
func TestRemoval_ByTheUserIDWaitsForTheSignInServer(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		st, own, support := s.start(0), s.token(ownOfA), s.token(nil)
		s.admitted(st, "own, before", own)
		s.admitted(st, "support, before", support)
		synctest.Wait()
		s.away = true
		if _, err := st.EndPerson(t.Context(), s.record, idOfA); !errors.Is(err, ErrSessionCheckUnavailable) {
			t.Errorf("the removal: %v; want ErrSessionCheckUnavailable", err)
		}
		time.Sleep(time.Hour)
		s.admitted(st, "own, nothing was removed", own)
		s.admitted(st, "support, nothing was removed", support)
		s.remove(st, "a@b.example")
		s.refused(st, "after the removal by address", support)
	})
}

// TestRemoval_ByTheUserIDThatIsNotMadeEndsNothing: both of its names are taken
// back.
func TestRemoval_ByTheUserIDThatIsNotMadeEndsNothing(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		st, own, support := s.start(0), s.token(ownOfA), s.token(nil)
		settle, err := st.EndPerson(t.Context(), s.record, idOfA)
		if err != nil {
			t.Fatal(err)
		}
		settle(t.Context(), false)
		time.Sleep(time.Hour)
		s.admitted(st, "own", own)
		s.admitted(st, "support", support)
	})
}

// TestCheckStanding_AKeptSupportSessionWaitsAfterAStart: the register has the
// support session, but this program has no answer about it yet.
func TestCheckStanding_AKeptSupportSessionWaitsAfterAStart(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		support := s.token(nil)
		s.admitted(s.start(0), "before", support)
		synctest.Wait()
		s.away = true
		st := s.start(0)
		if err := CheckStanding(t.Context(), st, s.record, support); !errors.Is(err, ErrSessionCheckUnavailable) {
			t.Errorf("no answer after the start: %v; want ErrSessionCheckUnavailable", err)
		}
		synctest.Wait()
		s.away = false
		time.Sleep(time.Minute)
		s.admitted(st, "once the sign-in server answers", support)
	})
}

// TestRegister_AForeignFileShutsOutNobody: a file that the register did not
// write lies in its folder, and another one is damaged.
func TestRegister_AForeignFileShutsOutNobody(t *testing.T) {
	inSite(t, func(t *testing.T, s *site) {
		st, support, own := s.start(0), s.token(nil), s.token(ownOfA)
		s.admitted(st, "support, before", support)
		synctest.Wait()
		entries, err := os.ReadDir(s.dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if err := os.WriteFile(filepath.Join(s.dir, entry.Name()), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(s.dir, "a.b.c.removed"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		s.admitted(st, "own", own)
		s.admitted(s.start(0), "support, after a start", support)
		s.remove(st, "a@b.example")
		s.refused(s.start(0), "support, after the removal", support)
		s.refused(s.start(0), "own, after the removal", own)
	})
}
