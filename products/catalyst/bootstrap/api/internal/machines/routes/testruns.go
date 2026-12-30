package routes

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
)

// The test run routes (INF-520). A session of an Organization, its agents
// included, asks for a test of one of its own TestScopes and for nothing else:
// the request makes a MachineRun of kind test that waits for an approver of
// the scope. Approving and cancelling the run are a sovereign-admin's, as for
// a patch run, and the kill of the scope (Kill) stops it.

// organizationLabels are the namespace labels that name the Organization a
// namespace belongs to; the first one set decides, as for a grant of access.
var organizationLabels = []string{"catalyst.openova.io/organization", "openova.io/organization"}

// kindNamespace is the informer cache's kind of the namespaces.
const kindNamespace = "namespace"

// TestRunRequest is the body of the request of a test run: the TestScope, as
// <namespace>/<name>, and why. Everything else the run holds comes from the
// scope.
type TestRunRequest struct {
	Scope  string `json:"scope"`
	Reason string `json:"reason,omitempty"`
}

// check returns the scope's namespace and name, or why the request is no
// request of a test run.
func (in *TestRunRequest) check() (namespace, name, msg string) {
	namespace, name, ok := strings.Cut(in.Scope, "/")
	if !ok || len(validation.IsDNS1123Label(namespace)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		return "", "", fmt.Sprintf("scope: %q is not the <namespace>/<name> of a TestScope", in.Scope)
	}
	if len(in.Reason) > maxReason {
		return "", "", fmt.Sprintf("reason: at most %d characters", maxReason)
	}
	return namespace, name, ""
}

// TestRunAnswer is the answer of a test run route. Approvers and Approved
// are absent when the route did not read the run's scope: a value it did not
// read is never reported as false.
type TestRunAnswer struct {
	Namespace       string   `json:"namespace"`
	Name            string   `json:"name"`
	Scope           string   `json:"scope"`
	Phase           string   `json:"phase,omitempty"`
	Approvers       []string `json:"approvers,omitempty"`
	Approved        *bool    `json:"approved,omitempty"`
	CancelRequested bool     `json:"cancelRequested"`
}

// testAnswer is the TestRunAnswer of a run under its scope (nil when unread).
func testAnswer(run *v1alpha1.MachineRun, s *v1alpha1.TestScope) TestRunAnswer {
	a := TestRunAnswer{Namespace: run.Namespace, Name: run.Name, Scope: run.Namespace + "/" + run.Spec.PolicyRef.Name,
		Phase: run.Status.Phase, CancelRequested: run.Spec.CancelRequested}
	if s != nil {
		a.Approvers = s.Spec.Approvers
		a.Approved = new(operations.Approved(run, &v1alpha1.ApprovalRule{Required: true, Approvers: s.Spec.Approvers}))
	}
	return a
}

// home is the cluster of a route whose path names none: the one the
// Sovereign registered for itself (sovereign-<fqdn>), else the first (the
// only one on a single cluster).
func home(clusters []string) string {
	for _, c := range clusters {
		if strings.HasPrefix(c, "sovereign-") {
			return c
		}
	}
	return clusters[0]
}

// belongs reports whether the cache holds the namespace labelled with the
// Organization; a namespace it does not hold belongs to none.
func belongs(namespaces []*unstructured.Unstructured, namespace, org string) bool {
	u := find(namespaces, "", namespace)
	if u == nil {
		return false
	}
	labels := u.GetLabels()
	for _, k := range organizationLabels {
		if v := strings.TrimSpace(labels[k]); v != "" {
			return strings.EqualFold(v, org)
		}
	}
	return false
}

// scopeBars is why a run of the scope cannot start now, in the order the
// controller checks it; code 0 when nothing bars it.
func scopeBars(s *v1alpha1.TestScope, now time.Time) refusal {
	id := s.Namespace + "/" + s.Name
	_, killed, _ := operations.KillState(s, now)
	switch {
	case !s.Spec.Enabled:
		return refusal{http.StatusConflict, operations.MessageScopeDisabled, "the TestScope " + id + " is switched off"}
	case killed:
		return refusal{http.StatusConflict, operations.MessageScopeKilled, "the TestScope " + id + " is killed until a sovereign-admin re-arms it"}
	case !now.Before(s.Spec.ExpiresAt.Time):
		return refusal{http.StatusConflict, operations.MessageScopeExpired, "the TestScope " + id + " expired at " + s.Spec.ExpiresAt.UTC().Format(time.RFC3339)}
	}
	if err := operations.CheckTestScope(s); err != nil {
		return refusal{http.StatusUnprocessableEntity, operations.MessageScopeInvalid, "the TestScope " + id + ": " + err.Error()}
	}
	return refusal{}
}

// testRunName is the name of a requested test run: test- and 16 hex digits of
// the scope, who asks and when, so two requests never meet on one name.
func testRunName(namespace, scope, actor string, now time.Time) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{namespace, scope, actor, fmt.Sprint(now.UnixNano())}, "|")))
	return "test-" + hex.EncodeToString(sum[:8])
}

// RequestTest makes a MachineRun of kind test under a TestScope, requested by
// the session's e-mail address; it waits for an approver of the scope. A
// session of an Organization asks only for a scope in a namespace of its own
// Organization: another Organization's scope is answered exactly as one that
// does not exist. A sovereign-admin of tier admin or owner asks for any.
func (rt *Runs) RequestTest(w http.ResponseWriter, r *http.Request) {
	claims, ok := signedIn(w, r)
	if !ok {
		return
	}
	org, kinds := "", []string(nil)
	if auth.ClaimsAreOrgScoped(claims) {
		if org = strings.TrimSpace(claims.Org); org == "" {
			refuse(w, http.StatusForbidden, "forbidden", "a session of an Organization that names none asks for no test run")
			return
		}
		kinds = []string{kindNamespace}
	} else if !decisions.Approver(claims) {
		refuse(w, http.StatusForbidden, "forbidden", "a test run is asked for by a session of the Organization of the TestScope, or by a sovereign-admin of tier admin or owner")
		return
	}
	var in TestRunRequest
	if err := decodeStrict(w, r, &in); err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", err.Error())
		return
	}
	namespace, name, msg := in.check()
	if msg != "" {
		refuse(w, http.StatusBadRequest, "invalid-body", msg)
		return
	}
	c, ok := rt.gather(w, strings.TrimSpace(claims.Email), home, kinds...)
	if !ok {
		return
	}
	unknown := func() {
		refuse(w, http.StatusNotFound, operations.MessageScopeMissing, fmt.Sprintf("no TestScope %s/%s", namespace, name))
	}
	if org != "" && !belongs(c.items[kindNamespace], namespace, org) {
		unknown()
		return
	}
	ctx := r.Context()
	u, err := c.dyn.Resource(testScopes).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		unknown()
		return
	}
	if err != nil {
		rt.scopeRefuse(w, "the TestScope "+namespace+"/"+name, err)
		return
	}
	s, err := v1alpha1.TestScopeFromUnstructured(u)
	if err != nil {
		refuse(w, http.StatusUnprocessableEntity, operations.MessageScopeInvalid, fmt.Sprintf("the TestScope %s/%s cannot be read: %v", namespace, name, err))
		return
	}
	now := rt.now()
	if no := scopeBars(s, now); no.code != 0 {
		refuse(w, no.code, no.errCode, no.text)
		return
	}
	run := &v1alpha1.MachineRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: testRunName(namespace, name, c.actor, now)},
		Spec: v1alpha1.MachineRunSpec{
			Kind:        v1alpha1.RunKindTest,
			PolicyRef:   v1alpha1.PolicyRef{Kind: v1alpha1.TestScopeKind.Kind, Name: name},
			RequestedBy: c.actor,
			Reason:      strings.TrimSpace(in.Reason),
		},
	}
	rt.create(w, r, c, run, testAnswer(run, s))
}

// testEnded is why a test run takes no approval or cancellation any more:
// it has ended, or was killed; code 0 when it has not.
func testEnded(run *v1alpha1.MachineRun) refusal {
	if finished(run.Status.Phase) || run.Status.Phase == v1alpha1.RunKilled {
		return refusal{http.StatusConflict, "run-finished", fmt.Sprintf("the run %s/%s has finished (%s)", run.Namespace, run.Name, run.Status.Phase)}
	}
	return refusal{}
}

// ApproveTest adds the session's approval to a test run that waits for one.
// Only a sovereign-admin of tier admin or owner approves, never the one who
// asked, and only one the run's TestScope names among its approvers; a run
// that has ended, started or is being cancelled, or whose scope bars it,
// takes no approval, and an approval already given is answered without a
// write.
func (rt *Runs) ApproveTest(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok {
		return
	}
	u, run, ok := rt.liveOf(w, r, c, v1alpha1.RunKindTest)
	if !ok {
		return
	}
	no := testEnded(run)
	switch {
	case no.code != 0:
	case run.Status.StartedAt != nil:
		no = refusal{http.StatusConflict, "run-started", fmt.Sprintf("the run %s/%s has started; an approval no longer changes it", run.Namespace, run.Name)}
	case run.Spec.CancelRequested:
		no = refusal{http.StatusConflict, "run-cancelled", fmt.Sprintf("the cancellation of the run %s/%s was asked for; an approval no longer changes it", run.Namespace, run.Name)}
	case strings.EqualFold(c.actor, strings.TrimSpace(run.Spec.RequestedBy)):
		no = refusal{http.StatusForbidden, "self-approval", "the one who asked for a run does not approve it"}
	}
	if no.code != 0 {
		refuse(w, no.code, no.errCode, no.text)
		return
	}
	ctx := r.Context()
	what := "the TestScope " + run.Namespace + "/" + run.Spec.PolicyRef.Name
	su, err := c.dyn.Resource(testScopes).Namespace(run.Namespace).Get(ctx, run.Spec.PolicyRef.Name, metav1.GetOptions{})
	if err != nil {
		rt.scopeRefuse(w, what, err)
		return
	}
	s, err := v1alpha1.TestScopeFromUnstructured(su)
	if err != nil {
		refuse(w, http.StatusUnprocessableEntity, operations.MessageScopeInvalid, what+" cannot be read: "+err.Error())
		return
	}
	if no := scopeBars(s, rt.now()); no.code != 0 {
		refuse(w, no.code, no.errCode, no.text)
		return
	}
	if !slices.ContainsFunc(s.Spec.Approvers, func(a string) bool { return strings.EqualFold(c.actor, strings.TrimSpace(a)) }) {
		refuse(w, http.StatusForbidden, "not-an-approver", fmt.Sprintf("%s does not name %s among its approvers", what, c.actor))
		return
	}
	if slices.ContainsFunc(run.Spec.Approvals, func(a v1alpha1.Approval) bool { return strings.EqualFold(c.actor, strings.TrimSpace(a.By)) }) {
		writeJSON(w, http.StatusOK, testAnswer(run, s))
		return
	}
	if len(run.Spec.Approvals) >= maxApprovals {
		refuse(w, http.StatusConflict, "approvals-full", fmt.Sprintf("the run %s/%s holds %d approvals, the most it may", run.Namespace, run.Name, maxApprovals))
		return
	}
	at := metav1.NewTime(rt.now().UTC().Truncate(time.Second))
	approvals, _, _ := unstructured.NestedSlice(u.Object, "spec", "approvals")
	approvals = append(approvals, map[string]any{"by": c.actor, "at": at.Format(time.RFC3339)})
	if err := unstructured.SetNestedSlice(u.Object, approvals, "spec", "approvals"); err != nil {
		refuse(w, http.StatusInternalServerError, "encode-failed", err.Error())
		return
	}
	if !rt.write(w, r, c, u, "approve") {
		return
	}
	run.Spec.Approvals = append(run.Spec.Approvals, v1alpha1.Approval{By: c.actor, At: at})
	writeJSON(w, http.StatusOK, testAnswer(run, s))
}

// CancelTest asks the controller to stop a test run. Only a sovereign-admin
// of tier admin or owner cancels; a run that has ended or was killed is
// refused, and a cancellation already asked for is answered without a write.
// It needs only the run, so the answer leaves out the scope's approvers.
func (rt *Runs) CancelTest(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok {
		return
	}
	u, run, ok := rt.liveOf(w, r, c, v1alpha1.RunKindTest)
	if !ok {
		return
	}
	if no := testEnded(run); no.code != 0 {
		refuse(w, no.code, no.errCode, no.text)
		return
	}
	if !run.Spec.CancelRequested {
		if err := unstructured.SetNestedField(u.Object, true, "spec", "cancelRequested"); err != nil {
			refuse(w, http.StatusInternalServerError, "encode-failed", err.Error())
			return
		}
		if !rt.write(w, r, c, u, "cancel") {
			return
		}
		run.Spec.CancelRequested = true
	}
	writeJSON(w, http.StatusOK, testAnswer(run, nil))
}
