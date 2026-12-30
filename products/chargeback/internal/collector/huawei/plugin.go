package huawei

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/sourcekind"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// SourceKind is the cost-source kind this collector serves: one cloud
// project, read with an access key pair.
const SourceKind = "huawei-project"

// Plugin is this kind behind the collector contract. The main program
// registers one; the rest of the engine reaches it through collector.Get.
// Collector is the scheduled collector; nil means no scheduled work (Run
// returns at once), which is what a program that only verifies, purges or
// recommends needs.
type Plugin struct {
	Collector *Collector
}

var (
	_ collector.Collector   = (*Plugin)(nil)
	_ collector.Purger      = (*Plugin)(nil)
	_ collector.Recommender = (*Plugin)(nil)
)

// Kind implements collector.Collector.
func (p *Plugin) Kind() string { return SourceKind }

// Layer implements collector.Collector.
func (p *Plugin) Layer() string { return collector.LayerCloud }

// NeedsCredential implements collector.Collector: a project is read with an
// access key pair.
func (p *Plugin) NeedsCredential() bool { return true }

// Verify implements collector.Collector: one signed list call with the key
// pair in cred ("accessKey", "secretKey"). A gateway rejection comes back as
// a *sourcekind.VerifyError carrying the gateway's code and classification;
// any other failure as one carrying only the message.
func (p *Plugin) Verify(ctx context.Context, src collector.Source, cred map[string]string) error {
	if p.Collector == nil {
		return &sourcekind.VerifyError{Message: "no collector configured"}
	}
	err := p.Collector.VerifyProject(ctx, src.Region, src.ProjectID, cred["accessKey"], cred["secretKey"])
	if err == nil {
		return nil
	}
	var ge *GatewayError
	if errors.As(err, &ge) {
		return &sourcekind.VerifyError{Code: ge.Code, Message: ge.Message, Unauthorized: ge.Unauthorized(), NotPublished: ge.NotPublished()}
	}
	return &sourcekind.VerifyError{Message: err.Error()}
}

// Run implements collector.Collector: the hourly collection, the audit-trail
// poll and the metric sampling, until ctx is done.
func (p *Plugin) Run(ctx context.Context) {
	if p.Collector == nil {
		return
	}
	p.Collector.Run(ctx)
}

// ClassOf implements collector.Collector through the package's ClassOf.
func (p *Plugin) ClassOf(sku string) string { return ClassOf(sku) }

// ClassOf is the neutral meter class of a SKU, by the engine's class table:
// the platform's own SKUs by store.PlatformMeterClass, then a family prefix
// such as "ecs." or an exact name such as "eip"; a SKU the table does not
// name is "other". The collector writes it on every usage line.
func ClassOf(sku string) string {
	if class := store.PlatformMeterClass(sku); class != "" {
		return class
	}
	switch sku {
	case SKUEIPBandwidth:
		return "network.bandwidth"
	case KindEIP:
		return "network.address"
	case KindELB:
		return "network.load_balancer"
	}
	prefixes := []struct{ prefix, class string }{
		{"ecs.", store.MeterClassComputeInstance},
		{"evs.", store.MeterClassStorageBlock},
		{"obs.", "storage.object"},
		{"nat.", "network.nat_gateway"},
	}
	for _, c := range prefixes {
		if strings.HasPrefix(sku, c.prefix) {
			return c.class
		}
	}
	return store.MeterClassOther
}

// WithMeterClass gives every record the class ClassOf names for its SKU and
// returns recs: the collector writes no usage line without its class.
func WithMeterClass(recs []store.UsageRecord) []store.UsageRecord {
	for i := range recs {
		recs[i].MeterClass = ClassOf(recs[i].SKU)
	}
	return recs
}

// PurgeSource implements collector.Purger. The request travels in ctx
// (sourcekind.WithPurge): the source's scope token and its inventory. It
// fills Excluded with the ids of the inventory resources the scope leaves
// out, in inventory order, or answers sourcekind.ErrNoScope when the source
// has no scope token. Deleting their usage is the caller's (it is the same
// for every kind).
func (p *Plugin) PurgeSource(ctx context.Context, _ collector.Source) error {
	req, err := sourcekind.PurgeFrom(ctx)
	if err != nil {
		return err
	}
	matcher := ScopeMatcher{Token: req.ScopeToken}
	if !matcher.Enabled() {
		return sourcekind.ErrNoScope
	}
	resources := make([]Resource, 0, len(req.Inventory))
	for _, it := range req.Inventory {
		attrs := map[string]any{}
		if len(it.Attrs) > 0 {
			_ = json.Unmarshal(it.Attrs, &attrs)
		}
		resources = append(resources, Resource{ID: it.ResourceID, Kind: it.Kind, Name: it.Name, Attrs: attrs})
	}
	_, excluded := matcher.Partition(resources)
	req.Excluded = make([]string, 0, len(excluded))
	for _, x := range excluded {
		req.Excluded = append(req.Excluded, x.ID)
	}
	return nil
}

// Recommend implements collector.Recommender. The rules' input travels in
// ctx (sourcekind.WithInput); the answer is this kind's rows, encoded with
// sourcekind.EncodeRecommendations.
func (p *Plugin) Recommend(ctx context.Context, _ collector.Source) ([]byte, error) {
	in, err := sourcekind.InputFrom(ctx)
	if err != nil {
		return nil, err
	}
	return sourcekind.EncodeRecommendations(cloudRules(in))
}
