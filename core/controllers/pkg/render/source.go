package render

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// Source kind constants: the words of the Blueprint CRD's
// spec.manifests.source.kind enum.
const (
	SourceKindHelmChart = "HelmChart"
	SourceKindKustomize = "Kustomize"
	SourceKindOAM       = "OAM"
)

// SourceKinds returns that enum. It is the one list in Go; a test reads the CRD
// and fails when the two differ.
func SourceKinds() []string {
	return []string{SourceKindHelmChart, SourceKindKustomize, SourceKindOAM}
}

// Flux kinds a HelmRelease's spec.chart.spec.sourceRef may name. Flux also
// takes Bucket there, which no Blueprint source kind stands for. It does not
// take OCIRepository.
const (
	fluxKindHelmRepository = "HelmRepository"
	fluxKindGitRepository  = "GitRepository"
)

// FluxSourceKind translates a Blueprint's spec.manifests.source into the Flux
// kind of the HelmRelease's sourceRef. It is the only place that knows both
// vocabularies: every path that renders a HelmRelease from a Blueprint calls
// it, so a kind the CRD accepts is either rendered as a kind Flux accepts or
// refused here in words.
//
//   - "" and HelmChart: a chart in a HelmRepository. HelmRepository itself is
//     read the same way: the CRD refuses it, but the controller's own default
//     and Blueprints stored before the enum carry it.
//   - Kustomize: a chart in a GitRepository.
//   - OAM: in the CRD's enum, not supported yet.
//
// ref is the NAME of that Flux object in the source namespace; empty means the
// catalog's own repository. A chart address (oci://...) is not a name: Flux
// would refuse the release, so it is refused here.
func FluxSourceKind(kind, ref string) (string, error) {
	var fluxKind string
	switch kind {
	case "", SourceKindHelmChart, fluxKindHelmRepository:
		fluxKind = fluxKindHelmRepository
	case SourceKindKustomize:
		fluxKind = fluxKindGitRepository
	case SourceKindOAM:
		return "", fmt.Errorf("spec.manifests.source.kind %q is not supported yet: use %s or %s",
			kind, SourceKindHelmChart, SourceKindKustomize)
	default:
		return "", fmt.Errorf("spec.manifests.source.kind %q is unknown: use %s or %s",
			kind, SourceKindHelmChart, SourceKindKustomize)
	}
	if ref == "" {
		return fluxKind, nil
	}
	if problems := validation.IsDNS1123Subdomain(ref); len(problems) > 0 {
		return "", fmt.Errorf("spec.manifests.source.ref %q is not the name of a %s: "+
			"write the object's name, not a chart address, or leave ref empty for the catalog's own repository (%s)",
			ref, fluxKind, strings.Join(problems, "; "))
	}
	return fluxKind, nil
}
