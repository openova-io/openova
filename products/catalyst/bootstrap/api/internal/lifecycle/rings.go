// Rings switched off by commit (SOV-765).
//
// PUT /api/v1/sovereign/rings with the body {"disabled": ["<ring>"]} names the
// kit's rings that are switched off; an empty list switches every ring on. For
// every region of the fleet repository it changes, in ONE commit of the commit
// library (contract C4, scope RegionPlatform, module root), the two files of
// the region's root that seed-repo committed: the key RINGS_DISABLED_JSON of
// platform/root/sovereign-variables.yaml (contract C5) and the delete patches
// of the Kustomization platform/root/bootstrap-kit.yaml, one per switched-off
// ring (package rings). Nothing is written to the cluster. A ring switched
// back on is installed afresh, as at first boot.
//
// It needs a session of tier owner (see SovereignOwner) and answers 202
// {"commit","paths","disabled"}; 400 {"error","field"} for a list that names a
// required ring, an unknown ring or a ring twice; 409 when a region holds no
// seeded root or a file changed since it was read (the caller sends again);
// 503 when the repository cannot be reached or the commit library is not
// configured.
package lifecycle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/upstream/rings"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// KitFile is the kit's Kustomization inside a region folder, the file
// seed-repo writes for Kustomization flux-system/bootstrap-kit.
const KitFile = "platform/root/bootstrap-kit.yaml"

// RingsRoute serves PUT /api/v1/sovereign/rings. With Git nil (the commit
// library is not configured) a request that passes its own checks is
// answered 503.
type RingsRoute struct {
	Log  *slog.Logger
	Git  gitwrite.Writer
	FQDN string // this Sovereign's FQDN, the folder clusters/<fqdn>/
}

// Put handles PUT /api/v1/sovereign/rings.
func (k *RingsRoute) Put(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if !SovereignOwner(claims) {
		kitKeyRefuse(w, http.StatusForbidden, "forbidden", "", "the rings are switched by a session of tier owner")
		return
	}
	var req struct {
		Disabled *[]string `json:"disabled"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxKitKeyBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-body", "", err.Error())
		return
	}
	if req.Disabled == nil {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-rings", "disabled", "disabled is the list of rings switched off; [] switches every ring on")
		return
	}
	disabled := *req.Disabled
	if err := rings.Validate(disabled); err != nil {
		kitKeyRefuse(w, http.StatusBadRequest, "bad-rings", "disabled", err.Error())
		return
	}
	if k.Git == nil {
		kitKeyRefuse(w, http.StatusServiceUnavailable, "git-not-configured", "", "the commit library is not configured on this API")
		return
	}
	ctx := r.Context()
	regions, err := gitwrite.Regions(ctx, k.Git, FleetRepo, k.FQDN)
	if err != nil {
		gitRefuse(w, "list the regions", err)
		return
	}
	if len(regions) == 0 {
		kitKeyRefuse(w, http.StatusConflict, "no-region", "", "the repository holds no region folder of "+k.FQDN)
		return
	}
	scope := gitwrite.RegionPlatform(k.FQDN, []string{"root"}, regions)
	change := gitwrite.Change{Scope: scope, Repo: FleetRepo, Summary: "rings: set the rings switched off", ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI}
	if claims.Email != "" {
		change.Author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	}
	paths := []string{}
	for _, id := range regions {
		for _, file := range []string{VariablesFile, KitFile} {
			path := "clusters/" + k.FQDN + "/regions/" + id + "/" + file
			content, sha, err := k.Git.Read(ctx, scope, FleetRepo, path)
			if errors.Is(err, gitwrite.ErrNotFound) {
				kitKeyRefuse(w, http.StatusConflict, "region-not-seeded", "", "region "+id+" holds no "+file+": its root is not seeded yet")
				return
			} else if err != nil {
				gitRefuse(w, "read "+path, err)
				return
			}
			var out []byte
			if file == VariablesFile {
				out, err = setKitKey(content, rings.Key, rings.Encode(disabled), change.ChangeID)
			} else {
				out, err = setRingPatches(content, disabled, change.ChangeID)
			}
			if err != nil {
				kitKeyRefuse(w, http.StatusConflict, "bad-document", "", path+": "+err.Error())
				return
			}
			change.Files = append(change.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: out, IfMatch: sha})
			paths = append(paths, path)
		}
	}
	res, err := k.Git.Commit(ctx, change)
	if err != nil {
		gitRefuse(w, "commit", err)
		return
	}
	if k.Log != nil {
		k.Log.Info("rings switched by commit", "disabled", rings.Encode(disabled), "regions", regions, "commit", res.Commit, "committed", res.Committed)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"commit": res.Commit, "paths": paths, "disabled": json.RawMessage(rings.Encode(disabled))})
}

// setRingPatches returns the Kustomization bootstrap-kit with the one delete
// patch for the rings of disabled, its other patches kept, and the annotation
// catalyst.openova.io/change-id set to changeID. When the patches are already
// those, it returns the document unchanged, so the commit library makes no
// commit.
func setRingPatches(content []byte, disabled []string, changeID string) ([]byte, error) {
	var doc map[string]interface{}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("not YAML: %w", err)
	}
	meta, _ := doc["metadata"].(map[string]interface{})
	if doc["apiVersion"] != "kustomize.toolkit.fluxcd.io/v1" || doc["kind"] != "Kustomization" || meta["name"] != "bootstrap-kit" {
		return nil, errors.New("not the Kustomization bootstrap-kit")
	}
	before, err := yaml.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if err := rings.Apply(doc, disabled); err != nil {
		return nil, err
	}
	after, err := yaml.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(before, after) {
		return content, nil
	}
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
	}
	annotations["catalyst.openova.io/change-id"] = changeID
	meta["annotations"] = annotations
	return yaml.Marshal(doc)
}
