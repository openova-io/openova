package suite

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// orgAPI answers the routes journey J9 calls, as catalyst-api does after
// CTL-180: the Organization is done at once, and each write of an
// Application or of the deletes answers a change identifier of its own.
type orgAPI struct {
	mu        sync.Mutex
	calls     []string
	slug      string // the Organization the create named
	orgDelete string // the Catalyst-Change-Id of the delete of the Organization
	noEnv     bool   // the Organization has no Environment
	unjudged  bool   // the create takes a value the Blueprint does not name
}

func (f *orgAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/organizations":
		b, _ := io.ReadAll(r.Body)
		_, after, _ := strings.Cut(string(b), `"subdomain":"`)
		f.slug, _, _ = strings.Cut(after, `"`)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"org_tenant_id":"id-1","tenant_namespace":"` + f.slug + `","state":"pending"}`))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/organizations/id-1":
		_, _ = w.Write([]byte(`{"state":"done"}`))
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/environments"):
		if f.noEnv {
			_, _ = w.Write([]byte(`{"environments":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"environments":[{"name":"` + f.slug + `-prod"}]}`))
	case r.Method == http.MethodPost && r.URL.Path == "/catalyst/v1/apps/instances":
		if b, _ := io.ReadAll(r.Body); strings.Contains(string(b), `"acceptanceUnnamed"`) && !f.unjudged {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"invalid-parameters","message":"the Blueprint bp-wordpress has no parameter named \"acceptanceUnnamed\"; remove it or use a name the Blueprint's schema gives"}`))
			return
		}
		w.Header().Set("Catalyst-Change-Id", "APP")
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/sovereigns/"):
		w.Header().Set("Catalyst-Change-Id", "APPDEL")
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/organizations/id-1":
		if f.orgDelete != "" {
			w.Header().Set("Catalyst-Change-Id", f.orgDelete)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// orgKubectl plays kubectl for journey J9: the live Organization carries
// change live and its file in Git change file; after the deletes the
// objects, namespaces and the file are gone, except what left names.
type orgKubectl struct {
	mu         sync.Mutex
	calls      []string
	live, file string
	deleted    func() bool
	left       map[string]bool // "<region> namespace", "file", "organization" that stay after the deletes
	mayAll     bool            // the release account may create everything everywhere
}

func (k *orgKubectl) run(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	line := r.ID + ": " + strings.Join(args, " ")
	k.calls = append(k.calls, line)
	gone := k.deleted()
	switch {
	case args[0] == "auth":
		if ns := args[len(args)-1]; k.mayAll || strings.HasPrefix(ns, "ctl-org-") {
			return []byte("yes\n"), nil
		}
		return []byte("no\n"), errors.New("exit status 1")
	case strings.Contains(line, " -o jsonpath={.metadata.annotations.catalyst\\.openova\\.io/change-id}") && strings.HasPrefix(strings.Join(args, " "), "get organization "):
		return []byte(k.live), nil
	case strings.Contains(line, "exec deploy/catalyst-api") && strings.Contains(line, "-w '%{http_code}'"):
		if gone && !k.left["file"] {
			return []byte("404"), nil
		}
		return []byte("200"), nil
	case strings.Contains(line, "exec deploy/catalyst-api"):
		return []byte("kind: Organization\nmetadata:\n  annotations:\n    catalyst.openova.io/change-id: " + k.file + "\n"), nil
	case strings.Contains(line, "create --dry-run=client"):
		b, _ := io.ReadAll(stdin)
		_, id, _ := strings.Cut(string(b), "change-id: ")
		return []byte(strings.TrimSpace(id)), nil
	case strings.Contains(line, "--ignore-not-found"):
		what := args[len(args)-5] // the kind of "get <kind> <name> --ignore-not-found -o name"
		switch {
		case !gone, what == "organization" && k.left["organization"], what == "namespace" && k.left[r.ID+" namespace"]:
			return []byte(what + "/x"), nil
		}
		return nil, nil
	}
	return nil, nil
}

func runOrgFromGit(t *testing.T, f *orgAPI, k *orgKubectl, prior ...*Step) *runner {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	k.deleted = func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return strings.Contains(strings.Join(f.calls, "\n"), "DELETE /api/v1/organizations/id-1")
	}
	c := orgFromGitCheck{kubectl: k.run, waits: orgFromGitWaits{org: time.Second, gone: 300 * time.Millisecond, every: 10 * time.Millisecond}}
	return runCheck(t, "none", c, &CheckContext{API: api.New(srv.URL, "session-value"), Deploy: &DeploymentInfo{ID: "dep-1"}}, prior...)
}

func evidenceOf(r *runner, id string) Evidence {
	for _, s := range r.run.Steps {
		if s.ID == id {
			return s.Evidence
		}
	}
	return nil
}

func TestOrganizationFromGitPassesWhenEveryStepIsACommitAndNothingRemains(t *testing.T) {
	f, k := &orgAPI{orgDelete: "ORGDEL"}, &orgKubectl{live: "ORG", file: "ORG"}
	r := runOrgFromGit(t, f, k, j1Create())
	if got := stepStatuses(r, orgFromGitID); strings.Join(got, ",") != "CTL-G09.1 PASS,CTL-G09.2 PASS,CTL-G09.3 PASS,CTL-G09.4 PASS,CTL-G09.5 PASS" {
		t.Fatalf("steps %v, failures %v", got, failedSteps(r))
	}
	calls := joined(f.calls)
	for _, want := range []string{"POST /api/v1/organizations", "POST /catalyst/v1/apps/instances",
		"DELETE /api/v1/sovereigns/dep-1/applications/ctl-org-app-", "?namespace=ctl-org-", "DELETE /api/v1/organizations/id-1"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("API calls lack %q:\n%s", want, calls)
		}
	}
	if strings.Index(calls, "DELETE /api/v1/sovereigns/") > strings.Index(calls, "DELETE /api/v1/organizations/id-1") {
		t.Fatalf("the Organization was deleted before its Application:\n%s", calls)
	}
	kc := joined(k.calls)
	for _, want := range []string{"/api/v1/repos/openova/sovereign-regions/raw/clusters/$SOVEREIGN_FQDN/intent/organizations/" + f.slug + ".yaml",
		"region-a: get namespace " + f.slug, "region-b: get namespace " + f.slug, "region-a: get organization " + f.slug + " --ignore-not-found"} {
		if !strings.Contains(kc, want) {
			t.Fatalf("kubectl calls lack %q:\n%s", want, kc)
		}
	}
	if ev := evidenceOf(r, "CTL-G09.5"); ev["leftover"] != 0 {
		t.Fatalf("evidence of step 5: %v; want the leftover count 0", ev)
	}
}

// A create that takes a value the Blueprint does not name fails step 3, and the
// Application it made is deleted.
func TestOrganizationFromGitFailsWhenAnUnnamedValueIsTaken(t *testing.T) {
	f, k := &orgAPI{orgDelete: "ORGDEL", unjudged: true}, &orgKubectl{live: "ORG", file: "ORG"}
	r := runOrgFromGit(t, f, k, j1Create())
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "acceptanceUnnamed") {
		t.Fatalf("failures %v; want the one of step 3 naming the value", failed)
	}
	if !strings.Contains(joined(f.calls), "DELETE /api/v1/sovereigns/") {
		t.Fatalf("the check left its Application: %v", f.calls)
	}
}

func TestOrganizationFromGitFailsWhenTheReleaseAccountWritesOutside(t *testing.T) {
	f, k := &orgAPI{orgDelete: "ORGDEL"}, &orgKubectl{live: "ORG", file: "ORG", mayAll: true}
	r := runOrgFromGit(t, f, k, j1Create())
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "may create deployments.apps in catalyst-system: yes, want no") {
		t.Fatalf("failures %v; want the one of step 3 naming the namespace", failed)
	}
}

func TestOrganizationFromGitFailsWhenTheLiveOrganizationIsNotItsFile(t *testing.T) {
	f, k := &orgAPI{orgDelete: "ORGDEL"}, &orgKubectl{live: "OTHER", file: "ORG"}
	r := runOrgFromGit(t, f, k, j1Create())
	failed := failedSteps(r)
	if len(failed) != 1 || !strings.Contains(failed[0], `carries change "OTHER" and its file in Git change "ORG"`) {
		t.Fatalf("failures %v; want the one of step 2", failed)
	}
	if !strings.Contains(joined(f.calls), "DELETE /api/v1/organizations/id-1") {
		t.Fatalf("the check left its Organization: %v", f.calls)
	}
}

func TestOrganizationFromGitFailsWhenTheDeleteMakesNoCommit(t *testing.T) {
	f, k := &orgAPI{}, &orgKubectl{live: "ORG", file: "ORG"}
	r := runOrgFromGit(t, f, k, j1Create())
	failed := failedSteps(r)
	if len(failed) != 1 || !strings.Contains(failed[0], "the delete of the Organization answered no Catalyst-Change-Id") {
		t.Fatalf("failures %v; want the one of step 4", failed)
	}
}

// A namespace left in the second region, or the file left in Git, fails
// step 5 and names what is left.
func TestOrganizationFromGitFailsNamingWhatRemains(t *testing.T) {
	for what, want := range map[string]string{"region-b namespace": "Namespace ctl-org-", "file": "intent/organizations/ctl-org-"} {
		f, k := &orgAPI{orgDelete: "ORGDEL"}, &orgKubectl{live: "ORG", file: "ORG", left: map[string]bool{what: true}}
		r := runOrgFromGit(t, f, k, j1Create())
		failed := failedSteps(r)
		if len(failed) != 1 || !strings.Contains(failed[0], want) {
			t.Fatalf("%s left: failures %v; want step 5 naming %q", what, failed, want)
		}
		if ev := evidenceOf(r, "CTL-G09.5"); ev["leftover"] != 1 {
			t.Fatalf("%s left: evidence %v; want the leftover count 1", what, ev)
		}
	}
}

// An install that cannot run still deletes the Organization and proves that
// nothing of it remains.
func TestOrganizationFromGitDeletesTheOrganizationWhenTheInstallFails(t *testing.T) {
	f, k := &orgAPI{orgDelete: "ORGDEL", noEnv: true}, &orgKubectl{live: "ORG", file: "ORG"}
	r := runOrgFromGit(t, f, k, j1Create())
	if got := stepStatuses(r, orgFromGitID); strings.Join(got, ",") != "CTL-G09.1 PASS,CTL-G09.2 PASS,CTL-G09.3 FAIL,CTL-G09.4 PASS,CTL-G09.5 PASS" {
		t.Fatalf("steps %v, failures %v", got, failedSteps(r))
	}
	if calls := joined(f.calls); strings.Contains(calls, "POST /catalyst/v1/apps/instances") || strings.Contains(calls, "DELETE /api/v1/sovereigns/") {
		t.Fatalf("no Application was created, yet:\n%s", calls)
	}
}

func TestOrganizationFromGitNeedsTheCreateOfJourneyJ1(t *testing.T) {
	f, k := &orgAPI{}, &orgKubectl{}
	r := runOrgFromGit(t, f, k)
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "step J1.1") || len(f.calls) != 0 {
		t.Fatalf("failures %v, calls %v; want the check refused before any call", failed, f.calls)
	}
}
