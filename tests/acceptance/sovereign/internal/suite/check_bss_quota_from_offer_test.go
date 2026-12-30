package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// quotaWorld is the Sovereign check BSS-G04 reads: the console's committed
// offer, and in region a the plan-quota and the Organization the onboarding
// journey created (slug acc-1, package plan.s).
type quotaWorld struct {
	offerCode int
	offerBody []byte

	mu sync.Mutex
	// quotas answers the reads of the ResourceQuota in turn; the last one
	// answers every later read. A nil entry answers quotaErr.
	quotas     []map[string]any
	quotaErr   error
	quotaReads int
	org        map[string]any // nil: region a holds no Organization
	kubectl    []string       // "region verb kind", in order
	offerReads int
}

func quotaNewWorld(t *testing.T, tamper func(m offerMap)) *quotaWorld {
	body, _ := orderPriceOfferBody(t, tamper)
	return &quotaWorld{
		offerCode: http.StatusOK, offerBody: body,
		quotas: []map[string]any{quotaObject("s", "cpu=1 memory=2Gi")},
		org:    quotaOrg("True", "InOffer", "plan s is sold by the committed offer"),
	}
}

func quotaObject(plan, planCap string) map[string]any {
	return map[string]any{"metadata": map[string]any{
		"name": "plan-quota", "namespace": "acc-1",
		"labels":      map[string]any{"openova.io/plan": plan, "openova.io/organization": "acc-1"},
		"annotations": map[string]any{"openova.io/plan-cap": planCap, "openova.io/plan-guaranteed-cpu": "167m"},
	}}
}

func quotaOrg(status, reason, message string) map[string]any {
	conds := []any{map[string]any{"type": "Ready", "status": "True", "reason": "Reconciled"}}
	if status != "" {
		conds = append(conds, map[string]any{"type": "PlanKnown", "status": status, "reason": reason, "message": message})
	}
	return map[string]any{
		"metadata": map[string]any{"name": "acc-1"},
		"spec":     map[string]any{"slug": "acc-1", "planSlug": "s"},
		"status":   map[string]any{"conditions": conds},
	}
}

func (w *quotaWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	rw := httptest.NewRecorder()
	if r.Method+" "+r.URL.Host+r.URL.Path != "GET console.sov.test/api/v1/commerce/offer" {
		rw.WriteHeader(http.StatusNotFound)
		return rw.Result(), nil
	}
	w.mu.Lock()
	w.offerReads++
	w.mu.Unlock()
	rw.WriteHeader(w.offerCode)
	_, _ = rw.Write(w.offerBody)
	return rw.Result(), nil
}

func (w *quotaWorld) run(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.kubectl = append(w.kubectl, r.ID+" "+strings.Join(args[:2], " "))
	switch {
	case len(args) >= 6 && strings.Join(args[:6], " ") == "get resourcequota plan-quota -n acc-1 -o":
		i := w.quotaReads
		if i >= len(w.quotas) {
			i = len(w.quotas) - 1
		}
		w.quotaReads++
		if w.quotas[i] == nil {
			return nil, w.quotaErr
		}
		return json.Marshal(w.quotas[i])
	case strings.Join(args, " ") == "get organizations.orgs.openova.io -o json":
		items := []any{}
		if w.org != nil {
			items = append(items, w.org)
		}
		return json.Marshal(map[string]any{"items": items})
	}
	return nil, errors.New("unexpected kubectl " + strings.Join(args, " "))
}

func (w *quotaWorld) check(res OnboardResult, ran bool, err error) quotaFromOfferCheck {
	return quotaFromOfferCheck{transport: w, kubectl: w.run, wait: 30 * time.Millisecond, every: time.Millisecond,
		onboard: func(context.Context, *CheckContext, StepRecorder) (OnboardResult, bool, error) { return res, ran, err }}
}

var quotaOnboarded = OnboardResult{OrgSlug: "acc-1", Region: "a", PackageSKU: "plan.s"}

func quotaRun(t *testing.T, c quotaFromOfferCheck) (CheckResult, map[string]*Step) {
	t.Helper()
	cc := &CheckContext{Regions: []kube.Region{{ID: "b"}, {ID: "a"}}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: []*Step{priceListD01()}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(quotaFromOfferID, StateExpectedFail)}}, []Check{c}, cc, true)
	steps := map[string]*Step{}
	for _, s := range r.run.Steps {
		if s.Journey == quotaFromOfferID {
			steps[s.ID] = s
		}
	}
	return r.run.Checks[0], steps
}

func TestQuotaFromOfferCheck(t *testing.T) {
	pkg := func(m offerMap, sku string) offerMap {
		for _, p := range m["packages"].([]any) {
			if p.(offerMap)["sku"] == sku {
				return p.(offerMap)
			}
		}
		t.Fatalf("the default offer sells no %s", sku)
		return nil
	}
	shape := func(vcpu, mem any) func(m offerMap) {
		return func(m offerMap) {
			pkg(m, "plan.s")["shape"] = offerMap{"vcpu": vcpu, "memory_gb": mem, "disk_gb": "25"}
		}
	}
	for _, c := range []struct {
		name   string
		tamper func(m offerMap)
		fault  func(w *quotaWorld)
		res    OnboardResult
		want   string            // a part of the reason; "": PASS
		steps  map[string]string // the status of each step recorded
		kubeOK bool              // the check read the cluster
	}{
		{name: "the quota and the condition follow the default offer", res: quotaOnboarded,
			steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Pass, "BSS-G04.3": Pass}, kubeOK: true},
		{name: "a published shape sizes the cap: 3 cores and 6 GB", res: quotaOnboarded, tamper: shape("3", "6"),
			fault: func(w *quotaWorld) { w.quotas = []map[string]any{quotaObject("s", "cpu=3 memory=6Gi")} },
			steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Pass, "BSS-G04.3": Pass}, kubeOK: true},
		{name: "a shape written as JSON numbers is read as their text", res: quotaOnboarded, tamper: shape(2, 4.5),
			fault: func(w *quotaWorld) { w.quotas = []map[string]any{quotaObject("s", "cpu=2 memory=4.5Gi")} },
			steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Pass, "BSS-G04.3": Pass}, kubeOK: true},
		{name: "the quota keeps the old table while the offer sells 3 cores", res: quotaOnboarded, tamper: shape("3", "6"),
			want: `plan cap "cpu=1 memory=2Gi"`, steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Fail, "BSS-G04.3": Pass}, kubeOK: true},
		{name: "the quota carries another plan", res: quotaOnboarded,
			fault: func(w *quotaWorld) { w.quotas = []map[string]any{quotaObject("m", "cpu=1 memory=2Gi")} },
			want:  `plan "m"`, steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Fail, "BSS-G04.3": Pass}, kubeOK: true},
		{name: "the quota has no plan cap", res: quotaOnboarded,
			fault: func(w *quotaWorld) { w.quotas = []map[string]any{quotaObject("s", "")} },
			want:  `plan cap ""`, steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Fail, "BSS-G04.3": Pass}, kubeOK: true},
		{name: "the quota cannot be read", res: quotaOnboarded,
			fault: func(w *quotaWorld) {
				w.quotas, w.quotaErr = []map[string]any{nil}, errors.New(`resourcequotas "plan-quota" not found`)
			},
			want: `not found`, steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Fail, "BSS-G04.3": Pass}, kubeOK: true},
		{name: "the offer is not served", res: quotaOnboarded, fault: func(w *quotaWorld) { w.offerCode = http.StatusServiceUnavailable },
			want: "HTTP 503", steps: map[string]string{"BSS-G04.1": Fail}},
		{name: "the offer does not sell the package bought", res: quotaOnboarded,
			tamper: func(m offerMap) { pkg(m, "plan.s")["sku"] = "plan.small" },
			want:   "does not sell plan.s", steps: map[string]string{"BSS-G04.1": Fail}},
		{name: "the package has no vcpu", res: quotaOnboarded, tamper: shape(nil, "2"),
			want: "shape.vcpu of package plan.s: missing", steps: map[string]string{"BSS-G04.1": Fail}},
		{name: "the package's memory_gb is an empty string", res: quotaOnboarded, tamper: shape("1", ""),
			want: "shape.memory_gb of package plan.s: empty", steps: map[string]string{"BSS-G04.1": Fail}},
		{name: "the package's vcpu is not a quantity", res: quotaOnboarded, tamper: shape(true, "2"),
			want: "shape.vcpu of package plan.s: a quantity is a decimal string or a number, not true", steps: map[string]string{"BSS-G04.1": Fail}},
		{name: "the package has no shape", res: quotaOnboarded, tamper: func(m offerMap) { delete(pkg(m, "plan.s"), "shape") },
			want: "has no shape", steps: map[string]string{"BSS-G04.1": Fail}},
		{name: "the Organization bought no package", res: OnboardResult{OrgSlug: "acc-1", Region: "a"},
			want: "not a package sku", steps: map[string]string{"BSS-G04.1": Fail}},
		{name: "the Organization bought an add-on, not a package", res: OnboardResult{OrgSlug: "acc-1", Region: "a", PackageSKU: "addon.backup"},
			want: `bought "addon.backup", which is not a package sku`, steps: map[string]string{"BSS-G04.1": Fail}},
		{name: "the controller does not know the plan", res: quotaOnboarded,
			fault: func(w *quotaWorld) {
				w.org = quotaOrg("False", "UnknownPlanSlug", "the committed offer sells no plan.s; the quota is that of plan.s")
			},
			want: "PlanKnown False UnknownPlanSlug", steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Pass, "BSS-G04.3": Fail}, kubeOK: true},
		{name: "the plan is known for another reason than the offer", res: quotaOnboarded,
			fault: func(w *quotaWorld) { w.org = quotaOrg("True", "DefaultOffer", "sized by the embedded offer") },
			want:  "PlanKnown True DefaultOffer", steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Pass, "BSS-G04.3": Fail}, kubeOK: true},
		{name: "the condition names the offer but is not true", res: quotaOnboarded,
			fault: func(w *quotaWorld) { w.org = quotaOrg("False", "InOffer", "the committed offer sells plan.s") },
			want:  "PlanKnown False InOffer", steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Pass, "BSS-G04.3": Fail}, kubeOK: true},
		{name: "a controller older than the condition", res: quotaOnboarded, fault: func(w *quotaWorld) { w.org = quotaOrg("", "", "") },
			want: "no condition PlanKnown", steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Pass, "BSS-G04.3": Fail}, kubeOK: true},
		{name: "the region holds no Organization", res: quotaOnboarded, fault: func(w *quotaWorld) { w.org = nil },
			want: "holds no Organization acc-1", steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Pass, "BSS-G04.3": Fail}, kubeOK: true},
		{name: "the journey names a region the run does not have", res: OnboardResult{OrgSlug: "acc-1", Region: "z", PackageSKU: "plan.s"},
			want: `region "z"`, steps: map[string]string{"BSS-G04.1": Pass, "BSS-G04.2": Fail}},
	} {
		w := quotaNewWorld(t, c.tamper)
		if c.fault != nil {
			c.fault(w)
		}
		got, steps := quotaRun(t, w.check(c.res, false, nil))
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if len(steps) != len(c.steps) {
			t.Errorf("%s: recorded %d steps; want %d", c.name, len(steps), len(c.steps))
		}
		for id, status := range c.steps {
			if s := steps[id]; s == nil || s.Status != status {
				t.Errorf("%s: step %s is %v; want %s", c.name, id, s, status)
			}
		}
		if read := len(w.kubectl) > 0; read != c.kubeOK {
			t.Errorf("%s: read the cluster %v (%q); want %v", c.name, read, w.kubectl, c.kubeOK)
		}
		for _, k := range w.kubectl {
			if !strings.HasPrefix(k, "a get ") {
				t.Errorf("%s: kubectl %q; want only reads of region a", c.name, k)
			}
		}
	}
}

// The offer reaches the quota after the controller renders it and Flux
// applies it: step 2 reads again until the quota carries the committed
// offer's cap, and fails only when it never does within the wait.
func TestQuotaFromOfferCheck_QuotaCatchesUp(t *testing.T) {
	w := quotaNewWorld(t, nil)
	stale := quotaObject("s", "cpu=2 memory=4Gi")
	w.quotas = []map[string]any{nil, stale, stale, quotaObject("s", "cpu=1 memory=2Gi")}
	w.quotaErr = errors.New(`resourcequotas "plan-quota" not found`)
	c := w.check(quotaOnboarded, false, nil)
	c.wait = time.Minute
	got, steps := quotaRun(t, c)
	if got.Status != Pass || w.quotaReads != 4 {
		t.Fatalf("%s %q after %d reads of the quota; want PASS after 4", got.Status, got.Reason, w.quotaReads)
	}
	// Every read of the quota is compared with the offer as it is then.
	if w.offerReads != 1+4 {
		t.Errorf("read the offer %d times; want 5 (step 1 and each read of the quota)", w.offerReads)
	}
	ev := steps["BSS-G04.2"].Evidence
	if ev["want_plan_cap"] != "cpu=1 memory=2Gi" || ev["plan_cap"] != "cpu=1 memory=2Gi" || ev["plan"] != "s" {
		t.Errorf("step 2 recorded %v; want the plan cap cpu=1 memory=2Gi of plan s on both sides", ev)
	}
}

// The check needs the Organization of the onboarding journey: when this
// check ran the journey and it failed, the journey recorded the failing step
// and this check records nothing more; when an earlier check ran it and it
// failed, this check fails naming that.
func TestQuotaFromOfferCheck_OnboardingFailed(t *testing.T) {
	failed := errors.New("no mailbox")
	w := quotaNewWorld(t, nil)
	c := w.check(OnboardResult{}, true, failed)
	c.onboard = func(_ context.Context, _ *CheckContext, rec StepRecorder) (OnboardResult, bool, error) {
		rec.Step("BSS-G01.1", "a mailbox", func(Evidence) error { return failed })
		return OnboardResult{}, true, failed
	}
	got, steps := quotaRun(t, c)
	if len(steps) != 1 || steps["BSS-G01.1"] == nil || w.offerReads != 0 || len(w.kubectl) != 0 {
		t.Errorf("ran the journey: recorded %v, %d offer reads, kubectl %q; want only the journey's step", steps, w.offerReads, w.kubectl)
	}
	if got.Status != Fail || got.Reason != "no mailbox" {
		t.Errorf("ran the journey: %s %q; want FAIL no mailbox", got.Status, got.Reason)
	}
	got, _ = quotaRun(t, w.check(OnboardResult{}, false, failed))
	if got.Status == Pass || !strings.Contains(got.Reason, "earlier check failed: no mailbox") {
		t.Errorf("an earlier check ran the journey: %s %q; want a FAIL naming it", got.Status, got.Reason)
	}
}

func TestQuotaFromOfferCheck_Registered(t *testing.T) {
	for _, c := range RegisteredChecks() {
		if c.ID() == quotaFromOfferID {
			if _, ok := c.(quotaFromOfferCheck); !ok {
				t.Errorf("%s is registered as %T", quotaFromOfferID, c)
			}
			return
		}
	}
	t.Errorf("no check %s is registered", quotaFromOfferID)
}
