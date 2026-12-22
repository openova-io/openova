package accessintent

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const (
	// pastSlack: a window may open at most this long before the request.
	pastSlack = 5 * time.Minute
	// furthest: a window may open at most this long after the request.
	furthest = 30 * 24 * time.Hour
	// forcedFor: a suspension within this time forces the next request's approval.
	forcedFor = 30 * 24 * time.Hour
)

// grantFiles is the grant files of namespace ns by path, each with the
// primary region's grant of that path (nil when the region holds none).
func (rt *Routes) grantFiles(r *http.Request, c call, ns string) (map[string]*accessv1.AccessGrant, error) {
	entries, err := c.d.Git.List(r.Context(), gitwrite.FleetIntent(c.d.FQDN), intent.OfferRepo, intent.AccessDir(c.d.FQDN)+"/"+pluralGrants+"/"+ns)
	if err != nil {
		return nil, err
	}
	cached := map[string]*accessv1.AccessGrant{}
	for _, o := range rt.listed(c.d, k8scache.KindAccessGrant) {
		if g, ok := grantOf(o); ok && g.Namespace == ns {
			cached[pathOf(c.d.FQDN, pluralGrants, ns, g.Name)] = g
		}
	}
	out := map[string]*accessv1.AccessGrant{}
	for _, e := range entries {
		if !e.IsDir && strings.HasSuffix(e.Path, ".yaml") {
			out[e.Path] = cached[e.Path]
		}
	}
	return out, nil
}

// fileGrant is the grant the file at path holds in Git; nil when it holds none.
func fileGrant(r *http.Request, c call, path string) (*accessv1.AccessGrant, error) {
	content, _, err := c.d.Git.Read(r.Context(), gitwrite.FleetIntent(c.d.FQDN), intent.OfferRepo, path)
	if err != nil {
		return nil, err
	}
	var g accessv1.AccessGrant
	if yaml.Unmarshal(content, &g) != nil {
		return nil, nil
	}
	return &g, nil
}

// readGrant reads the file of grant ns/name and the grant it holds, or
// answers why it cannot.
func readGrant(w http.ResponseWriter, r *http.Request, c call, ns, name string) (file, *accessv1.AccessGrant, bool) {
	f, err := readFile(r.Context(), c.d, kindGrant, pluralGrants, ns, name)
	if err != nil {
		fileRefusal(w, err, "grant", ns, name)
		return f, nil, false
	}
	g, ok := grantOf(f.obj)
	if !ok {
		intent.WriteAccessRefusal(w, fmt.Errorf("the file of grant %s/%s holds no grant", ns, name))
	}
	return f, g, ok
}

// GET /grants: the grants of the primary region; a Sovereign session of tier viewer or higher sees every
// grant, any other session its own, an Organization session only in its namespaces (call.sees, as targets).
func (rt *Routes) listGrants(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok {
		return
	}
	all := c.who.org == "" && c.who.atLeast("viewer", "") == nil
	ns, tn := strings.TrimSpace(r.URL.Query().Get("namespace")), strings.TrimSpace(r.URL.Query().Get("target"))
	items := []grantRow{}
	for _, o := range rt.listed(c.d, k8scache.KindAccessGrant) {
		g, ok := grantOf(o)
		if !ok || (ns != "" && g.Namespace != ns) || (tn != "" && g.Spec.TargetRef.Name != tn) || !c.sees(g.Namespace) {
			continue
		}
		if !all && g.Spec.Subject.Email != c.who.email {
			continue
		}
		items = append(items, rowOf(g, g, cachedTarget(c.d, g.Namespace, g.Spec.TargetRef.Name), c.now))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// requestBody is the body of POST /grants.
type requestBody struct {
	Namespace string `json:"namespace"`
	Target    string `json:"target"`
	Reason    string `json:"reason"`
	Ticket    string `json:"ticket,omitempty"`
	NotBefore string `json:"notBefore,omitempty"` // RFC 3339; now when absent
	NotAfter  string `json:"notAfter"`            // RFC 3339
	Account   string `json:"account,omitempty"`
}

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		(&refusal{http.StatusBadRequest, "invalid-body", "the body cannot be read: " + err.Error()}).write(w)
		return false
	}
	return true
}

// window checks the window of a request on target t at now.
func window(b requestBody, t *accessv1.AccessTarget, now time.Time) (time.Time, time.Time, *refusal) {
	const code = http.StatusUnprocessableEntity
	nb := now
	if strings.TrimSpace(b.NotBefore) != "" {
		v, err := time.Parse(time.RFC3339, b.NotBefore)
		if err != nil {
			return nb, nb, &refusal{code, "window-invalid", "notBefore is not an RFC 3339 time"}
		}
		nb = v.UTC().Truncate(time.Second)
	}
	na, err := time.Parse(time.RFC3339, b.NotAfter)
	if err != nil {
		return nb, nb, &refusal{code, "window-invalid", "notAfter is required, as an RFC 3339 time"}
	}
	na = na.UTC().Truncate(time.Second)
	max, err := t.MaxDuration()
	if err != nil {
		max = time.Hour
	}
	switch {
	case !na.After(nb):
		return nb, na, &refusal{code, "window-invalid", "notAfter must be later than notBefore"}
	case na.Sub(nb) > max:
		return nb, na, &refusal{code, "window-too-long", "the window is longer than the target's maxDuration " + max.String()}
	case nb.Before(now.Add(-pastSlack)):
		return nb, na, &refusal{code, "window-in-past", "notBefore lies more than 5 minutes in the past"}
	case nb.After(now.Add(furthest)):
		return nb, na, &refusal{code, "window-too-far", "notBefore lies more than 30 days ahead"}
	}
	return nb, na, nil
}

// grantName is the name of a new grant: "ag-" and 16 random characters.
func grantName() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "ag-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)), nil
}

// POST /grants: request a grant for the caller (the table of doc.go). A
// target the caller does not see is 404, as one that does not exist.
func (rt *Routes) request(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok {
		return
	}
	var b requestBody
	if !decode(w, r, &b) {
		return
	}
	ns, tn := strings.TrimSpace(b.Namespace), strings.TrimSpace(b.Target)
	var t *accessv1.AccessTarget
	if len(validation.IsDNS1123Label(ns)) == 0 && len(validation.IsDNS1123Subdomain(tn)) == 0 && c.sees(ns) {
		t = cachedTarget(c.d, ns, tn)
	}
	if t == nil {
		(&refusal{http.StatusNotFound, "target-not-found", "no access target " + ns + "/" + tn}).write(w)
		return
	}
	if ref := c.who.atLeast(t.RequesterMinTier(), "requesting access to "+ns+"/"+tn); ref != nil {
		ref.write(w)
		return
	}
	switch {
	case !t.OffersAccount(b.Account):
		text := "the target " + ns + "/" + tn + " offers no account; account must be empty"
		if offered := accountsOf(t); len(offered) > 0 {
			text = "account must name one of the accounts the target " + ns + "/" + tn + " offers: " + strings.Join(offered, ", ")
		}
		(&refusal{http.StatusUnprocessableEntity, "account-not-allowed", text}).write(w)
		return
	case !emailRE.MatchString(c.who.email) || len(c.who.email) > 254:
		(&refusal{http.StatusUnprocessableEntity, "email-invalid", "the e-mail address of the session is not one a grant can name"}).write(w)
		return
	case len(strings.TrimSpace(b.Reason)) < 10 || len(b.Reason) > 500:
		(&refusal{http.StatusUnprocessableEntity, "reason-invalid", "reason must hold 10 to 500 characters"}).write(w)
		return
	case len(b.Ticket) > 80:
		(&refusal{http.StatusUnprocessableEntity, "ticket-invalid", "ticket must hold at most 80 characters"}).write(w)
		return
	}
	nb, na, ref := window(b, t, c.now)
	if ref != nil {
		ref.write(w)
		return
	}
	forced, err := rt.suspendedBefore(r, c, ns, tn)
	if err != nil {
		intent.WriteAccessRefusal(w, err)
		return
	}
	name, err := grantName()
	if err != nil {
		intent.WriteAccessRefusal(w, err)
		return
	}
	spec := map[string]interface{}{
		"targetRef": map[string]interface{}{"name": tn},
		"subject":   map[string]interface{}{"email": c.who.email},
		"reason":    b.Reason,
		"window":    map[string]interface{}{"notBefore": nb.Format(time.RFC3339), "notAfter": na.Format(time.RFC3339)},
	}
	if b.Ticket != "" {
		spec["ticket"] = b.Ticket
	}
	if b.Account != "" {
		spec["account"] = b.Account
	}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": apiVersion, "kind": kindGrant, "spec": spec}}
	obj.SetNamespace(ns)
	obj.SetName(name)
	if forced {
		obj.SetAnnotations(map[string]string{accessv1.AnnotationApprovalForced: "true"})
	}
	old, err := rt.housekeeping(r, c, ns)
	if err != nil {
		intent.WriteAccessRefusal(w, err)
		return
	}
	d := c.d
	d.Cache = gone{d.Cache}
	out, err := intent.Submit(r.Context(), d, gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, []*unstructured.Unstructured{obj}, old,
		filePath(d.FQDN), summary("Request access to "+ns+"/"+tn+" for "+c.who.email), intent.Author(c.who.email), gitwrite.ViaAPI, gitwrite.AbsentSHA, nil)
	if err != nil {
		intent.WriteAccessRefusal(w, err)
		return
	}
	rt.answer(w, c, obj, out, t, map[string]any{"removed": len(old)})
}

// suspendedBefore reports whether a file of the caller's grant on target ns/tn
// says suspended, its window ended within forcedFor or not yet. It reads the
// files, so a suspension committed a moment ago counts.
func (rt *Routes) suspendedBefore(r *http.Request, c call, ns, tn string) (bool, error) {
	files, err := rt.grantFiles(r, c, ns)
	if err != nil {
		return false, err
	}
	since := c.now.Add(-forcedFor)
	for path, g := range files {
		if g != nil && (g.Spec.Subject.Email != c.who.email || g.Spec.TargetRef.Name != tn) {
			continue // subject, target and window are immutable: the file names the same
		}
		if g, err = fileGrant(r, c, path); err != nil {
			return false, err
		}
		if g != nil && g.Spec.Subject.Email == c.who.email && g.Spec.TargetRef.Name == tn && g.Spec.Suspended && g.Spec.Window.NotAfter.After(since) {
			return true, nil
		}
	}
	return false, nil
}

// answer is the 202 of a write of grant obj: its row as committed, with the
// primary region's status only when that region's object carries the change.
func (rt *Routes) answer(w http.ResponseWriter, c call, obj *unstructured.Unstructured, out intent.Outcome, t *accessv1.AccessTarget, body map[string]any) {
	g, _ := grantOf(obj)
	if g.Annotations == nil {
		g.Annotations = map[string]string{}
	}
	g.Annotations[intent.ChangeIDAnnotation] = out.ChangeID
	var live *accessv1.AccessGrant
	if o := c.d.Cache.Get(c.d.ClusterID, k8scache.KindAccessGrant, g.Namespace, g.Name); o != nil && o.GetAnnotations()[intent.ChangeIDAnnotation] == out.ChangeID {
		live, _ = grantOf(o)
	}
	body["grant"] = rowOf(g, live, t, c.now)
	submitted(w, out, body)
}

// decision is one change of a grant's file by a person who decides on it.
type decision struct {
	verb  string // of the commit summary: "Approve", "Suspend", "Resume"
	check func(c call, g, live *accessv1.AccessGrant, t *accessv1.AccessTarget) *refusal
	// applied: 503 while the primary region has not applied the file, so that
	// Flux never takes this change and the one before as one revision.
	applied bool
	change  func(c call, obj *unstructured.Unstructured) error
}

// decide reads the file of a grant, checks, changes and commits at its blob.
// A commit that loses to another writer reads and checks again once, so the
// loser is told what was decided (409); a second loss is 409 conflict.
func (rt *Routes) decide(w http.ResponseWriter, r *http.Request, c call, ns, name string, dc decision) {
	for attempt := 0; ; attempt++ {
		f, g, ok := readGrant(w, r, c, ns, name)
		if !ok {
			return
		}
		var live *accessv1.AccessGrant
		if f.applied {
			live, _ = grantOf(f.live)
		}
		t := cachedTarget(c.d, ns, g.Spec.TargetRef.Name)
		if ref := dc.check(c, g, live, t); ref != nil {
			ref.write(w)
			return
		}
		if dc.applied && !f.applied {
			notApplied("grant", ns, name).write(w)
			return
		}
		obj := f.obj.DeepCopy()
		if err := dc.change(c, obj); err != nil {
			intent.WriteAccessRefusal(w, err)
			return
		}
		out, err := intent.Submit(r.Context(), c.d, gitwrite.FleetIntent(c.d.FQDN), intent.OfferRepo, []*unstructured.Unstructured{obj}, nil,
			filePath(c.d.FQDN), summary(dc.verb+" access grant "+ns+"/"+name), intent.Author(c.who.email), gitwrite.ViaAPI, f.sha, nil)
		if gitwrite.IsConflict(err) && attempt == 0 {
			continue
		}
		if err != nil {
			intent.WriteAccessRefusal(w, err)
			return
		}
		rt.answer(w, c, obj, out, t, map[string]any{})
		return
	}
}

// approverOf refuses a caller who may not decide on a grant on target t: an
// Organization session, the grant's subject (self), and a tier below the
// target's policy.approval.approvers.minTier (admin when the target is gone).
func approverOf(c call, g *accessv1.AccessGrant, t *accessv1.AccessTarget, what string, self bool) *refusal {
	if ref := c.who.sovereign(what); ref != nil {
		return ref
	}
	if !self && g.Spec.Subject.Email == c.who.email {
		return &refusal{http.StatusForbidden, "self-approval", "the subject of a grant may not approve or resume it; another approver does"}
	}
	min := accessv1.DefaultMinTier
	if t != nil {
		min = t.ApproverMinTier()
	}
	return c.who.atLeast(min, what)
}

// POST /grants/{namespace}/{name}/approvals: approve a pending grant.
func (rt *Routes) approve(w http.ResponseWriter, r *http.Request) {
	c, ns, name, ok := rt.named(w, r, "grant", "approving a grant", "")
	if !ok {
		return
	}
	rt.decide(w, r, c, ns, name, decision{verb: "Approve", applied: true,
		check: func(c call, g, live *accessv1.AccessGrant, t *accessv1.AccessTarget) *refusal {
			if ref := approverOf(c, g, t, "approving a grant", false); ref != nil {
				return ref
			}
			return undecided(g, live, t, c.now, c.who.email)
		},
		change: func(c call, obj *unstructured.Unstructured) error {
			list, _, _ := unstructured.NestedSlice(obj.Object, "spec", "approvals")
			list = append(list, map[string]interface{}{"by": c.who.email, "at": c.now.Format(time.RFC3339)})
			return unstructured.SetNestedSlice(obj.Object, list, "spec", "approvals")
		}})
}

// suspendBody is the body of POST .../suspend.
type suspendBody struct {
	Reason string `json:"reason"`
}

// POST /grants/{namespace}/{name}/suspend: suspend a grant that has not
// ended. It removes the approvals and marks the grant approval-forced: only
// another approver's resume makes it Active again.
func (rt *Routes) suspend(w http.ResponseWriter, r *http.Request) {
	c, ns, name, ok := rt.named(w, r, "grant", "suspending a grant", "")
	var b suspendBody
	if !ok || !decode(w, r, &b) {
		return
	}
	if len(strings.TrimSpace(b.Reason)) < 10 || len(b.Reason) > 300 {
		(&refusal{http.StatusUnprocessableEntity, "reason-invalid", "reason must hold 10 to 300 characters"}).write(w)
		return
	}
	rt.decide(w, r, c, ns, name, decision{verb: "Suspend",
		check: func(c call, g, _ *accessv1.AccessGrant, t *accessv1.AccessTarget) *refusal {
			if ref := approverOf(c, g, t, "suspending a grant", true); ref != nil {
				return ref
			}
			switch {
			case g.Spec.Suspended:
				return &refusal{http.StatusConflict, "not-suspendable", "the grant is suspended already"}
			case !c.now.Before(g.Spec.Window.NotAfter.Time):
				return &refusal{http.StatusConflict, "not-suspendable", "the grant ended at " + g.Spec.Window.NotAfter.UTC().Format(time.RFC3339)}
			}
			return nil
		},
		change: func(c call, obj *unstructured.Unstructured) error {
			unstructured.RemoveNestedField(obj.Object, "spec", "approvals")
			if err := unstructured.SetNestedField(obj.Object, true, "spec", "suspended"); err != nil {
				return err
			}
			if err := unstructured.SetNestedField(obj.Object, "true", "metadata", "annotations", accessv1.AnnotationApprovalForced); err != nil {
				return err
			}
			return unstructured.SetNestedField(obj.Object, b.Reason, "spec", "suspendReason")
		}})
}

// POST /grants/{namespace}/{name}/resume: end a suspension. The resume is the
// grant's one approval, and the approval-forced mark stays.
func (rt *Routes) resume(w http.ResponseWriter, r *http.Request) {
	c, ns, name, ok := rt.named(w, r, "grant", "resuming a grant", "")
	if !ok {
		return
	}
	rt.decide(w, r, c, ns, name, decision{verb: "Resume", applied: true,
		check: func(c call, g, _ *accessv1.AccessGrant, t *accessv1.AccessTarget) *refusal {
			if ref := approverOf(c, g, t, "resuming a grant", false); ref != nil {
				return ref
			}
			switch {
			case !g.Spec.Suspended:
				return &refusal{http.StatusConflict, "not-suspended", "the grant is not suspended"}
			case !c.now.Before(g.Spec.Window.NotAfter.Time):
				return &refusal{http.StatusConflict, "not-pending", "the grant ended at " + g.Spec.Window.NotAfter.UTC().Format(time.RFC3339)}
			case t == nil:
				return &refusal{http.StatusConflict, "not-pending", "the target " + g.Spec.TargetRef.Name + " does not exist"}
			}
			return nil
		},
		change: func(c call, obj *unstructured.Unstructured) error {
			unstructured.RemoveNestedField(obj.Object, "spec", "suspended")
			unstructured.RemoveNestedField(obj.Object, "spec", "suspendReason")
			return unstructured.SetNestedSlice(obj.Object, []interface{}{map[string]interface{}{"by": c.who.email, "at": c.now.Format(time.RFC3339)}}, "spec", "approvals")
		}})
}

// DELETE /grants/{namespace}/{name}: the subject withdraws, an approver
// rejects or revokes. A suspended grant stays (409 grant-suspended): it
// records the suspension that forces approval of the subject's next request.
func (rt *Routes) remove(w http.ResponseWriter, r *http.Request) {
	c, ns, name, ok := rt.named(w, r, "grant", "", "")
	if !ok {
		return
	}
	if !c.sees(ns) {
		// another Organization's namespace: its grants do not exist to this
		// session, whoever they name (the rule of the targets list)
		(&refusal{http.StatusNotFound, "grant-not-found", "no grant " + ns + "/" + name}).write(w)
		return
	}
	f, g, ok := readGrant(w, r, c, ns, name)
	if !ok {
		return
	}
	t := cachedTarget(c.d, ns, g.Spec.TargetRef.Name)
	action := "withdrawn"
	if g.Spec.Subject.Email != c.who.email {
		if c.who.org != "" {
			(&refusal{http.StatusNotFound, "grant-not-found", "no grant " + ns + "/" + name}).write(w)
			return
		}
		if ref := approverOf(c, g, t, "rejecting or revoking a grant", true); ref != nil {
			ref.write(w)
			return
		}
		action = "revoked"
		if t != nil && len(g.Spec.Approvals) < g.ApprovalsNeeded(t) {
			action = "rejected"
		}
	}
	if g.Spec.Suspended {
		(&refusal{http.StatusConflict, "grant-suspended", "a suspended grant stays until housekeeping removes it after its end; an approver resumes it"}).write(w)
		return
	}
	d := c.d
	d.Cache = gone{d.Cache}
	del := intent.Target{APIVersion: apiVersion, Kind: kindGrant, Namespace: ns, Name: name, Path: pathOf(d.FQDN, pluralGrants, ns, name)}
	out, err := intent.Submit(r.Context(), d, gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, nil, []intent.Target{del}, nil,
		summary(strings.ToUpper(action[:1])+action[1:]+": access grant "+ns+"/"+name), intent.Author(c.who.email), gitwrite.ViaAPI, f.sha, nil)
	if err != nil {
		intent.WriteAccessRefusal(w, err)
		return
	}
	msg := action + "; removed in the primary region"
	if out.State != "" {
		msg = action + ", not yet removed in the primary region"
	}
	submitted(w, out, map[string]any{"action": action, "message": msg})
}
