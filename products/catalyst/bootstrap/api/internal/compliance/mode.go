package compliance

// Route R7 and the mode view of route R6 (CMP-072). The mode of a policy is
// intent in Git: the action of its block compliancePolicies.<valuesKey> in the
// policy values document, the same file in the policy folder of every region
// (policyfiles.go). Each region applies it as the ConfigMap ValuesConfigMap,
// which slot 27a reads through valuesFrom and whose watch label makes
// helm-controller upgrade the release when it changes: R7 commits the file and
// writes nothing to a cluster. The mode in force in a region is only ever the
// answer of that region's own engine, never the commit.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// The modes, and the states of a policy in one region.
const (
	ModeEnforce   = "enforce"
	ModeAudit     = "audit"
	ModeInForce   = "in-force"  // the region's engine carries the requested mode
	ModeRequested = "requested" // committed; the region's engine does not carry it yet
	ModeDefault   = "default"   // the document requests none: the chart's default is in force
	ModeNotKnown  = "not-known" // the engine's mode or the requested one is not known (the reasons)
	// MaxImpact is how many refused subjects of a region the impact list names.
	MaxImpact = 20
)

// ModeView is what route R6 adds to a policy.
type ModeView struct {
	ValuesKey       string       `json:"valuesKey"`
	Switchable      bool         `json:"switchable"`
	Requested       *string      `json:"requested"` // the mode the document requests; null: none, or not known (RequestedReason)
	RequestedReason string       `json:"requestedReason,omitempty"`
	ChangeID        string       `json:"changeId,omitempty"` // the change identifier of the document
	ETag            string       `json:"etag,omitempty"`     // the document's blob in the first region holding it: the If-Match of R7
	Regions         []ModeRegion `json:"regions"`
}

// ModeRegion is the policy in one region, each answer read from that region.
type ModeRegion struct {
	Region          string       `json:"region"`
	Mode            *string      `json:"mode"` // what the region's engine carries; null: ModeReason
	ModeReason      string       `json:"modeReason,omitempty"`
	State           string       `json:"state"`
	PendingChangeID string       `json:"pendingChangeId,omitempty"` // the change requested and not in force here
	Failing         *int         `json:"failing"`                   // subjects whose finding fails: refused on their next change under enforce; null: FailingReason
	FailingReason   string       `json:"failingReason,omitempty"`
	Subjects        []subjectRef `json:"subjects"` // the first MaxImpact of them
}

// Modes serves R7 and the view of R6. With Git nil a switch answers 503 and
// the requested mode is not known.
type Modes struct {
	Git    gitwrite.Writer
	FQDN   string
	Target func(r *http.Request) (Target, bool)
	May    func(*auth.Claims) bool // who may switch; nil: nobody
	Log    *slog.Logger
}

// Register registers R7.
func (m *Modes) Register(r chi.Router) { r.Put(BaseSovereign+"/policies/{name}/mode", m.put) }

// document is the values document of the first region by name that holds it.
type document struct {
	obj    *unstructured.Unstructured
	values map[string]any
	etag   string
}

func (m *Modes) document(ctx context.Context) (document, error) {
	if m.Git == nil || m.FQDN == "" {
		return document{}, errors.New("the commit library is not configured")
	}
	regions, err := Regions(ctx, m.Git, m.FQDN)
	if err != nil {
		return document{}, err
	}
	for _, r := range regions {
		b, sha, err := m.Git.Read(ctx, PolicyScope(m.FQDN, regions), FleetRepo, regionPolicyDir(m.FQDN, r)+ValuesFile)
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue
		} else if err != nil {
			return document{}, err
		}
		d := document{obj: &unstructured.Unstructured{}, values: map[string]any{}, etag: sha}
		if err = yaml.Unmarshal(b, &d.obj.Object); err == nil {
			s, _, _ := unstructured.NestedString(d.obj.Object, "data", ValuesKey)
			err = yaml.Unmarshal([]byte(s), &d.values)
		}
		if err != nil || d.obj.GetKind() != "ConfigMap" || d.values == nil {
			return document{}, errors.New("the values document of region " + r + " is not a ConfigMap with " + ValuesKey)
		}
		return d, nil
	}
	return document{values: map[string]any{}}, nil
}

// block is compliancePolicies.<key> of the values, made when make is set.
func (d document) block(key string, make bool) map[string]any {
	pol, _ := d.values["compliancePolicies"].(map[string]any)
	if pol == nil && make {
		pol = map[string]any{}
		d.values["compliancePolicies"] = pol
	}
	b, _ := pol[key].(map[string]any)
	if b == nil && make {
		b = map[string]any{}
		pol[key] = b
	}
	return b
}

// action is the mode the document requests for the key; "" for none.
func (d document) action(key string) string {
	a, _ := d.block(key, false)["action"].(string)
	if m := strings.ToLower(a); m == ModeEnforce || m == ModeAudit {
		return m
	}
	return ""
}

func (d document) changeID() string {
	if d.obj == nil {
		return ""
	}
	return d.obj.GetAnnotations()[intent.ChangeIDAnnotation]
}

// View is the mode view of R6 for the policies names: the requested mode read
// from Git once, and the answer of every region of the request.
func (m *Modes) View(r *http.Request, names []string) map[string]ModeView {
	t, ok := Target{}, m.Target != nil
	if ok {
		t, ok = m.Target(r)
	}
	if !ok || t.Model == nil {
		return nil
	}
	doc, docErr := m.document(r.Context())
	checks := map[string]Check{}
	if md := t.Model.Model(t.Cluster); md != nil {
		for _, c := range md.Checks {
			checks[c.ID] = c
		}
	}
	out := map[string]ModeView{}
	for _, name := range names {
		c := checks[name]
		v := ModeView{ValuesKey: c.ValuesKey, Switchable: c.Switchable && c.ValuesKey != "", ETag: doc.etag, Regions: []ModeRegion{}}
		requested := ""
		if docErr != nil {
			v.RequestedReason = "The requested mode is not known: " + docErr.Error()
		} else if requested = doc.action(c.ValuesKey); requested != "" && c.ValuesKey != "" {
			v.Requested, v.ChangeID = &requested, doc.changeID()
		}
		for _, region := range t.regions() {
			v.Regions = append(v.Regions, t.modeRegion(region, name, requested, docErr == nil, v.ChangeID))
		}
		out[name] = v
	}
	return out
}

// modeRegion is the policy in one region: the region's engine against the
// requested mode, and the impact list from the region's own findings.
func (t Target) modeRegion(region, name, requested string, known bool, changeID string) ModeRegion {
	row := ModeRegion{Region: region, State: ModeNotKnown, Subjects: []subjectRef{}}
	if t.ModesIn != nil {
		if mode, ok := t.ModesIn(region)[name]; ok {
			row.Mode = &mode
		}
	}
	switch {
	case row.Mode == nil:
		row.ModeReason = "No policy object named " + name + " is read from the engine of region " + region
	case !known:
	case requested == "":
		row.State = ModeDefault
	case *row.Mode == requested:
		row.State = ModeInForce
	default:
		row.State, row.PendingChangeID = ModeRequested, changeID
	}
	rm := t.Model
	if a := rm.Region(region); a.State != RegionDelivered {
		row.FailingReason = a.Reason
		return row
	}
	sync, held := rm.sync(region)
	if p := Producers[0].answer(rm.facts(Producers[0], region, sync, held), rm.now()); p.State != ProducerReporting && p.State != ProducerStale {
		row.FailingReason = p.Reason
		return row
	}
	n := 0
	for _, s := range rm.Subjects(region) {
		for _, res := range s.Results {
			if res.Check == name && res.Result == Fail {
				if n++; n <= MaxImpact {
					row.Subjects = append(row.Subjects, subjectRef(s.Subject.Key))
				}
			}
		}
	}
	row.Failing = &n
	return row
}

// readsValues reports whether a HelmRelease reads the policy values document
// through spec.valuesFrom: the release of slot 27a.
func readsValues(hr *unstructured.Unstructured) bool {
	from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
	for _, f := range from {
		if m, _ := f.(map[string]any); m["kind"] == "ConfigMap" && m["name"] == ValuesConfigMap {
			return true
		}
	}
	return false
}

// window reads the bootstrap window of each region from its cached
// HelmRelease in ValuesNamespace that reads the values document: open while
// compliancePolicies.bootstrapMode (default true) holds and sovereignConsume
// (default origin) is not local.
func (t Target) window() (open, unknown []string) {
	for _, region := range t.regions() {
		var hr *unstructured.Unstructured
		reason := ReasonNoStore
		if t.Model.store != nil {
			objs, _, err := t.Model.store.List(region, "helmrelease", labels.Everything())
			for _, o := range objs {
				if o.GetNamespace() == ValuesNamespace && readsValues(o) {
					hr = o
				}
			}
			reason = "the cache holds no HelmRelease that reads the ConfigMap " + ValuesConfigMap
			if err != nil {
				reason = "the HelmReleases are not read: " + err.Error()
			}
		}
		if hr == nil {
			unknown = append(unknown, "Region "+region+": "+reason)
			continue
		}
		boot, found, _ := unstructured.NestedBool(hr.Object, "spec", "values", "compliancePolicies", "bootstrapMode")
		consume, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "compliancePolicies", "sovereignConsume")
		if (boot || !found) && consume != "local" {
			open = append(open, region)
		}
	}
	return open, unknown
}

// refuse writes {"error": code, "detail": text}.
func refuse(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, map[string]string{"error": code, "detail": detail})
}

// R7 PUT /policies/{name}/mode {"mode": "enforce"|"audit"}, If-Match optional:
// one commit of the values document to every region, compare-and-swap on the
// document's blob; a document that already requests the mode is not committed.
func (m *Modes) put(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	var body struct {
		Mode string `json:"mode"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	switch {
	case claims == nil || strings.TrimSpace(claims.Email) == "":
		refuse(w, http.StatusUnauthorized, "unauthorized", "The session has ended; sign in again. Nothing was switched.")
		return
	case m.May == nil || !m.May(claims):
		refuse(w, http.StatusForbidden, "forbidden", "Only a sovereign-admin of tier admin or owner switches the mode of a policy; an Organization-scoped session never does.")
		return
	case dec.Decode(&body) != nil || (body.Mode != ModeEnforce && body.Mode != ModeAudit):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-parameter", "parameter": "mode", "detail": "a body {\"mode\": \"enforce\"} or {\"mode\": \"audit\"}"})
		return
	}
	t, ok := Target{}, m.Target != nil
	if ok {
		t, ok = m.Target(r)
	}
	if !ok || t.Model == nil {
		refuse(w, http.StatusServiceUnavailable, "not-wired", "the compliance aggregator is not wired")
		return
	}
	name := chi.URLParam(r, "name")
	md := t.Model.Model(t.Cluster)
	if md == nil {
		refuse(w, http.StatusServiceUnavailable, "model-not-loaded", ReasonModelNotLoaded)
		return
	}
	var c *Check
	for i := range md.Checks {
		if md.Checks[i].ID == name {
			c = &md.Checks[i]
		}
	}
	open, unknown := t.window()
	switch {
	case c == nil:
		refuse(w, http.StatusNotFound, "policy-not-found", "no check of the model has the id "+name)
	case !c.Switchable || c.ValuesKey == "":
		refuse(w, http.StatusConflict, "not-switchable", "the model marks the policy "+name+" as not switchable")
	case len(unknown) > 0:
		refuse(w, http.StatusServiceUnavailable, "window-not-known", "The bootstrap window is not known. "+strings.Join(unknown, "; "))
	case len(open) > 0:
		refuse(w, http.StatusConflict, "bootstrap-window", "The bootstrap window is open in region "+strings.Join(open, ", ")+": every policy stays in audit there until the hand-over.")
	case m.Git == nil || m.FQDN == "":
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", "the commit library is not configured")
	default:
		m.commit(w, r, claims, name, c.ValuesKey, body.Mode)
	}
}

// commit aligns the regions, reads the document and commits the new one.
func (m *Modes) commit(w http.ResponseWriter, r *http.Request, claims *auth.Claims, name, key, mode string) {
	ctx := r.Context()
	if _, err := EnsurePolicyFiles(ctx, m.Git, m.FQDN); err != nil && !gitwrite.IsConflict(err) {
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", err.Error())
		return
	}
	doc, err := m.document(ctx)
	ifMatch := strings.Trim(r.Header.Get("If-Match"), `"`)
	from := doc.action(key)
	if from == "" {
		from = ModeDefault
	}
	changeID := gitwrite.NewChangeID()
	var res gitwrite.Result
	switch {
	case err != nil:
	case ifMatch != "" && ifMatch != doc.etag:
		err = &gitwrite.ConflictError{Path: ValuesFile, Want: ifMatch, Current: doc.etag}
	case from == mode:
		writeJSON(w, http.StatusOK, map[string]any{"changeId": doc.changeID(), "noop": true, "policy": name, "from": from, "to": mode})
		return
	case doc.obj == nil:
		err = errors.New("no region holds " + ValuesFile + " after the alignment")
	default:
		doc.block(key, true)["action"] = map[string]string{ModeEnforce: "Enforce", ModeAudit: "Audit"}[mode]
		var b []byte
		if b, err = yaml.Marshal(doc.values); err == nil {
			doc.obj.Object["data"] = map[string]any{ValuesKey: string(b)}
			b, err = Serialize(doc.obj, changeID)
		}
		if err == nil {
			res, err = WriteAll(ctx, m.Git, m.FQDN, ValuesFile, b, doc.etag, gitwrite.Change{
				Summary: "Switch policy " + name + " to " + mode, ChangeID: changeID, Via: gitwrite.ViaAPI,
				Author:   gitwrite.Identity{Name: claims.Email, Email: claims.Email},
				Trailers: map[string]string{"Policy": name, "From": from, "To": mode}})
		}
	}
	switch {
	case gitwrite.IsConflict(err):
		refuse(w, http.StatusConflict, "conflict", "The policy values changed after they were read: another switch was committed first. Read the policies again.")
		return
	case errors.Is(err, gitwrite.ErrUnavailable), errors.Is(err, ErrNoRegion):
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", err.Error())
		return
	case err != nil:
		refuse(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	targets := []map[string]string{}
	for _, f := range res.Files {
		targets = append(targets, map[string]string{"apiVersion": "v1", "kind": "ConfigMap", "namespace": ValuesNamespace, "name": ValuesConfigMap, "path": f.Path, "op": string(gitwrite.OpUpsert)})
	}
	if m.Log != nil {
		m.Log.Info("compliance: policy mode switch committed", "policy", name, "from", from, "to", mode, "by", claims.Email, "commit", res.Commit)
	}
	w.Header().Set("Catalyst-Change-Id", changeID)
	if len(res.Files) > 0 {
		w.Header().Set("ETag", `"`+res.Files[0].BlobSHA+`"`)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"changeId": changeID, "commit": res.Commit, "noop": !res.Committed, "state": "committed",
		"repo": FleetRepo.Owner + "/" + FleetRepo.Name, "targets": targets, "policy": name, "from": from, "to": mode})
}
