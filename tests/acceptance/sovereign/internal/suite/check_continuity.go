package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G18, continuity equals the Continuum object (CMP-113, rule C).
// Read-only, in the first region, the region the API runs in:
//
//  1. The model default names the check continuity-healthy.
//  2. The Continuums (continuums.dr.openova.io) and the Applications
//     (applications.apps.openova.io) of the region are read with kubectl. A
//     region with no Continuum fails the step: nothing would be measured.
//  3. The resilience route (R14, view continuity) lists every Continuum
//     read, once, and each row equals its object: the Application its
//     spec.applicationRef names, its group (status.transition.group, else
//     its own namespace/name), its regions, the committed Primary
//     (status.primaryRegion), the desired Primary (status.desiredPrimaryRegion;
//     spec.desiredPrimaryRegion only when the status names none), the phase,
//     converged (status.converged, false when the status names no desired
//     Primary), the lease holder and the transition (id, from, to, startedAt,
//     lossMode, outcome). Its result equals rule C recomputed here: pass when
//     the phase is Healthy and the Continuum converged, fail when the phase
//     is Degraded or Failed, warn otherwise; its sentence names the Continuum
//     and its phase. The summary read the Continuum kind and counts the
//     Continuums, the groups, the groups every member of which passes and
//     those a member of which fails.
//  4. For every Application, continuity-healthy on the subject route reports
//     the worst result of rule C over the Continuums that name it (fail, then
//     warn, then pass; ties by namespace and name), with that Continuum as
//     its evidence; na when no Continuum names it, with no evidence or the
//     Application itself as the evidence (the subject route names the
//     subject when the evaluator gives none), never another object. A region
//     where no Continuum names an Application fails the step: nothing would
//     be measured.
//
// The status is read once by kubectl and once through the API. A controller
// that writes between the two reads fails the step, with both values in the
// sentence; the check does not read again, so a disagreement never becomes a
// pass by waiting.
const continuityID = "CMP-G18"

const (
	continuumResource = "continuums.dr.openova.io"
	continuityHealthy = "continuity-healthy"
)

type continuityCheck struct {
	kubectl kubectlFunc
}

func init() { RegisterCheck(continuityCheck{kubectl: kube.Region.Run}) }

func (continuityCheck) ID() string { return continuityID }

// continuumApplication returns the namespace and the name of the Application
// a Continuum's spec.applicationRef names, as the API reads it:
// "<namespace>/<name>", or a bare name in the Continuum's own namespace;
// false when the ref is empty or malformed.
func continuumApplication(o kube.Object) (namespace, name string, ok bool) {
	ref := strings.TrimSpace(o.Str("spec", "applicationRef"))
	if ref == "" {
		return "", "", false
	}
	if ns, n, cut := strings.Cut(ref, "/"); cut {
		if ns == "" || n == "" || strings.Contains(n, "/") {
			return "", "", false
		}
		return ns, n, true
	}
	return o.Namespace(), ref, true
}

// continuumPrimaries reads the Primaries of a Continuum as the API does: the
// committed one is status.primaryRegion; the desired one is
// status.desiredPrimaryRegion, and spec.desiredPrimaryRegion only when the
// status names none; converged is status.converged, and false whenever the
// status names no desired Primary (a desired Primary read from the spec is
// never converged on).
func continuumPrimaries(o kube.Object) (committed, desired string, converged bool) {
	committed, desired = o.Str("status", "primaryRegion"), o.Str("status", "desiredPrimaryRegion")
	stated := desired != ""
	if !stated {
		desired = o.Str("spec", "desiredPrimaryRegion")
	}
	converged, _ = o.Get("status", "converged").(bool)
	return committed, desired, converged && stated
}

// ruleC is the result of rule C on a Continuum's status.
func ruleC(o kube.Object) string {
	phase := o.Str("status", "phase")
	_, _, converged := continuumPrimaries(o)
	switch {
	case phase == "Healthy" && converged:
		return "pass"
	case phase == "Degraded" || phase == "Failed":
		return "fail"
	}
	return "warn"
}

// continuityRank orders the results of rule C: the worse, the higher.
func continuityRank(result string) int {
	switch result {
	case "fail":
		return 2
	case "warn":
		return 1
	}
	return 0
}

// continuumGroup is the transition group of a Continuum: the one its status
// states, else the Continuum alone.
func continuumGroup(o kube.Object) string {
	if g := o.Str("status", "transition", "group"); g != "" {
		return g
	}
	return o.Namespace() + "/" + o.Name()
}

// governing returns the Continuum whose rule C judges the Application
// ns/name: the worst of those that name it, ties by namespace and name; false
// when none names it.
func governing(continuums []kube.Object, ns, name string) (kube.Object, bool) {
	var pick kube.Object
	found := false
	for _, o := range continuums {
		if n, a, ok := continuumApplication(o); !ok || n != ns || a != name {
			continue
		}
		r, p := continuityRank(ruleC(o)), continuityRank(ruleC(pick))
		if !found || r > p || r == p && (o.Namespace() < pick.Namespace() || o.Namespace() == pick.Namespace() && o.Name() < pick.Name()) {
			pick, found = o, true
		}
	}
	return pick, found
}

// continuityGroups counts the groups of the Continuums, those every member of
// which passes rule C, and those a member of which fails it.
func continuityGroups(continuums []kube.Object) (groups, healthy, failing int) {
	worst := map[string]string{}
	for _, o := range continuums {
		g, r := continuumGroup(o), ruleC(o)
		if had, seen := worst[g]; !seen || continuityRank(r) > continuityRank(had) {
			worst[g] = r
		}
	}
	for _, r := range worst {
		groups++
		switch r {
		case "pass":
			healthy++
		case "fail":
			failing++
		}
	}
	return groups, healthy, failing
}

// continuityRowOf is a row of the view continuity of R14.
type continuityRowOf struct {
	Namespace            string   `json:"namespace"`
	Name                 string   `json:"name"`
	Application          string   `json:"application"`
	Group                string   `json:"group"`
	Regions              []string `json:"regions"`
	PrimaryRegion        string   `json:"primaryRegion"`
	DesiredPrimaryRegion string   `json:"desiredPrimaryRegion"`
	Phase                string   `json:"phase"`
	Converged            bool     `json:"converged"`
	LeaseHolder          string   `json:"leaseHolder"`
	Transition           struct {
		ID        string `json:"id"`
		From      string `json:"from"`
		To        string `json:"to"`
		StartedAt string `json:"startedAt"`
		LossMode  bool   `json:"lossMode"` // a boolean, as the controller writes it
		Outcome   string `json:"outcome"`
	} `json:"transition"`
	Result  string `json:"result"`
	Message string `json:"message"`
}

// continuityView is the view continuity of R14.
type continuityView struct {
	Items   []continuityRowOf `json:"items"`
	Summary struct {
		Continuums       int       `json:"continuums"`
		Groups           int       `json:"groups"`
		GroupsHealthy    int       `json:"groupsHealthy"`
		GroupsFailing    int       `json:"groupsFailing"`
		ContinuityUnread *[]string `json:"continuityUnread"`
	} `json:"summary"`
}

// differs lists how a row of R14 differs from the Continuum it names; nil
// when it equals it.
func (row continuityRowOf) differs(o kube.Object) []string {
	var out []string
	field := func(name string, got, want any) {
		if fmt.Sprint(got) != fmt.Sprint(want) {
			out = append(out, fmt.Sprintf("%s %v, the object gives %v", name, got, want))
		}
	}
	app := ""
	if ns, name, ok := continuumApplication(o); ok {
		app = ns + "/" + name
	}
	committed, desired, converged := continuumPrimaries(o)
	field("application", row.Application, app)
	field("group", row.Group, continuumGroup(o))
	if regions := strs(o, "spec", "regions"); !slices.Equal(row.Regions, regions) {
		out = append(out, fmt.Sprintf("regions %v, the object gives %v", row.Regions, regions))
	}
	field("primaryRegion", row.PrimaryRegion, committed)
	field("desiredPrimaryRegion", row.DesiredPrimaryRegion, desired)
	field("phase", row.Phase, o.Str("status", "phase"))
	field("converged", row.Converged, converged)
	field("leaseHolder", row.LeaseHolder, o.Str("status", "leaseHolder"))
	tr := row.Transition
	for _, f := range []struct{ name, got string }{{"id", tr.ID}, {"from", tr.From}, {"to", tr.To},
		{"startedAt", tr.StartedAt}, {"outcome", tr.Outcome}} {
		field("transition."+f.name, f.got, o.Str("status", "transition", f.name))
	}
	field("transition.lossMode", tr.LossMode, o.Get("status", "transition", "lossMode") == true)
	field("result", row.Result, ruleC(o))
	says := " is " + o.Str("status", "phase")
	if o.Str("status", "phase") == "" {
		says = " states no phase"
	}
	if who := "the Continuum " + o.Namespace() + "/" + o.Name(); !strings.HasPrefix(row.Message, who+" ") || !strings.Contains(row.Message, says) {
		out = append(out, fmt.Sprintf("the sentence %q does not begin with %q and say %q", row.Message, who, strings.TrimSpace(says)))
	}
	return out
}

// continuityFinding is the row of continuity-healthy on a subject.
type continuityFinding struct {
	Check          string `json:"check"`
	ReportedResult string `json:"reportedResult"`
	Evidence       *struct {
		Kind      string `json:"kind"`
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	} `json:"evidence"`
}

// continuityOf reads continuity-healthy of an Application on the subject
// route; nil when the subject has no row of it.
func continuityOf(ctx context.Context, c *api.Client, base, cluster string, app kube.Object) (*continuityFinding, error) {
	var body struct {
		Findings []continuityFinding `json:"findings"`
	}
	p := base + "/subjects/" + url.PathEscape(cluster) + "/" + url.PathEscape(app.Namespace()) + "/Application/" + url.PathEscape(app.Name())
	res, err := c.Get(ctx, p, &body)
	if res != nil && res.Status == http.StatusNotFound {
		return nil, fmt.Errorf("GET %s: 404, the subject has no finding", p)
	}
	if err != nil {
		return nil, err
	}
	for i := range body.Findings {
		if body.Findings[i].Check == continuityHealthy {
			return &body.Findings[i], nil
		}
	}
	return nil, nil
}

// wrongContinuity says how an Application's row of continuity-healthy differs
// from the recomputation; "" when it equals it.
func wrongContinuity(key string, f *continuityFinding, continuums []kube.Object, ns, name string) string {
	if f == nil {
		return key + ": continuity-healthy is not among its findings"
	}
	pick, ok := governing(continuums, ns, name)
	if !ok {
		// The subject route names the subject itself as the evidence of a row
		// its evaluator gave none; any other object is wrong evidence.
		self := f.Evidence == nil || f.Evidence.Kind == "Application" && f.Evidence.Namespace == ns && f.Evidence.Name == name
		if f.ReportedResult != "na" || !self {
			return fmt.Sprintf("%s: no Continuum names it, continuity-healthy reports %q with the evidence %+v, want na with none or the Application itself", key, f.ReportedResult, f.Evidence)
		}
		return ""
	}
	want := ruleC(pick)
	if f.ReportedResult != want || f.Evidence == nil || f.Evidence.Kind != "Continuum" || f.Evidence.Namespace != pick.Namespace() || f.Evidence.Name != pick.Name() {
		return fmt.Sprintf("%s: continuity-healthy reports %q with the evidence %+v, the Continuum %s/%s gives %q", key, f.ReportedResult, f.Evidence, pick.Namespace(), pick.Name(), want)
	}
	return ""
}

func (c continuityCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	var continuums, apps []kube.Object
	var cluster string
	list := backupRecencyCheck{kubectl: c.kubectl}.list

	if !checkStep(rec, continuityID, 1, "the model "+modelObject+" of region "+region.ID+" names the check "+continuityHealthy, func(ev Evidence) error {
		m, err := (compliancePostureCheck{kubectl: c.kubectl}).readPostureModel(ctx, region)
		if err != nil {
			return err
		}
		if _, ok := m.checks[continuityHealthy]; !ok {
			return fmt.Errorf("the model of %s has no check %s", region.ID, continuityHealthy)
		}
		ev["checks"] = len(m.checks)
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, continuityID, 2, "the Continuums and the Applications of region "+region.ID+" are read (kubectl get)", func(ev Evidence) error {
		if continuums, err = list(ctx, region, continuumResource); err != nil {
			return err
		}
		if apps, err = list(ctx, region, appResource); err != nil {
			return err
		}
		ev["continuums"], ev["applications"] = len(continuums), len(apps)
		if len(continuums) == 0 {
			return fmt.Errorf("nothing was measured: region %s has no Continuum", region.ID)
		}
		var p posturePosture
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the Sovereign posture names no cluster")
		}
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, continuityID, 3, "the resilience route lists every Continuum once, each row equal to its object and judged by rule C, and counts the groups", func(ev Evidence) error {
		var v continuityView
		if _, err := cc.API.Get(ctx, base+"/resilience?view=continuity", &v); err != nil {
			return err
		}
		if v.Summary.ContinuityUnread == nil {
			return errors.New("the summary of the view continuity does not say which kinds it could not read")
		}
		if len(*v.Summary.ContinuityUnread) > 0 {
			return fmt.Errorf("the API could not read the kinds %v: no Continuum is judged", *v.Summary.ContinuityUnread)
		}
		rows := map[string][]continuityRowOf{}
		for _, row := range v.Items {
			rows[row.Namespace+"/"+row.Name] = append(rows[row.Namespace+"/"+row.Name], row)
		}
		var bad []string
		for _, o := range continuums {
			key := o.Namespace() + "/" + o.Name()
			got := rows[key]
			delete(rows, key)
			if len(got) != 1 {
				bad = append(bad, fmt.Sprintf("the Continuum %s, read with kubectl, is listed %d times", key, len(got)))
				continue
			}
			if d := got[0].differs(o); len(d) > 0 {
				bad = append(bad, "the Continuum "+key+": "+strings.Join(d, ", "))
			}
		}
		extra := make([]string, 0, len(rows))
		for key := range rows {
			extra = append(extra, key)
		}
		sort.Strings(extra)
		for _, key := range extra {
			bad = append(bad, "the row "+key+" names no Continuum read with kubectl")
		}
		groups, healthy, failing := continuityGroups(continuums)
		want := [4]int{len(continuums), groups, healthy, failing}
		if got := [4]int{v.Summary.Continuums, v.Summary.Groups, v.Summary.GroupsHealthy, v.Summary.GroupsFailing}; got != want {
			bad = append(bad, fmt.Sprintf("the summary counts continuums, groups, healthy and failing groups %v, the objects give %v", got, want))
		}
		ev["rows"], ev["groups"], ev["groupsHealthy"], ev["groupsFailing"] = len(v.Items), groups, healthy, failing
		if len(bad) > 0 {
			return fmt.Errorf("the view continuity differs from the Continuums: %s", strings.Join(bad, "; "))
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, continuityID, 4, "for every Application, continuity-healthy on the subject route is rule C on the worst Continuum that names it, or na when none does", func(ev Evidence) error {
		var bad []string
		governed := 0
		for _, app := range apps {
			key := "Application/" + app.Namespace() + "/" + app.Name()
			f, err := continuityOf(ctx, cc.API, base, cluster, app)
			if err != nil {
				return err
			}
			if _, ok := governing(continuums, app.Namespace(), app.Name()); ok {
				governed++
			}
			if why := wrongContinuity(key, f, continuums, app.Namespace(), app.Name()); why != "" {
				bad = append(bad, why)
			}
		}
		ev["applications"], ev["governed"] = len(apps), governed
		if len(bad) > 0 {
			return fmt.Errorf("continuity-healthy differs from the recomputation for %d of %d Applications: %s", len(bad), len(apps), strings.Join(bad, "; "))
		}
		if governed == 0 {
			return fmt.Errorf("nothing was measured: no Continuum of region %s names one of its %d Applications", region.ID, len(apps))
		}
		return nil
	})
	return nil
}
