package recommend

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/collector/huawei"
	"github.com/openova-io/openova/products/chargeback/internal/sourcekind"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The cloud rules live with the cloud kind's collector and Evaluate reaches
// them through the registry, so this package's tests register that kind the
// way the main program does. The test binary is the only importer of the
// collector here; the package itself never imports it.
func init() { collector.Register(&huawei.Plugin{}) }

// The rule thresholds and helpers the tests here exercise are the cloud
// kind's own.
const (
	LowCPUPct       = huawei.LowCPUPct
	MinCPUSamples   = huawei.MinCPUSamples
	MinTrafficHours = huawei.MinTrafficHours
	MbpsPerGBHour   = huawei.MbpsPerGBHour
)

var (
	StepDown         = huawei.StepDown
	suggestBandwidth = huawei.SuggestBandwidth
	bandwidthLadder  = huawei.BandwidthLadder
)

// TestRuleTypesAgree holds the rule types this package lists for the API's
// readers equal to the ones the cloud kind's rules emit.
func TestRuleTypesAgree(t *testing.T) {
	for _, tc := range []struct{ here, there string }{
		{TypeStoppedInstanceBilled, huawei.TypeStoppedInstanceBilled},
		{TypeUnattachedVolume, huawei.TypeUnattachedVolume},
		{TypeUnboundEIP, huawei.TypeUnboundEIP},
		{TypeOversizedBandwidth, huawei.TypeOversizedBandwidth},
		{TypeLowCPU, huawei.TypeLowCPU},
	} {
		if tc.here != tc.there {
			t.Errorf("rule type %q here, %q in the cloud kind's rules", tc.here, tc.there)
		}
	}
}

// testKind is a registered kind whose rules answer one row per source of
// its own kind in the input (so every other test here, whose sources are
// all of the cloud kind, sees nothing from it), or fail the way mode says.
type testKind struct {
	kind string
	mode string // "rows", "error" or "garbage"
}

func (k *testKind) Kind() string                                                      { return k.kind }
func (k *testKind) Layer() string                                                     { return collector.LayerPlatform }
func (k *testKind) NeedsCredential() bool                                             { return false }
func (k *testKind) Verify(context.Context, collector.Source, map[string]string) error { return nil }
func (k *testKind) Run(context.Context)                                               {}
func (k *testKind) ClassOf(string) string                                             { return "other" }

func (k *testKind) Recommend(ctx context.Context, _ collector.Source) ([]byte, error) {
	in, err := sourcekind.InputFrom(ctx)
	if err != nil {
		return nil, err
	}
	var rows []Recommendation
	for _, s := range in.Sources {
		if s.Kind != k.kind {
			continue
		}
		switch k.mode {
		case "error":
			return nil, errors.New("the kind's rules failed")
		case "garbage":
			return []byte("not an encoding"), nil
		}
		rows = append(rows, Recommendation{
			ID: "test-rule:" + s.SourceID, Type: "test-rule", Severity: SeverityLow,
			CustomerID: s.CustomerID, Title: "from " + k.kind, MonthlySaving: "1.500000", Currency: "OMR",
			Evidence: map[string]any{"hours": 3, "share": 0.25},
		})
	}
	return sourcekind.EncodeRecommendations(rows)
}

var registerTestKinds sync.Once

// TestEvaluateReachesEveryKindThroughTheRegistry: a kind's rows reach
// Evaluate only through the registry (this package names no kind), decoded
// with their evidence types intact; a kind whose rules fail or answer bytes
// that do not decode is left out while every other kind and the generic
// rules still answer.
func TestEvaluateReachesEveryKindThroughTheRegistry(t *testing.T) {
	registerTestKinds.Do(func() {
		collector.Register(&testKind{kind: "zz-rows", mode: "rows"})
		collector.Register(&testKind{kind: "zz-error", mode: "error"})
		collector.Register(&testKind{kind: "zz-garbage", mode: "garbage"})
	})
	src := func(id, kind string) store.SourceHealth {
		return store.SourceHealth{SourceID: id, Kind: kind, CustomerID: "c-z", CustomerName: "Zulu", Status: "pending", CustomerStatus: "active"}
	}
	in := Input{Now: now, Sources: []store.SourceHealth{
		src("s-rows-1", "zz-rows"), src("s-err", "zz-error"), src("s-garbage", "zz-garbage"), src("s-rows-2", "zz-rows"),
	}, Books: []store.CustomerBook{{CustomerID: "c-z", CustomerName: "Zulu", Status: "active", HasBook: false}}}
	rows := Evaluate(in)
	var got []string
	for _, r := range rows {
		got = append(got, r.ID)
	}
	want := []string{"test-rule:s-rows-1", "test-rule:s-rows-2", "no-price-book:c-z"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Evaluate ids = %v, want %v", got, want)
	}
	if r := rows[0]; r.Title != "from zz-rows" || r.MonthlySaving != "1.500000" || fmt.Sprintf("%T %T", r.Evidence["hours"], r.Evidence["share"]) != "int float64" {
		t.Fatalf("row read back as %+v (evidence types %T %T)", r, r.Evidence["hours"], r.Evidence["share"])
	}
}
