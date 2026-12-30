package suite

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// independenceRun is the run id of the attempt the status describes;
// independenceLater is the run id of a later attempt.
const (
	independenceRun   = "1765000910"
	independenceLater = "1765001900"
)

// independenceStatusData is the record of a passed proof over two regions,
// every record written by the attempt independenceRun.
func independenceStatusData() map[string]any {
	r := independenceRun + ":"
	return map[string]any{
		"step.egress-block-test.region.primary.policyReadBack":  r + "true",
		"step.egress-block-test.region.primary.holdStart":       r + "1765000000",
		"step.egress-block-test.region.primary.holdSeconds":     r + "905",
		"step.egress-block-test.region.region-b.policyReadBack": r + "true",
		"step.egress-block-test.region.region-b.holdStart":      r + "1765000001",
		"step.egress-block-test.region.region-b.holdSeconds":    r + "904",
		"step.egress-block-test.freshPull":                      r + "pass",
		"step.egress-block-test.proofResult":                    r + "success",
		"step.egress-block-test.result":                         "success",
		"proof.certificate":                                     r + "pass",
		"proof.mail":                                            r + "pass",
		"proof.organization":                                    r + "pass",
		"proof.inbound":                                         r + "pass",
		"proof.run":                                             independenceRun,
	}
}

// independencePullSecret is the list of flux-system holding the pull Secret
// ghcr-pull with a login for each host.
func independencePullSecret(hosts ...string) string {
	auths := []string{}
	for _, h := range hosts {
		auths = append(auths, `"`+h+`":{"auth":"eDp5"}`)
	}
	enc := base64.StdEncoding.EncodeToString([]byte(`{"auths":{` + strings.Join(auths, ",") + `}}`))
	return kubeList(obj{"metadata": kubeMeta("flux-system", "ghcr-pull"), "type": "kubernetes.io/dockerconfigjson", "data": obj{".dockerconfigjson": enc}})
}

// independenceScenario registers a scenario: the status of region-a, the
// variables of both regions and the pull Secret of each region.
func independenceScenario(name string, status map[string]any, vars map[string]any, secretA, secretB string) {
	statusList := kubeList()
	if status != nil {
		statusList = kubeList(obj{"metadata": kubeMeta("catalyst", "self-sovereign-cutover-status"), "data": status})
	}
	fakeAnswers[name] = map[string]string{
		"a configmaps catalyst":    statusList,
		"b configmaps catalyst":    kubeList(),
		"* configmaps flux-system": kubeList(obj{"metadata": kubeMeta("flux-system", "sovereign-variables"), "data": vars}),
		"a secrets flux-system":    secretA,
		"b secrets flux-system":    secretB,
	}
}

func independenceVars() map[string]any {
	return map[string]any{"HANDOVER_HOLD_SECONDS": "900", "ORIGIN_REGISTRY_HOST": "harbor.openova.io", "REGISTRY_PULL_SECRET": "ghcr-pull"}
}

// independenceCase is one scenario of TestIndependenceProofCheck.
type independenceCase struct {
	status, vars     map[string]any
	secretA, secretB string
	want             []string // the errors of the failed steps, in order; none: PASS
}

// independenceCases are registered in init: the fake kubectl is the test
// binary run again, which sees only what the package registers.
var independenceCases = independenceTable()

func init() {
	for name, c := range independenceCases {
		independenceScenario(independenceScenarioName(name), c.status, c.vars, c.secretA, c.secretB)
	}
	independenceScenario("independence-evidence", independenceStatusData(), independenceVars(),
		independencePullSecret("harbor.t99.example.test"), independencePullSecret("harbor-b.t99.example.test"))
}

func independenceScenarioName(name string) string {
	return "independence-" + strings.ReplaceAll(name, " ", "-")
}

func independenceTable() map[string]independenceCase {
	local := independencePullSecret("harbor.t99.example.test")
	// raw sets each key to its value as written ("" removes the key); with
	// writes each value as the attempt independenceRun does.
	raw := func(kv ...string) map[string]any {
		s := independenceStatusData()
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] == "" {
				delete(s, kv[i])
			} else {
				s[kv[i]] = kv[i+1]
			}
		}
		return s
	}
	with := func(k, v string) map[string]any {
		if v == "" {
			return raw(k, "")
		}
		return raw(k, independenceRun+":"+v)
	}
	// Attempt 1 passed its probes, a later sub-step failed before the drop
	// (no proofResult), attempt 2 began and exited at its fresh pull.
	laterFailed := raw("step.egress-block-test.proofResult", "", "proof.run", independenceLater,
		"step.egress-block-test.freshPull", independenceLater+":fail")
	// Attempt 1 succeeded, attempt 2 began and exited at its fresh pull.
	laterExited := raw("proof.run", independenceLater, "step.egress-block-test.freshPull", independenceLater+":fail")
	// This attempt's hold next to the last attempt's proof.* and result.
	mixed := raw("proof.run", independenceLater)
	for k, v := range independenceStatusData() {
		if s, _ := v.(string); strings.HasPrefix(k, "step.egress-block-test.region.") || k == "step.egress-block-test.freshPull" {
			mixed[k] = independenceLater + strings.TrimPrefix(s, independenceRun)
		}
	}
	// stale is the error of a record of independenceRun read for the attempt run.
	stale := func(key, value, run string) string {
		return key + ` is "` + independenceRun + `:` + value + `", a record of another attempt than run "` + run + `"`
	}
	noResult := "the status records no step.egress-block-test.proofResult"
	notReadBack := "region primary: the hold was not read back from its apiserver"
	laterPull := `step.egress-block-test.freshPull is "fail", not pass`
	staleProbes := func(run string) []string {
		return []string{stale("proof.certificate", "pass", run), stale("proof.mail", "pass", run), stale("proof.organization", "pass", run), stale("proof.inbound", "pass", run)}
	}
	noB := independenceStatusData()
	for _, k := range []string{"policyReadBack", "holdStart", "holdSeconds"} {
		delete(noB, "step.egress-block-test.region.region-b."+k)
	}
	vars := func(kv ...string) map[string]any {
		m := independenceVars()
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	noOriginKey := independenceVars()
	delete(noOriginKey, "ORIGIN_REGISTRY_HOST")
	noStatus := "no region holds the ConfigMap catalyst/self-sovereign-cutover-status"
	return map[string]independenceCase{
		"proved":         {independenceStatusData(), independenceVars(), local, local, nil},
		"no pull Secret": {independenceStatusData(), independenceVars(), kubeList(), local, nil},
		"no status":      {nil, independenceVars(), local, local, []string{noStatus, noStatus, noStatus, noStatus, noStatus, noStatus, noStatus}},
		// B2 test 1: attempt 1 passed, a later sub-step failed, attempt 2
		// exited early; and attempt 1 succeeded, attempt 2 exited early.
		"a later sub-step failed and the next attempt exited": {laterFailed, independenceVars(), local, local, append([]string{noResult, notReadBack, laterPull}, staleProbes(independenceLater)...)},
		"a success then an attempt that exited":               {laterExited, independenceVars(), local, local, append([]string{stale("step.egress-block-test.proofResult", "success", independenceLater), notReadBack, laterPull}, staleProbes(independenceLater)...)},
		// B2 test 2: this attempt's hold next to the last attempt's proof.*.
		"the hold of this attempt next to the probes of the last": {mixed, independenceVars(), local, local, append([]string{stale("step.egress-block-test.proofResult", "success", independenceLater)}, staleProbes(independenceLater)...)},
		// The architect's decision of 17 December: attempt 1 passed and wrote
		// every record, attempt 2 died before its independence-begin, so the
		// records are all of attempt 1 and only the step's result names it.
		"a passed attempt then one that died before its begin": {raw("step.egress-block-test.result", "failed"), independenceVars(), local, local, []string{`step.egress-block-test.result is "failed", not success`}},
		"no attempt began":            {raw("proof.run", ""), independenceVars(), local, local, append([]string{"the status records no proof.run: no attempt of the step began", notReadBack, stale("step.egress-block-test.freshPull", "pass", "")}, staleProbes("")...)},
		"the attempt did not succeed": {with("step.egress-block-test.proofResult", "fail"), independenceVars(), local, local, []string{`step.egress-block-test.proofResult is "1765000910:fail": attempt 1765000910 did not succeed`}},
		"a region record missing":     {with("step.egress-block-test.region.region-b.holdStart", ""), independenceVars(), local, local, []string{"the status records no step.egress-block-test.region.region-b.holdStart"}},
		"a region not held":           {noB, independenceVars(), local, local, []string{"the hold records 1 regions [primary], the run has 2"}},
		"a hold not read back":        {with("step.egress-block-test.region.region-b.policyReadBack", "false"), independenceVars(), local, local, []string{`region region-b: the hold was not read back from its apiserver (policyReadBack "false")`}},
		"a hold too short":            {with("step.egress-block-test.region.primary.holdSeconds", "600"), independenceVars(), local, local, []string{`region primary: the hold lasted "600" seconds, less than 900`}},
		"the floor without a var":     {with("step.egress-block-test.region.primary.holdSeconds", "599"), vars("HANDOVER_HOLD_SECONDS", ""), local, local, []string{`region primary: the hold lasted "599" seconds, less than 600`}},
		"a hold var not a number":     {independenceStatusData(), vars("HANDOVER_HOLD_SECONDS", "10m"), local, local, []string{`HANDOVER_HOLD_SECONDS of sovereign-variables is "10m"`}},
		"no fresh pull":               {with("step.egress-block-test.freshPull", ""), independenceVars(), local, local, []string{"the status records no step.egress-block-test.freshPull", "the status records no step.egress-block-test.freshPull"}},
		"a fresh pull failed":         {with("step.egress-block-test.freshPull", "fail"), independenceVars(), local, local, []string{`step.egress-block-test.freshPull is "fail", not pass`}},
		"the certificate failed":      {with("proof.certificate", "fail:timeout"), independenceVars(), local, local, []string{`proof.certificate is "fail:timeout", not pass`}},
		"the mail TLS refused":        {with("proof.mail", "fail:mail-tls"), independenceVars(), local, local, []string{`proof.mail is "fail:mail-tls", not pass`}},
		"no Organization probe":       {with("proof.organization", ""), independenceVars(), local, local, []string{"the status records no proof.organization", "the status records no proof.organization"}},
		"inbound failed":              {with("proof.inbound", "fail:parent-bootstrap"), independenceVars(), local, local, []string{`proof.inbound is "fail:parent-bootstrap", not pass`}},
		"the login is kept":           {independenceStatusData(), independenceVars(), local, independencePullSecret("harbor.t99.example.test", "https://Harbor.openova.io/v2"), []string{"region region-b: flux-system/ghcr-pull still holds a login of harbor.openova.io"}},
		// The Sovereign's own login under the first-party images' public name, whose
		// host is the origin here (the helper gives every entry one login).
		"the local login under the public name": {independenceStatusData(), vars("ORIGIN_REGISTRY_HOST", "ghcr.io", "LOCAL_REGISTRY_HOST", "harbor.t99.example.test"), independencePullSecret("harbor.t99.example.test", "ghcr.io/openova-io/openova"), local, nil},
		"no origin consumed locally":            {independenceStatusData(), vars("ORIGIN_REGISTRY_HOST", "", "SOVEREIGN_CONSUME", "local"), local, local, nil},
		"no origin named":                       {independenceStatusData(), vars("ORIGIN_REGISTRY_HOST", "", "SOVEREIGN_CONSUME", "origin"), local, local, []string{`sovereign-variables of region region-a has an empty ORIGIN_REGISTRY_HOST while SOVEREIGN_CONSUME is "origin"`, `sovereign-variables of region region-b has an empty ORIGIN_REGISTRY_HOST while SOVEREIGN_CONSUME is "origin"`}},
		"no origin key":                         {independenceStatusData(), noOriginKey, local, local, []string{"sovereign-variables of region region-a has no key ORIGIN_REGISTRY_HOST", "sovereign-variables of region region-b has no key ORIGIN_REGISTRY_HOST"}},
	}
}

func TestIndependenceProofCheck(t *testing.T) {
	for name, c := range independenceCases {
		t.Run(name, func(t *testing.T) {
			r := runCheck(t, independenceScenarioName(name), independenceProofCheck{vars: bornLocalVariables}, &CheckContext{})
			got := failedSteps(r)
			if len(got) != len(c.want) {
				t.Fatalf("failed steps %q, want %d failing with %q", got, len(c.want), c.want)
			}
			for i, w := range c.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("failed step %d is %q, want it to hold %q", i, got[i], w)
				}
			}
			passed := 0
			for _, s := range r.run.Steps {
				if s.Status == Pass {
					passed++
				}
			}
			if passed+len(got) != 9 {
				t.Errorf("%d steps passed and %d failed, want 9 steps", passed, len(got))
			}
		})
	}
}

func TestIndependenceProofEvidenceHoldsNoLogin(t *testing.T) {
	r := runCheck(t, "independence-evidence", independenceProofCheck{vars: bornLocalVariables}, &CheckContext{})
	for _, s := range r.run.Steps {
		for k, v := range s.Evidence {
			if strings.Contains(strings.ToLower(k), "auth") || strings.Contains(fmt.Sprint(v), "eDp5") {
				t.Errorf("step %s records a login in its evidence: %s=%v", s.ID, k, v)
			}
		}
	}
}
