package suite

import (
	"context"
	"encoding/json"
	"errors"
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
// values block is enabled and its validationActions are [Deny] (its
// validationFailureAction Enforce), or come from the action of a values block
// that is Enforce. The check's list is the set of those policies. A template
// of any other kind but MutatingPolicy fails the scan, which cannot judge it.
func TestPolicyWindowEnforcedIsTheChartsList(t *testing.T) {
	chart := filepath.Join("..", "..", "..", "..", "..", "platform", "kyverno-policies", "chart")
	values, err := os.ReadFile(filepath.Clean(filepath.Join(chart, "values.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	blocks, key, inside := map[string]map[string]string{}, "", false // the fields of each block under compliancePolicies
	block, field := regexp.MustCompile(`^  ([A-Za-z0-9]+):\s*$`), regexp.MustCompile(`^    (action|enabled):\s*(\S+)`)
	for _, line := range strings.Split(string(values), "\n") {
		switch m, f := block.FindStringSubmatch(line), field.FindStringSubmatch(line); {
		case regexp.MustCompile(`^[A-Za-z]`).MatchString(line):
			inside, key = strings.HasPrefix(line, "compliancePolicies:"), ""
		case inside && m != nil:
			key, blocks[m[1]] = m[1], map[string]string{}
		case inside && key != "" && f != nil:
			blocks[key][f[1]] = f[2]
		}
	}
	files, err := filepath.Glob(filepath.Join(chart, "templates", "baseline", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no template of the chart was read: %v", err)
	}
	read := func(re, text string) string {
		if m := regexp.MustCompile(re).FindStringSubmatch(text); m != nil {
			return m[1]
		}
		return ""
	}
	var enforced []string
	judged := 0
	for _, f := range files {
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		text := string(b)
		kind := read(`(?m)^kind: (\S+)$`, text)
		if kind == "MutatingPolicy" { // denies nothing
			continue
		}
		if kind != "ValidatingPolicy" && kind != "ClusterPolicy" {
			t.Fatalf("%s: kind %q: the scan judges a ValidatingPolicy or a ClusterPolicy and skips only a MutatingPolicy", f, kind)
		}
		judged++
		name := read(`(?m)^kind: `+kind+`\nmetadata:\n  name: (\S+)`, text)
		actions := read(`(?m)^  (?:validationActions|validationFailureAction): (.*)$`, text)
		gate := read(`\.Values\.compliancePolicies\.(\w+)\.enabled`, text)
		if name == "" || actions == "" || blocks[gate] == nil {
			t.Fatalf("%s: name %q, action %q, values block %q: the scan cannot judge it", f, name, actions, gate)
		}
		byValue := blocks[read(`\.Values\.compliancePolicies\.(\w+)\.action`, actions)]["action"] == "Enforce"
		if blocks[gate]["enabled"] == "true" && (actions == "[Deny]" || actions == "Enforce" || byValue) {
			enforced = append(enforced, name)
		}
	}
	slices.Sort(enforced)
	if want := slices.Sorted(slices.Values(policyWindowEnforced)); !slices.Equal(enforced, want) || judged < len(want) {
		t.Fatalf("the chart's %d validating policies enforce by default %v; the check lists %v", judged, enforced, want)
	}
}
