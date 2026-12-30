package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// three is an installation with two further regions, r2 and r3, each with the
// account handover-peer as first boot leaves it. fuse, when it is set, breaks
// the step off at one of its writes; the parent's reads are kept in copies.
type three struct {
	f      *fixture
	c      map[string]*fakeCluster
	fuse   *fuse
	loses  func(data map[string]interface{}) bool // a write OpenBao confirms and does not keep
	ended  map[string]time.Time                   // when a region ended the parent's login
	copies map[string][]string                    // the logins the parent's reads were given, by region
}

// fuse lets left writes pass and fails the next one, before it takes effect or
// after. Every write that follows fails too, as in a step that was killed.
type fuse struct {
	left  int
	after bool
	blown bool
}

var errBroken = errors.New("broken off")

func (w *three) do(op func() error) error {
	if w.fuse == nil {
		return op()
	}
	if w.fuse.blown {
		return errBroken
	}
	if w.fuse.left > 0 {
		w.fuse.left--
		return op()
	}
	w.fuse.blown = true
	if w.fuse.after {
		_ = op()
	}
	return errBroken
}

// spied is a further region as one login sees it, with the fuse in front of
// its writes and the parent's reads behind them.
type spied struct {
	asToken
	w      *three
	region string
}

func (s spied) create(ctx context.Context, path string, body []byte) error {
	return s.w.do(func() error {
		err := s.asToken.create(ctx, path, body)
		for _, name := range []string{regionPeerFirst, regionPeerToken} {
			if d := s.data["kube-system/"+name]; d["token"] != "" {
				s.w.parentReads(s.region, d["token"])
			}
		}
		return err
	})
}

func (s spied) remove(ctx context.Context, path string) error {
	return s.w.do(func() error {
		err := s.asToken.remove(ctx, path)
		if s.tokens[formerTokenFix] == "" && s.w.ended[s.region].IsZero() {
			s.w.ended[s.region] = *s.w.f.own.clock
		}
		return err
	})
}

// parentReads gives the parent what a read of its own shows it of region: all
// while its login works, and through a watch opened before for ten minutes
// more.
func (w *three) parentReads(region, token string) {
	if at := w.ended[region]; at.IsZero() || w.f.own.clock.Sub(at) <= 10*time.Minute {
		w.copies[region] = append(w.copies[region], token)
	}
}

// fusedStore is OpenBao as one login of the step sees it. The login ends before
// the wait for the parent's open reads does.
type fusedStore struct {
	*fakeStore
	w    *three
	born time.Time
}

func (w *three) openStore(context.Context) (store, string, error) {
	return fusedStore{w.f.store, w, *w.f.own.clock}, "bao-token", nil
}

func (s fusedStore) ended() error {
	if s.w.f.own.clock.Sub(s.born) >= openReads {
		return errors.New("OpenBao: HTTP 403: the token has ended")
	}
	return nil
}

func (s fusedStore) get(ctx context.Context, path string) (map[string]interface{}, error) {
	if err := s.ended(); err != nil {
		return nil, err
	}
	return s.fakeStore.get(ctx, path)
}

func (s fusedStore) put(ctx context.Context, path string, data map[string]interface{}) error {
	if err := s.ended(); err != nil {
		return err
	}
	if s.w.loses != nil && strings.HasPrefix(path, peerTokenPath) && s.w.loses(data) {
		return nil
	}
	return s.w.do(func() error { return s.fakeStore.put(ctx, path, data) })
}

func newThree(t *testing.T) *three {
	t.Helper()
	f := newFixture(t, "minted")
	w := &three{f: f, c: map[string]*fakeCluster{"r2": f.peer, "r3": newCluster()}, ended: map[string]time.Time{}, copies: map[string][]string{}}
	c3 := w.c["r3"]
	c3.clock = f.own.clock
	c3.tokens = map[string]string{formerTokenFix: formerPeer}
	c3.data[formerSecretID] = map[string]string{"token": formerTokenFix}
	for _, p := range formerObjects {
		c3.objects[p] = true
	}
	docs := map[string]string{"r2.yaml": peerKubeconfig(formerTokenFix), "r3.yaml": peerKubeconfig(formerTokenFix)}
	f.own.data[peerSecretID] = map[string]string{"r2.yaml": docs["r2.yaml"], "r3.yaml": docs["r3.yaml"]}
	f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = `[{"cloudRegion":"r1","provider":"huawei"},{"cloudRegion":"r2","provider":"huawei"},{"cloudRegion":"r3","provider":"huawei"}]`
	f.d.parsePeers = func(k kit, d map[string]string) ([]region, error) {
		out, err := parsePeers(k, d)
		for i := range out {
			name := out[i].name
			out[i].withToken = func(tok string) cluster { return spied{asToken{w.c[name], tok}, w, name} }
			out[i].c = out[i].withToken(out[i].token)
		}
		return out, err
	}
	f.d.peers = func(k kit) ([]region, error) { return f.d.parsePeers(k, docs) }
	sleep := f.d.sleep
	f.d.sleep = func(ctx context.Context, d time.Duration) error { return w.do(func() error { return sleep(ctx, d) }) }
	f.d.login = w.openStore
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != loginsPath {
			f.api.ServeHTTP(rw, r)
			return
		}
		var b struct{ Logins map[string]string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		if err := w.do(func() error {
			for k, tok := range b.Logins {
				f.own.data[peerSecretID][k+".yaml"] = peerKubeconfig(tok)
				w.parentReads(k, tok)
			}
			return nil
		}); err != nil {
			rw.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = rw.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	f.cfg.apiURL = srv.URL
	return w
}

func (w *three) releaser(t *testing.T) *releaser {
	t.Helper()
	r := w.f.releaser(t)
	if err := r.login(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

func (w *three) carries(region string) string {
	for _, tok := range []string{formerTokenFix, firstTokenFix, ownTokenFix} {
		if w.f.own.data[peerSecretID][region+".yaml"] == peerKubeconfig(tok) {
			return tok
		}
	}
	return ""
}

// oneLoginEach fails unless each further region accepts exactly the login the
// installation keeps and carries.
func (w *three) oneLoginEach(t *testing.T, when string) {
	t.Helper()
	for name, c := range w.c {
		if want := map[string]string{ownTokenFix: regionPeer}; !reflect.DeepEqual(c.tokens, want) {
			t.Fatalf("%s: region %s accepts %v, want %v", when, name, c.tokens, want)
		}
		if got := w.f.store.data[peerTokenPath+name]["token"]; got != ownTokenFix || w.carries(name) != ownTokenFix {
			t.Fatalf("%s: region %s: OpenBao holds %v, the kubeconfig %q", when, name, got, w.carries(name))
		}
	}
}

// TestNoReadOfTheParentOpensARegionAfterTheStep: every login the parent was
// given while it had access, or by a watch it had opened before, is refused
// once the step has ended.
func TestNoReadOfTheParentOpensARegionAfterTheStep(t *testing.T) {
	ctx := context.Background()
	w := newThree(t)
	r := w.releaser(t)
	if _, _, err := r.accessRevoke(ctx); err != nil {
		t.Fatal(err)
	}
	for name, c := range w.c {
		if len(w.copies[name]) == 0 {
			t.Fatalf("region %s: the case is not set up, the parent read nothing", name)
		}
		for _, tok := range w.copies[name] {
			if ok, err := loginAnswer(ctx, asToken{c, tok}); err != nil || ok {
				t.Fatalf("region %s accepts %q, which the parent read: %v", name, tok, err)
			}
		}
	}
	w.oneLoginEach(t, "after the step")
	if ok, why, err := r.accessHolds(ctx); err != nil || !ok {
		t.Fatalf("%v %q %v", ok, why, err)
	}
}

// TestTheStepBrokenOffAtAnyWriteEndsWithOneLogin breaks the step off at each of
// its writes and waits in turn, before the write takes effect and after. No
// region is ever without a login that the installation carries, and the next
// run ends with exactly one in each.
func TestTheStepBrokenOffAtAnyWriteEndsWithOneLogin(t *testing.T) {
	ctx := context.Background()
	for _, after := range []bool{false, true} {
		n := 0
		for ; ; n++ {
			w := newThree(t)
			r := w.releaser(t)
			w.fuse = &fuse{left: n, after: after}
			_, _, err := r.accessRevoke(ctx)
			when := fmt.Sprintf("broken off at write %d, after it %v", n, after)
			if !w.fuse.blown {
				if err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				break
			}
			if err == nil {
				t.Fatalf("%s: the step ended without an error", when)
			}
			for name, c := range w.c {
				if ok, err := loginAnswer(ctx, asToken{c, w.carries(name)}); err != nil || !ok {
					t.Fatalf("%s: region %s refuses the login the installation carries: %v", when, name, err)
				}
				if tok, _ := w.f.store.data[peerTokenPath+name]["token"].(string); tok != "" && c.tokens[tok] == "" {
					t.Fatalf("%s: region %s refuses the login in OpenBao", when, name)
				}
			}
			w.fuse = nil
			if _, _, err := w.releaser(t).accessRevoke(ctx); err != nil {
				t.Fatalf("%s: the next run: %v", when, err)
			}
			w.oneLoginEach(t, when)
			if ok, why, err := w.releaser(t).accessHolds(ctx); err != nil || !ok {
				t.Fatalf("%s: %v %q %v", when, ok, why, err)
			}
		}
		if n < 25 {
			t.Fatalf("only %d writes were broken off", n)
		}
	}
}

// TestALoginThatOpenBaoDoesNotGiveBackIsNotUsed: the installation moves to a
// login only once OpenBao gives it back, and the login before it stays.
func TestALoginThatOpenBaoDoesNotGiveBackIsNotUsed(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		loses func(map[string]interface{}) bool
		stays string
	}{
		"the first login":  {func(map[string]interface{}) bool { return true }, formerTokenFix},
		"the second login": {func(d map[string]interface{}) bool { return d["afterParent"] != nil }, firstTokenFix},
	} {
		w := newThree(t)
		w.loses = c.loses
		if _, _, err := w.releaser(t).accessRevoke(ctx); err == nil || !strings.Contains(err.Error(), "does not give back the login") {
			t.Fatalf("%s: %v", name, err)
		}
		for region, cl := range w.c {
			if cl.tokens[c.stays] == "" || w.carries(region) != c.stays {
				t.Fatalf("%s: region %s accepts %v, the kubeconfig carries %q", name, region, cl.tokens, w.carries(region))
			}
		}
		w.loses = nil
		if _, _, err := w.releaser(t).accessRevoke(ctx); err != nil {
			t.Fatalf("%s: the next run: %v", name, err)
		}
		w.oneLoginEach(t, name)
	}
}

// TestNothingIsDeletedWhileOneOfTwoRegionsHasNoNewLogin: the last region is
// down, gives the new account no rights or issues no login.
func TestNothingIsDeletedWhileOneOfTwoRegionsHasNoNewLogin(t *testing.T) {
	for name, br := range map[string]func(*fakeCluster){
		"down":      func(c *fakeCluster) { c.away = errors.New("no route") },
		"no rights": func(c *fakeCluster) { c.noRights = map[string]bool{regionPeer: true} },
		"no token":  func(c *fakeCluster) { c.noTokens = true },
	} {
		w := newThree(t)
		br(w.c["r3"])
		if _, _, err := w.releaser(t).accessRevoke(context.Background()); err == nil {
			t.Fatalf("%s: the step ended", name)
		}
		for region, c := range w.c {
			if c.tokens[formerTokenFix] == "" {
				t.Fatalf("%s: region %s ended the former login", name, region)
			}
		}
		if !w.c["r2"].objects[parentObjects[0]] || !w.f.own.objects[saPath] {
			t.Fatalf("%s: an account of the parent was deleted", name)
		}
	}
}

// TestTheStepFailsWhileARegionAcceptsTheFirstLogin: the deletion of the first
// login is not enough, the region must refuse it.
func TestTheStepFailsWhileARegionAcceptsTheFirstLogin(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	r := f.releaser(t)
	f.peer.keepsFirst = true
	if _, _, err := r.accessRevoke(ctx); err == nil || !strings.Contains(err.Error(), firstStillAccepted("r2")) || strings.Contains(err.Error(), firstTokenFix) {
		t.Fatalf("the step: %v", err)
	}
	if ok, why, err := r.accessHolds(ctx); err != nil || ok || !strings.Contains(why, firstStillAccepted("r2")) {
		t.Fatalf("the step holds: %v %q %v", ok, why, err)
	}
	delete(f.peer.tokens, firstTokenFix)
	if _, _, err := r.accessRevoke(ctx); err != nil {
		t.Fatalf("the next run: %v", err)
	}
}

// TestALoginMadeBeforeTheEndDoesNotHold: a stored login of the installation's
// own that is not marked as made after the parent's access had ended is
// replaced, whatever name its Secret has.
func TestALoginMadeBeforeTheEndDoesNotHold(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	r := f.releaser(t)
	if _, _, err := r.accessRevoke(ctx); err != nil {
		t.Fatal(err)
	}
	f.store.data[peerTokenPath+"r2"] = map[string]interface{}{"token": ownTokenFix, "secret": regionPeerToken}
	delete(f.peer.objects, kubeSystem+"/secrets/"+regionPeerFirst)
	if ok, why, err := r.accessHolds(ctx); err != nil || ok || !strings.Contains(why, "was made before the parent's access had ended") {
		t.Fatalf("the step holds: %v %q %v", ok, why, err)
	}
	if _, _, err := r.accessRevoke(ctx); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{firstTokenFix: regionPeer}; !reflect.DeepEqual(f.peer.tokens, want) || f.carries() != firstTokenFix {
		t.Fatalf("the region accepts %v, the kubeconfig carries %q", f.peer.tokens, f.carries())
	}
	if ok, why, err := r.accessHolds(ctx); err != nil || !ok {
		t.Fatalf("%v %q %v", ok, why, err)
	}
}

// TestARunAfterAnEarlierVersionsReleaseEndsTheFormerLogins: on an installation
// whose release is complete the access is judged again. What an earlier
// version left is ended; the parent is not called and no session key is made.
// The run after it changes nothing.
func TestARunAfterAnEarlierVersionsReleaseEndsTheFormerLogins(t *testing.T) {
	ctx := context.Background()
	w := newThree(t)
	f := w.f
	st := f.status()
	st["custodyHolder"], st[subKey("custody-proof")], st[accessRevokeKey] = "self", "done", "done"
	key := f.api.key()
	ev, err := run(ctx, f.cfg, f.d)
	if err != nil || len(ev) != 2 || !strings.Contains(ev[0], "it runs again") {
		t.Fatalf("%q %v", ev, err)
	}
	w.oneLoginEach(t, "after the run")
	if f.calls != 0 || f.api.key() != key || len(f.identity.calls) != 0 || st["custodyHolder"] != "self" || st[subKey("custody-proof")] != "done" {
		t.Fatalf("parent calls %d, cloud calls %v, status %v", f.calls, f.identity.calls, st)
	}
	made := len(f.peer.created)
	ev, err = run(ctx, f.cfg, f.d)
	if err != nil || len(ev) != 1 || !strings.Contains(ev[0], "nothing is left to release") || len(f.peer.created) != made {
		t.Fatalf("the next run: %q %v, created %v", ev, err, f.peer.created)
	}
}

// TestARunAfterTheReleasePutsTheOwnLoginBack: a kubeconfig that carries a
// former login again, as from an older copy of the console API's volume, is
// repaired by a run after the release; a run that cannot repair it fails.
func TestARunAfterTheReleasePutsTheOwnLoginBack(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	if _, err := run(ctx, f.cfg, f.d); err != nil {
		t.Fatal(err)
	}
	for _, old := range []string{formerTokenFix, firstTokenFix} {
		f.own.data[peerSecretID][f.peerFile] = peerKubeconfig(old)
		f.api.keepsLogins = true
		if _, err := run(ctx, f.cfg, f.d); err == nil || !strings.Contains(err.Error(), "does not carry its own login") {
			t.Fatalf("%s: a run that repairs nothing: %v", old, err)
		}
		f.api.keepsLogins = false
		if _, err := run(ctx, f.cfg, f.d); err != nil || f.carries() != ownTokenFix || f.calls != 1 {
			t.Fatalf("%s: %v, the kubeconfig carries %q, parent calls %d", old, err, f.carries(), f.calls)
		}
	}
}

// TestOneRegionMakesNoRegionLogin: without a further region there is no login
// to make and nothing to wait for.
func TestOneRegionMakesNoRegionLogin(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	f.own.cms["flux-system/sovereign-variables"]["SOVEREIGN_REGIONS_JSON"] = `[{"cloudRegion":"r1","provider":"huawei"}]`
	delete(f.own.data, peerSecretID)
	f.d.peers = func(k kit) ([]region, error) { return loadPeers(t.TempDir(), k) }
	f.d.parsePeers = parsePeers
	sleep := f.d.sleep
	f.d.sleep = func(ctx context.Context, d time.Duration) error {
		if d >= openReads {
			t.Errorf("the step waits %s", d)
		}
		return sleep(ctx, d)
	}
	if _, err := run(ctx, f.cfg, f.d); err != nil || f.status()["custodyHolder"] != "self" {
		t.Fatalf("%v, status %v", err, f.status())
	}
	for k := range f.store.data {
		if strings.HasPrefix(k, peerTokenPath) {
			t.Fatalf("OpenBao holds %s", k)
		}
	}
}
