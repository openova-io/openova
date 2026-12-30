package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G23, the Organization view (CMP-141). A user of an Organization
// reads the posture of that Organization under /api/v1/org/compliance, with
// the scope taken from the session, and nothing else:
//
//  1. The posture of the Sovereign names the cluster the routes read, and its
//     subjects, read page by page, name an Organization: the one with the most
//     subjects is read, the first by name on a tie.
//  2. A session of a user of that Organization is minted with the Sovereign's
//     own signer, read from the first region that gives it, with the issuer
//     and the e-mail of the run's session.
//  3. With that session the posture answers the scope organization of that
//     Organization and no comparison with the Sovereign.
//  4. Its subjects, read page by page, all belong to the Organization; they
//     hold every subject of the Organization the Sovereign lists both before
//     and after them, and none it lists neither time (a workload may come or
//     go between the reads). Its failing findings all belong to the
//     Organization.
//  5. The session is refused what is not its Organization's: the scope
//     sovereign (403 forbidden-scope), the scope region (400
//     invalid-parameter), the policies (no such route) and the posture of the
//     Sovereign (403).
//  6. The waiver policy of the Organization names the cluster the routes read
//     and holds an item for it.
//  7. The stream of the Organization opens.
const orgPostureID = "CMP-G23"

// orgComplianceBase is the base of the routes of the Organization of the session.
const orgComplianceBase = "/api/v1/org/compliance"

type orgPostureCheck struct{ kubectl kubectlFunc }

func init() { RegisterCheck(orgPostureCheck{kubectl: kube.Region.Run}) }

func (orgPostureCheck) ID() string { return orgPostureID }

// orgSubjectRow is a row of a subjects route: the workload and its Organization.
type orgSubjectRow struct {
	Subject struct {
		Cluster   string `json:"cluster"`
		Namespace string `json:"namespace"`
		Kind      string `json:"kind"`
		Name      string `json:"name"`
	} `json:"subject"`
	Organization string `json:"organization"`
}

func (s orgSubjectRow) key() string {
	return s.Subject.Cluster + "/" + s.Subject.Namespace + "/" + s.Subject.Kind + "/" + s.Subject.Name
}

// allSubjects reads every page of the subjects route under base.
func allSubjects(ctx context.Context, c *api.Client, base string) ([]orgSubjectRow, error) {
	var rows []orgSubjectRow
	cursor := ""
	for range 100 {
		var page struct {
			Items      []orgSubjectRow `json:"items"`
			NextCursor string          `json:"nextCursor"`
		}
		if _, err := c.Get(ctx, base+"/subjects?sort=name&limit=500&cursor="+url.QueryEscape(cursor), &page); err != nil {
			return nil, err
		}
		rows = append(rows, page.Items...)
		if page.NextCursor == "" {
			return rows, nil
		}
		cursor = page.NextCursor
	}
	return nil, fmt.Errorf("GET %s/subjects: more than 100 pages", base)
}

// busiestOrganization is the Organization with the most subjects, the first
// by name on a tie; "" when no subject names one.
func busiestOrganization(rows []orgSubjectRow) string {
	n := map[string]int{}
	for _, r := range rows {
		if r.Organization != "" {
			n[r.Organization]++
		}
	}
	best := ""
	for o, k := range n {
		if best == "" || k > n[best] || (k == n[best] && o < best) {
			best = o
		}
	}
	return best
}

// orgKeysOf is the set of the subjects of the Organization org among rows.
func orgKeysOf(rows []orgSubjectRow, org string) map[string]bool {
	keys := map[string]bool{}
	for _, r := range rows {
		if r.Organization == org {
			keys[r.key()] = true
		}
	}
	return keys
}

func (c orgPostureCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	var cluster, org string
	var before []orgSubjectRow
	if !checkStep(rec, orgPostureID, 1, "the subjects of the Sovereign name an Organization", func(ev Evidence) error {
		var p struct {
			Cluster string `json:"cluster"`
		}
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the posture of the Sovereign names no cluster")
		}
		rows, err := allSubjects(ctx, cc.API, base)
		if err != nil {
			return err
		}
		before, org = rows, busiestOrganization(rows)
		ev["cluster"], ev["subjects"], ev["organization"] = cluster, len(rows), org
		if org == "" {
			return errors.New("nothing was measured: no subject of the Sovereign names an Organization")
		}
		return nil
	}) {
		return nil
	}

	var orgc *api.Client
	if !checkStep(rec, orgPostureID, 2, "a session of a user of the Organization is minted with the Sovereign's signer", func(ev Evidence) error {
		tok, err := mintAs(ctx, cc.Regions, cc.API.SessionValue(), org, c.kubectl)
		if err != nil {
			return err
		}
		orgc = api.New(cc.API.Base, tok)
		orgc.HTTP = cc.API.HTTP
		ev["organization"] = org
		return nil
	}) {
		return nil
	}

	if !checkStep(rec, orgPostureID, 3, "the posture of the Organization is its own, with no comparison", func(ev Evidence) error {
		var p struct {
			Scope      string         `json:"scope"`
			ID         string         `json:"id"`
			Comparison map[string]any `json:"comparison"`
		}
		if _, err := orgc.Get(ctx, orgComplianceBase+"/posture", &p); err != nil {
			return err
		}
		ev["scope"], ev["id"], ev["comparison"] = p.Scope, p.ID, len(p.Comparison)
		if p.Scope != "organization" || p.ID != org {
			return fmt.Errorf("the posture of the Organization %s answers the scope %q of %q, want organization of %q", org, p.Scope, p.ID, org)
		}
		if len(p.Comparison) != 0 {
			return fmt.Errorf("the posture of the Organization %s compares with the Sovereign: %v", org, p.Comparison)
		}
		return nil
	}) {
		return nil
	}

	if !checkStep(rec, orgPostureID, 4, "the subjects and failing findings of the Organization are its own", func(ev Evidence) error {
		mine, err := allSubjects(ctx, orgc, orgComplianceBase)
		if err != nil {
			return err
		}
		after, err := allSubjects(ctx, cc.API, base)
		if err != nil {
			return err
		}
		ev["subjects"] = len(mine)
		got := map[string]bool{}
		for _, s := range mine {
			if s.Organization != org {
				return fmt.Errorf("the subjects of the Organization %s list %s of the Organization %q", org, s.key(), s.Organization)
			}
			got[s.key()] = true
		}
		was, is := orgKeysOf(before, org), orgKeysOf(after, org)
		for _, s := range before {
			if k := s.key(); was[k] && is[k] && !got[k] {
				return fmt.Errorf("the subjects of the Organization %s miss %s, which the Sovereign lists for it before and after", org, k)
			}
		}
		for _, s := range mine {
			if k := s.key(); !was[k] && !is[k] {
				return fmt.Errorf("the subjects of the Organization %s list %s, which the Sovereign lists for it neither before nor after", org, k)
			}
		}
		var f struct {
			Items []struct {
				Check        string `json:"check"`
				Organization string `json:"organization"`
			} `json:"items"`
		}
		if _, err := orgc.Get(ctx, orgComplianceBase+"/findings?result=fail", &f); err != nil {
			return err
		}
		ev["failingFindings"] = len(f.Items)
		for _, x := range f.Items {
			if x.Organization != org {
				return fmt.Errorf("the failing findings of the Organization %s list the check %s of the Organization %q", org, x.Check, x.Organization)
			}
		}
		return nil
	}) {
		return nil
	}

	if !checkStep(rec, orgPostureID, 5, "the session is refused what is not its Organization's", func(ev Evidence) error {
		for _, x := range []struct {
			path   string
			status []int
			code   string
		}{
			{orgComplianceBase + "/subjects?scope=sovereign", []int{http.StatusForbidden}, "forbidden-scope"},
			{orgComplianceBase + "/subjects?scope=region&scopeId=" + url.QueryEscape(cluster), []int{http.StatusBadRequest}, "invalid-parameter"},
			{orgComplianceBase + "/policies", []int{http.StatusNotFound, http.StatusMethodNotAllowed}, ""},
			{base + "/posture", []int{http.StatusForbidden}, ""},
		} {
			res, err := orgc.Do(ctx, http.MethodGet, x.path, nil)
			if res == nil {
				return fmt.Errorf("GET %s with the session of the Organization %s: %w", x.path, org, err)
			}
			var body struct {
				Error string `json:"error"`
			}
			_ = res.JSON(&body)
			ev[x.path] = res.Status
			if !slices.Contains(x.status, res.Status) || (x.code != "" && body.Error != x.code) {
				return fmt.Errorf("GET %s with the session of the Organization %s answers HTTP %d %q, want %v %s: %s", x.path, org, res.Status, body.Error, x.status, x.code, api.Snippet(res.Body))
			}
		}
		return nil
	}) {
		return nil
	}

	if !checkStep(rec, orgPostureID, 6, "the waiver policy of the Organization names the cluster the routes read", func(ev Evidence) error {
		var p struct {
			Cluster string `json:"cluster"`
			Items   []struct {
				Cluster string `json:"cluster"`
			} `json:"items"`
		}
		if _, err := orgc.Get(ctx, orgComplianceBase+"/decisions/policy", &p); err != nil {
			return err
		}
		ev["cluster"], ev["items"] = p.Cluster, len(p.Items)
		if p.Cluster != cluster {
			return fmt.Errorf("the waiver policy of the Organization %s names the cluster %q, want %q, the cluster the routes read", org, p.Cluster, cluster)
		}
		if !slices.ContainsFunc(p.Items, func(i struct {
			Cluster string `json:"cluster"`
		}) bool {
			return i.Cluster == cluster
		}) {
			return fmt.Errorf("the waiver policy of the Organization %s holds no item for the cluster %s", org, cluster)
		}
		return nil
	}) {
		return nil
	}

	checkStep(rec, orgPostureID, 7, "the stream of the Organization opens", func(ev Evidence) error {
		sctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if _, err := openStream(sctx, orgc, orgComplianceBase+"/stream"); err != nil {
			return err
		}
		ev["stream"] = orgComplianceBase + "/stream"
		return nil
	})
	return nil
}
