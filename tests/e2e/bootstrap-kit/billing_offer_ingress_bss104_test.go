// BSS-104 — billing (org-services) reads the committed offer from catalyst-api
// on 8080. catalyst-system is under the default deny of kit slot 26, whose
// allow-catalyst-system does not admit the billing pods, so ONE policy,
// templates/org-services/billing-offer-ingress.yaml, admits the read.
// This test holds that policy to exactly the billing pods, the catalyst-api
// pods and 8080/TCP, the label it selects by to the label billing's pods
// carry, and its rendering to where billing renders.
package bootstrapkit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	billingOfferPolicy   = "templates/org-services/billing-offer-ingress.yaml"
	billingOfferWorkload = "templates/org-services/billing.yaml"
)

// renderBillingOffer renders the policy and billing's Deployment with the
// given --set values; a template that renders nothing is an empty result.
func renderBillingOffer(t *testing.T, sets ...string) []map[string]any {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	chartDir := filepath.Join(repoRoot(t), "products", "catalyst", "chart")
	ensureChartDeps(t, helmBin, chartDir)
	var docs []map[string]any
	for _, tmpl := range []string{billingOfferPolicy, billingOfferWorkload} {
		args := []string{"template", "catalyst", "."}
		for _, s := range sets {
			args = append(args, "--set", s)
		}
		cmd := exec.Command(helmBin, append(args, "-s", tmpl)...) //nolint:gosec // helm on PATH or HELM_BIN, arguments fixed by the test
		cmd.Dir = chartDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			if strings.Contains(string(out), "could not find template") {
				continue // the template rendered nothing
			}
			t.Fatalf("helm template -s %s: %v\n%s", tmpl, err, out)
		}
		dec := yaml.NewDecoder(strings.NewReader(string(out)))
		for {
			var doc map[string]any
			if derr := dec.Decode(&doc); derr != nil {
				break
			}
			if doc != nil {
				docs = append(docs, doc)
			}
		}
	}
	return docs
}

func TestBillingOfferIngress_AdmitsOnlyBillingToCatalystAPI(t *testing.T) {
	docs := renderBillingOffer(t, "ingress.marketplace.enabled=true")

	var policies []map[string]any
	podLabel := ""
	for _, d := range docs {
		switch d["kind"] {
		case "CiliumNetworkPolicy":
			policies = append(policies, d)
		case "Deployment":
			meta, _ := d["metadata"].(map[string]any)
			if meta["name"] != "billing" {
				continue
			}
			spec, _ := d["spec"].(map[string]any)
			tmpl, _ := spec["template"].(map[string]any)
			tmeta, _ := tmpl["metadata"].(map[string]any)
			labels, _ := tmeta["labels"].(map[string]any)
			podLabel, _ = labels["app"].(string)
		}
	}
	if podLabel != "org-billing" {
		t.Errorf("billing's pods carry app=%q, want org-billing (the label the policy admits)", podLabel)
	}
	if len(policies) != 1 {
		t.Fatalf("rendered %d CiliumNetworkPolicy objects, want exactly 1", len(policies))
	}
	meta, _ := policies[0]["metadata"].(map[string]any)
	if meta["name"] != "baseline-allow-billing-offer" || meta["namespace"] != "catalyst-system" {
		t.Errorf("policy is %v/%v, want catalyst-system/baseline-allow-billing-offer", meta["namespace"], meta["name"])
	}
	// The whole spec, key for key: the catalyst-api pods; one ingress rule from
	// the billing pods only (never the whole namespace) of any mesh cluster;
	// 8080/TCP; no egress or deny section.
	want := `{"endpointSelector":{"matchLabels":{"app.kubernetes.io/name":"catalyst-api"}},` +
		`"ingress":[{"fromEndpoints":[{"matchExpressions":[{"key":"io.cilium.k8s.policy.cluster","operator":"Exists"}],` +
		`"matchLabels":{"k8s:app":"org-billing","k8s:io.kubernetes.pod.namespace":"org-services"}}],` +
		`"toPorts":[{"ports":[{"port":"8080","protocol":"TCP"}]}]}]}`
	if got, err := json.Marshal(policies[0]["spec"]); err != nil || string(got) != want {
		t.Errorf("spec =\n%s (%v)\nwant\n%s", got, err, want)
	}
}

// Where billing is not rendered, neither is its policy.
func TestBillingOfferIngress_OnlyWhereBillingRuns(t *testing.T) {
	for _, d := range renderBillingOffer(t) {
		if d["kind"] == "CiliumNetworkPolicy" || d["kind"] == "Deployment" {
			meta, _ := d["metadata"].(map[string]any)
			t.Errorf("with the marketplace off the chart still renders %v %v", d["kind"], meta["name"])
		}
	}
}
