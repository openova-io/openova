// org_intake_owner_test.go — the internal routes that act on an Organization
// (delete, install, uninstall) act only for the id its label carries, and
// never on the platform's own Organization.

package handler

import (
	"context"
	"net/http"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const ownerLabel = "openova.io/tenant-id"

// relabel sets the labels of Organization slug (an empty value removes the
// label), in its file when inFile and on the live object when live.
func (f *intakeFixture) relabel(t *testing.T, slug string, inFile, live bool, labels map[string]string) {
	t.Helper()
	change := func(have map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range have {
			out[k] = v
		}
		for k, v := range labels {
			if v == "" {
				delete(out, k)
				continue
			}
			out[k] = v
		}
		return out
	}
	if inFile {
		file := f.org.orgFile(t, slug)
		if file == nil {
			t.Fatalf("Organization %s has no file", slug)
		}
		file.SetLabels(change(file.GetLabels()))
		b, err := intent.Serialize(file)
		if err != nil {
			t.Fatal(err)
		}
		f.org.Put(intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, slug), b)
	}
	if live {
		orgs := f.org.cluster().Resource(organizationGVR())
		obj, err := orgs.Get(context.Background(), slug, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		obj.SetLabels(change(obj.GetLabels()))
		if _, err := orgs.Update(context.Background(), obj, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

// actingCalls are the internal calls that act on an Organization: per call its
// request with the given id and the code it answers when the id is right.
// Organization zeta runs wordpress from its order; stalwart-mail is removed
// before the calls, so an install of it is a change.
var actingCalls = []struct {
	name string
	do   func(f *intakeFixture, t *testing.T, id string) (int, map[string]any)
	ok   int
}{
	{"delete", func(f *intakeFixture, t *testing.T, id string) (int, map[string]any) {
		return f.deleteOrg(t, "zeta", id, provisioningBearer)
	}, http.StatusOK},
	{"install", func(f *intakeFixture, t *testing.T, id string) (int, map[string]any) {
		return f.day2As(t, http.MethodPost, "zeta", id, "stalwart-mail", provisioningBearer, nil)
	}, http.StatusCreated},
	{"uninstall", func(f *intakeFixture, t *testing.T, id string) (int, map[string]any) {
		return f.day2As(t, http.MethodDelete, "zeta", id, "wordpress", provisioningBearer, nil)
	}, http.StatusAccepted},
}

// TestInternalOrgActions_OnlyForTheOrganizationsOwnID — per acting route: the
// id of the label is carried out; another id, an Organization without the
// label and the platform's own Organization (also with the matching id) answer
// 409, a call that names no id 503, and each of these commits nothing. A delete
// differs in two answers: without an id it is 422, and when the Organization of
// the name is another tenant's the caller's own is gone, 200 "absent".
func TestInternalOrgActions_OnlyForTheOrganizationsOwnID(t *testing.T) {
	const own = "tenant-zeta"
	platform := map[string]string{intent.PlatformScopeLabel: "platform"}
	cases := []struct {
		name         string
		id           string
		inFile, live bool
		labels       map[string]string
		code         int // 0: the code of the carried-out call
		reason       string
		deleteCode   int // the delete's own answer where it differs
		deleteReason string
	}{
		{name: "the Organization's own id", id: own},
		{name: "another id", id: "tenant-other", code: http.StatusConflict, reason: "not-the-organization",
			deleteCode: http.StatusOK, deleteReason: "absent"},
		{name: "the Organization's name as id", id: "zeta", code: http.StatusConflict, reason: "not-the-organization",
			deleteCode: http.StatusOK, deleteReason: "absent"},
		{name: "no id sent", code: http.StatusServiceUnavailable, reason: "organization-id-missing",
			deleteCode: http.StatusUnprocessableEntity, deleteReason: "tenant-required"},
		{name: "no label", id: own, inFile: true, live: true, labels: map[string]string{ownerLabel: ""},
			code: http.StatusConflict, reason: "organization-without-id"},
		{name: "no label in the file", id: own, inFile: true, labels: map[string]string{ownerLabel: ""},
			code: http.StatusConflict, reason: "organization-without-id"},
		{name: "another label on the live object", id: own, live: true, labels: map[string]string{ownerLabel: "tenant-other"},
			code: http.StatusConflict, reason: "not-the-organization"},
		{name: "platform scope with the matching id", id: own, inFile: true, live: true, labels: platform,
			code: http.StatusConflict, reason: "platform-organization"},
		{name: "platform scope on the live object only", id: own, live: true, labels: platform,
			code: http.StatusConflict, reason: "platform-organization"},
		{name: "platform scope and no id sent", inFile: true, live: true, labels: platform,
			code: http.StatusConflict, reason: "platform-organization",
			deleteCode: http.StatusUnprocessableEntity, deleteReason: "tenant-required"},
	}
	for _, call := range actingCalls {
		for _, c := range cases {
			t.Run(call.name+"/"+c.name, func(t *testing.T) {
				f := newIntakeFixture(t)
				f.controllerRan(t, "zeta")
				if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
					t.Fatalf("the order: %d %v", code, ans)
				}
				if code, ans := f.day2(t, http.MethodDelete, "zeta", "stalwart-mail", provisioningBearer, nil); code != http.StatusAccepted {
					t.Fatalf("stalwart-mail is not removed: %d %v", code, ans)
				}
				f.relabel(t, "zeta", c.inFile, c.live, c.labels)
				orgs, apps := f.orgCommits(), f.appCommits("zeta")
				code, ans := call.do(f, t, c.id)
				if c.code == 0 {
					if code != call.ok || f.orgCommits()+f.appCommits("zeta") == orgs+apps {
						t.Fatalf("%d %v, want %d and a commit", code, ans, call.ok)
					}
					return
				}
				wantCode, wantReason, reason := c.code, c.reason, ans["error"]
				if call.name == "delete" && c.deleteCode != 0 {
					wantCode, wantReason = c.deleteCode, c.deleteReason
				}
				if wantCode == http.StatusOK {
					reason = ans["status"]
				}
				if code != wantCode || reason != wantReason {
					t.Errorf("%d %v, want %d %s", code, ans, wantCode, wantReason)
				}
				if f.orgCommits() != orgs || f.appCommits("zeta") != apps {
					t.Errorf("%d commits of the Organization and %d of its Applications, want none", f.orgCommits()-orgs, f.appCommits("zeta")-apps)
				}
			})
		}
	}
}

// TestInternalOrgDelete_LiveWithoutFile — an Organization that is live and has
// no file is judged by its live object: for another id it is absent and nothing
// is committed, the right id orders its removal.
func TestInternalOrgDelete_LiveWithoutFile(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	orgs := f.org.cluster().Resource(organizationGVR())
	obj, err := orgs.Get(context.Background(), "zeta", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	obj.SetName("omega")
	obj.SetResourceVersion("")
	if _, err := orgs.Create(context.Background(), obj, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	n := f.orgCommits()
	if code, ans := f.deleteOrg(t, "omega", "tenant-other", provisioningBearer); code != http.StatusOK || ans["status"] != "absent" || f.orgCommits() != n {
		t.Fatalf("another id: %d %v, %d commits; want 200 absent and none", code, ans, f.orgCommits()-n)
	}
	if code, ans := f.deleteOrg(t, "omega", "tenant-zeta", provisioningBearer); code != http.StatusOK || ans["status"] != "removed" || f.orgCommits() == n {
		t.Fatalf("the right id: %d %v, %d commits; want 200 removed and a commit", code, ans, f.orgCommits()-n)
	}
}
