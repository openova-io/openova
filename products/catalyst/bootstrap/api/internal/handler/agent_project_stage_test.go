package handler

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agentproject"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// stageBlueprint is a Blueprint that says an agent may remove its Applications.
const stageBlueprint = "bp-project-stage"

// stageImage is the image of a staging: registry, path and digest.
func stageImage(digit string) string {
	return "registry.example.test/acme/web@sha256:" + strings.Repeat(digit, 64)
}

// stageBody is the install of a staging, with extra members before the closing
// brace.
func stageBody(name, extra string) string {
	return `{"blueprintRef":{"name":"` + stageBlueprint + `","version":"1.2.3"},"name":"` + name + `","environmentRef":"acme-prod",` +
		`"placement":{"mode":"singleton","regions":["hz-fsn-rtz-prod"]},"parameters":{"image":"` + stageImage("a") + `","port":8080}` + extra + `}`
}

// install creates an Application by claims and fails the test when it is not made.
func (p *projectRig) install(claims *auth.Claims, body string) {
	p.t.Helper()
	if code, out := p.call(claims, http.MethodPost, orgApps, body); code != http.StatusCreated {
		p.t.Fatalf("install: %d %v", code, out)
	}
}

// stands reports whether Application name of acme is in the cluster and in Git.
func (p *projectRig) stands(name string) (live, file bool) {
	p.t.Helper()
	_, err := p.sim.cluster().Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		p.t.Fatal(err)
	}
	_, _, gitErr := p.sim.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath(name))
	return err == nil, gitErr == nil
}

// TestAgentStagesAndRemoves: an agent stages a change of its project as an
// Application of its own, moves it to another image, and removes it: its file
// and its object are gone, nothing else is touched, and the audit trail names
// the person for each of the three.
func TestAgentStagesAndRemoves(t *testing.T) {
	rig := newProjectRig(t)
	shop := agentOf("acme", "shop")
	rig.install(shop, stageBody("web-stage", ""))
	if code, out := rig.call(shop, http.MethodPut, orgApps+"/web-stage", `{"parameters":{"image":"`+stageImage("b")+`","port":8081}}`); code != http.StatusOK {
		t.Fatalf("move it to another image: %d %v", code, out)
	}
	file := rig.sim.fileOf(t, "acme", "web-stage")
	if agentproject.Of(file) != "shop" || file.GetAnnotations()[agentproject.StagedBy] != "agent:acme/agenity/shop" {
		t.Fatalf("project %q, annotations %v; want the marks of the create", agentproject.Of(file), file.GetAnnotations())
	}
	before := len(rig.sim.Commits())
	if code, out := rig.call(shop, http.MethodDelete, orgApps+"/web-stage", ""); code != http.StatusOK || out["deleted"] != true {
		t.Fatalf("remove: %d %v", code, out)
	}
	if live, file := rig.stands("web-stage"); live || file {
		t.Errorf("after the removal: live %v, in Git %v", live, file)
	}
	if live, file := rig.stands("wp-prod"); !live || !file {
		t.Errorf("the sibling product: live %v, in Git %v", live, file)
	}
	commits := rig.sim.Commits()[before:]
	for _, c := range commits {
		for _, path := range c.Paths {
			if strings.HasPrefix(path, "intent/applications/") && path != intent.ApplicationPath("web-stage") {
				t.Errorf("the removal wrote %s", path)
			}
		}
	}
	events := rig.bus.List("", nil, 0) // the newest first
	if len(events) != 6 {
		t.Fatalf("%d audit events, want an intent and a result for each of three changes", len(events))
	}
	for i, want := range []string{"remove", "remove", "update", "update", "create", "create"} {
		for _, part := range []string{want + " organization=acme", `application="web-stage"`, "project=shop", "agent=agenity", "acting_person=ana@acme.example"} {
			if !strings.Contains(events[i].Detail, part) {
				t.Errorf("event %d %q lacks %q", i, events[i].Detail, part)
			}
		}
	}
	if events[0].Result != "ok" {
		t.Errorf("the removal is recorded as %q", events[0].Result)
	}
	if code, _ := rig.call(shop, http.MethodDelete, orgApps+"/web-stage", ""); code != http.StatusNotFound {
		t.Errorf("the same removal again: %d, want 404", code)
	}
	rig.install(shop, stageBody("web-stage", "")) // its name is free again
}

// TestAgentRemovesNothingElse: whatever name, path, query or header the agent
// gives, no Application but one it staged for its project goes: the live
// objects, their files and the history of the repository stay as they were.
func TestAgentRemovesNothingElse(t *testing.T) {
	rig := newProjectRig(t)
	shop, wiki := agentOf("acme", "shop"), agentOf("acme", "wiki")
	rig.install(shop, stageBody("mine", ""))
	rig.install(shop, installBody("web", "")) // its own, and no staging
	rig.install(wiki, stageBody("wiki-stage", ""))
	free := agentOf("acme", "shop")
	free.Project = auth.ProjectLimit{}
	rig.install(free, stageBody("by-hand", "")) // without a limit there is no mark
	names := []string{"wp-prod", "web", "wiki-stage", "by-hand", "mine"}
	state := func() []any {
		var out []any
		for _, name := range names {
			live, err := rig.sim.cluster().Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, live.Object, rig.sim.fileOf(t, "acme", name).Object)
		}
		return append(out, len(rig.sim.Commits()))
	}
	before := state()
	another := agentOf("acme", "shop")
	another.Sub, another.Agent = "agent:acme/helper", "helper"
	for _, c := range []struct {
		name, path string
		claims     *auth.Claims
		status     int
		code       string
	}{
		{"one a person installed", "/wp-prod", shop, 403, "outside-project"},
		{"its project's, of another Blueprint", "/web", shop, 403, "not-staged"},
		{"another project's staging", "/wiki-stage", shop, 403, "outside-project"},
		{"another project's staging in a query", "/wiki-stage?namespace=acme&force=true&project=wiki", shop, 403, "outside-project"},
		{"a staging without a mark", "/by-hand", shop, 403, "outside-project"},
		{"another agent of the same project", "/mine", another, 403, "not-staged"},
		{"an agent without a limit", "/mine", free, 403, "agent-token-forbidden"},
		{"one that does not exist", "/nothing", shop, 404, "application-not-found"},
		{"a path into another file", "/..%2Fapplications%2Fwp-prod", shop, 0, ""},
		{"a name with a blank", "/mine%20", shop, 0, ""},
		{"a name in capitals", "/MINE", shop, 0, ""},
		{"a path below it", "/mine/files", shop, 0, ""},
	} {
		code, out := rig.call(c.claims, http.MethodDelete, orgApps+c.path, "")
		if c.status == 0 && code < http.StatusBadRequest || c.status != 0 && (code != c.status || out["error"] != c.code) {
			t.Errorf("%s: %d %v, want %d %s", c.name, code, out, c.status, c.code)
		}
	}
	// The same names in another Organization, by its host and by its own.
	globex := agentOf("globex", "shop")
	if code, _ := rig.call(globex, http.MethodDelete, orgApps+"/mine", ""); code != http.StatusForbidden {
		t.Errorf("another Organization's agent by the host of acme: %d, want 403", code)
	}
	rig.host = "console.globex.example.test"
	if code, _ := rig.call(globex, http.MethodDelete, orgApps+"/mine?namespace=acme", ""); code != http.StatusNotFound {
		t.Errorf("another Organization's agent by its own host: %d, want 404", code)
	}
	if after := state(); !reflect.DeepEqual(before, after) {
		t.Errorf("a refused removal changed something:\nbefore %v\nafter  %v", before, after)
	}
}

// TestAgentCannotForgeAStaging: no body says that an agent staged an
// Application, on a create or a change.
func TestAgentCannotForgeAStaging(t *testing.T) {
	rig := newProjectRig(t)
	shop := agentOf("acme", "shop")
	rig.install(shop, installBody("web", ""))
	mark := `"annotations":{"` + agentproject.StagedBy + `":"agent:acme/agenity/shop"}`
	for _, extra := range []string{`,` + mark, `,"metadata":{` + mark + `}`} {
		if code, out := rig.call(shop, http.MethodPost, orgApps, installBody("web2", extra)); code != http.StatusBadRequest || out["error"] != "invalid-body" {
			t.Errorf("create with %s: %d %v, want 400 invalid-body", extra, code, out)
		}
	}
	for _, body := range []string{`{"version":"1.2.3",` + mark + `}`, `{"version":"1.2.3","metadata":{` + mark + `}}`, `{"version":"1.2.3","blueprintRef":{"name":"` + stageBlueprint + `"}}`} {
		if code, out := rig.call(shop, http.MethodPut, orgApps+"/web", body); code != http.StatusBadRequest || out["error"] != "invalid-body" {
			t.Errorf("update with %s: %d %v, want 400 invalid-body", body, code, out)
		}
	}
	if code, out := rig.call(shop, http.MethodDelete, orgApps+"/web", ""); code != http.StatusForbidden || out["error"] != "not-staged" {
		t.Errorf("remove: %d %v, want 403 not-staged", code, out)
	}
}

// TestARemovalLandsOnTheFileThatWasChecked: a push from elsewhere changes the
// file between the agent's checks and the commit, puts another Application
// under the name, or takes the file away: the removal is a conflict and what
// the push left stands.
func TestARemovalLandsOnTheFileThatWasChecked(t *testing.T) {
	for name, change := range map[string]func(string) string{
		"handed to another project": func(file string) string {
			return strings.Replace(file, agentproject.Label+": shop", agentproject.Label+": wiki", 1)
		},
		"another Application": func(file string) string {
			return strings.Replace(file, "name: "+stageBlueprint, "name: bp-postgres", 1)
		},
	} {
		rig := newProjectRig(t)
		shop := agentOf("acme", "shop")
		rig.install(shop, stageBody("web-stage", ""))
		repo, path := intent.TenantRepo("acme"), intent.ApplicationPath("web-stage")
		content, _, err := rig.sim.Read(context.Background(), gitwrite.OrgIntent("acme"), repo, path)
		if err != nil {
			t.Fatal(err)
		}
		moved := change(string(content))
		if moved == string(content) {
			t.Fatalf("%s: the file did not change:\n%s", name, content)
		}
		rig.between = func() { rig.sim.Put(repo, path, []byte(moved)) }
		if code, out := rig.call(shop, http.MethodDelete, orgApps+"/web-stage", ""); code != http.StatusConflict || out["error"] != "conflict" {
			t.Errorf("%s: %d %v, want 409 conflict", name, code, out)
		}
		now, _, err := rig.sim.Read(context.Background(), gitwrite.OrgIntent("acme"), repo, path)
		if live, _ := rig.stands("web-stage"); err != nil || string(now) != moved || !live {
			t.Errorf("%s: the file or the object went: live %v, %v\n%s", name, live, err, now)
		}
		if events := rig.bus.List("", nil, 0); events[0].Result != "error" {
			t.Errorf("%s: the refused removal is recorded as %q", name, events[0].Result)
		}
	}
}

// TestTwoCallsMeetAtOneStaging: while an agent's removal stands between its
// checks and its commit, a second call for the same staging waits, finds it gone
// and leaves nothing behind; the removal is one commit.
func TestTwoCallsMeetAtOneStaging(t *testing.T) {
	shop := agentOf("acme", "shop")
	change := `{"parameters":{"image":"` + stageImage("b") + `","port":8080}}`
	for name, second := range map[string]struct{ method, body string }{
		"the same removal":           {http.MethodDelete, ""},
		"a change of the same agent": {http.MethodPut, change},
	} {
		rig := newProjectRig(t)
		rig.install(shop, stageBody("web-stage", ""))
		before := len(rig.sim.Commits())
		ended := make(chan int, 1)
		var fired atomic.Bool
		rig.between = func() {
			if !fired.CompareAndSwap(false, true) {
				return
			}
			go func() {
				code, _ := rig.call(shop, second.method, orgApps+"/web-stage", second.body)
				ended <- code
			}()
			time.Sleep(200 * time.Millisecond)
			if n := len(rig.sim.Commits()) - before; n != 0 || len(ended) != 0 {
				t.Errorf("%s: it did not wait: %d commits, %d answers", name, n, len(ended))
			}
		}
		if code, out := rig.call(shop, http.MethodDelete, orgApps+"/web-stage", ""); code != http.StatusOK {
			t.Errorf("%s: the removal: %d %v", name, code, out)
		}
		if code := <-ended; code != http.StatusNotFound && code != http.StatusForbidden && code != http.StatusAccepted {
			t.Errorf("%s: the second call is answered %d", name, code)
		}
		if live, file := rig.stands("web-stage"); live || file {
			t.Errorf("%s: live %v, in Git %v", name, live, file)
		}
		if n := len(rig.sim.Commits()) - before; n != 1 {
			t.Errorf("%s: %d commits, want the removal alone", name, n)
		}
	}
}

// TestAPersonRemovesAsBefore: a person uninstalls any Application of the
// Organization, a staging too, and the gate records nothing of it.
func TestAPersonRemovesAsBefore(t *testing.T) {
	rig := newProjectRig(t)
	rig.install(agentOf("acme", "shop"), stageBody("web-stage", ""))
	events := len(rig.bus.List("", nil, 0))
	person := &auth.Claims{Tier: orgScopedTier, Org: "acme", Sub: "ana"}
	for _, name := range []string{"web-stage", "wp-prod"} {
		if code, out := rig.call(person, http.MethodDelete, orgApps+"/"+name, ""); code != http.StatusOK {
			t.Errorf("%s: %d %v", name, code, out)
		}
		if live, file := rig.stands(name); live || file {
			t.Errorf("%s: live %v, in Git %v", name, live, file)
		}
	}
	if n := len(rig.bus.List("", nil, 0)); n != events {
		t.Errorf("%d audit events of the gate for a person", n-events)
	}
}
