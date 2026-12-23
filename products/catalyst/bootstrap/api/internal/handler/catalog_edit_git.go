// Package handler — catalog_edit_git.go: #3648 — the catalog edit
// becomes a git commit to the LOCAL catalog repo.
//
// Founder review #8 (2026-06-16): "IaC is always the single source of
// truth. If an advanced user changes something from the code, our UI
// gets synced to it because it always treats there as the single source
// of truth. … For the ease of user, we allow catalog to provide an edit
// feature so updating the IaC from the catalog UI as well."
//
// BEFORE this file the catalog edit (UI saveCatalogEdit → PUT/POST
// /api/v1/org/commerce/apps → proxyCommerce → the Organization commerce catalog's
// /catalog/admin/apps) persisted to a SEPARATE commerce-overlay store
// (core/services/catalog store.App). That store is NOT IaC: an edit
// never reached the catalog git, and an out-of-band git edit never
// reached the UI. The two diverged.
//
// AFTER: every `apps` edit additionally COMMITS the edited card fields
// (name, tagline, icon_light, icon_dark; never a topology change) into the
// per-Sovereign **catalog-sovereign** Gitea Org as a Blueprint CR
// (`catalog-sovereign/<bp-name>/blueprint.yaml`) — the exact same repo +
// shape the /blueprints/curate handler already writes (blueprints.go),
// and the same source the cutover makes authoritative (the customer-sync
// catalog mirror). The catalog projector reads that source at a HIGHER
// priority than the public seed (resolver order PRIVATE > SOVEREIGN >
// PUBLIC, per docs/catalog-seed/_README.txt + ADR-0001 §4.3), so a
// committed edit wins on the next catalog read.
//
// git is therefore the SOURCE. The commerce store remains a pure cache /
// projection (the existing proxyCommerce write is left intact so the API
// response shape is byte-identical and the store stays warm), but the
// READ overlay (fetchCatalogEdits) now prefers the git source so an
// out-of-band edit to `catalog-sovereign/<bp>/blueprint.yaml` round-trips
// to the UI exactly like a UI edit does.
//
// Every write goes through the commit library (gitwrite, scope catalog).
// Without one (no Gitea, or no SOVEREIGN_FQDN) the git write is refused
// with errCatalogGitUnavailable, never skipped; the caller reports it.

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	yamlv3 "gopkg.in/yaml.v3"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/render"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/blueprintedit"
)

// catalogEditGitBranch is the branch the catalog-sovereign Blueprint CRs
// live on. Same default branch blueprints.go's publish/curate use.
const catalogEditGitBranch = blueprintBranch // "main"

// ── #3668 catalog-sovereign Flux reconcile aggregator ──────────────────
//
// The edit and curate handlers write each whole Blueprint CR to a
// PER-BLUEPRINT repo `catalog-sovereign/<bp>/blueprint.yaml`, the source the
// UI overlay and the catalog read. A Flux GitRepository tracks ONE repo +
// branch, so #3668 ALSO commits each Blueprint into a single AGGREGATOR tree
// on the already-bootstrapped local Gitea repo `openova/openova`, on a
// dedicated `catalog-sovereign` branch:
//
//	openova/openova @ catalog-sovereign
//	└── clusters/<sovereignFQDN>/catalog-sovereign/<bp>.yaml
//
// The chart's openova-catalog-sovereign GitRepository + catalog-sovereign
// Kustomization (templates/catalog-sovereign-flux/) apply that tree
// server-side onto the LIVE Blueprint CRs. Over a Blueprint whose other spec
// fields keep another writer (the chart's catalog seed) the file is only the
// partial object of blueprintedit.Partial, so an upstream upgrade lands on
// every other field (CTL-242); otherwise it is the whole CR (blueprintedit.FluxPayload).
//
// The aggregator repo + branch reuse the SAME local Gitea repo the Organization
// tenant gitops chain bootstraps (`openova/openova`, seeded pre-cutover by
// the chart's repo-bootstrap hook + clonable by Flux via catalyst-gitea-
// token basic-auth, #3454). A DEDICATED branch is immune to the cutover-
// gitea-mirror Job's `git push --mirror --force` of `main` (same isolation
// rationale as the Organization `org-tenants` branch, TBD-C18e).
const (
	// catalogSovereignAggOrg/Repo — the local Gitea repo holding the Flux-
	// reconciled aggregator tree. Reuses the Organization gitops repo coordinates so
	// the chart's repo-bootstrap + Flux clone-auth are already wired.
	catalogSovereignAggOrg  = "openova"
	catalogSovereignAggRepo = "openova"
	// catalogSovereignAggBranch — dedicated branch the chart's repo-
	// bootstrap hook ensures + the openova-catalog-sovereign GitRepository
	// tracks. MUST match values.catalogSovereign.{gitRepository,repoBootstrap}
	// .branch in products/catalyst/chart/values.yaml.
	catalogSovereignAggBranch = "catalog-sovereign"
)

// catalogSovereignAggPath returns the aggregator tree path for one
// Blueprint, matching the Flux Kustomization's
// `path: ./clusters/<sovereignFQDN>/catalog-sovereign`. The Kustomization
// directory-sweeps every *.yaml beneath it into Blueprint CRs (no
// kustomization.yaml index needed — Flux auto-generates one over the
// directory), so a single flat PUT per Blueprint is all that is required.
func catalogSovereignAggPath(sovereignFQDN, bpName string) string {
	return fmt.Sprintf("clusters/%s/catalog-sovereign/%s.yaml", sovereignFQDN, bpName)
}

// writeCatalogSovereignAggregator commits one Blueprint into the Flux-reconciled
// aggregator tree (#3668), for curate: a failure is returned for the caller to
// log (the per-Blueprint write already succeeded for the read overlay).
//
// No-op (returns committed=false, err=nil) when SOVEREIGN_FQDN is empty —
// the Catalyst-Zero mothership, which has no local Gitea catalog-sovereign
// Flux reconcile. Without a commit library it returns errCatalogGitUnavailable.
//
// The branch is ensured by the chart's catalog-sovereign repo-bootstrap
// hook pre-cutover; the commit creates the file on first write. The repo
// (openova/openova) is auto-init'd by the Organization repo-bootstrap hook, so the
// branch always has a base commit to write onto.
func (h *Handler) writeCatalogSovereignAggregator(ctx context.Context, bpName string, merged []byte) (bool, error) {
	// Same no-op contract as the Bytes trunk, checked BEFORE the canonical
	// render so the mothership never turns into an error.
	if len(merged) == 0 || strings.TrimSpace(envOr("SOVEREIGN_FQDN", "")) == "" {
		return false, nil
	}
	// #5113 Facets A+B — the SAME canonical serializer as the full-CR IaC leg:
	// metadata.name stamped to the canonical bp-<slug> live-CR identity and
	// spec.version/spec.source KEPT, since a whole file that lacks the
	// CRD-required spec.version is REJECTED by kustomize-controller's dry-run
	// whenever the named CR does not exist yet, wedging the ENTIRE
	// catalog-sovereign Kustomization (`spec.version: Required value`).
	stamped := stampBlueprintCRForFluxAggregator(merged, bpName)
	if len(stamped) == 0 {
		// An unparsable document must never land in the Flux tree — that is
		// the same Kustomization-wide wedge class. Surface it instead.
		return false, fmt.Errorf("render Flux aggregator payload for %s: document did not parse", bpName)
	}
	return h.writeCatalogSovereignAggregatorBytes(ctx, bpName, stamped)
}

// writeCatalogSovereignAggregatorBytes commits a canonical Blueprint CR to the
// Flux-reconciled aggregator tree, in the form blueprintedit.FluxPayload picks: the
// shared trunk of the card edit, the full-CR IaC edit (#4896/#5018) and
// curate. Same contract as the wrapper above: (false, nil) when
// SOVEREIGN_FQDN is empty (Catalyst-Zero mothership — no local catalog Flux
// reconcile exists); errCatalogGitUnavailable without a commit library.
func (h *Handler) writeCatalogSovereignAggregatorBytes(ctx context.Context, bpName string, fluxBytes []byte) (bool, error) {
	sovereignFQDN := strings.TrimSpace(envOr("SOVEREIGN_FQDN", ""))
	if sovereignFQDN == "" {
		return false, nil // Catalyst-Zero mothership — no local catalog Flux
	}
	gw := catalogWriterOf(h.giteaClient)
	if gw == nil {
		return false, errCatalogGitUnavailable
	}
	if strings.TrimSpace(bpName) == "" || len(fluxBytes) == 0 {
		return false, nil
	}
	// CTL-242: the in-cluster Blueprint decides (live stays nil when the catalog
	// client has no cluster reader or there is no such object); a failed read is an error.
	var live map[string]interface{}
	if c, ok := h.catalogClient.(*chainedCatalogClient); ok {
		bp, err := c.getFromCluster(ctx, bpName, "")
		if err != nil && !errors.Is(err, ErrBlueprintNotFound) {
			return false, fmt.Errorf("read the in-cluster Blueprint %s: %w", bpName, err)
		} else if err == nil {
			live = bp.Raw
		}
	}
	fluxBytes, err := blueprintedit.FluxPayload(fluxBytes, live)
	if err != nil {
		return false, err
	}
	path := catalogSovereignAggPath(sovereignFQDN, bpName)
	msg := fmt.Sprintf("catalog: reconcile %s into Blueprint CR via Flux (#3668)", bpName)
	committed, _, err := commitCatalogFile(ctx, gw, gitwrite.Repo{Owner: catalogSovereignAggOrg, Name: catalogSovereignAggRepo, Branch: catalogSovereignAggBranch},
		path, fluxBytes, msg, catalogEditCommitAuthor())
	if err != nil {
		return false, fmt.Errorf("put %s/%s@%s/%s: %w",
			catalogSovereignAggOrg, catalogSovereignAggRepo, catalogSovereignAggBranch, path, err)
	}
	return committed, nil
}

// catalogEditCommitAuthor / Email stamp the commit so a sovereign-admin
// scanning the catalog-sovereign repo history can tell a UI-originated
// catalog edit from a hand-authored git push. Per Inviolable Principle #4
// these are overridable via the canonical CATALYST_GITOPS_COMMITTER_*
// env (shared with the tenant-gitops writer); default to the catalyst-api
// system identity.
func catalogEditCommitAuthor() gitwrite.Identity {
	return gitwrite.Identity{
		Name:  envOr("CATALYST_GITOPS_COMMITTER_NAME", "catalyst-api"),
		Email: envOr("CATALYST_GITOPS_COMMITTER_EMAIL", "ops@openova.io"),
	}
}

// catalogEditBlueprintName maps a bare commerce slug (`grafana`) to the
// canonical `bp-`-prefixed Blueprint repo name (`bp-grafana`) the
// catalog-sovereign Org keys on. Mirrors the normalizeCatalogKey ↔
// `bp-` convention used by the read overlay.
func catalogEditBlueprintName(slug string) string {
	s := strings.TrimSpace(strings.ToLower(slug))
	s = strings.TrimPrefix(s, "bp-")
	if s == "" {
		return ""
	}
	return "bp-" + s
}

// writeCatalogEditToGit commits one catalog entry's edited card fields
// into catalog-sovereign/<bp-name>/blueprint.yaml.
//
// It is a READ-MODIFY-WRITE: the edit is MERGED onto the live Blueprint CR so
// non-card fields survive. blueprintedit.Check allows only the card fields and
// spec.visibility to change and needs blueprint.schema.json to pass (so with
// no live object the edit is refused); the result is one commit (IaC).
//
// Returns (committed, err): committed=false + err=nil when the bytes were
// byte-equal (no commit). errCatalogGitUnavailable without a commit library;
// any non-nil err is reported by the caller.
func (h *Handler) writeCatalogEditToGit(ctx context.Context, session string, edit catalogEdit) (bool, error) {
	gw := catalogWriterOf(h.giteaClient)
	if gw == nil {
		return false, errCatalogGitUnavailable
	}
	bpName := catalogEditBlueprintName(edit.Slug)
	if bpName == "" {
		return false, fmt.Errorf("catalog-edit-git: empty slug")
	}
	if !edit.hasOverlay() {
		// Nothing to persist as IaC (the proxyCommerce store write may
		// still carry non-card columns; git only owns the card overlay).
		return false, nil
	}

	// Checked before the Org and repo are ensured: a refusal leaves nothing behind.
	canonical, err := catalogCardEditResult(ctx, session, h, bpName, edit)
	if err != nil {
		return false, err
	}
	// Ensure the catalog-sovereign Org + per-Blueprint repo exist
	// (idempotent — same EnsureOrg/EnsureRepo blueprints.go's curate uses).
	if _, err := h.giteaClient.EnsureOrg(ctx, catalogSovereignOrg,
		"Sovereign-curated catalog",
		"Curated Blueprints visible to every Org", "public"); err != nil {
		return false, fmt.Errorf("ensure org %q: %w", catalogSovereignOrg, err)
	}
	if _, err := h.giteaClient.EnsureRepo(ctx, catalogSovereignOrg, bpName,
		"Sovereign-curated Blueprint", false); err != nil {
		return false, fmt.Errorf("ensure repo %s/%s: %w", catalogSovereignOrg, bpName, err)
	}

	msg := fmt.Sprintf("catalog: edit %s card via catalyst-api (#3648)", bpName)
	committed, _, err := commitCatalogFile(ctx, gw, gitwrite.Repo{Owner: catalogSovereignOrg, Name: bpName, Branch: catalogEditGitBranch},
		catalogEditBlueprintPath, canonical, msg, catalogEditCommitAuthor())
	if err != nil {
		return false, fmt.Errorf("put %s/%s/%s: %w", catalogSovereignOrg, bpName, catalogEditBlueprintPath, err)
	}

	// #3668 — ALSO commit the canonical CR (its partial object where the trunk
	// can) into the Flux-reconciled aggregator tree so the edit reaches the LIVE
	// in-cluster Blueprint CR (the per-Blueprint write above is only the UI read
	// source). #5113 Facet D — a failure of this leg is SURFACED, not
	// swallowed: the aggregator is what actually applies, so committed=true
	// while it failed is a silent store/IaC split-brain (as #5018).
	// The genuine no-op cases (unwired client / mothership) still return
	// (false, nil) and do not fail the edit.
	if _, aggErr := h.writeCatalogSovereignAggregatorBytes(ctx, bpName, canonical); aggErr != nil {
		return false, fmt.Errorf("IaC source committed to %s/%s but the Flux reconcile leg failed (the edit will not reach the live Blueprint CR): %w",
			catalogSovereignOrg, bpName, aggErr)
	}

	return committed, nil
}

// liveCatalogBlueprint returns catalog-sovereign/<repo>/blueprint.yaml, else the
// shared card's full object (#3668 §5A), in the form the commit legs write;
// nil when neither has it. A failed read is an error, never "absent"; a document
// that does not parse is returned as it is, and blueprintedit.Check refuses it.
//
// session is the caller's own token: without one the catalog answers 401, which
// a new card always met, since no cluster object could answer in its place.
func liveCatalogBlueprint(ctx context.Context, session string, h *Handler, repo, bpName string) ([]byte, error) {
	var live []byte
	if h.giteaClient != nil {
		f, err := h.giteaClient.GetFile(ctx, catalogSovereignOrg, repo, catalogEditGitBranch, catalogEditBlueprintPath)
		if err != nil && !gitea.IsNotFound(err) {
			return nil, fmt.Errorf("get %s/%s/%s: %w", catalogSovereignOrg, repo, catalogEditBlueprintPath, err)
		} else if err == nil {
			if live, err = f.Decoded(); err != nil {
				return nil, fmt.Errorf("decode %s/%s/%s: %w", catalogSovereignOrg, repo, catalogEditBlueprintPath, err)
			}
		}
	}
	if len(bytes.TrimSpace(live)) == 0 && h.catalogClient != nil {
		bp, err := h.sharedCatalogBlueprint(ctx, session, bpName)
		if err != nil && !errors.Is(err, ErrBlueprintNotFound) {
			return nil, fmt.Errorf("get the live Blueprint %s: %w", bpName, err)
		} else if err == nil && (bp == nil || len(bp.Raw) == 0) {
			return nil, fmt.Errorf("the catalog returned Blueprint %s without its object", bpName)
		} else if err == nil {
			live = stripBlueprintCRMapForGit(deepCopyYAMLMap(bp.Raw), bpName)
		}
	}
	if c := h.recanonicalizeCommittedIaCSeed(ctx, session, live, bpName); len(c) > 0 {
		return c, nil
	}
	return live, nil
}

// sharedCatalogBlueprint returns the card every Organization sees, never the
// caller's private one. The catalog answers with the first card of a name in the
// order org-private, catalog-sovereign, public, so with the caller's session a
// private card hides the shared card of its name. The cluster object, which only
// the shared catalog writes, is therefore asked first; when the catalog then
// still answers with a private card, the places behind it are read from Git.
func (h *Handler) sharedCatalogBlueprint(ctx context.Context, session, bpName string) (*CatalogBlueprint, error) {
	if c, ok := h.catalogClient.(*chainedCatalogClient); ok {
		if bp, err := c.getFromCluster(ctx, bpName, ""); err == nil || !errors.Is(err, ErrBlueprintNotFound) {
			return bp, err
		}
	}
	bp, err := h.catalogClient.Get(ctx, bpName, session)
	if err != nil || bp == nil || bp.Source != blueprintPublishOriginPrivate {
		return bp, err
	}
	return h.sharedBlueprintFromGit(ctx, bpName)
}

// sharedBlueprintFromGit reads a card where catalyst-catalog reads its shared
// ones, in its order: catalog-sovereign, the platform repository, the public
// Org. ErrBlueprintNotFound means every place answered "not there"; a place that
// cannot be read is an error.
func (h *Handler) sharedBlueprintFromGit(ctx context.Context, bpName string) (*CatalogBlueprint, error) {
	if h.giteaClient == nil {
		return nil, fmt.Errorf("a private card has the name %s and Git, which holds the shared one, is not configured", bpName)
	}
	bare := strings.TrimPrefix(bpName, "bp-")
	publicOrg := envOr("CATALOG_PUBLIC_ORG", "catalog")
	for _, at := range [][3]string{
		{catalogSovereignOrg, "bp-" + bare, catalogEditBlueprintPath},
		{catalogSovereignOrg, bare, catalogEditBlueprintPath},
		{catalogSovereignAggOrg, catalogSovereignAggRepo, "platform/" + bare + "/blueprint.yaml"},
		{catalogSovereignAggOrg, catalogSovereignAggRepo, "products/" + bare + "/blueprint.yaml"},
		{publicOrg, "bp-" + bare, catalogEditBlueprintPath},
		{publicOrg, bare, catalogEditBlueprintPath},
	} {
		where := strings.Join(at[:], "/")
		f, err := h.giteaClient.GetFile(ctx, at[0], at[1], blueprintBranch, at[2])
		if gitea.IsNotFound(err) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("get %s: %w", where, err)
		}
		raw, err := f.Decoded()
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", where, err)
		}
		var doc map[string]interface{}
		if err := yamlv3.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("parse %s: %w", where, err)
		}
		spec, _ := doc["spec"].(map[string]interface{})
		return &CatalogBlueprint{Name: bpName, Version: asString(spec["version"]), Raw: doc}, nil
	}
	return nil, ErrBlueprintNotFound
}

// checkCatalogWrite checks a whole Blueprint for <repo> against the live one.
func checkCatalogWrite(ctx context.Context, session string, h *Handler, repo, bpName string, proposed []byte) error {
	live, err := liveCatalogBlueprint(ctx, session, h, repo, bpName)
	if err != nil {
		return err
	}
	if err := blueprintedit.Check(live, stampBlueprintCRForFluxAggregator(proposed, bpName)); err != nil {
		return err
	}
	return checkBlueprintSourceKind(proposed)
}

// checkBlueprintSourceKind refuses a spec.manifests.source.kind outside the
// Blueprint CRD's enum: the commit would answer 200, and Flux could never apply
// the card to the cluster.
func checkBlueprintSourceKind(raw []byte) error {
	var doc struct {
		Spec struct {
			Manifests struct {
				Source map[string]interface{} `yaml:"source"`
			} `yaml:"manifests"`
		} `yaml:"spec"`
	}
	if err := yamlv3.Unmarshal(raw, &doc); err != nil {
		return &blueprintedit.SchemaError{Detail: err.Error()}
	}
	kind, set := doc.Spec.Manifests.Source["kind"]
	if s, ok := kind.(string); !set || (ok && slices.Contains(render.SourceKinds(), s)) {
		return nil
	}
	return &blueprintedit.SchemaError{Detail: fmt.Sprintf("spec.manifests.source.kind %v is not one of %s",
		kind, strings.Join(render.SourceKinds(), ", "))}
}

// catalogCardEditResult merges a card edit onto the live Blueprint and returns
// the bytes both commit legs write (#5113 B+C: metadata.name stamped to bp-<slug>,
// cluster metadata scrubbed) with the refusal of blueprintedit.Check, if any.
func catalogCardEditResult(ctx context.Context, session string, h *Handler, bpName string, edit catalogEdit) ([]byte, error) {
	live, err := liveCatalogBlueprint(ctx, session, h, bpName, bpName)
	if err != nil {
		return nil, err
	}
	merged, err := mergeCatalogEditIntoBlueprintYAML(live, bpName, edit)
	if err != nil {
		return nil, fmt.Errorf("merge blueprint.yaml: %w", err)
	}
	canonical := stampBlueprintCRForFluxAggregator(merged, bpName)
	return canonical, blueprintedit.Check(live, canonical)
}

// catalogCardEditRefusal checks an `apps` edit before the store write: a
// contract-field change or an unreadable live Blueprint stops it there; a
// schema refusal (no live Blueprint) is reported by the commit after the store.
func catalogCardEditRefusal(parent context.Context, session string, h *Handler, body []byte) error {
	var edit catalogEdit
	if json.Unmarshal(body, &edit) != nil || !edit.hasOverlay() || catalogEditBlueprintName(edit.Slug) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, catalogEditGitBudgetDuration())
	defer cancel()
	var se *blueprintedit.SchemaError
	if _, err := catalogCardEditResult(ctx, session, h, catalogEditBlueprintName(edit.Slug), edit); !errors.As(err, &se) {
		return err
	}
	return nil
}

// fetchCatalogEditsFromGit reads every Blueprint CR in the
// catalog-sovereign Org and indexes the card-overlay fields by normalized
// slug — the GIT SOURCE of catalog edits. Returns an empty (non-nil) map
// on any failure (unwired client, missing Org, unreadable file) so the
// overlay degrades to the commerce-store projection / the seed.
//
// This is the read counterpart of writeCatalogEditToGit: an out-of-band
// `git push` to catalog-sovereign/<bp>/blueprint.yaml is picked up here
// identically to a UI edit, so the IaC round-trips to the UI.
func (h *Handler) fetchCatalogEditsFromGit(ctx context.Context) map[string]catalogEdit {
	edits := map[string]catalogEdit{}
	if h.giteaClient == nil {
		return edits
	}
	repos, err := h.giteaClient.ListOrgRepos(ctx, catalogSovereignOrg)
	if err != nil {
		return edits
	}
	for _, repo := range repos {
		name := strings.TrimSpace(repo.Name)
		if !strings.HasPrefix(name, "bp-") {
			continue
		}
		f, ferr := h.giteaClient.GetFile(ctx, catalogSovereignOrg, name,
			catalogEditGitBranch, catalogEditBlueprintPath)
		if ferr != nil {
			continue
		}
		raw, derr := f.Decoded()
		if derr != nil || len(raw) == 0 {
			continue
		}
		edit, ok := catalogEditFromBlueprintYAML(name, raw)
		if !ok || !edit.hasOverlay() {
			continue
		}
		edits[normalizeCatalogKey(name)] = edit
	}
	return edits
}

// catalogEditBlueprintPath is the canonical path of the Blueprint CR
// inside its catalog-sovereign per-Blueprint repo. Matches the path
// blueprints.go's curate writes ("blueprint.yaml").
const catalogEditBlueprintPath = "blueprint.yaml"

// blueprintCRServerSideMetadataFields are the cluster-populated metadata
// fields that must NEVER land in a committed Blueprint source file: they are
// minted by the API server per live object, so pinning them in git either
// wedges the next apply (a pruned-then-recreated CR makes the pinned uid a
// `dry-run failed (Conflict): uid mismatch`, #5113 Facet C) or
// is plain noise (managedFields / generation / creationTimestamp / …).
var blueprintCRServerSideMetadataFields = []string{
	"uid", "resourceVersion", "generation", "creationTimestamp",
	"managedFields", "selfLink", "finalizers", "ownerReferences",
	// Blueprint is a CLUSTER-scoped CRD (chart/crds/blueprint.yaml
	// scope: Cluster) — a namespace on the committed file is invalid.
	"namespace",
}

// stripBlueprintCRMapForGit renders a decoded Blueprint CR map as the clean
// YAML source committed to Gitea (the catalog-sovereign per-Blueprint repo
// AND the Flux aggregator tree). It keeps apiVersion/kind + the full spec +
// the user/ownership metadata (name, labels, annotations), and DROPS ONLY
// the server-side fields: status, plus the cluster-populated metadata listed
// in blueprintCRServerSideMetadataFields and the apply-bookkeeping
// `kubectl.kubernetes.io/last-applied-configuration` annotation.
//
// #5113 Facet E (supersedes the former strip-all-metadata behavior): the
// Helm ownership labels+annotations (`app.kubernetes.io/managed-by: Helm`,
// `meta.helm.sh/*`) and the catalog-seed/alias labels are PRESERVED. When
// Flux prunes-and-recreates a CR from a file that lost them, the recreated
// CR carries no Helm ownership and the next `helm upgrade` of catalyst-
// platform hits an ownership conflict with NO console repair path. With them
// in the file, a Flux-materialized CR stays helm-adoptable. Returns nil on a
// nil/un-marshalable map.
func stripBlueprintCRMapForGit(doc map[string]interface{}, bpName string) []byte {
	if doc == nil {
		return nil
	}

	// Canonical envelope — the projector requires apiVersion/kind; an
	// in-cluster CR carries them, but a Gitea-sourced Raw might not.
	setIfAbsent(doc, "apiVersion", "catalyst.openova.io/v1")
	setIfAbsent(doc, "kind", "Blueprint")

	// metadata: keep name + labels + annotations; drop server-side fields.
	meta, ok := doc["metadata"].(map[string]interface{})
	if !ok {
		meta = map[string]interface{}{}
	}
	if strings.TrimSpace(asString(meta["name"])) == "" {
		meta["name"] = bpName
	}
	for _, k := range blueprintCRServerSideMetadataFields {
		delete(meta, k)
	}
	if ann, ok := meta["annotations"].(map[string]interface{}); ok {
		delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
		if len(ann) == 0 {
			delete(meta, "annotations")
		}
	}
	if lbl, ok := meta["labels"].(map[string]interface{}); ok && len(lbl) == 0 {
		delete(meta, "labels")
	}
	doc["metadata"] = meta

	// status is server-derived — never part of the source file.
	delete(doc, "status")

	out, err := yamlv3.Marshal(doc)
	if err != nil {
		return nil
	}
	return out
}

// stripBlueprintCRBytesForGit is the bytes-in/bytes-out form used by the
// curate path (blueprints.go), where the source `blueprint.yaml` is read
// from `<sourceOrg>/shared-blueprints` and may carry ownership labels. It
// decodes, applies stripBlueprintCRMapForGit, and returns the cleaned
// bytes; on any decode failure it returns the input unchanged (best-effort
// — a curate must never be blocked by a strip, and an org-authored source
// usually carries no Helm ownership labels anyway).
func stripBlueprintCRBytesForGit(raw []byte, bpName string) []byte {
	var doc map[string]interface{}
	if err := yamlv3.Unmarshal(raw, &doc); err != nil || doc == nil {
		return raw
	}
	if out := stripBlueprintCRMapForGit(doc, bpName); len(out) > 0 {
		return out
	}
	return raw
}

// deepCopyYAMLMap returns a deep copy of a JSON/YAML-decoded map so mutating
// the seed never aliases the catalog client's cached Raw. Values are scalars,
// []interface{}, or map[string]interface{} (json.Unmarshal output), so a
// straightforward recursive copy is exact.
func deepCopyYAMLMap(in map[string]interface{}) map[string]interface{} {
	if in == nil {
		return nil
	}
	out := make(map[string]interface{}, len(in))
	for k, v := range in {
		out[k] = deepCopyYAMLValue(v)
	}
	return out
}

func deepCopyYAMLValue(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		return deepCopyYAMLMap(t)
	case []interface{}:
		cp := make([]interface{}, len(t))
		for i := range t {
			cp[i] = deepCopyYAMLValue(t[i])
		}
		return cp
	default:
		return t
	}
}
