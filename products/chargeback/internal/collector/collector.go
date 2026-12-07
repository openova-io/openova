// Package collector is the contract every cost-source kind implements and
// the registry the main program fills. Nothing outside a collector's own
// folder (internal/collector/<name>/) and cmd/chargeback imports a collector
// implementation: the rest of the engine reaches a kind through Get, and a
// kind's optional abilities (Purger, Recommender, FileImporter) through a
// type assertion on what Get returns.
package collector

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"sort"
	"sync"
)

// Source is the part of a cost source a collector may read.
type Source struct {
	ID, CustomerID, Kind, Region, ProjectID string
}

// Collector is one source kind.
type Collector interface {
	// Kind is the source kind this collector serves. Pattern ^[a-z][a-z0-9-]{1,30}$.
	Kind() string
	// Layer is "cloud" or "platform".
	Layer() string
	// NeedsCredential reports whether a source of this kind is verified with a credential.
	NeedsCredential() bool
	// Verify checks that the credential can read the source. cred has the keys "accessKey" and "secretKey",
	// the two the engine stores today. It is called only when NeedsCredential is true.
	Verify(ctx context.Context, src Source, cred map[string]string) error
	// Run does the collector's scheduled work until ctx is done. It returns at once for a kind with no scheduled work.
	Run(ctx context.Context)
	// ClassOf returns the neutral meter class of a native sku. It never returns "".
	ClassOf(sku string) string
}

// FileImporter is implemented by a collector that imports a bill file.
type FileImporter interface {
	ImportFile(ctx context.Context, src Source, name string, r io.Reader) (ImportResult, error)
}

// ImportResult is what one imported bill file did.
type ImportResult struct {
	Rows, Written, Skipped int
	SkippedReasons         map[string]int // reason -> rows
}

// Purger is implemented by a collector whose sources can drop the usage of
// resources the source's own scope leaves out (POST /sources/{id}/purge-excluded).
type Purger interface {
	PurgeSource(ctx context.Context, src Source) error
}

// Recommender is implemented by a collector that holds savings rules of its
// own kind; the recommendations come back encoded as bytes.
type Recommender interface {
	Recommend(ctx context.Context, src Source) ([]byte, error)
}

// Layers a collector may declare.
const (
	LayerCloud    = "cloud"
	LayerPlatform = "platform"
)

var (
	kindPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	mu          sync.RWMutex
	registry    = map[string]Collector{}
)

// Register adds a collector. It panics on a duplicate kind, on a kind off
// the pattern and on a layer that is neither cloud nor platform. Called from
// main only.
func Register(c Collector) {
	if c == nil {
		panic("collector: Register(nil)")
	}
	kind := c.Kind()
	if !kindPattern.MatchString(kind) {
		panic(fmt.Sprintf("collector: kind %q does not match %s", kind, kindPattern))
	}
	if l := c.Layer(); l != LayerCloud && l != LayerPlatform {
		panic(fmt.Sprintf("collector: kind %q has layer %q; want cloud or platform", kind, l))
	}
	mu.Lock()
	defer mu.Unlock()
	if _, dup := registry[kind]; dup {
		panic(fmt.Sprintf("collector: kind %q registered twice", kind))
	}
	registry[kind] = c
}

// Get returns the collector of a kind.
func Get(kind string) (Collector, bool) {
	mu.RLock()
	defer mu.RUnlock()
	c, ok := registry[kind]
	return c, ok
}

// Kinds lists every registered kind, sorted.
func Kinds() []string { return kinds(func(Collector) bool { return true }) }

// CloudKinds lists the registered kinds whose Layer is cloud, sorted.
func CloudKinds() []string {
	return kinds(func(c Collector) bool { return c.Layer() == LayerCloud })
}

func kinds(keep func(Collector) bool) []string {
	mu.RLock()
	defer mu.RUnlock()
	out := []string{}
	for k, c := range registry {
		if keep(c) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
