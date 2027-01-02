// wipe_own_account_test.go — a wipe ends well only for the account that holds
// the installation (SOV-666). The cloud here is a fake with two accounts: like
// a real one, it answers a destroy with the access of the other account as done,
// because that account holds none of the objects.
package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const (
	accountCloud = "s666fake"
	ownState     = `{"version":4,"lineage":"l","resources":[{"mode":"managed","type":"machine","instances":[{"attributes":{"account":"own"}}]}]}`
)

// twoAccounts is the fake cloud. The access "OWN-VALUE" opens the account own,
// any other one opens another account.
type twoAccounts struct {
	s5Fake
	mu       sync.Mutex
	standing int // objects in the account own
	wipes    int
	left     *providers.WipeResult // the answer of the wipe instead of a clean one
}

func (p *twoAccounts) MatchAccount(_ context.Context, creds providers.ProviderCreds, made providers.Made) error {
	for _, r := range made.Resources {
		if r.Attribute("account") == "own" && creds.Get("access_key") == "OWN-VALUE" {
			return nil
		}
		if r.Attribute("account") == "untold" {
			return errors.Join(&providers.FieldError{Field: "access_key", Message: "this key belongs to another account"}, providers.ErrAccountNotRecorded)
		}
	}
	return &providers.FieldError{Field: "access_key", Message: "this key belongs to another account"}
}

func (p *twoAccounts) Wipe(_ context.Context, spec providers.WipeSpec, _ func(string)) (*providers.WipeResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wipes++
	if spec.Creds.Get("access_key") == "OWN-VALUE" {
		p.standing = 0
	}
	if p.left != nil {
		return p.left, nil
	}
	return &providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: true, KindsRead: []string{"servers", "buckets"}}, nil
}

func (p *twoAccounts) counts() (standing, wipes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.standing, p.wipes
}

var accountFake = &twoAccounts{s5Fake: s5Fake{name: accountCloud}}

func init() { providers.RegisterProvider(accountCloud, accountFake) }

// ownInstallation is a failed installation in the account own, on disk and in
// a new handler. state "" writes no state at all.
func ownInstallation(t *testing.T, id, state string, left *providers.WipeResult) (*Handler, *Deployment, string) {
	t.Helper()
	twoCloudFiles(t, nil)
	accountFake.mu.Lock()
	accountFake.standing, accountFake.wipes, accountFake.left = 3, 0, left
	accountFake.mu.Unlock()
	root, records := storeDirForBackgroundWriters(t), storeDirForBackgroundWriters(t)
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	if state != "" {
		s5Seed(t, filepath.Join(root, id), state)
	}
	st, err := store.New(records)
	if err != nil {
		t.Fatal(err)
	}
	dep := &Deployment{ID: id, Status: "failed", StartedAt: time.Now().Add(-45 * time.Minute), Request: provisioner.Request{
		SovereignFQDN: id + ".example.com", SovereignDomainMode: "byo", Provider: accountCloud,
		Regions: []provisioner.RegionSpec{{Provider: accountCloud, CloudRegion: "ra"}},
	}}
	h := NewWithStore(silentLogger(), &fakePDM{}, st)
	h.deployments.Store(id, dep)
	h.persistDeployment(dep)
	return h, dep, records
}

// recordStands reports whether the saved record is still open: there and not wiped.
func recordStands(t *testing.T, records, id string) bool {
	t.Helper()
	st, err := store.New(records)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.Load(id)
	return err == nil && rec.Status != "wiped"
}

func TestWipe_TheAccessOfAnotherAccountIsRefused(t *testing.T) {
	h, dep, records := ownInstallation(t, "dep-other-account", ownState, nil)
	w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"access_key":"b-secret"}}`)
	if w.Code == http.StatusAccepted {
		waitForWipeDone(t, dep, 60*time.Second)
	}
	standing, wipes := accountFake.counts()
	if standing != 3 || wipes != 0 {
		t.Errorf("%d of 3 objects stand and the cloud was asked to destroy %d times; want 3 and 0", standing, wipes)
	}
	if !recordStands(t, records, dep.ID) {
		t.Errorf("the record is closed while %d objects stand in the installation's own account", standing)
	}
	message := refusedWipe(t, w, dep, twoRoots(t, dep), "credentials.access_key")
	for _, want := range []string{`the cloud "` + accountCloud + `"`, "another account", "Nothing was removed", "record stays", "ask for the wipe again"} {
		if !strings.Contains(message, want) {
			t.Errorf("the refusal does not say %q: %s", want, message)
		}
	}
}

// After a restart the access is the kept one: the comparison sees it before the
// platform's own access to the cloud, also in a wipe that goes on by itself.
func TestWipe_TheKeptAccessIsComparedAfterARestart(t *testing.T) {
	for _, c := range []struct {
		name, status, kept, mounted string
		ends                        string
	}{
		{"asked for, the kept access is the installation's", "failed", "OWN-VALUE", "b-secret", "wiped"},
		{"asked for, the kept access is another account's", "failed", "b-secret", "OWN-VALUE", "refused"},
		{"it goes on, the kept access is the installation's", "wiping", "OWN-VALUE", "b-secret", "wiped"},
		{"it goes on, the kept access is another account's", "wiping", "b-secret", "OWN-VALUE", "failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			useBounds(t, func(*provisioner.KeptKeysBounds) {})
			useVault(t, newMemVault())
			h, dep, records := ownInstallation(t, "0a1b2c3d4e5f6d01", ownState, nil)
			twoCloudFiles(t, map[string]string{"cloud-credential." + accountCloud + ".access_key": c.mounted})
			req := dep.Request
			req.Credentials = map[string]string{"access_key": c.kept}
			if err := keepKeys(h, dep, req, false); err != nil {
				t.Fatal(err)
			}
			dep.mu.Lock()
			dep.Status, dep.FinishedAt = c.status, time.Now() // the keys of a failed one stay for a day from here
			dep.mu.Unlock()
			h.persistDeployment(dep)

			st, err := store.New(records)
			if err != nil {
				t.Fatal(err)
			}
			h = NewWithStore(silentLogger(), &fakePDM{}, st)
			dep = loaded(t, h, dep.ID)
			if c.status == "failed" {
				w := callWipeDeployment(h, dep.ID, "", `{}`)
				if c.ends == "refused" {
					refusedWipe(t, w, dep, twoRoots(t, dep), "credentials.access_key")
				} else if w.Code != http.StatusAccepted {
					t.Fatalf("the wipe answered %d: %s", w.Code, w.Body)
				}
			}
			switch c.ends {
			case "failed": // it did not begin, so it left no report
				inAMinute(t, "the wipe stopped", func() bool {
					dep.mu.Lock()
					defer dep.mu.Unlock()
					return dep.Status != "wiping" && !dep.wipeInFlight
				})
			case "wiped":
				waitForWipeDone(t, dep, 60*time.Second)
			}
			status, text := stateOf(dep)
			standing, wipes := accountFake.counts()
			if c.ends == "wiped" {
				if status != "wiped" || standing != 0 || wipes != 1 || recordStands(t, records, dep.ID) {
					t.Errorf("status %q (%s), %d objects after %d wipes; want wiped, 0 after 1 and the record closed", status, text, standing, wipes)
				}
				return
			}
			if status != "failed" || standing != 3 || wipes != 0 || !recordStands(t, records, dep.ID) {
				t.Errorf("status %q (%s), %d of 3 objects after %d wipes; want failed, 3 after 0 and the record kept", status, text, standing, wipes)
			}
			if c.ends == "failed" && !strings.Contains(text, "another account") {
				t.Errorf("the record does not say why the wipe did not go on: %s", text)
			}
		})
	}
}

// twoRoots is the work root of dep as refusedWipe reads it, which looks for the
// folders of two clouds: the second one is written beside the first here.
func twoRoots(t *testing.T, dep *Deployment) string {
	t.Helper()
	root := os.Getenv("CATALYST_TOFU_WORKDIR")
	s5Seed(t, filepath.Join(root, dep.ID+"~r1"), "{}")
	return root
}

func TestWipe_TheOwnAccessEndsClean(t *testing.T) {
	h, dep, records := ownInstallation(t, "dep-own-account", ownState, nil)
	if w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"access_key":"OWN-VALUE"}}`); w.Code != http.StatusAccepted {
		t.Fatalf("the wipe answered %d: %s", w.Code, w.Body)
	}
	waitForWipeDone(t, dep, 60*time.Second)
	if standing, wipes := accountFake.counts(); standing != 0 || wipes != 1 {
		t.Errorf("%d objects stand after %d wipes, want 0 after 1", standing, wipes)
	}
	dep.mu.Lock()
	status, report := dep.Status, dep.lastWipeReport
	dep.mu.Unlock()
	if status != "wiped" || report.RecordRetained || recordStands(t, records, dep.ID) {
		t.Errorf("status %q, report %+v; want wiped and the record closed", status, report)
	}
	const read = accountCloud + ": read after the destroy: servers, buckets; not read: none that the adapter knows of"
	if !slices.Equal(report.AccountRead, []string{read}) || !slices.ContainsFunc(dep.snapshotEvents(), func(ev provisioner.Event) bool { return ev.Message == read }) {
		t.Errorf("the closing says %q of what was read, want %q there and in the event log", report.AccountRead, read)
	}
}

// A destroy that ended well closes the record only when the account was read
// and is empty, and when the platform still knows which account that is.
func TestWipe_TheRecordStaysUntilTheOwnAccountIsReadAndEmpty(t *testing.T) {
	for _, c := range []struct {
		name, state string
		installed   bool
		left        *providers.WipeResult
		says        string
		stays       bool
	}{
		{"something stands", ownState, true, &providers.WipeResult{TofuDestroyed: true, NotEmpty: true, KindsRead: []string{"servers"}, ResidualOrphans: map[string][]string{"networks": {"n"}}}, "networks: 1", true},
		{"a list failed", ownState, true, &providers.WipeResult{TofuDestroyed: true, NotEmpty: true, KindsRead: []string{"servers"}, Errors: []string{"list networks: status 503"}}, "could not be read whole", true},
		{"nothing was read", ownState, true, &providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: true}, "nothing of the account was read", true},
		{"no state of an installation that was made", "", true, nil, "cannot tell which account", true},
		{"no state of one that never was", "", false, nil, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, dep, records := ownInstallation(t, "dep-account-read", c.state, c.left)
			if c.installed {
				dep.Result = &provisioner.Result{SovereignFQDN: dep.Request.SovereignFQDN}
			}
			if w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"access_key":"OWN-VALUE"}}`); w.Code != http.StatusAccepted {
				t.Fatalf("the wipe answered %d: %s", w.Code, w.Body)
			}
			waitForWipeDone(t, dep, 60*time.Second)
			dep.mu.Lock()
			status, report := dep.Status, dep.lastWipeReport
			dep.mu.Unlock()
			if report.RecordRetained != c.stays || recordStands(t, records, dep.ID) != c.stays || (status == "failed") != c.stays {
				t.Errorf("status %q, retained %v; want the record kept: %v", status, report.RecordRetained, c.stays)
			}
			if !strings.Contains(report.NextStep, c.says) {
				t.Errorf("the next step does not say %q: %s", c.says, report.NextStep)
			}
		})
	}
}

// The janitor holds itself to the same comparison: another account's access is
// never the proof that nothing stands, and never destroys.
func TestJanitor_TheAccessOfAnotherAccountProvesNothing(t *testing.T) {
	h, dep, _ := ownInstallation(t, "dep-janitor-account", ownState, nil)
	twoCloudFiles(t, map[string]string{"cloud-credential." + accountCloud + ".access_key": "b-secret"})
	root := os.Getenv("CATALYST_TOFU_WORKDIR")
	if alive, err := h.failedDeploymentInfraAlive(context.Background(), dep, root); !alive || err == nil {
		t.Errorf("alive %v, %v; want alive and the reason", alive, err)
	}
	if err := h.destroyFailedDeploymentInfra(context.Background(), dep, root); err == nil || !strings.Contains(err.Error(), "another account") {
		t.Errorf("the janitor's destroy: %v, want it refused", err)
	}
	if _, wipes := accountFake.counts(); wipes != 0 {
		t.Errorf("the janitor asked the cloud to destroy %d times", wipes)
	}
	if fe := providergroup.CheckAccounts(context.Background(), janitorCalls(silentLogger(), dep, root)); fe == nil {
		t.Error("the check of the janitor's calls passed")
	}
}

func callDelete(h *Handler, id string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Delete("/api/v1/deployments/{id}", h.DeleteDeployment)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil))
	return w
}

// The record of an installation whose account nothing tells is closed by nobody
// but a person: not by a second wipe, not by the janitor, in neither of its modes.
func TestAccountUnknown_OnlyAPersonClosesTheRecord(t *testing.T) {
	for _, c := range []struct{ name, state string }{
		{"no state", ""},
		{"the empty state a destroy writes into an empty folder", `{"version":4,"lineage":"l","resources":[]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, dep, records := ownInstallation(t, "dep-unknown", c.state, nil)
			dep.Result = &provisioner.Result{SovereignFQDN: dep.Request.SovereignFQDN}
			stands := func(after string, wipes int) {
				t.Helper()
				standing, asked := accountFake.counts()
				if _, held := h.deployments.Load(dep.ID); standing != 3 || asked != wipes || !held || !recordStands(t, records, dep.ID) {
					t.Errorf("after %s: %d of 3 objects, %d wipes (want %d), record held %v and on disk %v", after, standing, asked, wipes, held, recordStands(t, records, dep.ID))
				}
			}
			root := os.Getenv("CATALYST_TOFU_WORKDIR")
			twoCloudFiles(t, map[string]string{"cloud-credential." + accountCloud + ".access_key": "OWN-VALUE"})
			reap := func(when string, wipes int) {
				t.Helper()
				for _, destructive := range []string{"", "true"} {
					t.Setenv("CATALYST_JANITOR_DESTRUCTIVE", destructive)
					if h.gateFailedReap(dep.ID, root) {
						t.Errorf("%s, destructive %q: the janitor may reap the record", when, destructive)
					}
					stands("the janitor "+when, wipes)
				}
				if alive, err := h.failedDeploymentInfraAlive(context.Background(), dep, root); !alive || !errors.Is(err, providergroup.ErrAccountUnknown) || !strings.Contains(err.Error(), "DELETE /api/v1/deployments/"+dep.ID) {
					t.Errorf("the janitor's reason: %v, %v; want the unknown account and what a person does", alive, err)
				}
				if err := h.destroyFailedDeploymentInfra(context.Background(), dep, root); !errors.Is(err, providergroup.ErrAccountUnknown) {
					t.Errorf("the janitor's destroy: %v, want it refused", err)
				}
			}
			reap("before a wipe", 0)
			asked := 0
			if c.state == "" { // with the empty state the access is compared, and refused here
				if w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"access_key":"b-secret"}}`); w.Code != http.StatusAccepted {
					t.Fatalf("the first wipe answered %d: %s", w.Code, w.Body)
				}
				waitForWipeDone(t, dep, 60*time.Second)
				asked = 1
				stands("the first wipe", asked)
				reap("after a wipe", asked)
			}
			w := callWipeDeployment(h, dep.ID, "", `{"credentials":{"access_key":"b-secret"}}`)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot tell which account") || !strings.Contains(w.Body.String(), "DELETE /api/v1/deployments/"+dep.ID) {
				t.Errorf("the wipe answered %d: %s; want a refusal that says what a person does", w.Code, w.Body)
			}
			stands("the refused wipe", asked)
			if w := callDelete(h, dep.ID); w.Code != http.StatusOK || recordStands(t, records, dep.ID) {
				t.Errorf("the record-only delete answered %d: %s; want the record closed", w.Code, w.Body)
			}
		})
	}
}
