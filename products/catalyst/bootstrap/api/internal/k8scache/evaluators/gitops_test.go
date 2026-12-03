package evaluators

import (
	"context"
	"strings"
	"testing"
)

// TestGitOpsInSync: gitops-in-sync passes a HelmRelease or Kustomization of
// Flux whose Ready condition is True, fails one whose Ready is False, and does
// not measure one whose Ready is Unknown or absent. A Kustomization of another
// group is no subject.
func TestGitOpsInSync(t *testing.T) {
	const hr, ks = "helm.toolkit.fluxcd.io/v2", "kustomize.toolkit.fluxcd.io/v1"
	for _, c := range []struct {
		name, apiVersion, kind string
		status                 map[string]any
		want                   Result
		says                   string
	}{
		{"release Ready", hr, "HelmRelease", ready("True", "UpgradeSucceeded", "Helm upgrade succeeded for release acme/web.v4", nil), ResultPass, "the HelmRelease is Ready"},
		{"release failed", hr, "HelmRelease", ready("False", "UpgradeFailed", "Helm upgrade failed: timed out waiting for the condition", nil), ResultFail,
			"the HelmRelease is not Ready: its Ready condition is False (UpgradeFailed: Helm upgrade failed: timed out waiting for the condition)"},
		{"release reconciling", hr, "HelmRelease", ready("Unknown", "Progressing", "Running 'upgrade' action", nil), ResultError, "has not concluded: its Ready condition is Unknown"},
		{"release with no status", hr, "HelmRelease", nil, ResultError, "its Ready condition is absent"},
		{"Kustomization applied", ks, "Kustomization", ready("True", "ReconciliationSucceeded", "Applied revision: main@sha1:abc", nil), ResultPass, "the Kustomization is Ready"},
		{"Kustomization failed", ks, "Kustomization", ready("False", "BuildFailed", "kustomize build failed", nil), ResultFail, "(BuildFailed: kustomize build failed)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := obj(c.apiVersion, c.kind, "flux-system", "web", nil, map[string]any{"interval": "10m"}, c.status)
			rows := NewGitOpsEvaluator(Config{Now: fixedNow}).Evaluate(context.Background(), nil, o)
			if len(rows) != 1 {
				t.Fatalf("%d rows, want 1", len(rows))
			}
			r := rows[0]
			if r.Policy != CheckGitOpsInSync || r.Result != c.want || !r.NextChange.IsZero() || !strings.Contains(r.Message, c.says) ||
				r.Resource.Kind != c.kind || r.Resource.Name != "web" || r.Namespace != "flux-system" {
				t.Fatalf("row %s %s on %s %s/%s, NextChange %v, message %q; want %s %s on %s flux-system/web, no NextChange, a message with %q",
					r.Policy, r.Result, r.Resource.Kind, r.Namespace, r.Resource.Name, r.NextChange.Time, r.Message, CheckGitOpsInSync, c.want, c.kind, c.says)
			}
		})
	}
	e := NewGitOpsEvaluator(Config{Now: fixedNow})
	other := obj("kustomize.config.k8s.io/v1beta1", "Kustomization", "flux-system", "web", nil, nil, ready("False", "x", "y", nil))
	if rows := e.Evaluate(context.Background(), nil, other); rows != nil {
		t.Fatalf("a Kustomization of the kustomize group gave %d rows, want none", len(rows))
	}
	rel := obj(hr, "HelmRelease", "flux-system", "web", nil, nil, nil)
	if got := e.Affected(nil, Event{Kind: "helmrelease", Object: rel}); len(got) != 1 || got[0] != (SubjectKey{"helmrelease", "flux-system", "web"}) {
		t.Fatalf("an event of the HelmRelease affects %v, want the HelmRelease itself", got)
	}
	if got := e.Affected(nil, Event{Kind: "certificate", Object: rel}); got != nil {
		t.Fatalf("an event of a Certificate affects %v, want nothing", got)
	}
}
