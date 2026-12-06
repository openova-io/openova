package main

import (
	"log/slog"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
)

// newCustody serves the release of a child and its custody report from the
// parent's deployments held by h (SOV-430).
func newCustody(log *slog.Logger, h *handler.Handler) *lifecycle.Custody {
	return &lifecycle.Custody{Store: handler.Custody(h), Log: log}
}
