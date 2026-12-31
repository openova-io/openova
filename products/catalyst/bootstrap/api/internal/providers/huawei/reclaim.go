// reclaim.go — whose items the project-wide sweeps of this adapter may take
// (sweeper.go). This cloud holds no usable tags: the mark of an installation is
// the identity in the name of its item (deployment_scope.go), in the bandwidth
// name of an address and in the metadata of a disk.

package huawei

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// deploymentInName finds the first 8 characters of a deployment id between two
// dashes, as the module writes them into every name.
var deploymentInName = regexp.MustCompile(`-[0-9a-f]{8}-`)

// endedScope selects what one ended installation left.
type endedScope struct {
	deploymentScope
	id string
}

func (e endedScope) marks(mark string) bool { return e.owns(mark) || mark == e.id }

// reclaim says whose items a sweep may take. The zero value selects nothing.
type reclaim struct {
	ended     []endedScope
	protected map[string]struct{} // first 8 characters of the ids in use
	// anyEnded also takes what carries a mark that no protected prefix names,
	// and a free disk without any mark. Only two callers need it: the network
	// quota check before a provision, and the disk step at the end of a wipe.
	anyEnded bool
}

// owner is the ended installation that one of the marks names.
func (r reclaim) owner(marks ...string) (endedScope, bool) {
	for _, e := range r.ended {
		if slices.ContainsFunc(marks, e.marks) {
			return e, true
		}
	}
	return endedScope{}, false
}

func (r reclaim) takes(marks ...string) bool {
	if r.anyEnded {
		return true
	}
	_, ok := r.owner(marks...)
	return ok
}

func (r reclaim) takesDisk(v hwEVSVolume) bool {
	marks := []string{v.Name}
	for _, value := range v.Metadata {
		marks = append(marks, value)
	}
	return r.takes(marks...)
}

// newReclaim selects the ended installations of in, and says for each it passes
// over why nobody looks for it.
func newReclaim(in providers.SweepInput) (reclaim, map[string]string) {
	sel, passed := reclaim{protected: in.ProtectedIDs}, map[string]string{}
	for _, e := range in.Ended {
		if err := providers.CheckDeploymentID(e.ID); err != nil {
			passed[e.ID] = err.Error()
			continue
		}
		if _, inUse := in.ProtectedIDs[e.ID[:8]]; inUse {
			passed[e.ID] = "it is protected"
			continue
		}
		if strings.TrimSpace(e.FQDN) == "" {
			passed[e.ID] = "its record names no domain"
			continue
		}
		scope, err := newDeploymentScope(e.FQDN, e.ID)
		if err != nil {
			passed[e.ID] = err.Error()
			continue
		}
		sel.ended = append(sel.ended, endedScope{deploymentScope: scope, id: e.ID})
	}
	return sel, passed
}

// refusal is a refused call in the cloud's own words.
func refusal(status int, body []byte) error {
	if words := strings.Join(strings.Fields(snippet(body, 240)), " "); words != "" && words != "null" {
		return fmt.Errorf("status %d: %s", status, words)
	}
	return fmt.Errorf("status %d", status)
}
