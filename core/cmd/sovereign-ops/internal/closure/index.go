package closure

import "context"

// Platforms returns "<os>/<architecture>" of each manifest that the index
// repo@digest of host lists, none when the manifest is no index: an image of
// one platform does not say which one in its manifest. It reads the bytes by
// their digest and refuses others. The content of host is public: a login it
// refuses is left out. release-build reads the images of the DaemonSets with
// it, at their origin.
func Platforms(ctx context.Context, host, repo, digest, login string) ([]string, error) {
	r, err := newRegistry(host, "https", "", login)
	if err != nil {
		return nil, err
	}
	r.open = true
	return r.platforms(ctx, repo, digest)
}

func (r *registry) platforms(ctx context.Context, repo, digest string) ([]string, error) {
	b, _, _, err := r.manifest(ctx, repo, digest)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range childrenOf(b) {
		if c.Platform != nil {
			out = append(out, c.Platform.OS+"/"+c.Platform.Architecture)
		}
	}
	return out, nil
}
