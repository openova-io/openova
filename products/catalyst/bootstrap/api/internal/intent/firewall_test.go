package intent

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

var coraza = FirewallChoice{Implementation: "coraza", Mode: "detect", Level: 1}

const gwPath = "clusters/example.invalid/intent/firewalls/gateway-system/public.yaml"

// committedFirewall reads the firewall file of gateway-system/public from the
// fake, failing the test when there is none.
func committedFirewall(t *testing.T, d Deps) (*unstructured.Unstructured, string) {
	t.Helper()
	obj, sha, err := CommittedFirewall(context.Background(), d, "gateway-system", "public")
	if err != nil {
		t.Fatalf("read the firewall file: %v", err)
	}
	return obj, sha
}

func liveFirewall(ns, name, gateway string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": FirewallAPIVersion,
		"kind":       FirewallKind,
		"spec":       map[string]interface{}{"gatewayRef": map[string]interface{}{"name": gateway}},
	}}
	obj.SetName(name)
	obj.SetNamespace(ns)
	return obj
}

func TestFirewallPathAndNameFitTheDefinition(t *testing.T) {
	if got := FirewallPath("example.invalid", "gateway-system", "public"); got != gwPath {
		t.Fatalf("FirewallPath = %q, want %q", got, gwPath)
	}
	if got := FirewallName("public"); got != "public" {
		t.Fatalf("FirewallName(public) = %q, want the Gateway's own name", got)
	}
	long := "a-gateway-name-that-is-longer-than-twenty"
	name := FirewallName(long)
	if len(name) > firewallNameMax || len(validation.IsDNS1123Label(name)) > 0 || !strings.HasPrefix(name, "a-gateway") {
		t.Fatalf("FirewallName(%q) = %q, want at most %d characters, a DNS label and the Gateway's first characters", long, name, firewallNameMax)
	}
	if name == FirewallName(long+"x") || name != FirewallName(long) {
		t.Fatalf("FirewallName must be stable and tell two long Gateways apart: %q", name)
	}
	if got := FirewallName("abcdefghij-abcdefghij"); strings.Contains(got, "--") || len(got) > firewallNameMax {
		t.Fatalf("FirewallName cut at a dash = %q, want no double dash", got)
	}
	if exact := "abcdefghij-abcdefghi"; len(exact) != firewallNameMax || FirewallName(exact) != exact {
		t.Fatalf("FirewallName of exactly %d characters = %q, want it unchanged", firewallNameMax, FirewallName(exact))
	}
}

// longGateway is a Gateway whose name is longer than a firewall name may be:
// its firewall object's name is not its own.
const longGateway = "edge-gateway-of-the-apps-namespace"

func TestSetFirewallAddsOneFileThatFluxApplies(t *testing.T) {
	f, c, d := newTest(t)
	out, err := SetFirewall(context.Background(), d, "gateway-system", "public", coraza, gitwrite.AbsentSHA, testUser, gitwrite.ViaConsole)
	if err != nil || !out.Applied || out.State != "" {
		t.Fatalf("SetFirewall add = %+v, %v; want applied", out, err)
	}
	commits := f.Commits()
	if len(commits) != 1 || len(commits[0].Paths) != 1 || commits[0].Paths[0] != gwPath {
		t.Fatalf("commits = %+v, want one commit of %s", commits, gwPath)
	}
	if !strings.HasPrefix(commits[0].Message, "Add firewall gateway-system/public") {
		t.Fatalf("commit message = %q", commits[0].Message)
	}
	obj, sha := committedFirewall(t, d)
	if out.ETag != sha {
		t.Fatalf("ETag = %q, want the committed blob %q", out.ETag, sha)
	}
	if errs := Validate(obj); len(errs) > 0 {
		t.Fatalf("the committed file fails the definition: %v", errs)
	}
	for path, want := range map[string]interface{}{
		"apiVersion":                          FirewallAPIVersion,
		"kind":                                FirewallKind,
		"metadata.name":                       "public",
		"metadata.namespace":                  "gateway-system",
		"spec.gatewayRef.name":                "public",
		"spec.mode":                           "detect",
		"spec.ruleSet.version":                FirewallRuleSetVersion,
		"spec.crossplane.compositionRef.name": "waf-coraza",
	} {
		got, _, _ := unstructured.NestedFieldNoCopy(obj.Object, strings.Split(path, ".")...)
		if got != want {
			t.Errorf("%s = %#v, want %#v", path, got, want)
		}
	}
	if got := FirewallChoiceOf(obj); got != coraza {
		t.Fatalf("FirewallChoiceOf = %+v, want %+v", got, coraza)
	}
	if c.Get(testCluster, firewallKind, "gateway-system", "public") == nil {
		t.Fatal("Flux did not apply the firewall to the cache")
	}
}

func TestSetFirewallChangesTheCommittedFileWhileTheLiveReadLags(t *testing.T) {
	f, c, d := newTest(t)
	f.off, d.SyncWait = true, 50*time.Millisecond
	first, err := SetFirewall(context.Background(), d, "gateway-system", "public", coraza, "", testUser, gitwrite.ViaConsole)
	if err != nil || first.Applied || first.State != StateCommitted {
		t.Fatalf("add with Flux behind = %+v, %v; want committed, not applied", first, err)
	}
	// The live read has nothing yet; the second write is based on the
	// committed document the first answered with.
	block := FirewallChoice{Implementation: "native", Mode: "block", Level: 3}
	second, err := SetFirewall(context.Background(), d, "gateway-system", "public", block, first.ETag, testUser, gitwrite.ViaConsole)
	if err != nil || second.State != StateCommitted || second.ETag == first.ETag {
		t.Fatalf("change on the committed blob with Flux behind = %+v, %v; want a second commit", second, err)
	}
	if n := len(f.Commits()); n != 2 {
		t.Fatalf("%d commits, want 2", n)
	}
	if c.Get(testCluster, firewallKind, "gateway-system", "public") != nil {
		t.Fatal("the fake applied a change while Flux was off")
	}
	obj, sha := committedFirewall(t, d)
	if got := FirewallChoiceOf(obj); got != block || sha != second.ETag {
		t.Fatalf("committed = %+v at %s, want %+v at %s", got, sha, block, second.ETag)
	}
	if !strings.HasPrefix(f.Commits()[1].Message, "Set firewall gateway-system/public") {
		t.Fatalf("change message = %q", f.Commits()[1].Message)
	}
	// The first blob is stale now.
	if _, err := SetFirewall(context.Background(), d, "gateway-system", "public", coraza, first.ETag, testUser, gitwrite.ViaConsole); !gitwrite.IsConflict(err) {
		t.Fatalf("a change on the replaced blob = %v, want a conflict", err)
	}
}

func TestSetFirewallKeepsTheFieldsTheChoiceDoesNotName(t *testing.T) {
	f, _, d := newTest(t)
	f.Put(OfferRepo, gwPath, []byte(`apiVersion: compose.openova.io/v1alpha1
kind: WebApplicationFirewall
metadata:
  name: public
  namespace: gateway-system
spec:
  gatewayRef:
    name: public
  mode: detect
  level: 1
  failureMode: open
  ruleSet:
    version: 4.14.0
  exclusions:
  - id: search-sql-words
    ruleIds: [942100]
    host: shop.example.invalid
    pathPrefix: /search
    reason: the search box takes SQL words
    approvedBy: jane
    expires: "2027-01-31"
`))
	_, sha := committedFirewall(t, d)
	if _, err := SetFirewall(context.Background(), d, "gateway-system", "public", FirewallChoice{Implementation: "coraza", Mode: "block", Level: 2}, sha, testUser, gitwrite.ViaConsole); err != nil {
		t.Fatalf("change: %v", err)
	}
	obj, _ := committedFirewall(t, d)
	if fm, _, _ := unstructured.NestedString(obj.Object, "spec", "failureMode"); fm != "open" {
		t.Fatalf("failureMode = %q, want the committed open", fm)
	}
	if ex, _, _ := unstructured.NestedSlice(obj.Object, "spec", "exclusions"); len(ex) != 1 {
		t.Fatalf("exclusions = %v, want the committed one", ex)
	}
	if got := FirewallChoiceOf(obj); got.Mode != "block" || got.Level != 2 || got.Implementation != "coraza" {
		t.Fatalf("choice = %+v", got)
	}
}

func TestSetFirewallRefusesBeforeItCommits(t *testing.T) {
	f, c, d := newTest(t)
	ctx := context.Background()
	var schema *SchemaError
	for _, tc := range []struct {
		choice FirewallChoice
		field  string
	}{
		{FirewallChoice{Implementation: "modsecurity", Mode: "detect", Level: 1}, "implementation"},
		{FirewallChoice{Mode: "detect", Level: 1}, "implementation"},
		{FirewallChoice{Implementation: "coraza", Mode: "audit", Level: 1}, "mode"},
		{FirewallChoice{Implementation: "coraza", Mode: "block", Level: 0}, "level"},
		{FirewallChoice{Implementation: "coraza", Mode: "block", Level: 5}, "level"},
	} {
		_, err := SetFirewall(ctx, d, "gateway-system", "public", tc.choice, "", testUser, gitwrite.ViaConsole)
		if !errors.As(err, &schema) || len(schema.Errors) != 1 || schema.Errors[0].Field != tc.field {
			t.Fatalf("%+v: err = %v, want a schema error naming %s alone", tc.choice, err, tc.field)
		}
	}
	if _, err := SetFirewall(ctx, d, "../etc", "public", coraza, "", testUser, gitwrite.ViaConsole); !errors.As(err, &schema) {
		t.Fatalf("a namespace that is no label = %v, want a schema error", err)
	}
	// A change of no file, and a create of a file that exists.
	if _, err := SetFirewall(ctx, d, "gateway-system", "public", coraza, "abc", testUser, gitwrite.ViaConsole); !gitwrite.IsConflict(err) {
		t.Fatalf("a change with no file = %v, want a conflict", err)
	}
	f.Put(OfferRepo, gwPath, []byte("apiVersion: compose.openova.io/v1alpha1\nkind: WebApplicationFirewall\nmetadata:\n  name: public\n  namespace: gateway-system\n"))
	var conflict *gitwrite.ConflictError
	if _, err := SetFirewall(ctx, d, "gateway-system", "public", coraza, gitwrite.AbsentSHA, testUser, gitwrite.ViaConsole); !errors.As(err, &conflict) {
		t.Fatalf("a create where a file exists = %v, want a conflict", err)
	}
	_, sha := committedFirewall(t, d)
	if _, err := SetFirewall(ctx, d, "gateway-system", "public", coraza, "0000", testUser, gitwrite.ViaConsole); !errors.As(err, &conflict) || conflict.Current != sha {
		t.Fatalf("a change on another blob = %v, want a conflict naming the current blob %s", err, sha)
	}
	// A firewall that runs without a file was written by hand; it is found by
	// its own name, not the Gateway's.
	if FirewallName(longGateway) == longGateway {
		t.Fatalf("the fixture Gateway %q must be longer than a firewall name", longGateway)
	}
	c.set(liveFirewall("apps", FirewallName(longGateway), longGateway))
	for _, ifMatch := range []string{"", "abc"} {
		if _, err := SetFirewall(ctx, d, "apps", longGateway, coraza, ifMatch, testUser, gitwrite.ViaConsole); !errors.Is(err, ErrFirewallNotInGit) {
			t.Fatalf("If-Match %q on a hand-written firewall = %v, want ErrFirewallNotInGit", ifMatch, err)
		}
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits after refusals, want none", n)
	}
}

func TestDeleteFirewallDeletesTheCommittedFile(t *testing.T) {
	f, c, d := newTest(t)
	ctx := context.Background()
	out, err := SetFirewall(ctx, d, "gateway-system", "public", coraza, "", testUser, gitwrite.ViaConsole)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := DeleteFirewall(ctx, d, "gateway-system", "public", "", testUser, gitwrite.ViaConsole); !errors.Is(err, ErrIfMatchRequired) {
		t.Fatalf("a removal without If-Match = %v, want ErrIfMatchRequired", err)
	}
	if _, err := DeleteFirewall(ctx, d, "gateway-system", "public", "0000", testUser, gitwrite.ViaConsole); !gitwrite.IsConflict(err) {
		t.Fatalf("a removal on another blob = %v, want a conflict", err)
	}
	gone, err := DeleteFirewall(ctx, d, "gateway-system", "public", out.ETag, testUser, gitwrite.ViaConsole)
	if err != nil || !gone.Applied {
		t.Fatalf("removal = %+v, %v; want applied", gone, err)
	}
	commits := f.Commits()
	if len(commits) != 2 || !strings.HasPrefix(commits[1].Message, "Remove firewall gateway-system/public") {
		t.Fatalf("commits = %+v, want the add and one removal", commits)
	}
	if _, _, err := CommittedFirewall(ctx, d, "gateway-system", "public"); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("the file after the removal: %v, want not found", err)
	}
	if c.Get(testCluster, firewallKind, "gateway-system", "public") != nil {
		t.Fatal("Flux did not prune the firewall")
	}
	if _, err := DeleteFirewall(ctx, d, "gateway-system", "public", out.ETag, testUser, gitwrite.ViaConsole); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("a second removal = %v, want not found", err)
	}
	for _, ifMatch := range []string{"", gitwrite.AbsentSHA} {
		if none, err := DeleteFirewall(ctx, d, "gateway-system", "public", ifMatch, testUser, gitwrite.ViaConsole); err != nil || !none.Applied || !none.Noop {
			t.Fatalf("removing no file with If-Match %q = %+v, %v; want applied with nothing committed", ifMatch, none, err)
		}
	}
	if n := len(f.Commits()); n != 2 {
		t.Fatalf("%d commits after removing no file, want 2", n)
	}
	c.set(liveFirewall("apps", FirewallName(longGateway), longGateway))
	for _, ifMatch := range []string{"", gitwrite.AbsentSHA, "abc"} {
		if _, err := DeleteFirewall(ctx, d, "apps", longGateway, ifMatch, testUser, gitwrite.ViaConsole); !errors.Is(err, ErrFirewallNotInGit) {
			t.Fatalf("removing a hand-written firewall with If-Match %q = %v, want ErrFirewallNotInGit", ifMatch, err)
		}
	}
}

func TestDeleteFirewallOfACommittedFileFluxHasNotApplied(t *testing.T) {
	f, _, d := newTest(t)
	f.off, d.SyncWait = true, 50*time.Millisecond
	out, err := SetFirewall(context.Background(), d, "gateway-system", "public", coraza, "", testUser, gitwrite.ViaConsole)
	if err != nil || out.Applied {
		t.Fatalf("add = %+v, %v", out, err)
	}
	if _, err := DeleteFirewall(context.Background(), d, "gateway-system", "public", out.ETag, testUser, gitwrite.ViaConsole); err != nil {
		t.Fatalf("removing the committed file Flux has not applied: %v", err)
	}
	if n := len(f.Commits()); n != 2 {
		t.Fatalf("%d commits, want 2", n)
	}
}

func TestCheckFirewallReadsTheDefinition(t *testing.T) {
	for _, impl := range []string{"coraza", "native"} {
		for _, mode := range []string{"detect", "block"} {
			for level := int64(1); level <= 4; level++ {
				if err := CheckFirewall(FirewallChoice{Implementation: impl, Mode: mode, Level: level}); err != nil {
					t.Fatalf("%s %s %d: %v", impl, mode, level, err)
				}
			}
		}
	}
	var schema *SchemaError
	if err := CheckFirewall(FirewallChoice{}); !errors.As(err, &schema) || len(schema.Errors) != 3 {
		t.Fatalf("an empty choice = %v, want three fields", err)
	}
}

func TestFirewallRuleSetVersionIsOneTheFilterCarries(t *testing.T) {
	b, err := os.ReadFile(repoRoot + "/platform/crossplane-claims/chart/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		WAF struct {
			RuleSetVersions []string `json:"ruleSetVersions"`
		} `json:"waf"`
	}
	if err := yaml.Unmarshal(b, &values); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(values.WAF.RuleSetVersions, FirewallRuleSetVersion) {
		t.Fatalf("FirewallRuleSetVersion %s is not in waf.ruleSetVersions %v", FirewallRuleSetVersion, values.WAF.RuleSetVersions)
	}
}

// kitFirewall is the object the kit creates in front of the public Gateway
// (clusters/_template/sovereign-firewall/), as the cluster holds it.
func kitFirewall() *unstructured.Unstructured {
	obj := liveFirewall("kube-system", "cilium-gateway", "cilium-gateway")
	obj.SetLabels(map[string]string{FirewallFrontLabel: "true", "catalyst.openova.io/component": "sovereign-firewall"})
	obj.SetAnnotations(map[string]string{"kustomize.toolkit.fluxcd.io/ssa": "IfNotPresent"})
	obj.Object["spec"] = map[string]interface{}{
		"gatewayRef":  map[string]interface{}{"name": "cilium-gateway"},
		"mode":        "detect",
		"level":       int64(1),
		"ruleSet":     map[string]interface{}{"version": "4.14.0"},
		"failureMode": "closed",
		"hostOverrides": []interface{}{
			map[string]interface{}{"host": "auth.example.invalid", "mode": "block"},
			map[string]interface{}{"host": "registry.example.invalid", "requestBody": "pass"},
			map[string]interface{}{"host": "gitea.example.invalid", "requestBody": "pass"},
			map[string]interface{}{"host": "bao.example.invalid", "requestBody": "pass"},
			map[string]interface{}{"host": "grafana.example.invalid", "requestBody": "pass"},
			map[string]interface{}{"host": "models.example.invalid", "requestBody": "pass"},
			map[string]interface{}{"host": "mcp.example.invalid", "requestBody": "pass"},
		},
		"crossplane": map[string]interface{}{
			"compositionRef": map[string]interface{}{"name": "waf-coraza"},
			"resourceRefs":   []interface{}{map[string]interface{}{"kind": "Object", "name": "x"}},
		},
	}
	return obj
}

// TestKitFirewallIsTheFileOfTheKit holds the copy above to the file, and the
// file to the definition of the kind.
func TestKitFirewallIsTheFileOfTheKit(t *testing.T) {
	b, err := os.ReadFile(repoRoot + "/clusters/_template/sovereign-firewall/firewall.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var file unstructured.Unstructured
	if err := yaml.Unmarshal([]byte(strings.ReplaceAll(string(b), "${SOVEREIGN_FQDN}", "example.invalid")), &file.Object); err != nil {
		t.Fatal(err)
	}
	if errs := Validate(&file); len(errs) != 0 {
		t.Fatalf("the kit's firewall does not match its definition: %v", errs)
	}
	version, _, _ := unstructured.NestedString(file.Object, "spec", "ruleSet", "version")
	if version != FirewallRuleSetVersion {
		t.Fatalf("the kit asks for rule set %q, the console writes %q", version, FirewallRuleSetVersion)
	}
	want := kitFirewall()
	unstructured.RemoveNestedField(want.Object, "spec", "crossplane", "resourceRefs")
	got, _ := yaml.Marshal([]any{file.GetName(), file.GetNamespace(), file.GetLabels(), file.GetAnnotations(), file.Object["spec"]})
	exp, _ := yaml.Marshal([]any{want.GetName(), want.GetNamespace(), want.GetLabels(), want.GetAnnotations(), want.Object["spec"]})
	if string(got) != string(exp) {
		t.Fatalf("kitFirewall is not the file of the kit:\n%s\nwant\n%s", exp, got)
	}
}

// TestSetFirewallTakesTheKitsFirewallOver: the first change of the kit's object
// writes the file from what runs, so the sign-in host stays in block mode and
// uploads to the registry and Git still pass, and leaves behind what would keep Flux from applying the file.
func TestSetFirewallTakesTheKitsFirewallOver(t *testing.T) {
	f, c, d := newTest(t)
	c.set(kitFirewall())
	ctx := context.Background()
	native := FirewallChoice{Implementation: "native", Mode: "detect", Level: 1}
	if _, err := SetFirewall(ctx, d, "kube-system", "cilium-gateway", native, "", testUser, gitwrite.ViaConsole); !errors.Is(err, ErrFirewallInFront) {
		t.Fatalf("an implementation without a listener = %v, want ErrFirewallInFront", err)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits after the refusal, want none", n)
	}
	block := FirewallChoice{Implementation: "coraza", Mode: "block", Level: 2}
	if _, err := SetFirewall(ctx, d, "kube-system", "cilium-gateway", block, "", testUser, gitwrite.ViaConsole); err != nil {
		t.Fatalf("the first change: %v", err)
	}
	obj, sha, err := CommittedFirewall(ctx, d, "kube-system", "cilium-gateway")
	if err != nil {
		t.Fatal(err)
	}
	if obj.GetName() != "cilium-gateway" || obj.GetLabels()[FirewallFrontLabel] != "true" {
		t.Errorf("the file names %q with labels %v, want the kit's name and the front label", obj.GetName(), obj.GetLabels())
	}
	if v, ok := obj.GetAnnotations()["kustomize.toolkit.fluxcd.io/ssa"]; ok {
		t.Errorf("the file carries ssa=%s: Flux would never apply it over the kit's object", v)
	}
	spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
	hosts, _, _ := unstructured.NestedSlice(obj.Object, "spec", "hostOverrides")
	if want, _, _ := unstructured.NestedSlice(kitFirewall().Object, "spec", "hostOverrides"); !reflect.DeepEqual(hosts, want) {
		t.Errorf("hostOverrides = %v, want the kit's own: %v", hosts, want)
	}
	if spec["mode"] != "block" || spec["failureMode"] != "closed" {
		t.Errorf("spec = %v, want mode block and failureMode closed", spec)
	}
	if _, ok, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "crossplane", "resourceRefs"); ok {
		t.Error("the file carries Crossplane's own resourceRefs")
	}
	// The file keeps the mark, so a later change and a removal are refused too.
	if _, err := SetFirewall(ctx, d, "kube-system", "cilium-gateway", native, sha, testUser, gitwrite.ViaConsole); !errors.Is(err, ErrFirewallInFront) {
		t.Errorf("a change of the file to an implementation without a listener = %v, want ErrFirewallInFront", err)
	}
	if _, err := DeleteFirewall(ctx, d, "kube-system", "cilium-gateway", sha, testUser, gitwrite.ViaConsole); !errors.Is(err, ErrFirewallInFront) {
		t.Errorf("a removal of the file = %v, want ErrFirewallInFront", err)
	}
	if n := len(f.Commits()); n != 1 {
		t.Errorf("%d commits, want the one change", n)
	}
}

// frontedGateway is the Gateway of the kit's firewall with its listeners on
// ports.
func frontedGateway(ports ...int64) *unstructured.Unstructured {
	gw := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "Gateway"}}
	gw.SetNamespace("kube-system")
	gw.SetName("cilium-gateway")
	var ls []interface{}
	for _, p := range ports {
		ls = append(ls, map[string]interface{}{"port": p})
	}
	gw.Object["spec"] = map[string]interface{}{"listeners": ls}
	return gw
}

// TestDeleteFirewallAfterTheGatewayTookThePortsBack: the file of the firewall
// in front can be removed once the switch is off, and not a moment earlier.
func TestDeleteFirewallAfterTheGatewayTookThePortsBack(t *testing.T) {
	f, c, d := newTest(t)
	ctx := context.Background()
	c.set(kitFirewall())
	c.set(frontedGateway(8444, 8081))
	if _, err := SetFirewall(ctx, d, "kube-system", "cilium-gateway", FirewallChoice{Implementation: "coraza", Mode: "block", Level: 1}, "", testUser, gitwrite.ViaConsole); err != nil {
		t.Fatal(err)
	}
	_, sha, err := CommittedFirewall(ctx, d, "kube-system", "cilium-gateway")
	if err != nil {
		t.Fatal(err)
	}
	before := len(f.Commits())
	for name, ports := range map[string][]int64{"both inner": {8444, 8081}, "one inner": {443, 8081}, "no listener": nil} {
		c.set(frontedGateway(ports...))
		if _, err := DeleteFirewall(ctx, d, "kube-system", "cilium-gateway", sha, testUser, gitwrite.ViaConsole); !errors.Is(err, ErrFirewallInFront) {
			t.Errorf("%s: %v, want ErrFirewallInFront", name, err)
		}
	}
	if n := len(f.Commits()); n != before {
		t.Fatalf("%d commits after the refusals, want %d", n, before)
	}
	c.set(frontedGateway(443, 443, 80))
	if _, err := DeleteFirewall(ctx, d, "kube-system", "cilium-gateway", sha, testUser, gitwrite.ViaConsole); err != nil {
		t.Fatalf("the Gateway holds 443 and 80 again: %v", err)
	}
	if _, _, err := CommittedFirewall(ctx, d, "kube-system", "cilium-gateway"); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("the file after its removal: %v, want ErrNotFound", err)
	}
}

func TestDeleteFirewallRefusesTheKitsFirewallWithoutAFile(t *testing.T) {
	f, c, d := newTest(t)
	c.set(kitFirewall())
	for _, ifMatch := range []string{"", gitwrite.AbsentSHA} {
		if _, err := DeleteFirewall(context.Background(), d, "kube-system", "cilium-gateway", ifMatch, testUser, gitwrite.ViaConsole); !errors.Is(err, ErrFirewallInFront) {
			t.Errorf("a removal with If-Match %q = %v, want ErrFirewallInFront", ifMatch, err)
		}
	}
	if n := len(f.Commits()); n != 0 {
		t.Errorf("%d commits, want none", n)
	}
}
