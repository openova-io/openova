package openova

import (
	"context"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/collector/huawei"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The sync accepts a declared kind when a registered collector serves it, so
// the tests register the cloud kind the way the main program does.
func init() { collector.Register(&huawei.Plugin{}) }

// TestSyncCostSourceEveryKindClassAndLocation: one row per combination of
// the declared kind's class (served by a registered collector, one of the
// adapter's own, any other name) and whether the region and project are
// given. A served kind needs both; the adapter's own kinds are never
// declared; any other kind is kept, failed, whatever its location. A second
// sync changes nothing.
func TestSyncCostSourceEveryKindClassAndLocation(t *testing.T) {
	cases := []struct {
		name, kind, region, project string
		wantErr                     string // "" = no error
		wantStatus, wantLastError   string // "" = no row
	}{
		{"served, located", huawei.SourceKind, "r1", "p1", "", "pending", ""},
		{"served, no location", huawei.SourceKind, "", "", "cost source needs region and projectId", "", ""},
		{"served, region only", huawei.SourceKind, "r1", " ", "cost source needs region and projectId", "", ""},
		{"adapter's own, located", store.SourceKindOrg, "r1", "p1", "unsupported cost source kind", "", ""},
		{"adapter's own, no location", store.SourceKindNamespace, "", "", "unsupported cost source kind", "", ""},
		{"adapter's internal, located", store.SourceKindPlatform, "r1", "p1", "unsupported cost source kind", "", ""},
		{"other name, located", "acme-bill", "r1", "p1", "", "failed", "unknown source kind"},
		{"other name, no location", "acme-bill", "", "", "", "failed", "unknown source kind"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeRepo()
			s := &OrgSync{Repo: repo, Metrics: metrics.New()}
			c := store.Customer{ID: "cust-1"}
			for round := 1; round <= 2; round++ {
				err := s.syncCostSource(context.Background(), c, "acme", costSourceSpec{Kind: tc.kind, Region: tc.region, ProjectID: tc.project})
				switch {
				case tc.wantErr == "" && err != nil:
					t.Fatalf("round %d: error %v, want none", round, err)
				case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
					t.Fatalf("round %d: error %v, want %q", round, err, tc.wantErr)
				}
				rows := repo.sourcesOf(c.ID)
				if tc.wantStatus == "" {
					if len(rows) != 0 {
						t.Fatalf("round %d: rows %+v, want none", round, rows)
					}
					continue
				}
				if len(rows) != 1 {
					t.Fatalf("round %d: %d rows, want 1: %+v", round, len(rows), rows)
				}
				got := rows[0]
				lastErr := ""
				if got.LastError != nil {
					lastErr = *got.LastError
				}
				if got.Kind != tc.kind || got.Status != tc.wantStatus || lastErr != tc.wantLastError {
					t.Fatalf("round %d: row kind %q status %q error %q, want %q %q %q", round, got.Kind, got.Status, lastErr, tc.kind, tc.wantStatus, tc.wantLastError)
				}
			}
		})
	}
}
