// Package catalogue holds the notices the service knows: one folder per notice
// with its values, its mark "credential" and its texts, inside the signed
// image (ADR-0044 N11).
package catalogue

import (
	"encoding/json"
	"errors"

	"github.com/openova-io/openova/core/services/notification/internal/channel"
	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// The two refusals of a request the catalogue makes. Their texts repeat no
// value.
var (
	ErrUnknownNotice = errors.New("unknown-notice")
	ErrInvalidValues = errors.New("invalid-values")
)

// Type is one notice of the catalogue.
type Type struct {
	Name            string
	Credential      bool
	Channels        []string // in the order they are tried
	DefaultLanguage string
	Languages       []string
}

// Catalogue is the read-only list of notices. It also renders.
type Catalogue interface {
	channel.Renderer
	Lookup(name string) (Type, error)
	Check(name string, values map[string]json.RawMessage) error
}

// Embedded is the catalogue of the image.
type Embedded struct{}

var _ Catalogue = (*Embedded)(nil)

// New returns the catalogue of the image.
func New() (*Embedded, error) { return &Embedded{}, nil }

// Lookup is not built.
func (*Embedded) Lookup(string) (Type, error) { return Type{}, notice.ErrNotBuilt }

// Check is not built.
func (*Embedded) Check(string, map[string]json.RawMessage) error { return notice.ErrNotBuilt }

// Render is not built.
func (*Embedded) Render(string, channel.Message) (channel.Rendered, error) {
	return channel.Rendered{}, notice.ErrNotBuilt
}
