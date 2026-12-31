package cloudopening

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/egressways"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/imagehosts"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/releaseowners"
)

// chart is the chart of the step egress-block-test.
const chart = repo + "/platform/self-sovereign-cutover/chart"

// step is the step's template without its Helm comments.
func step(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(chart, "templates", "08-egress-block-test-job.yaml")) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`(?s)[ \t]*\{\{-? ?/\*.*?\*/ ?-?\}\}\n?`).ReplaceAllString(string(raw), "")
}

// call returns the arguments with which the step calls a subcommand, its Helm
// values from values.yaml and its shell variables from vars. want is a part of
// the call that tells two calls of one subcommand apart. The answer goes into a
// variable, or through the step's `long` into a file.
func call(t *testing.T, text, command, want string, vars map[string]string) []string {
	t.Helper()
	var values struct {
		EgressTest struct {
			IndependenceProof map[string]any `json:"independenceProof"`
		} `json:"egressTest"`
	}
	raw, err := os.ReadFile(filepath.Join(chart, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, m := range regexp.MustCompile(`(?:\$\(|long )/ops/sovereign-ops `+command+`((?: [^)>\n]*)?)(?:\)| >/work/)`).FindAllStringSubmatch(text, -1) {
		if strings.Contains(m[1], want) {
			found = append(found, m[1])
		}
	}
	if len(found) != 1 {
		t.Fatalf("the step calls %s %s %d times, want once: %q", command, want, len(found), found)
	}
	args := regexp.MustCompile(`\{\{ \$ip\.(\w+) \| quote \}\}`).ReplaceAllStringFunc(found[0], func(s string) string {
		v, _ := values.EgressTest.IndependenceProof[strings.Fields(s)[1][len("$ip."):]].(string)
		if v == "" {
			t.Fatalf("values.yaml gives no %s", s)
		}
		return v
	})
	// An argument in quotes stays one, also with several words in it or in its variable.
	out := regexp.MustCompile(`"[^"]*"|\S+`).FindAllString(args, -1)
	for i, a := range out {
		if !strings.HasPrefix(a, `"`) || !strings.Contains(a, "$") {
			continue
		}
		v, ok := vars[strings.Trim(a, `"`)]
		if !ok {
			t.Fatalf("the step passes %s to %s, which this test does not know", a, command)
		}
		out[i] = v
	}
	return out
}

// kubectlStub answers from files: $CLUSTER/<region>/<kind>[ <name>]. A kind
// without a file is not served, an object without one is empty.
const kubectlStub = `#!/bin/sh
region=primary
if [ "$1" = --kubeconfig ]; then region=$(basename "$2" .yaml); shift 2; fi
if [ "$1" = -n ]; then shift 2; fi
if [ "$1" = patch ]; then printf '%s %s\n' "$3" "$6" >>"$CLUSTER/$region/patches"; exit 0; fi
if [ "$1" = delete ]; then rm -f "$CLUSTER/$region/$2 $3"; exit 0; fi
[ "$1" = get ] || { echo "unexpected: $*" >&2; exit 1; }
case "$3" in -*) f="$2" ;; *) f="$2 $3" ;; esac
if [ -f "$CLUSTER/$region/$f" ]; then cat "$CLUSTER/$region/$f"; exit 0; fi
case "$3" in -A) echo "error: the server doesn't have a resource type \"$2\"" >&2; exit 1 ;; esac
`

// put writes one answer of the stub.
func put(t *testing.T, root, region, name string, v any) {
	t.Helper()
	b, ok := v.(string)
	if !ok {
		j, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		b = string(j)
	}
	dir := filepath.Join(root, region)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
}

type object = map[string]any

func items(all ...any) object { return object{"items": append([]any{}, all...)} }

// ownHostsStayOpen: the hold of each region opens the Sovereign's own hosts by
// name, so at each address the region's resolver gives, and no closing takes one.
// The step's own lookups found no address here (its getent answers nothing).
func ownHostsStayOpen(t *testing.T, region string, hold []byte) {
	t.Helper()
	type egress struct {
		rule
		ToEndpoints []struct {
			MatchExpressions []struct{ Key, Operator string } `json:"matchExpressions"`
		} `json:"toEndpoints"`
	}
	var h struct {
		Spec struct {
			Egress []egress `json:"egress"`
		} `json:"spec"`
		Specs []struct {
			EgressDeny []egress `json:"egressDeny"`
		} `json:"specs"`
	}
	if err := json.Unmarshal(hold, &h); err != nil {
		t.Fatal(err)
	}
	if len(h.Specs) == 0 {
		t.Errorf("region %s: the hold has no closing", region)
	}
	for _, l := range []string{"console", "auth", "registry", "gitea"} {
		host := l + ".sovereign.example"
		if !slices.ContainsFunc(h.Spec.Egress, func(e egress) bool {
			return slices.Contains(e.ToFQDNs, fqdn{MatchName: host}) && len(e.ToPorts) == 1 && slices.Contains(e.ToPorts[0].Ports, port{"443", "TCP"})
		}) {
			t.Errorf("region %s: the hold does not open the Sovereign's own host %s by name", region, host)
		}
		for _, s := range h.Specs {
			for _, d := range s.EgressDeny {
				if len(d.ToEndpoints) != 1 || !slices.Contains(d.ToEndpoints[0].MatchExpressions, struct{ Key, Operator string }{"fqdn:" + host, "DoesNotExist"}) {
					t.Errorf("region %s: a closing takes the Sovereign's own host %s", region, host)
				}
			}
		}
	}
}

// TestTheStepsOwnCommands runs the real subcommands with the arguments and the
// environment names the chart itself gives them, against a kubectl on the
// PATH, for a Sovereign on every pack with a second region on another cloud:
// the hold the step writes, each region's opening, its closings, and the check
// that names a policy which came later.
func TestTheStepsOwnCommands(t *testing.T) {
	text := step(t)
	for _, name := range []string{"SOVEREIGN_FQDN", "CUTOVER_NAMESPACE", "STATUS_CONFIGMAP", "HOST_PROJECT_MAP", "EXCLUDED_HOSTS", "EXCLUDED_SUBSTRINGS", "LOCAL_REGISTRY_HOST", "FRONT_DOOR_HOSTS", "FRESH_PULL_EXCLUDE_WORKLOADS"} {
		if !strings.Contains(text, "- name: "+name+"\n") {
			t.Errorf("the step's Pod has no %s", name)
		}
	}
	writer := regexp.MustCompile(`(?s)\n {16}\{\n.*?\n {16}\} >/work/egress-deny\.yaml\n`).FindString(text)
	if !strings.Contains(writer, "enableDefaultDeny") {
		t.Fatal("the step writes no default-deny hold")
	}
	const (
		clusterWide = "ciliumclusterwidenetworkpolicies.cilium.io"
		opened      = "origin-registry.example"
	)
	known := slices.Sorted(maps.Keys(packs))
	for i, pack := range known {
		other := known[(i+1)%len(known)]
		t.Run(pack+" with "+other, func(t *testing.T) {
			root, work, bin, secondaries := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			kubeconfig(t, secondaries, "second", "https://198.51.100.200:6443")
			if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(kubectlStub), 0o700); err != nil { //nolint:gosec // G306: a program
				t.Fatal(err)
			}
			for k, v := range map[string]string{
				"PATH": bin + ":" + os.Getenv("PATH"), "CLUSTER": root, "SOVEREIGN_FQDN": "sovereign.example",
				"CUTOVER_NAMESPACE": "catalyst", "STATUS_CONFIGMAP": "status", "LOCAL_REGISTRY_HOST": "registry.sovereign.example", "FRONT_DOOR_HOSTS": "console",
				"HOST_PROJECT_MAP": "ghcr.io:proxy-ghcr", "EXCLUDED_HOSTS": "", "EXCLUDED_SUBSTRINGS": "", "FRESH_PULL_EXCLUDE_WORKLOADS": "",
			} {
				t.Setenv(k, v)
			}
			clouds := map[string]string{"primary": pack, "second": other}
			for region, p := range clouds {
				put(t, root, region, "configmap provider-variables", object{"data": packConstants(t, p, packs[p].vars)})
				put(t, root, region, "configmap sovereign-variables", object{"data": packs[p].vars})
				put(t, root, region, "configmap cilium-config", object{"data": object{"enable-ipv6": "false"}})
				put(t, root, region, clusterWide, items())
				put(t, root, region, "ciliumnetworkpolicies.cilium.io", items(object{
					"metadata": object{"name": "registry", "namespace": "registry"},
					"spec":     object{"endpointSelector": object{}, "egress": []any{object{"toFQDNs": []any{object{"matchName": opened}}}}},
				}))
				put(t, root, region, "networkpolicies.networking.k8s.io", items(object{
					"metadata": object{"name": "open", "namespace": "tools"},
					"spec":     object{"podSelector": object{}, "egress": []any{object{}}},
				}))
				put(t, root, region, "deployments.apps", "apps|web||web=ghcr.io/acme/web:1 \n")
				put(t, root, region, "daemonsets.apps", "")
				put(t, root, region, "statefulsets.apps", "")
				put(t, root, region, "pods", "kube-system|agent-x|true|agent=registry.sovereign.example/agent:1 |DaemonSet|agent\n")
				put(t, root, region, "nodes", "node/n1\n")
			}
			put(t, root, "primary", "configmap status", object{"data": object{"node.n1.registriesYaml": "local-only"}})
			put(t, root, "second", "configmap cutover-registry-pivot-follower-status", object{"data": object{"node.n1.registriesYaml": "local-only"}})

			// The mounts are the only thing that differs from the step's Pod.
			ops := func(main func(context.Context, []string, io.Writer) ([]string, error), command, want string, vars map[string]string) ([]string, error) {
				args := append(call(t, text, command, want, vars), "--secondary-kubeconfigs", secondaries)
				for i := range args {
					args[i] = strings.Replace(args[i], "/work/", work+"/", 1)
				}
				return main(t.Context(), args, io.Discard)
			}
			if _, err := ops(Main, "cloud-opening", "", nil); err != nil {
				t.Fatal(err)
			}
			if ev, err := ops(imagehosts.Main, "image-hosts", "", nil); err != nil || len(ev) != 4 || !strings.HasSuffix(ev[3], ": kube-system/agent") {
				t.Fatalf("image-hosts: %q, %v", ev, err)
			}
			prelude := "set -eu\ngetent() { :; }\nALLOW_CIDRS='10.42.0.0/16 10.96.0.0/12'; FRONT_DOOR_HOSTS=console\n"
			out, err := exec.CommandContext(t.Context(), "sh", "-c", prelude+strings.ReplaceAll(writer, "/work/", work+"/")).CombinedOutput() //nolint:gosec // G204: the step's own lines
			if err != nil {
				t.Fatalf("the hold is not written: %v: %s", err, out)
			}
			base, err := os.ReadFile(filepath.Join(work, "egress-deny.yaml")) //nolint:gosec // G304: a file of this test
			if err != nil {
				t.Fatal(err)
			}
			for region := range clouds {
				opening, err := os.ReadFile(filepath.Join(work, "cloud-opening", region+".yaml")) //nolint:gosec // G304: a file of this test
				if err != nil {
					t.Fatal(err)
				}
				manifest := filepath.Join(work, "hold-"+region+".yaml")
				if err := os.WriteFile(manifest, slices.Concat(base, opening), 0o600); err != nil {
					t.Fatal(err)
				}
				ev, err := ops(egressways.Main, "egress-ways", "--phase close", map[string]string{"$1": region, "$2": manifest})
				if err != nil {
					t.Fatalf("region %s: %v", region, err)
				}
				// The step keeps the second evidence for its report.
				if err := os.WriteFile(filepath.Join(work, "not_proven_"+region+".txt"), []byte(ev[1]+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if len(ev) != 4 || !strings.HasSuffix(ev[0], " port-53-everywhere") || !strings.HasPrefix(ev[1], "Pods on the host network") || !strings.HasPrefix(ev[2], "closed for the hold: ") {
					t.Errorf("region %s: %q, want its list, what it does not prove and two closings", region, ev)
				}
				raw, err := os.ReadFile(manifest) //nolint:gosec // G304: a file of this test
				if err != nil {
					t.Fatal(err)
				}
				hold, err := yaml.YAMLToJSONStrict(raw)
				if err != nil {
					t.Fatalf("region %s: the hold is no YAML: %v\n%s", region, err, raw)
				}
				ownHostsStayOpen(t, region, hold)
				check := map[string]string{"$@": region}
				if _, err := ops(egressways.Main, "egress-ways", "--phase check", check); err == nil {
					t.Errorf("region %s: the check passes without a hold", region)
				}
				put(t, root, region, clusterWide+" cutover-egress-block", string(hold))
				if ev, err := ops(egressways.Main, "egress-ways", "--phase check", check); err != nil {
					t.Errorf("region %s: %q, %v", region, ev, err)
				}
				put(t, root, region, clusterWide, items(object{
					"metadata": object{"name": "late"},
					"spec":     object{"endpointSelector": object{}, "egress": []any{object{"toEntities": []any{"world"}}}},
				}))
				_, err = ops(egressways.Main, "egress-ways", "--phase check", check)
				if err == nil || !strings.Contains(err.Error(), "region "+region+": CiliumClusterwideNetworkPolicy late opens a way out to ") {
					t.Errorf("region %s: a policy that came later: %v", region, err)
				}
			}

			report := map[string]string{"${RUN_ID}": "7", "primary ${SECONDARY_POLICY_APPLIED}": "primary  second", "${FRONT_DOOR_JUDGED}": ""}
			if ev, err := ops(egressways.Main, "egress-ways", "--phase report", report); err != nil || len(ev) != 2 {
				t.Errorf("report: %q, %v", ev, err)
			}
			patches, _ := os.ReadFile(filepath.Join(root, "primary", "patches")) //nolint:gosec // G304: a file of this test
			for _, want := range []string{"region.primary.notProven", "region.second.notProven"} {
				if !strings.Contains(string(patches), `status {"data":{"step.egress-block-test.`+want+`":"7:Pods on the host network`) {
					t.Errorf("the status has no %s of this run: %s", want, patches)
				}
			}

			if ev, err := ops(egressways.Main, "egress-ways", "--phase release", map[string]string{"${HOLD_SENT:-}": "primary second"}); err != nil || len(ev) != 2 {
				t.Errorf("release: %q, %v", ev, err)
			}
			for region := range clouds {
				if _, err := os.Stat(filepath.Join(root, region, clusterWide+" cutover-egress-block")); err == nil {
					t.Errorf("region %s: the hold is still there", region)
				}
			}

			put(t, root, "second", "helmreleases.helm.toolkit.fluxcd.io site", object{"metadata": object{"labels": object{"catalyst.openova.io/app": "site"}}})
			put(t, root, "primary", "applications.apps.openova.io", items(object{
				"metadata": object{"name": "site", "namespace": "acme"},
				"status":   object{"conditions": []any{object{"type": "Ready", "status": "False", "reason": "Held", "message": "no Blueprint"}}},
			}))
			ev, err := ops(releaseowners.Main, "release-owners", "", map[string]string{"$1": "second", "${_pw_rel}": "acme/site "})
			if want := "region second: release acme/site: its owner Application acme/site: Ready=False (Held): no Blueprint"; err != nil || !slices.Equal(ev, []string{want}) {
				t.Errorf("release-owners: %q, %v; want %q", ev, err, want)
			}
		})
	}
}
