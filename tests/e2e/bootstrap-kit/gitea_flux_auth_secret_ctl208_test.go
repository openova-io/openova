// CTL-208 — THE GITEA FLUX AUTH SECRET SURVIVES THE UPGRADE THAT DELETES THE
// org-tenants SOURCE.
//
// CTL-208 deleted the org-tenants GitRepository and Kustomization and their
// values. The basic-auth Secret flux-system/openova-org-tenants-git-auth
// stays: the region sources and the env-controller's GitRepositories in every
// Organization namespace still name it. Its settings moved from
// orgTenants.gitRepository (name, username, PAT source, reflectNamespaces;
// the namespace came from orgTenants.gitRepository.namespace) to
// giteaFluxAuth.secretRef.
//
// The Secret itself is written by a template that reads the PAT with lookup,
// so helm template renders it empty; the Job that keeps it in step renders
// the same name, namespace, user and reflection list into its env. The test
// renders that Job from the new chart twice: with the chart's defaults, and
// with the old orgTenants block added as an upgrade from an old release's
// values would carry it. Both must give the values the old chart gave, so the
// Secret keeps its name and place and no consumer loses it.
package bootstrapkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// ctl208OldValues is the orgTenants block of products/catalyst/chart
// values.yaml before CTL-208 (the keys that named the Secret).
const ctl208OldValues = `orgTenants:
  gitRepository:
    name: openova-org-tenants
    namespace: flux-system
    secretRef:
      name: openova-org-tenants-git-auth
      username: gitea_admin
      patSourceSecretName: catalyst-gitea-token
      patSourceKey: token
      reflectNamespaces: "flux-system,tenant-.*,org-.*"
`

// ctl208Want is what the old chart rendered into the sync Job for the
// Secret with its defaults.
var ctl208Want = map[string]string{
	"ORG_SECRET_NAME":        "openova-org-tenants-git-auth",
	"ORG_SECRET_NS":          "flux-system",
	"ORG_USER":               "gitea_admin",
	"ORG_REFLECT_NAMESPACES": "flux-system,tenant-.*,org-.*",
}

func ctl208JobEnv(t *testing.T, helmBin, dir string, extra ...string) map[string]string {
	t.Helper()
	args := append([]string{"catalyst", ".", "-n", "catalyst",
		"--set", "global.sovereignFQDN=t07.omani.works",
		"--set", "ingress.marketplace.enabled=true",
		"-s", "templates/catalog-sovereign-flux/gitea-flux-auth-secrets-sync-job.yaml"}, extra...)
	env := map[string]string{}
	for _, doc := range cbdRender(t, helmBin, dir, args...) {
		if doc["kind"] != "Job" {
			continue
		}
		ctrs, _ := cbDig(doc, "spec", "template", "spec", "containers").([]any)
		for _, c := range ctrs {
			cm, _ := c.(map[string]any)
			evs, _ := cm["env"].([]any)
			for _, e := range evs {
				em, _ := e.(map[string]any)
				name, _ := em["name"].(string)
				value, _ := em["value"].(string)
				env[name] = value
			}
		}
	}
	return env
}

func TestCatalystChart_GiteaFluxAuthSecretKeepsItsNameAcrossTheSourceDeletion(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	dir := filepath.Join(root, "products", "catalyst", "chart")
	ensureChartDeps(t, helmBin, dir) // file:// dependency on platform/secrets-lib, charts/ is gitignored

	old := filepath.Join(t.TempDir(), "old-values.yaml")
	if err := os.WriteFile(old, []byte(ctl208OldValues), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"new values", nil},
		{"upgrade carrying the old values", []string{"-f", old}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := ctl208JobEnv(t, helmBin, dir, tc.extra...)
			if len(env) == 0 {
				t.Fatal("the gitea Flux auth sync Job did not render: nothing keeps the Secret in step")
			}
			for k, want := range ctl208Want {
				if got := env[k]; got != want {
					t.Errorf("%s = %q, want %q: the Secret the region and Organization GitRepositories name must keep its name, namespace, user and reflection list", k, got, want)
				}
			}
		})
	}
}
