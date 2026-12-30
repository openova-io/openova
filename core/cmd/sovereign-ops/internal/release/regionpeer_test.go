package release

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
)

const (
	peerSecretID    = "catalyst/cutover-secondary-kubeconfigs"
	formerSecretID  = "kube-system/handover-peer-token"
	formerTokenFix  = "peer-token-old"   //nolint:gosec // G101: a made-up token of the tests
	firstTokenFix   = "peer-token-first" //nolint:gosec // G101: a made-up token of the tests
	ownTokenFix     = "peer-token-new"   //nolint:gosec // G101: a made-up token of the tests
	stillAccepted   = "region r2 still accepts the login the parent held"
	accessRevokeKey = "release.access-revoke"
)

// asToken is a region's API as one login sees it: a login that no account of
// the region has is refused with 401.
type asToken struct {
	*fakeCluster
	tok string
}

func (a asToken) refused() error {
	if a.tokens[a.tok] == "" {
		return errors.New("HTTP 401: Unauthorized")
	}
	return nil
}

func (a asToken) Get(ctx context.Context, path string) (int, []byte, error) {
	switch {
	case a.away != nil:
		return 0, nil, a.away
	case a.refused() != nil:
		return http.StatusUnauthorized, nil, nil
	case a.noRights[a.tokens[a.tok]]:
		return http.StatusForbidden, []byte(`{"message":"forbidden"}`), nil
	case path == regionPeerSA:
		if !a.objects[path] {
			return http.StatusNotFound, nil, nil
		}
		return http.StatusOK, []byte(`{}`), nil
	}
	return a.fakeCluster.Get(ctx, path)
}

func (a asToken) Put(ctx context.Context, path string, body []byte) (int, []byte, error) {
	if a.refused() != nil {
		return http.StatusUnauthorized, nil, nil
	}
	return a.fakeCluster.Put(ctx, path, body)
}

func (a asToken) secretData(ctx context.Context, ns, name string) (map[string]string, error) {
	if err := a.refused(); err != nil {
		return nil, err
	}
	return a.fakeCluster.secretData(ctx, ns, name)
}

func (a asToken) exists(ctx context.Context, path string) (bool, error) {
	if err := a.refused(); err != nil {
		return false, err
	}
	return a.fakeCluster.exists(ctx, path)
}

func (a asToken) remove(ctx context.Context, path string) error {
	if err := a.refused(); err != nil {
		return err
	}
	return a.fakeCluster.remove(ctx, path)
}

func (a asToken) create(ctx context.Context, path string, body []byte) error {
	if err := a.refused(); err != nil {
		return err
	}
	return a.fakeCluster.create(ctx, path, body)
}

// peerKubeconfig is a kubeconfig of the further region with one login.
func peerKubeconfig(token string) string {
	return "contexts: [{name: c, context: {cluster: k, user: u}}]\ncurrent-context: c\nclusters: [{name: k, cluster: {server: 'https://peer.example.test:6443'}}]\nusers: [{name: u, user: {token: " + token + "}}]\n"
}

// withPeer gives the fixture its further region as first boot leaves it: the
// account handover-peer, and its login in the mounted kubeconfig and in the
// Secret the installation's services read.
func (f *fixture) withPeer(file string) {
	f.peerFile = file
	f.peer.tokens = map[string]string{formerTokenFix: formerPeer}
	f.peer.data[formerSecretID] = map[string]string{"token": formerTokenFix}
	for _, p := range formerObjects {
		f.peer.objects[p] = true
	}
	f.own.data[peerSecretID] = map[string]string{file: peerKubeconfig(formerTokenFix)}
	mounted := map[string]string{file: peerKubeconfig(formerTokenFix)}
	f.d.parsePeers = func(k kit, docs map[string]string) ([]region, error) {
		out, err := parsePeers(k, docs)
		for i := range out {
			out[i].c = asToken{f.peer, out[i].token}
			out[i].withToken = func(tok string) cluster { return asToken{f.peer, tok} }
		}
		return out, err
	}
	f.d.peers = func(k kit) ([]region, error) { return f.d.parsePeers(k, mounted) }
}

// carries is the login in the kubeconfig the installation's services read.
func (f *fixture) carries() string {
	for _, tok := range []string{formerTokenFix, firstTokenFix, ownTokenFix} {
		if f.own.data[peerSecretID][f.peerFile] == peerKubeconfig(tok) {
			return tok
		}
	}
	return ""
}

// peers are the further regions as the step reads them.
func (f *fixture) peers(t *testing.T, r *releaser) []region {
	t.Helper()
	out, err := f.d.peers(r.kit)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// renewLogins stands in for the console API's route: it writes the login of
// the account region-peer into the kubeconfigs the installation keeps.
func (a *fakeAPI) renewLogins(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer step-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if a.refuseLogins != 0 {
		w.WriteHeader(a.refuseLogins)
		_, _ = w.Write([]byte(`{"error":"region-not-reached","detail":"r2"}`))
		return
	}
	var body struct{ Logins map[string]string }
	key := strings.TrimSuffix(a.f.peerFile, ".yaml")
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Logins) != 1 || body.Logins[key] == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !a.keepsLogins {
		a.f.own.data[peerSecretID][a.f.peerFile] = peerKubeconfig(body.Logins[key])
	}
	_, _ = w.Write([]byte(`{}`))
}

// TestTheParentsLoginOpensNoFurtherRegion: after the step the login the parent
// held is refused, its account is gone, and the installation reaches the
// region with the login of its own account, in OpenBao and in the kubeconfigs
// its services read. A repeat makes no further login and ends as done.
func TestTheParentsLoginOpensNoFurtherRegion(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	r := f.releaser(t)
	if left, _, err := r.accessHolds(ctx); err != nil || left {
		t.Fatalf("before the step the step holds: %v %v", left, err)
	}
	for n := 1; n <= 2; n++ {
		said, _, err := r.accessRevoke(ctx)
		if err != nil {
			t.Fatalf("run %d: %v", n, err)
		}
		if strings.Contains(said, "peer-token") || !strings.Contains(said, "refused in 1 of them") {
			t.Fatalf("run %d: evidence %q", n, said)
		}
		if want := map[string]string{ownTokenFix: regionPeer}; !reflect.DeepEqual(f.peer.tokens, want) {
			t.Fatalf("run %d: the region accepts %v, want %v", n, f.peer.tokens, want)
		}
		for _, p := range formerObjects {
			if f.peer.objects[p] {
				t.Fatalf("run %d: %s is left", n, p)
			}
		}
		if got := f.store.data[peerTokenPath+"r2"]["token"]; got != ownTokenFix || f.carries() != ownTokenFix {
			t.Fatalf("run %d: OpenBao holds %v, the kubeconfig %q", n, got, f.carries())
		}
		if ok, why, err := r.accessHolds(ctx); err != nil || !ok {
			t.Fatalf("run %d: %v %q %v", n, ok, why, err)
		}
	}
	if want := []string{regionPeerSA, bindingsPath + "/" + regionPeer,
		kubeSystem + "/secrets/" + regionPeerFirst, kubeSystem + "/secrets/" + regionPeerToken}; !reflect.DeepEqual(f.peer.created, want) {
		t.Fatalf("created %v, want each once: %v", f.peer.created, want)
	}
}

// TestAStoredLoginTheRegionRefusesIsMadeAnew: a login of an earlier run counts
// only while the region accepts it.
func TestAStoredLoginTheRegionRefusesIsMadeAnew(t *testing.T) {
	f := newFixture(t, "minted")
	f.store.data[peerTokenPath+"r2"] = map[string]interface{}{"token": "of-another-region"}
	if _, _, err := f.releaser(t).accessRevoke(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.store.data[peerTokenPath+"r2"]["token"]; got != ownTokenFix {
		t.Fatalf("OpenBao holds %v", got)
	}
}

// TestALateDeliveryOfTheFormerLoginIsReplaced: a kubeconfig that carries the
// ended login again does not hold, and the next run replaces it.
func TestALateDeliveryOfTheFormerLoginIsReplaced(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	r := f.releaser(t)
	if _, _, err := r.accessRevoke(ctx); err != nil {
		t.Fatal(err)
	}
	f.own.data[peerSecretID][f.peerFile] = peerKubeconfig(formerTokenFix)
	if ok, why, err := r.accessHolds(ctx); err != nil || ok || !strings.Contains(why, "does not carry its own login") {
		t.Fatalf("the step holds: %v %q %v", ok, why, err)
	}
	f.api.keepsLogins = true
	at := []reached{{name: "r2", c: asToken{f.peer, ownTokenFix}, token: ownTokenFix}}
	if _, err := r.endFormerLogins(ctx, f.peers(t, r), at); err == nil || !strings.Contains(err.Error(), "does not carry its own login") {
		t.Fatalf("the former login is back and the step ends: %v", err)
	}
	f.api.keepsLogins = false
	if _, _, err := r.accessRevoke(ctx); err != nil || f.carries() != ownTokenFix {
		t.Fatalf("the next run: %v, the kubeconfig %q", err, f.carries())
	}
}

// TestTheFormerLoginStaysUntilTheNewOneIsProven: whatever keeps a region from
// being reached with its new login fails the step before anything is removed in
// any region, and the next run ends well.
func TestTheFormerLoginStaysUntilTheNewOneIsProven(t *testing.T) {
	for name, tc := range map[string]struct {
		break_, heal func(f *fixture)
		want         string
	}{
		"the new login has no rights": {func(f *fixture) { f.peer.noRights = map[string]bool{regionPeer: true} },
			func(f *fixture) { f.peer.noRights = nil }, "the new login does not open the region"},
		"the region issues no login": {func(f *fixture) { f.peer.noTokens = true }, func(f *fixture) {
			f.peer.noTokens = false
			delete(f.peer.objects, kubeSystem+"/secrets/"+regionPeerFirst)
		}, "the token controller has not filled"},
		"the console API does not reach the region": {func(f *fixture) { f.api.refuseLogins = 502 },
			func(f *fixture) { f.api.refuseLogins = 0 }, "HTTP 502 region-not-reached r2"},
		"the kubeconfigs keep the former login": {func(f *fixture) { f.api.keepsLogins = true },
			func(f *fixture) { f.api.keepsLogins = false }, "region r2: the installation's kubeconfig does not carry its own login"},
		"the region does not answer": {func(f *fixture) { f.peer.away = errors.New("no route") },
			func(f *fixture) { f.peer.away = nil }, "region r2: no route"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t, "minted")
			r := f.releaser(t)
			tc.break_(f)
			if _, _, err := r.accessRevoke(ctx); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the step: %v, want %q", err, tc.want)
			}
			if f.peer.tokens[formerTokenFix] != formerPeer {
				t.Fatal("the former login was ended before the new one was proven")
			}
			for _, p := range append(append([]string{}, parentObjects...), formerObjects...) {
				if !f.peer.objects[p] {
					t.Fatalf("%s was removed before the new login was proven", p)
				}
			}
			if !f.own.objects[saPath] {
				t.Fatal("the own region was changed before the new login was proven")
			}
			tc.heal(f)
			if _, _, err := r.accessRevoke(ctx); err != nil {
				t.Fatalf("the next run: %v", err)
			}
			if f.peer.tokens[formerTokenFix] != "" || f.carries() != ownTokenFix {
				t.Fatalf("after the next run: %v, the kubeconfig %q", f.peer.tokens, f.carries())
			}
		})
	}
}

// TestTheStepFailsWhileARegionAcceptsTheParentsLogin: with every object of the
// account removed, only the region's refusal ends the step; the parent is not
// asked to let go before.
func TestTheStepFailsWhileARegionAcceptsTheParentsLogin(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "minted")
	f.peer.keepsTokens = true
	_, err := run(ctx, f.cfg, f.d)
	if err == nil || !strings.Contains(err.Error(), stillAccepted) || strings.Contains(err.Error(), formerTokenFix) {
		t.Fatalf("run: %v", err)
	}
	if st := f.status(); st[accessRevokeKey] == "done" || f.calls != 0 || st["custodyHolder"] != "" {
		t.Fatalf("status %v, parent calls %d", st, f.calls)
	}
	// A login that is known and has no rights is accepted too.
	f.peer.noRights = map[string]bool{formerPeer: true}
	if _, err := run(ctx, f.cfg, f.d); err == nil || !strings.Contains(err.Error(), stillAccepted) {
		t.Fatalf("run with a login without rights: %v", err)
	}
	delete(f.peer.tokens, formerTokenFix)
	f.peer.keepsTokens = false
	if _, err := run(ctx, f.cfg, f.d); err != nil || f.status()["custodyHolder"] != "self" {
		t.Fatalf("the next run: %v", err)
	}
}

// TestTheStepMayReadTheKubeconfigsItProves: the Role of the step grants the
// read of the one Secret by its name.
func TestTheStepMayReadTheKubeconfigsItProves(t *testing.T) {
	raw, err := os.ReadFile("../../../../../platform/self-sovereign-cutover/chart/templates/rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := `"resources" (list "secrets") "resourceNames" (list $.Values.secondaryRegions.kubeconfigSecretName) "verbs" (list "get")`
	if !strings.Contains(string(raw), want) {
		t.Fatal("no Role of the step grants get on the Secret of the further regions' kubeconfigs")
	}
}
