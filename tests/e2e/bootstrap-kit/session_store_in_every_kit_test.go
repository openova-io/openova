package bootstrapkit

// Every kit that installs the platform release brings the store of ended
// sign-in sessions.
//
// Each service of bp-catalyst-platform that checks a session asks the store at
// CATALYST_SESSION_STORE_ADDR on every request, and refuses the request with
// 503 session-check-unavailable when the store does not answer. The platform
// release names no dependsOn on the store, so a kit that is the closure of its
// roots over dependsOn leaves the store out unless a root names it: every
// release then turns Ready, and no signed-in request is ever answered.
//
// The test takes each kit under clusters/_template that lists slot 13 and the
// kit of the hand-over scenario, renders the platform chart of the tree with
// the slot's values, reads the address, and wants a HelmRelease of the same kit
// whose chart of the tree renders a Service of that name, namespace and port.

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

const (
	sskAddr     = "CATALYST_SESSION_STORE_ADDR"
	sskHandover = "tests/hermetic/handover/fixtures/kit"
)

func TestSessionStore_EveryKitBringsTheStoreItsPlatformAsks(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	bin, err := exec.LookPath(helmBin)
	if err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	repo := os.DirFS(root)
	platform := filepath.Join(root, "products", "catalyst", "chart")
	ensureChartDeps(t, bin, platform)
	vars := ksvFixture(t, root)

	for _, dir := range append(prnKits(t, repo), sskHandover) {
		t.Run(dir, func(t *testing.T) {
			kit := meshKitDocs(t, repo, dir, vars)
			docs, _ := prnRender(t, bin, platform, kit)
			addrs := sskAddresses(docs)
			if len(addrs["catalyst-api"]) == 0 {
				t.Fatalf("the platform release gives catalyst-api no %s: this test has lost what it judges", sskAddr)
			}
			for deployment, addr := range addrs {
				sskWantService(t, bin, root, kit, deployment, addr)
			}
		})
	}
}

// sskAddresses is the store's address by the name of the Deployment that gets it.
func sskAddresses(docs []map[string]any) map[string]string {
	found := map[string]string{}
	for _, d := range docs {
		if kiString(d, "kind") != "Deployment" {
			continue
		}
		containers, _ := kiAt(d, "spec.template.spec.containers").([]any)
		for _, c := range containers {
			env, _ := kiAt(c, "env").([]any)
			for _, e := range env {
				if kiString(e, "name") == sskAddr {
					found[kiString(d, "metadata", "name")] = kiString(e, "value")
				}
			}
		}
	}
	return found
}

// sskWantService fails unless a release of the kit renders the Service of addr.
func sskWantService(t *testing.T, bin, root string, kit []map[string]any, deployment, addr string) {
	t.Helper()
	if !sskBrings(t, bin, root, kit, addr) {
		t.Errorf("%s asks the record of ended sessions at %s, and no HelmRelease of this kit renders that Service and port: every signed-in request is answered 503 session-check-unavailable. Name the release of the store among the roots of this kit",
			deployment, addr)
	}
}

// sskBrings says whether a release of the kit renders the Service that addr
// (<service>.<namespace>.svc...:<port>) names.
func sskBrings(t *testing.T, bin, root string, kit []map[string]any, addr string) bool {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	labels := strings.Split(host, ".")
	if err != nil || len(labels) < 3 || labels[2] != "svc" {
		t.Errorf("the store address is %q, not <service>.<namespace>.svc...:<port> (%v)", addr, err)
		return false
	}
	service, namespace := labels[0], labels[1]
	for _, d := range kit {
		if kiString(d, "kind") != "HelmRelease" || kiString(d, "spec", "targetNamespace") != namespace {
			continue
		}
		chart := filepath.Join(root, "platform", strings.TrimPrefix(kiString(d, "spec", "chart", "spec", "chart"), "bp-"), "chart")
		ensureChartDeps(t, bin, chart)
		inline, _ := kiAt(d, "spec.values").(map[string]any)
		raw, err := sigsyaml.Marshal(ftbWithoutBareVariables(inline))
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "values.yaml")
		if werr := os.WriteFile(file, raw, 0o600); werr != nil {
			t.Fatal(werr)
		}
		docs, err := n184Render(bin, chart, kiString(d, "spec", "releaseName"), namespace, file)
		if err != nil {
			t.Fatalf("helm template of %s: %v", chart, err)
		}
		for _, s := range docs {
			if kiString(s, "kind") == "Service" && kiString(s, "metadata", "name") == service && sskHasPort(s, port) {
				return true
			}
		}
	}
	return false
}

func sskHasPort(service map[string]any, port string) bool {
	ports, _ := kiAt(service, "spec.ports").([]any)
	for _, p := range ports {
		switch n := kiAt(p, "port").(type) {
		case int:
			if strconv.Itoa(n) == port {
				return true
			}
		case int64:
			if strconv.FormatInt(n, 10) == port {
				return true
			}
		case float64:
			if strconv.FormatFloat(n, 'f', -1, 64) == port {
				return true
			}
		}
	}
	return false
}
