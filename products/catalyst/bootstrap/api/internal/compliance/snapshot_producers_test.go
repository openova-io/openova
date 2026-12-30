package compliance_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

// The producers of a snapshot are route R18's, every field of each producer
// of each region, through route R20 and the real producers of the rig of
// regions_test.go (CMP-131): c1 reports and is ready; c2 is ready on no
// workload with old reports, or not held at all.
func TestSnapshotHoldsTheProducersAsRouteR18(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, c := range []cell{
		{held: true, modelListed: true, model: true, workloadListed: true, workload: "not-ready", reports: "old"},
		{held: false, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "fresh"},
	} {
		g := newRig(t, c, now)
		git := fake.New()
		t.Cleanup(git.Close)
		target := compliance.Target{Cluster: "c1", Model: g.model, Stream: g.stream, Clusters: func() []string { return []string{"c1", "c2"} }}
		rt := chi.NewRouter()
		compliance.Register(rt, compliance.Deps{Target: func(*http.Request) (compliance.Target, bool) { return target, true },
			Snapshots: &compliance.Snapshots{Git: git, FQDN: "s.example.test", Now: func() time.Time { return now },
				Sovereign: func() (compliance.Target, bool) { return target, true }}})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sovereigns/s1/compliance/snapshot", nil)
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: "s@example.org", Tier: "admin"})))
		var doc struct{ Producers []map[string]any }
		b, _, err := git.Read(context.Background(), gitwrite.FleetEvidence("s.example.test"), compliance.FleetRepo, compliance.SnapshotPath("s.example.test", now))
		if err == nil {
			err = json.Unmarshal(b, &doc)
		}
		_, r18 := g.get(t, "/clusters")
		want, fields := []map[string]any{}, map[string]map[string]bool{}
		for _, it := range r18["items"].([]any) {
			for _, p := range it.(map[string]any)["producers"].([]any) {
				row := p.(map[string]any)
				row["cluster"] = it.(map[string]any)["cluster"]
				want = append(want, row)
				for k, v := range row {
					if fields[k] == nil {
						fields[k] = map[string]bool{}
					}
					b, _ := json.Marshal(v)
					fields[k][string(b)] = true
				}
			}
		}
		if rec.Code != http.StatusAccepted || err != nil || len(want) != 10 || !reflect.DeepEqual(doc.Producers, want) {
			t.Errorf("%s: HTTP %d (%v); the snapshot holds the producers\n%v\nroute R18 answers\n%v", c, rec.Code, err, doc.Producers, want)
		}
		// Each field takes more than one value across the two regions: a field the snapshot dropped or fixed would differ.
		for _, k := range []string{"cluster", "producer", "state", "ready", "version", "lastReport", "reason"} {
			if len(fields[k]) < 2 {
				t.Errorf("%s: route R18 answers one value of %s, %v: the comparison cannot fail on it", c, k, fields[k])
			}
		}
	}
}
