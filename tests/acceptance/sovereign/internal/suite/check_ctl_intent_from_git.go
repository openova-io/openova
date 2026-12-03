package suite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CTL-G02, Intent from Git: journey J8 (CTL-162). After a console
// edit, the canonical bytes of the live object's spec equal those of the
// file in Git.
//
// The check makes its own Application through the console's route
// POST /catalyst/v1/apps/instances, with the Blueprint, Organization and
// Environment of the create of journey J1 (step J1.1), in the first region
// of the run: ctl-intent-<run>. It edits it as the console's Save does:
// PUT /api/v1/sovereigns/{id}/applications/{name}?namespace=<org> with a new
// displayName, and waits until the live object carries the change identifier
// of that answer (header Catalyst-Change-Id). It then reads the file
// intent/applications/<name>.yaml of <org>/catalyst-tenant from Git with the
// Git host and token of catalyst-api and takes its server-defaulted form: the
// file under a name no object has (<name>-file), through a server-side dry-run
// apply, so the API server applies the CRD's defaults to it as it did to the
// live object (the check copies no default). It compares the canonical JSON
// of that spec (keys sorted, no blanks) with that of the live object. The
// record holds both digests. The Application is deleted through the API at
// the end, whatever the result.
const intentFromGitID = "CTL-G02"

const (
	intentWait     = 120 * time.Second // the most the check waits for Flux to apply a change
	intentRepoName = "catalyst-tenant"
	// intentChangeAnnotation carries the change identifier of the commit
	// that last wrote an intent object.
	intentChangeAnnotation = "catalyst.openova.io/change-id"
)

// intentName is a Kubernetes name the check may put into a shell line.
var intentName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type intentFromGitCheck struct{ kubectl kubectlFunc }

func init() { RegisterCheck(intentFromGitCheck{kubectl: kube.Region.Run}) }

func (intentFromGitCheck) ID() string { return intentFromGitID }

func (c intentFromGitCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	r, err := newIntentRun(cc, c.kubectl, "ctl-intent-")
	if err != nil {
		return err
	}
	defer r.remove(ctx, rec, intentFromGitID, 3)
	if !checkStep(rec, intentFromGitID, 1, "an Application created through POST /catalyst/v1/apps/instances is applied from Git", func(ev Evidence) error {
		return r.create(ctx, ev)
	}) {
		return nil
	}
	checkStep(rec, intentFromGitID, 2, "after a console edit of the Application, the canonical bytes of its live spec equal those of its file in Git", func(ev Evidence) error {
		changeID, err := r.edit(ctx, ev)
		if err != nil {
			return err
		}
		if err := r.waitChange(ctx, changeID); err != nil {
			return err
		}
		live, err := r.liveSpec(ctx)
		if err != nil {
			return err
		}
		file, err := r.fileSpec(ctx)
		if err != nil {
			return err
		}
		ev["live_spec_sha256"], ev["file_spec_sha256"] = digest(live), digest(file)
		if live != file {
			return fmt.Errorf("the live spec of %s/%s is not the spec of its file in Git:\n live %s\n file %s", r.org, r.name, live, file)
		}
		return nil
	})
	return nil
}

// intentRun is the Application the checks of batch A make, and the means to
// reach it.
type intentRun struct {
	api                       *api.Client
	dep                       string
	region                    kube.Region
	kubectl                   kubectlFunc
	org, env, blueprint, name string
	created                   bool
	createChange              string
}

// newIntentRun reads the create request of step J1.1 and names the
// Application prefix<run>.
func newIntentRun(cc *CheckContext, kubectl kubectlFunc, prefix string) (*intentRun, error) {
	switch {
	case cc.API == nil:
		return nil, errors.New("the run has no console session")
	case cc.Deploy == nil || cc.Deploy.ID == "":
		return nil, errors.New("the run did not learn the deployment under test")
	case len(cc.Regions) == 0:
		return nil, errors.New("the run knows no region")
	}
	r := &intentRun{api: cc.API, dep: cc.Deploy.ID, region: cc.Regions[0], kubectl: kubectl,
		name: prefix + strings.ToLower(strings.ReplaceAll(NewRunID(time.Now()), "T", ""))}
	for _, s := range cc.Prior {
		if s == nil || s.Journey != "J1" || s.ID != "J1.1" {
			continue
		}
		req, _ := s.Evidence["request"].(map[string]any)
		r.blueprint, _ = req["blueprint"].(string)
		r.org, _ = req["org"].(string)
		r.env, _ = req["environment"].(string)
	}
	for what, v := range map[string]string{"Blueprint": r.blueprint, "Organization": r.org, "Environment": r.env, "Application": r.name} {
		if !intentName.MatchString(v) {
			return nil, fmt.Errorf("the %s %q of the create of step J1.1 is not a name the check can use", what, v)
		}
	}
	return r, nil
}

func (r *intentRun) appPath() string {
	return "/api/v1/sovereigns/" + url.PathEscape(r.dep) + "/applications/" + url.PathEscape(r.name) + "?namespace=" + url.QueryEscape(r.org)
}

// create makes the Application in one region and waits until it is live
// with the change identifier of the create.
func (r *intentRun) create(ctx context.Context, ev Evidence) error {
	body := map[string]any{"blueprint": r.blueprint, "org": r.org, "environment": r.env, "name": r.name,
		"topology": "singleton", "placement": map[string]any{"regions": []string{r.region.ID}}}
	ev["request"] = body
	res, err := r.api.Do(ctx, http.MethodPost, "/catalyst/v1/apps/instances", body)
	if err != nil {
		return err
	}
	ev["http"] = res.Status
	if res.Status != http.StatusCreated && res.Status != http.StatusAccepted {
		return fmt.Errorf("POST /catalyst/v1/apps/instances: HTTP %d (want 201 or 202): %s", res.Status, api.Snippet(res.Body))
	}
	r.created = true
	r.createChange = res.Header.Get("Catalyst-Change-Id")
	ev["change_id"] = r.createChange
	if r.createChange == "" {
		return fmt.Errorf("POST /catalyst/v1/apps/instances answered HTTP %d with no Catalyst-Change-Id: the route did not commit", res.Status)
	}
	return r.waitChange(ctx, r.createChange)
}

// edit saves a new display name as the console does and returns the change
// identifier of the answer.
func (r *intentRun) edit(ctx context.Context, ev Evidence) (string, error) {
	name := "CTL-G02 " + r.name
	res, err := r.api.Do(ctx, http.MethodPut, r.appPath(), map[string]any{"displayName": name})
	if err != nil {
		return "", err
	}
	ev["edit_http"], ev["display_name"] = res.Status, name
	if res.Status != http.StatusOK && res.Status != http.StatusAccepted {
		return "", fmt.Errorf("PUT %s: HTTP %d (want 200 or 202): %s", r.appPath(), res.Status, api.Snippet(res.Body))
	}
	id := res.Header.Get("Catalyst-Change-Id")
	ev["edit_change_id"] = id
	if id == "" || id == r.createChange {
		return "", fmt.Errorf("PUT %s answered change identifier %q; want a new one", r.appPath(), id)
	}
	return id, nil
}

// waitChange waits with kubectl wait until the live Application exists and
// carries change identifier id.
func (r *intentRun) waitChange(ctx context.Context, id string) error {
	limit := fmt.Sprintf("--timeout=%ds", int(intentWait.Seconds()))
	if _, err := r.kubectl(r.region, ctx, nil, "-n", r.org, "wait", "--for=create", "application/"+r.name, limit); err != nil {
		return fmt.Errorf("the Application %s/%s is not in region %s within %v: %w", r.org, r.name, r.region.ID, intentWait, err)
	}
	_, err := r.kubectl(r.region, ctx, nil, "-n", r.org, "wait", "application/"+r.name,
		"--for=jsonpath={.metadata.annotations."+strings.ReplaceAll(intentChangeAnnotation, ".", `\.`)+"}="+id, limit)
	if err != nil {
		return fmt.Errorf("the Application %s/%s does not carry change %s within %v: %w", r.org, r.name, id, intentWait, err)
	}
	return nil
}

// liveSpec is the canonical JSON of spec of the live Application.
func (r *intentRun) liveSpec(ctx context.Context) (string, error) {
	out, err := r.kubectl(r.region, ctx, nil, "-n", r.org, "get", "application", r.name, "-o", "json")
	if err != nil {
		return "", fmt.Errorf("read Application %s/%s: %w", r.org, r.name, err)
	}
	return canonicalSpec(out)
}

// fileSpec is the canonical JSON of spec of the Application's file in Git, in
// the form the API server stores it: decoded on the client side, renamed so
// that the dry run creates and does not merge into the live object, and
// applied with --dry-run=server, which applies the CRD's defaults.
func (r *intentRun) fileSpec(ctx context.Context) (string, error) {
	path := "intent/applications/" + r.name + ".yaml"
	read := `curl -sS -f -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/` + r.org + "/" + intentRepoName + "/raw/" + path + `?ref=main"`
	yaml, err := r.kubectl(r.region, ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", read)
	if err != nil {
		return "", fmt.Errorf("read %s of %s/%s from Git: %w", path, r.org, intentRepoName, err)
	}
	asJSON, err := r.kubectl(r.region, ctx, strings.NewReader(string(yaml)), "create", "--dry-run=client", "-o", "json", "-f", "-")
	if err != nil {
		return "", fmt.Errorf("decode %s of %s/%s: %w", path, r.org, intentRepoName, err)
	}
	var obj map[string]any
	if err := json.Unmarshal(asJSON, &obj); err != nil {
		return "", fmt.Errorf("decode %s of %s/%s: %w", path, r.org, intentRepoName, err)
	}
	md, _ := obj["metadata"].(map[string]any)
	if md == nil || md["name"] != r.name {
		return "", fmt.Errorf("%s of %s/%s does not name Application %s", path, r.org, intentRepoName, r.name)
	}
	md["name"] = r.name + "-file"
	renamed, _ := json.Marshal(obj)
	defaulted, err := r.kubectl(r.region, ctx, bytes.NewReader(renamed), "apply", "--dry-run=server", "-o", "json", "-f", "-")
	if err != nil {
		return "", fmt.Errorf("default %s of %s/%s with a server-side dry run: %w", path, r.org, intentRepoName, err)
	}
	return canonicalSpec(defaulted)
}

// remove deletes the Application through the API, whatever the steps
// before gave, as the last step n of check id: a check leaves nothing behind.
func (r *intentRun) remove(ctx context.Context, rec StepRecorder, id string, n int) {
	if !r.created {
		return
	}
	checkStep(rec, id, n, "the check's Application "+r.org+"/"+r.name+" is deleted through the API", func(ev Evidence) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		res, err := r.api.Do(cleanup, http.MethodDelete, r.appPath(), nil)
		if err != nil {
			return err
		}
		ev["http"] = res.Status
		if res.Status != http.StatusOK && res.Status != http.StatusAccepted {
			return fmt.Errorf("DELETE %s: HTTP %d (want 200 or 202): %s", r.appPath(), res.Status, api.Snippet(res.Body))
		}
		return nil
	})
}

// canonicalSpec is spec of a JSON object as Go encodes a decoded JSON value:
// keys sorted, no blanks.
func canonicalSpec(obj []byte) (string, error) {
	var o struct {
		Spec any `json:"spec"`
	}
	if err := json.Unmarshal(obj, &o); err != nil {
		return "", fmt.Errorf("the object is not JSON: %w", err)
	}
	if o.Spec == nil {
		return "", errors.New("the object has no spec")
	}
	b, err := json.Marshal(o.Spec)
	return string(b), err
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
