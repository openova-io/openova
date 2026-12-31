package controller

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

var acmeRequest = ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme"}}

// twoRegionOrganization is an Organization with people, a work repository with
// a file, and a follower region that still holds a person and the copy.
func twoRegionOrganization(t *testing.T) (*Reconciler, *giteaServer, *giteaServer) {
	t.Helper()
	org := sampleOrg()
	org.Spec.Owners = []orgapi.OrganizationOwner{owner("old@x.test", "owner"), owner("dev@x.test", "developer")}
	r, gs, _ := makeReconciler(t, org)
	passes(t, r, 3)
	if n := len(gs.people.where("acme")); n != 3 {
		t.Fatalf("members before the deletion = %v", gs.people.where("acme"))
	}
	gs.files["acme/work/first.txt"] = fileEntry{sha: "s", content: []byte("of the first customer")}

	follower := newGiteaServer(t)
	follower.orgs["acme"] = gitea.Org{Username: "acme"}
	follower.repos["acme/work"] = gitea.Repo{Name: "work", FullName: "acme/work"}
	follower.files["acme/work/first.txt"] = fileEntry{sha: "s", content: []byte("of the first customer")}
	follower.people.person(1, subjectOf("old@x.test"), "old", "old@x.test")
	follower.people.org("acme")
	team := follower.people.team("acme", "Owners")
	team.members = append(team.members, "old")
	r.GiteaClient.Followers = []gitea.Follower{{Region: "b", BaseURL: follower.server.URL, Username: "gitea_admin", Password: "stub"}}
	return r, gs, follower
}

func passes(t *testing.T, r *Reconciler, n int) {
	t.Helper()
	for range n {
		if _, err := r.Reconcile(context.Background(), acmeRequest); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
}

// held runs passes until n have ended in the fault that brings the next one
// from the work queue.
func held(t *testing.T, r *Reconciler, n int) {
	t.Helper()
	for tries := 0; n > 0; tries++ {
		if _, err := r.Reconcile(context.Background(), acmeRequest); err != nil {
			n--
		}
		if tries > 20 {
			t.Fatal("the passes report no fault, nothing starts the next one")
		}
	}
}

func liveAcme(t *testing.T, r *Reconciler) *orgapi.Organization {
	t.Helper()
	var org orgapi.Organization
	err := r.Get(context.Background(), acmeRequest.NamespacedName, &org)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &org
}

func deleteAcme(t *testing.T, r *Reconciler) {
	t.Helper()
	if err := r.Delete(context.Background(), liveAcme(t, r)); err != nil {
		t.Fatal(err)
	}
}

func wantClosed(t *testing.T, where string, gs *giteaServer) {
	t.Helper()
	wantWhere(t, gs, "acme", map[string]string{})
	if _, there := gs.repos["acme/work"]; there {
		t.Errorf("%s: the work repository is still there", where)
	}
	for path := range gs.files {
		if strings.HasPrefix(path, "acme/work/") {
			t.Errorf("%s: %s is still there", where, path)
		}
	}
}

func TestGitMembers_ADeletedOrganizationKeepsNobodyInAnyRegion(t *testing.T) {
	r, gs, follower := twoRegionOrganization(t)
	deleteAcme(t, r)
	passes(t, r, 4)
	if org := liveAcme(t, r); org != nil {
		t.Fatalf("the Organization is still there with %v", org.Finalizers)
	}
	wantClosed(t, "writer", gs)
	wantClosed(t, "region b", follower)
}

// A follower that does not answer holds the name: the finalizer stays, the
// condition names the region, the other region is closed all the same, and the
// wait writes the object once.
func TestGitMembers_ADeletionWaitsForTheRegionThatDoesNotAnswer(t *testing.T) {
	for name, fault := range map[string]string{
		"members": "GET /orgs/acme/teams", "repository": "DELETE /repos/acme/work",
	} {
		t.Run(name, func(t *testing.T) {
			r, gs, follower := twoRegionOrganization(t)
			follower.people.fail[fault] = true
			deleteAcme(t, r)
			held(t, r, 4)
			org := liveAcme(t, r)
			if org == nil {
				t.Fatal("the name is free while region b is still open")
			}
			if len(org.Finalizers) != 1 || org.Finalizers[0] != GitMembersFinalizer {
				t.Errorf("finalizers = %v, want the one of this step alone: it holds no other teardown", org.Finalizers)
			}
			wantClosed(t, "writer", gs)
			var said string
			for _, c := range org.Status.Conditions {
				if c.Type == TeardownConditionType && c.Reason == GitAccessNotClosedReason {
					said = c.Message
				}
			}
			if !strings.Contains(said, "region b") {
				t.Errorf("the condition does not name the region: %+v", org.Status.Conditions)
			}
			held(t, r, 3)
			if now := liveAcme(t, r).ResourceVersion; now != org.ResourceVersion {
				t.Errorf("the wait rewrote the object: %s, then %s", org.ResourceVersion, now)
			}

			delete(follower.people.fail, fault)
			passes(t, r, 3)
			if org := liveAcme(t, r); org != nil {
				t.Fatalf("the Organization is still there with %v", org.Finalizers)
			}
			wantClosed(t, "region b", follower)
		})
	}
}

func TestGitMembers_TheNextOrganizationOfTheNameGetsAnEmptyWorkRepository(t *testing.T) {
	r, gs, follower := twoRegionOrganization(t)
	deleteAcme(t, r)
	passes(t, r, 4)

	next := sampleOrg()
	next.Spec.Owners = []orgapi.OrganizationOwner{owner("new@y.test", "owner")}
	if err := r.Create(context.Background(), next); err != nil {
		t.Fatalf("the name is not free: %v", err)
	}
	r.GiteaClient.Followers = nil // the copying itself is tested in pkg/gitea
	passes(t, r, 3)
	wantWhere(t, gs, "acme", map[string]string{nameOf("new@y.test"): "administrators"})
	if _, there := gs.repos["acme/work"]; !there {
		t.Error("the next Organization has no work repository")
	}
	for where, server := range map[string]*giteaServer{"writer": gs, "region b": follower} {
		if got, there := server.files["acme/work/first.txt"]; there {
			t.Errorf("%s: the next customer reads %q", where, got.content)
		}
	}
}

// The finalizer stands before the first member and the work repository.
func TestGitMembers_NothingIsMadeBeforeTheFinalizerStands(t *testing.T) {
	r, gs, _ := makeReconciler(t, sampleOrg())
	gs.people.fail["GET /orgs/acme/teams"] = true
	_, _ = r.Reconcile(context.Background(), acmeRequest)
	if org := liveAcme(t, r); !containsFinalizer(org.Finalizers, GitMembersFinalizer) {
		t.Errorf("finalizers = %v", org.Finalizers)
	}
}

// Five people nobody can let in: a pass over an unchanged world writes nothing,
// or each pass would start the next one.
func TestGitMembers_ASecondPassOverTheSameBlockedPeopleWritesNothing(t *testing.T) {
	org := sampleOrg()
	org.Spec.Owners = nil
	people := []string{"a", "b", "c", "d", "e"}
	for _, n := range people {
		org.Spec.Owners = append(org.Spec.Owners, owner(n+"@x.test", "developer"))
	}
	r, gs, _ := makeReconciler(t, org)
	for _, n := range people {
		gs.people.person(1, "other-"+n, "other-"+n, n+"@x.test")
	}
	passes(t, r, 3)
	settled := liveAcme(t, r)
	last := settled.Status.Conditions[len(settled.Status.Conditions)-1]
	if last.Type != GitMembersReadyCondition || last.Reason != "GitMembersIncomplete" || strings.Count(last.Message, "@x.test") != len(people) {
		t.Fatalf("condition = %+v, want all five named", last)
	}
	writes, version := 0, settled.ResourceVersion
	for range 30 {
		passes(t, r, 1)
		if now := liveAcme(t, r).ResourceVersion; now != version {
			writes, version = writes+1, now
		}
	}
	if writes != 0 {
		t.Errorf("%d of 30 passes over an unchanged world wrote the object", writes)
	}
}
