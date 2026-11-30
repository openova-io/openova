package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G13, vulnerability counts equal the reports and an unscanned
// workload is not measured (CMP-091). In the first region, the region the
// API runs in:
//
//  1. The model default names the two checks of rule V,
//     vuln-critical-within-deadline and vuln-high-within-deadline.
//  2. The scanner's vulnerability reports are read with kubectl, and each is
//     given to its workload: the object its labels name, or for a
//     ReplicaSet its controller owner. The critical and the high entries are
//     counted per workload. Three workloads that have reports are chosen,
//     those with the most critical and high entries first.
//  3. For each of the three, the row of the subjects route (scope workload)
//     has vulnerabilities.critical and vulnerabilities.high equal to those
//     counts, and scanned true.
//  4. The seed cmp-bad of CMP-G01 is applied in a new namespace. It has no
//     Pod, so the scanner never reports it.
//  5. After a frame, its subject row has scanned false and no count; its
//     finding rows of the two checks are not-measured; its score is rule 2
//     over its rows less those two, that is the score it had before the
//     checks existed.
//  6. The vulnerabilities route (R12) of the seed's namespace counts the seed
//     in summary.notScanned, and lists it with scanned false.
//  7. The namespace of the seed is deleted.
const vulnerabilitiesID = "CMP-G13"

const vulnerabilityReports = "vulnerabilityreports.aquasecurity.github.io"

var vulnerabilityChecks = []string{"vuln-critical-within-deadline", "vuln-high-within-deadline"}

type vulnerabilitiesCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for a frame
}

func init() {
	RegisterCheck(vulnerabilitiesCheck{kubectl: kube.Region.Run, wait: complianceWait})
}

func (vulnerabilitiesCheck) ID() string { return vulnerabilitiesID }

// scannedWorkload is a workload and the critical and high entries of its reports.
type scannedWorkload struct {
	kind, namespace, name string
	critical, high        int
	reports               int
}

func (w scannedWorkload) id(cluster string) string {
	return cluster + "/" + w.namespace + "/" + w.kind + "/" + w.name
}

// reportCounts reads the vulnerability reports and the ReplicaSets of the
// region and returns the workloads that have reports, those with the most
// critical and high entries first, then by name.
func (c vulnerabilitiesCheck) reportCounts(ctx context.Context, r kube.Region) ([]scannedWorkload, error) {
	list := func(resource string) ([]kube.Object, error) {
		out, err := c.kubectl(r, ctx, nil, "get", resource, "-A", "-o", "json")
		if err != nil {
			return nil, fmt.Errorf("%s: kubectl get %s: %w", r.ID, resource, err)
		}
		var o kube.Object
		if err := json.Unmarshal(out, &o); err != nil {
			return nil, fmt.Errorf("%s: kubectl get %s: %w", r.ID, resource, err)
		}
		return o.Objects("items"), nil
	}
	reports, err := list(vulnerabilityReports)
	if err != nil {
		return nil, err
	}
	sets, err := list("replicasets")
	if err != nil {
		return nil, err
	}
	owner := map[string][2]string{} // namespace/name of a ReplicaSet: the kind and name of its controller
	for _, rs := range sets {
		for _, ref := range rs.Objects("metadata", "ownerReferences") {
			if ctl, _ := ref.Get("controller").(bool); ctl {
				owner[rs.Namespace()+"/"+rs.Name()] = [2]string{ref.Str("kind"), ref.Str("name")}
			}
		}
	}
	byKey := map[string]*scannedWorkload{}
	for _, rep := range reports {
		kind, name := rep.Str("metadata", "labels", "trivy-operator.resource.kind"), rep.Str("metadata", "labels", "trivy-operator.resource.name")
		ns := rep.Str("metadata", "labels", "trivy-operator.resource.namespace")
		if ns == "" {
			ns = rep.Namespace()
		}
		if kind == "" || name == "" {
			continue
		}
		if o, ok := owner[ns+"/"+name]; ok && kind == "ReplicaSet" {
			kind, name = o[0], o[1]
		}
		w := byKey[ns+"/"+kind+"/"+name]
		if w == nil {
			w = &scannedWorkload{kind: kind, namespace: ns, name: name}
			byKey[ns+"/"+kind+"/"+name] = w
		}
		w.reports++
		for _, v := range rep.Objects("report", "vulnerabilities") {
			switch strings.ToUpper(v.Str("severity")) {
			case "CRITICAL":
				w.critical++
			case "HIGH":
				w.high++
			}
		}
	}
	out := make([]scannedWorkload, 0, len(byKey))
	for _, w := range byKey {
		out = append(out, *w)
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := out[i].critical+out[i].high, out[j].critical+out[j].high; a != b {
			return a > b
		}
		return out[i].namespace+"/"+out[i].kind+"/"+out[i].name < out[j].namespace+"/"+out[j].kind+"/"+out[j].name
	})
	return out, nil
}

// vulnerabilityRow is a subject row of the posture routes with its field vulnerabilities.
type vulnerabilityRow struct {
	Subject         postureSubject `json:"subject"`
	Environment     string         `json:"environment"`
	Score           *int           `json:"score"`
	Vulnerabilities struct {
		Critical int  `json:"critical"`
		High     int  `json:"high"`
		Scanned  bool `json:"scanned"`
	} `json:"vulnerabilities"`
}

// workloadRow reads the row of the subjects route of one workload.
func workloadRow(ctx context.Context, c *api.Client, base, id string) (vulnerabilityRow, error) {
	var page struct {
		Items []vulnerabilityRow `json:"items"`
	}
	if _, err := c.Get(ctx, base+"/subjects?scope=workload&scopeId="+url.QueryEscape(id), &page); err != nil {
		return vulnerabilityRow{}, err
	}
	if len(page.Items) != 1 {
		return vulnerabilityRow{}, fmt.Errorf("the subjects route lists %d rows for the workload %s, want 1", len(page.Items), id)
	}
	return page.Items[0], nil
}

// seedRows reads the subject route of the seed. found is false while it answers 404.
func seedRows(ctx context.Context, c *api.Client, base, cluster, ns string) (found bool, row vulnerabilityRow, rows []postureFinding, err error) {
	var body struct {
		Subject  vulnerabilityRow `json:"subject"`
		Findings []postureFinding `json:"findings"`
	}
	path := base + "/subjects/" + url.PathEscape(cluster) + "/" + url.PathEscape(ns) + "/Deployment/" + complianceSeed
	res, err := c.Get(ctx, path, &body)
	if res != nil && res.Status == http.StatusNotFound {
		return false, row, nil, nil
	}
	return err == nil, body.Subject, body.Findings, err
}

func (c vulnerabilitiesCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	ns := "cmp-gate-" + strings.ToLower(NewRunID(time.Now()))
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	var m postureModel
	var cluster string
	var workloads []scannedWorkload
	var frames <-chan string

	if !checkStep(rec, vulnerabilitiesID, 1, "the model "+modelObject+" of region "+region.ID+" names the two checks of rule V", func(ev Evidence) error {
		if m, err = (compliancePostureCheck{kubectl: c.kubectl}).readPostureModel(ctx, region); err != nil {
			return err
		}
		for _, id := range vulnerabilityChecks {
			if _, ok := m.checks[id]; !ok {
				return fmt.Errorf("the model of %s has no check %s", region.ID, id)
			}
		}
		ev["checks"] = len(m.checks)
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, vulnerabilitiesID, 2, "the vulnerability reports of region "+region.ID+" are counted per workload (kubectl get "+vulnerabilityReports+")", func(ev Evidence) error {
		if workloads, err = c.reportCounts(ctx, region); err != nil {
			return err
		}
		ev["workloads_with_reports"] = len(workloads)
		if len(workloads) < 3 {
			return fmt.Errorf("nothing was measured: %d workloads of %s have vulnerability reports, the check needs 3", len(workloads), region.ID)
		}
		var p posturePosture
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the Sovereign posture names no cluster")
		}
		ev["cluster"] = cluster
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, vulnerabilitiesID, 3, "three workloads have the critical and high counts of their reports on the subjects route, and scanned true", func(ev Evidence) error {
		for _, w := range workloads[:3] {
			row, err := workloadRow(ctx, cc.API, base, w.id(cluster))
			if err != nil {
				return err
			}
			ev[w.id(cluster)] = fmt.Sprintf("reports %d: critical %d high %d; route: critical %d high %d scanned %v",
				w.reports, w.critical, w.high, row.Vulnerabilities.Critical, row.Vulnerabilities.High, row.Vulnerabilities.Scanned)
			if row.Vulnerabilities.Critical != w.critical || row.Vulnerabilities.High != w.high || !row.Vulnerabilities.Scanned {
				return fmt.Errorf("the workload %s: its %d reports hold %d critical and %d high entries; the route gives critical %d, high %d, scanned %v",
					w.id(cluster), w.reports, w.critical, w.high, row.Vulnerabilities.Critical, row.Vulnerabilities.High, row.Vulnerabilities.Scanned)
			}
		}
		return nil
	}) {
		return nil
	}
	created := false
	ok := checkStep(rec, vulnerabilitiesID, 4, "the seed "+complianceSeed+", which has no Pod, is applied in region "+region.ID, func(ev Evidence) error {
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
		_, err = c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(seedManifest, ns, image)), "-n", ns, "apply", "-f", "-")
		return err
	})
	ok = ok && checkStep(rec, vulnerabilitiesID, 5, "the seed is not scanned, both checks of rule V are not-measured, and its score leaves them out", func(ev Evidence) error {
		n, err := onFrames(frames, c.wait, true, func(string) (bool, string, error) {
			found, row, rows, err := seedRows(ctx, cc.API, base, cluster, ns)
			if err != nil || !found {
				return false, "the subject route answers 404 for the seed", err
			}
			var rest []postureFinding
			results := map[string]string{}
			for _, r := range rows {
				if r.Check == vulnerabilityChecks[0] || r.Check == vulnerabilityChecks[1] {
					results[r.Check] = r.Result
				} else {
					rest = append(rest, r)
				}
			}
			before := m.ruleTwo(row.Environment, rest)
			ev["scanned"], ev["results"], ev["score"], ev["score_without_rule_v"] = row.Vulnerabilities.Scanned, results, show(row.Score), show(before)
			switch {
			case before == nil:
				return false, "no row of the seed is pass, fail or warn yet", nil
			case row.Vulnerabilities.Scanned || row.Vulnerabilities.Critical != 0 || row.Vulnerabilities.High != 0:
				return false, "", fmt.Errorf("the seed has no Pod and no report, yet its row is scanned %v with critical %d and high %d", row.Vulnerabilities.Scanned, row.Vulnerabilities.Critical, row.Vulnerabilities.High)
			case results[vulnerabilityChecks[0]] != "not-measured" || results[vulnerabilityChecks[1]] != "not-measured":
				return false, "", fmt.Errorf("the seed's rows of rule V are %v, want not-measured for both", results)
			case show(row.Score) != show(before):
				return false, "", fmt.Errorf("the seed's score is %s; rule 2 over its rows less those of rule V gives %s", show(row.Score), show(before))
			}
			return true, "", nil
		})
		ev["frames_read"] = n
		return err
	})
	if ok {
		checkStep(rec, vulnerabilitiesID, 6, "the vulnerabilities route of the seed's namespace counts it as not scanned (GET .../compliance/vulnerabilities)", func(ev Evidence) error {
			var page struct {
				Items []struct {
					Subject postureSubject `json:"subject"`
					Scanned bool           `json:"scanned"`
				} `json:"items"`
				Summary struct {
					NotScanned int `json:"notScanned"`
				} `json:"summary"`
			}
			path := base + "/vulnerabilities?view=workloads&scope=namespace&scopeId=" + url.QueryEscape(cluster+"/"+ns)
			if _, err := cc.API.Get(ctx, path, &page); err != nil {
				return err
			}
			ev["not_scanned"], ev["rows"] = page.Summary.NotScanned, len(page.Items)
			if page.Summary.NotScanned != 1 || len(page.Items) != 1 || page.Items[0].Subject.Name != complianceSeed || page.Items[0].Scanned {
				return fmt.Errorf("GET %s: summary.notScanned %d and %d rows; want 1 and the one row of %s with scanned false", path, page.Summary.NotScanned, len(page.Items), complianceSeed)
			}
			return nil
		})
	}
	if created {
		checkStep(rec, vulnerabilitiesID, 7, "the namespace of the seed is deleted", func(Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
			return err
		})
	}
	return nil
}
