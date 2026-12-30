package capability

import (
	"context"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

// CloudServices is the Availability read from the cloud profile of the Sovereign: a cloud-native
// implementation of a capability is available when spec.services.<plural of the capability's composite
// kind, in lowercase> of the effective profile says available true (spec.services.objectbuckets for
// object-storage, whose composite kind is ObjectBucket).
type CloudServices struct {
	idx     Index
	profile *cloudprofile.Profile
	err     error
}

// FromCloudProfile reads the effective cloud profile of this Sovereign once, through
// cloudprofile.ForSovereign (the pack CLOUD_PROVIDER names below dir, merged with the installation
// document read gives when CLOUD_INSTALLATION is set). A profile that cannot be read makes every
// cloud-native implementation unavailable, with the read's error as the reason.
func FromCloudProfile(ctx context.Context, idx Index, dir string, read cloudprofile.InstallationReader) CloudServices {
	p, err := cloudprofile.ForSovereign(ctx, dir, read)
	return CloudServices{idx: idx, profile: p, err: err}
}

// Available answers whether the cloud of this Sovereign offers the service a cloud-native implementation
// of the capability uses, and why not when it does not.
func (c CloudServices) Available(capability string) (bool, string) {
	if c.err != nil {
		return false, "cloud profile: " + c.err.Error()
	}
	if c.profile == nil || c.idx == nil {
		return false, "cloud profile not available"
	}
	kind := c.idx.CompositeKind(capability)
	if kind == "" {
		return false, "the capability " + capability + " has no composite kind"
	}
	key := strings.ToLower(kind) + "s"
	s, ok := c.profile.Spec.Service(kind)
	switch {
	case !ok:
		return false, "the cloud profile " + c.profile.Metadata.Name + " has no spec.services." + key
	case !s.Available:
		if s.Reason == "" {
			return false, "the cloud profile " + c.profile.Metadata.Name + " says spec.services." + key + " is not available"
		}
		return false, s.Reason
	}
	return true, ""
}
