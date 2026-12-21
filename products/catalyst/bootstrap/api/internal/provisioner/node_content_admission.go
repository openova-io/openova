package provisioner

import (
	"errors"
	"fmt"
)

// ErrNodeContentUnpinned — the parent holds no pinned node content while a
// region asks for a control plane on a pack whose profile declares
// spec.bootstrap.controlPlaneNeedsNodeContent: that control plane boots only
// from the machine image of the pinned node content (the image form of first
// boot). AdmitRequest refuses the request before anything is created or
// spent; the pack's own refusal at plan stays as the second line of defence.
var ErrNodeContentUnpinned = errors.New("this parent holds no pinned node content")

// CheckNodeContentPin refuses a request in which a region has a control plane
// on a pack whose profile declares controlPlaneNeedsNodeContent while pin does
// not carry both the digest and the version. A region has a control plane
// exactly when its control plane size is set. The provider's name in the
// refusal comes from the request.
func CheckNodeContentPin(req Request, pin NodeContent) error {
	if pin.Digest != "" && pin.Version != "" {
		return nil
	}
	for _, g := range ProviderGroups(&req) {
		if !groupHasControlPlane(&req, g) {
			continue
		}
		profile, err := EffectiveProfile(g.Provider, "")
		if err != nil {
			return fmt.Errorf("the profile of the provider %q cannot be read: %w", g.Provider, err)
		}
		if profile.Spec.Bootstrap.ControlPlaneNeedsNodeContent {
			return fmt.Errorf("%w (%s and %s are not both set): a control plane on the provider %q cannot boot without it",
				ErrNodeContentUnpinned, EnvNodeContentDigest, EnvNodeContentVersion, g.Provider)
		}
	}
	return nil
}

// groupHasControlPlane: a request without regions carries its one region in
// the singular fields.
func groupHasControlPlane(req *Request, g ProviderGroup) bool {
	if len(req.Regions) == 0 {
		return req.ControlPlaneSize != ""
	}
	for _, i := range g.RegionIdx {
		if i >= 0 && i < len(req.Regions) && req.Regions[i].ControlPlaneSize != "" {
			return true
		}
	}
	return false
}
