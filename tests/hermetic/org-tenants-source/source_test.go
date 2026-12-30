// Package orgtenantssource proves on a real API server, with the Flux release
// the Sovereign pins and the hook the catalyst chart renders, that the upgrade
// which deletes the retired source flux-system/org-tenants removes nothing an
// Organization already runs (CTL-208).
//
// kustomize-controller's finalizer deletes every object of a Kustomization's
// inventory when the Kustomization is deleted, unless the stored spec says
// prune=false or suspend=true, or the object carries
// kustomize.toolkit.fluxcd.io/prune: disabled. The catalyst chart's
// pre-upgrade hook (a Job running the organization-controller image's
// subcommand release-org-tenants-source under its own ServiceAccount) stores
// both and waits until the controller has handled the change.
//
// The test runs that upgrade in a reduced form. A Git server on the runner
// serves a fixture repository. Chart v1 holds the GitRepository and the
// Kustomization org-tenants, which apply a HelmRelease bp-keycloak and a
// Certificate (both prune-disabled, as an Organization's are) and a
// ServiceAccount (not prune-disabled). Chart v2 drops the source, adds a
// per-Organization Kustomization that applies the same two objects, and holds
// the hook Job, its ServiceAccount and its Role exactly as `helm template`
// renders them from products/catalyst/chart. Four cases, in this order:
//
//   - control: `helm upgrade --no-hooks`: the ServiceAccount is deleted with the
//     source, so this controller does delete without the hook;
//   - failure: kustomize-controller scaled to zero, so the hook never sees its
//     change handled: the upgrade fails, the source is back to prune true and
//     not suspended, and every applied object is the one from before;
//   - success: `helm upgrade` with the hooks: the source is gone and every
//     applied object keeps its UID and creation time;
//   - rollback to v1: the per-Organization Kustomization is deleted, its own
//     ServiceAccount with it, and the two prune-disabled objects keep theirs.
//
// Inputs:
//
//	ORG_SOURCE_KUBECTL     e.g. "docker exec -i org-k3s kubectl"
//	ORG_SOURCE_HELM        e.g. "helm" (KUBECONFIG from the environment)
//	ORG_SOURCE_GIT_HOST    an address of the runner the cluster's pods reach
//	ORG_SOURCE_HOOK_IMAGE  the organization-controller image loaded into the server
//
// .github/workflows/test-org-tenants-source.yaml sets them. Without them the
// test fails, never skips: a skipped proof would read as a passing one.
package orgtenantssource

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: serves the fixture repository to the test's own cluster only
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	fluxNS    = "flux-system"
	releaseNS = "catalyst-system"
	source    = "org-tenants" // the name the hook acts on
	keycloak  = "bp-keycloak"
	cert      = "console-own-domain"
	bySource  = "applied-by-source"
	byOrg     = "applied-by-org"

	kKust = "kustomizations.kustomize.toolkit.fluxcd.io"
	kGit  = "gitrepositories.source.toolkit.fluxcd.io"
	kHR   = "helmreleases.helm.toolkit.fluxcd.io"
	kCert = "certificates.cert-manager.io"
	kSA   = "serviceaccounts"
)

// hookTemplates are the catalyst chart's templates the upgrade runs as its hook.
var hookTemplates = []string{
	"templates/controllers/organization-controller-source-handover-rbac.yaml",
	"templates/controllers/organization-controller-source-handover-job.yaml",
}

func run(stdin []byte, prefix []string, args ...string) (string, string, error) {
	argv := append(append([]string{}, prefix[1:]...), args...)
	cmd := exec.Command(prefix[0], argv...) //nolint:gosec // G204: the kubectl, helm and git the workflow names
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	return strings.TrimSpace(out.String()), strings.TrimSpace(errOut.String()), err
}

type cli struct {
	t       *testing.T
	kubectl []string
	helm    []string
}

func (c *cli) k(args ...string) string {
	c.t.Helper()
	out, errOut, err := run(nil, c.kubectl, args...)
	if err != nil {
		c.t.Fatalf("kubectl %s: %v\n%s\n%s", strings.Join(args, " "), err, out, errOut)
	}
	return out
}

// h runs helm and returns its whole output.
func (c *cli) h(args ...string) (string, error) {
	out, errOut, err := run(nil, c.helm, args...)
	return out + "\n" + errOut, err
}

func (c *cli) helmOK(args ...string) {
	c.t.Helper()
	if out, err := c.h(args...); err != nil {
		c.t.Fatalf("helm %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func (c *cli) apply(objs ...map[string]any) {
	c.t.Helper()
	body, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": objs})
	if err != nil {
		c.t.Fatal(err)
	}
	if out, errOut, err := run(body, c.kubectl, "apply", "-f", "-"); err != nil {
		c.t.Fatalf("kubectl apply: %v\n%s\n%s", err, out, errOut)
	}
}

// get prints a jsonpath of one object; "" when the object does not exist.
func (c *cli) get(kind, ns, name, path string) string {
	c.t.Helper()
	return c.k("-n", ns, "get", kind, name, "--ignore-not-found", "-o", "jsonpath="+path)
}

func (c *cli) exists(kind, ns, name string) bool {
	c.t.Helper()
	return c.get(kind, ns, name, "{.metadata.name}") != ""
}

func (c *cli) waitFor(what string, limit time.Duration, cond func() (bool, string)) {
	c.t.Helper()
	deadline := time.Now().Add(limit)
	for {
		ok, state := cond()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("%s: not within %s; last seen: %q", what, limit, state)
		}
		time.Sleep(3 * time.Second)
	}
}

func (c *cli) waitReady(name string) {
	c.t.Helper()
	c.waitFor("Kustomization "+name+" Ready on its current generation", 5*time.Minute, func() (bool, string) {
		s := c.get(kKust, fluxNS, name, `{.metadata.generation}/{.status.observedGeneration}/{.status.conditions[?(@.type=="Ready")].status}: {.status.conditions[?(@.type=="Ready")].message}`)
		f := strings.SplitN(s, "/", 3)
		return len(f) == 3 && f[0] != "" && f[0] == f[1] && strings.HasPrefix(f[2], "True:"), s
	})
}

func (c *cli) waitGone(what, kind, ns, name string, limit time.Duration) {
	c.t.Helper()
	c.waitFor(what, limit, func() (bool, string) {
		return !c.exists(kind, ns, name), kind + " " + ns + "/" + name + " still exists"
	})
}

func (c *cli) waitExists(kind, ns, name string) {
	c.t.Helper()
	c.waitFor(kind+" "+ns+"/"+name+" applied", 3*time.Minute, func() (bool, string) {
		return c.exists(kind, ns, name), "absent"
	})
}

type ref struct{ kind, ns, name string }

// ids records the UID and creation time of each object: an object deleted and
// applied again has new ones.
func (c *cli) ids(refs ...ref) map[ref]string {
	c.t.Helper()
	m := map[ref]string{}
	for _, r := range refs {
		id := c.get(r.kind, r.ns, r.name, "{.metadata.uid} {.metadata.creationTimestamp}")
		if id == "" {
			c.t.Fatalf("%s %s/%s does not exist", r.kind, r.ns, r.name)
		}
		m[r] = id
	}
	return m
}

func (c *cli) sameIDs(when string, want map[ref]string) {
	c.t.Helper()
	for r, id := range want {
		if got := c.get(r.kind, r.ns, r.name, "{.metadata.uid} {.metadata.creationTimestamp}"); got != id {
			c.t.Fatalf("%s: %s %s/%s is %q, was %q: it was deleted", when, r.kind, r.ns, r.name, got, id)
		}
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// gitServer commits files to a bare repository and serves it over HTTP on
// host with git http-backend; it returns the repository's URL.
func gitServer(t *testing.T, host string, files map[string]string) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git: %v", err)
	}
	root, work := t.TempDir(), t.TempDir()
	for path, body := range files {
		write(t, filepath.Join(work, filepath.FromSlash(path)), body)
	}
	g := []string{git, "-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false",
		"-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid"}
	for _, args := range [][]string{
		{"-C", work, "init", "-q"},
		{"-C", work, "add", "-A"},
		{"-C", work, "commit", "-q", "-m", "fixture"},
		{"clone", "-q", "--bare", work, filepath.Join(root, "fixture.git")},
	} {
		if out, errOut, err := run(nil, g, args...); err != nil {
			t.Fatalf("git %s: %v\n%s\n%s", strings.Join(args, " "), err, out, errOut)
		}
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatalf("listen on %s: %v", host, err)
	}
	srv := &http.Server{
		Handler: &cgi.Handler{Path: git, Args: []string{"http-backend"},
			Env:        []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
			InheritEnv: []string{"PATH", "HOME"}},
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "http://" + ln.Addr().String() + "/fixture.git"
}

// objects is what a source applies into ns: the two objects an Organization
// keeps across a deletion (prune-disabled, as the controller renders them) and
// one ServiceAccount that only the stored spec of its Kustomization keeps.
func objects(ns, own string) string {
	return fmt.Sprintf(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: %[2]s
  namespace: %[1]s
  annotations:
    kustomize.toolkit.fluxcd.io/prune: disabled
spec:
  suspend: true
  interval: 1h
  chart:
    spec:
      chart: bp-keycloak
      version: "1.5.33"
      sourceRef:
        kind: HelmRepository
        name: none
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: %[3]s
  namespace: %[1]s
  annotations:
    kustomize.toolkit.fluxcd.io/prune: disabled
spec:
  secretName: %[3]s-tls
  dnsNames:
    - console.beta.example
  issuerRef:
    kind: ClusterIssuer
    name: none
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[4]s
  namespace: %[1]s
`, ns, keycloak, cert, own)
}

// fluxSource is a GitRepository and a Kustomization of one name applying path.
func fluxSource(name, url, path string) string {
	return fmt.Sprintf(`apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata:
  name: %[1]s
  namespace: flux-system
spec:
  interval: 1m
  timeout: 60s
  url: %[2]s
  ref:
    branch: main
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: %[1]s
  namespace: flux-system
spec:
  interval: 1m
  retryInterval: 10s
  timeout: 2m
  prune: true
  path: %[3]s
  sourceRef:
    kind: GitRepository
    name: %[1]s
`, name, url, path)
}

func chart(t *testing.T, version string, templates map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "Chart.yaml"), "apiVersion: v2\nname: org-tenants-fixture\nversion: "+version+"\n")
	for name, body := range templates {
		write(t, filepath.Join(dir, "templates", name), body)
	}
	return dir
}

// renderHook renders the hook Job and its rights from the catalyst chart with
// the image the workflow loaded; it returns the manifest and the Job's
// ServiceAccount.
func renderHook(t *testing.T, c *cli, image string) (string, string) {
	t.Helper()
	i := strings.LastIndex(image, ":")
	if i <= 0 || strings.Contains(image[i:], "/") {
		t.Fatalf("ORG_SOURCE_HOOK_IMAGE %q has no tag", image)
	}
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "products", "catalyst", "chart"))
	if err != nil {
		t.Fatal(err)
	}
	// The umbrella's one dependency, the library secrets-lib, is a file:// path
	// whose charts/ folder is gitignored: Helm refuses the chart until it is built.
	if _, errOut, err := run(nil, c.helm, "dependency", "build", dir); err != nil {
		t.Fatalf("helm dependency build of the catalyst chart: %v\n%s", err, errOut)
	}
	args := []string{"template", "catalyst", dir, "--namespace", releaseNS}
	for _, tpl := range hookTemplates {
		args = append(args, "--show-only", tpl)
	}
	args = append(args,
		"--set", "controllers.organization.image.repository="+image[:i],
		"--set", "controllers.organization.image.tag="+image[i+1:],
		"--set", "controllers.organization.image.pullPolicy=Never")
	out, errOut, err := run(nil, c.helm, args...)
	if err != nil {
		t.Fatalf("helm template the hook: %v\n%s", err, errOut)
	}
	if !strings.Contains(out, "kind: Job") || !strings.Contains(out, image) || strings.Contains(out, "{{") {
		t.Fatalf("the rendered hook has no Job with image %s:\n%s", image, out)
	}
	m := regexp.MustCompile(`(?m)^\s+serviceAccountName:\s*"?([^"\s]+)"?\s*$`).FindStringSubmatch(out)
	if m == nil || m[1] == "default" {
		t.Fatalf("the rendered hook Job runs under no ServiceAccount of its own:\n%s", out)
	}
	return out, m[1]
}

func TestUpgradeDeletesTheRetiredSourceAndKeepsTheOrganizationsObjects(t *testing.T) {
	env := map[string]string{}
	for _, k := range []string{"ORG_SOURCE_KUBECTL", "ORG_SOURCE_HELM", "ORG_SOURCE_GIT_HOST", "ORG_SOURCE_HOOK_IMAGE"} {
		env[k] = strings.TrimSpace(os.Getenv(k))
		// No cluster is a failure, never a skip: a skipped proof reads as a green one.
		if env[k] == "" {
			t.Fatalf("%s is not set: this test needs the k3s server with the pinned Flux that the workflow test-org-tenants-source starts", k)
		}
	}
	c := &cli{t: t, kubectl: strings.Fields(env["ORG_SOURCE_KUBECTL"]), helm: strings.Fields(env["ORG_SOURCE_HELM"])}
	c.k("get", "--raw", "/readyz")
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, args := range [][]string{
			{"-n", fluxNS, "get", kKust + "," + kGit, "-o", "yaml"},
			{"-n", fluxNS, "logs", "deploy/kustomize-controller", "--tail=60"},
			{"-n", fluxNS, "logs", "deploy/source-controller", "--tail=30"},
			{"-n", releaseNS, "get", "jobs,pods", "-o", "wide"},
			{"-n", releaseNS, "get", "events"},
		} {
			out, errOut, _ := run(nil, c.kubectl, args...)
			t.Logf("kubectl %s:\n%s\n%s", strings.Join(args, " "), out, errOut)
		}
	})

	hook, sa := renderHook(t, c, env["ORG_SOURCE_HOOK_IMAGE"])
	url := gitServer(t, env["ORG_SOURCE_GIT_HOST"], map[string]string{
		"control/v1/objects.yaml":  objects("org-control", bySource),
		"control/org/objects.yaml": objects("org-control", byOrg),
		"main/v1/objects.yaml":     objects("org-main", bySource),
		"main/org/objects.yaml":    objects("org-main", byOrg),
	})
	ns := func(name string) map[string]any {
		return map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name}}
	}
	c.apply(ns("org-control"), ns("org-main"), map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": kCert},
		"spec": map[string]any{
			"group": "cert-manager.io", "scope": "Namespaced",
			"names": map[string]any{"plural": "certificates", "singular": "certificate", "kind": "Certificate", "listKind": "CertificateList"},
			"versions": []any{map[string]any{"name": "v1", "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}}}},
		},
	})
	c.k("wait", "--for=condition=Established", "crd/"+kCert, "--timeout=60s")
	charts := func(name string) (string, string) {
		return chart(t, "1.0.0", map[string]string{"source.yaml": fluxSource(source, url, "./"+name+"/v1")}),
			chart(t, "2.0.0", map[string]string{"hook.yaml": hook, "org.yaml": fluxSource("acme-"+name, url, "./"+name+"/org")})
	}

	t.Log("control: the upgrade without its hook")
	v1, v2 := charts("control")
	c.helmOK("install", "control", v1, "--namespace", releaseNS, "--create-namespace")
	c.waitReady(source)
	c.waitExists(kSA, "org-control", bySource)
	kept := c.ids(ref{kHR, "org-control", keycloak}, ref{kCert, "org-control", cert})
	c.helmOK("upgrade", "control", v2, "--namespace", releaseNS, "--no-hooks", "--timeout", "5m")
	c.waitGone("control: the source deleted", kKust, fluxNS, source, 3*time.Minute)
	c.waitGone("control: without the hook the finalizer deletes what the source applied, or the main case proves nothing",
		kSA, "org-control", bySource, time.Minute)
	c.waitReady("acme-control")
	c.sameIDs("control: a prune-disabled object", kept)
	c.helmOK("uninstall", "control", "--namespace", releaseNS, "--timeout", "5m")
	c.waitGone("control: removed", kKust, fluxNS, "acme-control", 3*time.Minute)

	t.Log("install the release that holds the source")
	v1, v2 = charts("main")
	c.helmOK("install", "fixture", v1, "--namespace", releaseNS)
	c.waitReady(source)
	c.waitExists(kSA, "org-main", bySource)
	applied := c.ids(ref{kHR, "org-main", keycloak}, ref{kCert, "org-main", cert}, ref{kSA, "org-main", bySource})

	t.Log("failure: kustomize-controller at zero, so the hook never sees its change handled")
	if c.k("-n", fluxNS, "get", "pods", "-l", "app=kustomize-controller", "-o", "name") == "" {
		t.Fatal("no pod carries app=kustomize-controller: the wait below would prove nothing")
	}
	c.k("-n", fluxNS, "scale", "deployment/kustomize-controller", "--replicas=0")
	c.waitFor("no kustomize-controller pod", 3*time.Minute, func() (bool, string) {
		s := c.k("-n", fluxNS, "get", "pods", "-l", "app=kustomize-controller", "-o", "name")
		return s == "", s
	})
	out, err := c.h("upgrade", "fixture", v2, "--namespace", releaseNS, "--timeout", "15m")
	t.Logf("helm upgrade:\n%s", out)
	if err == nil {
		t.Fatal("failure: the upgrade succeeded while kustomize-controller was at zero")
	}
	if !strings.Contains(out, "pre-upgrade hooks failed") {
		t.Fatal("failure: the upgrade failed, but not in its pre-upgrade hook")
	}
	c.waitFor("failure: org-tenants back to prune true, not suspended", 2*time.Minute, func() (bool, string) {
		s := c.get(kKust, fluxNS, source, "{.spec.prune}/{.spec.suspend}")
		return s == "true/" || s == "true/false", s
	})
	if !c.exists(kGit, fluxNS, source) {
		t.Fatal("failure: the GitRepository org-tenants is gone after a failed upgrade")
	}
	c.sameIDs("failure", applied)
	pods := c.k("-n", releaseNS, "get", "pods", "-o", `jsonpath={range .items[*]}{.metadata.name} {.spec.serviceAccountName}{"\n"}{end}`)
	restored := false
	for _, line := range strings.Split(pods, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 || f[1] != sa {
			t.Fatalf("failure: hook pod %q does not run as the hook's ServiceAccount %s", line, sa)
		}
		logs, _, _ := run(nil, c.kubectl, "-n", releaseNS, "logs", f[0])
		t.Logf("hook pod %s:\n%s", f[0], logs)
		restored = restored || strings.Contains(logs, "restored")
	}
	if !restored {
		t.Fatalf("failure: no hook pod logged the restore; pods:\n%s", pods)
	}
	c.k("-n", fluxNS, "scale", "deployment/kustomize-controller", "--replicas=1")
	c.k("-n", fluxNS, "rollout", "status", "deployment/kustomize-controller", "--timeout=300s")
	c.waitReady(source)

	t.Log("success: the upgrade with its hook")
	out, err = c.h("upgrade", "fixture", v2, "--namespace", releaseNS, "--timeout", "12m")
	t.Logf("helm upgrade:\n%s", out)
	if err != nil {
		t.Fatalf("success: the upgrade failed: %v", err)
	}
	c.waitGone("success: the source Kustomization deleted", kKust, fluxNS, source, 3*time.Minute)
	c.waitGone("success: the source GitRepository deleted", kGit, fluxNS, source, 3*time.Minute)
	c.waitReady("acme-main")
	c.waitExists(kSA, "org-main", byOrg)
	c.sameIDs("success", applied)

	t.Log("rollback: back to the release with the source")
	c.helmOK("rollback", "fixture", "1", "--namespace", releaseNS, "--timeout", "5m")
	c.waitGone("rollback: the per-Organization Kustomization deleted", kKust, fluxNS, "acme-main", 3*time.Minute)
	c.waitGone("rollback: the finalizer deletes what the per-Organization Kustomization applied, or the kept objects prove nothing",
		kSA, "org-main", byOrg, time.Minute)
	delete(applied, ref{kSA, "org-main", bySource})
	c.sameIDs("rollback: a prune-disabled object", applied)
}
