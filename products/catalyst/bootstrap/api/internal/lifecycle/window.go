// Maintenance window on the base Workspace (SOV-740).
//
// The base Workspace (opentofu.m.upbound.io Workspace
// catalyst-infra/sovereign-base, label compose.openova.io/workspace-class:
// base) only observes: its managementPolicies are exactly [Observe], so
// Crossplane plans the bootstrap module and changes nothing (contract C6). It
// may apply only while a maintenance window is declared.
//
// POST /api/v1/sovereign/infrastructure/base/window with the body
// {"until": "<RFC 3339 time>", "inputs": {"<variable>": <value>, ...}}
// declares one: in the file
// clusters/<fqdn>/regions/<region-id>/platform/root/workspace-sovereign-base.yaml
// of every region that holds one, the managementPolicies become
// [Observe, Create, Update, LateInitialize] and the annotation
// catalyst.openova.io/maintenance-window-until carries the end, at most eight
// hours ahead. Delete is never among them: deleting the object then destroys
// no cloud resource. Opening again moves the end.
//
// inputs is optional. Each variable it names takes the value given, of the
// JSON type it has, in the file platform/root/sovereign-base-inputs.yaml of
// the same regions (the ConfigMap catalyst-infra/sovereign-base-inputs, data
// inputs.auto.tfvars.json), in the same commit. A variable that file does not
// hold is refused: the hand-over writes there only the module's variables
// that are neither sensitive nor named like a secret, so a sensitive one is
// never changed here. The one value of a request goes to every region, so a
// variable is changed only when its current value is equal in every region
// (null in each counts as equal); one whose value differs between regions,
// such as the region's own name, or that one region holds and another does
// not, is refused (400 per-region-input) and never
// made the same in two regions by accident. Which variables differ is read
// from the files at the request, never from a list of names.
//
// DELETE on the same path closes the window in every region with one open:
// the managementPolicies go back to [Observe] and the annotation goes, once
// the base Workspace of this API's own region reports Ready and Synced for its
// current generation, so its apply is never cut short. The API reads only its
// own cluster, so a peer region's apply is not waited for.
//
// Each request changes every file in one commit of the commit library
// (contract C4, scope RegionPlatform, module root); nothing is written to the
// cluster. The admission rule base-workspace-maintenance-window of the chart
// bp-kyverno-policies refuses a managed base Workspace whose window is absent,
// past, or more than eight hours ahead.
//
// Both need a session of tier owner (see SovereignOwner) and answer 202
// {"commit","paths"}; 400 {"error","field"} for a refused end or input; 409
// when no region holds the base Workspace or its inputs file, no window is
// open, a Workspace is not ready, or a file changed since it was read (the
// caller sends again); 503
// when the repository cannot be reached or the commit library is not
// configured.
package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

const (
	// BaseWorkspaceFile is the base Workspace inside a region folder, the
	// file the hand-over commits (sovereign-ops pivot).
	BaseWorkspaceFile = "platform/root/workspace-sovereign-base.yaml"
	// BaseInputsFile is the base Workspace's plain inputs inside a region
	// folder, committed by the hand-over beside BaseWorkspaceFile.
	BaseInputsFile = "platform/root/sovereign-base-inputs.yaml"
	// WindowAnnotation holds the end of the maintenance window, RFC 3339 UTC.
	WindowAnnotation = "catalyst.openova.io/maintenance-window-until"
	// MaxWindow is the longest window the route and the admission rule allow.
	MaxWindow = 8 * time.Hour

	maxWindowBody = 64 << 10
	inputsKey     = "inputs.auto.tfvars.json"
)

// observePolicies is the base Workspace outside a window; windowPolicies
// inside one. Without Delete, deleting the object destroys no cloud resource.
var (
	observePolicies = []string{"Observe"}
	windowPolicies  = []string{"Observe", "Create", "Update", "LateInitialize"}
)

// WindowRoute serves POST and DELETE /api/v1/sovereign/infrastructure/base/window.
// With Git nil (the commit library is not configured) a request that passes
// its own checks is answered 503.
type WindowRoute struct {
	Log  *slog.Logger
	Git  gitwrite.Writer
	FQDN string           // this Sovereign's FQDN, the folder clusters/<fqdn>/
	Now  func() time.Time // the clock the end is checked against
	// Ready reads the base Workspace of this API's own region as its cluster
	// holds it: the region, and true when an apply is not in progress, or why
	// not. An error is not known, and Close refuses it.
	Ready func(ctx context.Context) (region string, ready bool, why string, err error)
}

// baseFile is one region's base Workspace document as read, with its inputs
// file when the request changes inputs.
type baseFile struct {
	region, path, sha string
	doc               map[string]interface{}
	inputs            *inputsFile
}

// inputsFile is one region's inputs file as read, its variables changed.
type inputsFile struct {
	path, sha string
	doc       map[string]interface{}
	vars      map[string]json.RawMessage
}

// Open handles POST /api/v1/sovereign/infrastructure/base/window.
func (wr *WindowRoute) Open(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if !SovereignOwner(claims) {
		kitKeyRefuse(w, http.StatusForbidden, "forbidden", "", "a maintenance window is declared by a session of tier owner")
		return
	}
	var req struct {
		Until  string                     `json:"until"`
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWindowBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-body", "", err.Error())
		return
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-body", "", "the body is one JSON object and nothing after it")
		return
	}
	t, err := time.Parse(time.RFC3339, req.Until)
	if err != nil {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-until", "until", "until is an RFC 3339 time")
		return
	}
	until := t.UTC().Truncate(time.Second)
	now := wr.Now()
	if !until.After(now) || until.Sub(now) > MaxWindow {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-until", "until", fmt.Sprintf("until is after now and at most %s ahead", MaxWindow))
		return
	}
	end := until.Format(time.RFC3339)
	files, scope, ok := wr.bases(r.Context(), w)
	if !ok {
		return
	}
	summary := "base-window: open until " + end
	if len(req.Inputs) > 0 {
		names := make([]string, 0, len(req.Inputs))
		for k := range req.Inputs {
			names = append(names, k)
		}
		sort.Strings(names)
		if !wr.withInputs(r.Context(), w, scope, files, names, req.Inputs) {
			return
		}
		summary += ", inputs " + strings.Join(names, ", ")
	}
	wr.commit(r.Context(), w, claims, scope, files, summary, windowPolicies, end)
}

// withInputs reads the inputs file of each region in files (bases holds at
// least one) and sets in it the inputs named, in the order of names. A
// variable is set only when its current value is the same in every region:
// one value written to every region never makes two regions the same by
// accident. On a refusal it answers it and returns false, and no file is set.
func (wr *WindowRoute) withInputs(ctx context.Context, w http.ResponseWriter, scope gitwrite.Scope, files []baseFile, names []string, inputs map[string]json.RawMessage) bool {
	read := make([]*inputsFile, len(files))
	for i := range files {
		region := files[i].region
		path := "clusters/" + wr.FQDN + "/regions/" + region + "/" + BaseInputsFile
		content, sha, err := wr.Git.Read(ctx, scope, FleetRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			kitKeyRefuse(w, http.StatusConflict, "no-inputs", "", "region "+region+" holds the base Workspace but not "+BaseInputsFile)
			return false
		} else if err != nil {
			gitRefuse(w, "read "+path, err)
			return false
		}
		doc, vars, err := readBaseInputs(content)
		if err != nil {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", path+": "+err.Error())
			return false
		}
		read[i] = &inputsFile{path: path, sha: sha, doc: doc, vars: vars}
	}
	for _, k := range names {
		old, held := read[0].vars[k]
		for i := 1; i < len(read); i++ {
			v, has := read[i].vars[k]
			if has != held || (has && !sameValue(v, old)) {
				kitKeyRefuse(w, http.StatusBadRequest, "per-region-input", "inputs", k+" differs per region ("+files[0].region+" and "+files[i].region+
					"); a variable whose value differs between regions is not changed through this route")
				return false
			}
		}
		if !held {
			kitKeyRefuse(w, http.StatusBadRequest, "bad-input", "inputs", k+" is not a variable of "+BaseInputsFile+"; only those change here, never a sensitive one")
			return false
		}
		if was, is := jsonKind(old), jsonKind(inputs[k]); was != "null" && is != was {
			kitKeyRefuse(w, http.StatusBadRequest, "bad-input", "inputs", k+" is a "+was+", not a "+is)
			return false
		}
	}
	for i, in := range read {
		for _, k := range names {
			in.vars[k] = inputs[k]
		}
		files[i].inputs = in
	}
	return true
}

// sameValue reports whether two JSON values are equal as values, whatever
// their spacing or the order of an object's keys. Numbers compare as
// written, never rounded (3 and 3.0 differ, and are refused rather than made
// the same); a value that is not JSON equals nothing.
func sameValue(a, b json.RawMessage) bool {
	x, okA := jsonValue(a)
	y, okB := jsonValue(b)
	return okA && okB && reflect.DeepEqual(x, y)
}

// jsonValue decodes one JSON value, its numbers kept as written.
func jsonValue(raw json.RawMessage) (interface{}, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

// Close handles DELETE /api/v1/sovereign/infrastructure/base/window.
func (wr *WindowRoute) Close(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if !SovereignOwner(claims) {
		kitKeyRefuse(w, http.StatusForbidden, "forbidden", "", "a maintenance window is closed by a session of tier owner")
		return
	}
	files, scope, ok := wr.bases(r.Context(), w)
	if !ok {
		return
	}
	open := []baseFile{}
	for _, f := range files {
		if windowOpen(f.doc) {
			open = append(open, f)
		}
	}
	if len(open) == 0 {
		kitKeyRefuse(w, http.StatusConflict, "no-window", "", "no region's base Workspace has a maintenance window open")
		return
	}
	if wr.Ready == nil {
		kitKeyRefuse(w, http.StatusConflict, "ready-unknown", "", "this region's base Workspace cannot be read on this API")
		return
	}
	region, ready, why, err := wr.Ready(r.Context())
	if err != nil {
		kitKeyRefuse(w, http.StatusConflict, "ready-unknown", "", "this region's base Workspace: "+err.Error())
		return
	}
	if !ready {
		kitKeyRefuse(w, http.StatusConflict, "not-ready", "", "region "+region+": the base Workspace is not ready, "+why+"; close the window when its apply is done")
		return
	}
	wr.commit(r.Context(), w, claims, scope, open, "base-window: close", observePolicies, "")
}

// bases reads the base Workspace of every region that holds one. On a
// refusal it answers it and returns false.
func (wr *WindowRoute) bases(ctx context.Context, w http.ResponseWriter) ([]baseFile, gitwrite.Scope, bool) {
	if wr.Git == nil {
		kitKeyRefuse(w, http.StatusServiceUnavailable, "git-not-configured", "", "the commit library is not configured on this API")
		return nil, gitwrite.Scope{}, false
	}
	regions, err := gitwrite.Regions(ctx, wr.Git, FleetRepo, wr.FQDN)
	if err != nil {
		gitRefuse(w, "list the regions", err)
		return nil, gitwrite.Scope{}, false
	}
	if len(regions) == 0 {
		kitKeyRefuse(w, http.StatusConflict, "no-region", "", "the repository holds no region folder of "+wr.FQDN)
		return nil, gitwrite.Scope{}, false
	}
	scope := gitwrite.RegionPlatform(wr.FQDN, []string{"root"}, regions)
	files := []baseFile{}
	for _, id := range regions {
		path := "clusters/" + wr.FQDN + "/regions/" + id + "/" + BaseWorkspaceFile
		content, sha, err := wr.Git.Read(ctx, scope, FleetRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue
		} else if err != nil {
			gitRefuse(w, "read "+path, err)
			return nil, gitwrite.Scope{}, false
		}
		doc, err := readBaseWorkspace(content)
		if err != nil {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", path+": "+err.Error())
			return nil, gitwrite.Scope{}, false
		}
		files = append(files, baseFile{region: id, path: path, sha: sha, doc: doc})
	}
	if len(files) == 0 {
		kitKeyRefuse(w, http.StatusConflict, "no-base-workspace", "", "no region of "+wr.FQDN+" holds "+BaseWorkspaceFile+": the hand-over has not committed it")
		return nil, gitwrite.Scope{}, false
	}
	return files, scope, true
}

// commit sets policies and the end (none when empty) in each file and
// commits them in one change.
func (wr *WindowRoute) commit(ctx context.Context, w http.ResponseWriter, claims *auth.Claims, scope gitwrite.Scope, files []baseFile, summary string, policies []string, end string) {
	change := gitwrite.Change{Scope: scope, Repo: FleetRepo, Summary: summary, ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI}
	if claims.Email != "" {
		change.Author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	}
	paths := []string{}
	for _, f := range files {
		out, err := setWindow(f.doc, policies, end, change.ChangeID)
		if err != nil {
			kitKeyRefuse(w, http.StatusInternalServerError, "bad-document", "", f.path+": "+err.Error())
			return
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: f.path, Op: gitwrite.OpUpsert, Content: out, IfMatch: f.sha})
		paths = append(paths, f.path)
		if f.inputs == nil {
			continue
		}
		if out, err = setInputs(f.inputs, change.ChangeID); err != nil {
			kitKeyRefuse(w, http.StatusInternalServerError, "bad-document", "", f.inputs.path+": "+err.Error())
			return
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: f.inputs.path, Op: gitwrite.OpUpsert, Content: out, IfMatch: f.inputs.sha})
		paths = append(paths, f.inputs.path)
	}
	res, err := wr.Git.Commit(ctx, change)
	if err != nil {
		gitRefuse(w, "commit", err)
		return
	}
	if wr.Log != nil {
		wr.Log.Info("base workspace window by commit", "summary", summary, "paths", paths, "commit", res.Commit, "committed", res.Committed)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"commit": res.Commit, "paths": paths})
}

// readBaseWorkspace parses a document that must be the base Workspace
// catalyst-infra/sovereign-base of class base.
func readBaseWorkspace(content []byte) (map[string]interface{}, error) {
	var o map[string]interface{}
	if err := yaml.Unmarshal(content, &o); err != nil || o == nil {
		return nil, errors.New("not one YAML object")
	}
	meta, _ := o["metadata"].(map[string]interface{})
	labels, _ := meta["labels"].(map[string]interface{})
	if o["apiVersion"] != "opentofu.m.upbound.io/v1beta1" || o["kind"] != "Workspace" || meta["name"] != "sovereign-base" ||
		meta["namespace"] != "catalyst-infra" || labels["compose.openova.io/workspace-class"] != "base" {
		return nil, errors.New("not the base Workspace catalyst-infra/sovereign-base")
	}
	if _, ok := o["spec"].(map[string]interface{}); !ok {
		return nil, errors.New("the base Workspace has no spec")
	}
	return o, nil
}

// readBaseInputs parses a document that must be the ConfigMap
// catalyst-infra/sovereign-base-inputs, and the JSON object of its inputs.
func readBaseInputs(content []byte) (map[string]interface{}, map[string]json.RawMessage, error) {
	var o map[string]interface{}
	if err := yaml.Unmarshal(content, &o); err != nil || o == nil {
		return nil, nil, errors.New("not one YAML object")
	}
	meta, _ := o["metadata"].(map[string]interface{})
	if o["apiVersion"] != "v1" || o["kind"] != "ConfigMap" || meta["name"] != "sovereign-base-inputs" || meta["namespace"] != "catalyst-infra" {
		return nil, nil, errors.New("not the ConfigMap catalyst-infra/sovereign-base-inputs")
	}
	data, _ := o["data"].(map[string]interface{})
	raw, _ := data[inputsKey].(string)
	var vars map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &vars); err != nil || vars == nil {
		return nil, nil, errors.New("its data " + inputsKey + " is not a JSON object")
	}
	return o, vars, nil
}

// setInputs returns the inputs document with its variables as changed and
// the annotation catalyst.openova.io/change-id set to changeID. Its doc is
// one readBaseInputs accepted, so its metadata and data are objects.
func setInputs(in *inputsFile, changeID string) ([]byte, error) {
	raw, err := json.Marshal(in.vars)
	if err != nil {
		return nil, err
	}
	data, _ := in.doc["data"].(map[string]interface{})
	data[inputsKey] = string(raw)
	meta, _ := in.doc["metadata"].(map[string]interface{})
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
	}
	annotations["catalyst.openova.io/change-id"] = changeID
	meta["annotations"] = annotations
	return yaml.Marshal(in.doc)
}

// jsonKind names the JSON type of a valid JSON value.
func jsonKind(v json.RawMessage) string {
	v = bytes.TrimSpace(v)
	if len(v) == 0 {
		return "nothing"
	}
	switch v[0] {
	case '"':
		return "string"
	case '{':
		return "object"
	case '[':
		return "list"
	case 't', 'f':
		return "bool"
	case 'n':
		return "null"
	}
	return "number"
}

// windowOpen reports whether a base Workspace document may apply or carries
// a window end: anything but exactly [Observe] without the annotation.
func windowOpen(doc map[string]interface{}) bool {
	spec, _ := doc["spec"].(map[string]interface{})
	pol, _ := spec["managementPolicies"].([]interface{})
	meta, _ := doc["metadata"].(map[string]interface{})
	annotations, _ := meta["annotations"].(map[string]interface{})
	_, end := annotations[WindowAnnotation]
	return end || len(pol) != 1 || pol[0] != "Observe"
}

// setWindow returns the document with its managementPolicies set to
// policies, the window annotation set to end or removed when end is empty,
// and the annotation catalyst.openova.io/change-id set to changeID. doc is
// one readBaseWorkspace accepted, so its spec and metadata are objects.
func setWindow(doc map[string]interface{}, policies []string, end, changeID string) ([]byte, error) {
	spec, _ := doc["spec"].(map[string]interface{})
	list := make([]interface{}, len(policies))
	for i, p := range policies {
		list[i] = p
	}
	spec["managementPolicies"] = list
	meta, _ := doc["metadata"].(map[string]interface{})
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
	}
	delete(annotations, WindowAnnotation)
	if end != "" {
		annotations[WindowAnnotation] = end
	}
	annotations["catalyst.openova.io/change-id"] = changeID
	meta["annotations"] = annotations
	return yaml.Marshal(doc)
}

// BaseReady reads the base Workspace as the cluster holds it (an
// unstructured object): ready when its conditions Ready and Synced are both
// True and neither names a generation older than the object's. Otherwise it
// says why.
func BaseReady(obj map[string]interface{}) (bool, string) {
	meta, _ := obj["metadata"].(map[string]interface{})
	gen, hasGen := wholeNumber(meta["generation"])
	status, _ := obj["status"].(map[string]interface{})
	conditions, _ := status["conditions"].([]interface{})
	for _, want := range []string{"Ready", "Synced"} {
		var cond map[string]interface{}
		for _, c := range conditions {
			if m, _ := c.(map[string]interface{}); m["type"] == want {
				cond = m
				break
			}
		}
		if cond == nil {
			return false, "condition " + want + " is not reported"
		}
		if seen, ok := wholeNumber(cond["observedGeneration"]); ok && hasGen && seen != gen {
			return false, fmt.Sprintf("condition %s is of generation %d, the object is at %d", want, seen, gen)
		}
		if cond["status"] != "True" {
			reason, _ := cond["reason"].(string)
			return false, fmt.Sprintf("condition %s is %v (%s)", want, cond["status"], reason)
		}
	}
	return true, ""
}

// wholeNumber reads an integer of an unstructured object.
func wholeNumber(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), n == float64(int64(n))
	}
	return 0, false
}
