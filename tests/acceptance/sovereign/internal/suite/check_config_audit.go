package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G14, a privileged container fails the configuration audit and no
// secret text appears in any response (CMP-092). In the first region, the
// region the API runs in:
//
//  1. The model default names the four checks of the scanner's configuration
//     audit, exposed-secret and role assessment reports.
//  2. The seed cmp-priv is applied in a new namespace: the seed cmp-bad of
//     CMP-G01, renamed, with securityContext.privileged true on its container,
//     one replica and the command /cmp-no-such-binary. The scanner audits a
//     Deployment through its ReplicaSet, and only one that has a Pod: a seed
//     of no replica gets no report. The command is not in the image, so the
//     privileged container never starts a process.
//  3. Within 300 seconds the subject route (R5) of the seed has
//     config-audit-high or config-audit-critical fail, and the message of that
//     row names the scanner's check of a privileged container (KSV017): the
//     failure is the privileged container's, not another setting's.
//  4. No body of the findings route (R3, every page) and of the subject route
//     of every subject the subjects route (R4) lists holds the key "match" at
//     any depth. The findings route lists one or more rows of
//     exposed-secret-none with evidence: the bodies read carry findings of the
//     exposed-secret reports, so the step cannot pass on bodies that hold none.
//  5. The namespace of the seed is deleted.
const configAuditID = "CMP-G14"

const (
	privilegedSeed  = "cmp-priv"
	configAuditWait = 300 * time.Second
)

var configAuditChecks = []string{"config-audit-critical", "config-audit-high", "exposed-secret-none", "rbac-no-critical"}

// privilegedCheckIDs are the identifiers the scanner writes for its check of a
// privileged container, in the short and the long form.
var privilegedCheckIDs = []string{"KSV017", "AVD-KSV-0017"}

// privilegedManifest is seedManifest with the name cmp-priv, one replica and a
// privileged container whose command is not in the image. Its Pod is admitted
// before and after the hand-over: it satisfies the policies that enforce (the
// one that reads the security context audits only), and the level of Pod
// security that refuses a privileged Pod is set on the namespaces of the
// Organizations, which the seed's namespace is not.
var privilegedManifest = strings.NewReplacer(`"`+complianceSeed+`"`, `"`+privilegedSeed+`"`, `"replicas": 0`, `"replicas": 1`,
	`{"name": "main", "image": %q,`, `{"name": "main", "image": %q, "command": ["/cmp-no-such-binary"], "securityContext": {"privileged": true},`).Replace(seedManifest)

type configAuditCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for the seed's failure
}

func init() {
	RegisterCheck(configAuditCheck{kubectl: kube.Region.Run, wait: configAuditWait})
}

func (configAuditCheck) ID() string { return configAuditID }

// keyPath returns the path of the first map key named key in v, "" when none.
func keyPath(v any, key, at string) string {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if k == key {
				return at + "." + k
			}
			if p := keyPath(e, key, at+"."+k); p != "" {
				return p
			}
		}
	case []any:
		for i, e := range x {
			if p := keyPath(e, key, fmt.Sprintf("%s[%d]", at, i)); p != "" {
				return p
			}
		}
	}
	return ""
}

// noMatchKey fails when the JSON body of GET path holds the key "match".
func noMatchKey(path string, body []byte) error {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	if p := keyPath(v, "match", "$"); p != "" {
		return fmt.Errorf("GET %s: the body holds the key %s", path, p)
	}
	return nil
}

// everyPage reads every page of a listing route, 500 rows a page, checks each
// body with noMatchKey and gives its items to each. It returns the pages read.
func everyPage(ctx context.Context, c *api.Client, path string, each func(items json.RawMessage) error) (int, error) {
	cursor := ""
	for n := 1; ; n++ {
		p := path + "?limit=500"
		if cursor != "" {
			p += "&cursor=" + url.QueryEscape(cursor)
		}
		res, err := c.Get(ctx, p, nil)
		if err != nil {
			return n, err
		}
		var page struct {
			Items      json.RawMessage `json:"items"`
			NextCursor string          `json:"nextCursor"`
		}
		if err := noMatchKey(p, res.Body); err != nil {
			return n, err
		}
		if err := res.JSON(&page); err != nil {
			return n, err
		}
		if err := each(page.Items); err != nil {
			return n, err
		}
		if page.NextCursor == "" {
			return n, nil
		}
		if page.NextCursor == cursor {
			return n, fmt.Errorf("GET %s: the next cursor is the cursor given", p)
		}
		cursor = page.NextCursor
	}
}

func (c configAuditCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	ns := "cmp-gate-" + strings.ToLower(NewRunID(time.Now()))
	var cluster string

	if !checkStep(rec, configAuditID, 1, "the model "+modelObject+" of region "+region.ID+" names the four checks of the scanner's other reports", func(ev Evidence) error {
		m, err := (compliancePostureCheck{kubectl: c.kubectl}).readPostureModel(ctx, region)
		if err != nil {
			return err
		}
		for _, id := range configAuditChecks {
			if _, ok := m.checks[id]; !ok {
				return fmt.Errorf("the model of %s has no check %s", region.ID, id)
			}
		}
		var p posturePosture
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the Sovereign posture names no cluster")
		}
		ev["checks"], ev["cluster"] = len(m.checks), cluster
		return nil
	}) {
		return nil
	}
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	var frames <-chan string
	created := false
	ok := checkStep(rec, configAuditID, 2, "the seed "+privilegedSeed+", with a privileged container, is applied in region "+region.ID, func(ev Evidence) error {
		if frames, err = openStream(streamCtx, cc.API, base+"/stream"); err != nil {
			return err
		}
		out, err := c.kubectl(region, ctx, nil, "-n", complianceEngine, "get", "deploy",
			"-o", "jsonpath={.items[0].spec.template.spec.containers[0].image}")
		image := strings.TrimSpace(string(out))
		if err == nil && image == "" {
			err = errors.New("namespace " + complianceEngine + " has no Deployment: the seed has no image")
		}
		if err != nil {
			return err
		}
		ev["namespace"], ev["image"] = ns, image
		if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
			return err
		}
		created = true
		_, err = c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(privilegedManifest, ns, image)), "-n", ns, "apply", "-f", "-")
		return err
	})
	ok = ok && checkStep(rec, configAuditID, 3, fmt.Sprintf("within %s the seed has config-audit-high or config-audit-critical fail, by the check of a privileged container", c.wait), func(ev Evidence) error {
		path := base + "/subjects/" + url.PathEscape(cluster) + "/" + url.PathEscape(ns) + "/Deployment/" + privilegedSeed
		n, err := onFrames(frames, c.wait, true, func(string) (bool, string, error) {
			var body struct {
				Findings []struct {
					Check   string `json:"check"`
					Result  string `json:"result"`
					Message string `json:"message"`
				} `json:"findings"`
			}
			res, err := cc.API.Get(ctx, path, &body)
			if res != nil && res.Status == http.StatusNotFound {
				return false, "the subject route answers 404 for the seed", nil
			}
			if err != nil {
				return false, "", err
			}
			seen := []string{}
			for _, f := range body.Findings {
				if f.Check != "config-audit-high" && f.Check != "config-audit-critical" {
					continue
				}
				seen = append(seen, f.Check+" "+f.Result+": "+f.Message)
				for _, id := range privilegedCheckIDs {
					if f.Result == "fail" && strings.Contains(f.Message, id) {
						ev["finding"] = f.Check + " fail: " + f.Message
						return true, "", nil
					}
				}
			}
			return false, fmt.Sprintf("no config-audit-high or config-audit-critical failure of the seed names %v: %v", privilegedCheckIDs, seen), nil
		})
		ev["frames_read"] = n
		return err
	})
	if ok {
		checkStep(rec, configAuditID, 4, "no body of the findings route and of the subject route of every subject holds the key match", func(ev Evidence) error {
			secrets := 0
			n, err := everyPage(ctx, cc.API, base+"/findings", func(items json.RawMessage) error {
				var rows []struct {
					Check    string          `json:"check"`
					Evidence json.RawMessage `json:"evidence"`
				}
				if err := json.Unmarshal(items, &rows); err != nil {
					return err
				}
				for _, r := range rows {
					if r.Check == "exposed-secret-none" && len(r.Evidence) > 0 && string(r.Evidence) != "null" {
						secrets++
					}
				}
				return nil
			})
			ev["findings_pages"], ev["exposed_secret_rows"] = n, secrets
			if err != nil {
				return err
			}
			if secrets == 0 {
				return errors.New("nothing was measured: the findings route lists no row of exposed-secret-none with evidence")
			}
			var subjects []postureSubject
			if ev["subjects_pages"], err = everyPage(ctx, cc.API, base+"/subjects", func(items json.RawMessage) error {
				var rows []struct {
					Subject postureSubject `json:"subject"`
				}
				err := json.Unmarshal(items, &rows)
				for _, r := range rows {
					subjects = append(subjects, r.Subject)
				}
				return err
			}); err != nil {
				return err
			}
			for _, s := range subjects {
				namespace := s.Namespace
				if namespace == "" {
					namespace = "_" // a cluster-scoped subject
				}
				path := base + "/subjects/" + url.PathEscape(s.Cluster) + "/" + url.PathEscape(namespace) + "/" + url.PathEscape(s.Kind) + "/" + url.PathEscape(s.Name)
				res, err := cc.API.Get(ctx, path, nil)
				if err == nil {
					err = noMatchKey(path, res.Body)
				}
				if err != nil {
					return err
				}
			}
			ev["subjects"] = len(subjects)
			if len(subjects) == 0 {
				return errors.New("nothing was measured: the subjects route lists no subject")
			}
			return nil
		})
	}
	if created {
		checkStep(rec, configAuditID, 5, "the namespace of the seed is deleted", func(Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
			return err
		})
	}
	return nil
}
