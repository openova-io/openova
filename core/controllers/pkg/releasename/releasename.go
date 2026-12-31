// Package releasename names the HelmReleases of an Application. The
// application-controller renders with it, and catalyst-api asks with it whether
// a new Application would take a name that another one's release has.
package releasename

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/openova-io/openova/core/controllers/internal/clusterregistry"
)

// MaxLength is the K8s DNS-1123 label cap that HelmRelease.metadata.name
// must respect. For composes `<app>-<cluster>` and truncates + hash-suffixes
// when the combined length exceeds the cap.
const MaxLength = 63

// For composes the per-cluster HR name. K8s DNS-1123 caps names
// at 63 chars; we truncate the combined `<app>-<token>` to 57 chars
// and append a 5-char hash suffix when the combined would overflow,
// matching the brief's "`<app-name>-<cluster-short>` (≤ 63 chars;
// truncate + 5-char suffix hash on overflow)" spec.
//
// The token is clusterregistry.ReleaseToken(cluster): a bare region (`A`,
// the identifier form since NET-227) gets the prefix `rtz-` back, the name
// every release derived from a controller-written identifier has carried
// (`<app>-rtz-a`), and the old prefixed form of a stored object (`rtz-A`,
// `mgmt-A`) or any other cluster name is used as given. This is the name of
// a FIRST install: a release that already exists keeps the name it has
// (render.FanoutInputs.Existing), so stripping the prefix from the Blueprint
// data renames no release (a renamed release would uninstall the Application
// and install it afresh).
//
// The hash is sha256(app+"\x00"+token) hex-encoded first 5 chars —
// cheap, stable across reconciles, and collision-resistant within a
// single Sovereign.
func For(app, cluster string) string {
	token := clusterregistry.ReleaseToken(cluster)
	// HelmRelease names are k8s object names → must be RFC-1123 DNS
	// labels: lowercase only. The token can carry an uppercase region
	// marker ("rtz-A"), which would render an invalid name like
	// `agenity-rtz-A`. Lowercase the composed name (#4079). Labels
	// keep their original case (label values permit uppercase); only
	// the object NAME is constrained.
	combined := strings.ToLower(fmt.Sprintf("%s-%s", app, token))
	if len(combined) <= MaxLength {
		return combined
	}
	h := sha256.Sum256([]byte(app + "\x00" + token))
	suffix := hex.EncodeToString(h[:])[:5]
	// Reserve 6 chars for "-" + 5-hash; truncate combined to 57.
	truncated := strings.TrimRight(combined[:MaxLength-6], "-")
	return fmt.Sprintf("%s-%s", truncated, suffix)
}

// All returns every name a release of Application app can have, whatever its
// Blueprint and its regions: the Application's own name, which a Blueprint
// without a topology variant renders, and the name For gives in each region
// letter under each token a release may carry (clusterregistry.ReleaseTokens).
func All(app string) []string {
	out := []string{app}
	for letter := 'A'; letter <= 'Z'; letter++ {
		tokens, _ := clusterregistry.ReleaseTokens(string(letter))
		for _, token := range tokens {
			out = append(out, For(app, token))
		}
	}
	return out
}
