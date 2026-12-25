package migration

import (
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// cutoverOrLater are the machine phases from Fencing on: the cutover of the
// machine has begun, so its cutover time is fixed and it cannot be canceled.
var cutoverOrLater = map[string]bool{
	"Fencing": true, "FinalSync": true, "Converting": true, "Landing": true, "Validating": true,
	"Landed": true, "Accepted": true, "RollingBack": true, "RolledBack": true,
}

const maxReason = 200

// machinePhases returns the identifier and the phase of each machine of the
// migration's status; nil when the informer cache does not hold it.
func machinePhases(live *unstructured.Unstructured) map[string]string {
	if live == nil {
		return nil
	}
	vms, _, _ := unstructured.NestedSlice(live.Object, "status", "vms")
	out := map[string]string{}
	for _, v := range vms {
		m, _ := v.(map[string]any)
		id, _ := m["id"].(string)
		phase, _ := m["phase"].(string)
		if id != "" {
			out[id] = phase
		}
	}
	return out
}

// inPhases returns, sorted, the machines of phases whose phase is in set.
func inPhases(phases map[string]string, set map[string]bool) []string {
	var out []string
	for id, p := range phases {
		if set[p] {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// planMachines returns the machine identifiers of the plan's spec.
func planMachines(plan *unstructured.Unstructured) map[string]bool {
	vms, _, _ := unstructured.NestedSlice(plan.Object, "spec", "vms")
	out := map[string]bool{}
	for _, v := range vms {
		m, _ := v.(map[string]any)
		if id, _ := m["id"].(string); id != "" {
			out[id] = true
		}
	}
	return out
}

// outside returns, sorted, the identifiers of ids that are not in set.
func outside(ids []string, set map[string]bool) []string {
	var out []string
	for _, id := range ids {
		if !set[id] {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// refuseMachines answers code with errCode, detail and the machines vms.
func refuseMachines(w http.ResponseWriter, code int, errCode, detail string, vms []string) {
	writeJSON(w, code, map[string]any{"error": errCode, "detail": detail, "vms": vms})
}

// planFile reads plan name, or answers 404 plan-not-found.
func planFile(w http.ResponseWriter, r *http.Request, d intent.Deps, name string) (*unstructured.Unstructured, bool) {
	plan, _, err := readFile(r, d, Path(d.FQDN, migrationPlan, name))
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		refuse(w, http.StatusNotFound, "plan-not-found", "no MigrationPlan "+name+" is in Git")
		return nil, false
	case err != nil:
		intent.WriteRefusal(w, err)
		return nil, false
	}
	return plan, true
}

// waveFile reports whether the file of wave name is in Git, or answers 404
// wave-not-found: the controller holds the cutover of a Migration whose wave
// does not exist.
func waveFile(w http.ResponseWriter, r *http.Request, d intent.Deps, name string) bool {
	_, _, err := readFile(r, d, Path(d.FQDN, migrationWave, name))
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		refuse(w, http.StatusNotFound, "wave-not-found", "no MigrationWave "+name+" is in Git")
		return false
	case err != nil:
		intent.WriteRefusal(w, err)
		return false
	}
	return true
}

// planRefused reports whether the informer cache holds plan name with its
// condition Ready False: its validation refused it, so a migration of it
// would only wait. A plan the cache does not hold, or holds still being
// validated, is not refused: the controller makes the machines wait.
func planRefused(d intent.Deps, name string) (string, bool) {
	live := d.Cache.Get(d.ClusterID, strings.ToLower(migrationPlan.Name), Namespace, name)
	if live == nil {
		return "", false
	}
	conds, _, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == "Ready" && m["status"] == "False" {
			msg, _ := m["message"].(string)
			return msg, true
		}
	}
	return "", false
}

type startBody struct {
	Name      string   `json:"name"`
	VMs       []string `json:"vms,omitempty"`
	Cutover   string   `json:"cutover,omitempty"`
	Rehearsal bool     `json:"rehearsal,omitempty"`
	Wave      string   `json:"wave,omitempty"`
}

// Start creates Migration body.name of plan name, for the machines body.vms
// (all of the plan when absent), with the cutover time body.cutover when set,
// as a rehearsal when body.rehearsal, in MigrationWave body.wave when set. It
// answers 422 invalid-wave when body.wave is not a DNS-1123 label, 404
// plan-not-found, 404 wave-not-found when no file of the wave is in Git, 422
// vm-not-in-plan with the machines the plan does not hold, 422
// plan-not-ready when the plan's validation refused it, and 409 conflict
// when the migration exists.
func (rt *Route) Start(w http.ResponseWriter, r *http.Request) {
	c, ok := admin(w, r)
	if !ok {
		return
	}
	plan, ok := objectName(w, r)
	if !ok {
		return
	}
	var in startBody
	if !readBody(w, r, &in) {
		return
	}
	if errs := validation.IsDNS1123Label(in.Name); len(errs) > 0 {
		refuse(w, http.StatusUnprocessableEntity, "invalid-name", "the name "+in.Name+" is not a DNS-1123 label: "+strings.Join(errs, "; "))
		return
	}
	if in.Wave != "" {
		if errs := validation.IsDNS1123Label(in.Wave); len(errs) > 0 {
			refuse(w, http.StatusUnprocessableEntity, "invalid-wave", "the wave "+in.Wave+" is not a DNS-1123 label: "+strings.Join(errs, "; "))
			return
		}
	}
	d, ok := rt.deps(w)
	if !ok {
		return
	}
	p, ok := planFile(w, r, d, plan)
	if !ok {
		return
	}
	if in.Wave != "" && !waveFile(w, r, d, in.Wave) {
		return
	}
	if missing := outside(in.VMs, planMachines(p)); len(missing) > 0 {
		refuseMachines(w, http.StatusUnprocessableEntity, "vm-not-in-plan", "the plan "+plan+" holds no machine "+strings.Join(missing, ", "), missing)
		return
	}
	if msg, refused := planRefused(d, plan); refused {
		refuse(w, http.StatusUnprocessableEntity, "plan-not-ready", "the plan "+plan+" is not ready: "+msg)
		return
	}
	spec := map[string]any{"plan": plan}
	if len(in.VMs) > 0 {
		vms := make([]any, 0, len(in.VMs))
		for _, v := range in.VMs {
			vms = append(vms, v)
		}
		spec["vms"] = vms
	}
	if in.Cutover != "" {
		if _, err := time.Parse(time.RFC3339, in.Cutover); err != nil {
			refuse(w, http.StatusUnprocessableEntity, "invalid-cutover", "cutover must be an RFC 3339 time, as 2026-12-05T21:00:00Z")
			return
		}
		spec["cutover"] = in.Cutover
	}
	if in.Rehearsal {
		spec["rehearsal"] = true
	}
	if in.Wave != "" {
		spec["wave"] = in.Wave
	}
	obj := newObject(migrationRun, in.Name, c.Email, spec)
	if !ruled(w, obj, nil) {
		return
	}
	rt.commit(w, r, d, c, []*unstructured.Unstructured{obj}, nil, "migration: start Migration "+in.Name+" of "+plan, gitwrite.AbsentSHA)
}

// run is a migration an action changes: its file, the blob SHA read and the
// object of the informer cache (nil when the cache does not hold it).
type run struct {
	d    intent.Deps
	obj  *unstructured.Unstructured
	live *unstructured.Unstructured
}

// act decodes the body into in (nil: no body), reads migration {name},
// checks If-Match, lets edit change the file or answer, and commits the
// change on the blob it read, so a file changed in between is a 409.
func (rt *Route) act(w http.ResponseWriter, r *http.Request, verb string, in any, edit func(w http.ResponseWriter, m *run) bool) {
	c, ok := admin(w, r)
	if !ok {
		return
	}
	name, ok := objectName(w, r)
	if !ok {
		return
	}
	if in != nil && !readBody(w, r, in) {
		return
	}
	d, ok := rt.deps(w)
	if !ok {
		return
	}
	p := Path(d.FQDN, migrationRun, name)
	obj, sha, err := readFile(r, d, p)
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		refuse(w, http.StatusNotFound, "migration-not-found", "no Migration "+name+" is in Git")
		return
	case err != nil:
		intent.WriteRefusal(w, err)
		return
	}
	if m := ifMatch(r); m != "" && m != sha {
		intent.WriteRefusal(w, &gitwrite.ConflictError{Path: p, Want: m, Current: sha})
		return
	}
	old := obj.DeepCopy()
	m := &run{d: d, obj: obj, live: d.Cache.Get(d.ClusterID, strings.ToLower(migrationRun.Name), Namespace, name)}
	if !edit(w, m) || !ruled(w, obj, old) {
		return
	}
	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[RequestedBy] = c.Email
	obj.SetAnnotations(ann)
	rt.commit(w, r, d, c, []*unstructured.Unstructured{obj}, nil, "migration: "+verb+" Migration "+name, sha)
}

// Cutover sets the cutover time of the migration to body.at, an RFC 3339
// time, or removes it when body.at is null. It answers 409
// already-cutting-over with the machines whose cutover has begun.
func (rt *Route) Cutover(w http.ResponseWriter, r *http.Request) {
	in := map[string]any{}
	rt.act(w, r, "set the cutover of", &in, func(w http.ResponseWriter, m *run) bool {
		at, present := in["at"]
		s, isString := at.(string)
		switch {
		case !present || (at != nil && !isString):
			refuse(w, http.StatusUnprocessableEntity, "invalid-cutover", `the body is {"at": an RFC 3339 time, or null to remove the cutover time}`)
			return false
		case isString:
			if _, err := time.Parse(time.RFC3339, s); err != nil {
				refuse(w, http.StatusUnprocessableEntity, "invalid-cutover", "at must be an RFC 3339 time, as 2026-12-05T21:00:00Z")
				return false
			}
		}
		if begun := inPhases(machinePhases(m.live), cutoverOrLater); len(begun) > 0 {
			refuseMachines(w, http.StatusConflict, "already-cutting-over", "the cutover of machine "+strings.Join(begun, ", ")+" has begun; its time cannot change", begun)
			return false
		}
		if isString {
			return edited(w, unstructured.SetNestedField(m.obj.Object, s, "spec", "cutover"))
		}
		unstructured.RemoveNestedField(m.obj.Object, "spec", "cutover")
		return true
	})
}

// Accept sets accept, which ends the right to roll back. It answers 409
// rehearsal for a rehearsal, 409 rollback-requested when the rollback of the
// migration is requested, and 409 not-landed with the machines that have
// not landed when the informer cache does not show every machine Landed,
// Accepted or Canceled with at least one landed.
func (rt *Route) Accept(w http.ResponseWriter, r *http.Request) {
	rt.act(w, r, "accept", nil, func(w http.ResponseWriter, m *run) bool {
		if rehearsal, _, _ := unstructured.NestedBool(m.obj.Object, "spec", "rehearsal"); rehearsal {
			refuse(w, http.StatusConflict, "rehearsal", "a rehearsal is never accepted; start a migration that is not a rehearsal")
			return false
		}
		if requested, _, _ := unstructured.NestedBool(m.obj.Object, "spec", "rollback", "requested"); requested {
			refuse(w, http.StatusConflict, "rollback-requested", "the rollback of the migration is requested; it can no longer be accepted")
			return false
		}
		phases := machinePhases(m.live)
		var waiting []string
		landed := 0
		for id, p := range phases {
			switch p {
			case "Landed", "Accepted":
				landed++
			case "Canceled":
			default:
				waiting = append(waiting, id)
			}
		}
		sort.Strings(waiting)
		if len(waiting) > 0 || landed == 0 {
			refuseMachines(w, http.StatusConflict, "not-landed", "a migration is accepted when every machine has landed or was canceled and one has landed", waiting)
			return false
		}
		return edited(w, unstructured.SetNestedField(m.obj.Object, true, "spec", "accept"))
	})
}

// Rollback requests the rollback of the migration for body.reason, 1 to 200
// characters. It answers 409 already-accepted once the migration is accepted.
func (rt *Route) Rollback(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Reason string `json:"reason"`
	}
	rt.act(w, r, "roll back", &in, func(w http.ResponseWriter, m *run) bool {
		reason := strings.TrimSpace(in.Reason)
		if reason == "" || len([]rune(reason)) > maxReason {
			refuse(w, http.StatusUnprocessableEntity, "invalid-reason", "reason says why, in 1 to 200 characters")
			return false
		}
		accepted, _, _ := unstructured.NestedBool(m.obj.Object, "spec", "accept")
		if phase, _, _ := unstructured.NestedString(objectOrEmpty(m.live), "status", "phase"); phase == "Accepted" {
			accepted = true
		}
		if len(inPhases(machinePhases(m.live), map[string]bool{"Accepted": true})) > 0 {
			accepted = true
		}
		if accepted {
			refuse(w, http.StatusConflict, "already-accepted", "the migration is accepted; it can no longer be rolled back")
			return false
		}
		return edited(w, unstructured.SetNestedMap(m.obj.Object, map[string]any{"requested": true, "reason": reason}, "spec", "rollback"))
	})
}

// Cancel stops the machines body.vms before their cutover begins. It answers
// 422 vm-not-in-migration with the machines the migration does not hold and
// 409 already-cutting-over with those whose cutover has begun.
func (rt *Route) Cancel(w http.ResponseWriter, r *http.Request) {
	var in struct {
		VMs []string `json:"vms"`
	}
	rt.act(w, r, "cancel machines of", &in, func(w http.ResponseWriter, m *run) bool {
		if len(in.VMs) == 0 {
			refuse(w, http.StatusUnprocessableEntity, "invalid-vms", `the body is {"vms": [the machine identifiers to cancel]}`)
			return false
		}
		held, ok := runMachines(w, r, m)
		if !ok {
			return false
		}
		if missing := outside(in.VMs, held); len(missing) > 0 {
			refuseMachines(w, http.StatusUnprocessableEntity, "vm-not-in-migration", "the migration holds no machine "+strings.Join(missing, ", "), missing)
			return false
		}
		phases := machinePhases(m.live)
		var begun []string
		for _, id := range in.VMs {
			if cutoverOrLater[phases[id]] {
				begun = append(begun, id)
			}
		}
		sort.Strings(begun)
		if len(begun) > 0 {
			refuseMachines(w, http.StatusConflict, "already-cutting-over", "the cutover of machine "+strings.Join(begun, ", ")+" has begun; it cannot be canceled", begun)
			return false
		}
		cur, _, _ := unstructured.NestedStringSlice(m.obj.Object, "spec", "cancel")
		seen := map[string]bool{}
		var out []any
		for _, id := range append(cur, in.VMs...) {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		return edited(w, unstructured.SetNestedSlice(m.obj.Object, out, "spec", "cancel"))
	})
}

// runMachines returns the machines of the migration: its spec.vms, or every
// machine of its plan.
func runMachines(w http.ResponseWriter, r *http.Request, m *run) (map[string]bool, bool) {
	if vms, found, _ := unstructured.NestedStringSlice(m.obj.Object, "spec", "vms"); found {
		out := map[string]bool{}
		for _, v := range vms {
			out[v] = true
		}
		return out, true
	}
	name, _, _ := unstructured.NestedString(m.obj.Object, "spec", "plan")
	plan, ok := planFile(w, r, m.d, name)
	if !ok {
		return nil, false
	}
	return planMachines(plan), true
}

// edited reports whether the edit of a file succeeded, or answers 500.
func edited(w http.ResponseWriter, err error) bool {
	if err != nil {
		intent.WriteRefusal(w, err)
		return false
	}
	return true
}

// objectOrEmpty is the content of o, or nil.
func objectOrEmpty(o *unstructured.Unstructured) map[string]any {
	if o == nil {
		return nil
	}
	return o.Object
}
