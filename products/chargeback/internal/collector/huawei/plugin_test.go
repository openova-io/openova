package huawei

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/sourcekind"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

func TestPluginDeclaresTheCloudProjectKind(t *testing.T) {
	p := &Plugin{}
	if p.Kind() != "huawei-project" || p.Layer() != collector.LayerCloud || !p.NeedsCredential() {
		t.Fatalf("Kind %q Layer %q NeedsCredential %v; want huawei-project, cloud, true", p.Kind(), p.Layer(), p.NeedsCredential())
	}
	// Run without a scheduled collector returns at once (a program that only
	// verifies, purges or recommends registers the plug-in that way).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Run(ctx)
}

// Verify reads the region and project of the source and the key pair of the
// credential, and hands back every failure as a *sourcekind.VerifyError: the
// gateway's code and classification when the gateway answered, the message
// alone when it did not.
func TestPluginVerifyClassifiesTheAnswer(t *testing.T) {
	cases := []struct {
		name         string
		status       int // 0 = the server is gone before the call
		body         string
		wantCode     string
		wantMessage  string
		unauthorized bool
		notPublished bool
	}{
		{"ok", 200, `{"count":1,"servers":[]}`, "", "", false, false},
		{"not published", 404, `{"error_code":"APIGW.0101","error_msg":"The API does not exist or has not been published in the environment"}`, "APIGW.0101", "The API does not exist or has not been published in the environment", false, true},
		{"bad key", 401, `{"error_code":"APIGW.0301","error_msg":"Incorrect IAM authentication information"}`, "APIGW.0301", "Incorrect IAM authentication information", true, false},
		{"no gateway", 0, "", "", "connection refused", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var path, auth string
			client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				path, auth = r.URL.Path, r.Header.Get("Authorization")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			if tc.status == 0 {
				client.Template = "http://127.0.0.1:1/%s/%s"
			}
			p := &Plugin{Collector: &Collector{Client: client}}
			src := collector.Source{ID: "s1", CustomerID: "c1", Kind: SourceKind, Region: "me-east-215", ProjectID: "pid-7"}
			err := p.Verify(context.Background(), src, map[string]string{"accessKey": "AK-9", "secretKey": "S3CR3T-KEY"})
			if tc.status != 0 {
				if !strings.HasPrefix(path, "/ecs/me-east-215/v1/pid-7/") || !strings.Contains(auth, "Access=AK-9,") {
					t.Fatalf("request path %q auth %q; want the source's region and project and the credential's access key", path, auth)
				}
			}
			if tc.status == 200 {
				if err != nil {
					t.Fatalf("Verify = %v, want nil", err)
				}
				return
			}
			var ve *sourcekind.VerifyError
			if !errors.As(err, &ve) {
				t.Fatalf("Verify = %T %v; want a *sourcekind.VerifyError", err, err)
			}
			if ve.Code != tc.wantCode || !strings.Contains(ve.Message, tc.wantMessage) || ve.Unauthorized != tc.unauthorized || ve.NotPublished != tc.notPublished {
				t.Fatalf("Verify = %+v; want code %q message containing %q unauthorized %v notPublished %v", ve, tc.wantCode, tc.wantMessage, tc.unauthorized, tc.notPublished)
			}
			if strings.Contains(ve.Error(), "S3CR3T-KEY") {
				t.Fatalf("the error %q carries the secret key", ve.Error())
			}
		})
	}
	var ve *sourcekind.VerifyError
	err := (&Plugin{}).Verify(context.Background(), collector.Source{}, nil)
	if !errors.As(err, &ve) || ve.Message != "no collector configured" || ve.Code != "" {
		t.Fatalf("Verify without a collector = %v; want the VerifyError \"no collector configured\"", err)
	}
}

func TestPluginClassOf(t *testing.T) {
	cases := map[string]string{
		"k8s.vcpu":           "platform.compute",
		"k8s.vcpu_limit":     "platform.compute",
		"k8s.mem_gb":         "platform.memory",
		"k8s.mem_gb_limit":   "platform.memory",
		"k8s.pvc_gb":         "platform.storage",
		"eip.bandwidth_mbps": "network.bandwidth",
		"eip":                "network.address",
		"elb":                "network.load_balancer",
		"ecs.s6.large.2":     "compute.instance",
		"evs.SSD":            "storage.block",
		"obs.standard":       "storage.object",
		"nat.small":          "network.nat_gateway",
		"plan.m":             "platform.plan",
		"llm.tokens_in":      "ai.tokens",
		"ecs":                "other", // a family name without its dot
		"eip.traffic_gb":     "other",
		"k8s.gpu":            "other",
		"":                   "other",
	}
	p := &Plugin{}
	for sku, want := range cases {
		if got := p.ClassOf(sku); got != want {
			t.Errorf("ClassOf(%q) = %q, want %q", sku, got, want)
		}
	}
}

// TestEmittedSKUsHaveAMeterClass: every SKU the collector can write — each
// listed kind under each attribute shape its SKUsFor branches on, and the
// metric SKUs — maps to a meter class other than "other", unless the SKU is
// on the allow-list below of families the class table does not name yet.
// Every entry of the allow-list must still be emitted, so the list cannot
// hide a family it no longer needs.
func TestEmittedSKUsHaveAMeterClass(t *testing.T) {
	allowOther := map[string]bool{ // SKU family (name up to the first dot) -> allowed "other"
		KindRDS: true, KindDDS: true, KindGaussDB: true, KindCBR: true, KindCCE: true,
		KindIMS: true, KindVPC: true, KindDNS: true, KindWAF: true, KindAS: true, KindVPCEP: true,
		SKUEIPTraffic: true, SKUEIPTrafficObserved: true,
	}
	shapes := []map[string]any{
		{},
		{"flavor": "s6.large.2", "size_gb": 40.0, "volume_type": "SSD", "bandwidth_mbps": 5.0, "spec": "small", "engine": "postgresql", "mode": "Ha"},
		{"size_gb": 10.0, "volume_type": "SATA", "bandwidth_mbps": 5.0, "flavor": "rds.pg.c6.large.2", "mode": "single"},
		{attrChargeMode: ChargeModeTraffic, "bandwidth_mbps": 5.0},
		{attrShareType: ShareTypeWhole, "bandwidth_mbps": 5.0},
	}
	emitted := map[string]bool{SKUCPUUtil: true, SKUEIPTraffic: true, SKUEIPTrafficObserved: true}
	for _, kind := range SupportedKinds() {
		n := 0
		for _, attrs := range shapes {
			for _, s := range SKUsFor(kind, attrs, "") {
				emitted[s.Name] = true
				n++
			}
		}
		if n == 0 {
			t.Errorf("kind %q emitted no SKU under any shape; the test does not cover it", kind)
		}
	}
	used := map[string]bool{}
	for sku := range emitted {
		class := ClassOf(sku)
		if class == "" {
			t.Errorf("ClassOf(%q) is empty", sku)
		}
		if class != store.MeterClassOther {
			continue
		}
		family, _, _ := strings.Cut(sku, ".")
		switch {
		case allowOther[sku]:
			used[sku] = true
		case allowOther[family]:
			used[family] = true
		default:
			t.Errorf("the collector emits %q and it maps to %q: give its family a class or put it on the allow-list", sku, class)
		}
	}
	for entry := range allowOther {
		if !used[entry] {
			t.Errorf("allow-list entry %q is no longer an emitted SKU that maps to other: remove it", entry)
		}
	}
}

func TestWithMeterClassSetsEveryRecord(t *testing.T) {
	recs := []store.UsageRecord{{SKU: "ecs.s6.large.2"}, {SKU: "evs.ssd.gb", MeterClass: "stale"}, {SKU: "vpc"}}
	got := WithMeterClass(recs)
	want := []string{store.MeterClassComputeInstance, store.MeterClassStorageBlock, store.MeterClassOther}
	for i, r := range got {
		if r.MeterClass != want[i] {
			t.Errorf("record %d (%s) has meter class %q, want %q", i, r.SKU, r.MeterClass, want[i])
		}
	}
}

func TestPluginPurgeSource(t *testing.T) {
	p := &Plugin{}
	src := collector.Source{ID: "s1", Kind: SourceKind}
	if err := p.PurgeSource(context.Background(), src); !errors.Is(err, sourcekind.ErrNoPurge) {
		t.Fatalf("PurgeSource without a request = %v, want ErrNoPurge", err)
	}
	attached := func(server string) json.RawMessage { return json.RawMessage(`{"attached_to":"` + server + `"}`) }
	inventory := []store.InventoryItem{
		{ResourceID: "s-in", Kind: KindECS, Name: "catalyst-9a1f230f-w1"},
		{ResourceID: "bastion", Kind: KindECS, Name: "bastion-openova"},
		{ResourceID: "v-in", Kind: KindEVS, Name: "pvc-1", Attrs: attached("s-in")},
		{ResourceID: "v-out", Kind: KindEVS, Name: "pvc-2", Attrs: attached("bastion")},
		{ResourceID: "other", Kind: KindECS, Name: "someone-else"},
	}
	none := &sourcekind.Purge{ScopeToken: "  ", Inventory: inventory}
	if err := p.PurgeSource(sourcekind.WithPurge(context.Background(), none), src); !errors.Is(err, sourcekind.ErrNoScope) {
		t.Fatalf("PurgeSource without a scope token = %v, want ErrNoScope", err)
	}
	if none.Excluded != nil {
		t.Fatalf("Excluded = %v for a source without a scope token; want nothing", none.Excluded)
	}
	req := &sourcekind.Purge{ScopeToken: "9a1f230f", Inventory: inventory}
	if err := p.PurgeSource(sourcekind.WithPurge(context.Background(), req), src); err != nil {
		t.Fatal(err)
	}
	if want := []string{"bastion", "v-out", "other"}; !reflect.DeepEqual(req.Excluded, want) {
		t.Fatalf("Excluded = %v, want %v (the resources the scope leaves out, in inventory order)", req.Excluded, want)
	}
	all := &sourcekind.Purge{ScopeToken: "9a1f230f", Inventory: inventory[:1]}
	if err := p.PurgeSource(sourcekind.WithPurge(context.Background(), all), src); err != nil || all.Excluded == nil || len(all.Excluded) != 0 {
		t.Fatalf("Excluded = %#v %v; want an empty, non-nil list when every resource is in scope", all.Excluded, err)
	}
}

func TestPluginRecommendNeedsItsInput(t *testing.T) {
	p := &Plugin{}
	if b, err := p.Recommend(context.Background(), collector.Source{}); !errors.Is(err, sourcekind.ErrNoInput) || b != nil {
		t.Fatalf("Recommend without input = %v %v; want nil, ErrNoInput", b, err)
	}
}
