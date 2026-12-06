package accessintent

// Housekeeping never removes a live grant: only by the end the grant records,
// spec.window.notAfter (immutable), on the server's clock, more than Retention
// ago; never by a reported phase. It runs in the commit of a request (POST
// /grants), at most MaxRemoved files, oldest end first, Flux's objects only.

import (
	"net/http"
	"sort"
	"time"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const (
	// Retention is how long the file of a grant stays after its end: the
	// record of who had access, and of a suspension, for the next requests.
	Retention = 90 * 24 * time.Hour
	// MaxRemoved is the most files one request's commit removes.
	MaxRemoved = 50
)

// housekeeping is the deletes of the grant files of namespace ns whose
// recorded end lies more than Retention before now.
func (rt *Routes) housekeeping(r *http.Request, c call, ns string) ([]intent.Target, error) {
	files, err := rt.grantFiles(r, c, ns)
	if err != nil {
		return nil, err
	}
	cutoff := c.now.Add(-Retention)
	var old []*accessv1.AccessGrant
	for _, g := range files {
		if g == nil || g.Labels[intent.ManagedByLabel] != intent.ManagedByValue {
			continue // no object in the primary region, or not Flux's
		}
		if end := g.Spec.Window.NotAfter.Time; !end.IsZero() && end.Before(cutoff) {
			old = append(old, g)
		}
	}
	sort.Slice(old, func(i, j int) bool {
		a, b := old[i].Spec.Window.NotAfter.Time, old[j].Spec.Window.NotAfter.Time
		return a.Before(b) || (a.Equal(b) && old[i].Name < old[j].Name)
	})
	out := []intent.Target{}
	for _, g := range old[:min(len(old), MaxRemoved)] {
		out = append(out, intent.Target{APIVersion: apiVersion, Kind: kindGrant, Namespace: ns, Name: g.Name, Path: pathOf(c.d.FQDN, pluralGrants, ns, g.Name)})
	}
	return out, nil
}
