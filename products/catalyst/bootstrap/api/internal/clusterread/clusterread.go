// Package clusterread answers the reads of the cluster resources: the list of a
// kind, one resource with its tree, its metrics, its events and a Pod's log, and
// the search over all kinds. It reads the in-process cache and, where the cache
// does not hold the answer, the cluster's own API through the cache's clients.
// Nothing here changes a cluster.
package clusterread

import (
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterscope"
)

// API is what the reads need of the installation.
type API struct {
	clusterscope.Scope
	Log *slog.Logger
	// MimirURL is the metrics store. Empty: the current values only.
	MimirURL string
	// MimirHTTP replaces the client for it in a test.
	MimirHTTP *http.Client
}
