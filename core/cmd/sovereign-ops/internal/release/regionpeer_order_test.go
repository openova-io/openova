package release

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
)

// onSleep calls hook before each wait of the step.
func (f *fixture) onSleep(hook func(d time.Duration)) {
	sleep := f.d.sleep
	f.d.sleep = func(ctx context.Context, d time.Duration) error {
		hook(d)
		return sleep(ctx, d)
	}
}

// TestTheRightRegionIsAsked: one region of two keeps accepting a login whose
// Secret or account is deleted. The step names that region, whichever it is.
func TestTheRightRegionIsAsked(t *testing.T) {
	ctx := context.Background()
	for _, bad := range []string{"r2", "r3"} {
		w := newThree(t)
		w.c[bad].keepsFirst = true
		_, _, err := w.releaser(t).accessRevoke(ctx)
		if err == nil || !strings.Contains(err.Error(), firstStillAccepted(bad)) {
			t.Errorf("%s keeps the first login: %v", bad, err)
		}
		if ok, why, err := w.releaser(t).accessHolds(ctx); err != nil || ok || !strings.Contains(why, firstStillAccepted(bad)) {
			t.Errorf("%s keeps the first login, holds: %v %q %v", bad, ok, why, err)
		}
		w = newThree(t)
		w.c[bad].keepsTokens = true
		_, _, err = w.releaser(t).accessRevoke(ctx)
		if err == nil || !strings.Contains(err.Error(), formerStillAccepted(bad)) {
			t.Errorf("%s keeps the parent's login: %v", bad, err)
		}
	}
}

// TestTheFirstLoginStaysUntilTheMoveIsReadBack: the console API answers the
// second move with 200 and stores nothing. The step ends there, and the login
// the installation's services still carry opens the region.
func TestTheFirstLoginStaysUntilTheMoveIsReadBack(t *testing.T) {
	f := newFixture(t, "minted")
	f.onSleep(func(d time.Duration) { f.api.keepsLogins = f.api.keepsLogins || d == openReads })
	_, _, err := f.releaser(t).accessRevoke(context.Background())
	if err == nil || !strings.Contains(err.Error(), "does not carry its own login") {
		t.Fatalf("a move that stored nothing passed: %v", err)
	}
	if f.carries() != firstTokenFix || f.peer.tokens[firstTokenFix] == "" {
		t.Fatalf("the services carry %q and the region accepts %v", f.carries(), f.peer.tokens)
	}
}

// TestTheStepWaitsBeforeItTriesTheFirstLogin: an API server may accept a
// deleted login for some seconds more, which is no failure of the step.
func TestTheStepWaitsBeforeItTriesTheFirstLogin(t *testing.T) {
	f := newFixture(t, "minted")
	f.peer.keepsFirst = true
	f.onSleep(func(d time.Duration) {
		if d >= tokenCacheAge && f.peer.data["kube-system/"+regionPeerToken] != nil && f.peer.data["kube-system/"+regionPeerFirst] == nil {
			delete(f.peer.tokens, firstTokenFix)
		}
	})
	if _, _, err := f.releaser(t).accessRevoke(context.Background()); err != nil {
		t.Fatalf("the first login was tried before the region had let go of it: %v", err)
	}
}

// sameAgain is a region that fills the second token Secret with the first login.
type sameAgain struct{ asToken }

func (s sameAgain) create(ctx context.Context, path string, body []byte) error {
	err := s.asToken.create(ctx, path, body)
	if d := s.data["kube-system/"+regionPeerToken]; d != nil {
		d["token"] = firstTokenFix
	}
	return err
}

// TestAFirstLoginIssuedAgainIsNoSecondOne: the parent may have read the first
// login, so the step does not go on with it under another name.
func TestAFirstLoginIssuedAgainIsNoSecondOne(t *testing.T) {
	f := newFixture(t, "minted")
	parse := f.d.parsePeers
	f.d.parsePeers = func(k kit, docs map[string]string) ([]region, error) {
		out, err := parse(k, docs)
		for i := range out {
			out[i].withToken = func(tok string) cluster { return sameAgain{asToken{f.peer, tok}} }
			out[i].c = out[i].withToken(out[i].token)
		}
		return out, err
	}
	_, _, err := f.releaser(t).accessRevoke(context.Background())
	if err == nil || !strings.Contains(err.Error(), "issued the first login again") || f.peer.tokens[firstTokenFix] == "" {
		t.Fatalf("the first login came back as the second one: %v, the region accepts %v", err, f.peer.tokens)
	}
}

// TestAReleasedInstallationIsNotAskedForItsHold: the hours before the parent
// lets go count for a release that is still to come. An installation that has
// it behind it may hold no record of them.
func TestAReleasedInstallationIsNotAskedForItsHold(t *testing.T) {
	f := newFixture(t, "minted")
	f.own.cms["flux-system/sovereign-variables"][upstream.ParentReleaseAfterHoursKey] = "6"
	st := f.status()
	st["custodyHolder"], st[subKey("custody-proof")], st[accessRevokeKey] = "self", "done", "done"
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 0 || f.peer.tokens[formerTokenFix] != "" {
		t.Fatalf("err %v, parent calls %d, the region accepts %v", err, f.calls, f.peer.tokens)
	}
}

// TestARunAfterTheReleaseIsJudgedAtItsEnd: an object of the parent's access
// that comes back while the step runs again fails that run.
func TestARunAfterTheReleaseIsJudgedAtItsEnd(t *testing.T) {
	f := newFixture(t, "minted")
	st := f.status()
	st["custodyHolder"], st[subKey("custody-proof")], st[accessRevokeKey] = "self", "done", "done"
	f.onSleep(func(time.Duration) { f.peer.objects[parentObjects[0]] = true })
	if _, err := run(context.Background(), f.cfg, f.d); err == nil || !strings.Contains(err.Error(), "region r2 still has "+parentObjects[0]) {
		t.Fatalf("the run ended well with an object of the parent left: %v", err)
	}
}
