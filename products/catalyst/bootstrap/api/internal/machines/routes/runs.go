package routes

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
)

// OperationMachineRun is the operation the run routes' writes are recorded
// under (rule 3 of the cluster-write rule, audit type operation-machine-run):
// a MachineRun is the request of a sovereign-admin and the machine
// operations controller carries it, so no Git file owns it.
const OperationMachineRun = "machine-run"

// The limits of the MachineRun definition the routes check before they write,
// so a refusal names the field instead of the API server's message.
const (
	maxRing      = 63
	maxReason    = 1024
	maxTargets   = 1000
	maxTarget    = 317
	maxApprovals = 20
)

// targetPattern is the pattern of one entry of spec.targets: <namespace>/<name>.
var targetPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-.a-z0-9]*[a-z0-9])?$`)

// machineRuns is the resource of the MachineRuns the routes write.
var machineRuns = v1alpha1.GroupVersion.WithResource("machineruns")

// Runs serves the routes that request, approve and cancel a patch run: a
// MachineRun of kind patch that names a PatchPolicy. The policy, its
// maintenance window and the machines are read from the informer cache; the
// run is read and written on the cluster, so an approval or a cancellation
// never acts on a stale copy. Every write is recorded in the audit stream
// before it is made, and not made when the stream does not take the record.
type Runs struct {
	Bus      *audit.Bus
	FQDN     string
	Clusters func() []string
	IsChild  func(id string) bool // nil: this Sovereign has no child
	List     func(cluster, kind string) ([]*unstructured.Unstructured, error)
	Synced   func(cluster, kind string) bool
	Dynamic  func(cluster string) (dynamic.Interface, error)
	Now      func() time.Time
	Log      *slog.Logger
}

// call is what the gate of a run route found: who asks, on which cluster,
// and the cached objects of the kinds the route reads.
type call struct {
	actor   string
	cluster string
	dyn     dynamic.Interface
	items   map[string][]*unstructured.Unstructured
}

// begin admits a sovereign-admin of tier admin or owner (a session scoped to
// one Organization is refused, so no Organization reaches another one's
// machines), resolves the cluster of the path and checks that each kind the
// route reads is served and synced. It answers the request and returns false
// when it cannot go on.
func (rt *Runs) begin(w http.ResponseWriter, r *http.Request, kinds ...string) (*call, bool) {
	claims, ok := signedIn(w, r)
	if !ok {
		return nil, false
	}
	if !decisions.Approver(claims) {
		refuse(w, http.StatusForbidden, "forbidden", "a machine run is requested, approved and cancelled by a sovereign-admin of tier admin or owner")
		return nil, false
	}
	return rt.gather(w, strings.TrimSpace(claims.Email), func(clusters []string) string { return rt.cluster(chi.URLParam(r, "id"), clusters) }, kinds...)
}

// gather resolves the cluster pick chooses, checks that each kind the route
// reads is served and synced, and opens the cluster for the actor's call.
func (rt *Runs) gather(w http.ResponseWriter, actor string, pick func([]string) string, kinds ...string) (*call, bool) {
	clusters := rt.Clusters()
	if len(clusters) == 0 {
		w.Header().Set("Retry-After", "5")
		refuse(w, http.StatusServiceUnavailable, "cache-unavailable", "the informer cache holds no cluster")
		return nil, false
	}
	cluster := pick(clusters)
	if !slices.Contains(clusters, cluster) {
		refuse(w, http.StatusNotFound, "cluster-not-found", fmt.Sprintf("no cluster %s is registered", cluster))
		return nil, false
	}
	c := &call{actor: actor, cluster: cluster, items: map[string][]*unstructured.Unstructured{}}
	for _, k := range kinds {
		items, err := rt.List(cluster, k)
		if err != nil {
			refuse(w, http.StatusNotFound, "machines-not-installed", fmt.Sprintf("the machine operations Blueprint does not serve the kind %s on the cluster %s: %v", k, cluster, err))
			return nil, false
		}
		if !rt.Synced(cluster, k) {
			w.Header().Set("Retry-After", "5")
			refuse(w, http.StatusServiceUnavailable, "cache-not-synced", fmt.Sprintf("the informer of the kind %s has not synced on the cluster %s", k, cluster))
			return nil, false
		}
		c.items[k] = items
	}
	dyn, err := rt.Dynamic(cluster)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "cluster-unavailable", fmt.Sprintf("the cluster %s: %v", cluster, err))
		return nil, false
	}
	c.dyn = dyn
	return c, true
}

// cluster is the cluster a path id names. On a Sovereign (FQDN set) an id the
// cache does not hold is its own cluster: the one it registered for itself
// (sovereign-<fqdn>), else the first (the only one on a single cluster). The
// id of a child whose cluster is not registered stays that id: a run asked
// for a child never starts on its parent.
func (rt *Runs) cluster(id string, clusters []string) string {
	if slices.Contains(clusters, id) || rt.FQDN == "" || rt.IsChild != nil && rt.IsChild(id) {
		return id
	}
	return home(clusters)
}

// find is the object of the list with the namespace and name, nil when absent.
func find(items []*unstructured.Unstructured, namespace, name string) *unstructured.Unstructured {
	for _, u := range items {
		if u.GetNamespace() == namespace && u.GetName() == name {
			return u
		}
	}
	return nil
}

// RunRequest is the body of a run request: the policy (in the namespace the
// run is made in) and a ring of it, or the machines (<namespace>/<name>) to
// patch, or both.
type RunRequest struct {
	Namespace string   `json:"namespace"`
	Policy    string   `json:"policy"`
	Ring      string   `json:"ring,omitempty"`
	Targets   []string `json:"targets,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

// check refuses what the MachineRun definition would refuse, and a run that
// names neither a ring nor a machine: a run states what it patches and never
// patches every machine of a policy by saying nothing.
func (in *RunRequest) check() string {
	if errs := validation.IsDNS1123Label(in.Namespace); len(errs) > 0 {
		return "namespace: " + strings.Join(errs, "; ")
	}
	if errs := validation.IsDNS1123Subdomain(in.Policy); len(errs) > 0 {
		return "policy: " + strings.Join(errs, "; ")
	}
	if len(in.Ring) > maxRing {
		return fmt.Sprintf("ring: at most %d characters", maxRing)
	}
	if len(in.Reason) > maxReason {
		return fmt.Sprintf("reason: at most %d characters", maxReason)
	}
	if len(in.Targets) > maxTargets {
		return fmt.Sprintf("targets: at most %d machines", maxTargets)
	}
	seen := map[string]bool{}
	for _, t := range in.Targets {
		if len(t) > maxTarget || !targetPattern.MatchString(t) {
			return fmt.Sprintf("targets: %q is not <namespace>/<name>", t)
		}
		if seen[t] {
			return fmt.Sprintf("targets: %q is named twice", t)
		}
		seen[t] = true
	}
	if in.Ring == "" && len(in.Targets) == 0 {
		return "a run names a ring of the policy or the machines to patch; it never patches every machine of the policy by saying nothing"
	}
	return ""
}

// decodeStrict reads one JSON object of at most maxBody bytes with no field
// the type does not know.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("the body holds more than one JSON value")
	}
	return nil
}

// reach are the namespaces whose machines a policy reaches: those of
// spec.namespaces for a policy in the platform's namespace, else its own.
// CheckPatchPolicy has refused a list that names another namespace on a
// policy anywhere else.
func reach(p *v1alpha1.PatchPolicy) []string {
	if p.Namespace == operations.PlatformNamespace && len(p.Spec.Namespaces) > 0 {
		return p.Spec.Namespaces
	}
	return []string{p.Namespace}
}

// rings are the machines of the cache a policy selects that a patch over SSH
// can reach, keyed <namespace>/<name>, with the ring each is in ("" for
// none): what the controller freezes the run's targets from.
func rings(p *v1alpha1.PatchPolicy, machines []*unstructured.Unstructured) (map[string]string, error) {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.MachineSelector)
	if err != nil {
		return nil, err
	}
	namespaces := reach(p)
	out := map[string]string{}
	for _, u := range machines {
		if !slices.Contains(namespaces, u.GetNamespace()) || !sel.Matches(labels.Set(u.GetLabels())) {
			continue
		}
		m, err := v1alpha1.MachineFromUnstructured(u)
		if err != nil || !operations.SSHEligible(u, m, false) {
			continue
		}
		out[m.Namespace+"/"+m.Name] = operations.RingOf(p.Spec.Rings, m.Labels)
	}
	return out, nil
}

// policy is the PatchPolicy a run names, read from the cache, refused when it
// is missing, suspended or invalid.
func (c *call) policy(namespace, name string) (*v1alpha1.PatchPolicy, refusal) {
	u := find(c.items[k8scache.KindPatchPolicy], namespace, name)
	if u == nil {
		return nil, refusal{http.StatusNotFound, "policy-not-found", fmt.Sprintf("no PatchPolicy %s/%s", namespace, name)}
	}
	p, err := v1alpha1.PatchPolicyFromUnstructured(u)
	if err != nil {
		return nil, refusal{http.StatusUnprocessableEntity, "policy-invalid", fmt.Sprintf("the PatchPolicy %s/%s: %v", namespace, name, err)}
	}
	if p.Spec.Suspended {
		return nil, refusal{http.StatusConflict, "policy-suspended", fmt.Sprintf("the PatchPolicy %s/%s is suspended", namespace, name)}
	}
	if err := operations.CheckPatchPolicy(p); err != nil {
		return nil, refusal{http.StatusUnprocessableEntity, "policy-invalid", fmt.Sprintf("the PatchPolicy %s/%s: %v", namespace, name, err)}
	}
	return p, refusal{}
}

// window is the MaintenanceWindow a policy names, read from the cache,
// refused when it is missing, and when it does not decode or the window and
// patch controllers cannot read it (operations.CheckWindow: an unknown time
// zone, Local or a span that is no time of day), with their reason.
func (c *call) window(p *v1alpha1.PatchPolicy) (*v1alpha1.MaintenanceWindow, refusal) {
	wu := find(c.items[k8scache.KindMaintenanceWindow], p.Namespace, p.Spec.WindowRef.Name)
	if wu == nil {
		return nil, refusal{http.StatusConflict, "window-missing", fmt.Sprintf("the PatchPolicy %s/%s names the MaintenanceWindow %q, which does not exist in %s", p.Namespace, p.Name, p.Spec.WindowRef.Name, p.Namespace)}
	}
	win, err := v1alpha1.MaintenanceWindowFromUnstructured(wu)
	if err == nil {
		err = operations.CheckWindow(win)
	}
	if err != nil {
		return nil, refusal{http.StatusUnprocessableEntity, "window-invalid", fmt.Sprintf("the MaintenanceWindow %s/%s: %v", wu.GetNamespace(), wu.GetName(), err)}
	}
	return win, refusal{}
}

// optional reads the cached objects of kinds an action reports but does not
// need. A kind whose informer has not synced is left unread, and so is one
// the cache does not serve (List fails and returns no object): the answer
// leaves out what it would have said of them, and the action goes on.
func (rt *Runs) optional(c *call, kinds ...string) {
	for _, k := range kinds {
		if rt.Synced(c.cluster, k) {
			c.items[k], _ = rt.List(c.cluster, k)
		}
	}
}

// runPolicy is the PatchPolicy a run names and its MaintenanceWindow, each
// nil when the cache does not hold it, cannot decode it or holds a window the
// controllers cannot read: what an approval or a cancellation reports of the
// run, not a reason to refuse it.
func (c *call) runPolicy(run *v1alpha1.MachineRun) (*v1alpha1.PatchPolicy, *v1alpha1.MaintenanceWindow) {
	// find answers nil for a policy the cache does not hold, and
	// PatchPolicyFromUnstructured refuses nil as it refuses an object
	// that does not decode: either way the run is answered without them.
	pu := find(c.items[k8scache.KindPatchPolicy], run.Namespace, run.Spec.PolicyRef.Name)
	p, err := v1alpha1.PatchPolicyFromUnstructured(pu)
	if err != nil {
		return nil, nil
	}
	win, _ := c.window(p)
	return p, win
}

// targets checks that the machines a run names are ones the policy selects
// for its ring (any ring when it names none), and that a ring it names holds
// a machine. A machine that does not exist, that the policy does not reach or
// select, that no patch over SSH reaches or that is in another ring is
// answered with the same words, so the answer says nothing of a machine the
// policy cannot touch.
func targets(in *RunRequest, p *v1alpha1.PatchPolicy, machines []*unstructured.Unstructured) refusal {
	if in.Ring != "" && !slices.ContainsFunc(p.Spec.Rings, func(r v1alpha1.Ring) bool { return r.Name == in.Ring }) {
		return refusal{http.StatusUnprocessableEntity, "ring-unknown", fmt.Sprintf("the PatchPolicy %s/%s has no ring %s", p.Namespace, p.Name, in.Ring)}
	}
	set, err := rings(p, machines)
	if err != nil {
		return refusal{http.StatusUnprocessableEntity, "policy-invalid", err.Error()}
	}
	in1 := func(k string) bool { return set[k] != "" && (in.Ring == "" || set[k] == in.Ring) }
	for _, t := range in.Targets {
		if !in1(t) {
			return refusal{http.StatusUnprocessableEntity, "outside-policy", fmt.Sprintf("the PatchPolicy %s/%s does not select the machine %s for %s", p.Namespace, p.Name, t, ringWords(in.Ring))}
		}
	}
	if len(in.Targets) == 0 && !slices.ContainsFunc(sortedKeys(set), in1) {
		return refusal{http.StatusUnprocessableEntity, "ring-empty", fmt.Sprintf("the PatchPolicy %s/%s selects no machine a patch can reach for the ring %s", p.Namespace, p.Name, in.Ring)}
	}
	return refusal{}
}

func ringWords(ring string) string {
	if ring == "" {
		return "any of its rings"
	}
	return "the ring " + ring
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// runName is the name of a requested run: patch- and 16 hex digits of what it
// asks, who asks and when, so two requests never meet on one name and the
// name never meets the policy's own runs (<policy>-<26 base32 digits>).
func runName(in *RunRequest, actor string, now time.Time) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{in.Namespace, in.Policy, in.Ring, strings.Join(in.Targets, ","), actor, fmt.Sprint(now.UnixNano())}, "|")))
	return "patch-" + hex.EncodeToString(sum[:8])
}

// RunAnswer is the answer of a run route. ApprovalRequired and Approved are
// absent when the run's policy could not be read, and WindowOpen when its
// window could not be: a value the route did not read is never reported as
// false.
type RunAnswer struct {
	Namespace        string `json:"namespace"`
	Name             string `json:"name"`
	ApprovalRequired *bool  `json:"approvalRequired,omitempty"`
	Approved         *bool  `json:"approved,omitempty"`
	CancelRequested  bool   `json:"cancelRequested"`
	// WindowOpen and NextChange tell when the controller may start the run:
	// it starts targets only while the policy's window is open. NextChange
	// is absent when the window cannot be read or does not change.
	WindowOpen *bool  `json:"windowOpen,omitempty"`
	NextChange string `json:"nextChange,omitempty"`
}

func (rt *Runs) now() time.Time {
	if rt.Now != nil {
		return rt.Now()
	}
	return time.Now()
}

// answer is the RunAnswer of a run under its policy and window (nil when absent).
func (rt *Runs) answer(run *v1alpha1.MachineRun, p *v1alpha1.PatchPolicy, win *v1alpha1.MaintenanceWindow) RunAnswer {
	a := RunAnswer{Namespace: run.Namespace, Name: run.Name, CancelRequested: run.Spec.CancelRequested}
	if p != nil {
		a.ApprovalRequired = new(p.Spec.Approval != nil && p.Spec.Approval.Required)
		a.Approved = new(operations.Approved(run, p.Spec.Approval))
	}
	if win != nil {
		now := rt.now()
		a.WindowOpen = new(operations.IsOpen(win, now))
		if next := operations.NextChange(win, now); !next.IsZero() {
			a.NextChange = next.UTC().Format(time.RFC3339)
		}
	}
	return a
}

// Request makes a MachineRun of kind patch under a PatchPolicy, requested by
// the session's e-mail address. A closed window is no refusal: the controller
// holds the run until the window opens, and the answer says when that is.
func (rt *Runs) Request(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r, k8scache.KindPatchPolicy, k8scache.KindMaintenanceWindow, k8scache.KindMachine)
	if !ok {
		return
	}
	var in RunRequest
	if err := decodeStrict(w, r, &in); err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", err.Error())
		return
	}
	if msg := in.check(); msg != "" {
		refuse(w, http.StatusBadRequest, "invalid-body", msg)
		return
	}
	p, no := c.policy(in.Namespace, in.Policy)
	if no.code != 0 {
		refuse(w, no.code, no.errCode, no.text)
		return
	}
	win, no := c.window(p)
	if no.code != 0 {
		refuse(w, no.code, no.errCode, no.text)
		return
	}
	if no := targets(&in, p, c.items[k8scache.KindMachine]); no.code != 0 {
		refuse(w, no.code, no.errCode, no.text)
		return
	}
	run := &v1alpha1.MachineRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: runName(&in, c.actor, rt.now())},
		Spec: v1alpha1.MachineRunSpec{
			Kind:        v1alpha1.RunKindPatch,
			PolicyRef:   v1alpha1.PolicyRef{Kind: v1alpha1.PatchPolicyKind.Kind, Name: p.Name},
			Targets:     in.Targets,
			RequestedBy: c.actor,
			Reason:      strings.TrimSpace(in.Reason),
			Ring:        in.Ring,
		},
	}
	rt.create(w, r, c, run, rt.answer(run, p, win))
}

// create writes a new MachineRun of any kind under the audit of the operation
// machine-run and answers 201 with the body; it is the one place a run is made.
func (rt *Runs) create(w http.ResponseWriter, r *http.Request, c *call, run *v1alpha1.MachineRun, body any) {
	u, err := v1alpha1.MachineRunToUnstructured(run)
	if err != nil {
		refuse(w, http.StatusInternalServerError, "encode-failed", err.Error())
		return
	}
	unstructured.RemoveNestedField(u.Object, "status")
	finish, allowed := clusterwrite.Operation(w, r, rt.Bus, clusterwrite.Op{Cluster: c.cluster, Name: OperationMachineRun, Target: "request machineruns " + run.Namespace + "/" + run.Name})
	if !allowed {
		return
	}
	ctx := r.Context()
	_, err = c.dyn.Resource(machineRuns).Namespace(run.Namespace).Create(ctx, u, metav1.CreateOptions{})
	finish(ctx, err)
	if err != nil {
		rt.clusterRefuse(w, "the MachineRun "+run.Namespace+"/"+run.Name, err)
		return
	}
	writeJSON(w, http.StatusCreated, body)
}

// live reads the patch run of the path from the cluster; it answers 404 when
// there is none.
func (rt *Runs) live(w http.ResponseWriter, r *http.Request, c *call) (*unstructured.Unstructured, *v1alpha1.MachineRun, bool) {
	return rt.liveOf(w, r, c, v1alpha1.RunKindPatch)
}

// liveOf reads the run of the kind the path names from the cluster; a run of
// another kind is answered 404 like one that does not exist.
func (rt *Runs) liveOf(w http.ResponseWriter, r *http.Request, c *call, kind string) (*unstructured.Unstructured, *v1alpha1.MachineRun, bool) {
	namespace, name := chi.URLParam(r, "namespace"), chi.URLParam(r, "name")
	notFound := func() {
		refuse(w, http.StatusNotFound, "run-not-found", fmt.Sprintf("no %s run %s/%s", kind, namespace, name))
	}
	if len(validation.IsDNS1123Label(namespace)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		notFound()
		return nil, nil, false
	}
	u, err := c.dyn.Resource(machineRuns).Namespace(namespace).Get(r.Context(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		notFound()
		return nil, nil, false
	}
	if err != nil {
		rt.clusterRefuse(w, "the MachineRun "+namespace+"/"+name, err)
		return nil, nil, false
	}
	run, err := v1alpha1.MachineRunFromUnstructured(u)
	if err != nil || run.Spec.Kind != kind {
		notFound()
		return nil, nil, false
	}
	return u, run, true
}

// finished reports whether a patch run has ended.
func finished(phase string) bool {
	return phase == v1alpha1.RunSucceeded || phase == v1alpha1.RunPartiallyFailed || phase == v1alpha1.RunFailed || phase == v1alpha1.RunCancelled
}

// Approve adds the session's approval to a patch run that waits for one. It
// needs only the run: the one who asked for it never approves it, a run that
// has finished, started or is being cancelled takes no approval, and an
// approval already given is answered without a write. The policy is read
// best-effort: when the cache holds it, a policy that requires no approval or
// does not name the session among its approvers refuses; when it does not,
// the approval is written and the controller counts it as operations.Approved
// does, only for a listed approver who is not the requester.
func (rt *Runs) Approve(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok {
		return
	}
	rt.optional(c, k8scache.KindPatchPolicy, k8scache.KindMaintenanceWindow)
	u, run, ok := rt.live(w, r, c)
	if !ok {
		return
	}
	switch {
	case finished(run.Status.Phase):
		refuse(w, http.StatusConflict, "run-finished", fmt.Sprintf("the run %s/%s has finished (%s)", run.Namespace, run.Name, run.Status.Phase))
		return
	case run.Status.StartedAt != nil:
		refuse(w, http.StatusConflict, "run-started", fmt.Sprintf("the run %s/%s has started; an approval no longer changes it", run.Namespace, run.Name))
		return
	case run.Spec.CancelRequested:
		refuse(w, http.StatusConflict, "run-cancelled", fmt.Sprintf("the cancellation of the run %s/%s was asked for; an approval no longer changes it", run.Namespace, run.Name))
		return
	}
	p, win := c.runPolicy(run)
	if p != nil && (p.Spec.Approval == nil || !p.Spec.Approval.Required) {
		refuse(w, http.StatusConflict, "approval-not-required", fmt.Sprintf("the PatchPolicy %s/%s requires no approval", p.Namespace, p.Name))
		return
	}
	if strings.EqualFold(c.actor, strings.TrimSpace(run.Spec.RequestedBy)) {
		refuse(w, http.StatusForbidden, "self-approval", "the one who asked for a run does not approve it")
		return
	}
	if p != nil && !slices.ContainsFunc(p.Spec.Approval.Approvers, func(a string) bool { return strings.EqualFold(c.actor, strings.TrimSpace(a)) }) {
		refuse(w, http.StatusForbidden, "not-an-approver", fmt.Sprintf("the PatchPolicy %s/%s does not name %s among its approvers", p.Namespace, p.Name, c.actor))
		return
	}
	if slices.ContainsFunc(run.Spec.Approvals, func(a v1alpha1.Approval) bool { return strings.EqualFold(c.actor, strings.TrimSpace(a.By)) }) {
		writeJSON(w, http.StatusOK, rt.answer(run, p, win))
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
	writeJSON(w, http.StatusOK, rt.answer(run, p, win))
}

// Cancel asks the controller to stop a patch run: what has not started is
// cancelled and what runs finishes. It needs only the run, so it works when
// the policy's or the window's informer is not served or not synced. A
// cancellation already asked for is answered without a write. The answer
// reports the run's policy and window as the cache holds them, and leaves out
// what it cannot read.
func (rt *Runs) Cancel(w http.ResponseWriter, r *http.Request) {
	c, ok := rt.begin(w, r)
	if !ok {
		return
	}
	rt.optional(c, k8scache.KindPatchPolicy, k8scache.KindMaintenanceWindow)
	u, run, ok := rt.live(w, r, c)
	if !ok {
		return
	}
	if finished(run.Status.Phase) {
		refuse(w, http.StatusConflict, "run-finished", fmt.Sprintf("the run %s/%s has finished (%s)", run.Namespace, run.Name, run.Status.Phase))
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
	p, win := c.runPolicy(run)
	writeJSON(w, http.StatusOK, rt.answer(run, p, win))
}

// write records the change of a run in the audit stream and updates the run
// as it was read, so a run changed since then is answered 409 and not
// overwritten. It answers the request and returns false when it fails.
func (rt *Runs) write(w http.ResponseWriter, r *http.Request, c *call, u *unstructured.Unstructured, verb string) bool {
	finish, allowed := clusterwrite.Operation(w, r, rt.Bus, clusterwrite.Op{Cluster: c.cluster, Name: OperationMachineRun, Target: verb + " machineruns " + u.GetNamespace() + "/" + u.GetName()})
	if !allowed {
		return false
	}
	ctx := r.Context()
	_, err := c.dyn.Resource(machineRuns).Namespace(u.GetNamespace()).Update(ctx, u, metav1.UpdateOptions{})
	finish(ctx, err)
	if err != nil {
		rt.clusterRefuse(w, "the MachineRun "+u.GetNamespace()+"/"+u.GetName(), err)
		return false
	}
	return true
}

// clusterRefuse answers a failed read or write of a run on the cluster.
func (rt *Runs) clusterRefuse(w http.ResponseWriter, what string, err error) {
	switch {
	case apierrors.IsAlreadyExists(err):
		refuse(w, http.StatusConflict, "run-exists", what+" exists; send the request again")
	case apierrors.IsConflict(err):
		refuse(w, http.StatusConflict, "conflict", what+" changed since it was read; send the request again")
	case apierrors.IsInvalid(err):
		refuse(w, http.StatusUnprocessableEntity, "run-invalid", what+": "+err.Error())
	case apierrors.IsNotFound(err):
		refuse(w, http.StatusNotFound, "run-not-found", what+": "+err.Error())
	case apierrors.IsForbidden(err):
		refuse(w, http.StatusForbidden, "cluster-forbidden", what+": the cluster does not let the platform's service account do this: "+err.Error())
	default:
		if rt.Log != nil {
			rt.Log.Warn("machine run routes: the cluster refused a call", "what", what, "err", err)
		}
		refuse(w, http.StatusBadGateway, "cluster-failed", what+": "+err.Error())
	}
}
