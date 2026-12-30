package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check AIP-G14, the console's operations pages (AIP-228): the incidents, one
// incident with its timeline and its actions, and the judgements, at /ops. The
// check calls what the pages call, through catalyst-api's operations routes,
// with the run's console session (the Sovereign's owner, a sovereign-admin,
// whose view is every Organization and who may act):
//  1. GET /api/v1/sovereigns/{deployment}/console-ui/sidebar-entries lists the
//     menu candidate bp-ops-records, source blueprint, whose own route is /ops:
//     the page the sovereign-admin puts on the left menu in Settings, Menu.
//  2. GET /api/v1/ops/incidents?limit=200 answers 200 with a list items: the
//     read of the incidents page.
//  3. GET /api/v1/ops/judgements?limit=200 answers 200 with a list items, each
//     with an id and an outcome of the service: the read of the judgements page.
//  4. In the CNPG primary of ops-records-pg the check writes one open incident
//     of severity 4 set by the rules and one signal attached to it, in the
//     operations Organization of the service's policy.
//  5. GET /api/v1/ops/incidents/{id} answers that incident, open at severity 4,
//     with the signal listed: the read of the incident page.
//  6. POST /api/v1/ops/incidents/{id}/actions {"action":"set_severity",
//     "severity":1} answers the incident at severity 1 set by a person, whose
//     timeline holds the entry severity from 4 to 1 by a person: an action of
//     the incident page.
//  7. GET /api/v1/ops/incidents?state=open&limit=200 lists the incident at
//     severity 1: the list reads what the action wrote.
//  8. POST of the action resolve answers the incident resolved: the last
//     action of the incident page.
//
// Before step 1 the check reads the HelmRelease flux-system/bp-ops-records in
// the first region: where the release is not there, the Sovereign has no
// operations service and the check is SKIP, with no call made. Whatever step
// fails after step 4, the check clears its signal and resolves its incident in
// the primary. The operations stream, which makes the pages read again, is not
// called: its answer never ends.
const (
	aipG14ID        = "AIP-G14"
	aipG14Blueprint = "bp-ops-records"
	aipG14Page      = "/ops"
	aipG14Routes    = "/api/v1/ops"
	aipG14Limit     = "200"
)

// aipG14Outcomes are the outcomes the route answers for a judgement.
var aipG14Outcomes = []string{"undecided", "applied", "rejected_invalid", "late_applied", "late_rejected", "timeout", "unavailable"}

type aipG14Check struct {
	kubectl kubectlFunc
	now     func() time.Time
}

func init() { RegisterCheck(aipG14Check{kubectl: kube.Region.Run, now: time.Now}) }

func (aipG14Check) ID() string { return aipG14ID }

// aipG14Incident is the incident as the routes answer it.
type aipG14Incident struct {
	ID            string `json:"id"`
	Organization  string `json:"organization"`
	Severity      int    `json:"severity"`
	SeveritySetBy string `json:"severitySetBy"`
	State         string `json:"state"`
	ParentID      string `json:"parentId"`
	Events        []struct {
		ActorKind string          `json:"actorKind"`
		Kind      string          `json:"kind"`
		Data      json.RawMessage `json:"data"`
	} `json:"events"`
	Signals []struct {
		ID         string `json:"id"`
		IncidentID string `json:"incidentId"`
	} `json:"signals"`
}

// aipG14Seed is what step 4 wrote.
type aipG14Seed struct {
	region   kube.Region
	primary  string
	org      string
	incident string
	signal   string
}

func (c aipG14Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if cc.API == nil || cc.API.Base == "" {
		return errors.New("the run has no console address")
	}
	if cc.Deploy == nil || cc.Deploy.ID == "" {
		return errors.New("the run has no deployment id")
	}
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	menu := "/api/v1/sovereigns/" + url.PathEscape(cc.Deploy.ID) + "/console-ui/sidebar-entries"
	first := "GET " + menu + " lists the menu candidate " + aipG14Blueprint + " of source blueprint whose own route is " + aipG14Page
	if _, err := c.kubectl(cc.Regions[0], ctx, nil, "-n", "flux-system", "get", "helmreleases.helm.toolkit.fluxcd.io", aipG10HR, "-o", "name"); err != nil {
		if strings.Contains(err.Error(), "(NotFound)") {
			rec.Skip(aipG14ID+".1", first, "the HelmRelease flux-system/"+aipG10HR+" is not installed in region "+cc.Regions[0].ID+": the Sovereign has no operations service")
			return nil
		}
		return fmt.Errorf("helmrelease flux-system/%s: %v", aipG10HR, err)
	}
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, aipG14ID, n, name, fn)
	}
	if !step(first, func(ev Evidence) error {
		var m struct {
			Entries []struct {
				ID           string `json:"id"`
				Source       string `json:"source"`
				DefaultRoute string `json:"defaultRoute"`
				Enabled      bool   `json:"enabled"`
			} `json:"entries"`
		}
		if err := aipG14Call(ctx, cc, http.MethodGet, menu, nil, &m, ev); err != nil {
			return err
		}
		ev["entries"] = len(m.Entries)
		for _, e := range m.Entries {
			if e.ID != aipG14Blueprint {
				continue
			}
			ev["source"], ev["default_route"], ev["enabled"] = e.Source, e.DefaultRoute, e.Enabled
			if e.Source != "blueprint" || e.DefaultRoute != aipG14Page {
				return fmt.Errorf("the menu candidate %s has source %q and route %q, want blueprint and %s", aipG14Blueprint, e.Source, e.DefaultRoute, aipG14Page)
			}
			return nil
		}
		return fmt.Errorf("the menu lists no candidate %s among %d entries", aipG14Blueprint, len(m.Entries))
	}) {
		return nil
	}
	list := aipG14Routes + "/incidents?limit=" + aipG14Limit
	if !step("GET "+list+" answers 200 with a list items", func(ev Evidence) error {
		var l struct {
			Items *[]aipG14Incident `json:"items"`
		}
		if err := aipG14Call(ctx, cc, http.MethodGet, list, nil, &l, ev); err != nil {
			return err
		}
		if l.Items == nil {
			return fmt.Errorf("GET %s answered no list items", list)
		}
		ev["incidents"] = len(*l.Items)
		return nil
	}) {
		return nil
	}
	judgements := aipG14Routes + "/judgements?limit=" + aipG14Limit
	if !step("GET "+judgements+" answers 200 with a list items, each with an id and an outcome of the service", func(ev Evidence) error {
		var l struct {
			Items *[]struct {
				ID      string `json:"id"`
				Outcome string `json:"outcome"`
			} `json:"items"`
		}
		if err := aipG14Call(ctx, cc, http.MethodGet, judgements, nil, &l, ev); err != nil {
			return err
		}
		if l.Items == nil {
			return fmt.Errorf("GET %s answered no list items", judgements)
		}
		ev["judgements"] = len(*l.Items)
		for _, j := range *l.Items {
			if j.ID == "" || !slices.Contains(aipG14Outcomes, j.Outcome) {
				return fmt.Errorf("GET %s lists a judgement %q with the outcome %q, which is no outcome of the service", judgements, j.ID, j.Outcome)
			}
		}
		return nil
	}) {
		return nil
	}
	seed := &aipG14Seed{region: cc.Regions[0]}
	defer func() {
		if seed.incident != "" {
			_ = c.cleanup(context.WithoutCancel(ctx), seed)
		}
	}()
	if !step("an open incident of severity 4 with one signal attached is written in the primary of "+aipG10NS+"/"+aipG10PG, func(ev Evidence) error {
		return c.seed(ctx, seed, ev)
	}) {
		return nil
	}
	one := aipG14Routes + "/incidents/" + seed.incident
	if !step("GET "+aipG14Routes+"/incidents/{id} answers the incident open at severity 4 with its signal", func(ev Evidence) error {
		var in aipG14Incident
		if err := aipG14Call(ctx, cc, http.MethodGet, one, nil, &in, ev); err != nil {
			return err
		}
		ev["state"], ev["severity"], ev["signals"] = in.State, in.Severity, len(in.Signals)
		return aipG14Is(in, seed, "open", 4, "rules")
	}) {
		return nil
	}
	actions := one + "/actions"
	if !step("POST "+aipG14Routes+"/incidents/{id}/actions set_severity 1 answers severity 1 set by a person, with the timeline entry from 4 to 1", func(ev Evidence) error {
		var in aipG14Incident
		if err := aipG14Call(ctx, cc, http.MethodPost, actions, map[string]any{"action": "set_severity", "severity": 1}, &in, ev); err != nil {
			return err
		}
		ev["severity"], ev["severity_set_by"], ev["events"] = in.Severity, in.SeveritySetBy, len(in.Events)
		if err := aipG14Is(in, seed, "open", 1, "person"); err != nil {
			return err
		}
		return aipG14Changed(in, 4, 1)
	}) {
		return nil
	}
	open := aipG14Routes + "/incidents?state=open&limit=" + aipG14Limit
	if !step("GET "+open+" lists the incident at severity 1", func(ev Evidence) error {
		var l struct {
			Items []aipG14Incident `json:"items"`
		}
		if err := aipG14Call(ctx, cc, http.MethodGet, open, nil, &l, ev); err != nil {
			return err
		}
		ev["incidents"] = len(l.Items)
		for _, in := range l.Items {
			if in.ID == seed.incident {
				ev["severity"] = in.Severity
				if in.Severity != 1 || in.State != "open" {
					return fmt.Errorf("the open incidents list %s %s at severity %d, want open at 1", in.ID, in.State, in.Severity)
				}
				return nil
			}
		}
		return fmt.Errorf("the open incidents (%d) do not list %s", len(l.Items), seed.incident)
	}) {
		return nil
	}
	step("POST "+aipG14Routes+"/incidents/{id}/actions resolve answers the incident resolved", func(ev Evidence) error {
		var in aipG14Incident
		if err := aipG14Call(ctx, cc, http.MethodPost, actions, map[string]any{"action": "resolve"}, &in, ev); err != nil {
			return err
		}
		ev["state"] = in.State
		return aipG14Is(in, seed, "resolved", 1, "person")
	})
	return nil
}

// aipG14Call sends one request with the run's session and decodes its answer 200 into into.
func aipG14Call(ctx context.Context, cc *CheckContext, method, path string, body, into any, ev Evidence) error {
	res, err := cc.API.Do(ctx, method, path, body)
	if err != nil {
		return err
	}
	ev["status"] = res.Status
	if res.Status != http.StatusOK {
		return fmt.Errorf("%s %s answered %d %q, want 200: %s", method, path, res.Status, aipG13Error(res.Body), api.Snippet(res.Body))
	}
	if err := json.Unmarshal(res.Body, into); err != nil {
		return fmt.Errorf("%s %s answered 200 with what is not the record: %v: %s", method, path, err, api.Snippet(res.Body))
	}
	return nil
}

// aipG14Is is nil when in is the seeded incident, not merged, in the state
// at the severity set by, with the seeded signal attached.
func aipG14Is(in aipG14Incident, seed *aipG14Seed, state string, severity int, by string) error {
	switch {
	case in.ID != seed.incident || in.Organization != seed.org:
		return fmt.Errorf("the answer is the incident %q of %q, want %s of %s", in.ID, in.Organization, seed.incident, seed.org)
	case in.State != state || in.ParentID != "":
		return fmt.Errorf("the incident is %q (merged into %q), want %s and not merged", in.State, in.ParentID, state)
	case in.Severity != severity || in.SeveritySetBy != by:
		return fmt.Errorf("the incident is at severity %d set by %q, want %d set by %s", in.Severity, in.SeveritySetBy, severity, by)
	case len(in.Signals) != 1 || in.Signals[0].ID != seed.signal || in.Signals[0].IncidentID != seed.incident:
		return fmt.Errorf("the incident lists %d signals, want only %s attached to it", len(in.Signals), seed.signal)
	}
	return nil
}

// aipG14Changed is nil when the timeline holds the entry severity by a person from to.
func aipG14Changed(in aipG14Incident, from, to int) error {
	for _, e := range in.Events {
		var d struct {
			From *int `json:"from"`
			To   *int `json:"to"`
		}
		if e.Kind != "severity" || e.ActorKind != "person" || json.Unmarshal(e.Data, &d) != nil || d.From == nil || d.To == nil {
			continue
		}
		if *d.From == from && *d.To == to {
			return nil
		}
	}
	return fmt.Errorf("the timeline (%d entries) has no entry severity by a person from %d to %d", len(in.Events), from, to)
}

// seed is step 4: the operations Organization of the policy, the primary,
// then one transaction with the incident and its signal.
func (c aipG14Check) seed(ctx context.Context, seed *aipG14Seed, ev Evidence) error {
	out, err := c.kubectl(seed.region, ctx, nil, "-n", aipG10NS, "get", "configmap", aipG10PolicyCM, "-o", "json")
	if err != nil {
		return fmt.Errorf("configmap %s/%s: %v", aipG10NS, aipG10PolicyCM, err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	// Only the Organization is read: the judges are not the check's.
	var policy struct {
		OperationsOrganization string `json:"operationsOrganization"`
	}
	if err := json.Unmarshal(out, &cm); err != nil {
		return fmt.Errorf("configmap %s/%s is not JSON: %v", aipG10NS, aipG10PolicyCM, err)
	}
	if err := json.Unmarshal([]byte(cm.Data[aipG10PolicyKey]), &policy); err != nil || policy.OperationsOrganization == "" {
		return fmt.Errorf("%s of configmap %s/%s names no operations Organization (%v)", aipG10PolicyKey, aipG10NS, aipG10PolicyCM, err)
	}
	out, err = c.kubectl(seed.region, ctx, nil, "-n", aipG10NS, "get", "pods", "-l", "cnpg.io/cluster="+aipG10PG+",cnpg.io/instanceRole=primary",
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	pods := strings.Fields(string(out))
	if err != nil || len(pods) != 1 {
		return fmt.Errorf("the running primary of cluster %s/%s: pods %v (%v)", aipG10NS, aipG10PG, pods, err)
	}
	now := c.now()
	seed.primary, seed.org = pods[0], policy.OperationsOrganization
	seed.incident, seed.signal = "INC-"+cldG04ChangeID(now), cldG04ChangeID(now)
	ev["primary"], ev["organization"], ev["incident"], ev["signal"] = seed.primary, seed.org, seed.incident, seed.signal
	if _, err := c.psql(ctx, seed, aipG14SeedSQL(seed)); err != nil {
		// The exec can fail after the COMMIT (a dropped stream): the incident is
		// left to the cleanup unless a read finds it was not written.
		if out, lerr := c.psql(ctx, seed, "SELECT id FROM ops.incidents WHERE id = '"+seed.incident+"'"); lerr == nil && strings.TrimSpace(out) == "" {
			seed.incident = ""
		}
		return fmt.Errorf("writing the incident and its signal: %v", err)
	}
	return nil
}

// aipG14SeedSQL is the transaction of step 4. Every value is made by the check.
func aipG14SeedSQL(seed *aipG14Seed) string {
	cluster := "acceptance-aip-g14-" + strings.ToLower(seed.signal[20:])
	// The Organization comes from the policy, not from the check: its quotes are doubled so it stays one literal.
	org := strings.ReplaceAll(seed.org, "'", "''")
	return "BEGIN;\n" +
		"INSERT INTO ops.incidents (id, organization, title, severity, severity_set_by, state, opened_by, opened_at) VALUES ('" +
		seed.incident + "', '" + org + "', 'acceptance AIP-G14 incident of " + cluster + "', 4, 'rules', 'open', 'rules', now());\n" +
		"INSERT INTO ops.signals (id, organization, source, kind, entity_kind, entity_ref, cluster, severity_floor, title, fingerprint, state, first_seen, last_seen, incident_id) VALUES ('" +
		seed.signal + "', '" + org + "', 'alert', 'AcceptanceProbe', 'Pod', '" + cluster + "/probe', '" + cluster +
		"', 4, 'acceptance AIP-G14 signal of " + cluster + "', 'alert/" + cluster + "/aip-g14', 'open', now(), now(), '" + seed.incident + "');\n" +
		"COMMIT;\n"
}

// aipG14CleanupSQL clears the signal and resolves the incident when no action resolved it.
func aipG14CleanupSQL(seed *aipG14Seed) string {
	return "BEGIN;\n" +
		"UPDATE ops.signals SET state = 'cleared' WHERE id = '" + seed.signal + "';\n" +
		"UPDATE ops.incidents SET state = 'resolved', resolved_at = now() WHERE id = '" + seed.incident + "' AND state <> 'resolved';\n" +
		"COMMIT;\n"
}

func (c aipG14Check) cleanup(ctx context.Context, seed *aipG14Seed) error {
	_, err := c.psql(ctx, seed, aipG14CleanupSQL(seed))
	return err
}

// psql runs script as the local postgres superuser in the primary's postgres container.
func (c aipG14Check) psql(ctx context.Context, seed *aipG14Seed, script string) (string, error) {
	out, err := c.kubectl(seed.region, ctx, strings.NewReader(script), "-n", aipG10NS, "exec", "-i", seed.primary, "-c", "postgres", "--",
		"psql", "-X", "-q", "-tA", "-v", "ON_ERROR_STOP=1", "-d", aipG10DB)
	return string(out), err
}
