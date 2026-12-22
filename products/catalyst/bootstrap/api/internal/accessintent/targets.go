package accessintent

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// targetRow is one target as the routes answer it.
type targetRow struct {
	Namespace        string            `json:"namespace"`
	Name             string            `json:"name"`
	DisplayName      string            `json:"displayName"`
	Kind             string            `json:"kind"`
	Selector         map[string]string `json:"selector"`
	ApprovalRequired bool              `json:"approvalRequired"`
	ApprovalCount    int               `json:"approvalCount"`
	ApproverMinTier  string            `json:"approverMinTier"`
	RequesterMinTier string            `json:"requesterMinTier"`
	MaxDuration      string            `json:"maxDuration"`
	Accounts         []string          `json:"accounts"` // the accounts a grant names one of; empty when the target offers none
	Ready            string            `json:"ready"`    // the status of condition Ready; "" while the controller has written none
	MayRequest       bool              `json:"mayRequest"`
	MayApprove       bool              `json:"mayApprove"`
}

func (c call) targetRow(t *accessv1.AccessTarget) targetRow {
	r := targetRow{Namespace: t.Namespace, Name: t.Name, DisplayName: t.Spec.DisplayName, Kind: t.Spec.Kind, Selector: map[string]string{},
		ApprovalRequired: t.ApprovalRequired(), ApprovalCount: t.ApprovalCount(), ApproverMinTier: t.ApproverMinTier(),
		RequesterMinTier: t.RequesterMinTier(), MaxDuration: t.Spec.Policy.MaxDuration, Accounts: accountsOf(t)}
	if r.DisplayName == "" {
		r.DisplayName = t.Name
	}
	if r.MaxDuration == "" {
		r.MaxDuration = "1h"
	}
	if t.Spec.Pod != nil {
		maps.Copy(r.Selector, t.Spec.Pod.Selector)
	}
	for _, cd := range t.Status.Conditions {
		if cd.Type == accessv1.ConditionReady {
			r.Ready = string(cd.Status)
		}
	}
	r.MayRequest = c.who.atLeast(t.RequesterMinTier(), "") == nil
	r.MayApprove = c.who.org == "" && c.who.atLeast(t.ApproverMinTier(), "") == nil
	return r
}

// accountsOf is the accounts target t offers, as OffersAccount takes them:
// the principals of kind ssh, the modes of kind database, none of any other.
func accountsOf(t *accessv1.AccessTarget) []string {
	switch {
	case t.Spec.Kind == accessv1.KindSSH && t.Spec.SSH != nil:
		return append([]string{}, t.Spec.SSH.Principals...)
	case t.Spec.Kind == accessv1.KindDatabase && t.Spec.Database != nil:
		return append([]string{}, t.Spec.Database.Modes...)
	}
	return []string{}
}

// GET /targets: the targets of the primary region the caller sees.
func (rt *Routes) listTargets(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok {
		return
	}
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	items := []targetRow{}
	for _, o := range rt.listed(c.d, k8scache.KindAccessTarget) {
		if (ns != "" && o.GetNamespace() != ns) || !c.sees(o.GetNamespace()) {
			continue
		}
		var t accessv1.AccessTarget
		if typed(o, &t) != nil {
			continue
		}
		items = append(items, c.targetRow(&t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// targetBody is the body of PUT /targets/{namespace}/{name}.
type targetBody struct {
	Spec accessv1.AccessTargetSpec `json:"spec"`
}

// checkTarget makes the CEL checks of the definition, which the schema check of
// package intent does not: the section of each kind for that kind only, maxDuration
// 5m..12h and at most 55m for database and rdp (absent, it is the default 1h), checkReview.
func checkTarget(s accessv1.AccessTargetSpec) *refusal {
	for _, section := range []struct {
		kind string
		set  bool
	}{
		{accessv1.KindPod, s.Pod != nil},
		{accessv1.KindSSH, s.SSH != nil},
		{accessv1.KindDatabase, s.Database != nil},
		{accessv1.KindRDP, s.RDP != nil},
		{accessv1.KindWeb, s.Web != nil},
	} {
		if (s.Kind == section.kind) != section.set {
			return &refusal{http.StatusUnprocessableEntity, "schema-invalid", "spec." + section.kind + " is required when spec.kind is " + section.kind + ", and forbidden otherwise"}
		}
	}
	longest := time.Hour
	if s.Policy.MaxDuration != "" {
		d, err := time.ParseDuration(s.Policy.MaxDuration)
		if err != nil || d < 5*time.Minute || d > 12*time.Hour {
			return &refusal{http.StatusUnprocessableEntity, "schema-invalid", "spec.policy.maxDuration must be a duration from 5m to 12h"}
		}
		longest = d
	}
	if (s.Kind == accessv1.KindDatabase || s.Kind == accessv1.KindRDP) && longest > 55*time.Minute {
		return &refusal{http.StatusUnprocessableEntity, "schema-invalid", "spec.policy.maxDuration must be at most 55m when spec.kind is " + s.Kind}
	}
	return checkReview(s.Policy)
}

// PUT /targets/{namespace}/{name}: create or change a target. Of two changes
// at once the second is 409 conflict, never a silent overwrite.
func (rt *Routes) putTarget(w http.ResponseWriter, r *http.Request) {
	c, ns, name, ok := rt.named(w, r, "target", "managing an access target", "admin")
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		(&refusal{http.StatusBadRequest, "invalid-body", "the body cannot be read: " + err.Error()}).write(w)
		return
	}
	var body targetBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		(&refusal{http.StatusBadRequest, "invalid-body", "the body is not {\"spec\": <AccessTarget spec>}: " + err.Error()}).write(w)
		return
	}
	if ref := checkTarget(body.Spec); ref != nil {
		ref.write(w)
		return
	}
	var sent map[string]interface{}
	if err := utiljson.Unmarshal(raw, &sent); err != nil {
		(&refusal{http.StatusBadRequest, "invalid-body", err.Error()}).write(w)
		return
	}
	if c.d.Cache.Get(c.d.ClusterID, nsKind, "", ns) == nil {
		(&refusal{http.StatusNotFound, "namespace-not-found", "the primary region has no namespace " + ns}).write(w)
		return
	}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": apiVersion, "kind": kindTarget}}
	ifMatch := gitwrite.AbsentSHA
	verb := "Add"
	f, err := readFile(r.Context(), c.d, kindTarget, pluralTargets, ns, name)
	switch {
	case err == nil:
		if !f.applied {
			notApplied("target", ns, name).write(w)
			return
		}
		if k, _, _ := unstructured.NestedString(f.obj.Object, "spec", "kind"); k != body.Spec.Kind {
			(&refusal{http.StatusUnprocessableEntity, "schema-invalid", "spec.kind is immutable"}).write(w)
			return
		}
		obj.SetLabels(f.obj.GetLabels())
		obj.SetAnnotations(f.obj.GetAnnotations())
		ifMatch, verb = f.sha, "Change"
	case errors.Is(err, gitwrite.ErrNotFound):
	default:
		fileRefusal(w, err, "target", ns, name)
		return
	}
	if m := strings.Trim(r.Header.Get("If-Match"), `" `); m != "" && m != ifMatch {
		intent.WriteAccessRefusal(w, &gitwrite.ConflictError{Path: pathOf(c.d.FQDN, pluralTargets, ns, name), Want: m, Current: f.sha})
		return
	}
	obj.SetNamespace(ns)
	obj.SetName(name)
	obj.Object["spec"] = sent["spec"]
	out, err := intent.Submit(r.Context(), c.d, gitwrite.FleetIntent(c.d.FQDN), intent.OfferRepo, []*unstructured.Unstructured{obj}, nil,
		filePath(c.d.FQDN), summary(verb+" access target "+ns+"/"+name), intent.Author(c.who.email), gitwrite.ViaAPI, ifMatch, nil)
	if err != nil {
		intent.WriteAccessRefusal(w, err)
		return
	}
	var t accessv1.AccessTarget
	_ = typed(obj, &t)
	if live := cachedTarget(c.d, ns, name); live != nil && out.State == "" {
		t.Status = live.Status
	}
	submitted(w, out, map[string]any{"target": c.targetRow(&t)})
}

// DELETE /targets/{namespace}/{name}: delete a target. A Sovereign session of
// tier admin or higher. 409 target-in-use while a grant on it has a file.
func (rt *Routes) deleteTarget(w http.ResponseWriter, r *http.Request) {
	c, ns, name, ok := rt.named(w, r, "target", "managing an access target", "admin")
	if !ok {
		return
	}
	f, err := readFile(r.Context(), c.d, kindTarget, pluralTargets, ns, name)
	if err != nil {
		fileRefusal(w, err, "target", ns, name)
		return
	}
	if !f.applied {
		notApplied("target", ns, name).write(w)
		return
	}
	using, err := rt.grantsOn(r, c, ns, name)
	if err != nil {
		intent.WriteAccessRefusal(w, err)
		return
	}
	if len(using) > 0 {
		(&refusal{http.StatusConflict, "target-in-use", "grants on the target have files: " + strings.Join(using, ", ") + "; withdraw or revoke them first"}).write(w)
		return
	}
	d := c.d
	d.Cache = gone{d.Cache}
	del := intent.Target{APIVersion: apiVersion, Kind: kindTarget, Namespace: ns, Name: name, Path: pathOf(d.FQDN, pluralTargets, ns, name)}
	out, err := intent.Submit(r.Context(), d, gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, nil, []intent.Target{del}, nil,
		summary("Remove access target "+ns+"/"+name), intent.Author(c.who.email), gitwrite.ViaAPI, f.sha, nil)
	if err != nil {
		intent.WriteAccessRefusal(w, err)
		return
	}
	submitted(w, out, map[string]any{"target": nil})
}

// grantsOn names the grants on target ns/name that have a file: the primary
// region's grants on it whose file the folder lists, and every listed file
// the region does not hold yet whose targetRef names it.
func (rt *Routes) grantsOn(r *http.Request, c call, ns, name string) ([]string, error) {
	files, err := rt.grantFiles(r, c, ns)
	if err != nil {
		return nil, err
	}
	var out []string
	for path, g := range files {
		if g == nil {
			if g, err = fileGrant(r, c, path); err != nil {
				return nil, err
			}
		}
		if g != nil && g.Spec.TargetRef.Name == name {
			out = append(out, strings.TrimSuffix(path[strings.LastIndex(path, "/")+1:], ".yaml"))
		}
	}
	sort.Strings(out)
	return out, nil
}

// checkReview makes the definition's rule on the review (ACC-202): review mode
// enforce acts on what is typed, so it needs the key strokes recorded. The
// refusal reads the definition's own sentence, and nothing is committed.
func checkReview(p accessv1.TargetPolicy) *refusal {
	if p.Review.Mode == accessv1.ReviewEnforce && !p.Recording.Keystrokes {
		return &refusal{http.StatusUnprocessableEntity, "schema-invalid", "spec.policy.review.mode enforce needs spec.policy.recording.keystrokes true"}
	}
	return nil
}
