package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// continuityObjects are the Continuums of the fixture, in the order kubectl
// lists them (not sorted, so no pick depends on the order). Every status
// that holds converged true names a desired Primary equal to the committed
// one, as the controller writes it:
//
//   - acme/shop-a: names acme/shop, Healthy and converged (pass), group
//     acme/shop-pair; its spec asks for region-a and its status names
//     region-b as both the desired and the committed Primary (a move the
//     controller concluded), so the desired Primary is read from the status;
//   - acme/shop-b: names shop (bare: acme/shop), Degraded (fail), group
//     acme/shop-pair, so the group fails though its first member passes;
//   - aaa/pg-pass: names data/pg, Healthy and converged (pass), group
//     data/pg-set, the lowest namespace of all, so a warn must outrank a pass
//     for rule C on data/pg;
//   - data/pg-c: names data/pg, Healthy not converged (warn), group
//     data/pg-set listed after its passing member, so the group warns;
//   - data/pg-b, dr/pg-a: each names data/pg and warns (Pending,
//     Transitioning, the latter with the record of its move); rule C on
//     data/pg is data/pg-b, the lowest namespace then name of the warnings,
//     neither the first listed nor the lowest name;
//   - ops/batch: names ops/batch, Failed (fail), group ops/batch-pair;
//   - aaa/batch-warn: names ops/batch, Pending (warn), group ops/batch-pair
//     listed after its failing member, so a fail must outrank a warn both for
//     rule C on ops/batch and for the group;
//   - ops/legacy-c: names ops/legacy, Healthy with converged true and no
//     desired Primary in its status (a status an older controller wrote):
//     the desired Primary falls back to the spec and the row does not
//     converge (warn), on the view and on the subject route;
//   - other/idle: names ops/idle, Healthy and converged (pass);
//   - other/orphan: names nothing and has no status (warn, no phase).
func continuityObjects() []string {
	cr := func(ns, name, ref, spec, status string) string {
		return `{"apiVersion": "dr.openova.io/v1", "kind": "Continuum", "metadata": {"namespace": "` + ns + `", "name": "` + name + `"},
		  "spec": {"applicationRef": "` + ref + `"` + spec + `}` + status + `}`
	}
	two := `, "regions": ["region-a", "region-b"], "desiredPrimaryRegion": "region-a"`
	return []string{
		cr("acme", "shop-a", "acme/shop", two, `, "status": {"phase": "Healthy", "converged": true, "primaryRegion": "region-b", "desiredPrimaryRegion": "region-b", "leaseHolder": "region-b",
		  "transition": {"group": "acme/shop-pair", "outcome": "Converged", "message": "every region file names region-b"}}`),
		cr("acme", "shop-b", "shop", `, "regions": ["region-a", "region-b"], "desiredPrimaryRegion": "region-b"`,
			`, "status": {"phase": "Degraded", "converged": false, "primaryRegion": "region-a", "desiredPrimaryRegion": "region-b", "leaseHolder": "region-a",
			  "transition": {"group": "acme/shop-pair", "outcome": "Failed", "message": "region-b lost its lease"}}`),
		cr("aaa", "pg-pass", "data/pg", two, `, "status": {"phase": "Healthy", "converged": true, "primaryRegion": "region-a", "desiredPrimaryRegion": "region-a", "transition": {"group": "data/pg-set"}}`),
		cr("data", "pg-c", "data/pg", two, `, "status": {"phase": "Healthy", "converged": false, "primaryRegion": "region-b", "desiredPrimaryRegion": "region-a", "transition": {"group": "data/pg-set"}}`),
		cr("data", "pg-b", "data/pg", two, `, "status": {"phase": "Pending"}`),
		cr("dr", "pg-a", "data/pg", two, `, "status": {"phase": "Transitioning", "converged": false, "primaryRegion": "region-a", "desiredPrimaryRegion": "region-b",
		  "transition": {"id": "t-7", "from": "region-a", "to": "region-b", "startedAt": "2026-11-30T09:00:00Z", "lossMode": true, "outcome": "Transitioning", "message": "moving the Primary"}}`),
		cr("ops", "batch", "ops/batch", two, `, "status": {"phase": "Failed", "converged": false, "primaryRegion": "region-a", "desiredPrimaryRegion": "region-a", "transition": {"group": "ops/batch-pair"}}`),
		cr("aaa", "batch-warn", "ops/batch", two, `, "status": {"phase": "Pending", "transition": {"group": "ops/batch-pair"}}`),
		cr("ops", "legacy-c", "ops/legacy", two, `, "status": {"phase": "Healthy", "converged": true, "primaryRegion": "region-a"}`),
		cr("other", "idle", "ops/idle", two, `, "status": {"phase": "Healthy", "converged": true, "primaryRegion": "region-a", "desiredPrimaryRegion": "region-a"}`),
		cr("other", "orphan", "", "", ""),
	}
}

// continuityKube answers kubectl for one fault: the model, the Continuums
// and the Applications acme/shop, data/pg, ops/batch, ops/legacy and
// web/site.
func continuityKube(fault string) kubectlFunc {
	model := `{"spec": {"severityWeights": {"high": 4}, "mandatoryCap": {"value": 74, "environmentTypes": []}, "groups": [{"id": "resilience", "weight": 1}],
	  "checks": [{"id": "backup-recent", "severity": "high"}, {"id": "continuity-healthy", "severity": "high"}]}}`
	app := func(ns, name string) string {
		return `{"apiVersion": "apps.openova.io/v1", "kind": "Application", "metadata": {"namespace": "` + ns + `", "name": "` + name + `"}}`
	}
	return func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		switch {
		case args[1] == modelResource && fault == "nocheck":
			return []byte(strings.Replace(model, `, {"id": "continuity-healthy", "severity": "high"}`, "", 1)), nil
		case args[1] == modelResource:
			return []byte(model), nil
		case args[1] == continuumResource && fault == "nocontinuum":
			return recencyItems(), nil
		case args[1] == continuumResource:
			return recencyItems(continuityObjects()...), nil
		case args[1] == appResource && fault == "nogoverned":
			return recencyItems(app("web", "site")), nil
		case args[1] == appResource:
			return recencyItems(app("acme", "shop"), app("data", "pg"), app("ops", "batch"), app("ops", "legacy"), app("web", "site")), nil
		}
		return nil, nil
	}
}

// continuityRows are the rows the API answers for the fixture, written out
// by hand from the objects, sorted by namespace and name.
func continuityRows() []map[string]any {
	row := func(ns, name, app, group string, regions []string, primary, desired, phase string, converged bool, lease string, transition map[string]any, result, message string) map[string]any {
		return map[string]any{"namespace": ns, "name": name, "application": app, "group": group, "regions": regions,
			"primaryRegion": primary, "desiredPrimaryRegion": desired, "phase": phase, "converged": converged, "leaseHolder": lease,
			"transition": transition, "result": result, "message": message}
	}
	two, none := []string{"region-a", "region-b"}, map[string]any{}
	return []map[string]any{
		row("aaa", "batch-warn", "ops/batch", "ops/batch-pair", two, "", "region-a", "Pending", false, "", none, "warn", "the Continuum aaa/batch-warn is Pending"),
		row("aaa", "pg-pass", "data/pg", "data/pg-set", two, "region-a", "region-a", "Healthy", true, "", none, "pass",
			"the Continuum aaa/pg-pass is Healthy and converged on the Primary region-a"),
		row("acme", "shop-a", "acme/shop", "acme/shop-pair", two, "region-b", "region-b", "Healthy", true, "region-b",
			map[string]any{"outcome": "Converged", "message": "every region file names region-b"}, "pass",
			"the Continuum acme/shop-a is Healthy and converged on the Primary region-b"),
		row("acme", "shop-b", "acme/shop", "acme/shop-pair", two, "region-a", "region-b", "Degraded", false, "region-a",
			map[string]any{"outcome": "Failed", "message": "region-b lost its lease"}, "fail", "the Continuum acme/shop-b is Degraded: region-b lost its lease"),
		row("data", "pg-b", "data/pg", "data/pg-b", two, "", "region-a", "Pending", false, "", none, "warn", "the Continuum data/pg-b is Pending"),
		row("data", "pg-c", "data/pg", "data/pg-set", two, "region-b", "region-a", "Healthy", false, "", none, "warn",
			"the Continuum data/pg-c is Healthy but not converged: the committed Primary is region-b, the desired one region-a"),
		row("dr", "pg-a", "data/pg", "dr/pg-a", two, "region-a", "region-b", "Transitioning", false, "",
			map[string]any{"id": "t-7", "from": "region-a", "to": "region-b", "startedAt": "2026-11-30T09:00:00Z", "lossMode": true, "outcome": "Transitioning", "message": "moving the Primary"},
			"warn", "the Continuum dr/pg-a is Transitioning: moving the Primary"),
		row("ops", "batch", "ops/batch", "ops/batch-pair", two, "region-a", "region-a", "Failed", false, "", none, "fail", "the Continuum ops/batch is Failed"),
		row("ops", "legacy-c", "ops/legacy", "ops/legacy-c", two, "region-a", "region-a", "Healthy", false, "", none, "warn",
			"the Continuum ops/legacy-c is Healthy but not converged: the committed Primary is region-a, and the status names no desired Primary (the spec asks for region-a)"),
		row("other", "idle", "ops/idle", "other/idle", two, "region-a", "region-a", "Healthy", true, "", none, "pass",
			"the Continuum other/idle is Healthy and converged on the Primary region-a"),
		row("other", "orphan", "", "other/orphan", []string{}, "", "", "", false, "", none, "warn",
			"the Continuum other/orphan states no phase: the continuum controller has not reported on it"),
	}
}

// continuityAPI answers the posture, R14 view continuity and the subject
// route for one fault. Groups: acme/shop-pair and ops/batch-pair fail,
// other/idle passes, data/pg-set, data/pg-b, dr/pg-a, ops/legacy-c and
// other/orphan warn. The subject route names the evidence as it does on a
// Sovereign: the Continuum of a governed Application, and the Application
// itself (no apiVersion) for web/site, which no Continuum names.
func continuityAPI(fault string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/api/v1/sovereigns/dep/compliance")
		evidence := func(ns, name string) map[string]any {
			return map[string]any{"apiVersion": "dr.openova.io/v1", "kind": "Continuum", "namespace": ns, "name": name}
		}
		application := func(ns, name string) map[string]any {
			return map[string]any{"apiVersion": "", "kind": "Application", "namespace": ns, "name": name}
		}
		type finding struct {
			result   string
			evidence map[string]any
		}
		subjects := map[string]*finding{
			"/subjects/c1/acme/Application/shop":  {"fail", evidence("acme", "shop-b")},
			"/subjects/c1/data/Application/pg":    {"warn", evidence("data", "pg-b")},
			"/subjects/c1/ops/Application/batch":  {"fail", evidence("ops", "batch")},
			"/subjects/c1/ops/Application/legacy": {"warn", evidence("ops", "legacy-c")},
			"/subjects/c1/web/Application/site":   {"na", application("web", "site")},
		}
		shop, site := subjects["/subjects/c1/acme/Application/shop"], subjects["/subjects/c1/web/Application/site"]
		switch fault {
		case "subject404":
			delete(subjects, "/subjects/c1/web/Application/site")
		case "nofinding":
			subjects["/subjects/c1/acme/Application/shop"] = nil
		case "governedresult":
			shop.result = "pass"
		case "evidence":
			shop.evidence = evidence("acme", "shop-a")
		case "noevidence":
			shop.evidence = nil
		case "evidencekind":
			shop.evidence["kind"] = "Application"
		case "evidencens":
			shop.evidence["namespace"] = "dr"
		case "tie":
			subjects["/subjects/c1/data/Application/pg"].evidence = evidence("data", "pg-c")
		case "unstatedpass":
			subjects["/subjects/c1/ops/Application/legacy"].result = "pass"
		case "ungovernedfail":
			site.result = "fail"
		case "ungovernedabsent":
			site.evidence = nil
		case "ungovernedevidence":
			site.evidence = evidence("web", "site")
		case "otherevidence":
			site.evidence = application("web", "other")
		case "othernsevidence":
			site.evidence = application("dr", "site")
		}
		rows := continuityRows()
		summary := map[string]any{"continuums": 11, "groups": 8, "groupsHealthy": 1, "groupsFailing": 2, "continuityUnread": []string{}, "unread": []string{}}
		at := func(name string) map[string]any {
			for _, row := range rows {
				if row["namespace"].(string)+"/"+row["name"].(string) == name {
					return row
				}
			}
			panic(name)
		}
		switch fault {
		case "nounread":
			delete(summary, "continuityUnread")
		case "unread":
			summary["continuityUnread"] = []string{"continuum"}
		case "unlisted":
			rows = slices.DeleteFunc(rows, func(row map[string]any) bool { return row["namespace"] == "data" && row["name"] == "pg-b" })
		case "twice":
			rows = append(rows, at("ops/batch"))
		case "extra":
			rows = append(rows, map[string]any{"namespace": "ghost", "name": "x"})
		case "count":
			summary["groupsHealthy"] = 2
		case "groups":
			summary["groups"] = 9
		case "application":
			at("acme/shop-b")["application"] = ""
		case "group":
			at("acme/shop-b")["group"] = "acme/shop-b"
		case "regions":
			at("ops/batch")["regions"] = []string{"region-a"}
		case "primary":
			at("data/pg-c")["primaryRegion"] = "region-a"
		case "desired":
			at("acme/shop-b")["desiredPrimaryRegion"] = "region-a"
		case "specdesired":
			at("acme/shop-a")["desiredPrimaryRegion"] = "region-a"
		case "fallbackdesired":
			at("ops/legacy-c")["desiredPrimaryRegion"] = ""
		case "phase":
			at("ops/batch")["phase"] = "Degraded"
		case "converged":
			at("other/idle")["converged"] = false
		case "unstatedconverged":
			at("ops/legacy-c")["converged"] = true
		case "unstatedresult":
			at("ops/legacy-c")["result"] = "pass"
		case "transitionid", "transitionfrom", "transitionto", "transitionstartedAt", "transitionoutcome":
			at("dr/pg-a")["transition"].(map[string]any)[strings.TrimPrefix(fault, "transition")] = "x"
		case "transitionlossMode":
			at("dr/pg-a")["transition"].(map[string]any)["lossMode"] = false
		case "lease":
			at("acme/shop-a")["leaseHolder"] = "region-a"
		case "result":
			at("data/pg-c")["result"] = "pass"
		case "messagewho":
			at("ops/batch")["message"] = "the Continuum ops/batch-2 is Failed"
		case "messagephase":
			at("ops/batch")["message"] = "the Continuum ops/batch is Degraded"
		case "messagenophase":
			at("other/orphan")["message"] = "the Continuum other/orphan is "
		}
		var body any
		switch f, ok := subjects[p]; {
		case p == "/posture" && fault == "nocluster":
			body = map[string]any{"cluster": ""}
		case p == "/posture":
			body = map[string]any{"cluster": "c1"}
		case p == "/resilience" && r.URL.Query().Get("view") == "continuity":
			body = map[string]any{"items": rows, "summary": summary}
		case ok:
			findings := []any{map[string]any{"check": "backup-recent", "result": "na", "reportedResult": "na"}}
			if f != nil {
				findings = append(findings, map[string]any{"check": continuityHealthy, "result": f.result, "reportedResult": f.result, "evidence": f.evidence})
			}
			body = map[string]any{"findings": findings}
		default:
			w.WriteHeader(http.StatusNotFound)
			body = map[string]any{"error": "scope-not-found"}
		}
		_ = json.NewEncoder(w).Encode(body)
	})
}

func TestContinuity(t *testing.T) {
	for fault, want := range map[string]string{
		"":                   "",
		"nocheck":            "the model of region-a has no check continuity-healthy",
		"nocontinuum":        "nothing was measured: region region-a has no Continuum",
		"nocluster":          "the Sovereign posture names no cluster",
		"nounread":           "the summary of the view continuity does not say which kinds it could not read",
		"unread":             "the API could not read the kinds [continuum]: no Continuum is judged",
		"unlisted":           "the Continuum data/pg-b, read with kubectl, is listed 0 times",
		"nogoverned":         "nothing was measured: no Continuum of region region-a names one of its 1 Applications",
		"twice":              "the Continuum ops/batch, read with kubectl, is listed 2 times",
		"extra":              "the row ghost/x names no Continuum read with kubectl",
		"count":              "the summary counts continuums, groups, healthy and failing groups [11 8 2 2], the objects give [11 8 1 2]",
		"groups":             "the summary counts continuums, groups, healthy and failing groups [11 9 1 2], the objects give [11 8 1 2]",
		"application":        "the Continuum acme/shop-b: application , the object gives acme/shop",
		"group":              "the Continuum acme/shop-b: group acme/shop-b, the object gives acme/shop-pair",
		"regions":            "the Continuum ops/batch: regions [region-a], the object gives [region-a region-b]",
		"primary":            "the Continuum data/pg-c: primaryRegion region-a, the object gives region-b",
		"desired":            "the Continuum acme/shop-b: desiredPrimaryRegion region-a, the object gives region-b",
		"phase":              "phase Degraded, the object gives Failed",
		"converged":          "the Continuum other/idle: converged false, the object gives true",
		"lease":              "the Continuum acme/shop-a: leaseHolder region-a, the object gives region-b",
		// R2: the desired Primary and converged come from the status; the spec
		// is read only when the status names none, and such a row never
		// converges. specdesired fails a check that reads the spec first;
		// fallbackdesired fails one that drops the fallback; unstatedconverged
		// and unstatedresult fail one that reads status.converged alone.
		"specdesired":       "the Continuum acme/shop-a: desiredPrimaryRegion region-a, the object gives region-b",
		"fallbackdesired":   "the Continuum ops/legacy-c: desiredPrimaryRegion , the object gives region-a",
		"unstatedconverged": "the Continuum ops/legacy-c: converged true, the object gives false",
		"unstatedresult":    "the Continuum ops/legacy-c: result pass, the object gives warn",
		// Each transition field is compared: dropping one from differs leaves
		// its fault passing.
		"transitionid":        "the Continuum dr/pg-a: transition.id x, the object gives t-7",
		"transitionfrom":      "the Continuum dr/pg-a: transition.from x, the object gives region-a",
		"transitionto":        "the Continuum dr/pg-a: transition.to x, the object gives region-b",
		"transitionstartedAt": "the Continuum dr/pg-a: transition.startedAt x, the object gives 2026-11-30T09:00:00Z",
		"transitionlossMode":  "the Continuum dr/pg-a: transition.lossMode false, the object gives true",
		"transitionoutcome":   "the Continuum dr/pg-a: transition.outcome x, the object gives Transitioning",
		"result":             "the Continuum data/pg-c: result pass, the object gives warn",
		"messagewho":         `the sentence "the Continuum ops/batch-2 is Failed" does not begin with "the Continuum ops/batch" and say "is Failed"`,
		"messagephase":       `the sentence "the Continuum ops/batch is Degraded" does not begin with "the Continuum ops/batch" and say "is Failed"`,
		"messagenophase":     `does not begin with "the Continuum other/orphan" and say "states no phase"`,
		"subject404":         "GET /api/v1/sovereigns/dep/compliance/subjects/c1/web/Application/site: 404, the subject has no finding",
		"nofinding":          "Application/acme/shop: continuity-healthy is not among its findings",
		"governedresult":     `Application/acme/shop: continuity-healthy reports "pass" with the evidence &{Kind:Continuum Namespace:acme Name:shop-b}, the Continuum acme/shop-b gives "fail"`,
		"evidence":           `Application/acme/shop: continuity-healthy reports "fail" with the evidence &{Kind:Continuum Namespace:acme Name:shop-a}, the Continuum acme/shop-b gives "fail"`,
		"noevidence":         `Application/acme/shop: continuity-healthy reports "fail" with the evidence <nil>, the Continuum acme/shop-b gives "fail"`,
		"evidencekind":       `Application/acme/shop: continuity-healthy reports "fail" with the evidence &{Kind:Application Namespace:acme Name:shop-b}`,
		"evidencens":         `Application/acme/shop: continuity-healthy reports "fail" with the evidence &{Kind:Continuum Namespace:dr Name:shop-b}`,
		"tie":                `Application/data/pg: continuity-healthy reports "warn" with the evidence &{Kind:Continuum Namespace:data Name:pg-c}, the Continuum data/pg-b gives "warn"`,
		"unstatedpass":       `Application/ops/legacy: continuity-healthy reports "pass" with the evidence &{Kind:Continuum Namespace:ops Name:legacy-c}, the Continuum ops/legacy-c gives "warn"`,
		// An Application no Continuum names: na with no evidence or the
		// Application itself (what the route answers, fault ""); a Continuum
		// or another Application as evidence fails, so each conjunct of the
		// self test is held by one fault (kind, name, namespace).
		"ungovernedfail":     `Application/web/site: no Continuum names it, continuity-healthy reports "fail" with the evidence &{Kind:Application Namespace:web Name:site}, want na with none or the Application itself`,
		"ungovernedabsent":   "",
		"ungovernedevidence": `Application/web/site: no Continuum names it, continuity-healthy reports "na" with the evidence &{Kind:Continuum Namespace:web Name:site}, want na with none or the Application itself`,
		"otherevidence":      `Application/web/site: no Continuum names it, continuity-healthy reports "na" with the evidence &{Kind:Application Namespace:web Name:other}, want na with none or the Application itself`,
		"othernsevidence":    `Application/web/site: no Continuum names it, continuity-healthy reports "na" with the evidence &{Kind:Application Namespace:dr Name:site}, want na with none or the Application itself`,
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			srv := httptest.NewServer(continuityAPI(fault))
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(continuityID, StateExpectedFail)}},
				[]Check{continuityCheck{kubectl: continuityKube(fault)}}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
		})
	}
}

// TestContinuityRuleCCombinations is the suite's own rule C over every phase
// the CRD allows, no phase, and both values of converged, written out by hand
// and not read from the API. Every status names the desired Primary, equal
// to the committed one, as the controller writes it. Cells the rule does not
// state are marked refuse: the controller never writes them together, and
// the rule still gives them a result the API must equal.
func TestContinuityRuleCCombinations(t *testing.T) {
	for _, c := range []struct {
		phase     string
		converged bool
		want      string
		refuse    string // why the rule does not state the cell ("" when it does)
	}{
		{"Healthy", true, "pass", ""},
		{"Healthy", false, "warn", "Healthy is written only with an outcome Converged; converged needs the committed Primary to be the desired one"},
		{"Degraded", false, "fail", ""},
		{"Degraded", true, "fail", "the controller writes converged only with Healthy"},
		{"Failed", false, "fail", ""},
		{"Failed", true, "fail", "the controller writes converged only with Healthy"},
		{"Pending", false, "warn", ""},
		{"Pending", true, "warn", "the controller writes converged only with Healthy"},
		{"Transitioning", false, "warn", ""},
		{"Transitioning", true, "warn", "the controller writes converged only with Healthy"},
		{"Unknown", false, "warn", ""},
		{"Unknown", true, "warn", "the controller writes converged only with Healthy"},
		{"", false, "warn", "a Continuum the controller has not reached yet"},
		{"", true, "warn", "a Continuum the controller has not reached yet"},
	} {
		status := map[string]any{"converged": c.converged, "primaryRegion": "region-a", "desiredPrimaryRegion": "region-a"}
		if c.phase != "" {
			status["phase"] = c.phase
		}
		if got := ruleC(kube.Object{"status": status}); got != c.want {
			t.Errorf("phase %q converged %v: rule C gives %s, want %s", c.phase, c.converged, got, c.want)
		}
		if c.refuse != "" {
			t.Logf("refuse cell phase %q converged %v -> %s (%s)", c.phase, c.converged, c.want, c.refuse)
		}
	}
	if got := ruleC(kube.Object{"status": map[string]any{"phase": "Healthy", "converged": "true", "desiredPrimaryRegion": "region-a"}}); got != "warn" {
		t.Errorf("converged as a string: rule C gives %s, want warn (only a boolean true converges)", got)
	}
	// Healthy and converged true, but the status names no desired Primary:
	// the row does not converge whether the spec names one or not. A rule
	// that reads status.converged alone gives pass here.
	for _, spec := range []map[string]any{{"desiredPrimaryRegion": "region-a"}, {}} {
		o := kube.Object{"spec": spec, "status": map[string]any{"phase": "Healthy", "converged": true, "primaryRegion": "region-a"}}
		if got := ruleC(o); got != "warn" {
			t.Errorf("Healthy, converged true, no desired Primary in the status, spec %v: rule C gives %s, want warn", spec, got)
		}
	}
}

// TestContinuumPrimaries: the desired Primary is the status's; the spec's
// only when the status names none, and then the Continuum does not converge.
// A reader that takes the spec first fails the first case; one that drops
// the fallback fails the second.
func TestContinuumPrimaries(t *testing.T) {
	for _, c := range []struct {
		spec, status       map[string]any
		committed, desired string
		converged          bool
	}{
		{map[string]any{"desiredPrimaryRegion": "region-a"}, map[string]any{"primaryRegion": "region-b", "desiredPrimaryRegion": "region-b", "converged": true}, "region-b", "region-b", true},
		{map[string]any{"desiredPrimaryRegion": "region-a"}, map[string]any{"primaryRegion": "region-b", "converged": true}, "region-b", "region-a", false},
		{map[string]any{}, map[string]any{"converged": true}, "", "", false},
	} {
		committed, desired, converged := continuumPrimaries(kube.Object{"spec": c.spec, "status": c.status})
		if committed != c.committed || desired != c.desired || converged != c.converged {
			t.Errorf("spec %v status %v: %q %q %v, want %q %q %v", c.spec, c.status, committed, desired, converged, c.committed, c.desired, c.converged)
		}
	}
}

// TestContinuumApplication: the ref is "<namespace>/<name>" or a bare name in
// the Continuum's own namespace; an empty or malformed ref names nothing.
func TestContinuumApplication(t *testing.T) {
	for ref, want := range map[string]string{
		"":            "",
		"   ":         "",
		"acme/shop":   "acme/shop",
		" acme/shop ": "acme/shop",
		"shop":        "home/shop",
		"/shop":       "",
		"acme/":       "",
		"a/b/c":       "",
	} {
		o := kube.Object{"metadata": map[string]any{"namespace": "home", "name": "c"}, "spec": map[string]any{"applicationRef": ref}}
		got := ""
		if ns, name, ok := continuumApplication(o); ok {
			got = ns + "/" + name
		}
		if got != want {
			t.Errorf("ref %q names %q, want %q", ref, got, want)
		}
	}
}
