// Package routes serves the image catalogue of the virtual machines (INF-250).
//
// The catalogue is the JSON document of key machine-images.auto.tfvars.json
// of ConfigMap catalyst-infra/machine-images, the variable file every
// VirtualMachine Workspace reads (schema
// infra/providers/_contract/machine-images.schema.json). Its source is Git:
// the file clusters/<fqdn>/regions/<region-id>/platform/machine-ops/machine-images.yaml
// of the fleet repository, the same in every region, which each region's
// Flux applies. Nothing is written to the cluster.
//
//   - GET /api/v1/sovereign/machine-images (any signed-in user) answers
//     {"images":[{"name","osFamily","osVersion","arch","defaultUser",
//     "implementations","inUseBy"}]} read from the region files, with their
//     blob SHA as ETag. The regions that hold the file must hold the same
//     blob (409 regions-differ otherwise); a region without it gets it at
//     the next write.
//   - PUT /api/v1/sovereign/machine-images/{name} (a sovereign-admin) sets
//     one entry; the body is the entry as the catalogue holds it
//     (refs, os_family, os_version, arch, default_user).
//   - DELETE /api/v1/sovereign/machine-images/{name} (a sovereign-admin)
//     removes one entry.
//
// A write validates the whole new catalogue against the schema, refuses to
// change the refs or the operating system of an image a VirtualMachine names
// (or to delete it) or when the synced region clusters are fewer than the
// region folders (503 not-counted), and commits the new file into every region folder in
// one commit, on the condition that every region's file is still the one
// read, absent included (and the request's If-Match, when sent). It answers 202
// {"commit","paths"}.
package routes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// FleetRepo is the fleet repository of contract C4.
var FleetRepo = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main"}

const (
	// Module is the region-folder module that holds the catalogue.
	Module = "machine-ops"
	// File is the catalogue's file inside a region folder.
	File = "platform/" + Module + "/machine-images.yaml"
	// ConfigMapName, Namespace and DataKey name the object every
	// VirtualMachine Workspace reads.
	ConfigMapName = "machine-images"
	Namespace     = "catalyst-infra"
	DataKey       = "machine-images.auto.tfvars.json"

	substituteAnnotation = "kustomize.toolkit.fluxcd.io/substitute"
	maxBody              = 64 << 10
	maxSummary           = 72
)

// Images serves the catalogue routes. With Git nil (the commit library is
// not configured) every route answers 503 git-not-configured.
type Images struct {
	Log  *slog.Logger
	Git  gitwrite.Writer
	FQDN string // this Sovereign's FQDN, the folder clusters/<fqdn>/
	// Machines counts the VirtualMachines of every region cluster by the
	// image they name (spec.image), for the region folders a request reads
	// or writes. It returns an error when any cluster cannot be read, and a
	// notCounted error when the folders are not all counted: the routes then
	// refuse rather than count zero.
	Machines func(regions []string) (map[string]int, error)
}

// machinesRefusal is the answer to a failed count: 503 not-counted when a
// region folder has no counted cluster, 503 machines-unavailable otherwise.
func machinesRefusal(err error, what string) refusal {
	var nc notCounted
	if errors.As(err, &nc) {
		return refusal{http.StatusServiceUnavailable, "not-counted", what + ": " + err.Error()}
	}
	return refusal{http.StatusServiceUnavailable, "machines-unavailable", what + ": " + err.Error()}
}

// entry is one image of the catalogue.
type entry struct {
	Refs        map[string]string `json:"refs"`
	OSFamily    string            `json:"os_family"`
	OSVersion   string            `json:"os_version"`
	Arch        string            `json:"arch"`
	DefaultUser string            `json:"default_user"`
}

// Image is one image of the GET answer.
type Image struct {
	Name            string   `json:"name"`
	OSFamily        string   `json:"osFamily"`
	OSVersion       string   `json:"osVersion"`
	Arch            string   `json:"arch"`
	DefaultUser     string   `json:"defaultUser"`
	Implementations []string `json:"implementations"`
	InUseBy         int      `json:"inUseBy"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, code int, errCode, detail string) {
	writeJSON(w, code, map[string]string{"error": errCode, "detail": detail})
}

// gitRefuse answers a failed call of the commit library.
func gitRefuse(w http.ResponseWriter, what string, err error) {
	switch {
	case gitwrite.IsConflict(err):
		refuse(w, http.StatusConflict, "conflict", what+": the catalogue changed since it was read; read it again and send the request again")
	case errors.Is(err, gitwrite.ErrUnavailable):
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", what+": "+err.Error())
	default:
		refuse(w, http.StatusInternalServerError, "git-failed", what+": "+err.Error())
	}
}

// signedIn returns the claims of a session with an e-mail address, or answers 401.
func signedIn(w http.ResponseWriter, r *http.Request) (*auth.Claims, bool) {
	c := auth.ClaimsFromContext(r.Context())
	if c == nil || strings.TrimSpace(c.Email) == "" {
		refuse(w, http.StatusUnauthorized, "unauthorized", "a session with an e-mail address is required")
		return nil, false
	}
	return c, true
}

// admin returns the claims of a sovereign-admin session, or answers 401 or 403.
func admin(w http.ResponseWriter, r *http.Request) (*auth.Claims, bool) {
	c, ok := signedIn(w, r)
	if ok && !decisions.Approver(c) {
		refuse(w, http.StatusForbidden, "forbidden", "the image catalogue is changed by a sovereign-admin of tier admin or owner")
		return nil, false
	}
	return c, ok
}

// state is the catalogue as the region files hold it: every region that
// holds the file holds the same blob.
type state struct {
	regions []string
	scope   gitwrite.Scope
	doc     map[string]any    // the catalogue document; {"machine_images":{}} when no region holds the file
	data    string            // the document text of the file, "" when absent
	raw     []byte            // the file, nil when absent
	sha     string            // the file's blob SHA, gitwrite.AbsentSHA when no region holds it
	shas    map[string]string // the blob SHA read per region, gitwrite.AbsentSHA where the file is absent
	before  any               // the entry of the image named before the change, nil when absent
}

// regionFile is the catalogue's file in the folder of one region.
func regionFile(fqdn, region string) string {
	return "clusters/" + fqdn + "/regions/" + region + "/" + File
}

// refusal is an answer a step of a write gives instead of going on; code 0 goes on.
type refusal struct {
	code          int
	errCode, text string
}

// read reads the catalogue's file of every region. The regions that hold it
// must hold the same blob, or it answers 409 regions-differ; a region
// without it gets it at the next write. It answers the request and returns
// false when it cannot; no region holding the file is answered 503
// catalogue-missing when missingOK is false.
func (i *Images) read(w http.ResponseWriter, r *http.Request, missingOK bool) (*state, bool) {
	if i.Git == nil {
		refuse(w, http.StatusServiceUnavailable, "git-not-configured", "the commit library is not configured on this API")
		return nil, false
	}
	regions, err := gitwrite.Regions(r.Context(), i.Git, FleetRepo, i.FQDN)
	if err != nil {
		gitRefuse(w, "list the regions", err)
		return nil, false
	}
	if len(regions) == 0 {
		refuse(w, http.StatusServiceUnavailable, "catalogue-missing", "the fleet repository holds no region folder of "+i.FQDN)
		return nil, false
	}
	s := &state{regions: regions, scope: gitwrite.RegionPlatform(i.FQDN, []string{Module}, regions), sha: gitwrite.AbsentSHA, shas: map[string]string{}}
	from := "" // the first region file that holds the catalogue
	for _, id := range regions {
		path := regionFile(i.FQDN, id)
		raw, sha, err := i.Git.Read(r.Context(), s.scope, FleetRepo, path)
		switch {
		case errors.Is(err, gitwrite.ErrNotFound):
			s.shas[id] = gitwrite.AbsentSHA
			continue
		case err != nil:
			gitRefuse(w, "read "+path, err)
			return nil, false
		}
		s.shas[id] = sha
		if from == "" {
			from, s.raw, s.sha = path, raw, sha
		} else if sha != s.sha {
			refuse(w, http.StatusConflict, "regions-differ", from+" and "+path+" hold different catalogues; make the region files the same in Git first")
			return nil, false
		}
	}
	if from == "" {
		if !missingOK {
			refuse(w, http.StatusServiceUnavailable, "catalogue-missing", "the image catalogue is not created yet: no region folder of "+i.FQDN+" holds "+File)
			return nil, false
		}
		s.doc = map[string]any{"machine_images": map[string]any{}}
		return s, true
	}
	if s.data, s.doc, err = parseFile(s.raw); err != nil {
		refuse(w, http.StatusConflict, "bad-document", from+": "+err.Error())
		return nil, false
	}
	return s, true
}

// parseFile returns the document text and the document of the catalogue's file.
func parseFile(raw []byte) (string, map[string]any, error) {
	var cm struct {
		APIVersion string                `json:"apiVersion"`
		Kind       string                `json:"kind"`
		Metadata   struct{ Name string } `json:"metadata"`
		Data       map[string]string     `json:"data"`
	}
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		return "", nil, fmt.Errorf("not YAML: %w", err)
	}
	if cm.APIVersion != "v1" || cm.Kind != "ConfigMap" || cm.Metadata.Name != ConfigMapName {
		return "", nil, errors.New("not the ConfigMap " + ConfigMapName)
	}
	data, ok := cm.Data[DataKey]
	if !ok {
		return "", nil, errors.New("no data key " + DataKey)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(data), &doc); err != nil || doc == nil {
		return "", nil, fmt.Errorf("data key %s is not a JSON object: %v", DataKey, err)
	}
	return data, doc, nil
}

// entries decodes the images of a document the schema accepted.
func entries(doc map[string]any) (map[string]entry, error) {
	var c struct {
		MachineImages map[string]entry `json:"machine_images"`
	}
	return c.MachineImages, recode(doc, &c)
}

// recode decodes a decoded JSON value into out.
func recode(v, out any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// sameSystem reports whether two entries boot the same images of the same
// operating system; an entry that does not decode is never the same.
func sameSystem(a, b any) bool {
	var x, y entry
	if recode(a, &x) != nil || recode(b, &y) != nil {
		return false
	}
	return maps.Equal(x.Refs, y.Refs) && x.OSFamily == y.OSFamily && x.OSVersion == y.OSVersion
}

// Get handles GET /api/v1/sovereign/machine-images.
func (i *Images) Get(w http.ResponseWriter, r *http.Request) {
	if _, ok := signedIn(w, r); !ok {
		return
	}
	s, ok := i.read(w, r, false)
	if !ok {
		return
	}
	if err := validate(s.doc); err != nil {
		refuse(w, http.StatusConflict, "bad-document", "the catalogue in Git does not match its schema: "+err.Error())
		return
	}
	images, err := entries(s.doc)
	if err != nil {
		refuse(w, http.StatusConflict, "bad-document", err.Error())
		return
	}
	counts, ok := i.counts(w, s.regions)
	if !ok {
		return
	}
	out := make([]Image, 0, len(images))
	for name, e := range images {
		impl := make([]string, 0, len(e.Refs))
		for k := range e.Refs {
			impl = append(impl, k)
		}
		sort.Strings(impl)
		out = append(out, Image{Name: name, OSFamily: e.OSFamily, OSVersion: e.OSVersion, Arch: e.Arch, DefaultUser: e.DefaultUser, Implementations: impl, InUseBy: counts[name]})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	w.Header().Set("ETag", `"`+s.sha+`"`)
	writeJSON(w, http.StatusOK, map[string]any{"images": out})
}

// counts returns the VirtualMachines by image, or answers 503.
func (i *Images) counts(w http.ResponseWriter, regions []string) (map[string]int, bool) {
	if i.Machines == nil {
		refuse(w, http.StatusServiceUnavailable, "machines-unavailable", "the VirtualMachines of the region clusters cannot be read on this API")
		return nil, false
	}
	counts, err := i.Machines(regions)
	if err != nil {
		no := machinesRefusal(err, "the VirtualMachines that name an image cannot be counted")
		refuse(w, no.code, no.errCode, no.text)
		return nil, false
	}
	return counts, true
}

// Put handles PUT /api/v1/sovereign/machine-images/{name}.
func (i *Images) Put(w http.ResponseWriter, r *http.Request) {
	claims, ok := admin(w, r)
	if !ok {
		return
	}
	var body any
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if err := dec.Decode(&body); err != nil {
		refuse(w, http.StatusBadRequest, "bad-request", "the body is one catalogue entry as JSON: "+err.Error())
		return
	}
	if _, err := dec.Token(); err != io.EOF {
		refuse(w, http.StatusBadRequest, "bad-request", "the body holds more than one JSON value")
		return
	}
	i.write(w, r, claims, func(_ *state, name string, images map[string]any) refusal {
		images[name] = body
		return refusal{}
	}, func(s *state, name string) refusal {
		images, _ := s.doc["machine_images"].(map[string]any)
		if s.before == nil || sameSystem(s.before, images[name]) {
			return refusal{}
		}
		return i.inUse(s.regions, name, "its refs or its operating system cannot change")
	})
}

// Delete handles DELETE /api/v1/sovereign/machine-images/{name}.
func (i *Images) Delete(w http.ResponseWriter, r *http.Request) {
	claims, ok := admin(w, r)
	if !ok {
		return
	}
	i.write(w, r, claims, func(s *state, name string, images map[string]any) refusal {
		if s.before == nil {
			return refusal{http.StatusNotFound, "image-not-found", "the catalogue holds no image " + name}
		}
		delete(images, name)
		return refusal{}
	}, func(s *state, name string) refusal {
		return i.inUse(s.regions, name, "it cannot be deleted")
	})
}

// inUse refuses when a VirtualMachine names the image, and when that cannot
// be known for every region folder the write commits into.
func (i *Images) inUse(regions []string, name, what string) refusal {
	if i.Machines == nil {
		return refusal{http.StatusServiceUnavailable, "machines-unavailable", "the VirtualMachines of the region clusters cannot be read on this API"}
	}
	counts, err := i.Machines(regions)
	if err != nil {
		return machinesRefusal(err, "the VirtualMachines that name image "+name+" cannot be counted")
	}
	if n := counts[name]; n > 0 {
		return refusal{http.StatusConflict, "image-in-use", fmt.Sprintf("%d VirtualMachine(s) name image %s: %s", n, name, what)}
	}
	return refusal{}
}

// write reads the catalogue, lets edit change the images of its document,
// validates the new document, lets guard refuse it, and commits it into
// every region folder.
func (i *Images) write(w http.ResponseWriter, r *http.Request, claims *auth.Claims, edit func(s *state, name string, images map[string]any) refusal, guard func(s *state, name string) refusal) {
	name := chi.URLParam(r, "name")
	s, ok := i.read(w, r, true)
	if !ok {
		return
	}
	if want := ifMatch(r); want != "" && want != s.sha {
		refuse(w, http.StatusConflict, "conflict", fmt.Sprintf("If-Match %q is not the catalogue's current version %q; read it again", want, s.sha))
		return
	}
	images, ok := s.doc["machine_images"].(map[string]any)
	if !ok {
		refuse(w, http.StatusConflict, "bad-document", "the catalogue in Git holds no object machine_images")
		return
	}
	s.before = images[name]
	if no := edit(s, name, images); no.code != 0 {
		refuse(w, no.code, no.errCode, no.text)
		return
	}
	if err := validate(s.doc); err != nil {
		refuse(w, http.StatusUnprocessableEntity, "schema-invalid", "the new catalogue does not match its schema: "+err.Error())
		return
	}
	if no := guard(s, name); no.code != 0 {
		refuse(w, no.code, no.errCode, no.text)
		return
	}
	verb := "set "
	if r.Method == http.MethodDelete {
		verb = "delete "
	}
	c := gitwrite.Change{Scope: s.scope, Repo: FleetRepo, Summary: summary("machine-images: " + verb + name), ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI}
	c.Author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	content, err := manifest(s, c.ChangeID)
	if err != nil {
		refuse(w, http.StatusInternalServerError, "render-failed", err.Error())
		return
	}
	// Each region's copy is conditional on that region's file still being
	// the one read (absent included), so no region is overwritten unseen.
	// gitwrite.WriteAllRegions conditions the first region's copy only.
	paths := make([]string, 0, len(s.regions))
	for _, id := range s.regions {
		path := regionFile(i.FQDN, id)
		c.Files = append(c.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: content, IfMatch: s.shas[id]})
		paths = append(paths, path)
	}
	res, err := i.Git.Commit(r.Context(), c)
	if err != nil {
		gitRefuse(w, "commit", err)
		return
	}
	if i.Log != nil {
		i.Log.Info("image catalogue changed by commit", "image", name, "method", r.Method, "regions", s.regions, "commit", res.Commit, "committed", res.Committed)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"commit": res.Commit, "paths": paths})
}

// ifMatch is the version the request names, without quotes and weak prefix.
func ifMatch(r *http.Request) string {
	v := strings.TrimSpace(r.Header.Get("If-Match"))
	v = strings.TrimPrefix(v, "W/")
	return strings.Trim(v, `"`)
}

// summary cuts a commit summary to the library's 72 characters.
func summary(s string) string {
	if len(s) > maxSummary {
		return s[:maxSummary-3] + "..."
	}
	return s
}

// manifest renders the catalogue's file: the ConfigMap Flux applies. When
// the document text is unchanged, the file read is kept as it is, so the
// commit library makes no commit for a region that holds it.
func manifest(s *state, changeID string) ([]byte, error) {
	text, err := json.MarshalIndent(s.doc, "", "  ")
	if err != nil {
		return nil, err
	}
	data := string(text) + "\n"
	if s.raw != nil && data == s.data {
		return s.raw, nil
	}
	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":        ConfigMapName,
			"namespace":   Namespace,
			"labels":      map[string]string{intent.ManagedByLabel: intent.ManagedByValue},
			"annotations": map[string]string{intent.ChangeIDAnnotation: changeID, substituteAnnotation: "disabled"},
		},
		"data": map[string]string{DataKey: data},
	}
	return yaml.Marshal(cm)
}

var compiled *jsonschema.Schema

func init() {
	c := jsonschema.NewCompiler()
	c.Draft = jsonschema.Draft2020
	if err := c.AddResource("file:///machine-images.schema.json", strings.NewReader(Schema)); err != nil {
		panic("machine-images schema: " + err.Error())
	}
	compiled = c.MustCompile("file:///machine-images.schema.json")
}

// validate checks a catalogue document against Schema and returns the first
// failure, by instance location, as a sentence.
func validate(doc map[string]any) error {
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	err = compiled.Validate(v)
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return err
	}
	for len(ve.Causes) > 0 {
		sort.SliceStable(ve.Causes, func(a, b int) bool { return ve.Causes[a].InstanceLocation < ve.Causes[b].InstanceLocation })
		ve = ve.Causes[0]
	}
	where := ve.InstanceLocation
	if where == "" {
		where = "/"
	}
	return fmt.Errorf("%s: %s", where, ve.Message)
}

// Schema is a byte copy of infra/providers/_contract/machine-images.schema.json,
// which an embed cannot reach from this module; TestSchemaCopy holds the two equal.
const Schema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "urn:openova:catalyst:machine-images:v1alpha1",
  "title": "MachineImages",
  "description": "The image catalogue of a namespace: the document of key machine-images.auto.tfvars.json of ConfigMap machine-images, a variable file of every VirtualMachine Workspace (clusters/_template/providers/<pack>/compositions/virtualmachine-native.yaml). It sets the variable machine_images of each pack's module day2/virtualmachine, whose type is the object below: a missing field fails the plan, so every field is required. A VirtualMachine's spec.image is a key of machine_images; the machine boots machine_images[image].refs[implementation]. Readers: TestMachineImagesSchema and TestMachineImagesModules (INF-230).",
  "type": "object",
  "additionalProperties": false,
  "required": ["machine_images"],
  "properties": {
    "machine_images": {
      "type": "object",
      "description": "Image name to its entry. A name is what a VirtualMachine's spec.image holds, so it has that field's length bound and pattern.",
      "propertyNames": {"maxLength": 63, "pattern": "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$"},
      "additionalProperties": {"$ref": "#/$defs/image"}
    }
  },
  "$defs": {
    "image": {
      "type": "object",
      "additionalProperties": false,
      "required": ["refs", "os_family", "os_version", "arch", "default_user"],
      "properties": {
        "refs": {
          "type": "object",
          "minProperties": 1,
          "description": "Implementation (the key a Composition passes as the module's variable implementation, such as native) to the image reference that implementation boots: an image identifier of the cloud, or of the container engine on the local pack.",
          "propertyNames": {"maxLength": 63, "pattern": "^[a-z][a-z0-9-]*$"},
          "additionalProperties": {"type": "string", "minLength": 1}
        },
        "os_family": {"type": "string", "minLength": 1, "description": "Operating system family, such as ubuntu."},
        "os_version": {"type": "string", "minLength": 1, "description": "Operating system version, such as 24.04."},
        "arch": {"type": "string", "minLength": 1, "description": "Processor architecture, such as x86_64."},
        "default_user": {"type": "string", "minLength": 1, "description": "The user cloud-init creates on first boot, such as ubuntu."}
      }
    }
  }
}
`
