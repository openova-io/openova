package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

// twoPeople is registered for ada and bob, and both have allowed the product.
func twoPeople(t *testing.T) *gitClientWorld {
	t.Helper()
	w := registered(t)
	w.gitA.people[bob] = testSource
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI, bobsApp: boardURI})
	for place := range w.store.grants {
		w.store.grants[place] = "a grant"
	}
	return w
}

func (g *gitServer) clientOf(name string) string {
	for _, a := range g.apps {
		if a.Name == name {
			return a.ClientID
		}
	}
	return ""
}

// disconnect is what the product does when the person presses "Disconnect".
func (w *gitClientWorld) disconnect(c client.Client, person, clientIDs string) {
	w.t.Helper()
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "acme", Name: "board"}, &cm); err != nil {
		w.t.Fatal(err)
	}
	cm.Annotations = map[string]string{GitClientEndGrant + person: clientIDs}
	if err := c.Update(context.Background(), &cm); err != nil {
		w.t.Fatal(err)
	}
}

func (w *gitClientWorld) brought(reason string) {
	w.t.Helper()
	var org orgapi.Organization
	if err := w.own.Get(context.Background(), client.ObjectKey{Name: "acme"}, &org); err != nil {
		w.t.Fatal(err)
	}
	org.Status.Conditions = []orgapi.Condition{{Type: GitMembersReadyCondition, Status: "True", Reason: reason}}
	if err := w.own.Update(context.Background(), &org); err != nil {
		w.t.Fatal(err)
	}
}

// TestGitClient_EachPersonHasTheirOwn: two people, two applications, two places;
// an account that no person of the sign-in holds has none.
func TestGitClient_EachPersonHasTheirOwn(t *testing.T) {
	w := twoPeople(t)
	if a, b := w.store.values[adasPlace], w.store.values[bobsPlace]; a == b || a == "" || b == "" {
		t.Errorf("values %q and %q", a, b)
	}
	w.gitA.people["robot"], w.gitA.people["of-another-sign-in"] = 0, testSource+1
	w.idle()
}

// TestGitClient_Disconnect: the grant of exactly that person at exactly that Git
// server ends, with everything that was given to it; the order is carried out
// once, and the person can connect again with a new client.
func TestGitClient_Disconnect(t *testing.T) {
	w := twoPeople(t)
	old, bobs, inB := w.gitA.clientOf(boardApp), w.gitA.clientOf(bobsApp), w.gitB.clientOf(boardApp)
	w.disconnect(w.own, ada, "an-older-one "+old)
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI, bobsApp: boardURI})
	if now := w.gitA.clientOf(boardApp); now == old {
		t.Error("the application with the grant is still there")
	}
	if w.gitA.clientOf(bobsApp) != bobs || w.gitB.clientOf(boardApp) != inB {
		t.Error("another grant ended too")
	}
	if want := []string{"delete " + adasPlace, "a DELETE", "delete " + adasPlace, "a POST", "put " + adasPlace}; !reflect.DeepEqual(*w.steps, want) {
		t.Errorf("order\n got %v\nwant %v", *w.steps, want)
	}
	if got := w.store.grants; got[adasPlace] != "" || got[bobsPlace] != "a grant" || got["b"+adasPlace] != "a grant" {
		t.Errorf("grants: %v", got)
	}
	w.idle()
}

// TestGitClient_DisconnectNamesOnlyTheOwnGrant: a client id of another person
// behind this person's name ends nothing.
func TestGitClient_DisconnectNamesOnlyTheOwnGrant(t *testing.T) {
	w := twoPeople(t)
	w.disconnect(w.own, ada, w.gitA.clientOf(bobsApp))
	w.idle()
}

// TestGitClient_AFailedEndingIsNotHidden: the Git server did not delete the
// application: nothing new stands beside it, and the next pass ends it.
func TestGitClient_AFailedEndingIsNotHidden(t *testing.T) {
	w := twoPeople(t)
	old := w.gitA.clientOf(boardApp)
	w.disconnect(w.own, ada, old)
	w.gitA.refuses = "DELETE"
	if _, err := w.pass(); err == nil {
		t.Fatal("an ending that failed is no error")
	}
	if len(w.gitA.apps) != 2 || w.gitA.clientOf(boardApp) != old {
		t.Errorf("applications: %+v", w.gitA.apps)
	}
	if _, there := w.store.grants[adasPlace]; there {
		t.Error("the grant is still in the store")
	}
	w.gitA.refuses = ""
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI, bobsApp: boardURI})
	if w.gitA.clientOf(boardApp) == old {
		t.Error("the grant did not end")
	}
}

// TestGitClient_WhoLeavesLosesTheGrant: in every region, also when the
// declaration has become wrong, and nobody else does.
func TestGitClient_WhoLeavesLosesTheGrant(t *testing.T) {
	for name, body := range map[string]string{"a correct declaration": goodGitClient, "a wrong declaration": "{"} {
		t.Run(name, func(t *testing.T) {
			w := twoPeople(t)
			w.declare([]client.Client{w.own, w.b}, body)
			delete(w.gitA.people, ada)
			w.mustPass()
			w.want(map[string]string{bobsApp: boardURI})
			if w.store.grants[bobsPlace] != "a grant" {
				t.Error("bob's grant is gone")
			}
		})
	}
}

// TestGitClient_TheLastOneLeaves: an empty list ends the grants only when the
// people were brought to the Git server; before that nobody is there yet.
func TestGitClient_TheLastOneLeaves(t *testing.T) {
	w := twoPeople(t)
	clear(w.gitA.people)
	w.idle()
	w.brought("GitMembersFailed")
	w.idle()
	w.brought(gitMembersSynced)
	w.mustPass()
	w.want(map[string]string{})
}

// TestGitClient_NoOrganizationAtTheGitServer: nobody is known there, nothing is
// made and nothing ends.
func TestGitClient_NoOrganizationAtTheGitServer(t *testing.T) {
	w := twoPeople(t)
	w.gitA.people = nil
	w.idle()
}

// TestGitClient_TheOrganizationIsGone: every grant of its people ends, also
// while the declaration is still there.
func TestGitClient_TheOrganizationIsGone(t *testing.T) {
	w := twoPeople(t)
	var org orgapi.Organization
	if err := w.own.Get(context.Background(), client.ObjectKey{Name: "acme"}, &org); err != nil {
		t.Fatal(err)
	}
	if err := w.own.Delete(context.Background(), &org); err != nil {
		t.Fatal(err)
	}
	w.mustPass()
	w.want(map[string]string{})
}

// TestGitClient_TheSharedApplicationEnds: the one application that all people of
// a declaration held together before.
func TestGitClient_TheSharedApplicationEnds(t *testing.T) {
	w := registered(t)
	shared := gitea.OAuthApplication{ID: 50, ClientID: "shared", Name: "Board (acme/board/board)", Confidential: true, RedirectURIs: []string{boardURI}}
	w.gitA.apps = append(w.gitA.apps, shared)
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI})
	w.idle()
}

// TestGitMembers_WhoComesOrLeavesStartsAPassOverTheClients: and a pass over the
// people that changes nobody starts none.
func TestGitMembers_WhoComesOrLeavesStartsAPassOverTheClients(t *testing.T) {
	r, _, kc, org := membersFixture(t, owner("o@x.test", "owner"), owner("gone@x.test", "developer"))
	r.gitMembersChanged = newOfferEvents()
	said := func() bool {
		select {
		case <-r.gitMembersChanged.ch:
			return true
		default:
			return false
		}
	}
	wantSynced(t, r, kc, org)
	if !said() {
		t.Error("two people came and nothing was said")
	}
	wantSynced(t, r, kc, org)
	if said() {
		t.Error("nobody came or left")
	}
	org.Spec.Owners = org.Spec.Owners[:1]
	wantSynced(t, r, kc, org)
	if !said() {
		t.Error("a person left and nothing was said")
	}
}

// TestGitClient_ALongNameIsRefused: with a person's id behind it the mark must
// still fit into what the Git server keeps of a name.
func TestGitClient_ALongNameIsRefused(t *testing.T) {
	long := strings.Repeat("a", 63)
	cm := gitClientCM(long, strings.NewReplacer(`"Board"`, `"`+strings.Repeat("B", 60)+`"`, `"serviceAccount":"board"`, `"serviceAccount":"`+long+`"`).Replace(goodGitClient))
	cm.Name = strings.Repeat("d", 27)
	if _, fault := parseGitClient(cm); fault != "" {
		t.Errorf("255 characters are refused: %s", fault)
	}
	cm.Name += "d"
	if _, fault := parseGitClient(cm); !strings.Contains(fault, "longer than the Git server keeps") {
		t.Errorf("256 characters: %q", fault)
	}
}
