package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G04, scores equal their recomputation (CMP-045). The check applies
// the seed of CMP-G01 in the first region, the region the API runs in, and
// recomputes the numbers of the posture routes from the region's own model,
// read with kubectl, and the rows the routes return:
//
//  1. The model default of the first region is read: the weight of each check
//     (its own, or its severity's), its axis and whether it is mandatory; the
//     group of each axis; the weight of each group in model order; the
//     mandatory cap; the namespaces each check is exempt in.
//  2. The stream is open and the Sovereign posture names the cluster the
//     routes read.
//  3. The seed is applied.
//  4. After a frame, the subject route of the seed returns one finding row per
//     check of the model, no check twice, and some row pass, fail or warn;
//     rule 2 over the rows with the model's weights equals the seed's score.
//  5. The posture of the Sovereign and of the seed's namespace lists every
//     axis of the model once; an axis of type checks has the value
//     floor(100 num / den), or none when den is 0; overall is not null and
//     equals rule 4 over the axis values with the model's group weights.
//  6. The findings route lists a finding of result exempt, and each such
//     finding lies in a namespace the model exempts for its check.
//  7. The subjects route, read page by page, lists the seed, and no subject
//     with score 100 and no pass.
//  8. The namespace of the seed is deleted.
//
// It makes no request on a timer: while it waits it only reads the stream.
const compliancePostureID = "CMP-G04"

type compliancePostureCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for a frame
}

func init() {
	RegisterCheck(compliancePostureCheck{kubectl: kube.Region.Run, wait: complianceWait})
}

func (compliancePostureCheck) ID() string { return compliancePostureID }

// postureModel is what the check reads of the region's model.
type postureModel struct {
	checks   map[string]postureModelCheck
	axes     map[string]string // axis id: its type
	groupOf  map[string]string // axis id: its group
	groups   []postureGroup    // in model order
	capValue int
	capTypes map[string]bool
	exempt   map[string]map[string]bool // namespace: the checks exempt in it; "*" for every check
}

type postureModelCheck struct {
	weight    int
	mandatory bool
}

type postureGroup struct {
	id     string
	weight int
}

func (m postureModel) exempts(namespace, check string) bool {
	return m.exempt[namespace]["*"] || m.exempt[namespace][check]
}

// readPostureModel reads the object default of the region's model.
func (c compliancePostureCheck) readPostureModel(ctx context.Context, r kube.Region) (postureModel, error) {
	out, err := c.kubectl(r, ctx, nil, "get", modelResource, modelObject, "-o", "json")
	if err != nil {
		return postureModel{}, fmt.Errorf("%s: %s %s: %w", r.ID, modelResource, modelObject, err)
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return postureModel{}, fmt.Errorf("%s: %s %s: %w", r.ID, modelResource, modelObject, err)
	}
	m := postureModel{checks: map[string]postureModelCheck{}, axes: map[string]string{}, groupOf: map[string]string{},
		capTypes: map[string]bool{}, exempt: map[string]map[string]bool{}}
	for _, chk := range o.Objects("spec", "checks") {
		w, ok := chk.Get("weight").(float64)
		if !ok {
			w, ok = o.Get("spec", "severityWeights", chk.Str("severity")).(float64)
		}
		if !ok {
			return m, fmt.Errorf("the check %s has no weight and its severity %q has none", chk.Str("id"), chk.Str("severity"))
		}
		mandatory, _ := chk.Get("mandatory").(bool)
		m.checks[chk.Str("id")] = postureModelCheck{weight: int(w), mandatory: mandatory}
	}
	for _, a := range o.Objects("spec", "axes") {
		m.axes[a.Str("id")], m.groupOf[a.Str("id")] = a.Str("type"), a.Str("group")
	}
	for _, g := range o.Objects("spec", "groups") {
		m.groups = append(m.groups, postureGroup{id: g.Str("id"), weight: g.Int("weight")})
	}
	m.capValue = o.Int("spec", "mandatoryCap", "value")
	types, _ := o.Get("spec", "mandatoryCap", "environmentTypes").([]any)
	for _, t := range types {
		m.capTypes[fmt.Sprint(t)] = true
	}
	for _, e := range o.Objects("spec", "exemptions") {
		ids, _ := e.Get("checks").([]any)
		if m.exempt[e.Str("namespace")] == nil {
			m.exempt[e.Str("namespace")] = map[string]bool{}
		}
		for _, id := range ids {
			m.exempt[e.Str("namespace")][fmt.Sprint(id)] = true
		}
	}
	if len(m.checks) == 0 || len(m.groups) == 0 {
		return m, fmt.Errorf("nothing was measured: the model of %s holds %d checks and %d groups", r.ID, len(m.checks), len(m.groups))
	}
	return m, nil
}

// The rows of the posture routes the check reads.
type postureSubject struct {
	Cluster, Namespace, Kind, Name string
}

type postureFinding struct {
	Check   string         `json:"check"`
	Result  string         `json:"result"`
	Subject postureSubject `json:"subject"`
}

type postureSubjectRow struct {
	Subject     postureSubject `json:"subject"`
	Environment string         `json:"environment"`
	Score       *int           `json:"score"`
	Counts      struct {
		Pass int `json:"pass"`
	} `json:"counts"`
}

type postureAxis struct {
	ID    string `json:"id"`
	Value *int   `json:"value"`
	Num   int    `json:"num"`
	Den   int    `json:"den"`
}

type posturePosture struct {
	Cluster string        `json:"cluster"`
	Overall *int          `json:"overall"`
	Axes    []postureAxis `json:"axes"`
}

// ruleTwo is the score of a subject from its rows: floor(100 num / den) over
// the weights of the rows pass (num and den), fail and warn (den); at most
// the cap when a mandatory check fails in an environment type of the cap.
func (m postureModel) ruleTwo(environment string, rows []postureFinding) *int {
	num, den, mandatoryFails := 0, 0, false
	for _, r := range rows {
		c := m.checks[r.Check]
		switch r.Result {
		case "pass":
			num, den = num+c.weight, den+c.weight
		case "fail", "warn":
			den += c.weight
		}
		mandatoryFails = mandatoryFails || c.mandatory && r.Result == "fail"
	}
	if den == 0 {
		return nil
	}
	v := 100 * num / den
	if envType := environment[strings.LastIndex(environment, "-")+1:]; mandatoryFails && environment != "" && m.capTypes[envType] {
		v = min(v, m.capValue)
	}
	return &v
}

// ruleFour is the overall of a posture from its axis values: the mean of the
// values of each group, weighted by the group's weight, rounded; nil when no
// group has a value.
func (m postureModel) ruleFour(p posturePosture) *int {
	values := map[string][]int{}
	for _, a := range p.Axes {
		if a.Value != nil {
			values[m.groupOf[a.ID]] = append(values[m.groupOf[a.ID]], *a.Value)
		}
	}
	sum, weights := 0.0, 0
	for _, g := range m.groups {
		if vals := values[g.id]; len(vals) > 0 {
			total := 0
			for _, v := range vals {
				total += v
			}
			sum += float64(g.weight) * float64(total) / float64(len(vals))
			weights += g.weight
		}
	}
	if weights == 0 {
		return nil
	}
	v := int(math.Round(sum / float64(weights)))
	return &v
}

func show(p *int) string {
	if p == nil {
		return "null"
	}
	return fmt.Sprint(*p)
}

// samePosture checks one posture against the model: its axes, their values
// and its overall.
func (m postureModel) samePosture(p posturePosture) error {
	seen := map[string]bool{}
	for _, a := range p.Axes {
		if _, known := m.axes[a.ID]; !known || seen[a.ID] {
			return fmt.Errorf("the axis %s is not an axis of the model, or is listed twice", a.ID)
		}
		seen[a.ID] = true
		if m.axes[a.ID] != "checks" {
			continue
		}
		var want *int
		if a.Den > 0 {
			v := 100 * a.Num / a.Den
			want = &v
		}
		if show(a.Value) != show(want) {
			return fmt.Errorf("the axis %s has the value %s with num %d and den %d; floor(100 num / den) is %s", a.ID, show(a.Value), a.Num, a.Den, show(want))
		}
	}
	if len(seen) != len(m.axes) {
		return fmt.Errorf("the posture lists %d axes, the model has %d", len(seen), len(m.axes))
	}
	if want := m.ruleFour(p); p.Overall == nil || show(p.Overall) != show(want) {
		return fmt.Errorf("overall is %s; rule 4 over the axis values gives %s", show(p.Overall), show(want))
	}
	return nil
}

// seedDetail reads the subject route of the seed. found is false while the
// route answers 404: the API has no finding of the seed yet.
func seedDetail(ctx context.Context, c *api.Client, base, cluster, ns string) (found bool, row postureSubjectRow, rows []postureFinding, err error) {
	var body struct {
		Subject  postureSubjectRow `json:"subject"`
		Findings []postureFinding  `json:"findings"`
	}
	path := base + "/subjects/" + url.PathEscape(cluster) + "/" + url.PathEscape(ns) + "/Deployment/" + complianceSeed
	res, err := c.Get(ctx, path, &body)
	if res != nil && res.Status == http.StatusNotFound {
		return false, row, nil, nil
	}
	return err == nil, body.Subject, body.Findings, err
}

func (c compliancePostureCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	ns := "cmp-gate-" + strings.ToLower(NewRunID(time.Now()))
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	var m postureModel
	var frames <-chan string
	var cluster string

	if !checkStep(rec, compliancePostureID, 1, "the model "+modelObject+" of region "+region.ID+" is read", func(ev Evidence) error {
		m, err = c.readPostureModel(ctx, region)
		ev["checks"], ev["groups"] = len(m.checks), len(m.groups)
		return err
	}) {
		return nil
	}
	if !checkStep(rec, compliancePostureID, 2, "the stream is open and the Sovereign posture names its cluster (GET .../compliance/stream and .../posture)", func(ev Evidence) error {
		if frames, err = openStream(streamCtx, cc.API, base+"/stream"); err != nil {
			return err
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
	created := false
	ok := checkStep(rec, compliancePostureID, 3, "the seed "+complianceSeed+" is applied in region "+region.ID, func(ev Evidence) error {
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
	ok = ok && checkStep(rec, compliancePostureID, 4, "the seed has one finding row per check of the model, and its score is rule 2 over them", func(ev Evidence) error {
		n, err := onFrames(frames, c.wait, true, func(string) (bool, string, error) {
			found, row, rows, err := seedDetail(ctx, cc.API, base, cluster, ns)
			if err != nil || !found {
				return false, "the subject route answers 404 for the seed", err
			}
			seen := map[string]bool{}
			for _, r := range rows {
				if _, known := m.checks[r.Check]; !known || seen[r.Check] {
					return false, "", fmt.Errorf("the seed's row of check %s is of no check of the model, or a second row of it", r.Check)
				}
				seen[r.Check] = true
			}
			want := m.ruleTwo(row.Environment, rows)
			ev["rows"], ev["score"], ev["recomputed"] = len(rows), show(row.Score), show(want)
			switch {
			case len(rows) != len(m.checks):
				return false, "", fmt.Errorf("the seed has %d finding rows, the model %d checks", len(rows), len(m.checks))
			case want == nil:
				return false, "no row of the seed is pass, fail or warn yet", nil
			case show(row.Score) != show(want):
				return false, "", fmt.Errorf("the seed's score is %s; rule 2 over its rows gives %s", show(row.Score), show(want))
			}
			return true, "", nil
		})
		ev["frames_read"] = n
		return err
	})
	ok = ok && checkStep(rec, compliancePostureID, 5, "overall is rule 4 over the axes, for the Sovereign and the seed's namespace", func(ev Evidence) error {
		for _, q := range []string{"", "?scope=namespace&scopeId=" + url.QueryEscape(cluster+"/"+ns)} {
			var p posturePosture
			if _, err := cc.API.Get(ctx, base+"/posture"+q, &p); err != nil {
				return err
			}
			ev["overall"+q] = show(p.Overall)
			if err := m.samePosture(p); err != nil {
				return fmt.Errorf("GET %s/posture%s: %w", base, q, err)
			}
		}
		return nil
	})
	ok = ok && checkStep(rec, compliancePostureID, 6, "a subject in a namespace the model exempts has result exempt", func(ev Evidence) error {
		var page struct {
			Items []postureFinding `json:"items"`
		}
		if _, err := cc.API.Get(ctx, base+"/findings?result=exempt&limit=500", &page); err != nil {
			return err
		}
		ev["exempt_rows"] = len(page.Items)
		if len(page.Items) == 0 {
			return errors.New("no finding has the result exempt")
		}
		for _, f := range page.Items {
			if f.Result != "exempt" {
				return fmt.Errorf("asked for result exempt, the route lists the finding %s of %s/%s with result %s", f.Check, f.Subject.Namespace, f.Subject.Name, f.Result)
			}
			if !m.exempts(f.Subject.Namespace, f.Check) {
				return fmt.Errorf("the finding %s of %s/%s is exempt, but the model does not exempt the namespace %s for it", f.Check, f.Subject.Namespace, f.Subject.Name, f.Subject.Namespace)
			}
		}
		ev["first_exempt"] = page.Items[0].Subject.Namespace + "/" + page.Items[0].Check
		return nil
	})
	if ok {
		checkStep(rec, compliancePostureID, 7, "no subject has score 100 with no pass, on every page of the subjects route", func(ev Evidence) error {
			subjects, seed, cursor := 0, false, ""
			for pages := 0; ; pages++ {
				if pages == 100 {
					return errors.New("the subjects route gave more than 100 pages of 500")
				}
				var page struct {
					Items      []postureSubjectRow `json:"items"`
					NextCursor string              `json:"nextCursor"`
				}
				if _, err := cc.API.Get(ctx, base+"/subjects?sort=name&limit=500&cursor="+url.QueryEscape(cursor), &page); err != nil {
					return err
				}
				for _, s := range page.Items {
					subjects++
					seed = seed || s.Subject.Namespace == ns && s.Subject.Name == complianceSeed
					if s.Score != nil && *s.Score == 100 && s.Counts.Pass == 0 {
						return fmt.Errorf("the subject %s %s/%s has score 100 and no pass", s.Subject.Kind, s.Subject.Namespace, s.Subject.Name)
					}
				}
				if cursor = page.NextCursor; cursor == "" {
					break
				}
			}
			ev["subjects"] = subjects
			if !seed {
				return fmt.Errorf("the %d subjects listed do not hold the seed", subjects)
			}
			return nil
		})
	}
	if created {
		checkStep(rec, compliancePostureID, 8, "the namespace of the seed is deleted", func(Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
			return err
		})
	}
	return nil
}
