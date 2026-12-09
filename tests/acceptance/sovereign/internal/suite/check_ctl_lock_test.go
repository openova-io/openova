package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const lockApps = "applications.apps.openova.io"

// lockCluster is the kubectl of check CTL-G04 in the tests. It records every call.
type lockCluster struct {
	notServedIn string // the regions that do not serve the kind
	apps        string // the live objects of the kind
	create      error  // the answer to the create of the copy or the sample
	canI        string // the answer of kubectl auth can-i
	calls       []string
	copies      []string
}

func (f *lockCluster) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.calls = append(f.calls, r.ID+": "+strings.Join(args, " "))
	switch {
	case args[0] == "get" && args[1] == "deployment":
		return []byte(`{"spec": {"template": {"spec": {"serviceAccountName": "catalyst-api-cutover-driver"}}}}`), nil
	case args[0] == "get" && f.notServedIn != "" && strings.Contains(f.notServedIn, r.ID):
		return nil, errors.New("error: " + notServed + ` "` + args[1] + `"`)
	case args[0] == "get":
		return []byte(f.apps), nil
	case args[0] == "create" && args[1] == "-f":
		b, _ := io.ReadAll(stdin)
		f.copies = append(f.copies, string(b))
		return nil, f.create
	case args[0] == "auth" && f.canI == "no":
		return []byte("no\n"), errors.New("exit status 1")
	case args[0] == "auth":
		return []byte(f.canI + "\n"), nil
	}
	return nil, nil // create namespace, delete
}

// lockReport is a report of one stage, applications.
func lockReport(action, managers string) stubAnswer {
	return lockReportOf("applications", lockApps, action, managers)
}

// lockReportOf is a report of one stage that holds one kind.
func lockReportOf(stage, kind, action, managers string) stubAnswer {
	return stubAnswer{out: `{"policy": "catalyst-intent-lock", "stages": [{"stage": "` + stage + `", "action": "` + action +
		`", "resources": ["` + kind + `"], "objects": 1, "nonFluxSpecManagers": ` + managers + `, "auditCount": null}]}`}
}

// lockStub writes a Python script in place of the report script: it answers a
// for the kubeconfig "a" and b for "b".
func lockStub(t *testing.T, root string, a, b stubAnswer) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(ctlLockScript))
	text := fmt.Sprintf("import sys\nout, code = {'a': (%q, %d), 'b': (%q, %d)}[sys.argv[-1]]\nsys.stdout.write(out)\nsys.exit(code)\n",
		a.out, a.code, b.out, b.code)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o750), os.WriteFile(path, []byte(text), 0o600)); err != nil {
		t.Fatal(err)
	}
}

const lockSource = `{"items": [{"apiVersion": "apps.openova.io/v1", "kind": "Application",
  "metadata": {"name": "site", "namespace": "acme", "uid": "u-1"}, "spec": {"blueprint": "bp-wordpress"}, "status": {"phase": "Ready"}}]}`

var errLockRefused = errors.New(`applications.apps.openova.io "ctl-lock-x" is forbidden: ValidatingAdmissionPolicy 'catalyst-intent-lock' ` +
	`with binding 'catalyst-intent-lock-applications' denied request: desired state of Application is owned by Git`)

func TestCtlLockCheck(t *testing.T) {
	if _, ok := registry[ctlLockID]; !ok || ctlLockID != "CTL-G04" {
		t.Fatalf("check %s is not registered", ctlLockID)
	}
	held, refused := lockReport("deny", "{}"), errLockRefused
	for name, c := range map[string]struct {
		b       stubAnswer // the report of region b; region a reports held, or b too when the name starts with "every"
		f       lockCluster
		creates int    // the creates of a copy that the check must make
		want    string // "" = PASS, else a part of the reason of the FAIL
	}{
		"the lock holds":                        {held, lockCluster{create: refused, canI: "no"}, 2, ""},
		"region b does not serve the kind":      {held, lockCluster{notServedIn: "region-b", create: refused, canI: "no"}, 1, ""},
		"every stage audits":                    {lockReport("audit", "{}"), lockCluster{}, 0, "no stage is at deny in any region"},
		"another field manager writes spec":     {lockReport("deny", `{"catalyst-api": 2}`), lockCluster{}, 0, "region region-b, stage applications: managers other than Flux own spec map[catalyst-api:2], audit count null"},
		"the report of region b is not read":    {stubAnswer{"", 2}, lockCluster{}, 0, "for region region-b: exit status 2"},
		"the report of region b is not JSON":    {stubAnswer{"<html>", 0}, lockCluster{}, 0, "for region region-b printed no report"},
		"the lock is not installed in region b": {stubAnswer{`{"stages": []}`, 0}, lockCluster{}, 0, "region region-b has no binding of the policy catalyst-intent-lock"},
		"the copy is created":                   {held, lockCluster{canI: "no"}, 2, lockApps + " in region region-a: the copy was created; the lock did not refuse it"},
		"the create fails for another reason":   {held, lockCluster{create: errors.New("spec.blueprint: Required value"), canI: "no"}, 2, "the create failed, but not by the lock: spec.blueprint"},
		"the API account may write":             {held, lockCluster{create: refused, canI: "yes"}, 2, "system:serviceaccount:catalyst-system:catalyst-api-cutover-driver may create " + lockApps},
		// Mutant: a kind with neither a live object nor a sample is skipped, not a fault.
		"no object to copy and no sample": {held, lockCluster{apps: `{"items": []}`, canI: "no"}, 0,
			"no region that serves " + lockApps + " at deny has an object of it to copy, and the suite keeps no sample of it"},
	} {
		root, a := t.TempDir(), held
		if strings.HasPrefix(name, "every") {
			a = c.b
		}
		lockStub(t, root, a, c.b)
		if c.f.apps == "" {
			c.f.apps = lockSource
		}
		r := runCheck(t, "none", ctlLockCheck{kubectl: c.f.kubectl}, &CheckContext{RepoRoot: root})
		got, calls := r.run.Checks[0], strings.Join(c.f.calls, "\n")
		switch {
		case c.want == "" && got.Status != Pass:
			t.Errorf("%s: want PASS, got %+v", name, got)
		case c.want != "" && (got.Status != Fail || !strings.Contains(got.Reason, c.want)):
			t.Errorf("%s: want FAIL with %q, got %+v", name, c.want, got)
		case len(c.f.copies) != c.creates:
			t.Errorf("%s: want %d creates of a copy, got %s", name, c.creates, calls)
		case c.creates > 0 && strings.Count(calls, ": delete namespace ctl-lock-") != c.creates:
			t.Errorf("%s: the namespace of the copy is not deleted in each region: %s", name, calls)
		case name == "the copy is created" && (!strings.Contains(calls, "region-a: delete "+lockApps+" ctl-lock-") ||
			!strings.Contains(calls, "region-b: delete "+lockApps+" ctl-lock-")):
			t.Errorf("%s: the copy that was let through is not deleted in each region: %s", name, calls)
		case name == "the lock holds" && (!strings.Contains(c.f.copies[0], `"spec":{"blueprint":"bp-wordpress"}`) ||
			!strings.Contains(c.f.copies[0], `"metadata":{"name":"ctl-lock-`) || strings.Contains(c.f.copies[0], "status") ||
			strings.Contains(c.f.copies[0], "acme")):
			// The copy keeps apiVersion, kind and spec, and gets a name and a namespace of the check's own.
			t.Errorf("%s: the copy is not a copy in a namespace of the check's own: %s", name, c.f.copies[0])
		}
	}
}

const lockPolicies = "environmentpolicies.catalyst.openova.io"

var errPolicyRefused = errors.New(lockPolicies + ` "ctl-lock-x" is forbidden: ValidatingAdmissionPolicy 'catalyst-intent-lock' ` +
	`with binding 'catalyst-intent-lock-policy' denied request: desired state of EnvironmentPolicy is owned by Git`)

// A kind at deny with no live object in any region is judged by the sample the
// suite keeps of it; a kind with a live object is still judged by a copy.
func TestCtlLockSample(t *testing.T) {
	report, sample := lockReportOf("policy", lockPolicies, "deny", "{}"), `{"promotion":{"requiredApprovers":0,"soakHours":0}}`
	schemaError := errors.New(`The EnvironmentPolicy "ctl-lock-x" is invalid: spec.promotion.requiredApprovers: Invalid value: 99: ` +
		`spec.promotion.requiredApprovers in body should be less than or equal to 10`)
	otherPolicy := errors.New(lockPolicies + ` "ctl-lock-x" is forbidden: ValidatingAdmissionPolicy 'other-lock' ` +
		`with binding 'other-lock-policy' denied request: desired state of EnvironmentPolicy is owned by Git`)
	lockEvalError := errors.New(lockPolicies + ` "ctl-lock-x" is forbidden: ValidatingAdmissionPolicy 'catalyst-intent-lock' ` +
		`with binding 'catalyst-intent-lock-policy' denied request: expression 'variables.isWriter || variables.isCollector || ` +
		`variables.specUnchanged || variables.isBreakGlass || variables.isCrossplane' resulted in error: no such key: spec`)
	live := `{"items": [{"apiVersion": "catalyst.openova.io/v1", "kind": "EnvironmentPolicy", "metadata": {"name": "prod-policy", "uid": "u-2"}, ` +
		`"spec": {"promotion": {"requiredApprovers": 2, "soakHours": 24}}}]}`
	for name, c := range map[string]struct {
		f       lockCluster
		creates int    // the creates the check must make
		via     string // the list of the evidence that must name the kind alone: byCopy or bySample
		spec    string // the spec every create must carry
		want    string // "" = PASS, else a part of the reason of the FAIL
	}{
		// Mutant: a kind with no live object is a fault even when the suite keeps a sample of it.
		"the lock refuses the sample": {lockCluster{create: errPolicyRefused, canI: "no"}, 2, "bySample", sample, ""},
		// Mutant: the object the API server admitted is not deleted.
		"the sample is created": {lockCluster{canI: "no"}, 2, "bySample", sample,
			lockPolicies + " in region region-a: the sample was created; the lock did not refuse it"},
		// Mutant: any failed create counts as the lock's refusal; the cause is not judged.
		"the schema refuses the sample": {lockCluster{create: schemaError, canI: "no"}, 2, "bySample", sample,
			"the create failed, but not by the lock: The EnvironmentPolicy"},
		// Mutant: the lock's message alone counts as its refusal; the policy is not judged.
		"the message without the policy's name": {lockCluster{create: otherPolicy, canI: "no"}, 2, "bySample", sample,
			"the create failed, but not by the lock: " + lockPolicies + ` "ctl-lock-x" is forbidden: ValidatingAdmissionPolicy 'other-lock'`},
		// Mutant: the lock's name alone counts as its refusal; the lock's own expression failing is not the rule at work.
		"the policy's name without the message": {lockCluster{create: lockEvalError, canI: "no"}, 2, "bySample", sample,
			"the create failed, but not by the lock: " + lockPolicies + ` "ctl-lock-x" is forbidden: ValidatingAdmissionPolicy 'catalyst-intent-lock'`},
		// Mutant: the sample is taken although a region has a live object to copy.
		"a live object is copied": {lockCluster{apps: live, create: errPolicyRefused, canI: "no"}, 2, "byCopy",
			`{"promotion":{"requiredApprovers":2,"soakHours":24}}`, ""},
		// Mutant: a kind no region serves passes with no create at all.
		"no region serves the kind": {lockCluster{notServedIn: "region-a region-b", canI: "no"}, 0, "", "", "no region serves " + lockPolicies + " at deny"},
	} {
		root := t.TempDir()
		lockStub(t, root, report, report)
		if c.f.apps == "" {
			c.f.apps = `{"items": []}`
		}
		r := runCheck(t, "none", ctlLockCheck{kubectl: c.f.kubectl}, &CheckContext{RepoRoot: root})
		got, calls, ev := r.run.Checks[0], strings.Join(c.f.calls, "\n"), Evidence{}
		for _, s := range r.run.Steps {
			if s.ID == ctlLockID+".3" {
				ev = s.Evidence
			}
		}
		other := map[string]string{"byCopy": "bySample", "bySample": "byCopy"}[c.via]
		switch {
		case c.want == "" && got.Status != Pass:
			t.Errorf("%s: want PASS, got %+v", name, got)
		case c.want != "" && (got.Status != Fail || !strings.Contains(got.Reason, c.want)):
			t.Errorf("%s: want FAIL with %q, got %+v", name, c.want, got)
		case len(c.f.copies) != c.creates:
			t.Errorf("%s: want %d creates, got %s", name, c.creates, calls)
		case c.via != "" && (fmt.Sprint(ev[c.via]) != "["+lockPolicies+"]" || fmt.Sprint(ev[other]) != "[]"):
			t.Errorf("%s: the evidence must name %s under %s alone: %v", name, lockPolicies, c.via, ev)
		case strings.Contains(calls, "namespace ctl-lock-"):
			t.Errorf("%s: a Cluster scoped kind needs no namespace: %s", name, calls)
		case name == "the sample is created" && (!strings.Contains(calls, "region-a: delete "+lockPolicies+" ctl-lock-") ||
			!strings.Contains(calls, "region-b: delete "+lockPolicies+" ctl-lock-")):
			t.Errorf("%s: the sample that was let through is not deleted in each region: %s", name, calls)
		}
		for _, made := range c.f.copies {
			if !strings.Contains(made, `"kind":"EnvironmentPolicy","metadata":{"name":"ctl-lock-`) || !strings.Contains(made, `"spec":`+c.spec+`}`) || strings.Contains(made, "namespace") {
				t.Errorf("%s: want a create of %s named by the check, got %s", name, c.spec, made)
			}
		}
	}
}

// Every sample the suite keeps is accepted by its definition in the tree, and
// the judgement refuses a sample over a maximum, with a field its schema does
// not name, or in the wrong scope.
func TestCtlLockSamplesValid(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..")
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(root, "products", "catalyst", "bootstrap", "api", "internal", "intent", "crds", "schemas.json")))
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var schemas map[string]map[string]any
	if err == nil {
		err = dec.Decode(&schemas)
	}
	crds, globErr := filepath.Glob(filepath.Join(root, "products", "catalyst", "chart", "crds", "*.yaml"))
	files, sampleErr := fs.Glob(lockSamples, "testdata/*.json")
	if err = errors.Join(err, globErr, sampleErr); err != nil || len(files) == 0 || len(crds) == 0 {
		t.Fatalf("the schemas, the CRDs or the samples are not read (%d CRDs, %d samples): %v", len(crds), len(files), err)
	}
	for _, file := range files {
		b, err := lockSamples.ReadFile(file)
		if err == nil {
			err = lockValid(b, strings.TrimSuffix(strings.TrimPrefix(file, "testdata/"), ".json"), schemas, crds)
		}
		if err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
	sample, err := lockSamples.ReadFile("testdata/" + lockPolicies + ".json")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range [][3]string{ // from, to, a part of the refusal
		{`"requiredApprovers": 0`, `"requiredApprovers": 11`, "above the maximum 10"},
		{`"spec":`, `"spek": {}, "spec":`, "the field spek is not in the schema"},
		{`"kind":`, `"metadata": {"namespace": "x"}, "kind":`, "the sample is in the wrong scope"},
	} {
		mutant := strings.Replace(string(sample), m[0], m[1], 1)
		if err := lockValid([]byte(mutant), lockPolicies, schemas, crds); mutant == string(sample) || err == nil || !strings.Contains(err.Error(), m[2]) {
			t.Errorf("the sample with %s: want a refusal with %q, got %v", m[1], m[2], err)
		}
	}
}

// lockValid judges a sample of a kind (plural.group) by the schema of its
// apiVersion and kind in the bundle the API validates by, and by the CRD file of
// the chart that defines the kind: its group, its kind and its scope.
func lockValid(b []byte, kind string, schemas map[string]map[string]any, crds []string) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return err
	}
	apiVersion, _ := obj["apiVersion"].(string)
	k, _ := obj["kind"].(string)
	meta, _ := obj["metadata"].(map[string]any)
	schema, ok := schemas[apiVersion+"/"+k]
	if !ok {
		return fmt.Errorf("the schema bundle has no %s %s", apiVersion, k)
	}
	group, _, _ := strings.Cut(apiVersion, "/")
	scope, defined := "  scope: Cluster", false
	if meta["namespace"] != nil {
		scope = "  scope: Namespaced"
	}
	for _, file := range crds {
		text, err := os.ReadFile(filepath.Clean(file))
		if lines := strings.Split(string(text), "\n"); err != nil || !slices.Contains(lines, "  name: "+kind) {
			continue
		} else if defined = true; !slices.Contains(lines, "  group: "+group) || !slices.Contains(lines, "    kind: "+k) {
			return fmt.Errorf("the CRD %s is not of %s %s", kind, apiVersion, k)
		} else if !slices.Contains(lines, scope) {
			return fmt.Errorf("the CRD %s has no line %q: the sample is in the wrong scope", kind, scope)
		}
	}
	if !defined {
		return fmt.Errorf("the chart defines no CRD %s", kind)
	}
	body := map[string]any{}
	for f, v := range obj {
		if f != "apiVersion" && f != "kind" && f != "metadata" {
			body[f] = v
		}
	}
	if err := obsValidate(k, body, schema); err != nil {
		return err
	}
	return lockBounds(k, body, schema)
}

// lockBounds judges the minimum and the maximum of the numbers of v by the
// schema s, which obsValidate leaves out.
func lockBounds(p string, v any, s map[string]any) error {
	switch v := v.(type) {
	case json.Number:
		n, _ := v.Float64()
		if lo, ok := s["minimum"].(json.Number); ok {
			if f, _ := lo.Float64(); n < f {
				return fmt.Errorf("%s: %v is below the minimum %v", p, v, lo)
			}
		}
		if hi, ok := s["maximum"].(json.Number); ok {
			if f, _ := hi.Float64(); n > f {
				return fmt.Errorf("%s: %v is above the maximum %v", p, v, hi)
			}
		}
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		for _, k := range slices.Sorted(maps.Keys(v)) {
			sub, _ := props[k].(map[string]any)
			if err := lockBounds(p+"."+k, v[k], sub); err != nil {
				return err
			}
		}
	case []any:
		items, _ := s["items"].(map[string]any)
		for i, e := range v {
			if err := lockBounds(fmt.Sprintf("%s[%d]", p, i), e, items); err != nil {
				return err
			}
		}
	}
	return nil
}

// The check runs the report script of this repository; its self-test must pass.
func TestCtlLockScriptOfThisRepository(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..")
	cmd := exec.Command("python3")
	cmd.Args = append(cmd.Args, filepath.Join(root, ctlLockScript), "--self-test")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(lastLine(string(out)), "SELF-TEST OK") {
		t.Errorf("%s --self-test: %v\n%s", ctlLockScript, err, out)
	}
}
