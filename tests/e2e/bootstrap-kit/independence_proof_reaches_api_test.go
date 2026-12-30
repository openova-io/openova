package bootstrapkit

// independence_proof_reaches_api_test.go — an audit of 22 December, rows N6 and N14.
//
// THE DEFECTS.
//
//  1. The last step of the cutover chain (bp-self-sovereign-cutover, step 08
//     egress-block-test) runs the independence proof, and the proof creates and
//     deletes a test Organization through catalyst-api's internal organization
//     route. The proof was given http://catalyst-api.catalyst.svc.cluster.local:8080,
//     but slot 13 installs catalyst-api into the namespace catalyst-system; the
//     namespace catalyst is where slot 06a installs the cutover chart. The name
//     does not resolve, so the proof answers fail on every Sovereign and the
//     origin-login-drop that follows a passed proof never runs.
//  2. Even at the right address, the route admits only the provisioning
//     service's ServiceAccount plus the names in
//     CATALYST_INTERNAL_ORG_CREATE_SA_USERNAMES, and the catalyst chart never set
//     that variable: the proof's token (the cutover runner's ServiceAccount) is
//     answered 403 unauthorized-sa.
//  3. With one region's API server down, a restarting catalyst-api waited out a
//     discovery timeout per Optional GroupVersion before it listened, longer than
//     its liveness probe allows (initialDelay 3 s + 3 × 10 s); the kubelet killed
//     it in a loop. The probing is repaired in internal/k8scache; the Deployment
//     also has no startupProbe, so any slow boot is killed the same way.
//
// WHAT THIS GUARD PINS, each from the files that install the two charts (the
// kit slots), never from a namespace typed into the test:
//
//   - the proof's --api-url (rendered step 08) and the proof binary's own flag
//     default name a Service the catalyst chart renders, in the namespace slot 13
//     installs it into, on a port that Service serves;
//   - the ServiceAccount that rendered step 08 runs as, in the namespace slot 06a
//     installs it into, is a name the catalyst-api Deployment admits;
//   - the catalyst-api container has a startupProbe on its liveness endpoint
//     whose budget is longer than the liveness kill window.
//
// VACUITY. On the parent commit the first fails (namespace catalyst, not
// catalyst-system), the second fails (the variable is absent) and the third
// fails (no startupProbe).

import (
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// iprHelm renders one template of a chart of the tree as the kit installs it
// (release name and namespace) and returns the raw output.
func iprHelm(t *testing.T, chartRel, release, namespace, show string, more ...string) string {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	dir := filepath.Join(repoRoot(t), chartRel)
	ensureChartDeps(t, helmBin, dir)
	args := append([]string{"template", release, dir, "--namespace", namespace, "-s", show}, more...)
	cmd := exec.Command(helmBin, args...) //nolint:gosec // G204: a chart folder of the tree
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helm template %s -s %s: %v\n%s", chartRel, show, err, out)
	}
	return string(out)
}

// iprDocs splits a render or a kit file into its YAML documents.
func iprDocs(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var docs []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(raw))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc != nil {
			docs = append(docs, doc)
		}
	}
	return docs
}

func iprMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

func iprStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	default:
		return ""
	}
}

func iprInt(v any, def int) int {
	if x, ok := v.(int); ok {
		return x
	}
	return def
}

// iprKitRelease reads the HelmRelease of a bootstrap-kit slot and returns the
// release name and the namespace it installs into.
func iprKitRelease(t *testing.T, slotFile string) (release, namespace string) {
	t.Helper()
	path := filepath.Join(repoRoot(t), "clusters", "_template", "bootstrap-kit", slotFile)
	raw, err := os.ReadFile(path) // #nosec G304 -- a kit slot of the tree
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for _, d := range iprDocs(t, string(raw)) {
		if iprStr(d["kind"]) != "HelmRelease" {
			continue
		}
		spec := iprMap(d["spec"])
		release, namespace = iprStr(spec["releaseName"]), iprStr(spec["targetNamespace"])
		if release == "" || namespace == "" {
			t.Fatalf("%s: the HelmRelease names no releaseName (%q) or targetNamespace (%q)", slotFile, release, namespace)
		}
		return release, namespace
	}
	t.Fatalf("%s: no HelmRelease", slotFile)
	return "", ""
}

// iprServices returns the Services the catalyst chart renders as name ->
// (namespace as rendered, ports served).
func iprServices(t *testing.T, release, namespace string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	raw := iprHelm(t, filepath.Join("products", "catalyst", "chart"), release, namespace, "templates/api-service.yaml")
	for _, d := range iprDocs(t, raw) {
		if iprStr(d["kind"]) != "Service" {
			continue
		}
		meta := iprMap(d["metadata"])
		name := iprStr(meta["name"])
		if ns := iprStr(meta["namespace"]); ns != "" && ns != namespace {
			continue // rendered into another namespace: not reachable at <name>.<namespace>
		}
		ports, _ := iprMap(d["spec"])["ports"].([]any)
		for _, p := range ports {
			out[name] = append(out[name], iprStr(iprMap(p)["port"]))
		}
	}
	return out
}

// iprCheckAPIURL fails unless raw is http://<service>.<namespace>.svc.cluster.local:<port>
// for a Service the catalyst chart renders on that port.
func iprCheckAPIURL(t *testing.T, where, raw, apiNS string, services map[string][]string) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Errorf("%s: --api-url %q does not parse: %v", where, raw, err)
		return
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Errorf("%s: --api-url %q names no port: %v", where, raw, err)
		return
	}
	labels := strings.Split(host, ".")
	if len(labels) != 5 || strings.Join(labels[2:], ".") != "svc.cluster.local" {
		t.Errorf("%s: --api-url %q is not <service>.<namespace>.svc.cluster.local", where, raw)
		return
	}
	svc, ns := labels[0], labels[1]
	if ns != apiNS {
		t.Errorf("%s: --api-url %q addresses namespace %q, but slot 13 installs catalyst-api into %q: the name does not resolve and the proof fails on every Sovereign", where, raw, ns, apiNS)
	}
	ports, ok := services[svc]
	if !ok {
		t.Errorf("%s: --api-url %q addresses Service %q, which the catalyst chart does not render (it renders %v)", where, raw, svc, services)
		return
	}
	for _, p := range ports {
		if p == port {
			return
		}
	}
	t.Errorf("%s: --api-url %q uses port %s, but Service %q serves %v", where, raw, port, svc, ports)
}

func TestIndependenceProof_AddressesTheCatalystAPIWhereTheKitInstallsIt(t *testing.T) {
	apiRel, apiNS := iprKitRelease(t, "13-bp-catalyst-platform.yaml")
	cutRel, cutNS := iprKitRelease(t, "06a-bp-self-sovereign-cutover.yaml")
	services := iprServices(t, apiRel, apiNS)

	step := iprHelm(t, filepath.Join("platform", "self-sovereign-cutover", "chart"), cutRel, cutNS, "templates/08-egress-block-test-job.yaml")
	found := regexp.MustCompile(`--api-url (\S+)`).FindAllStringSubmatch(step, -1)
	if len(found) == 0 {
		t.Fatalf("rendered step 08 passes no --api-url to the independence proof; the guard would be vacuous")
	}
	for _, m := range found {
		iprCheckAPIURL(t, "rendered step 08", strings.TrimRight(m[1], `"'\`), apiNS, services)
	}

	// The proof binary's own default is what runs when the step is given no
	// --api-url; it must name the same place.
	src := filepath.Join(repoRoot(t), "core", "cmd", "sovereign-ops", "internal", "proof", "proof.go")
	raw, err := os.ReadFile(src) // #nosec G304 -- a source file of the tree
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	def := regexp.MustCompile(`"api-url",\s*"([^"]+)"`).FindStringSubmatch(string(raw))
	if def == nil {
		t.Fatalf("%s declares no api-url flag default; the guard would be vacuous", src)
	}
	iprCheckAPIURL(t, "proof.go api-url default", def[1], apiNS, services)
}

func TestIndependenceProof_ServiceAccountIsAdmittedByTheOrganizationRoute(t *testing.T) {
	cutRel, cutNS := iprKitRelease(t, "06a-bp-self-sovereign-cutover.yaml")
	step := iprHelm(t, filepath.Join("platform", "self-sovereign-cutover", "chart"), cutRel, cutNS, "templates/08-egress-block-test-job.yaml")
	sas := map[string]bool{}
	for _, m := range regexp.MustCompile(`serviceAccountName:\s*"?([a-z0-9.-]+)"?`).FindAllStringSubmatch(step, -1) {
		sas[m[1]] = true
	}
	if len(sas) == 0 {
		t.Fatalf("rendered step 08 names no serviceAccountName; the guard would be vacuous")
	}

	// Rendered as slot 13 renders it on a Sovereign (global.sovereignFQDN set):
	// the cutover, and so the proof, runs only on a Sovereign.
	env, err := renderCatalystAPI(t, repoRoot(t), "global.sovereignFQDN=t01.omani.works")
	if err != nil {
		t.Fatalf("render catalyst-api: %v", err)
	}
	const callersEnv = "CATALYST_INTERNAL_ORG_CREATE_SA_USERNAMES" // orgintake.CallersEnv
	admitted := map[string]bool{}
	for _, u := range strings.Split(env[callersEnv], ",") {
		if u = strings.TrimSpace(u); u != "" {
			admitted[u] = true
		}
	}
	for sa := range sas {
		user := "system:serviceaccount:" + cutNS + ":" + sa
		if !admitted[user] {
			t.Errorf("the independence proof runs as %q (slot 06a namespace %q, step 08 serviceAccountName %q), but catalyst-api's %s is %q: the internal organization route answers 403 unauthorized-sa and the proof can never pass",
				user, cutNS, sa, callersEnv, env[callersEnv])
		}
	}
}

func TestCatalystAPI_StartupProbeOutlastsTheLivenessKillWindow(t *testing.T) {
	apiRel, apiNS := iprKitRelease(t, "13-bp-catalyst-platform.yaml")
	raw := iprHelm(t, filepath.Join("products", "catalyst", "chart"), apiRel, apiNS, "templates/api-deployment.yaml")
	var ctr map[string]any
	for _, d := range iprDocs(t, raw) {
		if iprStr(d["kind"]) != "Deployment" {
			continue
		}
		pspec := iprMap(iprMap(iprMap(d["spec"])["template"])["spec"])
		cs, _ := pspec["containers"].([]any)
		for _, c := range cs {
			if iprStr(iprMap(c)["name"]) == "catalyst-api" {
				ctr = iprMap(c)
			}
		}
	}
	if ctr == nil {
		t.Fatalf("the catalyst chart renders no catalyst-api container")
	}
	live := iprMap(ctr["livenessProbe"])
	if live == nil {
		t.Fatalf("the catalyst-api container has no livenessProbe; the guard would be vacuous")
	}
	// Kubernetes defaults: periodSeconds 10, failureThreshold 3, initialDelaySeconds 0.
	killWindow := iprInt(live["initialDelaySeconds"], 0) + iprInt(live["periodSeconds"], 10)*iprInt(live["failureThreshold"], 3)

	start := iprMap(ctr["startupProbe"])
	if start == nil {
		t.Fatalf("the catalyst-api container has no startupProbe: the liveness probe kills a boot that takes longer than %d s (a restart while one region's API server is down), and the Pod restarts in a loop", killWindow)
	}
	lg, sg := iprMap(live["httpGet"]), iprMap(start["httpGet"])
	if sg == nil || iprStr(sg["path"]) != iprStr(lg["path"]) || iprStr(sg["port"]) != iprStr(lg["port"]) {
		t.Errorf("startupProbe httpGet %v does not ask the liveness endpoint %v: it would release the liveness probe on a different signal", sg, lg)
	}
	budget := iprInt(start["initialDelaySeconds"], 0) + iprInt(start["periodSeconds"], 10)*iprInt(start["failureThreshold"], 3)
	// The budget holds several times any single known boot wait (a dead
	// region cost 45 s of discovery before the k8scache repair), so a slow
	// boot is reported as not started instead of killed in a loop.
	const minBudget = 120
	if budget <= killWindow || budget < minBudget {
		t.Errorf("startupProbe budget is %d s; it must exceed the liveness kill window (%d s) and be at least %d s", budget, killWindow, minBudget)
	}
}
