// The address a Sovereign publishes for the names routed through a Gateway.
//
// external-dns writes one record for each host name of an HTTPRoute. Its
// target is the annotation external-dns.alpha.kubernetes.io/target of the
// Gateway, and only without that annotation the Gateway's status address. Where
// the gateway's proxy runs in the host network the status address is the node's
// private address, so a name then resolves to an address no client outside can
// reach. These tests build the Gateways of every provider pack as Flux does and
// hold that each one names the provider's public address. That a private target
// is never published is held by platform/external-dns/chart/tests.
package bootstrapkit

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"sigs.k8s.io/kustomize/api/types"
)

const (
	gtTarget     = "external-dns.alpha.kubernetes.io/target"
	gtController = "external-dns.alpha.kubernetes.io/controller"
	gtShared     = "203.0.113.10"
	gtConsole    = "198.51.100.20"
)

var gtVar = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::[-=]([^${}]*))?\}`)

// gtSubstitute substitutes text as the postBuild of Flux does; a default may
// itself hold a variable, so the innermost one is replaced first.
func gtSubstitute(text string, vars map[string]string) string {
	for gtVar.MatchString(text) {
		text = gtVar.ReplaceAllStringFunc(text, func(s string) string {
			m := gtVar.FindStringSubmatch(s)
			if v := vars[m[1]]; v != "" {
				return v
			}
			return m[2]
		})
	}
	return text
}

func gtAnnotation(d map[string]any, key string) (string, bool) {
	ann, _ := ppGet(d, "metadata", "annotations").(map[string]any)
	v, ok := ann[key].(string)
	return v, ok
}

// gtProblems holds the rules on a tree of clusters/_template.
func gtProblems(t *testing.T, tree fstest.MapFS) []string {
	t.Helper()
	var problems []string
	cases := []struct {
		name string
		vars map[string]string
		want map[string]string
	}{
		{
			"the console has its own address",
			map[string]string{"SOVEREIGN_LB_IP": gtShared, "SOVEREIGN_CONSOLE_LB_IP": gtConsole},
			map[string]string{"cilium-gateway": gtShared, "cilium-gateway-console": gtConsole},
		},
		{
			"one address for both",
			map[string]string{"SOVEREIGN_LB_IP": gtShared},
			map[string]string{"cilium-gateway": gtShared, "cilium-gateway-console": gtShared},
		},
		{
			// external-dns then takes the status address and drops a private one.
			"no address",
			nil,
			map[string]string{"cilium-gateway": "", "cilium-gateway-console": ""},
		},
	}
	judge := func(where string, d map[string]any, seen map[string]bool) {
		name := fmt.Sprint(ppGet(d, "metadata", "name"))
		seen[name] = true
		raw, ok := gtAnnotation(d, gtTarget)
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: Gateway %s has no annotation %s: external-dns publishes its status address", where, name, gtTarget))
			return
		}
		for _, c := range cases {
			want, known := c.want[name]
			if got := gtSubstitute(raw, c.vars); !known || got != want {
				problems = append(problems, fmt.Sprintf("%s, %s: Gateway %s publishes %q, want %q", where, c.name, name, got, want))
			}
		}
	}

	packs := stPacks(tree)
	if len(packs) == 0 {
		return []string{"no provider pack in the tree"}
	}
	for _, pack := range packs {
		docs, err := ppFluxBuild(ppMem(t, tree), "./"+ppProviders+"/"+pack+"/sovereign-tls", nil, types.LoadRestrictionsNone)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", pack, err))
			continue
		}
		seen := map[string]bool{}
		for _, d := range docs {
			switch stID(d) {
			case "HTTPRoute kube-system/console-http-redirect":
				if v, _ := gtAnnotation(d, gtController); v == "" || v == "dns-controller" {
					problems = append(problems, fmt.Sprintf("%s: the route console-http-redirect of the shared Gateway publishes the console's name too", pack))
				}
			default:
				if d["kind"] == "Gateway" {
					judge(pack, d, seen)
				}
			}
		}
		if !seen["cilium-gateway"] || !seen["cilium-gateway-console"] {
			problems = append(problems, fmt.Sprintf("%s: the Gateways found are %v", pack, seen))
		}
	}

	// The kit applies the shared Gateway before the folder sovereign-tls does.
	kit, err := fs.Glob(tree, ppTree+"/bootstrap-kit/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, name := range kit {
		if !strings.Contains(string(tree[name].Data), "\nkind: Gateway\n") {
			continue
		}
		docs, err := ppReadDocs(tree, name)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		for _, d := range docs {
			if d["kind"] == "Gateway" {
				judge(path.Base(name), d, seen)
			}
		}
	}
	if !seen["cilium-gateway"] {
		problems = append(problems, "the bootstrap kit holds no Gateway cilium-gateway")
	}
	sort.Strings(problems)
	return problems
}

func TestGatewayPublicTarget(t *testing.T) {
	tree := ppRead(t)
	got := "," + strings.Join(stPacks(tree), ",") + ","
	for _, pack := range []string{"aws", "huawei"} {
		if !strings.Contains(got, ","+pack+",") {
			t.Errorf("the provider packs are %q; %s is not among them", got, pack)
		}
	}
	for _, p := range gtProblems(t, tree) {
		t.Error(p)
	}
}

// TestGatewayPublicTarget_RefusesAWrongTree: each rule fails on a tree changed
// the wrong way.
func TestGatewayPublicTarget_RefusesAWrongTree(t *testing.T) {
	tree := ppRead(t)
	const line = "    " + gtTarget + ": \"${SOVEREIGN_LB_IP:=}\"\n"
	wrong := map[string]struct{ file, old, new, want string }{
		"no target on the shared Gateway": {stShared + "/cilium-gateway.yaml", line, "", "aws: Gateway cilium-gateway has no annotation"},
		"no target in the kit":            {ppTree + "/bootstrap-kit/01-cilium.yaml", line, "", "01-cilium.yaml: Gateway cilium-gateway has no annotation"},
		"the console on the shared address": {
			stShared + "/cilium-gateway-console.yaml", "${SOVEREIGN_CONSOLE_LB_IP:=${SOVEREIGN_LB_IP:=}}", "${SOVEREIGN_LB_IP:=}",
			"huawei, the console has its own address: Gateway cilium-gateway-console publishes",
		},
		"the redirect publishes the console": {
			stShared + "/console-http-redirect.yaml", gtController + ": cilium-gateway-console", gtController + ": dns-controller",
			"console-http-redirect of the shared Gateway publishes",
		},
	}
	for name, c := range wrong {
		text := string(tree[c.file].Data)
		if strings.Count(text, c.old) != 1 {
			t.Errorf("%s: %s holds %q %d times, want once", name, c.file, c.old, strings.Count(text, c.old))
			continue
		}
		p := strings.Join(gtProblems(t, stChanged(tree, c.file, []byte(strings.Replace(text, c.old, c.new, 1)))), "\n")
		if !strings.Contains(p, c.want) {
			t.Errorf("%s: problems %q; want one naming %q", name, p, c.want)
		}
	}
}
