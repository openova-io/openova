package provisioner

import (
	"errors"
	"fmt"
	"strings"
)

// ErrNodeContentUnpinned — the parent holds no pinned node content while a
// region asks for a control plane on a pack whose profile declares
// spec.bootstrap.controlPlaneNeedsNodeContent: that control plane boots only
// from the machine image of the pinned node content (the image form of first
// boot). AdmitRequest refuses the request before anything is created or
// spent; the pack's own refusal at plan stays as the second line of defence.
var ErrNodeContentUnpinned = errors.New("this parent holds no pinned node content")

// ErrNodeContentPinMalformed — the parent's pin is neither empty nor complete:
// one of the two settings is set without the other, or the digest is not
// sha256: followed by 64 lower-case hexadecimal digits. Every request is
// refused with it, whatever its cloud: Provision() stamps the parent's pin onto
// every request, and a pack that does not judge the pair would otherwise take
// a half pin as the image form of first boot on its stock image and fail at
// boot, after the machines exist.
var ErrNodeContentPinMalformed = errors.New("the parent's pinned node content is neither empty nor complete")

// CheckNodeContentPin first refuses every request, whatever its cloud, while
// pin is neither empty nor complete (ErrNodeContentPinMalformed). It then
// refuses a request in which a region has a control plane on a pack whose
// profile declares controlPlaneNeedsNodeContent while pin does not carry both
// the digest and the version. A region has a control plane exactly when its
// control plane size is set. The provider's name in the refusal comes from
// the request.
func CheckNodeContentPin(req Request, pin NodeContent) error {
	if err := checkNodeContentPinForm(pin); err != nil {
		return err
	}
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

// checkNodeContentPinForm: pin is either empty (both settings empty) or
// complete (both set, the digest of the form digestForm, the form the packs
// judge at plan). Anything else is refused, naming the setting that is missing
// or malformed by the name the parent's operator sets.
func checkNodeContentPinForm(pin NodeContent) error {
	if pin.Digest == "" && pin.Version == "" {
		return nil
	}
	var problems []string
	if pin.Digest != "" && !digestForm.MatchString(pin.Digest) {
		problems = append(problems, fmt.Sprintf("%s %q is malformed", EnvNodeContentDigest, pin.Digest))
	}
	switch {
	case pin.Digest == "":
		problems = append(problems, fmt.Sprintf("%s is missing while %s is set", EnvNodeContentDigest, EnvNodeContentVersion))
	case pin.Version == "":
		problems = append(problems, fmt.Sprintf("%s is missing while %s is set", EnvNodeContentVersion, EnvNodeContentDigest))
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s; set %s to sha256: followed by 64 lower-case hexadecimal digits and %s to the content version, or leave both empty",
		ErrNodeContentPinMalformed, strings.Join(problems, " and "), EnvNodeContentDigest, EnvNodeContentVersion)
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
