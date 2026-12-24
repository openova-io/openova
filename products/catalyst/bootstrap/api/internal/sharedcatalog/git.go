// Package sharedcatalog reads the cards every Organization sees from the places
// where they lie in Git, without the private cards that an Organization
// publishes for itself.
package sharedcatalog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/blueprintedit"
)

const (
	sovereignOrg = "catalog-sovereign" // cards curated on this Sovereign
	platform     = "openova"           // Org and repository of the platform's own tree
	branch       = "main"
	file         = "blueprint.yaml"
)

// Git is the one read this package needs.
type Git interface {
	GetFile(ctx context.Context, org, repo, branch, path string) (gitea.File, error)
}

// FromGit reads the card bpName where catalyst-catalog reads its shared cards,
// in its order: catalog-sovereign, the platform repository, the public Org. A
// nil document without an error means that every place answered "not there"; a
// place that cannot be read, or a file that holds no card, is an error.
func FromGit(ctx context.Context, git Git, publicOrg, bpName string) (map[string]interface{}, error) {
	if git == nil {
		return nil, errors.New("read the shared card " + bpName + ": Git is not configured")
	}
	bare := strings.TrimPrefix(bpName, "bp-")
	for _, at := range [][3]string{
		{sovereignOrg, "bp-" + bare, file},
		{sovereignOrg, bare, file},
		{platform, platform, "platform/" + bare + "/" + file},
		{platform, platform, "products/" + bare + "/" + file},
		{publicOrg, "bp-" + bare, file},
		{publicOrg, bare, file},
	} {
		where := strings.Join(at[:], "/")
		f, err := git.GetFile(ctx, at[0], at[1], branch, at[2])
		if gitea.IsNotFound(err) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("get %s: %w", where, err)
		}
		raw, err := f.Decoded()
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", where, err)
		}
		doc, err := blueprintedit.AsServed(raw)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", where, err)
		} else if len(doc) == 0 {
			return nil, fmt.Errorf("%s holds no Blueprint", where)
		}
		return doc, nil
	}
	return nil, nil
}
