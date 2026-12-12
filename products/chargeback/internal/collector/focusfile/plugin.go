// Package focusfile is the cost-source kind "file": a bill file in the
// FinOps Open Cost and Usage Specification (FOCUS) format, versions 1.0 to
// 1.4, imported by hand through POST /api/v1/sources/{id}/usage/import. A
// source of this kind is never verified with a credential and has no
// scheduled work; its usage reaches the ledger only through an import.
package focusfile

import (
	"context"
	"sync"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// SkuPrefix starts every SKU this kind writes, so that a bill file's own SKU
// ids never meet the SKUs of another kind in the ledger or a price book.
const SkuPrefix = "focus."

// Writer is the part of the store an import writes to: store.ImportUsage,
// which holds the source for the import's transaction.
type Writer interface {
	ImportUsage(ctx context.Context, sourceID string, recs []store.UsageRecord) (int, error)
}

// Plugin is the kind "file" behind the collector contract. The main program
// registers one with the engine's store; the rest of the engine reaches it
// through collector.Get. Store is where an import writes its ledger rows.
//
// The meter class of a FOCUS SKU is not in its id: it comes from the
// ServiceCategory and ServiceSubcategory columns of the rows that carry it.
// An import therefore records the class of every SKU it writes, and ClassOf
// answers from that record; a SKU no import of this process has seen is
// "other".
type Plugin struct {
	Store Writer

	classes sync.Map // ledger sku -> meter class
}

var (
	_ collector.Collector    = (*Plugin)(nil)
	_ collector.FileImporter = (*Plugin)(nil)
)

// Kind implements collector.Collector.
func (p *Plugin) Kind() string { return store.SourceKindFile }

// Layer implements collector.Collector: a bill file is a cloud's bill.
func (p *Plugin) Layer() string { return collector.LayerCloud }

// NeedsCredential implements collector.Collector: a file is uploaded, not
// read with a credential.
func (p *Plugin) NeedsCredential() bool { return false }

// Verify implements collector.Collector. A file source reads no credential
// (NeedsCredential is false), so whatever it is handed, Verify accepts.
func (p *Plugin) Verify(context.Context, collector.Source, map[string]string) error { return nil }

// Run implements collector.Collector: the kind has no scheduled work, so it
// returns at once.
func (p *Plugin) Run(context.Context) {}

// ClassOf implements collector.Collector: the meter class an import of this
// process recorded for the ledger SKU sku ("focus.<SkuId>"), or "other".
func (p *Plugin) ClassOf(sku string) string {
	if v, ok := p.classes.Load(sku); ok {
		return v.(string)
	}
	return ClassOther
}

// Meter classes this kind maps to; the closed list lives with the engine's
// class table, and the classes the engine's rules read are its constants.
const (
	ClassComputeInstance  = store.MeterClassComputeInstance
	ClassStorageBlock     = store.MeterClassStorageBlock
	ClassStorageObject    = "storage.object"
	ClassDatabaseInstance = "database.instance"
	ClassNetworkBandwidth = "network.bandwidth"
	ClassOther            = store.MeterClassOther
)

// Class maps a row's ServiceCategory and ServiceSubcategory to a meter
// class. The subcategory decides when it names one of the classes below;
// otherwise the category does; everything else is "other". It never
// returns "".
func Class(category, subcategory string) string {
	switch subcategory {
	case "Virtual Machines":
		return ClassComputeInstance
	case "Block Storage":
		return ClassStorageBlock
	case "Object Storage":
		return ClassStorageObject
	}
	switch category {
	case "Compute":
		return ClassComputeInstance
	case "Storage":
		return ClassStorageBlock
	case "Databases":
		return ClassDatabaseInstance
	case "Networking":
		return ClassNetworkBandwidth
	}
	return ClassOther
}
