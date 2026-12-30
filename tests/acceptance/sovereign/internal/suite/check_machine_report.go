package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G28. A machine report is scored: the counts of a Machine on route
// R5 equal its report objects. The check lists the PolicyReports the machine
// controller labels machines.openova.io/report=vulnerability in the first
// region, the region the API runs in, and reads, for the Machine each one is
// scoped to, GET .../subjects/{cluster}/{namespace}/Machine/{name}. The field
// vulnerabilities of the subject must hold, as critical and high, the results
// fail of those severities in the report, as fixable those of them that name
// a fixed version, and scanned. The two findings of rule V of the Machine name
// the report as their evidence, and a report the controller cut answers fail
// or not-measured, never pass. The read model follows the cluster through its
// informers: a report written between the two reads is read again until the
// wait ends. The check stays expected-fail until a run of the machine
// controller on a conformance Sovereign writes a vulnerability report.
const machineReportID = "CMP-G28"

// The parts of a report of the machine controller and of a finding of rule V
// of a Machine the check reads.
const (
	machineReportLabel     = "machines.openova.io/report=vulnerability"
	machineReportTruncated = "machines.openova.io/results-truncated"
	machineGroup           = "machines.openova.io" // the group of the Machine a report is scoped to, the only one the read model scores
	machineVulnCritical    = "machine-vuln-critical-within-deadline"
	machineVulnHigh        = "machine-vuln-high-within-deadline"
	machineReportPoll      = 5 * time.Second
)

type machineReportCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for the read model to hold a report
}

func init() { RegisterCheck(machineReportCheck{kubectl: kube.Region.Run, wait: complianceWait}) }

func (machineReportCheck) ID() string { return machineReportID }

// machineCounts are the vulnerabilities of one Machine: those its report
// holds, or those its subject row answers.
type machineCounts struct {
	Critical int  `json:"critical"`
	High     int  `json:"high"`
	Fixable  int  `json:"fixable"`
	Scanned  bool `json:"scanned"`
}

// machineReport is one vulnerability report of the machine controller.
type machineReport struct {
	namespace, name, machine string // the report, and the Machine of its scope in the same namespace
	cut                      bool   // the controller cut its results
	counts                   machineCounts
}

func (c machineReportCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	var cluster string
	if !checkStep(rec, machineReportID, 1, "GET /api/v1/sovereigns/{id}/compliance/posture names the cluster of region "+region.ID, func(ev Evidence) error {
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
	checkStep(rec, machineReportID, 2, "the subject row of each Machine with a vulnerability report in region "+region.ID+" counts the results of the report (GET .../subjects/{cluster}/{namespace}/Machine/{name})", func(ev Evidence) error {
		deadline := time.Now().Add(c.wait)
		for {
			reports, err := c.reports(ctx, region)
			if err != nil {
				return err
			}
			if len(reports) == 0 {
				return fmt.Errorf("nothing was measured: no Machine in region %s has a vulnerability report of the machine controller", region.ID)
			}
			var wrong, scored []string
			for _, r := range reports {
				if err := r.scored(ctx, cc.API, base, cluster); err != nil {
					wrong = append(wrong, err.Error())
				} else {
					scored = append(scored, r.namespace+"/"+r.machine)
				}
			}
			ev["machines"] = scored
			left := time.Until(deadline)
			if len(wrong) == 0 || left <= 0 {
				return errors.Join(errorsOf(wrong)...)
			}
			select {
			case <-ctx.Done():
				return errors.Join(append(errorsOf(wrong), ctx.Err())...)
			case <-time.After(min(left, machineReportPoll)):
			}
		}
	})
	return nil
}

func errorsOf(texts []string) []error {
	out := make([]error, 0, len(texts))
	for _, t := range texts {
		out = append(out, errors.New(t))
	}
	return out
}

// reports reads the vulnerability reports of the machine controller in region r, by namespace and name.
func (c machineReportCheck) reports(ctx context.Context, r kube.Region) ([]machineReport, error) {
	out, err := c.kubectl(r, ctx, nil, "get", "policyreports.wgpolicyk8s.io", "-A", "-l", machineReportLabel, "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("[%s] the vulnerability reports of the machine controller: %v", r.ID, err)
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("[%s] the PolicyReports are not JSON: %v", r.ID, err)
	}
	reports := make([]machineReport, 0, len(l.Items))
	for _, o := range l.Items {
		rep := machineReport{namespace: o.Namespace(), name: o.Name(), machine: o.Str("scope", "name"),
			cut: o.Str("metadata", "annotations", machineReportTruncated) == "true"}
		group, _, _ := strings.Cut(o.Str("scope", "apiVersion"), "/")
		if group != machineGroup || o.Str("scope", "kind") != "Machine" || rep.machine == "" || o.Str("scope", "namespace") != rep.namespace {
			return nil, fmt.Errorf("[%s] PolicyReport %s/%s is labelled a vulnerability report but its scope is not a Machine of its namespace", r.ID, rep.namespace, rep.name)
		}
		for _, res := range o.Objects("results") {
			severity := strings.ToLower(res.Str("severity"))
			if !strings.EqualFold(res.Str("result"), "fail") || (severity != "critical" && severity != "high") {
				continue
			}
			if severity == "critical" {
				rep.counts.Critical++
			} else {
				rep.counts.High++
			}
			if res.Str("properties", "fixedVersion") != "" {
				rep.counts.Fixable++
			}
		}
		rep.counts.Scanned = true
		reports = append(reports, rep)
	}
	sort.Slice(reports, func(i, j int) bool {
		return reports[i].namespace+"/"+reports[i].name < reports[j].namespace+"/"+reports[j].name
	})
	return reports, nil
}

// scored reads the subject of the Machine of report r and compares it with the report.
func (r machineReport) scored(ctx context.Context, client *api.Client, base, cluster string) error {
	path := base + "/subjects/" + url.PathEscape(cluster) + "/" + url.PathEscape(r.namespace) + "/Machine/" + url.PathEscape(r.machine)
	var doc struct {
		Subject struct {
			Vulnerabilities machineCounts `json:"vulnerabilities"`
		} `json:"subject"`
		Findings []struct {
			Check          string `json:"check"`
			ReportedResult string `json:"reportedResult"`
			Evidence       *struct {
				Kind      string `json:"kind"`
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"evidence"`
		} `json:"findings"`
	}
	if _, err := client.Get(ctx, path, &doc); err != nil {
		return fmt.Errorf("the Machine %s/%s: %v", r.namespace, r.machine, err)
	}
	if got := doc.Subject.Vulnerabilities; got != r.counts {
		return fmt.Errorf("the Machine %s/%s: the subject counts %+v; report %s holds %+v", r.namespace, r.machine, got, r.name, r.counts)
	}
	allowed := map[string]bool{"fail": true, "pass": !r.cut, "not-measured": r.cut}
	for _, check := range []string{machineVulnCritical, machineVulnHigh} {
		found := false
		for _, f := range doc.Findings {
			if f.Check != check {
				continue
			}
			found = true
			if f.Evidence == nil || f.Evidence.Kind != "PolicyReport" || f.Evidence.Namespace != r.namespace || f.Evidence.Name != r.name {
				return fmt.Errorf("the Machine %s/%s: the finding %s does not name report %s as its evidence: %+v", r.namespace, r.machine, check, r.name, f.Evidence)
			}
			if !allowed[f.ReportedResult] {
				return fmt.Errorf("the Machine %s/%s: the finding %s answers %q for a report the controller cut=%t", r.namespace, r.machine, check, f.ReportedResult, r.cut)
			}
		}
		if !found {
			return fmt.Errorf("the Machine %s/%s: the subject has no finding %s", r.namespace, r.machine, check)
		}
	}
	return nil
}
