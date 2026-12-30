package api

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/crypto"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// meterKind is a registered kind with no optional ability: no purge, no
// rules of its own.
type meterKind struct{}

func (meterKind) Kind() string                                                      { return "zz-api-meter" }
func (meterKind) Layer() string                                                     { return collector.LayerPlatform }
func (meterKind) NeedsCredential() bool                                             { return false }
func (meterKind) Verify(context.Context, collector.Source, map[string]string) error { return nil }
func (meterKind) Run(context.Context)                                               {}
func (meterKind) ClassOf(string) string                                             { return "other" }

func init() { collector.Register(meterKind{}) }

// A source of a kind no collector serves is kept, and its verification
// fails it with "unknown source kind" without calling any collector; the
// cloud kind's check is the one the registry hands out for its own kind.
func TestIntegrationVerifyOfAnUnservedKind(t *testing.T) {
	h, st, mail, ver, _ := setupAPI(t)
	ctx := context.Background()
	op := &client{t: t, h: h}
	op.signIn(opEmail, mail)
	keys, _ := crypto.NewKeyringFromBytes(bytes.Repeat([]byte{3}, 32))
	enc, _ := keys.Seal([]byte("throwaway-secret"))

	c, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "kinds", Name: "Kinds", AdminEmail: "a@kinds.example", StartDate: "2026-08-01"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		kind, project string
		code          int
		status        string
		lastError     string // "" = none
		cloudCalls    int
	}{
		{"acme-unserved", "ok-1", http.StatusUnprocessableEntity, "failed", "unknown source kind", 0},
		{"huawei-project", "ok-2", http.StatusOK, "verified", "", 1},
		{"huawei-project", "bad-3", http.StatusUnprocessableEntity, "failed", "APIGW.0301: Incorrect IAM authentication information", 1},
	}
	for _, tc := range cases {
		ver.mu.Lock()
		ver.calls = nil
		ver.mu.Unlock()
		src, _, err := st.UpsertSource(ctx, c.ID, tc.kind, "me-east-215", tc.project)
		if err != nil {
			t.Fatal(err)
		}
		cred, err := st.CreateCredential(ctx, c.ID, "AK-"+tc.project, enc)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetSourceCredential(ctx, src.ID, cred.ID); err != nil {
			t.Fatal(err)
		}
		rec, out := op.do("POST", "/api/v1/sources/"+src.ID+"/verify", "", nil)
		if rec.Code != tc.code || out["status"] != tc.status {
			t.Fatalf("%s/%s: verify = %d %s; want %d status %s", tc.kind, tc.project, rec.Code, rec.Body.String(), tc.code, tc.status)
		}
		got, err := st.GetSource(ctx, store.OperatorScope, src.ID)
		if err != nil {
			t.Fatal(err)
		}
		lastErr := ""
		if got.LastError != nil {
			lastErr = *got.LastError
		}
		if got.Status != tc.status || !strings.HasPrefix(lastErr, tc.lastError) || (tc.lastError == "") != (lastErr == "") {
			t.Fatalf("%s/%s: stored status %q error %q; want %q %q", tc.kind, tc.project, got.Status, lastErr, tc.status, tc.lastError)
		}
		if strings.Contains(rec.Body.String(), "throwaway-secret") || strings.Contains(lastErr, "throwaway-secret") {
			t.Fatalf("%s/%s: the secret reached the answer or the stored error", tc.kind, tc.project)
		}
		ver.mu.Lock()
		calls := len(ver.calls)
		ver.mu.Unlock()
		if calls != tc.cloudCalls {
			t.Fatalf("%s/%s: the cloud check ran %d times, want %d", tc.kind, tc.project, calls, tc.cloudCalls)
		}
	}
}

// The purge asks the source kind's collector for the excluded resources: a
// kind whose collector has no purge, and a kind no collector serves, are
// refused with 400 and their usage is left as it was; so is a cloud project
// source without a scope token.
func TestIntegrationPurgeOfAKindWithoutAPurge(t *testing.T) {
	h, st, mail, _, _ := setupAPI(t)
	ctx := context.Background()
	op := &client{t: t, h: h}
	op.signIn(opEmail, mail)
	c, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "nopurge", Name: "No Purge", AdminEmail: "a@nopurge.example", StartDate: "2026-08-01"})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"zz-api-meter", "acme-unserved", store.SourceKindFile} {
		src, _, err := st.UpsertSource(ctx, c.ID, kind, "me-east-215", "p-"+kind)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetSourceScopeToken(ctx, src.ID, "9a1f230f"); err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		if _, err := st.UpsertUsage(ctx, []store.UsageRecord{{CustomerID: c.ID, SourceID: src.ID, ResourceID: "bastion", ResourceKind: "x", SKU: "sku.x", Quantity: "1", Unit: "hour", WindowStart: at, WindowEnd: at.Add(time.Hour), Region: "me-east-215"}}); err != nil {
			t.Fatal(err)
		}
		rec, _ := op.do("POST", "/api/v1/sources/"+src.ID+"/purge-excluded", "", nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "a source of kind "+kind+" has no scope to purge") {
			t.Fatalf("%s: purge = %d %s; want 400 naming the kind", kind, rec.Code, rec.Body.String())
		}
		if n, _ := st.UsageCount(ctx, src.ID); n != 1 {
			t.Fatalf("%s: %d usage records after a refused purge, want 1", kind, n)
		}
	}

	// A cloud project source without a scope token has nothing excluded:
	// its collector answers ErrNoScope and the handler gives the 400 of
	// before, not a server error, and deletes nothing.
	src, _, err := st.UpsertSource(ctx, c.ID, store.SourceKindHuaweiProject, "me-east-215", "p-noscope")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	if _, err := st.UpsertUsage(ctx, []store.UsageRecord{{CustomerID: c.ID, SourceID: src.ID, ResourceID: "bastion", ResourceKind: "x", SKU: "sku.x", Quantity: "1", Unit: "hour", WindowStart: at, WindowEnd: at.Add(time.Hour), Region: "me-east-215"}}); err != nil {
		t.Fatal(err)
	}
	rec, _ := op.do("POST", "/api/v1/sources/"+src.ID+"/purge-excluded", "", nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "the source has no scope token; nothing is excluded") {
		t.Fatalf("no scope token: purge = %d %s; want 400 saying nothing is excluded", rec.Code, rec.Body.String())
	}
	if n, _ := st.UsageCount(ctx, src.ID); n != 1 {
		t.Fatalf("no scope token: %d usage records after a refused purge, want 1", n)
	}
}
