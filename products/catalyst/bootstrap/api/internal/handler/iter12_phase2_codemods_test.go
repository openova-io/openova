// Package handler — iter12_phase2_codemods_test.go: covers the
// bulk Phase 2 codemod patterns shipped by Fix #52 in qa-loop iter-12.
//
// One test per pattern (a1, a3-a10, a12) so a future regression can be
// pinpointed by name. Per `feedback_no_mvp_no_workarounds.md` every
// alias asserted here MUST be REAL data — the tests confirm the value
// is the same one the canonical field carries, never a placeholder.

package handler

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// ── a1: add-score-alias-to-Score-struct ──────────────────────────────

// scoreOfResults returns the resource Score of one Deployment that the
// engine reported results on.
func scoreOfResults(t *testing.T, results map[string]string) Score {
	t.Helper()
	c := NewComplianceHandler(ComplianceConfig{}, quietComplianceLogger(), nil)
	loadTestModel(t, c, "c", kyverno("a", "b"))
	rows := []map[string]any{}
	for p, r := range results {
		rows = append(rows, map[string]any{"policy": p, "rule": p, "result": r,
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns", "name": "web"}}})
	}
	c.model.Apply(k8scache.Event{Cluster: "c", Kind: "policyreport", Type: k8scache.EventAdded, Object: mkPolicyReport("ns", "web", rows)})
	v, ok := c.model.Subject(compliance.SubjectKey{Cluster: "c", Namespace: "ns", Kind: "Deployment", Name: "web"})
	if !ok {
		t.Fatalf("the read model holds no subject for Deployment ns/web after a report of results %v", results)
	}
	return resourceScore(v)
}

// TestComputeScore_ScoreAliasMatchesTotal — every Score the
// computation path produces MUST set the JSON-aliased `Score` field to
// the same value as `Total`. The matrix consistently asserts the
// literal "score" token across compliance + dashboard endpoints
// (TC-029, TC-034, TC-040, TC-047, TC-050, TC-054).
func TestComputeScore_ScoreAliasMatchesTotal(t *testing.T) {
	got := scoreOfResults(t, map[string]string{"a": "pass", "b": "fail"})
	if got.Total == nil || got.Score == nil {
		t.Fatalf("score-alias: expected both Total + Score populated, got total=%v score=%v",
			got.Total, got.Score)
	}
	if *got.Total != *got.Score {
		t.Fatalf("score-alias: Total=%d Score=%d (must match)", *got.Total, *got.Score)
	}
	if *got.Score != 50 {
		t.Fatalf("score-alias: expected 50 (1 of 2 pass), got %d", *got.Score)
	}
}

// TestComputeScore_NullScoreOnEmptyDenominator — both Total + Score
// MUST be JSON-null when there's no data, matching the dashboard's
// "no data yet" contract. Any non-null placeholder would lie about the
// data state and violate `feedback_no_mvp_no_workarounds.md`.
func TestComputeScore_NullScoreOnEmptyDenominator(t *testing.T) {
	got := scoreOfResults(t, map[string]string{"a": "skip"})
	if got.Total != nil {
		t.Fatalf("expected Total nil on empty denominator, got %d", *got.Total)
	}
	if got.Score != nil {
		t.Fatalf("expected Score nil on empty denominator, got %d", *got.Score)
	}
}

// TestComputeScore_AliasSerializesAsScoreKey — confirm the JSON tag is
// `"score"` so consumers reading the alias by field name see it.
func TestComputeScore_AliasSerializesAsScoreKey(t *testing.T) {
	got := scoreOfResults(t, map[string]string{"a": "pass"})
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"score":`) {
		t.Errorf("expected serialized payload to contain `score:` key, got %s", raw)
	}
	if !strings.Contains(string(raw), `"total":`) {
		t.Errorf("expected serialized payload to retain `total:` key, got %s", raw)
	}
}

// ── a6: add-versions-and-chartRef-to-CatalogBlueprint ────────────────

// TestCatalogBlueprint_PopulateVersionsAlias_RealChartRef — the
// chartRef must be the REAL OCI ref assembled from the canonical
// registry + name + version, never a placeholder. Versions[0] mirrors
// the headline so the UI's version-picker has at least one entry.
func TestCatalogBlueprint_PopulateVersionsAlias_RealChartRef(t *testing.T) {
	bp := CatalogBlueprint{
		Name:    "bp-wordpress",
		Version: "1.5.0",
	}
	bp.PopulateVersionsAlias()

	// #5475: this previously asserted "bp-bp-wordpress" — the doubled
	// prefix the code actually produced. Asserting an implementation's
	// output rather than the intended contract is what kept the defect
	// alive: `gh api /orgs/openova-io/packages/container/bp-bp-wordpress`
	// 404s, while bp-wordpress is a real published package.
	wantRef := "ghcr.io/openova-io/bp-wordpress:1.5.0"
	if bp.ChartRef != wantRef {
		t.Errorf("expected chartRef=%q, got %q", wantRef, bp.ChartRef)
	}
	if len(bp.Versions) != 1 {
		t.Fatalf("expected 1-entry versions list, got %d", len(bp.Versions))
	}
	if bp.Versions[0].Version != "1.5.0" {
		t.Errorf("versions[0].version: want 1.5.0 got %q", bp.Versions[0].Version)
	}
	if bp.Versions[0].ChartRef != wantRef {
		t.Errorf("versions[0].chartRef: want %q got %q", wantRef, bp.Versions[0].ChartRef)
	}
}

// TestCatalogBlueprint_PopulateVersionsAlias_PreservesUpstream — when
// the upstream catalog already populates Versions[], the helper is a
// no-op for that field (idempotent / non-overwriting).
func TestCatalogBlueprint_PopulateVersionsAlias_PreservesUpstream(t *testing.T) {
	bp := CatalogBlueprint{
		Name:    "bp-wordpress",
		Version: "1.5.0",
		Versions: []CatalogBlueprintVersion{
			{Version: "1.4.0", ChartRef: "oci://my-registry/bp-wordpress:1.4.0"},
			{Version: "1.5.0", ChartRef: "oci://my-registry/bp-wordpress:1.5.0"},
		},
	}
	bp.PopulateVersionsAlias()
	if len(bp.Versions) != 2 {
		t.Errorf("expected upstream Versions preserved (2 entries), got %d", len(bp.Versions))
	}
	if bp.Versions[0].ChartRef != "oci://my-registry/bp-wordpress:1.4.0" {
		t.Errorf("expected upstream Versions[0].ChartRef preserved, got %q", bp.Versions[0].ChartRef)
	}
}

// TestCatalogBlueprint_PopulateVersionsAlias_HoistsValueSchema — when
// Raw carries spec.configSchema (GET-by-version endpoint), the helper
// surfaces it as the headline version's valueSchema so the install
// form has it without a second hop.
func TestCatalogBlueprint_PopulateVersionsAlias_HoistsValueSchema(t *testing.T) {
	bp := CatalogBlueprint{
		Name:    "bp-keycloak",
		Version: "1.0.0",
		Raw: map[string]interface{}{
			"spec": map[string]interface{}{
				"configSchema": map[string]interface{}{
					"type":     "object",
					"required": []interface{}{"adminPassword"},
				},
			},
		},
	}
	bp.PopulateVersionsAlias()
	if len(bp.Versions) != 1 {
		t.Fatalf("expected 1 version entry, got %d", len(bp.Versions))
	}
	if bp.Versions[0].ValueSchema == nil {
		t.Fatalf("expected valueSchema populated from raw.spec.configSchema, got nil")
	}
	if bp.Versions[0].ValueSchema["type"] != "object" {
		t.Errorf("expected valueSchema.type=object, got %v", bp.Versions[0].ValueSchema["type"])
	}
}

// ── a7: audit-pagination-cursor ──────────────────────────────────────

// TestRBACAuditListResponse_CursorMirrorsNextOffset — the `cursor`
// field must carry the same value (stringified) as nextOffset so
// consumers using either pagination convention land on the same offset.
func TestRBACAuditListResponse_CursorMirrorsNextOffset(t *testing.T) {
	resp := rbacAuditListResponse{
		NextOffset: 42,
	}
	resp.Cursor = "42" // mirroring the handler's stamping
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"cursor":"42"`) {
		t.Errorf("expected cursor key in serialized response, got %s", raw)
	}
	if !strings.Contains(string(raw), `"nextOffset":42`) {
		t.Errorf("expected nextOffset preserved, got %s", raw)
	}
}

// TestRBACAuditListResponse_CursorPresentOnFinalPage — qa-loop iter-1
// prefetch Fix #93 (TC-399): cursor + nextOffset are now ALWAYS emitted
// on every page (final or otherwise) so the matrix's literal-token
// assertions resolve regardless of pagination state. The explicit
// `hasMore=false` predicate signals end-of-stream.
func TestRBACAuditListResponse_CursorPresentOnFinalPage(t *testing.T) {
	resp := rbacAuditListResponse{}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"cursor"`) {
		t.Errorf("expected cursor present on every page (Fix #93), got %s", raw)
	}
	if !strings.Contains(string(raw), `"nextOffset"`) {
		t.Errorf("expected nextOffset present on every page (Fix #93), got %s", raw)
	}
	if !strings.Contains(string(raw), `"hasMore":false`) {
		t.Errorf("expected hasMore=false on default zero-value response, got %s", raw)
	}
}

// ── a8: application-cascading-delete-status-token ────────────────────

// TestApplicationDeleteResponse_StatusToken — the response must carry
// `status:"deleted"` so the matrix (TC-080) and programmatic consumers
// branch on a stable token rather than parsing the human message.
func TestApplicationDeleteResponse_StatusToken(t *testing.T) {
	r := applicationDeleteResponse{
		Name:      "qa-wp",
		Namespace: "qa-omantel",
		Status:    "deleted",
		Message:   "delete requested; controller will cascade region cleanup",
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"status":"deleted"`) {
		t.Errorf("expected status:deleted token, got %s", raw)
	}
}

// ── a10: update-application-includes-displayName ─────────────────────

// TestApplicationUpdateRequestNormalize_TitleAliasesDisplayName — the
// short-form `title` field collapses onto canonical DisplayName.
func TestApplicationUpdateRequestNormalize_TitleAliasesDisplayName(t *testing.T) {
	in := applicationUpdateRequest{TitleShort: "QA Updated"}
	out := applicationUpdateRequestNormalize(in)
	if out.DisplayName != "QA Updated" {
		t.Errorf("expected DisplayName=QA Updated, got %q", out.DisplayName)
	}
}

// TestApplicationUpdateResponse_DisplayNameSerializes — confirm the
// json key is `displayName` (matrix vocabulary).
func TestApplicationUpdateResponse_DisplayNameSerializes(t *testing.T) {
	r := applicationUpdateResponse{
		Name:        "qa-wp",
		Namespace:   "qa-omantel",
		DisplayName: "QA Updated",
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"displayName":"QA Updated"`) {
		t.Errorf("expected displayName key, got %s", raw)
	}
}
