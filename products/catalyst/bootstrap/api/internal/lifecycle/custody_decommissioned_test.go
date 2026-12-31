package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// goneFixture is a parent with one released child whose key it counts as
// taken, and the audit events of the calls in the order they came.
type goneFixture struct {
	*custFixture
	bus *audit.Bus
}

func newGone(t *testing.T, released bool) *goneFixture {
	t.Helper()
	f := &goneFixture{custFixture: custNew(t), bus: audit.NewBus(audit.BusConfig{})}
	f.st.rec.Request.CloudCredentialFingerprint = map[string]string{"hetzner": "f1"}
	if released {
		if err := f.st.Release(custID, Tombstone(f.st.rec, custNow, custSerial, custLineage)); err != nil {
			t.Fatal(err)
		}
		f.st.released = 0
	}
	f.c.Audit = func() *audit.Bus { return f.bus }
	return f
}

func (f *goneFixture) report(id string, claims *auth.Claims) *httptest.ResponseRecorder {
	return f.reportOf(id, custFQDN, claims)
}

// reportOf is the report that the Sovereign fqdn is gone, under id.
func (f *goneFixture) reportOf(id, fqdn string, claims *auth.Claims) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Post("/api/v1/deployments/{id}/decommissioned", f.c.Decommissioned)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments/"+id+"/decommissioned", strings.NewReader("{}"))
	if fqdn != "" {
		req.Header.Set(ConfirmFQDNHeader, fqdn)
	}
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// taken fails when the record is not as it was before the report.
func (f *goneFixture) taken(when string) {
	f.t.Helper()
	if f.st.released != 0 || f.st.rec.Custody.CredentialFreedAt != nil || f.st.rec.Request.CloudCredentialFingerprint["hetzner"] != "f1" {
		f.t.Errorf("%s: the key was freed: %s", when, custJSON(f.t, f.st.rec))
	}
}

func (f *goneFixture) events(want ...string) []audit.Event {
	f.t.Helper()
	list := f.bus.List("", nil, 100)
	if len(list) != len(want) {
		f.t.Fatalf("%d audit events, want %d: %+v", len(list), len(want), list)
	}
	count := map[string]int{}
	for _, w := range want {
		count[w]++
	}
	for _, e := range list {
		count[e.Result]--
		if e.AuditType != AuditTypeDecommissionReported || e.Actor == "" || strings.Contains(custJSON(f.t, e), "f1") {
			f.t.Errorf("the event %+v", e)
		}
	}
	for result, n := range count {
		if n != 0 {
			f.t.Errorf("results %+v, want %v (%s)", list, want, result)
		}
	}
	return list
}

// The owner of the record and a sovereign-admin free the key of a released
// child; the rest of its tombstone stays, and a repeat changes nothing.
func TestTheReportOfADecommissionFreesTheKeyOnce(t *testing.T) {
	for name, claims := range map[string]*auth.Claims{
		"the owner":                       {Email: "Owner@omani.homes", Tier: "viewer"},
		"a sovereign-admin of the parent": {Email: "admin@omani.homes", Tier: "admin"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGone(t, true)
			before := f.st.rec
			first := f.report(custID, claims)
			var got struct{ DeploymentID, CredentialFreedAt string }
			if err := json.Unmarshal(first.Body.Bytes(), &got); err != nil || first.Code != http.StatusOK || got.DeploymentID != custID || got.CredentialFreedAt != custNow.Format(time.RFC3339) {
				t.Fatalf("the report: %d %s", first.Code, first.Body)
			}
			want := before
			want.Request.CloudCredentialFingerprint, want.Custody.CredentialFreedAt = nil, &custNow
			if custJSON(t, f.st.rec) != custJSON(t, want) || !IsTombstone(f.st.rec) {
				t.Errorf("the tombstone is now %s", custJSON(t, f.st.rec))
			}
			disk, err := os.ReadFile(filepath.Join(f.p.Records, custID+".json"))
			if err != nil {
				t.Fatal(err)
			}
			f.c.Now = func() time.Time { return custNow.Add(time.Hour) }
			again := f.report(custID, claims)
			after, err := os.ReadFile(filepath.Join(f.p.Records, custID+".json"))
			if err != nil || again.Code != http.StatusOK || again.Body.String() != first.Body.String() || f.st.released != 1 || string(after) != string(disk) {
				t.Errorf("the repeat: %d %s, %d saves, %v", again.Code, again.Body, f.st.released, err)
			}
			for _, e := range f.events("ok", "ok") {
				if e.SovereignID != custID || e.Actor != claims.Email {
					t.Errorf("the event %+v", e)
				}
			}
		})
	}
}

// Every other caller is answered as if there were no such deployment, and
// each call is one audit event.
func TestTheReportOfADecommissionRefusesEveryOtherCaller(t *testing.T) {
	for name, claims := range map[string]*auth.Claims{
		"no session":                               nil,
		"a stranger":                               {Email: "stranger@omani.homes"},
		"an operator tier":                         {Email: "other@omani.homes", Tier: "operator"},
		"a session without an address":             {Sub: "s"},
		"the owner's Organization session":         {Email: custOwner, Tier: auth.OrgScopedTier},
		"an agent with the owner's address":        {Email: custOwner, Typ: "agent"},
		"an admin session confined as an agent is": {Email: "admin@omani.homes", Tier: "admin", Typ: "agent"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGone(t, true)
			got := f.report(custID, claims)
			unknown := f.report(custOther, claims)
			if got.Code != http.StatusNotFound || strings.ReplaceAll(got.Body.String(), custID, custOther) != unknown.Body.String() {
				t.Errorf("%d %s, an unknown id: %d %s", got.Code, got.Body, unknown.Code, unknown.Body)
			}
			f.taken(name)
			f.events("denied", "denied")
		})
	}
	t.Run("a record without an owner", func(t *testing.T) {
		f := newGone(t, true)
		f.st.rec.OwnerEmail = ""
		if got := f.report(custID, &auth.Claims{Sub: "s"}); got.Code != http.StatusNotFound {
			t.Errorf("%d %s", got.Code, got.Body)
		}
		f.taken("no owner")
	})
	t.Run("a text that is no id stays out of the audit trail", func(t *testing.T) {
		f := newGone(t, true)
		if got := f.report("-no-id", &auth.Claims{Email: "admin@omani.homes", Tier: "admin"}); got.Code != http.StatusNotFound {
			t.Errorf("%d %s", got.Code, got.Body)
		}
		if e := f.events("denied")[0]; e.SovereignID != "" {
			t.Errorf("the event %+v", e)
		}
	})
}

// A report that names no Sovereign, or another one than the record, frees
// nothing: also for a sovereign-admin, whose session passes for every record.
func TestTheReportOfADecommissionOfAnotherSovereignFreesNothing(t *testing.T) {
	admin := &auth.Claims{Email: "admin@omani.homes", Tier: "admin"}
	for name, fqdn := range map[string]string{
		"no FQDN":               "",
		"an empty FQDN":         " ",
		"another Sovereign":     "other.omani.works",
		"a part of the FQDN":    "omani.works",
		"a name below the FQDN": "x." + custFQDN,
	} {
		t.Run(name, func(t *testing.T) {
			f := newGone(t, true)
			if got := f.reportOf(custID, fqdn, admin); got.Code != http.StatusPreconditionFailed || !strings.Contains(got.Body.String(), ErrConfirmFQDNRequired) {
				t.Errorf("%d %s", got.Code, got.Body)
			}
			f.taken(name)
			f.events("denied")
		})
	}
	t.Run("a record without an FQDN", func(t *testing.T) {
		f := newGone(t, true)
		f.st.rec.Request.SovereignFQDN = ""
		if got := f.reportOf(custID, "", admin); got.Code != http.StatusPreconditionFailed {
			t.Errorf("%d %s", got.Code, got.Body)
		}
		f.taken("no FQDN on the record")
	})
	t.Run("letter case and spaces are not compared", func(t *testing.T) {
		f := newGone(t, true)
		if got := f.reportOf(custID, " "+strings.ToUpper(custFQDN)+" ", admin); got.Code != http.StatusOK || f.st.rec.Custody.CredentialFreedAt == nil {
			t.Errorf("%d %s", got.Code, got.Body)
		}
	})
}

// A child that is not released keeps its key: the parent wipes it itself.
func TestTheReportOfADecommissionFreesNothingOfAChildThatIsNotReleased(t *testing.T) {
	f := newGone(t, false)
	if got := f.report(custID, &auth.Claims{Email: custOwner}); got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "not-released") {
		t.Errorf("%d %s", got.Code, got.Body)
	}
	f.taken("not released")
	f.events("denied")
}

// A record that cannot be saved frees nothing, and the next report does.
func TestTheReportOfADecommissionThatIsNotSavedFreesNothing(t *testing.T) {
	f := newGone(t, true)
	f.st.releaseErr = errors.New("no room")
	owner := &auth.Claims{Email: custOwner}
	if got := f.report(custID, owner); got.Code != http.StatusInternalServerError || !strings.Contains(got.Body.String(), "not-freed") {
		t.Errorf("%d %s", got.Code, got.Body)
	}
	f.taken("not saved")
	f.st.releaseErr = nil
	if got := f.report(custID, owner); got.Code != http.StatusOK || f.st.rec.Custody.CredentialFreedAt == nil {
		t.Errorf("the next report: %d %s", got.Code, got.Body)
	}
	f.events("error", "ok")
}

// A tombstone from before the fingerprints gets the time too: the owner's
// report is on the record.
func TestTheReportOfADecommissionOfARecordWithoutAFingerprint(t *testing.T) {
	f := newGone(t, true)
	f.st.rec.Request.CloudCredentialFingerprint = nil
	if got := f.report(custID, &auth.Claims{Email: custOwner}); got.Code != http.StatusOK || f.st.rec.Custody.CredentialFreedAt == nil {
		t.Errorf("%d %s", got.Code, got.Body)
	}
}

// The tombstone of a freed tombstone is itself, and the custody report says
// when the key was freed.
func TestAFreedTombstoneStaysOne(t *testing.T) {
	rec := Tombstone(custFull(custID, ""), custNow, custSerial, custLineage)
	rec.Custody.CredentialFreedAt = &custNow
	if again := Tombstone(rec, custNow, custSerial, custLineage); custJSON(t, again) != custJSON(t, rec) || !IsTombstone(rec) {
		t.Errorf("the tombstone of the freed tombstone: %s", custJSON(t, again))
	}
	f := newGone(t, true)
	f.st.rec.Custody.CredentialFreedAt = &custNow
	r := chi.NewRouter()
	r.Get("/{id}", f.c.Report)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+custID, nil))
	var rep Report
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil || rep.CredentialFreedAt != custNow.Format(time.RFC3339) {
		t.Errorf("the custody report: %d %s", w.Code, w.Body)
	}
}
