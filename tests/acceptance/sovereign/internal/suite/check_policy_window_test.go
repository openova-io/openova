package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// windowWorld is a Sovereign of two regions after hand-over. Its fault breaks
// one thing, in region b or in R6.
type windowWorld struct{ fault string }

// policy is one engine object; legacy objects are ClusterPolicies.
func (w windowWorld) policy(name string, enforce, legacy bool) obj {
	spec := obj{"validationActions": []string{"Audit"}}
	switch {
	case legacy && enforce:
		spec = obj{"validationFailureAction": "Enforce"}
	case legacy:
		spec = obj{"validationFailureAction": "Audit"}
	case enforce:
		spec = obj{"validationActions": []string{"Deny"}}
	}
	return obj{"metadata": obj{"name": name}, "spec": spec}
}

// kubectl answers as kubectl does: managedFields only with --show-managed-fields,
// and NotFound for a missing object read without --ignore-not-found.
func (w windowWorld) kubectl(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	b := r.ID == "region-b"
	switch args[1] {
	case hrResource:
		if args[2] != "bp-kyverno-policies" || !strings.Contains(strings.Join(args, " "), "-n flux-system") {
			return nil, errors.New("unexpected kubectl " + strings.Join(args, " "))
		}
		if b && w.fault == "unreachable" {
			return nil, errors.New("exit status 1: Unable to connect to the server")
		}
		if b && w.fault == "no-release" {
			if !slices.Contains(args, "--ignore-not-found") {
				return nil, errors.New(`exit status 1: Error from server (NotFound): not found`)
			}
			return nil, nil
		}
		values := obj{"sovereignConsume": policyWindowConsume}
		from := []obj{{"kind": "ConfigMap", "name": "compliance-policy-values", "valuesKey": "values.yaml", "optional": true}}
		fields := []obj{
			{"manager": "kustomize-controller", "operation": "Apply", "fieldsV1": obj{"f:spec": obj{"f:values": obj{}}}},
			{"manager": "helm-controller", "operation": "Update", "subresource": "status", "fieldsV1": obj{"f:status": obj{}}},
		}
		switch {
		case w.fault == "status-writer": // a program writes the status and labels, not the spec: allowed
			fields = append(fields, obj{"manager": "catalyst-api", "operation": "Update", "fieldsV1": obj{"f:metadata": obj{}, "f:status": obj{}}})
		case w.fault == "flux-spec": // helm-controller owns a field of the spec: allowed
			fields = append(fields, obj{"manager": "helm-controller", "operation": "Update", "fieldsV1": obj{"f:spec": obj{"f:suspend": obj{}}}})
		case w.fault == "bootstrap-true": // true leaves the window to the hand-over variable: allowed
			values["bootstrapMode"] = true
		case !b:
		case w.fault == "origin":
			values["sovereignConsume"] = "origin"
		case w.fault == "bootstrap-false":
			values["bootstrapMode"] = false
		case w.fault == "bootstrap-null": // Helm deletes the chart's default true
			values["bootstrapMode"] = nil
		case w.fault == "bootstrap-zero":
			values["bootstrapMode"] = 0
		case w.fault == "bootstrap-empty":
			values["bootstrapMode"] = ""
		case w.fault == "document-secret":
			from = append(from, obj{"kind": "Secret", "name": "policy-values"})
		case w.fault == "document-targetpath": // its flat value false lands on bootstrapMode
			from = append(from, obj{"kind": "ConfigMap", "name": "compliance-policy-values", "valuesKey": "bootstrapMode", "targetPath": "compliancePolicies.bootstrapMode"})
		case w.fault == "no-values-key": // Flux reads the key values.yaml
			delete(from[0], "valuesKey")
		case w.fault == "patched":
			fields = append(fields, obj{"manager": "catalyst-api/phase2b-policy-enforce-flip", "operation": "Update", "fieldsV1": obj{"f:spec": obj{"f:values": obj{}}}})
		case w.fault == "no-managers":
			fields = nil
		}
		meta := obj{"name": policyWindowRelease, "namespace": policyWindowNamespace}
		if slices.Contains(args, "--show-managed-fields") {
			meta["managedFields"] = fields
		}
		return json.Marshal(obj{"metadata": meta, "spec": obj{"values": obj{"compliancePolicies": values}, "valuesFrom": from}})
	case "configmap":
		if args[2] != "compliance-policy-values" || !strings.Contains(strings.Join(args, " "), "-n flux-system") || !slices.Contains(args, "--ignore-not-found") {
			return nil, errors.New("unexpected kubectl " + strings.Join(args, " "))
		}
		data := obj{"values.yaml": "{}\n"} // the document the API aligns every region to
		switch {
		case w.fault == "bootstrap-true":
			data["values.yaml"] = "compliancePolicies:\n  bootstrapMode: true\n  probesPresent:\n    action: Audit\n"
		case b && (w.fault == "document-false" || w.fault == "no-values-key"): // the document of the local pack
			data["values.yaml"] = "compliancePolicies:\n  bootstrapMode: false\n  forbidNodePortService:\n    action: Enforce\n"
		case b && w.fault == "document-refused": // an anchor, which the parser refuses, beside a false
			data["values.yaml"] = "compliancePolicies:\n  bootstrapMode: false\n  probesPresent: &probe\n    action: Audit\n"
		case b && w.fault == "document-targetpath":
			data["bootstrapMode"] = "false"
		case b && w.fault == "key-missing":
			data = obj{"other.yaml": "{}\n"}
		case b && w.fault == "document-unreadable":
			return nil, errors.New(`exit status 1: Error from server (Forbidden): configmaps "compliance-policy-values" is forbidden`)
		case b && w.fault == "no-document": // optional: absent, it sets nothing
			return nil, nil
		}
		return json.Marshal(obj{"metadata": obj{"name": args[2]}, "data": data})
	case validatingPolicies:
		if w.fault == "legacy" || b && w.fault == "neither" {
			return nil, errors.New(`exit status 1: error: ` + notServed + ` "` + args[1] + `"`)
		}
		items := []obj{w.policy("topology-spread", false, false)} // a policy whose default is audit
		for _, name := range policyWindowEnforced {
			switch {
			case b && w.fault == "missing" && name == "forbid-nodeport-service":
			case w.fault == "both" && name == "probes-present": // only its legacy object exists
			case b && (w.fault == "audit" || w.fault == "stale-legacy") && name == "flux-managed":
				items = append(items, w.policy(name, false, false))
			default:
				items = append(items, w.policy(name, true, false))
			}
		}
		return []byte(kubeList(items...)), nil
	case legacyPolicies:
		if w.fault != "legacy" && w.fault != "both" && w.fault != "stale-legacy" {
			return nil, errors.New(`exit status 1: error: ` + notServed + ` "` + args[1] + `"`)
		}
		items := []obj{}
		for _, name := range policyWindowEnforced {
			enforce := !b || name != "probes-present"
			switch w.fault {
			case "both": // served beside the ValidatingPolicies: only probes-present enforces
				enforce = name == "probes-present"
			case "stale-legacy": // a stale object enforces beside region b's auditing flux-managed
				enforce = b && name == "flux-managed"
			}
			items = append(items, w.policy(name, enforce, true))
		}
		return []byte(kubeList(items...)), nil
	}
	return nil, errors.New("unexpected kubectl " + strings.Join(args, " "))
}

// ServeHTTP is R6: each policy in the clusters of the two regions.
func (w windowWorld) ServeHTTP(rw http.ResponseWriter, _ *http.Request) {
	items := []obj{}
	for _, name := range append([]string{"topology-spread"}, policyWindowEnforced...) {
		rows, clusters := []obj{}, []string{"sovereign-x", "dep-region-b"}
		if w.fault == "r6-extra-region" && name == "probes-present" {
			clusters = append(clusters, "dep-region-c")
		}
		for i, cluster := range clusters {
			row := obj{"region": cluster, "state": "default", "mode": modeEnforce}
			switch {
			case name == "topology-spread":
				row["mode"] = modeAudit
			case w.fault == "r6-wrong-region" && i == 1:
				row["region"] = "dep-region-c"
			case i == 0:
			case w.fault == "r6-audit" && name == "image-tag-pinned":
				row["mode"], row["state"] = modeAudit, "requested"
			case w.fault == "r6-no-mode" && name == "harbor-proxy-pull":
				row["mode"], row["modeReason"] = nil, "the engine of the region cannot be read"
			}
			if w.fault != "r6-one-region" || name != "substrate-stays-on-host" || i == 0 {
				rows = append(rows, row)
			}
		}
		if w.fault != "r6-missing" || name != "cilium-l7-mtls" {
			items = append(items, obj{"name": name, "regions": rows})
		}
	}
	_ = json.NewEncoder(rw).Encode(obj{"items": items})
}

// TestPolicyWindowCheck runs the check against each fault. A comment names the
// change to the check (the mutant) that a case catches.
func TestPolicyWindowCheck(t *testing.T) {
	for fault, want := range map[string]string{
		"":               "",
		"status-writer":  "",
		"flux-spec":      "",
		"bootstrap-true": "",
		"no-document":    "",
		// An enforcing ValidatingPolicy beside an auditing ClusterPolicy. Catches:
		// fail when either object audits, or judge the ClusterPolicy first.
		"both":   "",
		"legacy": "region region-b: probes-present carries audit",
		// An auditing ValidatingPolicy beside an enforcing ClusterPolicy. Catches:
		// pass when either object enforces.
		"stale-legacy":    "region region-b: flux-managed carries audit",
		"origin":          `region region-b: spec.values.compliancePolicies.sovereignConsume is "origin", want "local"`,
		"bootstrap-false": "region region-b: spec.values sets compliancePolicies.bootstrapMode to false",
		// Catches: null taken as unset (`!set || mode == nil`).
		"bootstrap-null": "region region-b: spec.values sets compliancePolicies.bootstrapMode to <nil>: a value closes the window",
		// Catches: only false closes the window (0 and "" taken as unset).
		"bootstrap-zero":  "region region-b: spec.values sets compliancePolicies.bootstrapMode to 0: a value closes the window",
		"bootstrap-empty": "region region-b: spec.values sets compliancePolicies.bootstrapMode to : a value closes the window",
		"document-false":  "region region-b: ConfigMap flux-system/compliance-policy-values values.yaml sets compliancePolicies.bootstrapMode to false",
		// Catches: a default key other than values.yaml for an entry without valuesKey.
		"no-values-key": "region region-b: ConfigMap flux-system/compliance-policy-values values.yaml sets compliancePolicies.bootstrapMode to false",
		// Catches: a ConfigMap that cannot be read taken as absent (`if err != nil { continue }`).
		"document-unreadable": `configmaps "compliance-policy-values" is forbidden`,
		// Catches: a document the parser refuses taken as setting nothing.
		"document-refused": "region region-b: ConfigMap flux-system/compliance-policy-values values.yaml cannot be read: line 3",
		// Catches: an existing ConfigMap without the key taken as absent.
		"key-missing":     "region region-b: ConfigMap flux-system/compliance-policy-values values.yaml is missing: the ConfigMap has no key values.yaml, and Flux fails the release",
		"document-secret": "region region-b: the release merges Secret flux-system/policy-values values.yaml, which this check does not read",
		// Catches: a ConfigMap merged at a targetPath read as a whole values document.
		"document-targetpath": "region region-b: the release merges ConfigMap flux-system/compliance-policy-values bootstrapMode, which this check does not read",
		"patched":             "region region-b: managers other than Flux own fields of the spec: catalyst-api/phase2b-policy-enforce-flip (Update)",
		"no-managers":         "region region-b: nothing was measured: kubectl showed no field manager",
		"no-release":          "region region-b has no HelmRelease flux-system/bp-kyverno-policies",
		"unreachable":         "Unable to connect to the server",
		"audit":               "region region-b: flux-managed carries audit",
		"missing":             "region region-b: holds no policy object forbid-nodeport-service",
		"neither":             "region region-b serves neither",
		"r6-audit":            "R6 shows image-tag-pinned in region dep-region-b as audit (requested)",
		"r6-no-mode":          "R6 shows no mode of harbor-proxy-pull in region dep-region-b: the engine of the region cannot be read",
		"r6-one-region":       "R6 lists substrate-stays-on-host in the regions [sovereign-x] for the run's 2",
		"r6-wrong-region":     "leaving out [region-b]",
		"r6-extra-region":     "R6 lists probes-present in the regions [sovereign-x dep-region-b dep-region-c] for the run's 2",
		"r6-missing":          "R6 does not list cilium-l7-mtls",
	} {
		t.Run(fault, func(t *testing.T) {
			w := windowWorld{fault: fault}
			srv := httptest.NewServer(w)
			defer srv.Close()
			c := policyWindowCheck{kubectl: w.kubectl}
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
			failed := strings.Join(failedSteps(r), " | ")
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(failed, want) {
				t.Fatalf("status %s, failed steps %q; want failed steps that hold %q (empty: PASS)", res.Status, failed, want)
			}
			if steps := len(r.run.Steps); steps != 5 {
				t.Fatalf("the check recorded %d steps; want 5: two in each region and one of R6", steps)
			}
			if want != "" && strings.Contains(failed, "region region-a") {
				t.Fatalf("a fault of region b failed region a too: %q", failed)
			}
		})
	}
	if c, ok := registry[policyWindowID].(policyWindowCheck); !ok || reflect.ValueOf(c.kubectl).Pointer() != reflect.ValueOf(kube.Region.Run).Pointer() {
		t.Fatal("the registry must hold CMP-G26 with kube.Region.Run")
	}
}

// TestPolicyWindowEnforcedIsTheChartsList reads the chart: a ValidatingPolicy
// or legacy ClusterPolicy of templates/baseline enforces by default when its
// switch is on and the action it renders once the window is closed by
// sovereignConsume local is [Deny] (validationFailureAction Enforce).
// chartEnforcedPolicies reads each template the way the chart renders it; the
// check's list is the set of those policies.
// A template the scan cannot judge fails it, naming the file.
func TestPolicyWindowEnforcedIsTheChartsList(t *testing.T) {
	chart := filepath.Join("..", "..", "..", "..", "..", "platform", "kyverno-policies", "chart")
	enforced, err := chartEnforcedPolicies(chart)
	if err != nil {
		t.Fatal(err)
	}
	if want := slices.Sorted(slices.Values(policyWindowEnforced)); !slices.Equal(enforced, want) {
		t.Fatalf("the chart's policies that enforce by default are %v; the check lists %v", enforced, want)
	}
}

// chartEnforcedPolicies reads the chart in dir: the sorted names of the
// policies of templates/baseline that enforce by default. Every template is
// judged; the first one policyTemplateEnforces cannot judge, or that cannot be
// read, is the error, naming the file.
func chartEnforcedPolicies(dir string) ([]string, error) {
	values, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "values.yaml")))
	if err != nil {
		return nil, err
	}
	blocks := policyValueBlocks(string(values))
	files, err := filepath.Glob(filepath.Join(dir, "templates", "baseline", "*.yaml"))
	if len(files) == 0 {
		return nil, errors.Join(fmt.Errorf("%s: no template under templates/baseline", dir), err)
	}
	var enforced []string
	for _, f := range files {
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			return nil, err
		}
		name, on, err := policyTemplateEnforces(f, string(b), blocks)
		if err != nil {
			return nil, err
		}
		if on {
			enforced = append(enforced, name)
		}
	}
	slices.Sort(enforced)
	return enforced, nil
}

// policyValueBlocks reads the enabled and action fields of the policy
// switches of the chart's values: each top-level block that holds the fields
// itself, such as imageVerification (fields two spaces deep), and each block
// under compliancePolicies, keyed compliancePolicies.<block> (fields four
// spaces deep). A field at any other depth belongs to a block inside the
// switch and is not the switch's own.
func policyValueBlocks(values string) map[string]map[string]string {
	blocks, top, key, depth := map[string]map[string]string{}, "", "", 0
	head, block := regexp.MustCompile(`^([A-Za-z0-9]+):\s*$`), regexp.MustCompile(`^  ([A-Za-z0-9]+):\s*$`)
	field := regexp.MustCompile(`^( +)(action|enabled):\s*(\S+)`)
	for _, line := range strings.Split(values, "\n") {
		h, m, f := head.FindStringSubmatch(line), block.FindStringSubmatch(line), field.FindStringSubmatch(line)
		switch {
		case regexp.MustCompile(`^[A-Za-z]`).MatchString(line): // a top-level key ends the block before it
			top, key, depth = "", "", 0
			if h != nil {
				top, key, depth = h[1], h[1], 2
			}
		case top == "compliancePolicies" && m != nil:
			key, depth = top+"."+m[1], 4
		case f != nil && len(f[1]) == depth:
			if blocks[key] == nil {
				blocks[key] = map[string]string{}
			}
			blocks[key][f[2]] = f[3]
		}
	}
	return blocks
}

// policyTemplate is a ValidatingPolicy of templates/baseline named after the
// compliancePolicies block whose switch it reads, with the given action.
func policyTemplate(block, actions string) string {
	return "{{- if .Values.compliancePolicies." + block + ".enabled -}}\napiVersion: policies.kyverno.io/v1\nkind: ValidatingPolicy\nmetadata:\n  name: " + block + "\nspec:\n  validationActions: " + actions + "\n{{- end -}}\n"
}

// TestChartEnforcedPoliciesJudgesEveryTemplate builds a chart in a temporary
// folder: the policies that enforce are read from it by name, and a template
// the scan cannot judge or cannot read, a chart without templates and a chart
// without values each fail, naming what is wrong.
func TestChartEnforcedPoliciesJudgesEveryTemplate(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(files map[string]string)
		want   []string
		err    string // what the error names; "" for none
	}{
		{"the policies that enforce, by name", func(map[string]string) {}, []string{"fluxManaged", "pdb"}, ""},
		{"a template the scan cannot judge", func(f map[string]string) {
			f["templates/baseline/05-unread.yaml"] = policyTemplate("pdb", "{{ .Values.mode }}")
		}, nil, "05-unread.yaml"},
		{"a template that cannot be read", func(f map[string]string) { f["templates/baseline/05-folder.yaml/inside"] = "" }, nil, "05-folder.yaml: is a directory"},
		{"a chart without templates", func(f map[string]string) {
			for k := range f {
				if k != "values.yaml" {
					delete(f, k)
				}
			}
		}, nil, "no template under templates/baseline"},
		{"a chart without values", func(f map[string]string) { delete(f, "values.yaml") }, nil, "values.yaml"},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := map[string]string{
				"values.yaml":                         "compliancePolicies:\n  fluxManaged:\n    enabled: true\n    action: Enforce\n  pdb:\n    enabled: true\n    action: Audit\n",
				"templates/baseline/01-pdb.yaml":      policyTemplate("pdb", "[Deny]"),
				"templates/baseline/02-flux.yaml":     policyTemplate("fluxManaged", "[Deny]"),
				"templates/baseline/03-pdb-mode.yaml": policyTemplate("pdb", `{{ include "bp-kyverno-policies.actions" (dict "ctx" . "policy" .Values.compliancePolicies.pdb.action) }}`),
				"templates/baseline/04-label.yaml":    "kind: MutatingPolicy\nmetadata:\n  name: app-label\n",
			}
			c.change(files)
			dir := t.TempDir()
			for name, text := range files {
				p := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := chartEnforcedPolicies(dir)
			if (err != nil) != (c.err != "") || err != nil && !strings.Contains(err.Error(), c.err) {
				t.Fatalf("error %v; want one naming %q", err, c.err)
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("enforced %v; want %v", got, c.want)
			}
		})
	}
}

// policyTemplateEnforces judges one template of templates/baseline the way the
// chart renders it: the policy's name and whether it enforces by default. A
// MutatingPolicy denies nothing, so it never enforces.
//
// The switch is .Values.compliancePolicies.<block>.enabled, or the enabled
// field of a variable bound to a top-level block of the values
// ({{- $iv := .Values.imageVerification -}} and {{- if $iv.enabled -}}).
// The action is one of:
//   - a literal: [Deny] or Enforce enforces, [Audit] or Audit does not;
//   - the action of a compliancePolicies block (the chart passes it to the
//     window helper bp-kyverno-policies.actions): Enforce enforces;
//   - a variable bound to the window helper bp-kyverno-policies.action over a
//     ternary on the switch's own action field (Deny gives Enforce): the
//     ternary's result is what the helper renders once the window is closed,
//     and Enforce enforces;
//   - a variable bound the same way to the image helper
//     bp-kyverno-policies.imageActions (the ImageValidatingPolicy
//     cosign-verified): it renders [Audit] for any sovereignConsume other
//     than origin whatever the ternary gives, so it does not enforce in the
//     posture the policy-window check measures.
//
// Anything else, a helper of another name among them, is an error that names
// the file.
func policyTemplateEnforces(file, text string, blocks map[string]map[string]string) (name string, enforced bool, err error) {
	read := func(re, s string) string {
		if m := regexp.MustCompile(re).FindStringSubmatch(s); m != nil {
			return m[1]
		}
		return ""
	}
	kind := read(`(?m)^kind: (\S+)$`, text)
	if kind == "MutatingPolicy" {
		return "", false, nil
	}
	if kind != "ValidatingPolicy" && kind != "ImageValidatingPolicy" && kind != "ClusterPolicy" {
		return "", false, fmt.Errorf("%s: kind %q: the scan judges a ValidatingPolicy, an ImageValidatingPolicy or a ClusterPolicy and skips only a MutatingPolicy", file, kind)
	}
	name = read(`(?m)^kind: `+kind+`\nmetadata:\n  name: (\S+)`, text)
	actions := read(`(?m)^  (?:validationActions|validationFailureAction): (.*)$`, text)
	gate, bound := read(`\.Values\.(compliancePolicies\.\w+)\.enabled`, text), ""
	if gate == "" { // the switch of a variable bound to a top-level block
		bound = read(`(?m)^\{\{-? if \$(\w+)\.enabled -?\}\}$`, text)
		gate = read(`(?m)^\{\{-? \$`+bound+` := \.Values\.(\w+) -?\}\}$`, text)
	}
	if name == "" || blocks[gate] == nil {
		return name, false, fmt.Errorf("%s: name %q, action %q, values block %q: the scan cannot judge it", file, name, actions, gate)
	}
	on := blocks[gate]["enabled"] == "true"
	byBlock, variable := read(`\.Values\.(compliancePolicies\.\w+)\.action`, actions), read(`^\{\{ \$(\w+) \}\}$`, actions)
	switch {
	case actions == "[Deny]" || actions == "Enforce":
		return name, on, nil
	case actions == "[Audit]" || actions == "Audit":
		return name, false, nil
	case blocks[byBlock] != nil:
		return name, on && blocks[byBlock]["action"] == "Enforce", nil
	case bound != "":
		m := regexp.MustCompile(`(?m)^\{\{-? \$` + variable + ` := include "bp-kyverno-policies\.(\w+)" \(dict "ctx" \. "policy" \(ternary "(\w+)" "(\w+)" \(eq \$(\w+) "(\w+)"\)\)\) -?\}\}$`).FindStringSubmatch(text)
		if m != nil && (m[1] == "action" || m[1] == "imageActions") && regexp.MustCompile(`(?m)^\{\{-? \$`+m[4]+` := \$`+bound+`\.action -?\}\}$`).MatchString(text) {
			mode := m[3]
			if blocks[gate]["action"] == m[5] {
				mode = m[2]
			}
			return name, on && m[1] == "action" && mode == "Enforce", nil
		}
	}
	return name, false, fmt.Errorf("%s: action %q is no literal, no action of a values block and no variable bound to bp-kyverno-policies.action or bp-kyverno-policies.imageActions over the switch's own action: the scan cannot judge it", file, actions)
}

// TestPolicyTemplateEnforcesReadsEachForm judges one template of each form the
// chart uses, and each way a template can leave those forms, against values
// written here: a rule bound to the window helper enforces only when its own
// switch is on and its action is Deny, one bound to the image helper never
// enforces under sovereignConsume local, and a template the scan cannot read,
// a helper of another name among them, is an error that names the file.
func TestPolicyTemplateEnforcesReadsEachForm(t *testing.T) {
	const values = "compliancePolicies:\n  bootstrapMode: true\n  fluxManaged:\n    enabled: true\n    action: Enforce\n    exceptions:\n      enabled: false\n  pdb:\n    enabled: true\n    action: Audit\n  forbidNodePortService:\n    enabled: false\n    action: Enforce\n" +
		"imageVerification:\n  enabled: %s\n  action: %s\n  nested:\n    enabled: false\n    action: Audit\nbanner: |\n  enabled: false\ncleanupPolicies:\n  enabled: true\n"
	const signed = "{{- $iv := .Values.imageVerification -}}\n{{- if $iv.enabled -}}\n{{- $action := $iv.action -}}\n" +
		"{{- $mode := include \"bp-kyverno-policies.action\" (dict \"ctx\" . \"policy\" (ternary \"Enforce\" \"Audit\" (eq $action \"Deny\"))) -}}\n" +
		"apiVersion: kyverno.io/v1\nkind: ClusterPolicy\nmetadata:\n  name: cosign-verified\nspec:\n  validationFailureAction: {{ $mode }}\n{{- end -}}\n"
	newKind := strings.NewReplacer("apiVersion: kyverno.io/v1\nkind: ClusterPolicy", "apiVersion: policies.kyverno.io/v1\nkind: ImageValidatingPolicy", "validationFailureAction", "validationActions")
	image := newKind.Replace(strings.Replace(signed, `include "bp-kyverno-policies.action"`, `include "bp-kyverno-policies.imageActions"`, 1))
	helper := func(block string) string {
		return `{{ include "bp-kyverno-policies.actions" (dict "ctx" . "policy" .Values.compliancePolicies.` + block + `.action) }}`
	}
	legacy := func(block, action string) string {
		return strings.NewReplacer("kind: ValidatingPolicy", "kind: ClusterPolicy", "validationActions", "validationFailureAction").Replace(policyTemplate(block, action))
	}
	for _, c := range []struct {
		name, enabled, action, text, policy string
		enforced, err                       bool
	}{
		{"signature rule in Deny enforces", "true", "Deny", signed, "cosign-verified", true, false},
		{"signature rule in Audit does not", "true", "Audit", signed, "cosign-verified", false, false},
		{"signature rule switched off does not", "false", "Deny", signed, "cosign-verified", false, false},
		{"the ternary is read as written", "true", "Deny", strings.Replace(signed, `ternary "Enforce" "Audit"`, `ternary "Audit" "Enforce"`, 1), "cosign-verified", false, false},
		{"a mode around the window helper", "true", "Deny", strings.Replace(signed, `include "bp-kyverno-policies.action" (dict "ctx" . "policy" (ternary "Enforce" "Audit" (eq $action "Deny")))`, `ternary "Enforce" "Audit" (eq $action "Deny")`, 1), "cosign-verified", false, true},
		{"an action of another switch", "true", "Deny", strings.Replace(signed, "$action := $iv.action", "$action := $other.action", 1), "cosign-verified", false, true},
		{"an action of another variable", "true", "Deny", strings.Replace(signed, "validationFailureAction: {{ $mode }}", "validationFailureAction: {{ $other }}", 1), "cosign-verified", false, true},
		{"a switch of a variable bound to nothing", "true", "Deny", strings.NewReplacer("$iv.enabled", "$other.enabled", "$iv.action", "$other.action").Replace(signed), "cosign-verified", false, true},
		{"a switch of a block the values lack", "true", "Deny", strings.Replace(signed, ".Values.imageVerification", ".Values.imageSigning", 1), "cosign-verified", false, true},
		{"no switch the scan reads", "true", "Deny", strings.Replace(signed, "{{- if $iv.enabled -}}", "{{- if $iv.on -}}", 1), "cosign-verified", false, true},
		{"a variable action under a compliancePolicies switch", "true", "Deny", strings.NewReplacer("{{- if $iv.enabled -}}", "{{- if .Values.compliancePolicies.pdb.enabled -}}", "$action := $iv.action", "$action := $.action").Replace(signed), "cosign-verified", false, true},
		{"image helper in Deny does not enforce under local", "true", "Deny", image, "cosign-verified", false, false},
		{"image helper in Audit does not enforce", "true", "Audit", image, "cosign-verified", false, false},
		{"image helper over another switch's action", "true", "Deny", strings.Replace(image, "$action := $iv.action", "$action := $other.action", 1), "cosign-verified", false, true},
		{"the image helper by its legacy name", "true", "Deny", strings.Replace(image, "imageActions", "imageAction", 1), "cosign-verified", false, true},
		{"an ImageValidatingPolicy on the window helper in Deny enforces", "true", "Deny", newKind.Replace(signed), "cosign-verified", true, false},
		{"a helper the scan does not know", "true", "Deny", strings.Replace(signed, `include "bp-kyverno-policies.action"`, `include "bp-kyverno-policies.strictAction"`, 1), "cosign-verified", false, true},
		{"block action Enforce", "true", "Audit", policyTemplate("fluxManaged", helper("fluxManaged")), "fluxManaged", true, false},
		{"block action Audit", "true", "Audit", policyTemplate("pdb", helper("pdb")), "pdb", false, false},
		{"block action Enforce switched off", "true", "Audit", policyTemplate("forbidNodePortService", helper("forbidNodePortService")), "forbidNodePortService", false, false},
		{"an action of a block the values lack", "true", "Audit", policyTemplate("pdb", helper("imageTagPinned")), "pdb", false, true},
		{"literal Deny", "true", "Audit", policyTemplate("fluxManaged", "[Deny]"), "fluxManaged", true, false},
		{"literal Deny switched off", "true", "Audit", policyTemplate("forbidNodePortService", "[Deny]"), "forbidNodePortService", false, false},
		{"literal Audit", "true", "Audit", policyTemplate("fluxManaged", "[Audit]"), "fluxManaged", false, false},
		{"legacy literal Enforce", "true", "Audit", legacy("fluxManaged", "Enforce"), "fluxManaged", true, false},
		{"legacy literal Audit", "true", "Audit", legacy("fluxManaged", "Audit"), "fluxManaged", false, false},
		{"an action the scan cannot read", "true", "Audit", policyTemplate("fluxManaged", "{{ .Values.mode }}"), "fluxManaged", false, true},
		{"a policy without a name", "true", "Audit", strings.Replace(policyTemplate("fluxManaged", "[Deny]"), "  name: fluxManaged\n", "", 1), "", false, true},
		{"a MutatingPolicy denies nothing", "true", "Audit", "kind: MutatingPolicy\nmetadata:\n  name: app-label\n", "", false, false},
		{"another kind", "true", "Audit", strings.Replace(policyTemplate("fluxManaged", "[Deny]"), "kind: ValidatingPolicy", "kind: Deployment", 1), "", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			blocks := policyValueBlocks(fmt.Sprintf(values, c.enabled, c.action))
			name, enforced, err := policyTemplateEnforces("templates/baseline/99-case.yaml", c.text, blocks)
			if (err != nil) != c.err || err != nil && !strings.Contains(err.Error(), "templates/baseline/99-case.yaml") {
				t.Fatalf("error %v; want one naming the file: %v", err, c.err)
			}
			if name != c.policy || enforced != c.enforced {
				t.Fatalf("policy %q enforced %v; want %q, %v", name, enforced, c.policy, c.enforced)
			}
		})
	}
	// The fields of a block inside a switch, and text that only looks like a
	// field, are not a switch's own.
	want := map[string]map[string]string{
		"compliancePolicies.fluxManaged":           {"enabled": "true", "action": "Enforce"},
		"compliancePolicies.pdb":                   {"enabled": "true", "action": "Audit"},
		"compliancePolicies.forbidNodePortService": {"enabled": "false", "action": "Enforce"},
		"imageVerification":                        {"enabled": "true", "action": "Deny"},
		"cleanupPolicies":                          {"enabled": "true"},
	}
	if b := policyValueBlocks(fmt.Sprintf(values, "true", "Deny")); !reflect.DeepEqual(b, want) {
		t.Fatalf("the values were read as %v; want %v", b, want)
	}
}
