package suite

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CTL-G09, Organization from Git: journey J9 (CTL-180). An
// Organization created, used and deleted through the API leaves a commit for
// each step and nothing behind.
//
//  1. The check creates the Organization ctl-org-<tag> through the console's
//     route POST /api/v1/organizations (kind internal, plan s, the free
//     subdomain of the first ready parent domain): HTTP 202 with its id.
//  2. It waits until GET /api/v1/organizations/{id} says done (failed ends the
//     wait). The Organization in the first region then carries the change
//     identifier of its file clusters/<fqdn>/intent/organizations/<slug>.yaml
//     of openova/sovereign-regions, which the check reads from Git with the
//     Git host and token of catalyst-api: the commit of the create.
//  3. It installs one Application of the Blueprint of step J1.1 in the first
//     Environment of the Organization (POST /catalyst/v1/apps/instances,
//     topology singleton, the first region): the answer carries
//     Catalyst-Change-Id, and the live Application carries it within 120 s.
//     Before it, the same create with one value the Blueprint's schema does
//     not name is refused (HTTP 400, code invalid-parameters, the message
//     names the value). After it, the account the release runs as,
//     ServiceAccount catalyst-release of the namespace <slug>, may create a
//     Deployment in <slug>, and may create neither one in catalyst-system nor
//     a Namespace, a ClusterRoleBinding or an Organization (ADR-0065).
//  4. It deletes the Application (DELETE /api/v1/sovereigns/{id}/applications/
//     {name}?namespace=<slug>, 200 or 202) and then the Organization (DELETE
//     /api/v1/organizations/{id}, 204 or 202); each answer carries a new
//     Catalyst-Change-Id: the commits of the deletes.
//  5. Nothing remains: the Application and the Organization are gone from the
//     first region, the host namespace <slug> is gone in every region, and the
//     file of the Organization is gone from Git. The record holds what is left
//     and its count; it passes at zero.
//
// Whatever a step gave, what the check created and did not delete in step 4
// is deleted through the API at the end.
const orgFromGitID = "CTL-G09"

const (
	orgFromGitPlan = "s"                         // the smallest plan: the Application is only applied, never awaited Ready
	orgFleetRepo   = "openova/sovereign-regions" // the fleet repository of contract C4, 2.1
	orgUnnamed     = "acceptanceUnnamed"         // a value no Blueprint's schema names
	orgRelease     = "catalyst-release"          // the account an Application's release runs as (ADR-0065)
)

// orgFromGitWaits are the longest waits of the journey.
type orgFromGitWaits struct{ org, gone, every time.Duration }

type orgFromGitCheck struct {
	kubectl kubectlFunc
	waits   orgFromGitWaits
}

func init() {
	RegisterCheck(orgFromGitCheck{kubectl: kube.Region.Run, waits: orgFromGitWaits{org: 30 * time.Minute, gone: 15 * time.Minute, every: 10 * time.Second}})
}

func (orgFromGitCheck) ID() string { return orgFromGitID }

// orgFromGitRun is one journey J9.
type orgFromGitRun struct {
	c                      orgFromGitCheck
	api                    *api.Client
	dep                    string
	regions                []kube.Region
	slug, id, blueprint    string
	app, env               string
	orgCreated, appCreated bool
	orgDeleted, appDeleted bool
	changes                []string // every change identifier the journey was answered, in order
}

func (c orgFromGitCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	switch {
	case cc.API == nil:
		return errors.New("journey J9 creates its Organization through the console API, and the run has no console session")
	case cc.Deploy == nil || cc.Deploy.ID == "":
		return errors.New("the run did not learn the deployment under test")
	case len(cc.Regions) == 0:
		return errors.New("the run knows no region")
	}
	run := strings.ToLower(NewRunID(time.Now())) // 20261203t101500z-abcd
	tag := run[9:15] + run[len(run)-4:]
	r := &orgFromGitRun{c: c, api: cc.API, dep: cc.Deploy.ID, regions: cc.Regions, slug: "ctl-org-" + tag, app: "ctl-org-app-" + tag}
	for _, s := range cc.Prior {
		if s != nil && s.Journey == "J1" && s.ID == "J1.1" {
			req, _ := s.Evidence["request"].(map[string]any)
			r.blueprint, _ = req["blueprint"].(string)
		}
	}
	if !intentName.MatchString(r.blueprint) {
		return fmt.Errorf("the Blueprint %q of the create of step J1.1 is not a name the check can use", r.blueprint)
	}
	defer r.cleanup(ctx, rec)
	if checkStep(rec, orgFromGitID, 1, "the Organization "+r.slug+" is created through the console API (POST /api/v1/organizations)", func(ev Evidence) error { return r.create(ctx, ev) }) &&
		checkStep(rec, orgFromGitID, 2, "the Organization reaches done and carries the change identifier of its file in Git", func(ev Evidence) error { return r.fromGit(ctx, ev) }) {
		checkStep(rec, orgFromGitID, 3, "an Application installed in the Organization through POST /catalyst/v1/apps/instances is applied from Git", func(ev Evidence) error { return r.install(ctx, ev) })
	}
	if !r.orgCreated {
		return nil
	}
	if checkStep(rec, orgFromGitID, 4, "the Application and then the Organization are deleted through the API, each with a commit", func(ev Evidence) error { return r.remove(ctx, ev) }) {
		checkStep(rec, orgFromGitID, 5, "nothing of the Organization or its Application remains: objects, host namespaces and the file in Git", func(ev Evidence) error { return r.nothingLeft(ctx, ev) })
	}
	return nil
}

func (r *orgFromGitRun) create(ctx context.Context, ev Evidence) error {
	body := map[string]any{"subdomain": r.slug, "admin_email": r.slug + "@acceptance.invalid", "kind": "internal", "plan_slug": orgFromGitPlan}
	ev["request"] = body
	res, err := r.api.Do(ctx, http.MethodPost, "/api/v1/organizations", body)
	if err != nil {
		return err
	}
	ev["http"] = res.Status
	r.orgCreated = res.Status >= 200 && res.Status < 300
	if res.Status != http.StatusAccepted {
		return fmt.Errorf("POST /api/v1/organizations: HTTP %d (want 202): %s", res.Status, api.Snippet(res.Body))
	}
	var v struct {
		ID string `json:"org_tenant_id"`
	}
	if err := res.JSON(&v); err != nil {
		return err
	}
	r.id, ev["id"] = v.ID, v.ID
	if v.ID == "" {
		return errors.New("the answer names no org_tenant_id")
	}
	return nil
}

// fromGit waits until the Organization is done and compares the change
// identifier of the live object with that of its file in Git.
func (r *orgFromGitRun) fromGit(ctx context.Context, ev Evidence) error {
	last, err := poll(ctx, r.c.waits.org, r.c.waits.every, func() (bool, string, error) {
		var v struct {
			State     string `json:"state"`
			LastError string `json:"last_error"`
		}
		if _, err := r.api.Get(ctx, "/api/v1/organizations/"+url.PathEscape(r.id), &v); err != nil {
			return false, err.Error(), nil
		}
		if v.State == "failed" {
			return false, v.State, fmt.Errorf("the Organization %s is failed: %s", r.slug, v.LastError)
		}
		return v.State == "done", v.State, nil
	})
	ev["state"] = last
	if err != nil {
		return err
	}
	region := r.regions[0]
	live, err := r.c.kubectl(region, ctx, nil, "get", "organization", r.slug, "-o", "jsonpath={.metadata.annotations."+strings.ReplaceAll(intentChangeAnnotation, ".", `\.`)+"}")
	if err != nil {
		return fmt.Errorf("read the Organization %s in region %s: %w", r.slug, region.ID, err)
	}
	path := "clusters/$SOVEREIGN_FQDN/intent/organizations/" + r.slug + ".yaml"
	read := `curl -sS -f -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + orgFleetRepo + "/raw/" + path + `?ref=main"`
	file, err := r.c.kubectl(region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", read)
	if err != nil {
		return fmt.Errorf("read %s of %s from Git: %w", path, orgFleetRepo, err)
	}
	fileID, err := r.c.kubectl(region, ctx, strings.NewReader(string(file)), "create", "--dry-run=client", "-f", "-",
		"-o", "jsonpath={.metadata.annotations."+strings.ReplaceAll(intentChangeAnnotation, ".", `\.`)+"}")
	if err != nil {
		return fmt.Errorf("decode %s of %s: %w", path, orgFleetRepo, err)
	}
	liveID, gitID := strings.TrimSpace(string(live)), strings.TrimSpace(string(fileID))
	ev["live_change_id"], ev["file_change_id"] = liveID, gitID
	if gitID == "" || liveID != gitID {
		return fmt.Errorf("the Organization %s carries change %q and its file in Git change %q: it is not applied from its file", r.slug, liveID, gitID)
	}
	r.changes = append(r.changes, gitID)
	return nil
}

// install creates one Application in the first Environment of the
// Organization and waits until the live object carries its change.
func (r *orgFromGitRun) install(ctx context.Context, ev Evidence) error {
	var envs struct {
		Environments []struct {
			Name string `json:"name"`
		} `json:"environments"`
	}
	if _, err := r.api.Get(ctx, "/api/v1/refs/organizations/"+url.PathEscape(r.slug)+"/environments", &envs); err != nil {
		return err
	}
	if len(envs.Environments) == 0 || !intentName.MatchString(envs.Environments[0].Name) {
		return fmt.Errorf("the Organization %s, done, has no Environment a check can use: %+v", r.slug, envs.Environments)
	}
	r.env = envs.Environments[0].Name
	region := r.regions[0]
	body := map[string]any{"blueprint": r.blueprint, "org": r.slug, "environment": r.env, "name": r.app,
		"topology": "singleton", "placement": map[string]any{"regions": []string{region.ID}}}
	ev["request"] = body
	if err := r.refusesUnnamed(ctx, body, ev); err != nil {
		return err
	}
	res, err := r.api.Do(ctx, http.MethodPost, "/catalyst/v1/apps/instances", body)
	if err != nil {
		return err
	}
	ev["http"] = res.Status
	r.appCreated = res.Status >= 200 && res.Status < 300
	if res.Status != http.StatusCreated && res.Status != http.StatusAccepted {
		return fmt.Errorf("POST /catalyst/v1/apps/instances: HTTP %d (want 201 or 202): %s", res.Status, api.Snippet(res.Body))
	}
	id := res.Header.Get("Catalyst-Change-Id")
	ev["change_id"] = id
	if id == "" {
		return fmt.Errorf("POST /catalyst/v1/apps/instances answered HTTP %d with no Catalyst-Change-Id: the route did not commit", res.Status)
	}
	limit := fmt.Sprintf("--timeout=%ds", int(intentWait.Seconds()))
	if _, err := r.c.kubectl(region, ctx, nil, "-n", r.slug, "wait", "--for=create", "application/"+r.app, limit); err != nil {
		return fmt.Errorf("the Application %s/%s is not in region %s within %v: %w", r.slug, r.app, region.ID, intentWait, err)
	}
	if _, err := r.c.kubectl(region, ctx, nil, "-n", r.slug, "wait", "application/"+r.app,
		"--for=jsonpath={.metadata.annotations."+strings.ReplaceAll(intentChangeAnnotation, ".", `\.`)+"}="+id, limit); err != nil {
		return fmt.Errorf("the Application %s/%s does not carry change %s within %v: %w", r.slug, r.app, id, intentWait, err)
	}
	r.changes = append(r.changes, id)
	return r.releaseAccount(ctx, region, limit, ev)
}

// refusesUnnamed sends the create with one value the Blueprint's schema does
// not name and reads the refusal. The Application has the same name as the one
// the check installs next, so a create that is not refused is deleted with it.
func (r *orgFromGitRun) refusesUnnamed(ctx context.Context, create map[string]any, ev Evidence) error {
	body := maps.Clone(create)
	body["values"] = map[string]any{orgUnnamed: "x"}
	res, err := r.api.Do(ctx, http.MethodPost, "/catalyst/v1/apps/instances", body)
	if err != nil {
		return err
	}
	r.appCreated = res.Status >= 200 && res.Status < 300
	ev["unnamed_value_http"], ev["unnamed_value_answer"] = res.Status, api.Snippet(res.Body)
	var v struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if res.Status != http.StatusBadRequest {
		return fmt.Errorf("a create with the value %s, which the schema of %s does not name, answered HTTP %d (want 400): %s", orgUnnamed, r.blueprint, res.Status, api.Snippet(res.Body))
	}
	if err := res.JSON(&v); err != nil {
		return err
	}
	if v.Code != "invalid-parameters" || !strings.Contains(v.Message, orgUnnamed) {
		return fmt.Errorf("the refusal of the value %s has code %q and the message %q: it does not name the value", orgUnnamed, v.Code, v.Message)
	}
	return nil
}

// releaseAccount asks the region's API server what the account of the
// Organization's releases may create.
func (r *orgFromGitRun) releaseAccount(ctx context.Context, region kube.Region, limit string, ev Evidence) error {
	if _, err := r.c.kubectl(region, ctx, nil, "-n", r.slug, "wait", "--for=create", "rolebinding/"+orgRelease, limit); err != nil {
		return fmt.Errorf("the account %s of the releases of %s is not in region %s within %v: %w", orgRelease, r.slug, region.ID, intentWait, err)
	}
	as := "--as=system:serviceaccount:" + r.slug + ":" + orgRelease
	answers := map[string]string{}
	ev["release_account_may_create"] = answers
	for _, q := range []struct{ what, namespace, want string }{
		{"deployments.apps", r.slug, "yes"},
		{"deployments.apps", "catalyst-system", "no"},
		{"namespaces", "", "no"},
		{"clusterrolebindings.rbac.authorization.k8s.io", "", "no"},
		{"organizations.orgs.openova.io", "", "no"},
	} {
		args := []string{"auth", "can-i", "create", q.what, as}
		where := "the cluster"
		if q.namespace != "" {
			args, where = append(args, "-n", q.namespace), q.namespace
		}
		// kubectl answers "no" with exit code 1, so its words are read first.
		out, err := r.c.kubectl(region, ctx, nil, args...)
		got, _, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
		answers[q.what+" in "+where] = got
		if got != "yes" && got != "no" {
			return fmt.Errorf("ask whether %s may create %s in %s: %q: %w", orgRelease, q.what, where, got, err)
		}
		if got != q.want {
			return fmt.Errorf("the account %s of %s may create %s in %s: %s, want %s", orgRelease, r.slug, q.what, where, got, q.want)
		}
	}
	return nil
}

func (r *orgFromGitRun) appPath() string {
	return "/api/v1/sovereigns/" + url.PathEscape(r.dep) + "/applications/" + url.PathEscape(r.app) + "?namespace=" + url.QueryEscape(r.slug)
}

// deleteApp deletes the Application through the API and returns the change
// identifier of the answer.
func (r *orgFromGitRun) deleteApp(ctx context.Context) (string, error) {
	res, err := r.api.Do(ctx, http.MethodDelete, r.appPath(), nil)
	if err != nil {
		return "", err
	}
	if res.Status != http.StatusOK && res.Status != http.StatusAccepted {
		return "", fmt.Errorf("DELETE %s: HTTP %d (want 200 or 202): %s", r.appPath(), res.Status, api.Snippet(res.Body))
	}
	r.appDeleted = true
	return res.Header.Get("Catalyst-Change-Id"), nil
}

// deleteOrg deletes the Organization through the API and returns the change
// identifier of the answer.
func (r *orgFromGitRun) deleteOrg(ctx context.Context) (string, error) {
	if r.id == "" {
		return "", errors.New("the create answered no id, so the Organization cannot be deleted through the API")
	}
	path := "/api/v1/organizations/" + url.PathEscape(r.id)
	res, err := r.api.Do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return "", err
	}
	if res.Status != http.StatusNoContent && res.Status != http.StatusAccepted {
		return "", fmt.Errorf("DELETE %s: HTTP %d (want 204 or 202): %s", path, res.Status, api.Snippet(res.Body))
	}
	r.orgDeleted = true
	return res.Header.Get("Catalyst-Change-Id"), nil
}

// remove deletes the Application, when one was created, and then the
// Organization; each answer must name a change not seen before.
func (r *orgFromGitRun) remove(ctx context.Context, ev Evidence) error {
	fresh := func(what, id string) error {
		for _, seen := range r.changes {
			if id == seen {
				return fmt.Errorf("the delete of the %s answered change %q, which an earlier step was answered: it made no commit of its own", what, id)
			}
		}
		if id == "" {
			return fmt.Errorf("the delete of the %s answered no Catalyst-Change-Id: it made no commit", what)
		}
		r.changes = append(r.changes, id)
		return nil
	}
	if r.appCreated {
		id, err := r.deleteApp(ctx)
		ev["application_change_id"] = id
		if err == nil {
			err = fresh("Application", id)
		}
		if err != nil {
			return err
		}
	}
	id, err := r.deleteOrg(ctx)
	ev["organization_change_id"] = id
	if err != nil {
		return err
	}
	return fresh("Organization", id)
}

// nothingLeft waits until nothing of the journey is left and records what is.
func (r *orgFromGitRun) nothingLeft(ctx context.Context, ev Evidence) error {
	first := r.regions[0]
	path := "clusters/$SOVEREIGN_FQDN/intent/organizations/" + r.slug + ".yaml"
	status := `curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + orgFleetRepo + "/raw/" + path + `?ref=main"`
	_, err := poll(ctx, r.c.waits.gone, r.c.waits.every, func() (bool, string, error) {
		left := []string{}
		present := func(what string, region kube.Region, args ...string) {
			out, err := r.c.kubectl(region, ctx, nil, args...)
			switch {
			case err != nil:
				left = append(left, what+" in "+region.ID+" (not read: "+err.Error()+")")
			case strings.TrimSpace(string(out)) != "":
				left = append(left, what+" in "+region.ID)
			}
		}
		if r.appCreated {
			present("Application "+r.slug+"/"+r.app, first, "-n", r.slug, "get", "application", r.app, "--ignore-not-found", "-o", "name")
		}
		present("Organization "+r.slug, first, "get", "organization", r.slug, "--ignore-not-found", "-o", "name")
		for _, region := range r.regions {
			present("Namespace "+r.slug, region, "get", "namespace", r.slug, "--ignore-not-found", "-o", "name")
		}
		code, err := r.c.kubectl(first, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", status)
		switch c := strings.TrimSpace(string(code)); {
		case err != nil:
			left = append(left, "the file "+path+" (not read: "+err.Error()+")")
		case c != "404":
			left = append(left, "the file "+path+" (HTTP "+c+")")
		}
		ev["left"], ev["leftover"] = left, len(left)
		return len(left) == 0, "left: " + strings.Join(left, ", "), nil
	})
	return err
}

// cleanup deletes through the API what the journey created and step 4 did
// not delete, whatever the steps gave.
func (r *orgFromGitRun) cleanup(ctx context.Context, rec StepRecorder) {
	if (!r.appCreated || r.appDeleted) && (!r.orgCreated || r.orgDeleted) {
		return
	}
	checkStep(rec, orgFromGitID, 6, "what the journey created and did not delete is deleted through the API", func(ev Evidence) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		var errs []error
		if r.appCreated && !r.appDeleted {
			_, err := r.deleteApp(cleanup)
			ev["application"] = r.app
			errs = append(errs, err)
		}
		if r.orgCreated && !r.orgDeleted {
			_, err := r.deleteOrg(cleanup)
			ev["organization"] = r.slug
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	})
}
