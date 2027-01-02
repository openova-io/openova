package agentproject

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const byShop = "agent:acme/agenity/shop"

// stageBlueprint is the published Blueprint of stagings. Only tests name it: the
// gate knows it by RemovableField.
const stageBlueprint = "bp-project-stage"

// staging is an Application of stageBlueprint with the labels, staged by by,
// "" for one that a person installed.
func staging(name, by string, labels map[string]string) *unstructured.Unstructured {
	obj := app(name, stageBlueprint, labels, map[string]any{"image": "registry.example.test/acme/web@sha256:" + strings.Repeat("a", 64)})
	if by != "" {
		obj.SetAnnotations(map[string]string{StagedBy: by})
	}
	return obj
}

// toDev moves an Application to another Environment of its Organization.
func toDev(obj *unstructured.Unstructured) {
	_ = unstructured.SetNestedField(obj.Object, "acme-dev", "spec", "environmentRef")
}

// changed is a copy of obj after change.
func changed(obj *unstructured.Unstructured, change func(*unstructured.Unstructured)) *unstructured.Unstructured {
	obj = obj.DeepCopy()
	change(obj)
	return obj
}

const webPath = installPath + "/web?namespace=acme"

var stagePath = filepath.Join(repository, "platform", "project-stage", "blueprint.yaml")

// listedStage is the published Blueprint of stagings with a listed card, as it
// is once a release has published its chart; until then the card is unlisted
// and no agent installs it (TestAnAgentInstallsOnlyWhatSaysSo).
func listedStage(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	return changed(published(t, stagePath), func(o *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(o.Object, "listed", "spec", "visibility")
	})
}

// TestRemoveRefusals: a limited agent removes only what it staged for its own
// project, as the cluster and Git both say; none of the rest reaches the route.
func TestRemoveRefusals(t *testing.T) {
	mine := staging("web", byShop, shopMark)
	wiki := map[string]string{Label: "wiki"}
	noPerson, noSubject := agentFor("shop"), agentFor("shop")
	noPerson.ActingPerson, noSubject.Sub = nil, ""
	another := agentFor("shop")
	another.Sub, another.Agent = "agent:acme/helper", "helper"
	dev, nowhere := agentFor("shop"), agentFor("shop")
	dev.Environment, nowhere.Environment = "acme-dev", ""
	inDev := changed(mine, toDev)
	for _, c := range []struct {
		name       string
		claims     *auth.Claims // nil is the agent of project shop
		live, file *unstructured.Unstructured
		code       string
	}{
		{"no mark", nil, staging("web", byShop, nil), staging("web", byShop, nil), "outside-project"},
		{"another project's", nil, staging("web", "agent:acme/agenity/wiki", wiki), staging("web", "agent:acme/agenity/wiki", wiki), "outside-project"},
		{"another case of the mark", nil, staging("web", byShop, map[string]string{Label: "Shop"}), staging("web", byShop, map[string]string{Label: "Shop"}), "outside-project"},
		{"a mark in the cluster only", nil, mine, staging("web", byShop, nil), "outside-project"},
		{"a mark in Git only", nil, staging("web", byShop, nil), mine, "outside-project"},
		{"handed to another project in Git", nil, mine, staging("web", byShop, wiki), "outside-project"},
		{"no file in Git", nil, mine, nil, "outside-project"},
		{"the platform's own", nil, staging("web", byShop, map[string]string{Label: "shop", intent.BootstrapOwnedLabel: "true"}), staging("web", byShop, map[string]string{Label: "shop", intent.BootstrapOwnedLabel: "true"}), "outside-project"},
		{"a file of another name", nil, mine, changed(mine, func(o *unstructured.Unstructured) { o.SetName("orders") }), "outside-project"},
		{"a file of another Organization", nil, mine, changed(mine, func(o *unstructured.Unstructured) { o.SetNamespace("globex") }), "outside-project"},
		{"installed by a person", nil, staging("web", "", shopMark), staging("web", "", shopMark), "not-staged"},
		{"staged in the cluster only", nil, mine, staging("web", "", shopMark), "not-staged"},
		{"staged in Git only", nil, staging("web", "", shopMark), mine, "not-staged"},
		{"staged by another agent", another, mine, mine, "not-staged"},
		{"staged for another project, then handed over", nil, staging("web", "agent:acme/agenity/wiki", shopMark), staging("web", "agent:acme/agenity/wiki", shopMark), "not-staged"},
		{"staged in another Organization of the same project name", nil, staging("web", "agent:globex/agenity/shop", shopMark), staging("web", "agent:globex/agenity/shop", shopMark), "not-staged"},
		{"a database that carries the annotation", nil,
			changed(mine, func(o *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(o.Object, "bp-postgres", "spec", "blueprintRef", "name")
			}),
			changed(mine, func(o *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(o.Object, "bp-postgres", "spec", "blueprintRef", "name")
			}), "not-staged"},
		{"a database in Git only", nil, mine, changed(mine, func(o *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(o.Object, "bp-postgres", "spec", "blueprintRef", "name")
		}), "not-staged"},
		{"a Blueprint of that name without the prefix", nil,
			changed(mine, func(o *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(o.Object, strings.TrimPrefix(stageBlueprint, "bp-"), "spec", "blueprintRef", "name")
			}),
			changed(mine, func(o *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(o.Object, strings.TrimPrefix(stageBlueprint, "bp-"), "spec", "blueprintRef", "name")
			}), "not-staged"},
		{"in another Environment", nil, inDev, inDev, "outside-environment"},
		{"moved to another Environment in Git", nil, mine, inDev, "outside-environment"},
		{"still in another Environment in the cluster", nil, inDev, mine, "outside-environment"},
		{"an agent of another Environment", dev, mine, mine, "outside-environment"},
		{"an agent of no Environment", nowhere, mine, mine, "outside-environment"},
		{"no person", noPerson, mine, mine, "outside-project"},
		{"no subject", noSubject, staging("web", "/shop", shopMark), staging("web", "/shop", shopMark), "not-staged"},
		{"an empty limit", agentFor(""), staging("web", "agent:acme/agenity/", nil), staging("web", "agent:acme/agenity/", nil), "outside-project"},
		{"an empty limit and an empty mark", agentFor(""), staging("web", "agent:acme/agenity/", map[string]string{Label: ""}), staging("web", "agent:acme/agenity/", map[string]string{Label: ""}), "outside-project"},
	} {
		r := newRig(t)
		r.offer(listedStage(t))
		r.offer(published(t, platformFile("postgres")))
		r.put(t, c.live, c.file)
		if c.claims == nil {
			c.claims = agentFor("shop")
		}
		code, out := r.call(c.claims, http.MethodDelete, webPath, "")
		if code != http.StatusForbidden || out["error"] != c.code || out["detail"] == "" || r.calls != 0 || len(r.bus.List("", nil, 0)) != 0 {
			t.Errorf("%s: %d %v, the route ran %d times; want 403 %s and no run", c.name, code, out, r.calls, c.code)
		}
	}
}

// TestRemoveReachesTheRouteOnTheCheckedFile: the agent's own staging goes to
// the route with no body, no query but the namespace, and the file it checked;
// the audit trail names the person before and after.
func TestRemoveReachesTheRouteOnTheCheckedFile(t *testing.T) {
	r := newRig(t)
	mine := staging("web", byShop, shopMark)
	r.put(t, mine, mine)
	r.live["helmrelease/acme/web"] = release("web", "web", "web")
	r.offer(listedStage(t))
	_, blob, err := intent.ReadApplication(context.Background(), intent.Deps{Git: r.git, Cache: r.live, ClusterID: "c"}, "acme", "web")
	if err != nil {
		t.Fatal(err)
	}
	code, out := r.call(agentFor("shop"), http.MethodDelete, webPath+"&force=true&name=orders", `{"name":"orders"}`)
	if code != http.StatusOK || r.calls != 1 || r.body != "" || r.query != "namespace=acme" || r.header.Get("If-Match") != `"`+blob+`"` {
		t.Fatalf("%d %v, %d runs, body %q, query %q, If-Match %s; want one run on %s", code, out, r.calls, r.body, r.query, r.header.Get("If-Match"), blob)
	}
	events := r.bus.List("", nil, 0)
	if len(events) != 2 || events[0].Phase != audit.PhaseResult || events[1].Phase != audit.PhaseIntent {
		t.Fatalf("events %+v; want an intent, then a result", events)
	}
	for _, ev := range events {
		if want := `remove organization=acme application="web" project=shop agent=agenity acting_person=ana@acme.example`; !strings.Contains(ev.Detail, want) {
			t.Errorf("event %q lacks %q", ev.Detail, want)
		}
	}
	r.ask = map[string]string{"If-Match": `"0000000000000000000000000000000000000000"`}
	if code, _ := r.call(agentFor("shop"), http.MethodDelete, webPath, ""); code != http.StatusConflict || r.calls != 1 {
		t.Errorf("a stale If-Match: %d, %d runs; want 409 and no other", code, r.calls)
	}
}

// TestARemovalIsRecordedOrNotMade: without the audit stream nothing is removed.
func TestARemovalIsRecordedOrNotMade(t *testing.T) {
	r := newRig(t)
	r.bus = audit.NewBus(audit.BusConfig{Publisher: stream{errors.New("no stream")}})
	mine := staging("web", byShop, shopMark)
	r.put(t, mine, mine)
	r.live["helmrelease/acme/web"] = release("web", "web", "web")
	r.offer(listedStage(t))
	if code, out := r.call(agentFor("shop"), http.MethodDelete, webPath, ""); code != http.StatusServiceUnavailable || out["error"] != "audit-unavailable" || r.calls != 0 {
		t.Errorf("%d %v, %d runs; want 503 and none", code, out, r.calls)
	}
}

// TestRemoveOfWhatIsGoneOrGoes: an Application that does not run is not found;
// one whose removal runs already is answered so, and nothing is removed again,
// whoever has taken its name.
func TestRemoveOfWhatIsGoneOrGoes(t *testing.T) {
	r := newRig(t)
	if code, out := r.call(agentFor("shop"), http.MethodDelete, webPath, ""); code != http.StatusNotFound || out["error"] != "application-not-found" || r.calls != 0 {
		t.Errorf("one that does not run: %d %v, %d runs", code, out, r.calls)
	}
	going := func(obj *unstructured.Unstructured) *unstructured.Unstructured {
		return changed(obj, func(o *unstructured.Unstructured) { now := metav1.Now(); o.SetDeletionTimestamp(&now) })
	}
	for _, c := range []struct {
		name string
		live *unstructured.Unstructured
		want int
	}{
		{"its own", staging("web", byShop, shopMark), http.StatusAccepted},
		{"another project's", staging("web", "agent:acme/agenity/wiki", map[string]string{Label: "wiki"}), http.StatusForbidden},
		{"a person's", staging("web", "", shopMark), http.StatusForbidden},
		{"of another Environment", changed(staging("web", byShop, shopMark), toDev), http.StatusForbidden},
	} {
		r := newRig(t)
		r.offer(listedStage(t))
		r.put(t, going(c.live), nil)
		if code, out := r.call(agentFor("shop"), http.MethodDelete, webPath, ""); code != c.want || r.calls != 0 {
			t.Errorf("%s: %d %v, %d runs; want %d and none", c.name, code, out, r.calls, c.want)
		}
	}
}

// TestRemoveOfASiblingsObject: a release of the staging that holds an object
// under a sibling's name is not removed by an agent, for the object would go too.
func TestRemoveOfASiblingsObject(t *testing.T) {
	r := newRig(t)
	r.offer(listedStage(t))
	mine, wiki := staging("web", byShop, shopMark), app("crm", "bp-wordpress", map[string]string{Label: "wiki"}, nil)
	r.put(t, mine, mine)
	r.put(t, wiki, wiki)
	r.live["helmrelease/acme/web"] = release("web", "web", "web", "crm-db")
	r.live["helmrelease/acme/crm"] = release("crm", "crm", "crm", "crm-db")
	if code, out := r.call(agentFor("shop"), http.MethodDelete, webPath, ""); code != http.StatusForbidden || out["error"] != "name-refused" || r.calls != 0 {
		t.Errorf("%d %v, %d runs; want 403 name-refused and none", code, out, r.calls)
	}
}

// TestRemoveOfOtherSessions: a person and an agent without a limit pass
// unchanged; what they may do is decided before and behind the gate.
func TestRemoveOfOtherSessions(t *testing.T) {
	free := agentFor("")
	free.Project = auth.ProjectLimit{}
	for name, claims := range map[string]*auth.Claims{"a person": {Sub: "ana", Org: "acme"}, "an agent without a limit": free} {
		r := newRig(t)
		if code, _ := r.call(claims, http.MethodDelete, webPath+"&x=1", "text"); code != http.StatusOK || r.calls != 1 || r.body != "text" || r.query != "namespace=acme&x=1" || len(r.bus.List("", nil, 0)) != 0 {
			t.Errorf("%s: %d, %d runs, body %q, query %q", name, code, r.calls, r.body, r.query)
		}
	}
}

// recorder is a Git writer that keeps what reaches it.
type recorder struct {
	gitwrite.Writer
	got []gitwrite.Change
}

func (r *recorder) Commit(_ context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	r.got = append(r.got, c)
	return gitwrite.Result{Committed: true}, nil
}

// TestHoldFile: in a removal that the gate let through, a commit deletes the
// checked file only as it was then and no other one, and does not write it
// again; any other request commits as before.
func TestHoldFile(t *testing.T) {
	path, repo := intent.ApplicationPath("web"), intent.TenantRepo("acme")
	removal := context.WithValue(context.Background(), heldKey{}, held{org: "acme", path: path, blob: "b1"})
	conflict := &gitwrite.ConflictError{}
	for _, c := range []struct {
		name string
		ctx  context.Context
		repo gitwrite.Repo
		file gitwrite.FileChange
		// want is the If-Match that reaches Git, "refused" for none.
		want string
	}{
		{"its file", removal, repo, gitwrite.FileChange{Path: path, Op: gitwrite.OpDelete}, "b1"},
		{"its file by another blob", removal, repo, gitwrite.FileChange{Path: path, Op: gitwrite.OpDelete, IfMatch: "b2"}, "b1"},
		{"another file", removal, repo, gitwrite.FileChange{Path: intent.ApplicationPath("crm"), Op: gitwrite.OpDelete}, "refused"},
		{"another Organization's", removal, intent.TenantRepo("globex"), gitwrite.FileChange{Path: path, Op: gitwrite.OpDelete}, "refused"},
		{"its file written again", removal, repo, gitwrite.FileChange{Path: path, Content: []byte("x")}, "refused"},
		{"another file written", removal, repo, gitwrite.FileChange{Path: "intent/bindings/crm.yaml", Content: []byte("x")}, ""},
		{"any other request", context.Background(), repo, gitwrite.FileChange{Path: path, Op: gitwrite.OpDelete}, ""},
	} {
		git := &recorder{}
		d, err := HoldFile(func(context.Context, string) (intent.Deps, error) { return intent.Deps{Git: git}, nil })(c.ctx, "acme")
		if err != nil {
			t.Fatal(err)
		}
		files := []gitwrite.FileChange{c.file}
		_, err = d.Git.Commit(c.ctx, gitwrite.Change{Repo: c.repo, Files: files})
		if c.want == "refused" {
			if err == nil || len(git.got) != 0 || !errors.Is(err, intent.ErrInvalid) && !errors.As(err, &conflict) {
				t.Errorf("%s: %v, %d commits; want a refusal", c.name, err, len(git.got))
			}
			continue
		}
		if err != nil || len(git.got) != 1 || git.got[0].Files[0].IfMatch != c.want {
			t.Errorf("%s: %v, %+v; want If-Match %q", c.name, err, git.got, c.want)
		}
		if files[0].IfMatch != c.file.IfMatch {
			t.Errorf("%s: the caller's change was written to", c.name)
		}
	}
}

// TestAStagingTakesAnImageByItsDigest: the image is the one text an agent sets.
// It names a registry and a digest, so what runs is what was named, and it
// cannot carry anything else into the chart.
func TestAStagingTakesAnImageByItsDigest(t *testing.T) {
	bp := listedStage(t)
	image, _, _ := unstructured.NestedMap(bp.Object, "spec", "configSchema", "properties", "image")
	text, _ := image["pattern"].(string)
	pattern, err := regexp.Compile(text)
	if err != nil || text == "" || !strings.HasPrefix(text, "^") || !strings.HasSuffix(text, "$") {
		t.Fatalf("the pattern of the image is %q: %v", text, err)
	}
	digest := "@sha256:" + strings.Repeat("0a", 32)
	for ref, want := range map[string]bool{
		"registry.example.test/shop/web" + digest:           true,
		"registry.example.test:5000/shop/web:1.2" + digest:  true,
		"registry.example.test/proxy-ghcr/a/b_c/d" + digest: true,
		"registry.example.test/shop/web:1.2":                false,
		"registry.example.test/shop/web":                    false,
		"shop/web" + digest:                                 false,
		"web" + digest:                                      false,
		"registry.example.test/shop/web@sha256:0a":          false,
		"registry.example.test/Shop/web" + digest:           false,
		"registry.example.test/../web" + digest:             false,
		"registry.example.test/shop/web" + digest + "\nx":   false,
		"x\nregistry.example.test/shop/web" + digest:        false,
		"registry.example.test/shop/{{web}}" + digest:       false,
		"registry.example.test/shop/web " + digest:          false,
		"https://registry.example.test/shop/web" + digest:   false,
		"": false,
	} {
		if got := pattern.MatchString(ref); got != want {
			t.Errorf("%q: %v, want %v", ref, got, want)
		}
	}
	schema, _, _ := unstructured.NestedMap(bp.Object, "spec", "configSchema")
	var texts []string
	for _, at := range marked(schema, nil) {
		if kind, _, _ := unstructured.NestedString(schema, append(strings.Split(at, "."), "type")...); kind != "integer" {
			texts = append(texts, at)
		}
	}
	if len(texts) != 1 || texts[0] != "properties.image" {
		t.Errorf("an agent sets %v beside numbers, want the image alone", texts)
	}
}
