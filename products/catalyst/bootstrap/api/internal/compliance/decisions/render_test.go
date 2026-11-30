package decisions

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// nsAcme is the namespace clause of a target in namespace acme.
const nsAcme = `object.metadata.?namespace.orValue('') == 'acme'`

// cmpBadScope is the scope of the rig's request: the Deployment cmp-bad of acme.
const cmpBadScope = nsAcme + ` && ((object.kind == 'Deployment' && object.metadata.name == 'cmp-bad') || (object.kind == 'ReplicaSet' && object.metadata.name.matches('^cmp-bad-[a-z0-9]{6,10}$')) || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'ReplicaSet' && o.name.matches('^cmp-bad-[a-z0-9]{6,10}$'))))`

// TestScopeExpression holds one case per row of the scope table of the
// engine exception, and names that need escaping.
func TestScopeExpression(t *testing.T) {
	spec := func(org, ns, kind, name string) Spec {
		return Spec{Decision: Waive, Organization: org, Target: Target{Check: "probes-present", Namespace: ns, Kind: kind, Name: name}}
	}
	for label, c := range map[string]struct {
		s    Spec
		want string
	}{
		"every namespace":                   {spec("", "", "", ""), `true`},
		"a namespace":                       {spec("", "acme", "", ""), nsAcme},
		"a namespace of an Organization":    {spec("acme", "acme", "", ""), nsAcme},
		"an Organization with no namespace": {spec("acme", "", "", ""), `object.metadata.?namespace.orValue('') == ''`},
		"a Deployment":                      {spec("", "acme", "Deployment", "web"), nsAcme + ` && ((object.kind == 'Deployment' && object.metadata.name == 'web') || (object.kind == 'ReplicaSet' && object.metadata.name.matches('^web-[a-z0-9]{6,10}$')) || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'ReplicaSet' && o.name.matches('^web-[a-z0-9]{6,10}$'))))`},
		"a deployment, in lower case":       {spec("", "acme", "deployment", "web"), nsAcme + ` && ((object.kind == 'Deployment' && object.metadata.name == 'web') || (object.kind == 'ReplicaSet' && object.metadata.name.matches('^web-[a-z0-9]{6,10}$')) || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'ReplicaSet' && o.name.matches('^web-[a-z0-9]{6,10}$'))))`},
		"a StatefulSet":                     {spec("", "acme", "StatefulSet", "db"), nsAcme + ` && ((object.kind == 'StatefulSet' && object.metadata.name == 'db') || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'StatefulSet' && o.name == 'db')))`},
		"a DaemonSet":                       {spec("", "acme", "DaemonSet", "agent"), nsAcme + ` && ((object.kind == 'DaemonSet' && object.metadata.name == 'agent') || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'DaemonSet' && o.name == 'agent')))`},
		"a Job":                             {spec("", "acme", "Job", "migrate"), nsAcme + ` && ((object.kind == 'Job' && object.metadata.name == 'migrate') || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'Job' && o.name == 'migrate')))`},
		"a CronJob":                         {spec("", "acme", "CronJob", "nightly"), nsAcme + ` && ((object.kind == 'CronJob' && object.metadata.name == 'nightly') || (object.kind == 'Job' && object.metadata.name.matches('^nightly-[0-9]+$')) || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'Job' && o.name.matches('^nightly-[0-9]+$'))))`},
		"a Deployment in every namespace":   {spec("", "", "Deployment", "web"), `((object.kind == 'Deployment' && object.metadata.name == 'web') || (object.kind == 'ReplicaSet' && object.metadata.name.matches('^web-[a-z0-9]{6,10}$')) || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'ReplicaSet' && o.name.matches('^web-[a-z0-9]{6,10}$'))))`},
		"a.b, a dot escaped for the regular expression": {spec("", "acme", "Deployment", "a.b"), nsAcme + ` && ((object.kind == 'Deployment' && object.metadata.name == 'a.b') || (object.kind == 'ReplicaSet' && object.metadata.name.matches('^a\\.b-[a-z0-9]{6,10}$')) || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'ReplicaSet' && o.name.matches('^a\\.b-[a-z0-9]{6,10}$'))))`},
		"web-1, a hyphen kept":                          {spec("", "acme", "CronJob", "web-1"), nsAcme + ` && ((object.kind == 'CronJob' && object.metadata.name == 'web-1') || (object.kind == 'Job' && object.metadata.name.matches('^web-1-[0-9]+$')) || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'Job' && o.name.matches('^web-1-[0-9]+$'))))`},
		"a quote and a backslash":                       {spec("", "acme", "Job", `a'b\c`), nsAcme + ` && ((object.kind == 'Job' && object.metadata.name == 'a\'b\\c') || (object.kind == 'Pod' && has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'Job' && o.name == 'a\'b\\c')))`},
		"a kind outside the table":                      {spec("", "acme", "PersistentVolumeClaim", "data"), nsAcme + ` && (object.kind.lowerAscii() == 'persistentvolumeclaim' && object.metadata.name == 'data')`},
		"a kind outside the table, in lower case":       {spec("", "acme", "service", "web"), nsAcme + ` && (object.kind.lowerAscii() == 'service' && object.metadata.name == 'web')`},
		"a control character in the name":               {spec("", "acme", "Secret", "a\nb"), nsAcme + ` && (object.kind.lowerAscii() == 'secret' && object.metadata.name == 'a\x0ab')`},
	} {
		if got := ScopeExpression(c.s); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", label, got, c.want)
		}
	}
}

// celUnquote reads the CEL string literals in single quotes that celString
// writes: \\, \' and \xHH.
func celUnquote(t *testing.T, lit string) string {
	t.Helper()
	var b strings.Builder
	for i := 0; i < len(lit); i++ {
		if lit[i] != '\\' {
			b.WriteByte(lit[i])
			continue
		}
		i++
		switch {
		case i < len(lit) && (lit[i] == '\\' || lit[i] == '\''):
			b.WriteByte(lit[i])
		default:
			t.Fatalf("an escape celString does not write in %q", lit)
		}
	}
	return b.String()
}

// TestScopeExpressionRegexes: the regular expressions of a Deployment and of
// a CronJob, read back from the CEL literals, hold exactly the names of the
// objects the workload makes; a dot of the name matches only a dot.
func TestScopeExpressionRegexes(t *testing.T) {
	lit := regexp.MustCompile(`\.matches\('((?:[^'\\]|\\.)*)'\)`)
	for _, c := range []struct {
		kind, name string
		in, out    []string
	}{
		{"Deployment", "a.b", []string{"a.b-5d8f7c9b4", "a.b-7c9b4d"}, []string{"aXb-5d8f7c9b4", "a.b-5d8f7c9b4-x", "a.b-7c9b4", "xa.b-5d8f7c9b4", "a.b-5D8F7C9B4"}},
		{"Deployment", "web-1", []string{"web-1-7f9c4d"}, []string{"web-12-7f9c4d", "web-7f9c4d"}},
		{"CronJob", "a.b", []string{"a.b-29012345"}, []string{"aXb-29012345", "a.b-x1", "a.b-"}},
	} {
		expr := ScopeExpression(Spec{Decision: Waive, Target: Target{Check: "probes-present", Namespace: "acme", Kind: c.kind, Name: c.name}})
		found := lit.FindAllStringSubmatch(expr, -1)
		if len(found) != 2 {
			t.Fatalf("%s %s: %d regular expressions in %s, want 2", c.kind, c.name, len(found), expr)
		}
		for _, f := range found {
			re := regexp.MustCompile(celUnquote(t, f[1]))
			for _, n := range c.in {
				if !re.MatchString(n) {
					t.Errorf("%s %s: %s does not match %s", c.kind, c.name, re, n)
				}
			}
			for _, n := range c.out {
				if re.MatchString(n) {
					t.Errorf("%s %s: %s matches %s", c.kind, c.name, re, n)
				}
			}
		}
	}
}

// exceptionDoc parses an exception file.
func exceptionDoc(t *testing.T, b []byte) map[string]any {
	t.Helper()
	obj, err := parseFile(b)
	if err != nil {
		t.Fatal(err)
	}
	return obj.Object
}

// field reads a nested field of a parsed document; a list index is an int.
func field(doc any, keys ...any) any {
	for _, k := range keys {
		switch i := k.(type) {
		case string:
			m, _ := doc.(map[string]any)
			doc = m[i]
		case int:
			l, _ := doc.([]any)
			if i >= len(l) {
				return nil
			}
			doc = l[i]
		}
	}
	return doc
}

// TestRenderException: the exception of a waiver of one Deployment, as a
// policy file: the engine's kind in the exception namespace, named and
// labelled after the decision, one reference to the policy and one match
// condition, the scope; no time condition and no spec.expiresAt.
func TestRenderException(t *testing.T) {
	d := Decision{Name: "cd-01jcdz7k9m3q4t5v6w7x8y9z0a", Spec: waiver(approve(omar))}
	d.Spec.Target.Kind, d.Spec.Target.Name = "Deployment", "cmp-bad"
	obj, err := RenderException(d, "ValidatingPolicy")
	if err != nil {
		t.Fatal(err)
	}
	b, err := compliance.Serialize(obj, "01JCDZ8A0000000000000000AB")
	if err != nil {
		t.Fatal(err)
	}
	doc := exceptionDoc(t, b)
	for _, c := range []struct {
		keys []any
		want any
	}{
		{[]any{"apiVersion"}, "policies.kyverno.io/v1"},
		{[]any{"kind"}, "PolicyException"},
		{[]any{"metadata", "name"}, "cd-01jcdz7k9m3q4t5v6w7x8y9z0a"},
		{[]any{"metadata", "namespace"}, "catalyst-policy-exceptions"},
		{[]any{"metadata", "labels", "catalyst.openova.io/decision"}, "cd-01jcdz7k9m3q4t5v6w7x8y9z0a"},
		{[]any{"metadata", "labels", "app.kubernetes.io/managed-by"}, "flux"},
		{[]any{"metadata", "annotations", "catalyst.openova.io/expires-at"}, "2026-11-20T09:04:00Z"},
		{[]any{"metadata", "annotations", "catalyst.openova.io/change-id"}, "01JCDZ8A0000000000000000AB"},
		{[]any{"metadata", "annotations", "kustomize.toolkit.fluxcd.io/substitute"}, "disabled"},
		{[]any{"spec", "policyRefs", 0, "name"}, "multi-replica-drainability"},
		{[]any{"spec", "policyRefs", 0, "kind"}, "ValidatingPolicy"},
		{[]any{"spec", "policyRefs", 1}, nil},
		{[]any{"spec", "matchConditions", 0, "name"}, "scope"},
		{[]any{"spec", "matchConditions", 0, "expression"}, cmpBadScope},
		{[]any{"spec", "matchConditions", 1}, nil},
		{[]any{"spec", "expiresAt"}, nil},
	} {
		if got := field(doc, c.keys...); got != c.want {
			t.Errorf("%v = %#v, want %#v", c.keys, got, c.want)
		}
	}
	if strings.Contains(string(b), "time.now") || strings.Contains(string(b), "timestamp(") {
		t.Errorf("the exception carries a time condition, which the engine refuses:\n%s", b)
	}
}

// TestRenderExceptionRefused: no exception of a name that is not a
// decision's, of another decision, of another policy kind, without a check
// or without an end.
func TestRenderExceptionRefused(t *testing.T) {
	good := Decision{Name: "cd-01jcdz7k9m3q4t5v6w7x8y9z0a", Spec: waiver(approve(omar))}
	for label, c := range map[string]struct {
		edit func(*Decision)
		kind string
	}{
		"a name with a path":   {func(d *Decision) { d.Name = "cd-01jcdz7k9m/../x" }, "ValidatingPolicy"},
		"not a waiver":         {func(d *Decision) { d.Spec.Decision = "remediate" }, "ValidatingPolicy"},
		"a legacy policy kind": {func(*Decision) {}, "ClusterPolicy"},
		"no check":             {func(d *Decision) { d.Spec.Target.Check = "" }, "ValidatingPolicy"},
		"no expiresAt":         {func(d *Decision) { d.Spec.ExpiresAt = nil }, "ValidatingPolicy"},
	} {
		d := good
		c.edit(&d)
		if obj, err := RenderException(d, c.kind); err == nil || obj != nil {
			t.Errorf("%s: %v %v, want an error and no object", label, obj, err)
		}
	}
	if _, err := RenderException(good, "ValidatingPolicy"); err != nil {
		t.Fatalf("the good decision: %v", err)
	}
}

// vpol is the ValidatingPolicy multi-replica-drainability with one validation action.
func vpol(t *testing.T, action string) *unstructured.Unstructured {
	return object(t, "apiVersion: policies.kyverno.io/v1\nkind: ValidatingPolicy\nmetadata: {name: multi-replica-drainability}\nspec: {validationActions: ["+action+"]}\n")
}

// approved is the rig's waiver of cmp-bad, requested by A at t0, applied,
// approved by B at t0+1m, and applied again; it returns the name and B's answer.
func (rg *rig) approved() (string, int, map[string]any) {
	rg.t.Helper()
	name := rg.create(userA)
	rg.apply(name)
	rg.now = t0.Add(time.Minute)
	code, out := rg.call(userB, http.MethodPost, "/"+name+"/approvals", map[string]any{"verdict": "approve"})
	if code != http.StatusAccepted {
		rg.t.Fatalf("B's approval = %d %v, want 202", code, out)
	}
	rg.apply(name)
	return name, code, out
}

// lastPaths is the paths of the last commit, each without the folder of the
// Sovereign's regions.
func (rg *rig) lastPaths() []string {
	rg.t.Helper()
	commits := rg.git.Commits()
	var out []string
	for _, p := range commits[len(commits)-1].Paths {
		out = append(out, strings.TrimPrefix(p, "clusters/"+rtFQDN+"/regions/"))
	}
	return out
}

// exceptionFile reads the exception file of the region; false when there is none.
func (rg *rig) exceptionFile(region, name string) ([]byte, bool) {
	rg.t.Helper()
	b, _, err := rg.git.Read(context.Background(), compliance.PolicyScope(rtFQDN, nil), compliance.FleetRepo, rg.route.regionFile(region, exceptionRel(name)))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil, false
	}
	if err != nil {
		rg.t.Fatal(err)
	}
	return b, true
}

func samePaths(got []string, want ...string) bool {
	return strings.Join(got, ",") == strings.Join(want, ",")
}

// TestApprovalAddsException: B's approval makes the waiver active on a check
// of source kyverno whose policy enforces, so the approval commit holds the
// decision and its exception in every region; the answer lists both kinds.
func TestApprovalAddsException(t *testing.T) {
	rg := newRig(t, nil)
	rg.st.put("c1", k8scache.KindValidatingPolicy, vpol(t, "Deny"))
	name, _, out := rg.approved()
	if p := rg.lastPaths(); !samePaths(p, "r1/platform/policy/decisions/"+name+".yaml", "r1/platform/policy/exceptions/"+name+".yaml",
		"r2/platform/policy/decisions/"+name+".yaml", "r2/platform/policy/exceptions/"+name+".yaml") {
		t.Fatalf("the approval commit changed %v, want the decision and its exception in r1 and r2", p)
	}
	b1, _ := rg.exceptionFile("r1", name)
	b2, _ := rg.exceptionFile("r2", name)
	doc := exceptionDoc(t, b1)
	if string(b1) != string(b2) || field(doc, "spec", "matchConditions", 0, "expression") != cmpBadScope ||
		field(doc, "spec", "policyRefs", 0, "name") != "multi-replica-drainability" || field(doc, "metadata", "annotations", "catalyst.openova.io/change-id") != out["changeId"] {
		t.Fatalf("the exception files are not the same, or not of the waiver of cmp-bad in the approval commit:\n%s\n%s", b1, b2)
	}
	var kinds []string
	for _, x := range out["targets"].([]any) {
		kinds = append(kinds, x.(map[string]any)["kind"].(string)+" "+x.(map[string]any)["op"].(string))
	}
	if !samePaths(kinds, "ComplianceDecision upsert", "PolicyException upsert", "ComplianceDecision upsert", "PolicyException upsert") {
		t.Fatalf("the approval's targets are %v", kinds)
	}
}

// TestApprovalWithoutException: no exception when the policy audits, when
// the cluster holds no ValidatingPolicy of the check, when the check's
// source is not kyverno, or when the verdict rejects.
func TestApprovalWithoutException(t *testing.T) {
	for label, setup := range map[string]func(*rig){
		"the policy audits":          func(rg *rig) { rg.st.put("c1", k8scache.KindValidatingPolicy, vpol(t, "Audit")) },
		"no ValidatingPolicy cached": func(rg *rig) { rg.st.put("c1", k8scache.KindValidatingPolicy) },
		"a check of another source": func(rg *rig) {
			rg.st.put("c1", k8scache.KindValidatingPolicy, vpol(t, "Deny"))
			rg.st.put("c1", k8scache.KindComplianceModel, object(t, strings.Replace(modelYAML, "source: kyverno", "source: evaluator", 1)))
		},
	} {
		rg := newRig(t, nil)
		setup(rg)
		name, _, _ := rg.approved()
		if p := rg.lastPaths(); len(p) != 2 {
			t.Errorf("%s: the approval commit changed %v, want the decision in r1 and r2 only", label, p)
		}
		if _, ok := rg.exceptionFile("r1", name); ok {
			t.Errorf("%s: an exception file was written", label)
		}
	}
	rg := newRig(t, nil)
	rg.st.put("c1", k8scache.KindValidatingPolicy, vpol(t, "Deny"))
	name := rg.create(userA)
	rg.apply(name)
	if code, out := rg.call(userB, http.MethodPost, "/"+name+"/approvals", map[string]any{"verdict": "reject"}); code != http.StatusAccepted {
		t.Fatalf("B's rejection = %d %v", code, out)
	}
	if _, ok := rg.exceptionFile("r1", name); ok || len(rg.lastPaths()) != 2 {
		t.Errorf("a rejection wrote an exception: %v", rg.lastPaths())
	}
}

// TestRevocationDeletesException: the revocation of an active waiver deletes
// its exception in every region in the same commit; the withdrawal of a
// pending one changes the decision only.
func TestRevocationDeletesException(t *testing.T) {
	rg := newRig(t, nil)
	rg.st.put("c1", k8scache.KindValidatingPolicy, vpol(t, "Deny"))
	name, _, _ := rg.approved()
	code, out := rg.call(userB, http.MethodPost, "/"+name+"/revocation", map[string]any{"note": "fixed"})
	if code != http.StatusAccepted {
		t.Fatalf("B's revocation = %d %v", code, out)
	}
	if p := rg.lastPaths(); !samePaths(p, "r1/platform/policy/decisions/"+name+".yaml", "r1/platform/policy/exceptions/"+name+".yaml",
		"r2/platform/policy/decisions/"+name+".yaml", "r2/platform/policy/exceptions/"+name+".yaml") {
		t.Fatalf("the revocation commit changed %v", p)
	}
	for _, r := range []string{"r1", "r2"} {
		if _, ok := rg.exceptionFile(r, name); ok {
			t.Errorf("the exception of the revoked waiver is still in %s", r)
		}
	}
	if x := out["targets"].([]any)[1].(map[string]any); x["kind"] != "PolicyException" || x["op"] != "delete" {
		t.Errorf("the revocation's second target is %v, want the deleted exception", x)
	}
	other := newRig(t, nil)
	pending := other.create(userA)
	if code, _ := other.call(userA, http.MethodPost, "/"+pending+"/revocation", map[string]any{}); code != http.StatusAccepted || len(other.lastPaths()) != 2 {
		t.Errorf("the withdrawal of a pending waiver = %d, changed %v; want 202 and the decision in r1 and r2 only", code, other.lastPaths())
	}
}

// put writes one policy file to both regions of the rig, as another writer would.
func (rg *rig) put(rel, content string) {
	for _, r := range []string{"r1", "r2"} {
		rg.git.Put(compliance.FleetRepo, rg.route.regionFile(r, rel), []byte(content))
	}
}

// TestSweep: the sweep keeps the exception of an active waiver and runs
// again at its end; it deletes, in one commit by the robot, the exceptions
// whose decision is missing or revoked, and leaves a file it did not write;
// without the model it keeps an approved waiver and runs again a minute
// later; at the end of the waiver it deletes its exception.
func TestSweep(t *testing.T) {
	ctx := context.Background()
	rg := newRig(t, nil)
	rg.st.put("c1", k8scache.KindValidatingPolicy, vpol(t, "Deny"))
	name, _, _ := rg.approved()
	commits := len(rg.git.Commits())
	next, res, err := rg.route.Sweep(ctx)
	if err != nil || res.Committed || !next.Equal(t0.Add(4*time.Minute)) || len(rg.git.Commits()) != commits {
		t.Fatalf("Sweep of an active waiver = %v %+v %v, want no commit and the next run at its end", next, res, err)
	}

	revoked := waiver(approve(omar))
	revoked.Revoked = &Revocation{By: omar, At: t0.Add(2 * time.Minute)}
	obj, _ := Decision{Name: "cd-0000000000revoked", Spec: revoked}.Object()
	b, _ := compliance.Serialize(obj, "01JCDZ7K9M3Q4T5V6W7X8Y9Z0A")
	rg.put(Dir+"cd-0000000000revoked.yaml", string(b))
	rg.put(exceptionRel("cd-0000000000revoked"), "kind: PolicyException\n")
	rg.put(exceptionRel("cd-00000000000gone"), "kind: PolicyException\n")
	rg.put(ExceptionDir+"keep.yaml", "kind: PolicyException\n")
	rg.now = t0.Add(2 * time.Minute)
	next, res, err = rg.route.Sweep(ctx)
	last := rg.git.Commits()[len(rg.git.Commits())-1]
	if err != nil || !res.Committed || !next.Equal(t0.Add(4*time.Minute)) || !samePaths(rg.lastPaths(),
		"r1/platform/policy/exceptions/cd-00000000000gone.yaml", "r1/platform/policy/exceptions/cd-0000000000revoked.yaml",
		"r2/platform/policy/exceptions/cd-00000000000gone.yaml", "r2/platform/policy/exceptions/cd-0000000000revoked.yaml") {
		t.Fatalf("Sweep = %v %+v %v, changed %v; want the missing and the revoked one's exceptions deleted in r1 and r2", next, res, err, rg.lastPaths())
	}
	if !strings.HasPrefix(last.Message, SweepSummary+"\n") || !strings.Contains(last.Message, "Requested-Via: controller") || last.Author.Email == userB.Email {
		t.Errorf("the sweep's commit is not the robot's with Via controller: %+v", last)
	}
	if _, ok := rg.exceptionFile("r1", name); !ok {
		t.Errorf("the active waiver's exception was deleted")
	}
	if _, ok := rg.exceptionFile("r2", "keep"); !ok {
		t.Errorf("a file the package did not write was deleted")
	}

	rg.st.put("c1", k8scache.KindComplianceModel) // the cache holds no model yet
	rg.now = t0.Add(3 * time.Minute)
	commits = len(rg.git.Commits())
	if next, res, err = rg.route.Sweep(ctx); err != nil || res.Committed || !next.Equal(rg.now.Add(time.Minute)) || len(rg.git.Commits()) != commits {
		t.Fatalf("Sweep without the model = %v %+v %v, want the waiver kept and the next run a minute later", next, res, err)
	}

	rg.st.put("c1", k8scache.KindComplianceModel, object(t, modelYAML))
	rg.now = t0.Add(4 * time.Minute)
	if next, res, err = rg.route.Sweep(ctx); err != nil || !res.Committed || !next.IsZero() ||
		!samePaths(rg.lastPaths(), "r1/platform/policy/exceptions/"+name+".yaml", "r2/platform/policy/exceptions/"+name+".yaml") {
		t.Fatalf("Sweep at the end of the waiver = %v %+v %v, changed %v; want its exception deleted in r1 and r2", next, res, err, rg.lastPaths())
	}
	if d, _ := rg.file("r1", name); len(d.Spec.Approvals) != 1 {
		t.Errorf("the sweep changed the decision file")
	}
	none := newRig(t, nil)
	none.route.Git = nil
	if _, _, err := none.route.Sweep(ctx); !errors.Is(err, gitwrite.ErrUnavailable) {
		t.Errorf("Sweep without Git = %v, want ErrUnavailable", err)
	}
}

// TestSweepTimer: Start sweeps at start-up; the approval that adds an
// exception sets the timer to the end of the waiver; when it fires the
// exception is deleted. After the context ends no timer is set.
func TestSweepTimer(t *testing.T) {
	rg := newRig(t, nil)
	rg.st.put("c1", k8scache.KindValidatingPolicy, vpol(t, "Deny"))
	var delays []time.Duration
	var fire func()
	rg.route.after = func(d time.Duration, f func()) func() bool {
		delays, fire = append(delays, d), f
		return func() bool { return true }
	}
	rg.route.armSweep(t0.Add(time.Hour))
	if len(delays) != 0 {
		t.Fatalf("a timer was set before Start: %v", delays)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rg.route.Start(ctx)
	if len(delays) != 1 || delays[0] != 0 {
		t.Fatalf("Start set the timers %v, want one at once", delays)
	}
	rg.put(exceptionRel("cd-00000000000gone"), "kind: PolicyException\n")
	fire()
	if !samePaths(rg.lastPaths(), "r1/platform/policy/exceptions/cd-00000000000gone.yaml", "r2/platform/policy/exceptions/cd-00000000000gone.yaml") || len(delays) != 1 {
		t.Fatalf("the sweep at start-up changed %v and set the timers %v; want the orphan deleted and no timer", rg.lastPaths(), delays)
	}
	name, _, _ := rg.approved()
	if len(delays) != 2 || delays[1] != 3*time.Minute {
		t.Fatalf("after the approval that added the exception the timers are %v, want one at the end of the waiver, 3 minutes on", delays)
	}
	rg.now = t0.Add(4 * time.Minute)
	fire()
	if !samePaths(rg.lastPaths(), "r1/platform/policy/exceptions/"+name+".yaml", "r2/platform/policy/exceptions/"+name+".yaml") {
		t.Fatalf("the timer at the end of the waiver changed %v", rg.lastPaths())
	}
	cancel()
	rg.route.armSweep(t0.Add(time.Hour))
	if len(delays) != 2 {
		t.Fatalf("a timer was set after the context ended: %v", delays)
	}
}

// TestAddExceptions: the commit of a switch to enforce adds the exception of
// every active waiver of the check, in every region, by its author; with no
// active waiver it commits nothing; a check whose policy the cluster does not
// hold, or no Git, is an error.
func TestAddExceptions(t *testing.T) {
	ctx := context.Background()
	rg := newRig(t, nil)
	rg.st.put("c1", k8scache.KindValidatingPolicy, vpol(t, "Audit"))
	name, _, _ := rg.approved()
	if _, ok := rg.exceptionFile("r1", name); ok {
		t.Fatal("the approval under an auditing policy wrote an exception")
	}
	res, err := rg.route.AddExceptions(ctx, "c1", "multi-replica-drainability", Identity{Email: userB.Email, Name: "User B"})
	last := rg.git.Commits()[len(rg.git.Commits())-1]
	if err != nil || !res.Committed || !samePaths(rg.lastPaths(), "r1/platform/policy/exceptions/"+name+".yaml", "r2/platform/policy/exceptions/"+name+".yaml") ||
		last.Author.Email != userB.Email || !strings.Contains(last.Message, "Policy: multi-replica-drainability") {
		t.Fatalf("AddExceptions = %+v %v, commit %+v", res, err, last)
	}
	if b, _ := rg.exceptionFile("r2", name); field(exceptionDoc(t, b), "spec", "matchConditions", 0, "expression") != cmpBadScope {
		t.Fatalf("the added exception:\n%s", b)
	}
	if _, err := rg.route.AddExceptions(ctx, "c1", "probes-present", Identity{Email: userB.Email}); err == nil {
		t.Error("AddExceptions of a check whose policy the cluster does not hold: no error")
	}
	idle := newRig(t, nil)
	idle.st.put("c1", k8scache.KindValidatingPolicy, vpol(t, "Deny"))
	idle.create(userA)
	commits := len(idle.git.Commits())
	if res, err := idle.route.AddExceptions(ctx, "c1", "multi-replica-drainability", Identity{Email: userB.Email}); err != nil || res.Committed || len(idle.git.Commits()) != commits {
		t.Errorf("AddExceptions with no active waiver = %+v %v, want no commit", res, err)
	}
	idle.route.Git = nil
	if _, err := idle.route.AddExceptions(ctx, "c1", "multi-replica-drainability", Identity{}); !errors.Is(err, gitwrite.ErrUnavailable) {
		t.Errorf("AddExceptions without Git = %v, want ErrUnavailable", err)
	}
}
