// Package parent is the channel adapter that passes the same request on to the
// notification service of the parent Sovereign (ADR-0044 N2, N5, N7).
package parent

import (
	"context"
	"net/http"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// Config names the parent and the projected token shown to it.
type Config struct {
	BaseURL   string // https only
	TokenFile string // projected service-account token, read at each call
}

// Channel is the adapter.
type Channel struct {
	cfg    Config
	client *http.Client
	clock  clock.Clock
}

var _ channel.Channel = (*Channel)(nil)

// New returns the adapter.
func New(cfg Config, client *http.Client, c clock.Clock) *Channel {
	return &Channel{cfg: cfg, client: client, clock: c}
}

// Name is "parent".
func (*Channel) Name() string { return "parent" }

// Carries is not built.
func (*Channel) Carries(notice.Recipient) bool { return false }

// Render is not built.
func (*Channel) Render(context.Context, channel.Message) (channel.Rendered, error) {
	return channel.Rendered{}, notice.ErrNotBuilt
}

// Send is not built.
func (*Channel) Send(context.Context, channel.Message, channel.Rendered) (channel.Result, error) {
	return channel.Result{}, notice.ErrNotBuilt
}
