package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The cutover's steps are named, never numbered: its chart lost and gained
// steps, so a number in a comment points a reader at another step, or at none.
// These files name a step of the cutover in a comment or a document line.
var cutoverStepFiles = []string{
	"core/cmd/sovereign-ops/internal/closure/closure.go",
	"core/controllers/organization/cmd/main.go",
	"core/controllers/organization/internal/controller/organization_controller.go",
	"core/controllers/organization/internal/gitops/cutover_aware_vcluster_5439.go",
	"core/controllers/organization/internal/gitops/manifests.go",
	"core/controllers/organization/internal/gitops/manifests_test.go",
	"core/controllers/pkg/gitea/followers.go",
	"core/services/catalyst-catalog/internal/source/sovereign.go",
	"docs/STATUS.md",
	"platform/gitea/chart/values.yaml",
	"products/catalyst/bootstrap/api/internal/handler/auth_handover.go",
	"products/catalyst/bootstrap/api/internal/handler/clustermesh_primary_kubeconfig.go",
	"products/catalyst/bootstrap/api/internal/handler/cutover_chart_floor.go",
	"products/catalyst/bootstrap/api/internal/handler/cutover_engine_lease.go",
	"products/catalyst/bootstrap/api/internal/handler/cutover_secondary_kubeconfigs.go",
	"products/catalyst/bootstrap/api/internal/handler/organization_gitops.go",
	"products/catalyst/bootstrap/api/internal/handler/phase1_watch.go",
	"products/catalyst/bootstrap/api/internal/handler/sovereign_self.go",
	"products/catalyst/bootstrap/api/internal/handler/tofu_archive_handover_export.go",
	"products/catalyst/bootstrap/api/internal/handoverjwt/signer.go",
	"products/catalyst/bootstrap/api/internal/k8scache/factory.go",
	"products/catalyst/bootstrap/api/internal/lifecycle/release.go",
	"products/catalyst/bootstrap/api/internal/lifecycle/release_credential.go",
	"products/catalyst/bootstrap/api/internal/lifecycle/release_job.go",
	"products/catalyst/bootstrap/api/internal/orgtenantrepos/vcluster_registry.go",
	"products/catalyst/bootstrap/api/internal/registrypivot/registrypivot.go",
	"scripts/check-crossplane-gvk.sh",
	"scripts/check-cutover-version-floor.py",
	"scripts/check-freshprov-image-registry.sh",
	"scripts/check-helmrepo-auth-coverage.py",
	"scripts/check-image-pins-resolvable.sh",
	"scripts/check-kyverno-proxy-images.sh",
	"scripts/check-live-newapi-sso-version.sh",
	"scripts/check-no-credential-prefix-logging.sh",
	"scripts/check-per-region-role-secrets.sh",
	"scripts/check-registry-drain.sh",
	"scripts/check-sibling-chart-builds.py",
	"scripts/check-train-coherent.sh",
	"scripts/check-umbrella-republish-gate.py",
	"scripts/cloudinit-size-check.py",
	"scripts/cloudinit-size-check.sh",
	"scripts/drive-cutover.sh",
	"scripts/expected-bootstrap-deps.yaml",
	"scripts/lint-cloudinit.sh",
	"scripts/values-image-pins.sh",
	"tools/guards/README.md",
	"tools/guards/cmd/image-path/main.go",
	"tools/guards/cmd/pull-credentials/main.go",
}

// otherNumbers are the lines that keep a number: a step of something else, a
// value a program reads or prints, or a line an acceptance command holds.
var otherNumbers = map[string][]string{
	"core/controllers/organization/internal/controller/organization_controller.go": {
		"vCluster manifest from step 3", "re-ran step-3's", "the owner grants (step 4)",
	},
	"core/controllers/organization/internal/gitops/manifests.go": {"(SEC-140 step 2)"},
	"docs/STATUS.md": {"| Test/walk Sovereigns ("},
	"products/catalyst/bootstrap/api/internal/handler/auth_handover.go": {
		"Extracted from AuthHandover step 6", "cannot be driven to step 6",
	},
	"products/catalyst/bootstrap/api/internal/handler/sovereign_self.go": {
		"Step 1.5: read", "Step 2: store fallback", "Step 3: still no id",
	},
	"products/catalyst/bootstrap/api/internal/handler/tofu_archive_handover_export.go": {
		"token-source=self-sovereign-cutover-step-09",
	},
	"scripts/check-cutover-version-floor.py": {`"0.1.171 (#5710) is where step-06`},
}

var numberedStep = regexp.MustCompile(`(?i)\bsteps?[- ]?(0?[1-9]|1[01])\b|\b\d+-step (cutover|chain)\b`)

// remark is the part of a line a reader reads as prose: the comment of a
// program or a YAML file, the whole line of a document or of a Python file
// (whose docstrings carry no mark of their own).
func remark(path, line string) string {
	mark := "#"
	switch filepath.Ext(path) {
	case ".md", ".py":
		return line
	case ".go":
		mark = "//"
	}
	if s := strings.TrimSpace(line); strings.HasPrefix(s, mark) {
		return s
	}
	if _, after, ok := strings.Cut(line, " "+mark+" "); ok {
		return after
	}
	return ""
}

func TestCutoverStepsAreNamedNotNumbered(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	for _, path := range cutoverStepFiles {
		raw, err := os.ReadFile(filepath.Join(root, path)) // #nosec G304 -- a fixed list of this repository's own files
		if err != nil {
			t.Fatal(err)
		}
		used := map[string]bool{}
		for i, line := range strings.Split(string(raw), "\n") {
			found := numberedStep.FindString(remark(path, line))
			if found == "" {
				continue
			}
			kept := false
			for _, o := range otherNumbers[path] {
				if strings.Contains(line, o) {
					kept, used[o] = true, true
				}
			}
			if !kept {
				t.Errorf("%s:%d: %q: name the cutover's step by its name", path, i+1, found)
			}
		}
		for _, o := range otherNumbers[path] {
			if !used[o] {
				t.Errorf("%s: no numbered line holds %q any more: take it out of otherNumbers", path, o)
			}
		}
	}
}

func TestNumberedStepIsFoundInARemarkOnly(t *testing.T) {
	for _, c := range []struct {
		path, line string
		want       bool
	}{
		{"a.go", "\t// cutover Step-04 flips it", true},
		{"a.go", "\tx := 1 // read by step 03", true},
		{"a.go", `	return "the candidate's step 03"`, false},
		{"a.go", "\t// the step registry-pivot flips it", false},
		{"a.sh", "# (cutover step 08) removes", true},
		{"a.sh", `render "step 08"`, false},
		{"a.sh", "# render_step08: the Job", false},
		{"a.py", "  * step-06 rewrites", true},
		{"a.md", "the 11-step cutover chain", true},
		{"a.md", "step 110 of the list", false},
	} {
		if got := numberedStep.MatchString(remark(c.path, c.line)); got != c.want {
			t.Errorf("%s %q: found %v, want %v", c.path, c.line, got, c.want)
		}
	}
}
