package binding

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
)

const (
	sharedE3 = "mounted/data/acme/shared/binding-sql/e3"
	vaultE7  = "mounted/data/acme/sa/vault/binding-sql/e7"
)

// ready is o at generation 2 with Ready=True of that generation.
func ready(o map[string]interface{}) unstructured.Unstructured {
	o["status"] = map[string]interface{}{"observedGeneration": int64(2),
		"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}}}
	u := unstructured.Unstructured{Object: o}
	u.SetGeneration(2)
	return u
}

// moveWiki is Application wiki of acme with its binding sql at path.
func moveWiki(path string) unstructured.Unstructured {
	return ready(map[string]interface{}{"metadata": map[string]interface{}{"name": "wiki", "namespace": "acme"},
		"spec": map[string]interface{}{"regions": []interface{}{"r1"}, "parameters": map[string]interface{}{"bindings": map[string]interface{}{
			"sql": map[string]interface{}{"capability": "postgres", "contract": "v1", "path": path, "mountPath": "/m"}}}}})
}

// moveDB is Application db of acme, an instance of blueprint at a version that keeps such bindings, whose Context for wiki is at path beside previous.
func moveDB(blueprint, path, previous, account string) unstructured.Unstructured {
	held := map[string]interface{}{"path": path}
	if previous != "" {
		held["previous"] = previous
	}
	consumer := map[string]interface{}{"namespace": "acme", "application": "wiki"}
	if account != "" {
		consumer["serviceAccount"] = account
	}
	return ready(map[string]interface{}{"metadata": map[string]interface{}{"name": "db", "namespace": "acme"},
		"spec": map[string]interface{}{"blueprintRef": map[string]interface{}{"name": blueprint, "version": "0.2.56"}, "parameters": map[string]interface{}{"databases": []interface{}{
			map[string]interface{}{"name": "other", "binding": map[string]interface{}{"path": "mounted/data/acme/shared/binding-sql/e1"}, "consumer": map[string]interface{}{}},
			map[string]interface{}{"name": "wiki", "alias": "sql", "binding": held, "consumer": consumer}}}}})
}

// moveRelease is a HelmRelease of wiki that carries the binding path.
func moveRelease(path string) unstructured.Unstructured {
	return ready(map[string]interface{}{"metadata": map[string]interface{}{"name": "wiki"},
		"spec": map[string]interface{}{"values": map[string]interface{}{"bindings": map[string]interface{}{"sql": map[string]interface{}{"path": path}}}}})
}

func sqlFor(account string) []capability.Requirement {
	return []capability.Requirement{{Capability: "postgres", Contract: "v1", Alias: "sql", ServiceAccount: account}}
}

// TestPlanMoves — SEC-622: what an update writes on both sides. The old login is given up only when every pod of
// the consumer is seen to use the new one; anything less keeps both.
func TestPlanMoves(t *testing.T) {
	pendingVault := PendingPath("acme", "vault", "sql", "postgres")
	pendingWeb := PendingPath("acme", "web", "sql", "postgres")
	notReady := moveRelease(vaultE7)
	_ = unstructured.SetNestedSlice(notReady.Object, []interface{}{map[string]interface{}{"type": "Ready", "status": "False"}}, "status", "conditions")
	behind := moveRelease(vaultE7)
	behind.SetGeneration(3)
	noWait := moveRelease(vaultE7)
	_ = unstructured.SetNestedField(noWait.Object, true, "spec", "upgrade", "disableWait")
	one := func(o unstructured.Unstructured) []unstructured.Unstructured { return []unstructured.Unstructured{o} }

	cases := []struct {
		name                    string
		at, previous, account   string // the state: the binding path, the login beside it, the account of the Context
		requires                []capability.Requirement
		releases                []unstructured.Unstructured
		blueprint               string
		wantAt, wantPrev, wantA string
		unchanged               bool
		status                  int
		code                    string
	}{
		{name: "start: shared to vault, both logins stand", at: sharedE3, requires: sqlFor("vault"), wantAt: pendingVault, wantPrev: sharedE3, wantA: "vault"},
		{name: "start back to shared", at: vaultE7, account: "vault", requires: sqlFor(""), wantAt: PendingPath("acme", "", "sql", "postgres"), wantPrev: vaultE7},
		{name: "nothing to move", at: sharedE3, requires: sqlFor(""), unchanged: true},
		{name: "finish when all pods use the new login", at: vaultE7, previous: sharedE3, account: "vault", requires: sqlFor("vault"), releases: one(moveRelease(vaultE7)), wantAt: vaultE7, wantA: "vault"},
		{name: "finish without the Blueprint read", at: vaultE7, previous: sharedE3, account: "vault", releases: one(moveRelease(vaultE7)), wantAt: vaultE7, wantA: "vault"},
		{name: "no finish: the release has the old path", at: vaultE7, previous: sharedE3, account: "vault", requires: sqlFor("vault"), releases: one(moveRelease(sharedE3)), unchanged: true},
		{name: "no finish: the release is not Ready", at: vaultE7, previous: sharedE3, account: "vault", requires: sqlFor("vault"), releases: one(notReady), unchanged: true},
		{name: "no finish: the release has not seen its generation", at: vaultE7, previous: sharedE3, account: "vault", requires: sqlFor("vault"), releases: one(behind), unchanged: true},
		{name: "no finish: the release does not wait for its pods", at: vaultE7, previous: sharedE3, account: "vault", requires: sqlFor("vault"), releases: one(noWait), unchanged: true},
		{name: "no finish: no release in this cluster", at: vaultE7, previous: sharedE3, account: "vault", requires: sqlFor("vault"), unchanged: true},
		{name: "back before the finish swaps the two logins", at: vaultE7, previous: sharedE3, account: "vault", requires: sqlFor(""), wantAt: sharedE3, wantPrev: vaultE7},
		{name: "a third account waits for the finish", at: vaultE7, previous: sharedE3, account: "vault", requires: sqlFor("web"), status: http.StatusConflict, code: "binding-move-in-progress"},
		{name: "a third account after the pods moved", at: vaultE7, previous: sharedE3, account: "vault", requires: sqlFor("web"), releases: one(moveRelease(vaultE7)), wantAt: pendingWeb, wantPrev: vaultE7, wantA: "web"},
		{name: "a provider that keeps no such binding", at: sharedE3, blueprint: "bp-postgres-managed", requires: sqlFor("vault"), status: http.StatusUnprocessableEntity, code: "service-account-not-supported"},
		{name: "no provider holds the path", at: "mounted/data/acme/shared/binding-sql/e9", blueprint: "none", requires: sqlFor("vault"), status: http.StatusConflict, code: "binding-not-applied"},
		{name: "an alias the Blueprint no longer requires", at: sharedE3, requires: []capability.Requirement{}, unchanged: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blueprint := tc.blueprint
			if blueprint == "" {
				blueprint = "bp-postgres"
			}
			wiki, db := moveWiki(tc.at), moveDB(blueprint, tc.at, tc.previous, tc.account)
			if blueprint == "none" {
				db = moveDB("bp-postgres", sharedE3, "", "")
			}
			if got := Unfinished(&wiki, one(db)); got != (tc.previous != "") {
				t.Errorf("Unfinished = %v", got)
			}
			moves, refusal := PlanMoves(&wiki, tc.requires, one(db), tc.releases)
			if tc.status != 0 {
				if refusal == nil || refusal.Status != tc.status || refusal.Code != tc.code {
					t.Fatalf("refusal %+v, want %d %s", refusal, tc.status, tc.code)
				}
				return
			}
			if refusal != nil {
				t.Fatal(refusal)
			}
			if tc.unchanged {
				if len(moves.Providers()) != 0 || len(moves.Live()) != 0 {
					t.Fatalf("moves %+v, want none", moves)
				}
				return
			}
			wikiFile, dbFile := wiki.DeepCopy(), db.DeepCopy()
			edits := moves.Providers()
			if len(edits) != 1 || edits[0].Name != "db" || len(moves.Live()) != 1 || moves.Live()[0].GetName() != "db" {
				t.Fatalf("edits %+v of %d live providers, want one of db", edits, len(moves.Live()))
			}
			// A commit that lost a race is made again on the fresh file; the edit is the same on a file that has it.
			for i := 0; i < 2; i++ {
				if err := errors.Join(moves.Consumer(wikiFile), edits[0].Mutate(dbFile)); err != nil {
					t.Fatal(err)
				}
			}
			at, _, _ := unstructured.NestedString(wikiFile.Object, "spec", "parameters", "bindings", "sql", "path")
			contexts, _, _ := unstructured.NestedSlice(dbFile.Object, "spec", "parameters", "databases")
			entry := contexts[1].(map[string]interface{})
			account, _ := entry["consumer"].(map[string]interface{})["serviceAccount"].(string)
			held := entry["binding"].(map[string]interface{})
			if at != tc.wantAt || held["path"] != tc.wantAt || previousOf(entry) != tc.wantPrev || account != tc.wantA {
				t.Errorf("consumer at %s, provider at %v beside %q for %q; want %s beside %q for %q", at, held["path"], previousOf(entry), account, tc.wantAt, tc.wantPrev, tc.wantA)
			}
			if tc.wantPrev == "" {
				if _, there := held["previous"]; there {
					t.Error("the finished move leaves the key previous")
				}
			}
			if other := contexts[0].(map[string]interface{}); other["binding"].(map[string]interface{})["path"] != "mounted/data/acme/shared/binding-sql/e1" {
				t.Errorf("the Context of another binding changed: %v", other)
			}
		})
	}
}

// TestPlanMovesWaitsForEveryRegion: an application in two regions of which this cluster shows one keeps its first
// login, since the pods of the other region may still use it.
func TestPlanMovesWaitsForEveryRegion(t *testing.T) {
	wiki, db := moveWiki(vaultE7), moveDB("bp-postgres", vaultE7, sharedE3, "vault")
	if err := unstructured.SetNestedSlice(wiki.Object, []interface{}{"r1", "r2"}, "spec", "regions"); err != nil {
		t.Fatal(err)
	}
	for releases, finished := range map[int]bool{1: false, 2: true} {
		var seen []unstructured.Unstructured
		for range releases {
			seen = append(seen, moveRelease(vaultE7))
		}
		moves, refusal := PlanMoves(&wiki, sqlFor("vault"), []unstructured.Unstructured{db}, seen)
		if refusal != nil {
			t.Fatal(refusal)
		}
		if got := len(moves.Providers()) == 1; got != finished {
			t.Errorf("%d of 2 regions seen: the first login is dropped = %v, want %v", releases, got, finished)
		}
	}
}

// TestMovesRefuseAFileThatWentOn — a file that is neither where the cluster has the binding nor already with the
// account asked for is not written: the move was planned on a state that is gone.
func TestMovesRefuseAFileThatWentOn(t *testing.T) {
	wiki, db := moveWiki(sharedE3), moveDB("bp-postgres", sharedE3, "", "")
	moves, refusal := PlanMoves(&wiki, sqlFor("vault"), []unstructured.Unstructured{db}, nil)
	if refusal != nil {
		t.Fatal(refusal)
	}
	for _, at := range []string{"mounted/data/acme/shared/binding-sql/e5", "mounted/data/acme/sa/web/binding-sql/e5"} {
		wikiFile, dbFile := moveWiki(at), moveDB("bp-postgres", at, "", "")
		for side, err := range map[string]error{"consumer": moves.Consumer(&wikiFile), "provider": moves.Providers()[0].Mutate(&dbFile)} {
			var r *Refusal
			if !errors.As(err, &r) || r.Status != http.StatusConflict || r.Code != "binding-not-applied" {
				t.Errorf("%s at %s: %v, want 409 binding-not-applied", side, at, err)
			}
		}
	}
}

// TestPlanMovesRefusesAnOlderProvider — an installed provider stays on its version until its own update. One whose
// chart keeps no binding for one account is refused with its name, before anything is written; a move back to the
// shared binding needs nothing of it. A provider's file that names an older version than the cluster is not written.
func TestPlanMovesRefusesAnOlderProvider(t *testing.T) {
	at := func(version string) unstructured.Unstructured {
		db := moveDB("bp-postgres", sharedE3, "", "")
		_ = unstructured.SetNestedField(db.Object, version, "spec", "blueprintRef", "version")
		return db
	}
	wiki := moveWiki(sharedE3)
	for _, version := range []string{"0.2.55", "0.1.99", "", "latest"} {
		moves, r := PlanMoves(&wiki, sqlFor("vault"), []unstructured.Unstructured{at(version)}, nil)
		if r == nil || r.Status != http.StatusConflict || r.Code != "provider-update-required" || !strings.Contains(r.Message, `"db"`) || len(moves.Live()) != 0 {
			t.Errorf("provider at %q: %+v, moves %+v; want 409 provider-update-required that names db", version, r, moves)
		}
		if _, r := PlanMoves(&wiki, sqlFor(""), []unstructured.Unstructured{at(version)}, nil); r != nil {
			t.Errorf("provider at %q, a shared binding: %+v", version, r)
		}
	}
	back, old := moveWiki(vaultE7), moveDB("bp-postgres", vaultE7, "", "vault")
	_ = unstructured.SetNestedField(old.Object, "0.2.55", "spec", "blueprintRef", "version")
	if moves, r := PlanMoves(&back, sqlFor(""), []unstructured.Unstructured{old}, nil); r != nil || len(moves.Live()) != 1 {
		t.Errorf("back to shared on an older provider: %+v, moves %+v", r, moves)
	}

	moves, refusal := PlanMoves(&wiki, sqlFor("vault"), []unstructured.Unstructured{at("0.2.56")}, nil)
	if refusal != nil {
		t.Fatal(refusal)
	}
	file := at("0.2.55")
	before := file.DeepCopy()
	var r *Refusal
	if err := moves.Providers()[0].Mutate(&file); !errors.As(err, &r) || r.Code != "provider-update-required" || !reflect.DeepEqual(file.Object, before.Object) {
		t.Errorf("a file at an older version: %v, file %v", err, file.Object)
	}
}

// TestPlanMovesRefusesAProviderSharedByOrganizations — its binding lies with the consumer, not in an Application
// of the Organization, and has no form for one account.
func TestPlanMovesRefusesAProviderSharedByOrganizations(t *testing.T) {
	wiki := pgApp("acme", "wiki", "sql", 3)
	if _, r := PlanMoves(wiki, sqlFor("vault"), nil, nil); r == nil || r.Code != "service-account-not-supported" {
		t.Fatalf("refusal %+v", r)
	}
	if m, r := PlanMoves(wiki, sqlFor(""), nil, nil); r != nil || len(m.Live()) != 0 {
		t.Fatalf("a shared binding moves: %+v %v", m, r)
	}
}

// TestABindingForOneServiceAccount — both sides of an install name the path of the account, and the provider's
// Context names the account the binder writes for.
func TestABindingForOneServiceAccount(t *testing.T) {
	r := &Resolved{Requirement: sqlFor("vault")[0]}
	bindings := map[string]interface{}{}
	Add(bindings, r, "acme")
	entry := ContextEntry(r, "bp-wiki", "wiki", "acme", "PostgresDatabase")
	at := bindings["sql"].(map[string]interface{})["path"].(string)
	if !strings.HasPrefix(at, "mounted/data/acme/sa/vault/binding-sql/") || entry["binding"].(map[string]interface{})["path"] != at ||
		entry["consumer"].(map[string]interface{})["serviceAccount"] != "vault" {
		t.Errorf("consumer at %s, Context %v", at, entry)
	}
	r.ServiceAccount = ""
	if _, there := ContextEntry(r, "bp-wiki", "wiki", "acme", "PostgresDatabase")["consumer"].(map[string]interface{})["serviceAccount"]; there {
		t.Error("a shared binding names a service account")
	}
}

// TestPlanUpdateReadsOnlyForABinding — an Application without a binding reads nothing; one with a binding whose
// cluster or Blueprint cannot be read is refused, never updated as if nothing had to move.
func TestPlanUpdateReadsOnlyForABinding(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "apps.openova.io", Version: "v1", Resource: "applications"}
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "ApplicationList"})
	client.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("down") })
	bare := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}
	if m, err := PlanUpdate(context.Background(), client, gvr, bare, nil); err != nil || len(m.Live()) != 0 {
		t.Errorf("without a binding: %+v %v", m, err)
	}
	wiki := moveWiki(sharedE3)
	for name, target := range map[string]map[string]interface{}{
		"cluster":   {"spec": map[string]interface{}{}},
		"Blueprint": {"spec": map[string]interface{}{"requires": "postgres"}},
	} {
		var r *Refusal
		if _, err := PlanUpdate(context.Background(), client, gvr, &wiki, target); !errors.As(err, &r) || r.Code != "bindings-unreadable" {
			t.Errorf("%s unreadable: %v", name, err)
		}
	}
}

// TestKeep — an edit of the parameters neither drops nor changes a binding, and adds none.
func TestKeep(t *testing.T) {
	wiki := moveWiki(sharedE3)
	held, _, _ := unstructured.NestedMap(wiki.Object, "spec", "parameters", "bindings")
	edit := map[string]interface{}{"title": "x", "bindings": map[string]interface{}{"sql": "older"}}
	if got := Keep(&wiki, edit); got["title"] != "x" || !reflect.DeepEqual(got["bindings"], held) {
		t.Errorf("kept %v", got)
	}
	if got := Keep(&wiki, nil); !reflect.DeepEqual(got["bindings"], held) {
		t.Errorf("an empty edit dropped the bindings: %v", got)
	}
	if got := Keep(&unstructured.Unstructured{Object: map[string]interface{}{}}, edit); !reflect.DeepEqual(got, edit) {
		t.Errorf("changed without a binding: %v", got)
	}
}
