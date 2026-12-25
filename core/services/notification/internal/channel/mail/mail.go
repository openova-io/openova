// Package mail is the channel adapter that hands a message to the mail server
// of this Sovereign over SMTP submission (ADR-0044 N6, N12).
package mail

import (
	"context"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/clock"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// Config is where and as whom the adapter submits.
type Config struct {
	Host         string
	Port         string
	From         string // no-reply@notify.<domain>
	BounceDomain string // the envelope sender is <notice id>@<BounceDomain>
	UserFile     string // mounted files, read at each connection
	PasswordFile string
}

// Channel is the adapter.
type Channel struct {
	cfg    Config
	render channel.Renderer
	clock  clock.Clock
}

var _ channel.Channel = (*Channel)(nil)

// New returns the adapter.
func New(cfg Config, render channel.Renderer, c clock.Clock) *Channel {
	return &Channel{cfg: cfg, render: render, clock: c}
}

// Name is "mail".
func (*Channel) Name() string { return "mail" }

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
