package intent

import (
	"context"
	"errors"
	"os"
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
