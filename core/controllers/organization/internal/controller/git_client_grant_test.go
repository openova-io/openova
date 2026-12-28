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

// TestGitClient_Disconnect: a product knows only the client of its own region.
// Whichever region's client it names, the grant of exactly that person ends in
// every region, with everything that was given to it; the order is carried out
// once, and the person can connect again with new clients.
func TestGitClient_Disconnect(t *testing.T) {
	for _, from := range []string{"a", "b"} {
		t.Run("from region "+from, func(t *testing.T) {
			w := twoPeople(t)
			inA, inB := w.gitA.clientOf(boardApp), w.gitB.clientOf(boardApp)
			bobInA, bobInB := w.gitA.clientOf(bobsApp), w.gitB.clientOf(bobsApp)
			endA := []string{"delete " + adasPlace, "a DELETE"}
			endB := []string{"delete b" + adasPlace, "b DELETE"}
			// The named one ends last: until then its id is the order.
			c, id, want := w.own, inA, append(endB, endA...)
			if from == "b" {
				c, id, want = w.b, inB, append(endA, endB...)
			}
			w.disconnect(c, ada, "an-older-one "+id)
			w.mustPass()
			want = append(want, "delete "+adasPlace, "a POST", "put "+adasPlace, "delete b"+adasPlace, "b POST", "put b"+adasPlace)
			if !reflect.DeepEqual(*w.steps, want) {
				t.Errorf("order\n got %v\nwant %v", *w.steps, want)
			}
			w.want(map[string]string{boardApp: boardURI, bobsApp: boardURI})
			if w.gitA.clientOf(boardApp) == inA || w.gitB.clientOf(boardApp) == inB {
				t.Error("an application with the grant is still there")
			}
			if w.gitA.clientOf(bobsApp) != bobInA || w.gitB.clientOf(bobsApp) != bobInB {
				t.Error("another person's grant ended too")
			}
			if want := map[string]string{adasPlace: "", "b" + adasPlace: "", bobsPlace: "a grant", "b" + bobsPlace: "a grant"}; !reflect.DeepEqual(w.store.grants, want) {
				t.Errorf("grants: %v", w.store.grants)
			}
			w.idle()
		})
	}
}

// adasRequest keeps ada's request to disconnect for the region that is left.
const adasRequest = "Disconnected: acme/board/" + ada

// TestGitClient_DisconnectReachesARegionLater: a region that does not carry out
// the ending holds the others back in nothing. The request outlives the client
// that it named, the region carries it out as soon as it answers, and what the
// person allowed after the request stays.
func TestGitClient_DisconnectReachesARegionLater(t *testing.T) {
	for name, set := range map[string]func(w *gitClientWorld, fails bool){
		"its Git server is away": func(w *gitClientWorld, fails bool) { w.gitB.down = fails },
		"its Git server refuses": func(w *gitClientWorld, fails bool) {
			w.gitB.refuses = map[bool]string{true: "DELETE"}[fails]
		},
		"its store is sealed": func(w *gitClientWorld, fails bool) { w.store.sealed = map[string]bool{"b": fails} },
	} {
		t.Run(name, func(t *testing.T) {
			w := twoPeople(t)
			inA, inB := w.gitA.clientOf(boardApp), w.gitB.clientOf(boardApp)
			w.disconnect(w.own, ada, inA)
			set(w, true)
			for range 2 {
				if _, err := w.pass(); err == nil {
					t.Fatal("an ending that failed is no error")
				}
			}
			now := w.gitA.clientOf(boardApp)
			if now == inA || now == "" || w.store.grants[adasPlace] != "" {
				t.Errorf("region a waits for region b: client %q, grant %q", now, w.store.grants[adasPlace])
			}
			if w.gitA.clientOf(adasRequest) == "" || len(w.gitA.apps) != 3 {
				t.Errorf("the request is not kept once: %+v", w.gitA.apps)
			}
			if w.gitB.clientOf(boardApp) != inB || len(w.gitB.apps) != 2 {
				t.Errorf("something new beside the old grant: %+v", w.gitB.apps)
			}
			w.store.grants[adasPlace] = "a new grant" // she connected again

			set(w, false)
			w.mustPass()
			w.mustPass()
			w.want(map[string]string{boardApp: boardURI, bobsApp: boardURI})
			if w.gitB.clientOf(boardApp) == inB || w.store.grants["b"+adasPlace] != "" {
				t.Error("the grant in region b did not end")
			}
			if w.gitA.clientOf(boardApp) != now || w.store.grants[adasPlace] != "a new grant" {
				t.Error("what she allowed after the request ended too")
			}
			if w.store.grants[bobsPlace] != "a grant" || w.store.grants["b"+bobsPlace] != "a grant" {
				t.Error("bob's grant is gone")
			}
			w.idle()
		})
	}
}

// TestGitClient_ARequestThatCannotBeKeptIsNotLost: region b is away and region a
// takes no application that would keep the request: the named client stays, so
// that its id is the request, until one of the two answers.
func TestGitClient_ARequestThatCannotBeKeptIsNotLost(t *testing.T) {
	w := twoPeople(t)
	inA, inB := w.gitA.clientOf(boardApp), w.gitB.clientOf(boardApp)
	w.disconnect(w.own, ada, inA)
	w.gitB.down, w.gitA.refuses = true, "POST"
	if _, err := w.pass(); err == nil || !strings.Contains(err.Error(), "could not be kept") {
		t.Fatalf("error: %v", err)
	}
	if w.gitA.clientOf(boardApp) != inA {
		t.Error("the only record of the request is gone")
	}
	w.gitB.down, w.gitA.refuses = false, ""
	w.mustPass()
	w.want(map[string]string{boardApp: boardURI, bobsApp: boardURI})
	if w.gitA.clientOf(boardApp) == inA || w.gitB.clientOf(boardApp) == inB {
		t.Error("the grant did not end in both regions")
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
	// The next pass carries the request out again, in every region.
	if w.gitB.clientOf(boardApp) != "" {
		t.Error("a new client in region b that the next pass would end")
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
	if err := r.closeGitOrganization(context.Background(), org.Name); err != nil {
		t.Fatal(err)
	}
	if !said() {
		t.Error("the organization at the Git server is closed and nothing was said")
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
