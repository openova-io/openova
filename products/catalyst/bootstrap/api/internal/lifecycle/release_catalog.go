package lifecycle

// The act of a release move (FND-142). The version form of PUT
// /api/v1/sovereign/release writes, in the one commit that sets every region's
// RELEASE_VERSION, every moving region's platform/root/source-catalog.yaml: the
// OCIRepository flux-system/catalog that first boot wrote, with its tag set to
// the requested release, its url taken from that region's own document the way
// first boot takes it, its verify block as it is, and an annotation naming the
// release that ran before. Flux applies it; no Job and no program patches a
// Flux object. A move is refused unless a maintenance window is open now
// (windowsOpen), the last move converged everywhere, and each region's
// registry holds the release signed by that region's release key. A rollback
// goes back to the recorded previous release while the move has not converged.
//
// The GET of the release shows, per region, the committed tag, the
// catalogue's readiness with its reason, the kit's readiness with its applied
// revision, the running version and one of moving, applied or failed.

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	// CatalogFile is the OCIRepository flux-system/catalog of a region, under
	// its folder: the seed copies it from the live object first boot wrote.
	CatalogFile = "platform/root/source-catalog.yaml"
	// PreviousReleaseAnnotation names, on the catalogue, the release that ran
	// before the move; a rollback goes back to it and removes it.
	PreviousReleaseAnnotation = "catalyst.openova.io/previous-release"

	// catalogAPIPath and kitAPIPath are the catalogue and the Kustomization
	// that applies the kit, read from a region's cluster.
	catalogAPIPath = "/apis/source.toolkit.fluxcd.io/v1/namespaces/flux-system/ocirepositories/catalog"
	kitAPIPath     = "/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/flux-system/kustomizations/bootstrap-kit"

	phaseMoving  = "moving"
	phaseApplied = "applied"
	phaseFailed  = "failed"

	releaseKeyName = "RELEASE_PUBLIC_KEY_B64"
	catalogURLName = "CATALOG_URL"
)

// releaseOf is the release a kit of tag runs: a candidate's kit carries the
// version release-publish maps its id to, 1.<date>.<time without leading
// zeros>; a release's kit carries its own version.
func releaseOf(tag string) string {
	if !upstream.IsCandidateID(tag) {
		return tag
	}
	return "1." + tag[:8] + "." + cmp.Or(strings.TrimLeft(tag[9:15], "0"), "0")
}

// regionKitURL is the url of a region's kit as first boot computes it: CATALOG_URL
// when set, else the region's registry and release path.
func regionKitURL(data map[string]string) string {
	return cmp.Or(strings.TrimSpace(data[catalogURLName]),
		data["REGISTRY_SCHEME"]+"://"+data["REGISTRY_HOST"]+"/"+data["REGISTRY_PATH_RELEASE"]+"/catalyst-kit")
}

// splitKit is the scheme, host and repository of a kit url.
func splitKit(raw string) (scheme, host, repo string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", err
	}
	repo = strings.Trim(u.Path, "/")
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || repo == "" || u.RawQuery != "" {
		return "", "", "", fmt.Errorf("the kit url %q is not <http|https>://<host>/<repository>", raw)
	}
	return u.Scheme, u.Host, repo, nil
}

// regionMove is a region's documents as read for a move.
type regionMove struct {
	doc         regionDoc
	data        map[string]string
	catalogPath string
	catalog     []byte
	catalogSHA  string
	obj         map[string]any
	tag         string // the catalogue's committed tag
	moving      bool
	state       regionState // read from the region's cluster; empty when its document names no release
}

// readCatalog parses a region's catalogue and returns it with its tag.
func readCatalog(content []byte) (map[string]any, string, error) {
	var obj map[string]any
	if err := yaml.Unmarshal(content, &obj); err != nil {
		return nil, "", err
	}
	meta, _ := obj["metadata"].(map[string]any)
	spec, ok := obj["spec"].(map[string]any)
	if obj["apiVersion"] != "source.toolkit.fluxcd.io/v1" || obj["kind"] != "OCIRepository" || meta["name"] != "catalog" || meta["namespace"] != "flux-system" || !ok {
		return nil, "", errors.New("it is not the OCIRepository flux-system/catalog of source.toolkit.fluxcd.io/v1 with a spec")
	}
	ref, _ := spec["ref"].(map[string]any)
	tag, _ := ref["tag"].(string)
	return obj, tag, nil
}

// previousOf is the release the catalogue names as the one before its move.
func previousOf(obj map[string]any) string {
	meta, _ := obj["metadata"].(map[string]any)
	ann, _ := meta["annotations"].(map[string]any)
	p, _ := ann[PreviousReleaseAnnotation].(string)
	return p
}

// rewriteCatalog is the catalogue with its tag, its url from the region's kit
// url as first boot writes it, insecure only for http, the previous release
// annotation set (removed when previous is empty) and the change id; every
// other field, the verify block among them, stays.
func rewriteCatalog(obj map[string]any, tag, kit, previous, changeID string) ([]byte, error) {
	var out map[string]any
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	spec := out["spec"].(map[string]any)
	spec["ref"] = map[string]any{"tag": tag}
	spec["url"] = "oci://" + strings.TrimPrefix(strings.TrimPrefix(kit, "https://"), "http://")
	if strings.HasPrefix(kit, "http://") {
		spec["insecure"] = true
	} else {
		delete(spec, "insecure")
	}
	meta, _ := out["metadata"].(map[string]any)
	ann, _ := meta["annotations"].(map[string]any)
	if ann == nil {
		ann = map[string]any{}
	}
	if previous == "" {
		delete(ann, PreviousReleaseAnnotation)
	} else {
		ann[PreviousReleaseAnnotation] = previous
	}
	ann["catalyst.openova.io/change-id"] = changeID
	meta["annotations"] = ann
	return yaml.Marshal(out)
}

// windowUntil is the end of the maintenance window a base Workspace document
// holds, and whether it holds a readable one.
func windowUntil(doc map[string]any) (time.Time, bool) {
	meta, _ := doc["metadata"].(map[string]any)
	ann, _ := meta["annotations"].(map[string]any)
	s, _ := ann[WindowAnnotation].(string)
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}

// planMove reads every region's catalogue and the state of its release,
// applies the rules of a move to version in this order (a region still moving
// refuses before a version lower than the running release does) and returns
// the catalogue files of the moving regions; false when it refused on w.
func (rt *ReleaseRoute) planMove(ctx context.Context, w http.ResponseWriter, cs kubernetes.Interface, scope gitwrite.Scope, docs []regionDoc, version string, rollback bool, changeID string) ([]gitwrite.FileChange, bool) {
	moves := make([]*regionMove, 0, len(docs))
	for _, d := range docs {
		data, err := documentData(d.content)
		if err != nil {
			refuse(w, http.StatusConflict, "bad-document", d.path+": "+err.Error())
			return nil, false
		}
		if upstream.IsCandidateID(version) && strings.TrimSpace(data[catalogURLName]) == "" {
			refuse(w, http.StatusBadRequest, "bad-version", "region "+d.id+" was not installed from the candidates (its document holds no "+catalogURLName+"), so it reads no candidate; "+version+" is a candidate id")
			return nil, false
		}
		m := &regionMove{doc: d, data: data, catalogPath: "clusters/" + rt.FQDN + "/regions/" + d.id + "/" + CatalogFile}
		m.catalog, m.catalogSHA, err = rt.Git.Read(ctx, scope, FleetRepo, m.catalogPath)
		if errors.Is(err, gitwrite.ErrNotFound) {
			refuse(w, http.StatusConflict, "catalog-not-seeded", "region "+d.id+" holds no "+CatalogFile+": its root was seeded before the catalogue was, so the release it runs cannot be moved by commit; nothing was committed")
			return nil, false
		} else if err != nil {
			gitRefuse(w, "read "+m.catalogPath, err)
			return nil, false
		}
		if m.obj, m.tag, err = readCatalog(m.catalog); err != nil {
			refuse(w, http.StatusConflict, "bad-document", m.catalogPath+": "+err.Error())
			return nil, false
		}
		m.moving = m.tag != version || data["RELEASE_VERSION"] != version
		moves = append(moves, m)
	}
	ownKey, err := ownRegionKey(ctx, cs)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "region-unknown", err.Error()+", so which region's registry login this cluster holds is not known; nothing was committed")
		return nil, false
	}
	for _, m := range moves {
		if m.data["RELEASE_VERSION"] == "" {
			continue
		}
		var code int
		var errCode, detail string
		if m.state, code, errCode, detail = rt.regionState(ctx, cs, ownKey, m); code != 0 {
			refuse(w, code, errCode, detail)
			return nil, false
		}
		// A region whose move failed moves again on the same request: a
		// retry, not a move already made.
		if !rollback && m.state.Phase == phaseFailed {
			m.moving = true
		}
	}
	var moving []regionDoc
	for _, m := range moves {
		if m.moving {
			moving = append(moving, m.doc)
		}
	}
	if len(moving) == 0 {
		return nil, true
	}
	if !rollback {
		// Only a region still moving holds the release: a failed one is
		// retried, repaired by a newer release or rolled back.
		for _, m := range moves {
			if st := m.state; st.Phase == phaseMoving {
				refuse(w, http.StatusConflict, "release-moving", fmt.Sprintf("region %s is %s to %s (catalogue ready %s, kit ready %s at %q, running %q): a release moves again only once the last move has applied or failed in every region; nothing was committed", m.doc.id, st.Phase, st.Tag, st.Catalog.Ready, st.Kit.Ready, st.Kit.Revision, st.Running))
				return nil, false
			}
		}
		if code, errCode, detail := rt.versionRule(ctx, cs, version); code != 0 {
			refuse(w, code, errCode, detail)
			return nil, false
		}
	}
	if !rt.windowsOpen(ctx, w, scope, moves) {
		return nil, false
	}
	if rollback {
		converged := true
		for _, m := range moves {
			if p := previousOf(m.obj); m.moving && p != version {
				refuse(w, http.StatusConflict, "rollback-refused", fmt.Sprintf("region %s: a rollback goes back to the release that ran before the move, %q, and %s is not it; nothing was committed", m.doc.id, p, version))
				return nil, false
			}
			converged = converged && (m.state.Phase == "" || m.state.Phase == phaseApplied)
		}
		if converged {
			refuse(w, http.StatusConflict, "rollback-refused", "the last move converged in every region, and a rollback is accepted only while a move has not converged: request a release instead; nothing was committed")
			return nil, false
		}
	}
	if code, errCode, detail := rt.closureCopied(ctx, cs, ownKey, moving, version); code != 0 {
		refuse(w, code, errCode, detail)
		return nil, false
	}
	var files []gitwrite.FileChange
	for _, m := range moves {
		if !m.moving {
			continue
		}
		// The release before a move is the one the region runs: its tag, or,
		// while its tag never applied or stays the same, the release the
		// catalogue already names. A rollback names none.
		previous := ""
		switch {
		case rollback:
		case m.tag == version || (m.state.Phase == phaseFailed && m.state.Running != releaseOf(m.tag)):
			previous = previousOf(m.obj)
		case upstream.IsReleaseVersion(m.tag) || upstream.IsCandidateID(m.tag):
			previous = m.tag
		}
		out, err := rewriteCatalog(m.obj, version, regionKitURL(m.data), previous, changeID)
		if err != nil {
			refuse(w, http.StatusConflict, "bad-document", m.catalogPath+": "+err.Error())
			return nil, false
		}
		files = append(files, gitwrite.FileChange{Path: m.catalogPath, Op: gitwrite.OpUpsert, Content: out, IfMatch: m.catalogSHA})
	}
	return files, true
}

// windowsOpen refuses unless the maintenance window of a move is open: in each
// moving region that holds a base Workspace, or, when none of them holds one,
// in the regions of the Sovereign that do. The hand-over commits that file only
// in the region it takes over, and the window route opens a window only where
// the file is. It refuses when no region holds one.
func (rt *ReleaseRoute) windowsOpen(ctx context.Context, w http.ResponseWriter, scope gitwrite.Scope, moves []*regionMove) bool {
	for _, moving := range []bool{true, false} {
		held := false
		for _, m := range moves {
			if m.moving != moving {
				continue
			}
			holds, ok := rt.windowOpenIn(ctx, w, scope, m.doc.id)
			if !ok {
				return false
			}
			held = held || holds
		}
		if held {
			return true
		}
	}
	refuse(w, http.StatusConflict, "window-closed", "no region of "+rt.FQDN+" holds "+BaseWorkspaceFile+", so no maintenance window can be open; nothing was committed")
	return false
}

// windowOpenIn reports whether the region holds a base Workspace, and refuses
// on w (ok false) when it holds one without a window that ends after now or
// when it cannot be read.
func (rt *ReleaseRoute) windowOpenIn(ctx context.Context, w http.ResponseWriter, scope gitwrite.Scope, region string) (holds, ok bool) {
	p := "clusters/" + rt.FQDN + "/regions/" + region + "/" + BaseWorkspaceFile
	content, _, err := rt.Git.Read(ctx, scope, FleetRepo, p)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return false, true
	} else if err != nil {
		gitRefuse(w, "read "+p, err)
		return false, false
	}
	doc, err := readBaseWorkspace(content)
	if err != nil {
		refuse(w, http.StatusConflict, "bad-document", p+": "+err.Error())
		return true, false
	}
	end, dated := windowUntil(doc)
	switch {
	case !dated:
		refuse(w, http.StatusConflict, "window-closed", "region "+region+" has no maintenance window open: open one with POST /api/v1/sovereign/infrastructure/base/window first; nothing was committed")
		return true, false
	case !end.After(rt.now()):
		refuse(w, http.StatusConflict, "window-closed", "the maintenance window of region "+region+" ended at "+end.UTC().Format(time.RFC3339)+"; nothing was committed")
		return true, false
	}
	return true, true
}

// fluxState is a Flux object's readiness as a person reads it.
type fluxState struct {
	Ready    string `json:"ready"`
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// regionState is a region's release as GET shows it.
type regionState struct {
	Region  string    `json:"region"`
	Tag     string    `json:"committedTag"`
	Catalog fluxState `json:"catalog"`
	Kit     fluxState `json:"kit"`
	Running string    `json:"running"`
	Phase   string    `json:"phase"`
	Error   string    `json:"error,omitempty"`
}

// fluxObject is the part of a Flux object the release reads.
type fluxObject struct {
	Status struct {
		Conditions []struct {
			Type, Status, Reason, Message string
		} `json:"conditions"`
		Artifact *struct {
			Revision string `json:"revision"`
		} `json:"artifact"`
		LastAppliedRevision string `json:"lastAppliedRevision"`
	} `json:"status"`
}

// state is the object's Ready condition and its revision: the artifact's of
// a source, the last applied of a Kustomization.
func (o fluxObject) state() fluxState {
	s := fluxState{Ready: "Unknown", Revision: o.Status.LastAppliedRevision}
	if o.Status.Artifact != nil {
		s.Revision = o.Status.Artifact.Revision
	}
	for _, c := range o.Status.Conditions {
		if c.Type == "Ready" {
			s.Ready, s.Reason, s.Message = c.Status, c.Reason, c.Message
		}
	}
	return s
}

// phaseOf is applied when the catalogue is Ready at the committed tag, the kit
// is Ready at the catalogue's revision, the region runs the tag's release and
// its document names it; failed when the catalogue or the kit is not Ready
// (a kit that fails verification leaves the last artifact applied and its
// catalogue not Ready); moving otherwise.
func phaseOf(s regionState, documentVersion string) string {
	switch {
	case s.Catalog.Ready == "False" || s.Kit.Ready == "False":
		return phaseFailed
	case s.Catalog.Ready == "True" && strings.HasPrefix(s.Catalog.Revision, s.Tag+"@") &&
		s.Kit.Ready == "True" && s.Kit.Revision == s.Catalog.Revision &&
		s.Running == releaseOf(s.Tag) && documentVersion == s.Tag:
		return phaseApplied
	}
	return phaseMoving
}

// regionState reads the catalogue, the kit and the running release of the
// region of m from its cluster: the API's own when its key is ownKey, else the
// region's through its follower kubeconfig.
func (rt *ReleaseRoute) regionState(ctx context.Context, cs kubernetes.Interface, ownKey string, m *regionMove) (regionState, int, string, string) {
	ctx, cancel := context.WithTimeout(ctx, releaseReadTimeout)
	defer cancel()
	st := regionState{Region: m.doc.id, Tag: m.tag}
	key := strings.TrimSpace(m.data[regionKeyName])
	if key == "" {
		return st, http.StatusConflict, "bad-document", m.doc.path + " holds no " + regionKeyName + ", so which cluster region " + m.doc.id + " is is not known"
	}
	if key != ownKey {
		var code int
		var errCode, detail string
		if cs, code, errCode, detail = rt.follower(ctx, cs, m.doc.id, key, "the state of its release"); code != 0 {
			return st, code, errCode, detail
		}
	}
	for _, read := range []struct {
		path string
		into *fluxState
	}{{catalogAPIPath, &st.Catalog}, {kitAPIPath, &st.Kit}} {
		raw, err := rt.fluxGet(ctx, cs, read.path)
		var obj fluxObject
		if err == nil {
			err = json.Unmarshal(raw, &obj)
		}
		if err != nil {
			return st, http.StatusBadGateway, "release-state-unread", fmt.Sprintf("region %s: read %s: %v; nothing was committed", m.doc.id, read.path, err)
		}
		*read.into = obj.state()
	}
	running, err := provisioner.RunningRelease(cs)(ctx)
	if err != nil {
		return st, http.StatusBadGateway, "release-state-unread", fmt.Sprintf("region %s: read the release it runs: %v; nothing was committed", m.doc.id, err)
	}
	st.Running = running
	st.Phase = phaseOf(st, m.data["RELEASE_VERSION"])
	return st, 0, "", ""
}

// regionStates is every region's release for GET, an error per region in its
// entry; nil when the commit library is not configured.
func (rt *ReleaseRoute) regionStates(ctx context.Context, cs kubernetes.Interface) any {
	if rt.Git == nil {
		return nil
	}
	regions, err := gitwrite.Regions(ctx, rt.Git, FleetRepo, rt.FQDN)
	if err != nil {
		return map[string]string{"error": "list the regions: " + err.Error()}
	}
	scope := gitwrite.RegionPlatform(rt.FQDN, []string{"root"}, regions)
	ownKey, ownErr := ownRegionKey(ctx, cs)
	out := make([]regionState, 0, len(regions))
	for _, id := range regions {
		st := regionState{Region: id}
		base := "clusters/" + rt.FQDN + "/regions/" + id + "/"
		m := &regionMove{doc: regionDoc{id: id, path: base + VariablesFile}}
		vars, _, err := rt.Git.Read(ctx, scope, FleetRepo, base+VariablesFile)
		if err == nil {
			m.data, err = documentData(vars)
		}
		if err == nil {
			var catalog []byte
			if catalog, _, err = rt.Git.Read(ctx, scope, FleetRepo, base+CatalogFile); err == nil {
				_, m.tag, err = readCatalog(catalog)
			}
		}
		if err == nil && ownErr != nil {
			err = ownErr
		}
		if err == nil {
			var detail string
			if st, _, _, detail = rt.regionState(ctx, cs, ownKey, m); detail != "" {
				err = errors.New(detail)
			}
		}
		if err != nil {
			st.Error = err.Error()
		}
		out = append(out, st)
	}
	return out
}

// fluxRead is fluxGet in production: a GET of a Flux object's path on the
// cluster's API server.
func fluxRead(ctx context.Context, cs kubernetes.Interface, p string) ([]byte, error) {
	return cs.Discovery().RESTClient().Get().AbsPath(p).DoRaw(ctx)
}

// verifyKit is kitVerified in production: the provisioner's check of a kit's
// cosign signature, trusting login's chain beside the system roots.
func verifyKit(ctx context.Context, scheme, host, repo, tag string, login registryLogin, publicKey []byte) error {
	roots := rootsWith(login.chain, x509.SystemCertPool)
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, registryCheckDeadline)
	defer cancel()
	return provisioner.VerifyKit(ctx, &http.Client{Timeout: registryCheckDeadline, Transport: tr}, scheme, host, repo, tag, login.user, login.password, publicKey)
}

// kitRefusal turns a failed check of a region's kit into the route's answer.
func kitRefusal(names, host, repo, version string, err error) (int, string, string) {
	var rr *provisioner.ReleaseRefusal
	switch {
	case errors.As(err, &rr) && rr.Code == "release-not-in-registry":
		return http.StatusConflict, "release-not-copied", fmt.Sprintf("%s: the registry %s holds no %s:%s. release-sync copies the kit of a release with its closure, and it is not copied there yet; nothing was committed", names, host, repo, version)
	case errors.As(err, &rr) && rr.Status < http.StatusInternalServerError:
		return http.StatusConflict, "release-not-signed", fmt.Sprintf("%s: the kit %s/%s:%s does not verify with the region's release key (%s: %s); nothing was committed", names, host, repo, version, rr.Code, rr.Message)
	}
	return http.StatusBadGateway, "release-not-verified", fmt.Sprintf("%s: whether the kit %s/%s:%s verifies cannot be read: %v", names, host, repo, version, err)
}

// releaseKey is the PEM of a region's release public key from its document.
func releaseKey(data map[string]string) ([]byte, error) {
	b64 := strings.TrimSpace(data[releaseKeyName])
	if b64 == "" {
		return nil, errors.New("holds no " + releaseKeyName)
	}
	pem, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, errors.New("holds a " + releaseKeyName + " that is not base64")
	}
	return pem, nil
}

// bomRepoOf is the bill of materials beside a kit repository.
func bomRepoOf(kitRepo string) string {
	return path.Dir(kitRepo) + "/catalyst-bom"
}
