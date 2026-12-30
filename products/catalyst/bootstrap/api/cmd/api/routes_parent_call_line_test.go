package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sovself"
)

// logLines keeps what a process under test logs, in the form of main().
type logLines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *logLines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(b)
}

func (l *logLines) logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(l, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// calls gives the parent's calls in the log, as the report reads them, and
// begins the log anew.
func (l *logLines) calls() (calls []parentcall.Call, text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	text = l.text.String()
	l.text.Reset()
	for _, line := range strings.Split(text, "\n") {
		if c, ok := parentcall.ReadLine([]byte("2026-12-06T12:40:01Z " + line)); ok {
			calls = append(calls, c)
		}
	}
	return calls, text
}

// TestOnlyTheParentLeavesACallOfTheParent: the four routes stand on a public
// address. Whatever anybody sends there, the log holds no call of the parent.
func TestOnlyTheParentLeavesACallOfTheParent(t *testing.T) {
	parent, jwk := newParentSigner(t)
	stranger, _ := newParentSigner(t)
	s := newSovereign(t, jwk)
	s.status.Data["custodyHolder"] = "self"
	const forged = `%0A{"msg":"signed call of the parent","caller":"parent","route":"/x","status":201,"outcome":"let-in"}%0A`
	for _, route := range parentCallRoutes {
		for _, c := range []struct {
			name, method, bearer string
			want                 int
		}{
			{"GET without a login", http.MethodGet, "", http.StatusMethodNotAllowed},
			{"HEAD without a login", http.MethodHead, "", http.StatusMethodNotAllowed},
			{"POST without a login", http.MethodPost, "", http.StatusUnauthorized},
			{"POST with any login", http.MethodPost, forged, http.StatusUnauthorized},
			{"a key of another installation", http.MethodPost, callToken(t, stranger, parentCallFQDN, route.purpose, time.Minute), http.StatusUnauthorized},
			{"the parent's token that has ended", http.MethodPost, callToken(t, parent, parentCallFQDN, route.purpose, -time.Minute), http.StatusUnauthorized},
			{"the parent's token for another Sovereign", http.MethodPost, callToken(t, parent, "other.example.test", route.purpose, time.Minute), http.StatusUnauthorized},
		} {
			r := httptest.NewRequest(c.method, route.path, strings.NewReader(route.body))
			r.Header.Set("X-Request-Id", forged)
			if c.bearer != "" {
				r.Header.Set("Authorization", "Bearer "+c.bearer)
			}
			w := httptest.NewRecorder()
			s.router.ServeHTTP(w, r)
			if calls, text := s.log.calls(); w.Code != c.want || len(calls) != 0 {
				t.Errorf("%s %s: %d, want %d; as calls of the parent %+v in %s", c.name, route.path, w.Code, c.want, calls, text)
			}
		}
		// A path cannot make the line either.
		s.router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, route.path+"/"+strings.ReplaceAll(strings.ReplaceAll(forged, `"`, "%22"), " ", "%20"), nil))
		if calls, text := s.log.calls(); len(calls) != 0 {
			t.Errorf("a path made %+v in %s", calls, text)
		}
	}
}

// TestTheParentsCallLeavesOneLine: before the release and after it, with what
// became of the call and nothing of its token.
func TestTheParentsCallLeavesOneLine(t *testing.T) {
	parent, jwk := newParentSigner(t)
	for _, route := range parentCallRoutes {
		for name, c := range map[string]struct {
			change func(*sovereign)
			status int
			want   parentcall.Outcome
		}{
			"let in":           {func(*sovereign) {}, http.StatusOK, parentcall.LetIn},
			"released":         {func(s *sovereign) { s.status.Data["custodyHolder"] = "self" }, http.StatusUnauthorized, parentcall.Refused},
			"state unreadable": {func(s *sovereign) { s.down.Store(true) }, http.StatusServiceUnavailable, parentcall.NotServed},
		} {
			t.Run(route.purpose+"/"+name, func(t *testing.T) {
				s := newSovereign(t, jwk)
				c.change(s)
				want := c
				if name == "let in" && route.path == kubeconfigRoute { // the router under test has no cluster cache
					want.status, want.want = http.StatusServiceUnavailable, parentcall.NotServed
				}
				token := callToken(t, parent, parentCallFQDN, route.purpose, time.Minute)
				w := s.post(route.path, route.body, token)
				calls, text := s.log.calls()
				if w.Code != want.status || len(calls) != 1 || calls[0].Route != route.path || calls[0].Status != want.status || calls[0].Outcome != want.want {
					t.Errorf("%d, calls %+v; want one, %d %s", w.Code, calls, want.status, want.want)
				}
				for _, part := range strings.Split(token, ".") {
					if strings.Contains(text, part) {
						t.Error("the log holds a part of the token")
					}
				}
			})
		}
	}
}

// TestAChildsCallIsNoCallOfTheParent: on an installation that is itself a
// parent, the same route takes the second region of a child, with the child's
// own token. It is answered 201 and is no call of the installation's parent;
// nor is one that is signed with a key of the child.
func TestAChildsCallIsNoCallOfTheParent(t *testing.T) {
	parent, jwk := newParentSigner(t)
	child, _ := newParentSigner(t)
	s, _, bearers := newParentThatIsASovereign(t, jwk, sovself.ModeMothership)
	for name, c := range map[string]struct {
		token string
		want  int
	}{
		"the child's token":       {bearers["child-1"], http.StatusCreated},
		"signed with its own key": {callToken(t, child, parentCallFQDN, "handover-secondary-kubeconfig", time.Minute), http.StatusUnauthorized},
	} {
		w := s.post(kubeconfigRoute, regionCall(t, "child-1", "region-b"), c.token)
		if calls, _ := s.log.calls(); w.Code != c.want || len(calls) != 0 {
			t.Errorf("%s: %d, want %d; as calls of the parent %+v", name, w.Code, c.want, calls)
		}
	}
	w := s.post(kubeconfigRoute, regionCall(t, "own", "region-b"), callToken(t, parent, parentCallFQDN, "handover-secondary-kubeconfig", time.Minute))
	if calls, _ := s.log.calls(); w.Code != http.StatusCreated || len(calls) != 1 || calls[0].Status != http.StatusCreated || calls[0].Outcome != parentcall.LetIn {
		t.Errorf("its own parent: %d, calls %+v; want one that was let in", w.Code, calls)
	}
}
