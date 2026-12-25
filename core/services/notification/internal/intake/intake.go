// Package intake is the HTTP side: POST /v1/notices and GET /v1/notices/{id}
// (ADR-0044 N4, N5 and the HTTP contract).
package intake

import (
	"net/http"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/catalogue"
	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/credential"
	"github.com/openova-io/openova/core/services/notification/internal/quota"
	"github.com/openova-io/openova/core/services/notification/internal/store"
)

// MaxWait is the longest Prefer: wait the service honours.
const MaxWait = 10 * time.Second

// Problem is the body of every error answer. It never repeats a value or a
// recipient.
type Problem struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// Deps are the ports intake needs.
type Deps struct {
	Callers   caller.Authenticator
	Quota     quota.Limiter
	Catalogue catalogue.Catalogue
	Channels  []channel.Channel
	Vault     credential.Vault
	Store     store.Store
	Signals   store.Signals
	Clock     clock.Clock
}

// Routes registers the two routes on mux. It is not built and registers
// nothing.
func Routes(_ *http.ServeMux, _ Deps) {}
