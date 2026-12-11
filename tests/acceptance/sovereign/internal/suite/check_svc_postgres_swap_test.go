package suite

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// swapG05 is the PostgreSQL swap: bp-postgres-managed renders one
// PostgresInstance per release in catalyst-infra, labelled with its Blueprint
// only, that names the binding path of each Context it serves.
var swapG05 = swapFixture{cs: svcSwapG05,
	leftLine: "get postgresinstances.compose.openova.io -A -l catalyst.openova.io/blueprint=bp-postgres-managed -o json",
	leftover: func(p string) obj { return swapPGInstance("pg-svc-g05-database-e2-0a1b2c3d", p) }}

// swapPGInstance is a PostgresInstance with one database bound at path.
func swapPGInstance(name, path string) obj {
	return obj{"metadata": obj{"namespace": "catalyst-infra", "name": name},
		"spec": obj{"databases": []any{obj{"name": "r", "owner": "r", "binding": obj{"path": path}}}}}
}

// The paths of the journey, written out: the expected values are never taken
// from the helpers of the code under test.
const (
	swapPGE1 = "mounted/data/gate-svc-g05/shared/binding-database/e1"
	swapPGE2 = "mounted/data/gate-svc-g05/shared/binding-database/e2"
	swapPGE3 = "mounted/data/gate-svc-g05/shared/binding-database/e3"
)

// swapPGLeftSamples counts the reads of the PostgresInstances, and answers
// them with answer when it is set.
func swapPGLeftSamples(f *swapFake, c *svcSwapCheck, answer func(n int) ([]byte, error)) *int {
	n := 0
	c.kubectl = func(r kube.Region, ctx context.Context, in io.Reader, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == f.leftLine {
			n++
			if answer != nil {
				return answer(n)
			}
		}
		return f.kubectl(r, ctx, in, args...)
	}
	return &n
}

// TestSvcSwapPGJourney: one consumer on bp-postgres, moved to
// bp-postgres-managed and back by two commits each; every step passes, the
// managed holder is at the version of its Blueprint, the PostgresInstances
// are read once after the move back and none is left.
func TestSvcSwapPGJourney(t *testing.T) {
	f := newSwapFakeOf(swapG05)
	c := swapCheck(f)
	samples := swapPGLeftSamples(f, &c, nil)
	r := runCheck(t, "svc-swap-pg", c, &CheckContext{})
	if got, want := pgSteps(r), []string{Pass, Pass, Pass, Pass, Pass, Pass, Pass, Pass, Pass}; !reflect.DeepEqual(got, want) {
		t.Fatalf("steps %v, want %v; failed %q", got, want, failedSteps(r))
	}
	wantCalls := []string{"ensure gate-svc-g05", "install gate-svc-g05 bp-capability-probe svc-g05 bp-postgres",
		"commit create intent/applications/svc-g05-database-e2.yaml, update intent/applications/svc-g05.yaml",
		"commit update intent/applications/svc-g05-database.yaml",
		"commit create intent/applications/svc-g05-database-e3.yaml, update intent/applications/svc-g05.yaml",
		"commit update intent/applications/svc-g05-database-e2.yaml",
		"remove gate-svc-g05"}
	if !reflect.DeepEqual(f.calls, wantCalls) {
		t.Errorf("calls %q, want %q", f.calls, wantCalls)
	}
	if want := map[string]string{swapPGE3: "bp-postgres"}; !reflect.DeepEqual(f.bao, want) {
		t.Errorf("bindings %v, want %v", f.bao, want)
	}
	if want := []string{swapPGE1, swapPGE2, swapPGE3}; !reflect.DeepEqual(f.writes, want) {
		t.Errorf("second writes on %v, want %v", f.writes, want)
	}
	managed := kube.Object(f.app("svc-g05-database-e2"))
	if ref, labels := managed.Get("spec", "blueprintRef"), managed.Get("metadata", "labels"); !reflect.DeepEqual(ref, map[string]any{"name": "bp-postgres-managed", "version": "0.2.0"}) ||
		!reflect.DeepEqual(labels, map[string]any{"catalyst.openova.io/blueprint": "bp-postgres-managed", "catalyst.openova.io/app": "svc-g05-database-e2", "gate": "svc-g05"}) {
		t.Errorf("the managed holder has blueprintRef %v and labels %v", ref, labels)
	}
	last := kube.Object(f.app("svc-g05-database-e3"))
	if ref := last.Str("spec", "blueprintRef", "name"); ref != "bp-postgres" {
		t.Errorf("the holder after the move back is of %q; want bp-postgres", ref)
	}
	held := last.Objects("spec", "parameters", "databases")
	if left := len(f.held("svc-g05-database")) + len(f.held("svc-g05-database-e2")); left != 0 || len(held) != 1 ||
		held[0].Str("binding", "path") != swapPGE3 || held[0].Str("capability") != "postgres" {
		t.Errorf("Contexts left on the old holders %d, on the last %v", left, held)
	}
	if len(f.composites) != 0 || *samples != 1 {
		t.Errorf("PostgresInstances %v at the end, read %d times; want none, read once", f.composites, *samples)
	}
}

// TestSvcSwapPGFailures: each defect of the PostgreSQL swap fails the step
// that measures it, no later step runs but the removal.
func TestSvcSwapPGFailures(t *testing.T) {
	at := func(commits int, change func(f *swapFake)) func(f *swapFake) {
		return func(f *swapFake) {
			if f.commits == commits {
				change(f)
			}
		}
	}
	all := []string{Pass, Pass, Pass, Pass, Pass, Pass, Pass, Pass, Pass}
	installed := []string{Pass, Fail, Pass}
	switched := []string{Pass, Pass, Pass, Fail, Pass}
	released := []string{Pass, Pass, Pass, Pass, Fail, Pass}
	back := []string{Pass, Pass, Pass, Pass, Pass, Pass, Fail, Pass}
	backReleased := []string{Pass, Pass, Pass, Pass, Pass, Pass, Pass, Fail, Pass}
	const old, holder = "svc-g05-database", "svc-g05-database-e2"
	cases := []struct {
		name  string
		after func(f *swapFake)
		steps []string
		want  string
		left  string // the evidence of the PostgresInstance left
	}{
		{name: "a PostgresInstance is left after the move back", after: at(4, func(f *swapFake) { f.composites = []obj{f.leftover(swapPGE2)} }),
			steps: backReleased, want: "timed out after 50ms; last observed: the PostgresInstance catalyst-infra/pg-svc-g05-database-e2-0a1b2c3d of the Context is still there",
			left: "catalyst-infra/pg-svc-g05-database-e2-0a1b2c3d"},
		{name: "the left one is found among the instances of others", after: at(4, func(f *swapFake) {
			f.composites = []obj{swapPGInstance("pg-other", "mounted/data/gate-svc-g04/shared/binding-database/e2"), swapPGInstance("pg-left", swapPGE1)}
		}), steps: backReleased, want: "the PostgresInstance catalyst-infra/pg-left of the Context is still there", left: "catalyst-infra/pg-left"},
		// An instance whose databases are of another Organization or another
		// alias is not the consumer's.
		{name: "the instances of another Organization and another alias", after: at(4, func(f *swapFake) {
			f.composites = []obj{swapPGInstance("pg-g04", "mounted/data/gate-svc-g04/shared/binding-database/e2"),
				swapPGInstance("pg-logs", "mounted/data/gate-svc-g05/shared/binding-logs/e2"), {"metadata": obj{"namespace": "catalyst-infra", "name": "pg-bare"}}}
		}), steps: all},
		{name: "another writer's binding at install", after: at(0, func(f *swapFake) { f.bao[swapPGE1] = "bp-postgres-managed" }),
			steps: installed, want: `the binding at ` + swapPGE1 + ` was written by "bp-postgres-managed"; want bp-postgres`},
		{name: "a binding without a key provider at install", after: at(0, func(f *swapFake) { f.bao[swapPGE1] = "(no key provider)" }),
			steps: installed, want: `the binding at ` + swapPGE1 + ` was written by "(no key provider)"`},
		{name: "the second write at install is accepted", after: at(0, func(f *swapFake) { f.write = swapAccepts }),
			steps: installed, want: "a second write on " + swapPGE1 + ", which holds the binding of bp-postgres, was written; one binding path has one writer"},
		{name: "the managed provider never writes its binding", after: at(1, func(f *swapFake) { delete(f.bao, swapPGE2) }),
			steps: switched, want: "timed out after 50ms; last observed: no binding at " + swapPGE2 + " yet"},
		{name: "another writer's binding at the managed path", after: at(1, func(f *swapFake) { f.bao[swapPGE2] = "bp-postgres" }),
			steps: switched, want: `the binding at ` + swapPGE2 + ` was written by "bp-postgres"; want none or bp-postgres-managed`},
		{name: "the Context at another path", after: at(1, func(f *swapFake) {
			f.setHeld(holder, swapContextOf(svcSwapG05, "mounted/data/gate-svc-g05/shared/binding-database/e9"))
		}), steps: switched, want: `path "mounted/data/gate-svc-g05/shared/binding-database/e9"; want postgres, v1 and ` + swapPGE2},
		{name: "the Context under another key", after: at(1, func(f *swapFake) {
			f.app(holder)["spec"].(obj)["parameters"] = obj{"buckets": []any{swapContextOf(svcSwapG05, swapPGE2)}}
		}), steps: switched, want: "timed out after 50ms; last observed: no Application of bp-postgres-managed holds a Context of svc-g05"},
		{name: "the old holder keeps the Context", after: at(2, func(f *swapFake) { f.setHeld(old, swapContextOf(svcSwapG05, swapPGE1)) }),
			steps: released, want: "[" + old + "] of bp-postgres still hold a Context of svc-g05"},
		{name: "the function test fails after the move back", after: at(3, func(f *swapFake) { f.hrs["svc-g05"] = []obj{swapConsumerHROf(svcSwapG05, f.revision, "Failed")} }),
			steps: back, want: "the function test of svc-g05 is fail"},
		{name: "the binding of another contract", after: at(0, func(f *swapFake) { f.consumerBinding()["contract"] = "v2" }),
			steps: installed, want: "want capability postgres, contract v1, mountPath /bindings/database and a path"},
		{name: "the binding of the object storage capability", after: at(0, func(f *swapFake) { f.consumerBinding()["capability"] = "object-storage" }),
			steps: installed, want: "want capability postgres, contract v1, mountPath /bindings/database and a path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFakeOf(swapG05)
			f.after = tc.after
			r := runCheck(t, "svc-swap-pg", swapCheck(f), &CheckContext{})
			failed := strings.Join(failedSteps(r), "\n")
			if got := pgSteps(r); !reflect.DeepEqual(got, tc.steps) || !strings.Contains(failed, tc.want) || f.removed != 1 {
				t.Errorf("steps %v (want %v), removed %d times, failed %q (want %q)", got, tc.steps, f.removed, failed, tc.want)
			}
			left := ""
			for _, s := range r.run.Steps {
				if v, ok := s.Evidence["left_instance"].(string); ok {
					left = v
				}
			}
			if left != tc.left {
				t.Errorf("the evidence of the instance left is %q; want %q", left, tc.left)
			}
		})
	}
}

// TestSvcSwapPGLeftReads: the read of the PostgresInstances after the move
// back. An instance the provider has not yet deleted is waited for; an
// unreadable list is waited for until the wait ends; a list that is not JSON
// fails at once.
func TestSvcSwapPGLeftReads(t *testing.T) {
	backReleased := []string{Pass, Pass, Pass, Pass, Pass, Pass, Pass, Fail, Pass}
	for _, tc := range []struct {
		name    string
		answer  func(f *swapFake) func(n int) ([]byte, error)
		steps   []string
		want    string
		samples int
	}{
		{name: "the instance goes at the third read", answer: func(f *swapFake) func(n int) ([]byte, error) {
			f.after = func(f *swapFake) {
				if f.commits == 4 {
					f.composites = []obj{f.leftover(swapPGE2)}
				}
			}
			return func(n int) ([]byte, error) {
				if n == 3 {
					f.composites = nil
				}
				return f.kubectl(kube.Region{}, context.Background(), nil, strings.Fields(f.leftLine)...)
			}
		}, steps: []string{Pass, Pass, Pass, Pass, Pass, Pass, Pass, Pass, Pass}, samples: 3},
		{name: "the kind is not served", answer: func(*swapFake) func(n int) ([]byte, error) {
			return func(int) ([]byte, error) {
				return nil, errors.New(`the server doesn't have a resource type "postgresinstances"`)
			}
		}, steps: backReleased, want: `timed out after 50ms; last observed: the server doesn't have a resource type "postgresinstances"`},
		{name: "the list is not JSON", answer: func(*swapFake) func(n int) ([]byte, error) {
			return func(int) ([]byte, error) { return []byte("{"), nil }
		}, steps: backReleased, want: "the PostgresInstances of gate-svc-g05 are not JSON", samples: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFakeOf(swapG05)
			c := swapCheck(f)
			samples := swapPGLeftSamples(f, &c, tc.answer(f))
			r := runCheck(t, "svc-swap-pg", c, &CheckContext{})
			failed := strings.Join(failedSteps(r), "\n")
			if got := pgSteps(r); !reflect.DeepEqual(got, tc.steps) || !strings.Contains(failed, tc.want) || f.removed != 1 {
				t.Errorf("steps %v (want %v), removed %d times, failed %q (want %q)", got, tc.steps, f.removed, failed, tc.want)
			}
			if tc.samples != 0 && *samples != tc.samples {
				t.Errorf("the PostgresInstances were read %d times; want %d", *samples, tc.samples)
			}
		})
	}
}

// TestSvcSwapPGOf: which PostgresInstance is the consumer's.
func TestSvcSwapPGOf(t *testing.T) {
	db := func(path string) obj { return obj{"name": "r", "owner": "r", "binding": obj{"path": path}} }
	with := func(dbs ...any) kube.Object { return kube.Object{"spec": obj{"databases": dbs}} }
	for _, tc := range []struct {
		name string
		item kube.Object
		want bool
	}{
		{"no spec", kube.Object{"metadata": obj{"name": "pg"}}, false},
		{"no databases", with(), false},
		{"databases that are not a list", kube.Object{"spec": obj{"databases": obj{"name": "r"}}}, false},
		{"a database without a binding", with(obj{"name": "r", "owner": "r"}), false},
		{"another alias", with(db("mounted/data/gate-svc-g05/shared/binding-logs/e2")), false},
		{"an alias that starts with the same name", with(db("mounted/data/gate-svc-g05/shared/binding-databases/e2")), false},
		{"another Organization", with(db("mounted/data/gate-svc-g04/shared/binding-database/e2")), false},
		{"an Organization that starts with the same name", with(db("mounted/data/gate-svc-g05x/shared/binding-database/e2")), false},
		{"no mount prefix", with(db("gate-svc-g05/shared/binding-database/e2")), false},
		{"the alias path without an epoch", with(db("mounted/data/gate-svc-g05/shared/binding-database")), false},
		{"the first epoch", with(db(swapPGE1)), true},
		{"the managed epoch", with(db(swapPGE2)), true},
		{"one database of several", with(db("mounted/data/gate-svc-g04/shared/binding-database/e1"), db(swapPGE3)), true},
	} {
		if got := svcSwapPGOf(svcSwapG05, tc.item); got != tc.want {
			t.Errorf("%s: %t, want %t", tc.name, got, tc.want)
		}
	}
}

// TestSvcSwapPGScripts: the registered SVC-G05 reads OpenBao with a token of
// gate-svc-g05 and the workload role, and writes as the producer at version 0
// under the id of SVC-G05; the intent repository is the one of gate-svc-g05.
func TestSvcSwapPGScripts(t *testing.T) {
	var read, write string
	kubectl := func(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		in := ""
		if stdin != nil {
			b, _ := io.ReadAll(stdin)
			in = string(b)
		}
		switch line := strings.Join(args, " "); {
		case line == "-n openbao get pods -l "+secScopeBaoPods+" --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
			return []byte("openbao-0"), nil
		case line == "-n gate-svc-g05 create token default --duration=10m --audience=openbao":
			return []byte("a.b.c\n"), nil
		case line == "-n seaweedfs create token object-bucket --duration=10m --audience=openbao":
			return []byte("d.e.f\n"), nil
		case line == "-n openbao exec -i openbao-0 -c openbao -- sh -s" && strings.Contains(in, "role='producer-binding'"):
			write = in
			return []byte("refused\n"), nil
		case line == "-n openbao exec -i openbao-0 -c openbao -- sh -s":
			read = in
			return []byte("ok bp-postgres-managed\n"), nil
		default:
			return nil, errors.New("unexpected kubectl " + line)
		}
	}
	// The registered check's own OpenBao client, with only its kubectl replaced.
	registered, _ := registry["SVC-G05"].(svcSwapCheck)
	bao, ok := registered.bao.(svcSwapBao)
	if !ok || bao.kubectl == nil {
		t.Fatalf("the registered SVC-G05 has no OpenBao client: %#v", registered.bao)
	}
	bao.kubectl = kubectl
	providers, err := bao.providers(context.Background(), kube.Region{}, swapPGE2)
	if want := map[string]string{swapPGE2: "bp-postgres-managed"}; err != nil || !reflect.DeepEqual(providers, want) {
		t.Errorf("providers %v %v, want %v", providers, err, want)
	}
	for _, want := range []string{"jwt='a.b.c'", "role='workload'", "-field=provider", "'gate-svc-g05/shared/binding-database/e2'"} {
		if !strings.Contains(read, want) {
			t.Errorf("the read script has no %q: %q", want, read)
		}
	}
	if answer, err := bao.overwrite(context.Background(), kube.Region{}, swapPGE1); answer != "refused" || err != nil {
		t.Errorf("the second write: %q %v", answer, err)
	}
	for _, want := range []string{"jwt='d.e.f'", "role='producer-binding'", "-cas=0", "provider=SVC-G05", "'gate-svc-g05/shared/binding-database/e1'"} {
		if !strings.Contains(write, want) {
			t.Errorf("the write script has no %q: %q", want, write)
		}
	}
	if strings.Contains(write, "gate-svc-g02") || strings.Contains(read, "gate-svc-g02") {
		t.Errorf("a script names the Organization of SVC-G02: %q %q", read, write)
	}
	if in := svcSwapReadIn("gate-svc-g05"); !strings.Contains(in, "/api/v1/repos/gate-svc-g05/catalyst-tenant/contents/$1?ref=main") {
		t.Errorf("the read of the intent repository is %q", in)
	}
}

// TestSvcSwapPGRegistered: the registry holds SVC-G05 with the PostgreSQL
// case and waits of 40 minutes, and SVC-G02 as it was.
func TestSvcSwapPGRegistered(t *testing.T) {
	c, ok := registry["SVC-G05"].(svcSwapCheck)
	if !ok {
		t.Fatalf("the registry must hold the swap check SVC-G05, holds %T", registry["SVC-G05"])
	}
	cs := c.cs
	if got, want := []string{cs.id, cs.org, cs.app, cs.consumer, cs.alias, cs.capability, cs.inCluster, cs.managed, cs.contexts},
		[]string{"SVC-G05", "gate-svc-g05", "svc-g05", "bp-capability-probe", "database", "postgres", "bp-postgres", "bp-postgres-managed", "databases"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the case is %q; want %q", got, want)
	}
	if got, want := []string{cs.left.resource, cs.left.selector, cs.left.kind, cs.left.evidence},
		[]string{"postgresinstances.compose.openova.io", "catalyst.openova.io/blueprint=bp-postgres-managed", "PostgresInstance", "left_instance"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the left composites are %q; want %q", got, want)
	}
	if cs.left.of == nil || !cs.left.of(cs, kube.Object(swapPGInstance("pg", swapPGE2))) || cs.left.of(cs, kube.Object(swapPGInstance("pg", "mounted/data/gate-svc-g02/shared/binding-database/e2"))) {
		t.Errorf("the registered filter does not tell the consumer's PostgresInstance")
	}
	if want := (svcSwapWaits{moved: 40 * time.Minute, proof: 40 * time.Minute, every: 10 * time.Second}); c.waits != want {
		t.Errorf("the waits are %+v; want %+v", c.waits, want)
	}
	if c.kubectl == nil || c.ensure == nil || c.install == nil || c.remove == nil || c.bao == nil {
		t.Errorf("the registered check lacks a reader or a writer")
	}
	if g, ok := c.git.(svcSwapGitHost); !ok || g.cs.id != "SVC-G05" || g.cs.org != "gate-svc-g05" {
		t.Errorf("the Git host of SVC-G05 is %T for %q", c.git, g.cs.org)
	}
	if b, ok := c.bao.(svcSwapBao); !ok || b.cs.id != "SVC-G05" || b.cs.org != "gate-svc-g05" {
		t.Errorf("the OpenBao client of SVC-G05 is %T for %q", c.bao, b.cs.org)
	}
	g02, ok := registry["SVC-G02"].(svcSwapCheck)
	if !ok || g02.cs.org != "gate-svc-g02" || g02.cs.left.of != nil || g02.cs.left.kind != "ObjectBucket" ||
		g02.waits != (svcSwapWaits{moved: 15 * time.Minute, proof: 15 * time.Minute, every: 10 * time.Second}) {
		t.Errorf("the registered SVC-G02 changed: %+v", g02.waits)
	}
}
