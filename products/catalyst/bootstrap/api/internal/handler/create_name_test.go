// A record whose create never got its name gives no name back and builds nothing.
package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// flakyVault: the write of an entry ends without an answer and its removal too, while down.
type flakyVault struct {
	*memVault
	sealDown, removeDown bool
}

func (v *flakyVault) Seal(ctx context.Context, id string, b []byte) error {
	if v.sealDown {
		return errors.New("timeout after the write was sent")
	}
	return v.memVault.Seal(ctx, id, b)
}

func (v *flakyVault) Remove(ctx context.Context, id string) error {
	if v.removeDown {
		return errors.New("timeout")
	}
	return v.memVault.Remove(ctx, id)
}

func poolBody() string {
	return strings.Replace(twoCloudCreate, `"sovereignDomainMode":"byo"`, `"sovereignDomainMode":"pool","sovereignPoolDomain":"example.com"`, 1)
}

func readerHandler(t *testing.T) (*twoCloudInstall, *Handler, *fakePDM) {
	in := newTwoCloudInstall(t)
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "example.com")
	pdm.ResetManagedDomains()
	st, err := store.New(in.storeDir)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakePDM{}
	return in, NewWithStore(silentLogger(), fake, st), fake
}

func rows(h *Handler) (out []*Deployment) {
	h.deployments.Range(func(_, v any) bool { out = append(out, v.(*Deployment)); return true })
	return out
}

// The store stops answering in the middle of the write: 503. The user creates again, it goes well, and he tidies the failed row.
func TestCreate_TidyingARefusedOneKeepsTheNameOfTheNextOne(t *testing.T) {
	for _, how := range []string{"delete", "wipe"} {
		t.Run(how, func(t *testing.T) {
			in, h, fake := readerHandler(t)
			useBounds(t, func(b *provisioner.KeptKeysBounds) { b.Again = time.Hour }) // no second try in the test
			v := &flakyVault{memVault: in.vault, sealDown: true, removeDown: true}
			provisioner.SetKeyVault(v)
			w := create(h, poolBody())
			t.Logf("first create: %d %s", w.Code, w.Body)
			left := rows(h)
			t.Logf("rows after the refused create: %d; names reserved: %d", len(left), len(fake.reserves))
			if len(left) != 1 || w.Code != http.StatusServiceUnavailable {
				t.Fatalf("the refused create answered %d and left %d rows; want 503, one", w.Code, len(left))
			}
			first := left[0]
			s, e := stateOf(first)
			t.Logf("left row: %s %q", s, e)
			v2 := &flakyVault{memVault: in.vault}
			provisioner.SetKeyVault(v2)
			w = create(h, poolBody())
			t.Logf("second create: %d %s", w.Code, w.Body)
			retriesEnded(t, h)
			if w.Code != http.StatusCreated {
				t.Fatalf("the second create answered %d, want 201", w.Code)
			}
			before := len(fake.snapshotReleases())
			if how == "delete" {
				d := deleteAnswer(h, first.ID)
				t.Logf("delete of the first row: %d %s", d.Code, d.Body)
			} else {
				d := callWipeDeployment(h, first.ID, "", `{}`)
				t.Logf("wipe of the first row: %d %s", d.Code, d.Body)
				if d.Code == http.StatusAccepted {
					waitForWipeDone(t, first, time.Minute)
				}
			}
			if got := fake.snapshotReleases()[before:]; len(got) > 0 {
				t.Errorf("the name of the second deployment was released: %v", got)
			}
		})
	}
}

// A name another Sovereign holds; the store stops answering before the row goes; the row stays and is deleted, wiped or retried.
func TestCreate_ARowThatNeverGotItsNameGivesNoNameBack(t *testing.T) {
	for _, how := range []string{"delete", "wipe", "retry", "release-subdomain", "delete after a restart", "wipe after a restart", "retry after a restart"} {
		t.Run(how, func(t *testing.T) {
			in, h, fake := readerHandler(t)
			useBounds(t, func(b *provisioner.KeptKeysBounds) { b.Again = time.Hour }) // no second try in the test
			v := &flakyVault{memVault: in.vault, removeDown: true}
			provisioner.SetKeyVault(v)
			fake.reserve = func(context.Context, string, string, string) (*pdm.Reservation, error) { return nil, pdm.ErrConflict }
			w := create(h, poolBody())
			t.Logf("create: %d %s", w.Code, w.Body)
			left := rows(h)
			if len(left) != 1 {
				t.Fatalf("rows: %d", len(left))
			}
			how, restarted := strings.CutSuffix(how, " after a restart")
			if restarted { // the record on disk says it too; its store is still down
				st, err := store.New(in.storeDir)
				if err != nil {
					t.Fatal(err)
				}
				h = NewWithStore(silentLogger(), fake, st)
				left = rows(h)
				if len(left) != 1 {
					t.Fatalf("rows after the restart: %d", len(left))
				}
			}
			provisioner.SetKeyVault(&flakyVault{memVault: in.vault})
			switch how {
			case "release-subdomain":
				if code := callReleaseSubdomain(h, left[0].ID).Code; code != http.StatusConflict {
					t.Errorf("the release of the name answered %d, want 409", code)
				}
			case "delete":
				d := deleteAnswer(h, left[0].ID)
				if d.Code != http.StatusOK || len(rows(h)) != 0 {
					t.Errorf("the delete answered %d %s, rows left %d; want 200, none", d.Code, d.Body, len(rows(h)))
				}
			case "wipe":
				d := callWipeDeployment(h, left[0].ID, "", `{}`)
				t.Logf("wipe: %d %s", d.Code, d.Body)
				if d.Code != http.StatusConflict {
					t.Errorf("the wipe answered %d, want 409", d.Code)
					waitForWipeDone(t, left[0], time.Minute)
				}
			case "retry":
				r, _ := postRetryPhase(t, h, left[0].ID, "tofu-apply")
				t.Logf("retry: %d %s", r.Code, r.Body)
				retriesEnded(t, h)
				if r.Code != http.StatusConflict {
					t.Errorf("the retry answered %d, want 409", r.Code)
				}
				if a := in.applied(t); len(a) > 0 {
					t.Errorf("clouds built under a name another Sovereign holds: %v", a)
				}
			}
			if got := fake.snapshotReleases(); len(got) > 0 {
				t.Errorf("the name another Sovereign holds was released: %v", got)
			}
		})
	}
}

// The same inside the window of the reservation, with a store that answers.
func TestCreate_DeleteInTheWindowOfATakenName(t *testing.T) {
	_, h, fake := readerHandler(t)
	fake.reserve = func(_ context.Context, _, _, by string) (*pdm.Reservation, error) {
		d := deleteAnswer(h, strings.TrimPrefix(by, "catalyst-api/deployment-"))
		t.Logf("delete in the window: %d %s", d.Code, d.Body)
		return nil, pdm.ErrConflict
	}
	w := create(h, poolBody())
	t.Logf("create: %d %s", w.Code, w.Body)
	if got := fake.snapshotReleases(); len(got) > 0 {
		t.Errorf("the name another Sovereign holds was released: %v", got)
	}
}
