package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CTL-G11, Access grant from Git: journey J11 (CTL-210). A tier granted
// to a user through the API is a commit that Flux applies and the
// useraccess-controller binds; revoked through the API, the binding goes.
//
//  1. The check grants tier viewer, cluster-wide (no scope), to the user
//     ca<tag>-ctl-access@acceptance.invalid (accessFromGitUser), an address
//     of the reserved domain .invalid that no one signs in as, through POST
//     /api/v1/sovereigns/{id}/rbac/assign: HTTP 201 or 202 with a
//     Catalyst-Change-Id and the name of the grant (userAccess.name of a 201,
//     the one target of a 202).
//  2. Within 120 s the grant in the first region carries that change, and so
//     does its file clusters/<fqdn>/intent/access/<name>.yaml of
//     openova/sovereign-regions, which the check reads from Git with the Git
//     host and token of catalyst-api.
//  3. Within the bind wait a RoleBinding or ClusterRoleBinding labelled
//     access.openova.io/useraccess=<name> exists in the first region: the
//     grant is bound.
//  4. It revokes the grant through DELETE
//     /api/v1/deployments/{id}/admin/user-access/{name}: HTTP 204 or 202 with
//     a Catalyst-Change-Id other than the grant's.
//  5. Nothing remains: the grant, every binding labelled with its name, and
//     its file in Git are gone. The record holds what is left and its count;
//     it passes at zero.
//
// Whatever a step gave, what the check granted and did not revoke in step 4
// is revoked through the API at the end (step 6, cleanup).
const accessFromGitID = "CTL-G11"

// accessBindingLabel is the label the useraccess-controller puts on every
// binding it makes for a grant, with the grant's name as its value.
const accessBindingLabel = "access.openova.io/useraccess"

// accessFromGitWaits are the longest waits of the journey.
type accessFromGitWaits struct{ bind, gone, every time.Duration }

type accessFromGitCheck struct {
	kubectl kubectlFunc
	waits   accessFromGitWaits
}

func init() {
	RegisterCheck(accessFromGitCheck{kubectl: kube.Region.Run, waits: accessFromGitWaits{bind: 5 * time.Minute, gone: 5 * time.Minute, every: 5 * time.Second}})
}

func (accessFromGitCheck) ID() string { return accessFromGitID }

// accessFromGitRun is one journey J11.
type accessFromGitRun struct {
	c                accessFromGitCheck
	api              *api.Client
	dep              string
	region           kube.Region
	email            string
	name, grantID    string // the grant the API answered, and the change of the grant
	asked            bool   // step 1 sent the grant
	granted, revoked bool
}

// accessFromGitUser is the user of run (NewRunID): "ca", the run's time of
// day and its random tag lead it. The API keeps the first 12 characters of
// the user in the grant's name (rbac-<12>-<hash of the scopes>, and the check
// sends no scope), so every run has a grant name of its own, and a grant an
// earlier run left behind never meets a later run's (409).
func accessFromGitUser(run string) string {
	run = strings.ToLower(run) // 20261203t101500z-abcd
	return "ca" + run[9:15] + run[len(run)-4:] + "-ctl-access@acceptance.invalid"
}

func (c accessFromGitCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	switch {
	case cc.API == nil:
		return errors.New("journey J11 grants its tier through the console API, and the run has no console session")
	case cc.Deploy == nil || cc.Deploy.ID == "":
		return errors.New("the run did not learn the deployment under test")
	case len(cc.Regions) == 0:
		return errors.New("the run knows no region")
	}
	r := &accessFromGitRun{c: c, api: cc.API, dep: cc.Deploy.ID, region: cc.Regions[0], email: accessFromGitUser(NewRunID(time.Now()))}
	defer r.cleanup(ctx, rec)
	if checkStep(rec, accessFromGitID, 1, "tier viewer is granted to "+r.email+" through the console API (POST /api/v1/sovereigns/{id}/rbac/assign)", func(ev Evidence) error { return r.grant(ctx, ev) }) &&
		checkStep(rec, accessFromGitID, 2, "the grant is applied from its file in Git: both carry the change of the answer", func(ev Evidence) error { return r.fromGit(ctx, ev) }) {
		checkStep(rec, accessFromGitID, 3, "the useraccess-controller binds the grant: a RoleBinding or ClusterRoleBinding of it exists", func(ev Evidence) error { return r.bound(ctx, ev) })
	}
	if !r.granted {
		return nil
	}
	if checkStep(rec, accessFromGitID, 4, "the grant is revoked through the API (DELETE .../admin/user-access/{name}) with a commit of its own", func(ev Evidence) error { return r.revoke(ctx, ev) }) {
		checkStep(rec, accessFromGitID, 5, "nothing of the grant remains: the grant, its bindings and its file in Git", func(ev Evidence) error { return r.nothingLeft(ctx, ev) })
	}
	return nil
}

func (r *accessFromGitRun) grant(ctx context.Context, ev Evidence) error {
	body := map[string]any{"user": map[string]any{"email": r.email, "keycloakSubject": r.email}, "tier": "viewer"}
	ev["request"] = body
	path := "/api/v1/sovereigns/" + url.PathEscape(r.dep) + "/rbac/assign"
	r.asked = true
	res, err := r.api.Do(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	ev["http"] = res.Status
	if res.Status != http.StatusCreated && res.Status != http.StatusAccepted {
		return fmt.Errorf("POST %s: HTTP %d (want 201 or 202): %s", path, res.Status, api.Snippet(res.Body))
	}
	var v struct {
		UserAccess struct {
			Name string `json:"name"`
		} `json:"userAccess"`
		Targets []struct {
			Name string `json:"name"`
		} `json:"targets"`
	}
	if err := res.JSON(&v); err != nil {
		return err
	}
	r.name = v.UserAccess.Name
	if res.Status == http.StatusAccepted && len(v.Targets) == 1 {
		r.name = v.Targets[0].Name
	}
	r.grantID = res.Header.Get("Catalyst-Change-Id")
	ev["name"], ev["change_id"] = r.name, r.grantID
	if !intentName.MatchString(r.name) {
		return fmt.Errorf("POST %s answered HTTP %d with no grant name a check can use (%q), so the grant cannot be revoked through the API: %s", path, res.Status, r.name, api.Snippet(res.Body))
	}
	r.granted = true
	if r.grantID == "" {
		return fmt.Errorf("POST %s answered HTTP %d with no Catalyst-Change-Id: the route did not commit", path, res.Status)
	}
	return nil
}

// fromGit waits until the live grant carries the change of the answer and
// compares it with the change identifier of the grant's file in Git.
func (r *accessFromGitRun) fromGit(ctx context.Context, ev Evidence) error {
	limit := fmt.Sprintf("--timeout=%ds", int(intentWait.Seconds()))
	ann := "{.metadata.annotations." + strings.ReplaceAll(intentChangeAnnotation, ".", `\.`) + "}"
	if _, err := r.c.kubectl(r.region, ctx, nil, "wait", "--for=create", "useraccess/"+r.name, limit); err != nil {
		return fmt.Errorf("the grant %s is not in region %s within %v: %w", r.name, r.region.ID, intentWait, err)
	}
	if _, err := r.c.kubectl(r.region, ctx, nil, "wait", "useraccess/"+r.name, "--for=jsonpath="+ann+"="+r.grantID, limit); err != nil {
		return fmt.Errorf("the grant %s does not carry change %s within %v: %w", r.name, r.grantID, intentWait, err)
	}
	path := "clusters/$SOVEREIGN_FQDN/intent/access/" + r.name + ".yaml"
	read := `curl -sS -f -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + orgFleetRepo + "/raw/" + path + `?ref=main"`
	file, err := r.c.kubectl(r.region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", read)
	if err != nil {
		return fmt.Errorf("read %s of %s from Git: %w", path, orgFleetRepo, err)
	}
	fileID, err := r.c.kubectl(r.region, ctx, strings.NewReader(string(file)), "create", "--dry-run=client", "-f", "-", "-o", "jsonpath="+ann)
	if err != nil {
		return fmt.Errorf("decode %s of %s: %w", path, orgFleetRepo, err)
	}
	gitID := strings.TrimSpace(string(fileID))
	ev["file_change_id"] = gitID
	if gitID != r.grantID {
		return fmt.Errorf("the grant %s carries change %q and its file in Git change %q: it is not applied from its file", r.name, r.grantID, gitID)
	}
	return nil
}

// bindings lists the RoleBindings and ClusterRoleBindings of the grant.
func (r *accessFromGitRun) bindings(ctx context.Context) ([]string, error) {
	out, err := r.c.kubectl(r.region, ctx, nil, "get", "rolebindings,clusterrolebindings", "-A", "-l", accessBindingLabel+"="+r.name, "-o", "name")
	return strings.Fields(string(out)), err
}

// bound waits until a binding of the grant exists.
func (r *accessFromGitRun) bound(ctx context.Context, ev Evidence) error {
	_, err := poll(ctx, r.c.waits.bind, r.c.waits.every, func() (bool, string, error) {
		names, err := r.bindings(ctx)
		if err != nil {
			return false, "bindings not read: " + err.Error(), nil
		}
		ev["bindings"] = names
		return len(names) > 0, fmt.Sprintf("%d bindings labelled %s=%s", len(names), accessBindingLabel, r.name), nil
	})
	return err
}

// del revokes grant name through the API and returns the change identifier
// and the HTTP status of the answer.
func (r *accessFromGitRun) del(ctx context.Context, name string) (string, int, error) {
	path := "/api/v1/deployments/" + url.PathEscape(r.dep) + "/admin/user-access/" + url.PathEscape(name)
	res, err := r.api.Do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return "", 0, err
	}
	if res.Status != http.StatusNoContent && res.Status != http.StatusAccepted {
		return "", res.Status, fmt.Errorf("DELETE %s: HTTP %d (want 204 or 202): %s", path, res.Status, api.Snippet(res.Body))
	}
	return res.Header.Get("Catalyst-Change-Id"), res.Status, nil
}

// revoke revokes the grant; the answer must name a change of its own.
func (r *accessFromGitRun) revoke(ctx context.Context, ev Evidence) error {
	id, _, err := r.del(ctx, r.name)
	r.revoked = err == nil
	ev["change_id"] = id
	switch {
	case err != nil:
		return err
	case id == "":
		return errors.New("the revoke answered no Catalyst-Change-Id: it made no commit")
	case id == r.grantID:
		return fmt.Errorf("the revoke answered change %q, the change of the grant: it made no commit of its own", id)
	}
	return nil
}

// nothingLeft waits until nothing of the grant is left and records what is.
func (r *accessFromGitRun) nothingLeft(ctx context.Context, ev Evidence) error {
	path := "clusters/$SOVEREIGN_FQDN/intent/access/" + r.name + ".yaml"
	status := `curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + orgFleetRepo + "/raw/" + path + `?ref=main"`
	_, err := poll(ctx, r.c.waits.gone, r.c.waits.every, func() (bool, string, error) {
		left := []string{}
		out, err := r.c.kubectl(r.region, ctx, nil, "get", "useraccess", r.name, "--ignore-not-found", "-o", "name")
		switch {
		case err != nil:
			left = append(left, "UserAccess "+r.name+" (not read: "+err.Error()+")")
		case strings.TrimSpace(string(out)) != "":
			left = append(left, "UserAccess "+r.name)
		}
		names, err := r.bindings(ctx)
		switch {
		case err != nil:
			left = append(left, "the bindings of "+r.name+" (not read: "+err.Error()+")")
		case len(names) > 0:
			left = append(left, strings.Join(names, " "))
		}
		code, err := r.c.kubectl(r.region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", status)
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

// cleanup revokes through the API, whatever the steps gave, what the journey
// granted and step 4 did not revoke: the grant the API named or, when step 1
// learned no name, every live grant of the run's user. A refused revoke (503
// while the grant's file is not applied yet) is tried again until the wait
// ends; 404 (nothing to revoke) ends it.
func (r *accessFromGitRun) cleanup(ctx context.Context, rec StepRecorder) {
	if !r.asked || r.revoked {
		return
	}
	checkStep(rec, accessFromGitID, 6, "what the journey granted and did not revoke is revoked through the API", func(ev Evidence) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.c.waits.gone+time.Minute)
		defer cancel()
		names := []string{r.name}
		if !r.granted {
			sel := `jsonpath={range .items[?(@.spec.user.keycloakSubject=="` + r.email + `")]}{.metadata.name}{"\n"}{end}`
			out, err := r.c.kubectl(r.region, cleanup, nil, "get", "useraccess", "-o", sel)
			if err != nil {
				return fmt.Errorf("list the grants of %s: %w", r.email, err)
			}
			names = strings.Fields(string(out))
		}
		ev["grants"] = names
		for _, name := range names {
			if _, err := poll(cleanup, r.c.waits.gone, r.c.waits.every, func() (bool, string, error) {
				_, status, err := r.del(cleanup, name)
				return err == nil || status == http.StatusNotFound, fmt.Sprint(err), nil
			}); err != nil {
				return fmt.Errorf("the grant %s is not revoked: %w", name, err)
			}
		}
		return nil
	})
}
