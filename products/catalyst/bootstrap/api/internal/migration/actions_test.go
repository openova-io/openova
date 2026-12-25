package migration

import (
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// start asks plan to start a migration with body.
func (e *env) start(t *testing.T, plan string, body any) answer {
	t.Helper()
	return e.call(t, adminSession, http.MethodPost, "/api/v1/migration/plans/"+plan+"/migrations", body)
}

// act sends action verb of migration name with body for session c.
func (e *env) act(t *testing.T, c *auth.Claims, name, verb string, body any, hdr ...string) answer {
	t.Helper()
	return e.call(t, c, http.MethodPost, "/api/v1/migration/migrations/"+name+"/"+verb, body, hdr...)
}

// runSpec is the spec of the file of migration name.
func (e *env) runSpec(t *testing.T, name string) map[string]any {
	t.Helper()
	obj, _ := e.file(t, migrationRun, name)
	s, _, _ := unstructured.NestedMap(obj.Object, "spec")
	return s
}

// liveRun puts migration name in the informer cache with status.phase phase
// ("" for none) and the machines given as identifier and phase pairs.
func (e *env) liveRun(name, phase string, machines ...string) {
	o := &unstructured.Unstructured{Object: map[string]any{}}
	o.SetAPIVersion(APIVersion)
	o.SetKind(migrationRun.Name)
	o.SetNamespace(Namespace)
	o.SetName(name)
	status := map[string]any{}
	if phase != "" {
		status["phase"] = phase
	}
	var vms []any
	for i := 0; i+1 < len(machines); i += 2 {
		vms = append(vms, map[string]any{"id": machines[i], "phase": machines[i+1]})
	}
	if vms != nil {
		status["vms"] = vms
	}
	if len(status) > 0 {
		o.Object["status"] = status
	}
	e.cache.set(o)
}

// livePlan puts the plan in the informer cache with condition Ready status.
func (e *env) livePlan(name, status, message string) {
	o := &unstructured.Unstructured{Object: map[string]any{
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status, "message": message}}},
	}}
	o.SetAPIVersion(APIVersion)
	o.SetKind(migrationPlan.Name)
	o.SetNamespace(Namespace)
	o.SetName(name)
	e.cache.set(o)
}

// commits fails the test unless Git holds n commits.
func (e *env) commits(t *testing.T, n int) {
	t.Helper()
	if got := len(e.git.Commits()); got != n {
		t.Fatalf("%d commits, want %d", got, n)
	}
}

// lastSubject fails the test unless the last commit's message starts with s.
func (e *env) lastSubject(t *testing.T, s string) {
	t.Helper()
	c := e.git.Commits()
	if len(c) == 0 || !strings.HasPrefix(c[len(c)-1].Message, s) {
		t.Fatalf("the last commit is not %q: %+v", s, c)
	}
}

func TestStartCreatesAMigrationOfThePlan(t *testing.T) {
	e := newEnv(t)
	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run1"}), http.StatusNotFound, "plan-not-found")
	want(t, e.start(t, "app-tier-1", map[string]any{"name": "Run_1"}), http.StatusUnprocessableEntity, "invalid-name")
	want(t, e.start(t, "app-tier-1", map[string]any{}), http.StatusUnprocessableEntity, "invalid-name")
	want(t, e.start(t, "App_Tier", map[string]any{"name": "run1"}), http.StatusUnprocessableEntity, "invalid-name")
	want(t, e.start(t, "app-tier-1", `{"name": 5}`), http.StatusBadRequest, "invalid-body")
	e.seed(t)
	seeded := len(e.git.Commits())

	a := e.start(t, "app-tier-1", map[string]any{"name": "run1", "vms": []string{"vm-4711", "vm-9", "vm-10"}})
	want(t, a, http.StatusUnprocessableEntity, "vm-not-in-plan")
	if !reflect.DeepEqual(a.body["vms"], []any{"vm-10", "vm-9"}) {
		t.Fatalf("vm-not-in-plan named %v", a.body["vms"])
	}
	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run1", "cutover": "tomorrow"}), http.StatusUnprocessableEntity, "invalid-cutover")
	e.livePlan("app-tier-1", "False", "provider dc1 is not ready")
	a = e.start(t, "app-tier-1", map[string]any{"name": "run1"})
	want(t, a, http.StatusUnprocessableEntity, "plan-not-ready")
	if !strings.Contains(a.body["detail"].(string), "provider dc1 is not ready") {
		t.Fatalf("plan-not-ready does not say why: %s", a.raw)
	}
	e.commits(t, seeded)

	e.livePlan("app-tier-1", "True", "")
	a = e.start(t, "app-tier-1", map[string]any{"name": "run1", "vms": []string{"vm-4711"}, "cutover": "2026-12-05T21:00:00Z", "rehearsal": true})
	want(t, a, http.StatusAccepted, "")
	wantSpec := map[string]any{"plan": "app-tier-1", "vms": []any{"vm-4711"}, "cutover": "2026-12-05T21:00:00Z", "rehearsal": true}
	if got := e.runSpec(t, "run1"); !reflect.DeepEqual(got, wantSpec) {
		t.Fatalf("spec %v, want %v", got, wantSpec)
	}
	obj, _ := e.file(t, migrationRun, "run1")
	if obj.GetAnnotations()[RequestedBy] != testEmail {
		t.Fatalf("annotations %v", obj.GetAnnotations())
	}
	e.lastSubject(t, "migration: start Migration run1 of app-tier-1")

	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run1"}), http.StatusConflict, "conflict")
	e.commits(t, seeded+1)

	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run2"}), http.StatusAccepted, "")
	if got := e.runSpec(t, "run2"); !reflect.DeepEqual(got, map[string]any{"plan": "app-tier-1"}) {
		t.Fatalf("spec of a migration of the whole plan %v", got)
	}
}

// TestStartJoinsTheWave: a Migration started in a wave names it in spec.wave;
// a wave that is no DNS label or is not in Git is refused with no commit,
// since the controller would hold such a Migration for ever.
func TestStartJoinsTheWave(t *testing.T) {
	e := newEnv(t)
	e.seed(t)
	seeded := len(e.git.Commits())
	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run1", "wave": "Wave_2"}), http.StatusUnprocessableEntity, "invalid-wave")
	a := e.start(t, "app-tier-1", map[string]any{"name": "run1", "wave": "vlan210-wave2"})
	want(t, a, http.StatusNotFound, "wave-not-found")
	if !strings.Contains(a.body["detail"].(string), "vlan210-wave2") {
		t.Fatalf("wave-not-found does not name the wave: %s", a.raw)
	}
	e.commits(t, seeded)

	e.put(t, "waves", "vlan210-wave2", "MigrationWave")
	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run1", "wave": "vlan210-wave2"}), http.StatusAccepted, "")
	if got := e.runSpec(t, "run1"); !reflect.DeepEqual(got, map[string]any{"plan": "app-tier-1", "wave": "vlan210-wave2"}) {
		t.Fatalf("spec of a migration in a wave %v", got)
	}
	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run2", "wave": ""}), http.StatusAccepted, "")
	if _, found := e.runSpec(t, "run2")["wave"]; found {
		t.Fatalf("an empty wave set spec.wave: %v", e.runSpec(t, "run2"))
	}
}

// started is an env with the worked example and migration run1 of all the
// plan's machines.
func started(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.seed(t)
	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run1"}), http.StatusAccepted, "")
	return e
}

func TestCutoverSetsAndRemovesTheTime(t *testing.T) {
	e := newEnv(t)
	want(t, e.act(t, adminSession, "run1", "cutover", map[string]any{"at": nil}), http.StatusNotFound, "migration-not-found")
	want(t, e.act(t, adminSession, "Run_1", "cutover", map[string]any{"at": nil}), http.StatusUnprocessableEntity, "invalid-name")
	e = started(t)
	n := len(e.git.Commits())
	for _, body := range []string{`{}`, `{"at": 5}`, `{"at": "bad"}`, `{"at": "2026-12-05"}`} {
		want(t, e.act(t, adminSession, "run1", "cutover", body), http.StatusUnprocessableEntity, "invalid-cutover")
	}
	want(t, e.act(t, adminSession, "run1", "cutover", `[]`), http.StatusBadRequest, "invalid-body")
	want(t, e.act(t, adminSession, "run1", "cutover", map[string]any{"at": nil}, "If-Match", `"0000000000000000000000000000000000000000"`), http.StatusConflict, "conflict")
	e.commits(t, n)

	_, sha := e.file(t, migrationRun, "run1")
	want(t, e.act(t, ownerSession, "run1", "cutover", map[string]any{"at": "2026-12-06T21:00:00Z"}, "If-Match", `"`+sha+`"`), http.StatusAccepted, "")
	obj, _ := e.file(t, migrationRun, "run1")
	if at, _, _ := unstructured.NestedString(obj.Object, "spec", "cutover"); at != "2026-12-06T21:00:00Z" {
		t.Fatalf("spec.cutover is %q", at)
	}
	if got := obj.GetAnnotations()[RequestedBy]; got != ownerSession.Email {
		t.Fatalf("%s is %q, want the e-mail of the last request %s", RequestedBy, got, ownerSession.Email)
	}
	e.lastSubject(t, "migration: set the cutover of Migration run1")

	want(t, e.act(t, adminSession, "run1", "cutover", map[string]any{"at": nil}), http.StatusAccepted, "")
	if _, found := e.runSpec(t, "run1")["cutover"]; found {
		t.Fatalf("spec.cutover is still set after at null: %v", e.runSpec(t, "run1"))
	}

	n = len(e.git.Commits())
	e.liveRun("run1", "Running", "vm-4711", "Fencing", "vm-4712", "Waiting")
	a := e.act(t, adminSession, "run1", "cutover", map[string]any{"at": "2026-12-07T21:00:00Z"})
	want(t, a, http.StatusConflict, "already-cutting-over")
	if !reflect.DeepEqual(a.body["vms"], []any{"vm-4711"}) {
		t.Fatalf("already-cutting-over named %v", a.body["vms"])
	}
	for _, phase := range begunPhases(t) {
		e.liveRun("run1", "Running", "vm-4711", "Waiting", "vm-4712", phase)
		a = e.act(t, adminSession, "run1", "cutover", map[string]any{"at": "2026-12-07T21:00:00Z"})
		want(t, a, http.StatusConflict, "already-cutting-over")
		if !reflect.DeepEqual(a.body["vms"], []any{"vm-4712"}) {
			t.Fatalf("%s: already-cutting-over named %v", phase, a.body["vms"])
		}
	}
	e.commits(t, n)
}

// begunPhases are the nine machine phases from Fencing on, in a fixed order.
func begunPhases(t *testing.T) []string {
	t.Helper()
	want := []string{"Accepted", "Converting", "Fencing", "FinalSync", "Landed", "Landing", "RolledBack", "RollingBack", "Validating"}
	got := make([]string, 0, len(cutoverOrLater))
	for p := range cutoverOrLater {
		got = append(got, p)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the phases from Fencing on are %v, want %v", got, want)
	}
	return got
}

func TestAcceptNeedsEveryMachineLanded(t *testing.T) {
	e := started(t)
	want(t, e.start(t, "app-tier-1", map[string]any{"name": "rehearse", "rehearsal": true}), http.StatusAccepted, "")
	e.liveRun("rehearse", "", "vm-4711", "Landed", "vm-4712", "Landed")
	want(t, e.act(t, adminSession, "rehearse", "accept", nil), http.StatusConflict, "rehearsal")
	n := len(e.git.Commits())

	a := e.act(t, adminSession, "run1", "accept", nil)
	want(t, a, http.StatusConflict, "not-landed")
	e.liveRun("run1", "", "vm-4711", "Landed", "vm-4712", "Converting")
	a = e.act(t, adminSession, "run1", "accept", nil)
	want(t, a, http.StatusConflict, "not-landed")
	if !reflect.DeepEqual(a.body["vms"], []any{"vm-4712"}) {
		t.Fatalf("not-landed named %v", a.body["vms"])
	}
	e.liveRun("run1", "", "vm-4711", "Canceled", "vm-4712", "Canceled")
	want(t, e.act(t, adminSession, "run1", "accept", nil), http.StatusConflict, "not-landed")
	e.commits(t, n)

	e.liveRun("run1", "", "vm-4711", "Landed", "vm-4712", "Canceled")
	want(t, e.act(t, adminSession, "run1", "accept", nil), http.StatusAccepted, "")
	if accept, _, _ := unstructured.NestedBool(e.runSpec(t, "run1"), "accept"); !accept {
		t.Fatalf("spec.accept is not set: %v", e.runSpec(t, "run1"))
	}
	e.lastSubject(t, "migration: accept Migration run1")

	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run2"}), http.StatusAccepted, "")
	e.liveRun("run2", "", "vm-4711", "Accepted", "vm-4712", "Landed")
	want(t, e.act(t, adminSession, "run2", "accept", nil), http.StatusAccepted, "")
	if accept, _, _ := unstructured.NestedBool(e.runSpec(t, "run2"), "accept"); !accept {
		t.Fatalf("spec.accept is not set with one machine Accepted and one Landed: %v", e.runSpec(t, "run2"))
	}
}

func TestRollbackNeedsAReasonAndNoAccept(t *testing.T) {
	e := started(t)
	n := len(e.git.Commits())
	for _, reason := range []string{"", "   ", strings.Repeat("é", maxReason+1)} {
		want(t, e.act(t, adminSession, "run1", "rollback", map[string]any{"reason": reason}), http.StatusUnprocessableEntity, "invalid-reason")
	}
	e.liveRun("run1", "Accepted")
	want(t, e.act(t, adminSession, "run1", "rollback", map[string]any{"reason": "slow"}), http.StatusConflict, "already-accepted")
	e.liveRun("run1", "Running", "vm-4711", "Accepted", "vm-4712", "Landed")
	want(t, e.act(t, adminSession, "run1", "rollback", map[string]any{"reason": "slow"}), http.StatusConflict, "already-accepted")
	e.commits(t, n)

	e.liveRun("run1", "Running", "vm-4711", "Landed", "vm-4712", "Landed")
	long := strings.Repeat("é", maxReason)
	want(t, e.act(t, adminSession, "run1", "rollback", map[string]any{"reason": "  " + long + "  "}), http.StatusAccepted, "")
	if got := e.runSpec(t, "run1")["rollback"]; !reflect.DeepEqual(got, map[string]any{"requested": true, "reason": long}) {
		t.Fatalf("spec.rollback %v", got)
	}
	e.lastSubject(t, "migration: roll back Migration run1")
	n = len(e.git.Commits())
	want(t, e.act(t, adminSession, "run1", "accept", nil), http.StatusConflict, "rollback-requested")
	e.commits(t, n)

	want(t, e.start(t, "app-tier-1", map[string]any{"name": "run2"}), http.StatusAccepted, "")
	e.liveRun("run2", "", "vm-4711", "Landed", "vm-4712", "Landed")
	want(t, e.act(t, adminSession, "run2", "accept", nil), http.StatusAccepted, "")
	e.liveRun("run2", "")
	want(t, e.act(t, adminSession, "run2", "rollback", map[string]any{"reason": "slow"}), http.StatusConflict, "already-accepted")
}

func TestCancelStopsMachinesBeforeTheirCutover(t *testing.T) {
	e := started(t)
	want(t, e.start(t, "app-tier-1", map[string]any{"name": "one", "vms": []string{"vm-4711"}}), http.StatusAccepted, "")
	n := len(e.git.Commits())
	want(t, e.act(t, adminSession, "one", "cancel", map[string]any{}), http.StatusUnprocessableEntity, "invalid-vms")
	a := e.act(t, adminSession, "one", "cancel", map[string]any{"vms": []string{"vm-4712"}})
	want(t, a, http.StatusUnprocessableEntity, "vm-not-in-migration")
	if !reflect.DeepEqual(a.body["vms"], []any{"vm-4712"}) {
		t.Fatalf("vm-not-in-migration named %v", a.body["vms"])
	}
	e.liveRun("run1", "Running", "vm-4711", "FinalSync", "vm-4712", "Waiting")
	a = e.act(t, adminSession, "run1", "cancel", map[string]any{"vms": []string{"vm-4711", "vm-4712"}})
	want(t, a, http.StatusConflict, "already-cutting-over")
	if !reflect.DeepEqual(a.body["vms"], []any{"vm-4711"}) {
		t.Fatalf("already-cutting-over named %v", a.body["vms"])
	}
	for _, phase := range begunPhases(t) {
		e.liveRun("run1", "Running", "vm-4711", "Waiting", "vm-4712", phase)
		a = e.act(t, adminSession, "run1", "cancel", map[string]any{"vms": []string{"vm-4711", "vm-4712"}})
		want(t, a, http.StatusConflict, "already-cutting-over")
		if !reflect.DeepEqual(a.body["vms"], []any{"vm-4712"}) {
			t.Fatalf("%s: already-cutting-over named %v", phase, a.body["vms"])
		}
	}
	e.commits(t, n)
	e.liveRun("run1", "Running", "vm-4711", "FinalSync", "vm-4712", "Waiting")

	want(t, e.act(t, adminSession, "run1", "cancel", map[string]any{"vms": []string{"vm-4712"}}), http.StatusAccepted, "")
	e.lastSubject(t, "migration: cancel machines of Migration run1")
	e.liveRun("run1", "Running", "vm-4711", "Waiting", "vm-4712", "Canceled")
	want(t, e.act(t, adminSession, "run1", "cancel", map[string]any{"vms": []string{"vm-4711", "vm-4712"}}), http.StatusAccepted, "")
	if got := e.runSpec(t, "run1")["cancel"]; !reflect.DeepEqual(got, []any{"vm-4712", "vm-4711"}) {
		t.Fatalf("spec.cancel %v, want each machine once in the order asked", got)
	}

	e.git.Put(intent.OfferRepo, Path(testFQDN, migrationRun, "orphan"), []byte("apiVersion: "+APIVersion+"\nkind: Migration\nmetadata:\n  name: orphan\n  namespace: "+Namespace+"\nspec:\n  plan: removed\n"))
	want(t, e.act(t, adminSession, "orphan", "cancel", map[string]any{"vms": []string{"vm-1"}}), http.StatusNotFound, "plan-not-found")
}
