package releasebuild

import (
	"context"
	"fmt"

	"github.com/openova-io/openova/core/controllers/pkg/fluxsource"
	"github.com/openova-io/openova/core/controllers/pkg/imageorigin"
)

// resolver asks the origin registry of a reference for the digest of its
// manifest (imageorigin.Asker), with the login of the Docker client
// configuration for that host when there is one. A reference with a digest
// must be found by that digest. It asks no pull-through project.
type resolver struct{ *imageorigin.Asker }

func newResolver() *resolver {
	return &resolver{imageorigin.New(imageorigin.Transport{Parent: fluxsource.ParentRegistry}, imageorigin.DockerLogins())}
}

func (rs *resolver) Resolve(ctx context.Context, r ref) (string, error) {
	want := r.Tag
	if r.Digest != "" {
		want = r.Digest
	}
	d, err := rs.Digest(ctx, r.Host, r.Repo, want)
	if err != nil {
		return "", fmt.Errorf("%s: %w", r, err)
	}
	return d, nil
}
