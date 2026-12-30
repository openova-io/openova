package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

var moduleAdmin = store.Session{Email: opEmail, Role: store.RoleSovereignAdmin, Roles: []store.RoleBinding{{Role: store.RoleSovereignAdmin, ScopeKind: store.ScopeKindSovereign}}}

func moduleHandler(st *store.Store, profile string) http.Handler {
	return New(Deps{Store: st, Metrics: metrics.New(), Version: "test",
		Config: config.Config{PublicURL: "https://billing.t99.omani.works", Profile: profile, OperatorEmails: []string{opEmail}}})
}

// call sends one request as the sovereign-admin and decodes the answer.
func call(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(withSession(req.Context(), moduleAdmin))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func enabledOf(t *testing.T, h http.Handler) []string {
	t.Helper()
	code, me := call(t, h, http.MethodGet, "/api/v1/me", "")
	list, ok := me["modules"].([]any)
	if code != http.StatusOK || !ok {
		t.Fatalf("GET /api/v1/me: %d, modules %v", code, me["modules"])
	}
	out := []string{}
	for _, m := range list {
		out = append(out, m.(string))
	}
	return out
}

// An engine that upgrades from the shape before the setting existed: the
// modules that have data stay on, by default, with the reason on the settings
// screen; the others are off; two replicas over the database agree.
func TestIntegrationModules_UpgradeKeepsWhatHasData(t *testing.T) {
	dsn := os.Getenv(testdb.EnvVar)
	if dsn == "" {
		testdb.Require(t)
		t.Skipf("%s not set; skipping integration test", testdb.EnvVar)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// A private schema at the shape of today's engine, on one connection so
	// the search path holds.
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{`DROP SCHEMA IF EXISTS modules_upgrade CASCADE`, `CREATE SCHEMA modules_upgrade`, `SET search_path = modules_upgrade, public`} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = db.ExecContext(c, `DROP SCHEMA IF EXISTS modules_upgrade CASCADE`)
	})
	st := store.New(db)
	if err := st.MigrateUpTo(ctx, store.MigrationModules-1); err != nil {
		t.Fatalf("migrate to the version before the setting: %v", err)
	}
	for _, seed := range []string{
		`INSERT INTO partner_tiers (name) VALUES ('Gold')`,
		`INSERT INTO capacity_regions (code, name) VALUES ('me-east-215', 'Muscat')`,
		`INSERT INTO audit_log (actor, action, details) VALUES ('ops@nc.example', 'contract.delete', '{}')`,
		`UPDATE account_mappings SET account_code = '1001', updated_by = 'ops@nc.example' WHERE key = 'cash'`,
	} {
		if _, err := db.ExecContext(ctx, seed); err != nil {
			t.Fatalf("%s: %v", seed, err)
		}
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	want := []string{store.ModulePartners, store.ModuleCapacity, store.ModuleContracts, store.ModuleFinance}
	for replica := 1; replica <= 2; replica++ {
		if got := enabledOf(t, moduleHandler(st, "sovereign")); !reflect.DeepEqual(got, want) {
			t.Fatalf("replica %d after the upgrade: %v, want %v", replica, got, want)
		}
	}
	code, s := call(t, moduleHandler(st, "sovereign"), http.MethodGet, "/api/v1/billing-settings", "")
	states, _ := s["module_states"].([]any)
	if code != http.StatusOK || s["modules"] != nil || len(states) != 6 {
		t.Fatalf("GET /billing-settings: %d, modules %v, %d states", code, s["modules"], len(states))
	}
	reasons := map[string]string{}
	for _, x := range states {
		m := x.(map[string]any)
		reasons[m["module"].(string)] = m["reason"].(string)
	}
	for m, r := range map[string]string{
		store.ModulePartners:        "on by default because this Sovereign has partners, partner tiers or partner entries in the audit trail",
		store.ModuleContracts:       "on by default because this Sovereign has contracts or contract entries in the audit trail",
		store.ModuleExternalBilling: "off by default because this Sovereign has no documents in the commercial outbox or commercial entries in the audit trail",
	} {
		if reasons[m] != r {
			t.Errorf("%s: %q, want %q", m, reasons[m], r)
		}
	}
}

// The setting through the API on a fresh database of kind sovereign: nothing
// on, a guarded route refused; switched on it answers 200; switched off it is
// refused again; null returns to the computed default; a name outside the list
// and a value that is not a list are refused; a write without the key keeps
// the list; a malformed stored list refuses every module; operator-central
// turns all six on by default.
func TestIntegrationModules_SettingThroughTheAPI(t *testing.T) {
	st := testdb.Open(t)
	h := moduleHandler(st, "sovereign")
	refused := func(when string) {
		t.Helper()
		code, body := call(t, h, http.MethodGet, "/api/v1/capacity/regions", "")
		if code != http.StatusNotFound || body["code"] != moduleDisabled || body["module"] != store.ModuleCapacity || !strings.HasPrefix(body["error"].(string), "The Capacity module is ") {
			t.Fatalf("%s: GET /capacity/regions %d %v, want the capacity refusal", when, code, body)
		}
	}
	put := func(body string, want int) map[string]any {
		t.Helper()
		code, out := call(t, h, http.MethodPut, "/api/v1/billing-settings", body)
		if code != want {
			t.Fatalf("PUT %s: %d %v, want %d", body, code, out, want)
		}
		return out
	}
	if got := enabledOf(t, h); len(got) != 0 {
		t.Fatalf("fresh: %v, want none", got)
	}
	if code, s := call(t, h, http.MethodGet, "/api/v1/billing-settings", ""); code != http.StatusOK || s["modules"] != nil || s["modules_error"] != nil {
		t.Fatalf("fresh: %d, modules %v, error %v; want never written", code, s["modules"], s["modules_error"])
	}
	refused("fresh")
	out := put(`{"discount_rule":"most-specific","modules":["capacity"]}`, http.StatusOK)
	if !reflect.DeepEqual(out["modules"], []any{"capacity"}) {
		t.Fatalf("PUT answered modules %v", out["modules"])
	}
	if code, body := call(t, h, http.MethodGet, "/api/v1/capacity/regions", ""); code != http.StatusOK {
		t.Fatalf("switched on: %d %v, want 200", code, body)
	}
	if got := enabledOf(t, h); !reflect.DeepEqual(got, []string{"capacity"}) {
		t.Fatalf("switched on: /me %v", got)
	}
	put(`{"discount_rule":"most-specific","invoice_prefix":"BILL"}`, http.StatusOK)
	if got := enabledOf(t, h); !reflect.DeepEqual(got, []string{"capacity"}) {
		t.Fatalf("a write without modules: /me %v, want the list kept", got)
	}
	put(`{"discount_rule":"most-specific","modules":[]}`, http.StatusOK)
	refused("switched off again")
	put(`{"discount_rule":"most-specific","modules":["capacity","billing"]}`, http.StatusBadRequest)
	put(`{"discount_rule":"most-specific","modules":"capacity"}`, http.StatusBadRequest)
	put(`{"discount_rule":"most-specific","modules":["capacity"]}`, http.StatusOK)
	if out = put(`{"discount_rule":"most-specific","modules":null}`, http.StatusOK); out["modules"] != nil {
		t.Fatalf("null: modules %v, want null", out["modules"])
	}
	refused("back to the computed default")
	if got := enabledOf(t, moduleHandler(st, "operator-central")); !reflect.DeepEqual(got, store.Modules) {
		t.Fatalf("operator-central: %v, want all six", got)
	}
	// The audit names the list and the previous one, as it was.
	put(`{"discount_rule":"most-specific","modules":["capacity"]}`, http.StatusOK)
	put(`{"discount_rule":"most-specific","modules":["finance"]}`, http.StatusOK)
	var details string
	if err := st.DB().QueryRow(`SELECT details::text FROM audit_log WHERE action = 'billing.settings' AND details->'modules' = '["finance"]'::jsonb AND details->'previous_modules' = '["capacity"]'::jsonb`).Scan(&details); err != nil {
		t.Fatalf("no audit of the switch from capacity to finance: %v", err)
	}
	if _, err := st.DB().Exec(`UPDATE billing_settings SET modules = '{capacity,billing}' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	code, me := call(t, h, http.MethodGet, "/api/v1/me", "")
	if code != http.StatusOK || !reflect.DeepEqual(me["modules"], []any{}) || !strings.Contains(me["modules_error"].(string), `"billing"`) {
		t.Fatalf("malformed: %d %v %v", code, me["modules"], me["modules_error"])
	}
	refused("malformed")
}
